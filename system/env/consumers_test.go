// SPDX-License-Identifier: MPL-2.0

package env_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/wippyai/runtime/api/attrs"
	ctxapi "github.com/wippyai/runtime/api/context"
	envapi "github.com/wippyai/runtime/api/env"
	"github.com/wippyai/runtime/api/event"
	"github.com/wippyai/runtime/api/payload"
	"github.com/wippyai/runtime/api/registry"
	envsvc "github.com/wippyai/runtime/api/service/env"
	"github.com/wippyai/runtime/internal/version"
	envsvcimpl "github.com/wippyai/runtime/service/env"
	envfile "github.com/wippyai/runtime/service/env/file"
	envmem "github.com/wippyai/runtime/service/env/memory"
	entrycfg "github.com/wippyai/runtime/system/entry"
	sysenv "github.com/wippyai/runtime/system/env"
	"github.com/wippyai/runtime/system/eventbus"
	sysreg "github.com/wippyai/runtime/system/registry"
	regevents "github.com/wippyai/runtime/system/registry/events"
	historymem "github.com/wippyai/runtime/system/registry/history/memory"
	"github.com/wippyai/runtime/system/registry/runner"
	"github.com/wippyai/runtime/system/registry/topology"
	"go.uber.org/zap"
)

type testTranscoder struct{}

func (testTranscoder) Unmarshal(p payload.Payload, target any) error {
	if p == nil || p.Data() == nil {
		return nil
	}
	raw, err := json.Marshal(p.Data())
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, target)
}

func (testTranscoder) Transcode(p payload.Payload, _ payload.Format) (payload.Payload, error) {
	return p, nil
}

type consumerCfg struct {
	Value  string `json:"value,omitempty"`
	Second string `json:"second,omitempty"`
}

type consumerListener struct {
	dtt     payload.Transcoder
	values  map[registry.ID]consumerCfg
	adds    map[registry.ID]int
	updates map[registry.ID]int
	deletes map[registry.ID]int
	onAdd   func(ctx context.Context, entry registry.Entry, cfg *consumerCfg) error
	onUpd   func(ctx context.Context, entry registry.Entry, cfg *consumerCfg) error
	mu      sync.Mutex
}

func newConsumerListener() *consumerListener {
	return &consumerListener{
		dtt:     testTranscoder{},
		values:  make(map[registry.ID]consumerCfg),
		adds:    make(map[registry.ID]int),
		updates: make(map[registry.ID]int),
		deletes: make(map[registry.ID]int),
	}
}

func (l *consumerListener) Add(ctx context.Context, entry registry.Entry) error {
	cfg, err := entrycfg.DecodeEntryConfig[consumerCfg](ctx, l.dtt, entry)
	if err != nil {
		return err
	}
	l.mu.Lock()
	hook := l.onAdd
	l.mu.Unlock()
	if hook != nil {
		if err := hook(ctx, entry, cfg); err != nil {
			return err
		}
	}
	l.mu.Lock()
	l.values[entry.ID.Canonical()] = *cfg
	l.adds[entry.ID.Canonical()]++
	l.mu.Unlock()
	return nil
}

func (l *consumerListener) Update(ctx context.Context, entry registry.Entry) error {
	cfg, err := entrycfg.DecodeEntryConfig[consumerCfg](ctx, l.dtt, entry)
	if err != nil {
		return err
	}
	l.mu.Lock()
	hook := l.onUpd
	l.mu.Unlock()
	if hook != nil {
		if err := hook(ctx, entry, cfg); err != nil {
			return err
		}
	}
	l.mu.Lock()
	l.values[entry.ID.Canonical()] = *cfg
	l.updates[entry.ID.Canonical()]++
	l.mu.Unlock()
	return nil
}

func (l *consumerListener) Delete(_ context.Context, entry registry.Entry) error {
	l.mu.Lock()
	delete(l.values, entry.ID.Canonical())
	l.deletes[entry.ID.Canonical()]++
	l.mu.Unlock()
	return nil
}

func (l *consumerListener) get(id registry.ID) consumerCfg {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.values[id.Canonical()]
}

func (l *consumerListener) updateCount(id registry.ID) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.updates[id.Canonical()]
}

type countingStorage struct {
	inner envapi.Storage
	gets  atomic.Int64
}

func (s *countingStorage) Get(ctx context.Context, name string) (string, error) {
	s.gets.Add(1)
	return s.inner.Get(ctx, name)
}

func (s *countingStorage) Set(ctx context.Context, name, value string) error {
	return s.inner.Set(ctx, name, value)
}

