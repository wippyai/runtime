// SPDX-License-Identifier: MPL-2.0

package env_test

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/wippyai/runtime/api/attrs"
	ctxapi "github.com/wippyai/runtime/api/context"
	envapi "github.com/wippyai/runtime/api/env"
	"github.com/wippyai/runtime/api/event"
	"github.com/wippyai/runtime/api/payload"
	"github.com/wippyai/runtime/api/registry"
	envkinds "github.com/wippyai/runtime/api/service/env"
	envsvc "github.com/wippyai/runtime/service/env"
	envcomposite "github.com/wippyai/runtime/service/env/composite"
	envmem "github.com/wippyai/runtime/service/env/memory"
	envstatic "github.com/wippyai/runtime/service/env/static"
	"github.com/wippyai/runtime/system/entry"
	sysenv "github.com/wippyai/runtime/system/env"
	"github.com/wippyai/runtime/system/eventbus"
	syspayload "github.com/wippyai/runtime/system/payload"
	"github.com/wippyai/runtime/system/payload/json"
	sysreg "github.com/wippyai/runtime/system/registry"
	regevents "github.com/wippyai/runtime/system/registry/events"
	historymem "github.com/wippyai/runtime/system/registry/history/memory"
	"github.com/wippyai/runtime/system/registry/runner"
	"github.com/wippyai/runtime/system/registry/topology"
	"go.uber.org/zap"
)

const consumerKind registry.Kind = "test.consumer"

// consumer builds each entry from its decoded config and refuses the address
// "refused", the way a running service refuses a value it cannot take.
type consumer struct {
	dtt     payload.Transcoder
	addrs   map[registry.ID]string
	applied map[registry.ID]int
	mu      sync.Mutex
}

type consumerConfig struct {
	Addr string `json:"addr"`
}

func (c *consumer) apply(ctx context.Context, e registry.Entry) error {
	cfg, err := entry.DecodeEntryConfig[consumerConfig](ctx, c.dtt, e)
	if err != nil {
		return err
	}
	if cfg.Addr == "refused" {
		return errors.New("address refused")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.addrs[e.ID] = cfg.Addr
	c.applied[e.ID]++
	return nil
}

func (c *consumer) Add(ctx context.Context, e registry.Entry) error    { return c.apply(ctx, e) }
func (c *consumer) Update(ctx context.Context, e registry.Entry) error { return c.apply(ctx, e) }
func (c *consumer) Delete(_ context.Context, e registry.Entry) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.addrs, e.ID)
	return nil
}

func (c *consumer) addr(id string) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.addrs[registry.ParseID(id)]
}

func (c *consumer) applications(id string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.applied[registry.ParseID(id)]
}

type appliedEnv struct {
	ctx      context.Context
	reg      *sysreg.Reg
	env      *sysenv.Registry
	consumer *consumer
}

