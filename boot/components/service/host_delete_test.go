// SPDX-License-Identifier: MPL-2.0

package service_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/wippyai/runtime/api/attrs"
	ctxapi "github.com/wippyai/runtime/api/context"
	dispatcherapi "github.com/wippyai/runtime/api/dispatcher"
	"github.com/wippyai/runtime/api/event"
	"github.com/wippyai/runtime/api/payload"
	"github.com/wippyai/runtime/api/process"
	regapi "github.com/wippyai/runtime/api/registry"
	hostapi "github.com/wippyai/runtime/api/service/host"
	supervisorapi "github.com/wippyai/runtime/api/supervisor"
	bootpkg "github.com/wippyai/runtime/boot"
	"github.com/wippyai/runtime/internal/uniqid"
	"github.com/wippyai/runtime/service/host"
	"github.com/wippyai/runtime/system/eventbus"
	payloadsys "github.com/wippyai/runtime/system/payload"
	payloadjson "github.com/wippyai/runtime/system/payload/json"
	processsys "github.com/wippyai/runtime/system/process"
	"github.com/wippyai/runtime/system/registry"
	historymem "github.com/wippyai/runtime/system/registry/history/memory"
	"github.com/wippyai/runtime/system/registry/runner"
	regtop "github.com/wippyai/runtime/system/registry/topology"
	relaysys "github.com/wippyai/runtime/system/relay"
	"github.com/wippyai/runtime/system/supervisor"
	"go.uber.org/zap"
)

type noopCommandRegistry struct{}

func (*noopCommandRegistry) Get(dispatcherapi.CommandID) dispatcherapi.Handler { return nil }
func (*noopCommandRegistry) Has(dispatcherapi.CommandID) bool                  { return false }

type stepProcess struct {
	step func([]process.Event, *process.StepOutput) error
}

func (*stepProcess) Init(context.Context, string, payload.Payloads) error { return nil }
func (p *stepProcess) Step(events []process.Event, out *process.StepOutput) error {
	return p.step(events, out)
}
func (*stepProcess) Close() {}

type fixedFactory struct {
	proc process.Process
}

func (f *fixedFactory) Create(regapi.ID) (process.Process, *process.Meta, error) {
	return f.proc, nil, nil
}

type hookListener struct {
	onAdd    func(context.Context, regapi.Entry) error
	onDelete func(context.Context, regapi.Entry) error
}

func (l *hookListener) Add(ctx context.Context, entry regapi.Entry) error {
	if l.onAdd != nil {
		return l.onAdd(ctx, entry)
	}
	return nil
}

func (*hookListener) Update(context.Context, regapi.Entry) error { return nil }

func (l *hookListener) Delete(ctx context.Context, entry regapi.Entry) error {
	if l.onDelete != nil {
		return l.onDelete(ctx, entry)
	}
	return nil
}

func makeAutoStartHostEntry(id regapi.ID) regapi.Entry {
	return regapi.Entry{
		ID:   id,
		Kind: hostapi.Host,
		Meta: attrs.NewBag(),
		Data: payload.New(map[string]any{
			"host": map[string]any{
				"workers":          2,
				"queue_size":       64,
				"local_queue_size": 16,
			},
			"lifecycle": map[string]any{
				"auto_start": true,
			},
		}),
	}
}