func (s *countingStorage) Delete(ctx context.Context, name string) error {
	return s.inner.Delete(ctx, name)
}

func (s *countingStorage) List(ctx context.Context) (map[string]string, error) {
	return s.inner.List(ctx)
}

type testStack struct {
	ctx      context.Context
	bus      *eventbus.Bus
	reg      *sysreg.Reg
	envReg   *sysenv.Registry
	consumer *consumerListener
	router   *eventbus.EventRouter
}

func newTestStack(t *testing.T, extraHandlers ...eventbus.EventHandler) *testStack {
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

	resolver := topology.NewResolver()
	for _, pat := range []registry.DependencyPattern{
		{Path: "meta.depends_on", AllowWildcard: true},
		{Path: "data.storage"},
		{Path: "data.*_env", AllowWildcard: true},
	} {
		require.NoError(t, resolver.RegisterPattern(pat))
	}
	builder := topology.NewStateBuilder(zap.NewNop(), resolver)
	hist := historymem.New()

	dtt := testTranscoder{}
	consumer := newConsumerListener()
	varMgr := envsvcimpl.NewVariableManager(bus, dtt, zap.NewNop())
	memMgr := envmem.NewManager(bus, dtt, zap.NewNop())
	fileMgr := envfile.NewManager(bus, dtt, zap.NewNop())

	handlers := []eventbus.EventHandler{
		regevents.NewRegistryHandler("test.*", consumer),
		regevents.NewRegistryHandler(envsvc.Variable, varMgr),
		regevents.NewRegistryHandler(envsvc.StorageMemory, memMgr),
		regevents.NewRegistryHandler(envsvc.StorageFile, fileMgr),
	}
	handlers = append(handlers, extraHandlers...)

	var participants []string
	for _, h := range handlers {
		if tp, ok := h.(registry.TransactionParticipant); ok {
			if id := tp.RegistryTransactionParticipantID(); id != "" {
				participants = append(participants, id)
			}
		}
	}

	busRunner := runner.NewBusRunner(bus, zap.NewNop(), builder,
		runner.WithTransactionParticipants(func() []string { return participants }),
	)
	reg := sysreg.NewRegistry(hist, busRunner, builder, resolver, zap.NewNop())

	envReg := sysenv.NewRegistry(bus, zap.NewNop(), sysenv.WithEntrySettler(reg))
	reg.SetStaleEntrySource(envReg)
	ctx = envapi.WithRegistry(ctx, envReg)

	require.NoError(t, envReg.Start(ctx))
	t.Cleanup(func() { _ = envReg.Stop() })

	router, err := eventbus.StartRouter(ctx, bus, eventbus.WithHandlers(handlers...))
	require.NoError(t, err)
	t.Cleanup(func() { _ = router.Stop() })

	return &testStack{
		ctx:      ctx,
		bus:      bus,
		reg:      reg,
		envReg:   envReg,
		consumer: consumer,
		router:   router,
	}
}

func TestEnvSet_IdleRegistryReadYourWritesAndSameValueNoop(t *testing.T) {
	st := newTestStack(t)

	storageID := registry.NewID("cfg", "mem")
	st.envReg.RegisterStorage(storageID, envmem.NewStorage(nil))
	require.NoError(t, st.envReg.RegisterVariable(envapi.Variable{
		ID:        registry.NewID("cfg", "api_key"),
		Name:      "API_KEY",
		StorageID: storageID,
	}))

	consumerID := registry.NewID("app", "client")
	_, err := st.reg.Apply(st.ctx, registry.ChangeSet{
		{
			Kind: registry.EntryCreate,
			Entry: registry.Entry{
				ID:   consumerID,
				Kind: "test.client",
				Data: payload.New(map[string]any{"value_env": "API_KEY"}),
			},
		},
	})
	require.NoError(t, err)
	assert.Equal(t, "", st.consumer.get(consumerID).Value)
	assert.Equal(t, 0, st.consumer.updateCount(consumerID))

	// Read-your-writes: consumer holds the new value immediately when Set returns.
	require.NoError(t, st.envReg.Set(st.ctx, "API_KEY", "k1"))
	assert.Equal(t, "k1", st.consumer.get(consumerID).Value)
	assert.Equal(t, 1, st.consumer.updateCount(consumerID))

	// Same value must not trigger another refresh.
	require.NoError(t, st.envReg.Set(st.ctx, "API_KEY", "k1"))
	assert.Equal(t, 1, st.consumer.updateCount(consumerID))

	// New value triggers exactly one more refresh.
	require.NoError(t, st.envReg.Set(st.ctx, "API_KEY", "k2"))
	assert.Equal(t, "k2", st.consumer.get(consumerID).Value)
	assert.Equal(t, 2, st.consumer.updateCount(consumerID))
}