func newAppliedEnv(t *testing.T, entries ...registry.Entry) *appliedEnv {
	t.Helper()
	ctx, cancel := context.WithCancel(ctxapi.NewRootContext())
	t.Cleanup(cancel)
	bus := eventbus.NewBus()
	t.Cleanup(bus.Stop)
	ctx = event.WithBus(ctx, bus)
	awaitSvc := eventbus.NewAwaitService(bus)
	require.NoError(t, awaitSvc.Start(ctx))
	t.Cleanup(func() { _ = awaitSvc.Stop() })
	ctx = event.WithAwaitService(ctx, awaitSvc)

	dtt := syspayload.NewTranscoder()
	json.Register(dtt)
	log := zap.NewNop()

	resolver := topology.NewResolver()
	require.NoError(t, resolver.RegisterPattern(registry.DependencyPattern{Path: "data.storage"}))
	require.NoError(t, resolver.RegisterPattern(registry.DependencyPattern{Path: "data.storages", AllowWildcard: true}))
	builder := topology.NewStateBuilder(log, resolver)
	reg := sysreg.NewRegistry(historymem.New(), runner.NewBusRunner(bus, log, builder), builder, resolver, log)
	envReg := sysenv.NewRegistry(log, sysenv.WithApplier(reg))
	ctx = envapi.WithRegistry(ctx, envReg)

	c := &consumer{dtt: dtt, addrs: map[registry.ID]string{}, applied: map[registry.ID]int{}}
	router, err := eventbus.StartRouter(ctx, bus, eventbus.WithHandlers(
		regevents.NewRegistryHandler(envkinds.StorageMemory, envmem.NewManager(bus, dtt, log)),
		regevents.NewRegistryHandler(envkinds.StorageStatic, envstatic.NewManager(bus, dtt, log)),
		regevents.NewRegistryHandler(envkinds.StorageRouter, envcomposite.NewManager(bus, dtt, log)),
		regevents.NewRegistryHandler(envkinds.Variable, envsvc.NewVariableManager(bus, dtt, log)),
		regevents.NewRegistryHandler(consumerKind, c),
	))
	require.NoError(t, err)
	t.Cleanup(func() { _ = router.Stop() })

	ops := make(registry.ChangeSet, 0, len(entries))
	for _, e := range entries {
		ops = append(ops, registry.Operation{Kind: registry.EntryCreate, Entry: e})
	}
	_, err = reg.Apply(ctx, ops)
	require.NoError(t, err)
	return &appliedEnv{ctx: ctx, reg: reg, env: envReg, consumer: c}
}

func appliedEntry(id string, kind registry.Kind, data map[string]any) registry.Entry {
	return registry.Entry{ID: registry.ParseID(id), Kind: kind, Data: payload.New(data)}
}

var (
	memoryStorage = appliedEntry("app:mem", envkinds.StorageMemory, map[string]any{})
	staticStorage = appliedEntry("app:defaults", envkinds.StorageStatic, map[string]any{"values": map[string]any{"PORT": "7000"}})
	portVariable  = appliedEntry("app:port", envkinds.Variable, map[string]any{"variable": "PORT", "storage": "app:mem", "default": "8000"})
	webConsumer   = appliedEntry("app:web", consumerKind, map[string]any{"addr": ":${env:PORT}"})
	otherConsumer = appliedEntry("app:other", consumerKind, map[string]any{"addr": ":9000"})
)

func TestSetAppliesEntriesThatReadTheVariableBeforeReturning(t *testing.T) {
	s := newAppliedEnv(t, memoryStorage, portVariable, webConsumer, otherConsumer)
	require.Equal(t, ":8000", s.consumer.addr("app:web"))
	base, err := s.reg.Current()
	require.NoError(t, err)

	require.NoError(t, s.env.Set(s.ctx, "PORT", "8080"))

	assert.Equal(t, ":8080", s.consumer.addr("app:web"))
	assert.Equal(t, 1, s.consumer.applications("app:other"), "an entry that reads no changed variable is left alone")
	current, err := s.reg.Current()
	require.NoError(t, err)
	assert.Equal(t, base.ID(), current.ID(), "a value change creates no registry version")
}

func TestSetOfTheValueAlreadyStoredAppliesNothing(t *testing.T) {
	s := newAppliedEnv(t, memoryStorage, portVariable, webConsumer)
	require.NoError(t, s.env.Set(s.ctx, "PORT", "8080"))
	require.Equal(t, 2, s.consumer.applications("app:web"))

	require.NoError(t, s.env.Set(s.ctx, "PORT", "8080"))
	assert.Equal(t, 2, s.consumer.applications("app:web"))
}