func setupHostDeleteHarness(
	t *testing.T,
	factory process.Factory,
	extraKind regapi.Kind,
	extraListener regapi.EntryListener,
) (context.Context, *registry.Reg, *host.Manager, *supervisor.Supervisor) {
	t.Helper()

	logger := zap.NewNop()
	bus := eventbus.NewBus()
	t.Cleanup(bus.Stop)

	appCtx := ctxapi.NewAppContext()
	ctx := ctxapi.WithAppContext(context.Background(), appCtx)
	ctx = event.WithBus(ctx, bus)
	awaitSvc := eventbus.NewAwaitService(bus)
	require.NoError(t, awaitSvc.Start(ctx))
	t.Cleanup(func() { _ = awaitSvc.Stop() })
	ctx = event.WithAwaitService(ctx, awaitSvc)
	ctx = process.WithLifecycleRegistry(ctx, processsys.NewLifecycleRegistry())

	dtt := payloadsys.GlobalTranscoder()
	payloadjson.Register(dtt)

	nodeManager := relaysys.NewNodeManager(relaysys.NewNode("test-node"), bus, logger)
	require.NoError(t, nodeManager.Start(ctx))
	t.Cleanup(func() { _ = nodeManager.Stop() })

	handlers := bootpkg.NewHandlerRegistry()
	pidGen := uniqid.NewPIDGenerator(uniqid.NewGenerator(), "test-node")
	hostMgr := host.NewManager(bus, dtt, &noopCommandRegistry{}, factory, pidGen, logger)
	handlers.RegisterListener(hostapi.Host, hostMgr)
	if extraListener != nil {
		handlers.RegisterListener(extraKind, extraListener)
	}

	router, err := eventbus.StartRouter(ctx, bus, eventbus.WithHandlers(handlers.Handlers()...))
	require.NoError(t, err)
	t.Cleanup(func() { _ = router.Stop() })

	sup := supervisor.NewSupervisor(bus, logger)
	require.NoError(t, sup.Start(ctx))
	t.Cleanup(func() { _ = sup.Stop() })

	resolver := regtop.NewResolver()
	stateBuilder := regtop.NewStateBuilder(logger, resolver)
	br := runner.NewBusRunner(
		bus,
		logger,
		stateBuilder,
		runner.WithEventWaitTimeout(1500*time.Millisecond),
		runner.WithTransactionParticipants(handlers.TransactionParticipants),
		runner.WithKindHandlerCheck(handlers.HandlesKind),
	)
	reg := registry.NewRegistry(historymem.New(), br, stateBuilder, resolver, logger)

	head, err := reg.Current()
	require.NoError(t, err)
	require.NoError(t, reg.LoadState(ctx, nil, head))

	return ctx, reg, hostMgr, sup
}

// TestHostDelete_DoesNotDeadlockWithProcessReadingRegistry reproduces the
// AB-BA deadlock when deleting a process.host entry while a process running on
// that host reads the registry (e.g. registry.current_version / GetEntry)
// during the open registry transaction.
//
// ApplyPlan holds r.mu.Lock() across runner.Transition. If host.Manager.Delete
// synchronously calls h.Stop(ctx) before sending EntryAccept, scheduler.Stop
// waits forever for the worker goroutine blocked on r.mu.RLock(), causing
// BusRunner to time out with "event handler timeout" after event_wait_timeout.
// Delegating host shutdown to the supervisor via supervisor.ServiceRemove lets
// ApplyPlan commit and release r.mu before the supervisor stops the host.
func TestHostDelete_DoesNotDeadlockWithProcessReadingRegistry(t *testing.T) {
	stepEntered := make(chan struct{})
	triggerRegistryRead := make(chan struct{})
	registryReadReturned := make(chan struct{})

	var regRef atomic.Pointer[registry.Reg]
	proc := &stepProcess{
		step: func(_ []process.Event, out *process.StepOutput) error {
			close(stepEntered)
			<-triggerRegistryRead
			_, _ = regRef.Load().Current()
			close(registryReadReturned)
			out.Done(nil)
			return nil
		},
	}

	barrierListener := &hookListener{
		onDelete: func(_ context.Context, _ regapi.Entry) error {
			// Executed inside ApplyPlan while r.mu.Lock() is held, right before
			// the sibling process.host entry.delete is dispatched.
			close(triggerRegistryRead)
			time.Sleep(30 * time.Millisecond)
			return nil
		},
	}

	ctx, reg, hostMgr, sup := setupHostDeleteHarness(t, &fixedFactory{proc: proc}, "test.barrier", barrierListener)
	regRef.Store(reg)

	hostID := regapi.NewID("test.ext", "plugin_updates_host")
	barrierID := regapi.NewID("test.ext", "aa_barrier")

	// 1. Add host and barrier in a registry transaction.
	base, err := reg.Current()
	require.NoError(t, err)
	plan, err := reg.Plan(ctx, base, regapi.ChangeSet{
		{Kind: regapi.EntryCreate, Entry: makeAutoStartHostEntry(hostID)},
		{Kind: regapi.EntryCreate, Entry: regapi.Entry{ID: barrierID, Kind: "test.barrier", Meta: attrs.NewBag()}},
	})
	require.NoError(t, err)
	_, err = reg.ApplyPlan(ctx, plan)
	require.NoError(t, err)

	// Wait until the supervisor starts the host.
	require.Eventually(t, func() bool {
		state, stateErr := sup.GetState(hostID.String())
		return stateErr == nil && state.Status == supervisorapi.StatusRunning
	}, 2*time.Second, 10*time.Millisecond, "supervisor must start the process.host")

	h, ok := hostMgr.GetHost(hostID.String())
	require.True(t, ok)

	// Spawn a process on the host and wait until it is inside Step.
	_, err = h.Run(ctx, &process.Start{Source: regapi.NewID("test.ext", "plugin_updates")})
	require.NoError(t, err)
	select {
	case <-stepEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("process did not enter step")
	}

	// 2. Delete both entries in one registry transaction. The barrier entry is
	// deleted first (alphabetical order in the same namespace) so the process
	// blocks on reg.Current() (r.mu.RLock) while ApplyPlan holds r.mu.Lock().
	base, err = reg.Current()
	require.NoError(t, err)
	deletePlan, err := reg.Plan(ctx, base, regapi.ChangeSet{
		{Kind: regapi.EntryDelete, Entry: regapi.Entry{ID: barrierID, Kind: "test.barrier"}},
		{Kind: regapi.EntryDelete, Entry: regapi.Entry{ID: hostID, Kind: hostapi.Host}},
	})
	require.NoError(t, err)

	_, err = reg.ApplyPlan(ctx, deletePlan)
	require.NoError(t, err, "deleting process.host must not deadlock with a running process reading the registry")

	// Once ApplyPlan releases r.mu, the process unblocks and the supervisor
	// retires and stops the deleted host on commit.
	select {
	case <-registryReadReturned:
	case <-time.After(2 * time.Second):
		t.Fatal("process reading registry did not unblock after ApplyPlan returned")
	}

	require.Eventually(t, func() bool {
		_, stateErr := sup.GetState(hostID.String())
		return stateErr != nil
	}, 2*time.Second, 10*time.Millisecond, "supervisor must retire the deleted process.host on commit")
}