func TestEnvSet_IdleRegistryReturnsTypedErrorOnRejectAndStaysUsable(t *testing.T) {
	st := newTestStack(t)

	storageID := registry.NewID("cfg", "mem")
	st.envReg.RegisterStorage(storageID, envmem.NewStorage(nil))
	require.NoError(t, st.envReg.RegisterVariable(envapi.Variable{
		ID:        registry.NewID("cfg", "api_key"),
		Name:      "API_KEY",
		StorageID: storageID,
	}))
	require.NoError(t, st.envReg.Set(st.ctx, "API_KEY", "good-1"))

	consumerID := registry.NewID("app", "client")
	st.consumer.onUpd = func(_ context.Context, _ registry.Entry, cfg *consumerCfg) error {
		if cfg.Value == "bad-val" {
			return errors.New("rejected bad value")
		}
		return nil
	}

	_, err := st.reg.Apply(st.ctx, registry.ChangeSet{
		{
			Kind: registry.EntryCreate,
			Entry: registry.Entry{
				ID:   consumerID,
				Kind: "test.client",
				Data: payload.New(map[string]any{"value": "${env:API_KEY}"}),
			},
		},
	})
	require.NoError(t, err)
	assert.Equal(t, "good-1", st.consumer.get(consumerID).Value)

	err = st.envReg.Set(st.ctx, "API_KEY", "bad-val")
	require.Error(t, err)

	var refreshErr *sysenv.EntryRefreshError
	require.ErrorAs(t, err, &refreshErr)
	assert.Equal(t, "API_KEY", refreshErr.Variable)
	assert.Contains(t, refreshErr.Entries, consumerID)
	assert.Contains(t, refreshErr.Error(), "stored")
	assert.Contains(t, refreshErr.Error(), consumerID.String())
	assert.Equal(t, true, refreshErr.Details().GetBool("stored", false))

	// Value was written to storage, while consumer kept its last accepted value.
	storedVal, getErr := st.envReg.Get(st.ctx, "API_KEY")
	require.NoError(t, getErr)
	assert.Equal(t, "bad-val", storedVal)
	assert.Equal(t, "good-1", st.consumer.get(consumerID).Value)

	// Drained dirty markers stay cleared: an unrelated transition succeeds.
	otherID := registry.NewID("app", "unrelated")
	_, err = st.reg.Apply(st.ctx, registry.ChangeSet{
		{
			Kind: registry.EntryCreate,
			Entry: registry.Entry{
				ID:   otherID,
				Kind: "test.other",
				Data: payload.New(map[string]any{"value": "ok"}),
			},
		},
	})
	require.NoError(t, err)

	// Next valid Set refreshes the consumer because its record still holds good-1.
	require.NoError(t, st.envReg.Set(st.ctx, "API_KEY", "good-2"))
	assert.Equal(t, "good-2", st.consumer.get(consumerID).Value)
}

func TestEnvSet_DuringRunningTransitionReturnsImmediatelyAndTransitionSettles(t *testing.T) {
	st := newTestStack(t)

	storageID := registry.NewID("cfg", "mem")
	st.envReg.RegisterStorage(storageID, envmem.NewStorage(nil))
	require.NoError(t, st.envReg.RegisterVariable(envapi.Variable{
		ID:        registry.NewID("cfg", "api_key"),
		Name:      "API_KEY",
		StorageID: storageID,
	}))

	consumerID := registry.NewID("app", "consumer")
	gateID := registry.NewID("app", "gate")
	_, err := st.reg.Apply(st.ctx, registry.ChangeSet{
		{
			Kind: registry.EntryCreate,
			Entry: registry.Entry{
				ID:   consumerID,
				Kind: "test.client",
				Data: payload.New(map[string]any{"value_env": "API_KEY"}),
			},
		},
	})
	require.NoError(t, err)

	inAdd := make(chan struct{})
	releaseAdd := make(chan struct{})
	st.consumer.onAdd = func(_ context.Context, entry registry.Entry, _ *consumerCfg) error {
		if entry.ID.Equal(gateID) {
			close(inAdd)
			<-releaseAdd
		}
		return nil
	}

	applyDone := make(chan error, 1)
	go func() {
		_, applyErr := st.reg.Apply(st.ctx, registry.ChangeSet{
			{
				Kind: registry.EntryCreate,
				Entry: registry.Entry{
					ID:   gateID,
					Kind: "test.gate",
					Data: payload.New(map[string]any{"value": "g"}),
				},
			},
		})
		applyDone <- applyErr
	}()

	<-inAdd

	// Set while transition holds applyMu must return nil immediately without blocking.
	setDone := make(chan error, 1)
	go func() {
		setDone <- st.envReg.Set(st.ctx, "API_KEY", "set-during-tx")
	}()

	select {
	case setErr := <-setDone:
		require.NoError(t, setErr)
	case <-time.After(time.Second):
		t.Fatal("env.Set blocked while a registry transition held applyMu")
	}

	close(releaseAdd)
	require.NoError(t, <-applyDone)

	// The running transition must have settled consumer before returning.
	assert.Equal(t, "set-during-tx", st.consumer.get(consumerID).Value)
}