func TestSetThatAnEntryRefusesStoresNothing(t *testing.T) {
	// Ordered after app:web, so app:web takes the value before it is refused.
	refusing := appliedEntry("app:refusing", consumerKind, map[string]any{"addr": "${env:PORT}"})
	refusing.Meta = attrs.Bag{registry.TagDependsOn: []string{"app:web"}}
	s := newAppliedEnv(t, memoryStorage, portVariable, webConsumer)
	require.NoError(t, s.env.Set(s.ctx, "PORT", "8080"))
	_, err := s.reg.Apply(s.ctx, registry.ChangeSet{{Kind: registry.EntryCreate, Entry: refusing}})
	require.NoError(t, err)
	webApplied := s.consumer.applications("app:web")

	err = s.env.Set(s.ctx, "PORT", "refused")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "app:refusing", "the error names the entry that refused")
	assert.Contains(t, err.Error(), "address refused", "the error carries the entry's reason")

	value, err := s.env.Get(s.ctx, "PORT")
	require.NoError(t, err)
	assert.Equal(t, "8080", value, "the storage keeps the value the entries accepted")
	assert.Equal(t, ":8080", s.consumer.addr("app:web"))
	assert.Equal(t, "8080", s.consumer.addr("app:refusing"))
	assert.Greater(t, s.consumer.applications("app:web"), webApplied+1,
		"an entry that took the refused value is built again with the restored one")
}

func TestSetOfAValueTheStorageDidNotHoldIsRemovedWhenRefused(t *testing.T) {
	refusing := appliedEntry("app:refusing", consumerKind, map[string]any{"addr": "${env:PORT}"})
	s := newAppliedEnv(t, memoryStorage, portVariable, refusing)

	require.Error(t, s.env.Set(s.ctx, "PORT", "refused"))

	_, found, err := s.env.Lookup(s.ctx, "PORT")
	require.NoError(t, err)
	assert.False(t, found, "the storage holds no value again")
	assert.Equal(t, "8000", s.consumer.addr("app:refusing"))
}

func TestSetReachesVariablesThatReadTheKeyThroughARouter(t *testing.T) {
	router := appliedEntry("app:router", envkinds.StorageRouter, map[string]any{"storages": []any{"app:mem", "app:defaults"}})
	routed := appliedEntry("app:routed_port", envkinds.Variable, map[string]any{"variable": "PORT", "storage": "app:router"})
	byID := appliedEntry("app:api", consumerKind, map[string]any{"addr": ":${env:app:routed_port}"})
	s := newAppliedEnv(t, memoryStorage, staticStorage, router, routed, byID)
	require.Equal(t, ":7000", s.consumer.addr("app:api"), "the router falls back to the static storage")

	require.NoError(t, s.env.Set(s.ctx, "app:routed_port", "7100"))
	assert.Equal(t, ":7100", s.consumer.addr("app:api"))
}

func TestApplyOfAVariableAppliesItsReadersInTheSameTransition(t *testing.T) {
	s := newAppliedEnv(t, memoryStorage, staticStorage, portVariable, webConsumer, otherConsumer)

	moved := appliedEntry("app:port", envkinds.Variable, map[string]any{"variable": "PORT", "storage": "app:defaults"})
	v, err := s.reg.Apply(s.ctx, registry.ChangeSet{{Kind: registry.EntryUpdate, Entry: moved}})
	require.NoError(t, err)

	assert.Equal(t, ":7000", s.consumer.addr("app:web"))
	assert.Equal(t, 1, s.consumer.applications("app:other"))
	recorded, err := s.reg.History().Get(v)
	require.NoError(t, err)
	require.Len(t, recorded, 1)
	assert.Equal(t, portVariable.ID, recorded[0].Entry.ID)
}

func TestApplyOfAVariableThatAReaderRefusesKeepsTheOldDefinition(t *testing.T) {
	refusing := appliedEntry("app:refusing", consumerKind, map[string]any{"addr": "${env:PORT}"})
	refusing.Meta = attrs.Bag{registry.TagDependsOn: []string{"app:web"}}
	s := newAppliedEnv(t, memoryStorage, portVariable, webConsumer, refusing)

	changed := appliedEntry("app:port", envkinds.Variable, map[string]any{"variable": "PORT", "storage": "app:mem", "default": "refused"})
	_, err := s.reg.Apply(s.ctx, registry.ChangeSet{{Kind: registry.EntryUpdate, Entry: changed}})
	require.Error(t, err)

	value, err := s.env.Get(s.ctx, "PORT")
	require.NoError(t, err)
	assert.Equal(t, "8000", value, "the env registry keeps the old definition")
	assert.Equal(t, ":8000", s.consumer.addr("app:web"), "a reader that took the new definition is built again with the old one")
	stored, err := s.reg.GetEntry(portVariable.ID)
	require.NoError(t, err)
	assert.Equal(t, portVariable.Data.Data(), stored.Data.Data())
}