// TestHostDelete_RollbackPreservesRunningHost verifies that when a registry
// transaction deletes a process.host and a later operation rejects (causing
// rollback + TxDiscard), the host was not prematurely stopped during Delete.
func TestHostDelete_RollbackPreservesRunningHost(t *testing.T) {
	rejectOnDelete := atomic.Bool{}
	failListener := &hookListener{
		onDelete: func(_ context.Context, _ regapi.Entry) error {
			if rejectOnDelete.Load() {
				return errors.New("simulated downstream delete rejection")
			}
			return nil
		},
	}

	ctx, reg, hostMgr, sup := setupHostDeleteHarness(t, &fixedFactory{proc: &stepProcess{
		step: func(_ []process.Event, out *process.StepOutput) error {
			out.Done(nil)
			return nil
		},
	}}, "test.failer", failListener)

	hostID := regapi.NewID("test.ext", "aa_host")
	failerID := regapi.NewID("test.ext", "zz_failer")

	base, err := reg.Current()
	require.NoError(t, err)
	addPlan, err := reg.Plan(ctx, base, regapi.ChangeSet{
		{Kind: regapi.EntryCreate, Entry: makeAutoStartHostEntry(hostID)},
		{Kind: regapi.EntryCreate, Entry: regapi.Entry{ID: failerID, Kind: "test.failer", Meta: attrs.NewBag()}},
	})
	require.NoError(t, err)
	_, err = reg.ApplyPlan(ctx, addPlan)
	require.NoError(t, err)

	require.Eventually(t, func() bool {
		state, stateErr := sup.GetState(hostID.String())
		return stateErr == nil && state.Status == supervisorapi.StatusRunning
	}, 2*time.Second, 10*time.Millisecond)

	hBefore, ok := hostMgr.GetHost(hostID.String())
	require.True(t, ok)

	rejectOnDelete.Store(true)
	base, err = reg.Current()
	require.NoError(t, err)
	delPlan, err := reg.Plan(ctx, base, regapi.ChangeSet{
		{Kind: regapi.EntryDelete, Entry: regapi.Entry{ID: hostID, Kind: hostapi.Host}},
		{Kind: regapi.EntryDelete, Entry: regapi.Entry{ID: failerID, Kind: "test.failer"}},
	})
	require.NoError(t, err)
	_, err = reg.ApplyPlan(ctx, delPlan)
	require.Error(t, err)

	// The transaction was discarded: the supervisor never stopped the original host.
	_, runErr := hBefore.Run(ctx, &process.Start{Source: regapi.NewID("test.ext", "probe")})
	require.NoError(t, runErr, "discarded transaction must not have prematurely stopped the running host")
}