func TestRecords_LifecycleUnresolvedAndPreciseDirtying(t *testing.T) {
	st := newTestStack(t)

	storageA := &countingStorage{inner: envmem.NewStorage(nil)}
	storageB := &countingStorage{inner: envmem.NewStorage(nil)}
	storageAID := registry.NewID("cfg", "mem_a")
	storageBID := registry.NewID("cfg", "mem_b")
	st.envReg.RegisterStorage(storageAID, storageA)
	st.envReg.RegisterStorage(storageBID, storageB)

	require.NoError(t, st.envReg.RegisterVariable(envapi.Variable{
		ID:        registry.NewID("cfg", "var_a"),
		Name:      "VAR_A",
		StorageID: storageAID,
	}))
	require.NoError(t, st.envReg.RegisterVariable(envapi.Variable{
		ID:        registry.NewID("cfg", "var_b"),
		Name:      "VAR_B",
		StorageID: storageBID,
	}))
	require.NoError(t, st.envReg.Set(st.ctx, "VAR_A", "a1"))
	require.NoError(t, st.envReg.Set(st.ctx, "VAR_B", "b1"))

	idA := registry.NewID("app", "cons_a")
	idB := registry.NewID("app", "cons_b")
	idLate := registry.NewID("app", "cons_late")

	// Dry-run decode without scope must not record any consumer.
	dryEntry := registry.Entry{
		ID:   registry.NewID("app", "dry"),
		Kind: "test.client",
		Data: payload.New(map[string]any{"value": "${env:VAR_A}"}),
	}
	dryCfg, err := entrycfg.DecodeEntryConfig[consumerCfg](st.ctx, testTranscoder{}, dryEntry)
	require.NoError(t, err)
	assert.Equal(t, "a1", dryCfg.Value)

	_, err = st.reg.Apply(st.ctx, registry.ChangeSet{
		{
			Kind: registry.EntryCreate,
			Entry: registry.Entry{
				ID:   idA,
				Kind: "test.client",
				Data: payload.New(map[string]any{"value": "${env:VAR_A}"}),
			},
		},
		{
			Kind: registry.EntryCreate,
			Entry: registry.Entry{
				ID:   idB,
				Kind: "test.client",
				Data: payload.New(map[string]any{"value": "${env:VAR_B}"}),
			},
		},
		{
			Kind: registry.EntryCreate,
			Entry: registry.Entry{
				ID:   idLate,
				Kind: "test.client",
				// LATE_VAR is unregistered at this point.
				Data: payload.New(map[string]any{"value": "${env:LATE_VAR|fallback}"}),
			},
		},
	})
	require.NoError(t, err)
	assert.Equal(t, "a1", st.consumer.get(idA).Value)
	assert.Equal(t, "b1", st.consumer.get(idB).Value)
	assert.Equal(t, "fallback", st.consumer.get(idLate).Value)

	// Precise dirtying: Set on VAR_A must not touch storageB at all.
	getsBBefore := storageB.gets.Load()
	require.NoError(t, st.envReg.Set(st.ctx, "VAR_A", "a2"))
	assert.Equal(t, "a2", st.consumer.get(idA).Value)
	assert.Equal(t, getsBBefore, storageB.gets.Load(), "Set on VAR_A must not re-read VAR_B's storage")
	assert.Equal(t, 0, st.consumer.updateCount(idB))

	// Unresolved name: registering LATE_VAR with a default refreshes idLate during the transition.
	_, err = st.reg.Apply(st.ctx, registry.ChangeSet{
		{
			Kind: registry.EntryCreate,
			Entry: registry.Entry{
				ID:   registry.NewID("cfg", "late_var"),
				Kind: envsvc.Variable,
				Data: payload.New(map[string]any{
					"variable": "LATE_VAR",
					"storage":  storageAID.String(),
					"default":  "late-default",
				}),
			},
		},
	})
	require.NoError(t, err)
	assert.Equal(t, "late-default", st.consumer.get(idLate).Value)

	// Setting LATE_VAR for the first time refreshes idLate again.
	require.NoError(t, st.envReg.Set(st.ctx, "LATE_VAR", "late-live"))
	assert.Equal(t, "late-live", st.consumer.get(idLate).Value)

	// Rejected update keeps previous record (idA still follows VAR_A).
	rejectNext := true
	st.consumer.onUpd = func(_ context.Context, entry registry.Entry, _ *consumerCfg) error {
		if entry.ID.Equal(idA) && rejectNext {
			rejectNext = false
			return errors.New("reject entry update")
		}
		return nil
	}
	_, err = st.reg.Apply(st.ctx, registry.ChangeSet{
		{
			Kind: registry.EntryUpdate,
			Entry: registry.Entry{
				ID:   idA,
				Kind: "test.client",
				Data: payload.New(map[string]any{"value": "literal"}),
			},
		},
	})
	require.Error(t, err)
	require.NoError(t, st.envReg.Set(st.ctx, "VAR_A", "a3"))
	assert.Equal(t, "a3", st.consumer.get(idA).Value)

	// Accepted update that drops VAR_A reference clears record; subsequent Set does not refresh idA.
	_, err = st.reg.Apply(st.ctx, registry.ChangeSet{
		{
			Kind: registry.EntryUpdate,
			Entry: registry.Entry{
				ID:   idA,
				Kind: "test.client",
				Data: payload.New(map[string]any{"value": "literal-now"}),
			},
		},
	})
	require.NoError(t, err)
	updatesBefore := st.consumer.updateCount(idA)
	require.NoError(t, st.envReg.Set(st.ctx, "VAR_A", "a4"))
	assert.Equal(t, updatesBefore, st.consumer.updateCount(idA))
	assert.Equal(t, "literal-now", st.consumer.get(idA).Value)

	// Delete forgets record for idB.
	_, err = st.reg.Apply(st.ctx, registry.ChangeSet{
		{
			Kind:  registry.EntryDelete,
			Entry: registry.Entry{ID: idB, Kind: "test.client"},
		},
	})
	require.NoError(t, err)
	getsBBefore = storageB.gets.Load()
	require.NoError(t, st.envReg.Set(st.ctx, "VAR_B", "b2"))
	assert.Equal(t, getsBBefore, storageB.gets.Load(), "deleted consumer must be forgotten and not re-checked")
}