func TestApplyThatDeletesAVariableAppliesItsReadersAfterTheDelete(t *testing.T) {
	reader := appliedEntry("app:web", consumerKind, map[string]any{"addr": ":${env:PORT|5000}"})
	s := newAppliedEnv(t, memoryStorage, portVariable, reader)
	require.NoError(t, s.env.Set(s.ctx, "PORT", "8080"))
	require.Equal(t, ":8080", s.consumer.addr("app:web"))

	_, err := s.reg.Apply(s.ctx, registry.ChangeSet{{Kind: registry.EntryDelete, Entry: portVariable}})
	require.NoError(t, err)
	assert.Equal(t, ":5000", s.consumer.addr("app:web"), "the reader resolves PORT without the deleted variable")
}

func TestApplyThatRenamesAVariableAppliesReadersOfTheOldNameAfterTheRename(t *testing.T) {
	// The reader's ID sorts before the variable's, so only the rename orders it.
	reader := appliedEntry("app:a_web", consumerKind, map[string]any{"addr": ":${env:PORT|5000}"})
	listener := appliedEntry("app:listener", consumerKind, map[string]any{"addr": ":${env:LISTEN|6000}"})
	s := newAppliedEnv(t, memoryStorage, portVariable, reader, listener)
	require.NoError(t, s.env.Set(s.ctx, "PORT", "8080"))
	require.Equal(t, ":8080", s.consumer.addr("app:a_web"))
	require.Equal(t, ":6000", s.consumer.addr("app:listener"))

	renamed := appliedEntry("app:port", envkinds.Variable, map[string]any{"variable": "LISTEN", "storage": "app:mem", "default": "8000"})
	_, err := s.reg.Apply(s.ctx, registry.ChangeSet{{Kind: registry.EntryUpdate, Entry: renamed}})
	require.NoError(t, err)
	assert.Equal(t, ":5000", s.consumer.addr("app:a_web"), "no variable is named PORT any more")
	assert.Equal(t, ":8000", s.consumer.addr("app:listener"), "LISTEN reads the renamed variable")
}

func TestApplyBuildsAChangedReaderAfterTheRouterItReadsThrough(t *testing.T) {
	router := appliedEntry("app:router", envkinds.StorageRouter, map[string]any{"storages": []any{"app:mem", "app:defaults"}})
	routed := appliedEntry("app:routed", envkinds.Variable, map[string]any{"variable": "ROUTED", "storage": "app:router"})
	worker := appliedEntry("app:worker", consumerKind, map[string]any{"addr": ":${env:ROUTED}"})
	defaults := appliedEntry("app:defaults", envkinds.StorageStatic, map[string]any{"values": map[string]any{"ROUTED": "7000"}})
	s := newAppliedEnv(t, memoryStorage, defaults, router, routed, worker)
	require.Equal(t, ":7000", s.consumer.addr("app:worker"))

	changedDefaults := appliedEntry("app:defaults", envkinds.StorageStatic, map[string]any{"values": map[string]any{"ROUTED": "7100"}})
	changedWorker := appliedEntry("app:worker", consumerKind, map[string]any{"addr": ":${env:ROUTED}", "replicas": 2})
	_, err := s.reg.Apply(s.ctx, registry.ChangeSet{
		{Kind: registry.EntryUpdate, Entry: changedDefaults},
		{Kind: registry.EntryUpdate, Entry: changedWorker},
	})
	require.NoError(t, err)
	assert.Equal(t, ":7100", s.consumer.addr("app:worker"), "the worker reads through the router rebuilt with the changed storage")
}