func TestCascade_ChainAndDiamondSettleWithDependencyOrder(t *testing.T) {
	st := newTestStack(t)

	storageID := registry.NewID("cfg", "mem")
	varAID := registry.NewID("cfg", "var_a")
	varBID := registry.NewID("cfg", "var_b")
	varCID := registry.NewID("cfg", "var_c")
	consChainID := registry.NewID("app", "chain_c")
	consDiamondID := registry.NewID("app", "diamond_d")
	consTriangleID := registry.NewID("app", "triangle_d")

	_, err := st.reg.Apply(st.ctx, registry.ChangeSet{
		{
			Kind:  registry.EntryCreate,
			Entry: registry.Entry{ID: storageID, Kind: envsvc.StorageMemory, Data: payload.New(map[string]any{})},
		},
		{
			Kind: registry.EntryCreate,
			Entry: registry.Entry{
				ID:   varAID,
				Kind: envsvc.Variable,
				Data: payload.New(map[string]any{"variable": "A", "storage": storageID.String(), "default": "a0"}),
			},
		},
		{
			Kind: registry.EntryCreate,
			Entry: registry.Entry{
				ID:   varBID,
				Kind: envsvc.Variable,
				Data: payload.New(map[string]any{"variable": "B", "storage": storageID.String(), "default": "b-${env:A}"}),
			},
		},
		{
			Kind: registry.EntryCreate,
			Entry: registry.Entry{
				ID:   varCID,
				Kind: envsvc.Variable,
				Data: payload.New(map[string]any{"variable": "C", "storage": storageID.String(), "default": "c-${env:A}"}),
			},
		},
		{
			Kind: registry.EntryCreate,
			Entry: registry.Entry{
				ID:   consChainID,
				Kind: "test.client",
				Data: payload.New(map[string]any{"value": "${env:B}"}),
			},
		},
		{
			Kind: registry.EntryCreate,
			Entry: registry.Entry{
				ID:   consDiamondID,
				Kind: "test.client",
				Data: payload.New(map[string]any{"value": "${env:B}", "second": "${env:C}"}),
			},
		},
		{
			Kind: registry.EntryCreate,
			Entry: registry.Entry{
				ID:   consTriangleID,
				Kind: "test.client",
				Data: payload.New(map[string]any{"value": "${env:A}", "second": "${env:B}"}),
			},
		},
	})
	require.NoError(t, err)
	assert.Equal(t, "b-a0", st.consumer.get(consChainID).Value)
	assert.Equal(t, consumerCfg{Value: "b-a0", Second: "c-a0"}, st.consumer.get(consDiamondID))
	assert.Equal(t, consumerCfg{Value: "a0", Second: "b-a0"}, st.consumer.get(consTriangleID))

	chainBefore := st.consumer.updateCount(consChainID)
	diamondBefore := st.consumer.updateCount(consDiamondID)
	triangleBefore := st.consumer.updateCount(consTriangleID)

	require.NoError(t, st.envReg.Set(st.ctx, "A", "a1"))

	assert.Equal(t, "b-a1", st.consumer.get(consChainID).Value)
	assert.Equal(t, consumerCfg{Value: "b-a1", Second: "c-a1"}, st.consumer.get(consDiamondID))
	assert.Equal(t, consumerCfg{Value: "a1", Second: "b-a1"}, st.consumer.get(consTriangleID))

	// Dependency sorting updates B and C before D, so each consumer updates exactly once.
	assert.Equal(t, chainBefore+1, st.consumer.updateCount(consChainID))
	assert.Equal(t, diamondBefore+1, st.consumer.updateCount(consDiamondID))
	assert.Equal(t, triangleBefore+1, st.consumer.updateCount(consTriangleID))
}

func TestCascade_DivergingCycleAndSelfMutatingHandlerStopAndStayUsable(t *testing.T) {
	t.Run("self-mutating handler", func(t *testing.T) {
		st := newTestStack(t)
		storageID := registry.NewID("cfg", "mem")
		st.envReg.RegisterStorage(storageID, envmem.NewStorage(nil))
		require.NoError(t, st.envReg.RegisterVariable(envapi.Variable{
			ID:        registry.NewID("cfg", "loop_var"),
			Name:      "LOOP_VAR",
			StorageID: storageID,
		}))
		require.NoError(t, st.envReg.Set(st.ctx, "LOOP_VAR", "v0"))

		selfID := registry.NewID("app", "self_mutator")
		var counter atomic.Int32
		st.consumer.onUpd = func(ctx context.Context, entry registry.Entry, _ *consumerCfg) error {
			if entry.ID.Equal(selfID) {
				n := counter.Add(1)
				return st.envReg.Set(ctx, "LOOP_VAR", fmt.Sprintf("v-%d", n))
			}
			return nil
		}

		_, err := st.reg.Apply(st.ctx, registry.ChangeSet{
			{
				Kind: registry.EntryCreate,
				Entry: registry.Entry{
					ID:   selfID,
					Kind: "test.client",
					Data: payload.New(map[string]any{"value": "${env:LOOP_VAR}"}),
				},
			},
		})
		require.NoError(t, err)

		err = st.envReg.Set(st.ctx, "LOOP_VAR", "trigger")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "did not converge")
		assert.Contains(t, err.Error(), selfID.String())
		assert.Contains(t, err.Error(), "LOOP_VAR")

		// Registry remains usable for an unrelated transition.
		_, err = st.reg.Apply(st.ctx, registry.ChangeSet{
			{
				Kind: registry.EntryCreate,
				Entry: registry.Entry{
					ID:   registry.NewID("app", "healthy"),
					Kind: "test.other",
					Data: payload.New(map[string]any{"value": "ok"}),
				},
			},
		})
		require.NoError(t, err)
	})

	t.Run("two-entry diverging cycle", func(t *testing.T) {
		st := newTestStack(t)
		storageID := registry.NewID("cfg", "mem")
		st.envReg.RegisterStorage(storageID, envmem.NewStorage(nil))
		require.NoError(t, st.envReg.RegisterVariable(envapi.Variable{
			ID:        registry.NewID("cfg", "var_x"),
			Name:      "VAR_X",
			StorageID: storageID,
		}))
		require.NoError(t, st.envReg.RegisterVariable(envapi.Variable{
			ID:        registry.NewID("cfg", "var_y"),
			Name:      "VAR_Y",
			StorageID: storageID,
		}))
		require.NoError(t, st.envReg.Set(st.ctx, "VAR_X", "x0"))
		require.NoError(t, st.envReg.Set(st.ctx, "VAR_Y", "y0"))

		idX := registry.NewID("app", "node_x")
		idY := registry.NewID("app", "node_y")
		var step atomic.Int32
		st.consumer.onUpd = func(ctx context.Context, entry registry.Entry, _ *consumerCfg) error {
			n := step.Add(1)
			if entry.ID.Equal(idX) {
				return st.envReg.Set(ctx, "VAR_Y", fmt.Sprintf("y-%d", n))
			}
			if entry.ID.Equal(idY) {
				return st.envReg.Set(ctx, "VAR_X", fmt.Sprintf("x-%d", n))
			}
			return nil
		}

		_, err := st.reg.Apply(st.ctx, registry.ChangeSet{
			{
				Kind: registry.EntryCreate,
				Entry: registry.Entry{
					ID:   idX,
					Kind: "test.client",
					Data: payload.New(map[string]any{"value": "${env:VAR_X}"}),
				},
			},
			{
				Kind: registry.EntryCreate,
				Entry: registry.Entry{
					ID:   idY,
					Kind: "test.client",
					Data: payload.New(map[string]any{"value": "${env:VAR_Y}"}),
				},
			},
		})
		require.NoError(t, err)

		err = st.envReg.Set(st.ctx, "VAR_X", "kick")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "did not converge")
		assert.Contains(t, err.Error(), idX.String())
		assert.Contains(t, err.Error(), idY.String())
		assert.Contains(t, err.Error(), "VAR_X")
		assert.Contains(t, err.Error(), "VAR_Y")

		// Registry remains usable after cycle error.
		_, err = st.reg.Apply(st.ctx, registry.ChangeSet{
			{
				Kind: registry.EntryCreate,
				Entry: registry.Entry{
					ID:   registry.NewID("app", "after_cycle"),
					Kind: "test.other",
					Data: payload.New(map[string]any{"value": "ok"}),
				},
			},
		})
		require.NoError(t, err)
	})
}

func TestConcurrentSetAndTransitions_NoChangeLost(t *testing.T) {
	st := newTestStack(t)

	storageID := registry.NewID("cfg", "mem")
	st.envReg.RegisterStorage(storageID, envmem.NewStorage(nil))

	const numVars = 4
	varNames := make([]string, numVars)
	consumerIDs := make([]registry.ID, numVars)
	initCS := make(registry.ChangeSet, 0, numVars)
	for i := 0; i < numVars; i++ {
		varNames[i] = fmt.Sprintf("RACE_VAR_%d", i)
		require.NoError(t, st.envReg.RegisterVariable(envapi.Variable{
			ID:        registry.NewID("cfg", fmt.Sprintf("race_var_%d", i)),
			Name:      varNames[i],
			StorageID: storageID,
		}))
		require.NoError(t, st.envReg.Set(st.ctx, varNames[i], "init"))
		consumerIDs[i] = registry.NewID("app", fmt.Sprintf("race_consumer_%d", i))
		initCS = append(initCS, registry.Operation{
			Kind: registry.EntryCreate,
			Entry: registry.Entry{
				ID:   consumerIDs[i],
				Kind: "test.client",
				Data: payload.New(map[string]any{"value": fmt.Sprintf("${env:%s}", varNames[i])}),
			},
		})
	}
	_, err := st.reg.Apply(st.ctx, initCS)
	require.NoError(t, err)

	var wg sync.WaitGroup
	// Writers hammering env.Set concurrently.
	for i := 0; i < numVars; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for iter := 1; iter <= 25; iter++ {
				val := fmt.Sprintf("v-%d-%d", i, iter)
				assert.NoError(t, st.envReg.Set(st.ctx, varNames[i], val))
			}
		}()
	}

	// Concurrent registry Apply and ApplyOverlay transitions racing against env.Set.
	wg.Add(1)
	go func() {
		defer wg.Done()
		churnID := registry.NewID("app", "churn")
		_, applyErr := st.reg.Apply(st.ctx, registry.ChangeSet{
			{
				Kind: registry.EntryCreate,
				Entry: registry.Entry{
					ID:   churnID,
					Kind: "test.churn",
					Data: payload.New(map[string]any{"value": "0"}),
				},
			},
		})
		assert.NoError(t, applyErr)
		for iter := 1; iter <= 20; iter++ {
			_, applyErr = st.reg.Apply(st.ctx, registry.ChangeSet{
				{
					Kind: registry.EntryUpdate,
					Entry: registry.Entry{
						ID:   churnID,
						Kind: "test.churn",
						Data: payload.New(map[string]any{"value": fmt.Sprintf("%d", iter)}),
					},
				},
			})
			assert.NoError(t, applyErr)
		}
	}()

	wg.Add(1)
	go func() {
		defer wg.Done()
		overlayID := registry.NewID("live", "overlay_churn")
		gen, ovErr := st.reg.ApplyOverlay(st.ctx, "owner:race", 0, registry.ChangeSet{
			{
				Kind: registry.EntryCreate,
				Entry: registry.Entry{
					ID:   overlayID,
					Kind: "test.overlay",
					Data: payload.New(map[string]any{"value": "0"}),
				},
			},
		})
		assert.NoError(t, ovErr)
		for iter := 1; iter <= 15; iter++ {
			gen, ovErr = st.reg.ApplyOverlay(st.ctx, "owner:race", gen, registry.ChangeSet{
				{
					Kind: registry.EntryUpdate,
					Entry: registry.Entry{
						ID:   overlayID,
						Kind: "test.overlay",
						Data: payload.New(map[string]any{"value": fmt.Sprintf("%d", iter)}),
					},
				},
			})
			assert.NoError(t, ovErr)
		}
	}()

	wg.Wait()

	// Every consumer must hold the final value of its variable with zero lost updates.
	for i := 0; i < numVars; i++ {
		expected, err := st.envReg.Get(st.ctx, varNames[i])
		require.NoError(t, err)
		assert.Equal(t, fmt.Sprintf("v-%d-25", i), expected)
		assert.Equal(t, expected, st.consumer.get(consumerIDs[i]).Value,
			"consumer %s missed final value of %s", consumerIDs[i], varNames[i])
	}
}

func TestBootLoadState_StorageReadCost(t *testing.T) {
	st := newTestStack(t)

	// Backing file storage wrapped with a read counter to measure real file Get cost.
	envPath := filepath.Join(t.TempDir(), ".env")
	fileStore := envfile.NewStorage(envPath, true, 0644, 0755)
	const numVars = 20
	const numConsumers = 50
	for i := 0; i < numVars; i++ {
		require.NoError(t, fileStore.Set(st.ctx, fmt.Sprintf("BOOT_VAR_%02d", i), fmt.Sprintf("val-%02d", i)))
	}
	counted := &countingStorage{inner: fileStore}

	storageID := registry.NewID("cfg", "file_store")
	st.envReg.RegisterStorage(storageID, counted)

	baseline := make(registry.State, 0, numVars+numConsumers)
	for i := 0; i < numVars; i++ {
		baseline = append(baseline, registry.Entry{
			ID:   registry.NewID("cfg", fmt.Sprintf("boot_var_%02d", i)),
			Kind: envsvc.Variable,
			Data: payload.New(map[string]any{
				"variable": fmt.Sprintf("BOOT_VAR_%02d", i),
				"storage":  storageID.String(),
			}),
		})
	}
	for i := 0; i < numConsumers; i++ {
		varIdx := i % numVars
		baseline = append(baseline, registry.Entry{
			ID:   registry.NewID("app", fmt.Sprintf("boot_consumer_%02d", i)),
			Kind: "test.client",
			Meta: attrs.NewBagFrom(map[string]any{
				"depends_on": fmt.Sprintf("cfg:boot_var_%02d", varIdx),
			}),
			Data: payload.New(map[string]any{
				"value": fmt.Sprintf("${env:BOOT_VAR_%02d}", varIdx),
			}),
		})
	}

	counted.gets.Store(0)
	require.NoError(t, st.reg.LoadState(st.ctx, baseline, version.FromParent(nil, registry.RootVersion)))
	readsDuringBoot := counted.gets.Load()
	// Expect exactly 1 storage Get per consumer decode (50) and 0 extra reads at settle boundaries.
	assert.Equal(t, int64(numConsumers), readsDuringBoot,
		"boot LoadState should incur 1 storage read per reference during decode and 0 extra reads at settle boundaries")

	// A Set on 1 variable shared by multiple consumers reads storage only once for DrainStale
	// plus once per affected consumer decode (not for the other 19 variables).
	counted.gets.Store(0)
	require.NoError(t, st.envReg.Set(st.ctx, "BOOT_VAR_00", "updated-00"))
	readsOnSingleSet := counted.gets.Load()
	affectedConsumers := int64((numConsumers-1)/numVars + 1) // indices 0, 20, 40 -> 3 consumers
	assert.Equal(t, 1+affectedConsumers, readsOnSingleSet,
		"single Set should perform 1 deduplicated DrainStale Get plus 1 Get per affected consumer")
	assert.Equal(t, "updated-00", st.consumer.get(registry.NewID("app", "boot_consumer_00")).Value)
	assert.Equal(t, "updated-00", st.consumer.get(registry.NewID("app", "boot_consumer_20")).Value)
	assert.Equal(t, "updated-00", st.consumer.get(registry.NewID("app", "boot_consumer_40")).Value)
}
