// SPDX-License-Identifier: MPL-2.0

package host

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/wippyai/runtime/api/attrs"
	ctxapi "github.com/wippyai/runtime/api/context"
	"github.com/wippyai/runtime/api/payload"
	"github.com/wippyai/runtime/api/pid"
	"github.com/wippyai/runtime/api/process"
	"github.com/wippyai/runtime/api/registry"
	"github.com/wippyai/runtime/api/relay"
	"github.com/wippyai/runtime/api/runtime"
	secapi "github.com/wippyai/runtime/api/security"
	hostapi "github.com/wippyai/runtime/api/service/host"
	"github.com/wippyai/runtime/api/topology"
	"github.com/wippyai/runtime/internal/uniqid"
	relaysys "github.com/wippyai/runtime/system/relay"
	"github.com/wippyai/runtime/system/scheduler/actor"
	securitysys "github.com/wippyai/runtime/system/security"
	"go.uber.org/zap"
)

// --- Test Infrastructure ---

func newTestPIDGen() *uniqid.PIDGenerator {
	return uniqid.NewPIDGenerator(uniqid.NewGenerator(), "test-node")
}

func ctxWithAppContext() context.Context {
	appCtx := ctxapi.NewAppContext()
	return ctxapi.WithAppContext(context.Background(), appCtx)
}

func namedOptions(name string) attrs.Bag {
	options := attrs.NewBag()
	options.Set(process.ProcessNameKey, name)
	return options
}

// mockProcess implements process.Process for testing.
type mockProcess struct {
	initErr  error
	stepFunc func([]process.Event, *process.StepOutput) error
	closed   atomic.Bool
}

func (m *mockProcess) Init(_ context.Context, _ string, _ payload.Payloads) error {
	return m.initErr
}

func (m *mockProcess) Step(events []process.Event, out *process.StepOutput) error {
	if m.stepFunc != nil {
		return m.stepFunc(events, out)
	}
	out.Done(nil)
	return nil
}

func (m *mockProcess) Close() {
	m.closed.Store(true)
}

// mockFactory implements process.Factory for testing.
type mockFactory struct {
	proc   process.Process
	meta   *process.Meta
	err    error
	called atomic.Int32
}

func (f *mockFactory) Create(_ registry.ID) (process.Process, *process.Meta, error) {
	f.called.Add(1)
	if f.err != nil {
		return nil, nil, f.err
	}
	return f.proc, f.meta, nil
}

// mockPIDRegistry implements topology.PIDRegistry for testing.
type mockPIDRegistry struct {
	pids    map[string]pid.PID
	removed []pid.PID
	mu      sync.Mutex
}

func newMockPIDRegistry() *mockPIDRegistry {
	return &mockPIDRegistry{pids: make(map[string]pid.PID)}
}

func (r *mockPIDRegistry) Register(name string, p pid.PID) (pid.PID, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if existing, ok := r.pids[name]; ok {
		return existing, errors.New("name taken")
	}
	r.pids[name] = p
	return p, nil
}

func (r *mockPIDRegistry) Unregister(name string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, ok := r.pids[name]
	delete(r.pids, name)
	return ok
}

func (r *mockPIDRegistry) Lookup(name string) (pid.PID, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	p, ok := r.pids[name]
	return p, ok
}

func (r *mockPIDRegistry) Remove(p pid.PID) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.removed = append(r.removed, p)
}

// mockLifecycle implements process.Lifecycle for testing.
type mockLifecycle struct {
	onStartErr  error
	onStartFunc func(context.Context, pid.PID, process.Process)
	onComplete  func(context.Context, pid.PID, *runtime.Result)
}

func (m *mockLifecycle) OnStart(ctx context.Context, p pid.PID, proc process.Process) error {
	if m.onStartFunc != nil {
		m.onStartFunc(ctx, p, proc)
	}
	return m.onStartErr
}

func (m *mockLifecycle) OnComplete(ctx context.Context, p pid.PID, result *runtime.Result) {
	if m.onComplete != nil {
		m.onComplete(ctx, p, result)
	}
}

// testHost creates a configured Host for testing.
type testHost struct {
	host      *Host
	scheduler *actor.Scheduler
	factory   *mockFactory
	pidReg    *mockPIDRegistry
	lifecycle *mockLifecycle
}

func newTestHost(opts ...func(*testHost)) *testHost {
	th := &testHost{
		factory:   &mockFactory{proc: &mockProcess{}},
		pidReg:    newMockPIDRegistry(),
		lifecycle: &mockLifecycle{},
	}

	for _, opt := range opts {
		opt(th)
	}

	th.scheduler = actor.NewScheduler(nil, actor.WithLifecycle(th.lifecycle))
	th.host = NewHost(
		registry.NewID("test", "host"),
		&hostapi.EntryConfig{},
		th.scheduler,
		th.factory,
		newTestPIDGen(),
		zap.NewNop(),
		WithPIDRegistry(th.pidReg),
	)

	return th
}

func (th *testHost) start(t *testing.T) {
	_, err := th.host.Start(ctxWithAppContext())
	require.NoError(t, err)
}

func (th *testHost) stop() {
	_ = th.host.Stop(context.Background())
}

// --- Host Construction Tests ---

func TestNewHost(t *testing.T) {
	id := registry.NewID("test", "host")
	cfg := &hostapi.EntryConfig{}
	scheduler := actor.NewScheduler(nil)
	factory := &mockFactory{proc: &mockProcess{}}
	pidGen := newTestPIDGen()
	logger := zap.NewNop()

	h := NewHost(id, cfg, scheduler, factory, pidGen, logger)

	assert.NotNil(t, h)
	assert.Equal(t, id, h.id)
	assert.Equal(t, cfg, h.cfg)
	assert.Equal(t, scheduler, h.scheduler)
	assert.Nil(t, h.pidReg)
}

func TestWithPIDRegistry(t *testing.T) {
	pidReg := newMockPIDRegistry()
	th := newTestHost(func(th *testHost) {
		th.pidReg = pidReg
	})

	assert.Equal(t, pidReg, th.host.pidReg)
}

// --- Host Start/Stop Tests ---

func TestHost_Start(t *testing.T) {
	th := newTestHost()

	ch, err := th.host.Start(ctxWithAppContext())
	require.NoError(t, err)
	assert.Nil(t, ch)
	assert.True(t, th.host.running.Load())

	th.stop()
}

func TestHost_StartAlreadyRunning(t *testing.T) {
	th := newTestHost()
	th.start(t)
	defer th.stop()

	_, err := th.host.Start(context.Background())
	assert.ErrorIs(t, err, ErrHostAlreadyRunning)
}

func TestHost_Stop(t *testing.T) {
	th := newTestHost()
	th.start(t)

	err := th.host.Stop(context.Background())
	require.NoError(t, err)

	assert.False(t, th.host.running.Load())
	assert.True(t, th.host.shutdown.Load())
}

func TestHost_StopNotRunning(t *testing.T) {
	th := newTestHost()

	err := th.host.Stop(context.Background())
	require.NoError(t, err)
	assert.False(t, th.host.running.Load())
	assert.True(t, th.host.shutdown.Load())

	_, err = th.host.Start(ctxWithAppContext())
	assert.ErrorIs(t, err, ErrHostShuttingDown)
}

func TestHost_StopIdempotent(t *testing.T) {
	th := newTestHost()
	th.start(t)

	err := th.host.Stop(context.Background())
	require.NoError(t, err)

	err = th.host.Stop(context.Background())
	assert.NoError(t, err)
}

// --- Host Run Tests ---

func TestHost_RunNotRunning(t *testing.T) {
	th := newTestHost()

	_, err := th.host.Run(context.Background(), &process.Start{
		Source: registry.NewID("test", "proc"),
	})

	assert.ErrorIs(t, err, ErrHostNotRunning)
}

func TestHost_RunShuttingDown(t *testing.T) {
	th := newTestHost()
	th.host.running.Store(true)
	th.host.shutdown.Store(true)

	_, err := th.host.Run(context.Background(), &process.Start{
		Source: registry.NewID("test", "proc"),
	})

	assert.ErrorIs(t, err, ErrHostShuttingDown)
}

func TestHost_RunFactoryError(t *testing.T) {
	factoryErr := errors.New("factory error")
	th := newTestHost(func(th *testHost) {
		th.factory.err = factoryErr
	})
	th.start(t)
	defer th.stop()

	_, err := th.host.Run(ctxWithAppContext(), &process.Start{
		Source: registry.NewID("test", "proc"),
	})

	assert.ErrorIs(t, err, factoryErr)
}

func TestHost_RunSuccess(t *testing.T) {
	th := newTestHost()
	th.start(t)
	defer th.stop()

	resultPID, err := th.host.Run(ctxWithAppContext(), &process.Start{
		Source: registry.NewID("test", "proc"),
	})

	require.NoError(t, err)
	assert.NotEqual(t, pid.PID{}, resultPID)
	assert.Equal(t, "test-node", resultPID.Node)
	assert.Equal(t, int32(1), th.factory.called.Load())
}

func TestHost_RunWithMeta(t *testing.T) {
	th := newTestHost(func(th *testHost) {
		th.factory.meta = &process.Meta{Method: "custom_method"}
	})
	th.start(t)
	defer th.stop()

	resultPID, err := th.host.Run(ctxWithAppContext(), &process.Start{
		Source: registry.NewID("test", "proc"),
	})

	require.NoError(t, err)
	assert.NotEqual(t, pid.PID{}, resultPID)
}

func TestHost_RunWithMessages(t *testing.T) {
	th := newTestHost()
	th.start(t)
	defer th.stop()

	messages := []*relay.Message{
		{Topic: "topic1", Payloads: payload.Payloads{}},
		{Topic: "topic2", Payloads: payload.Payloads{}},
	}

	resultPID, err := th.host.Run(ctxWithAppContext(), &process.Start{
		Source:   registry.NewID("test", "proc"),
		Messages: messages,
	})

	require.NoError(t, err)
	assert.NotEqual(t, pid.PID{}, resultPID)
}

// --- Spawn-or-Signal Tests ---

func TestHost_RunShortcutExistingProcess(t *testing.T) {
	existingPID := pid.PID{Node: "test", Host: "test:host", UniqID: "existing-123"}
	th := newTestHost()
	th.pidReg.pids["my-service"] = existingPID
	th.start(t)
	defer th.stop()

	resultPID, err := th.host.Run(ctxWithAppContext(), &process.Start{
		Source:  registry.NewID("test", "proc"),
		Options: namedOptions("my-service"),
	})

	require.NoError(t, err)
	assert.Equal(t, existingPID, resultPID)
	assert.Equal(t, int32(0), th.factory.called.Load()) // factory not called
}

func TestHostRunShortcutReleasesUnconsumedFrameAttachments(t *testing.T) {
	existingPID := pid.PID{Node: "test", Host: "test:host", UniqID: "existing-attachment"}
	th := newTestHost()
	th.pidReg.pids["my-service"] = existingPID
	th.start(t)
	defer th.stop()
	closed := 0
	attachment := &testHostAttachment{closed: &closed}

	resultPID, err := th.host.Run(ctxWithAppContext(), &process.Start{
		Source:  registry.NewID("test", "proc"),
		Options: namedOptions("my-service"),
		Context: []ctxapi.Pair{{Key: "attachment", Value: attachment}},
	})

	require.NoError(t, err)
	require.Equal(t, existingPID, resultPID)
	require.Equal(t, 1, closed)
}

type testHostAttachment struct {
	closed *int
	err    error
	once   sync.Once
}

func (a *testHostAttachment) release() error {
	a.once.Do(func() { *a.closed++ })
	return a.err
}
func (a *testHostAttachment) Close() error    { return a.release() }
func (a *testHostAttachment) Rollback() error { return a.release() }

func TestHostRunShortcutReportsAttachmentRollbackFailure(t *testing.T) {
	existingPID := pid.PID{Node: "test", Host: "test:host", UniqID: "existing-attachment-error"}
	th := newTestHost()
	th.pidReg.pids["my-service"] = existingPID
	th.start(t)
	defer th.stop()
	rollbackErr := errors.New("rollback failed")
	closed := 0

	resultPID, err := th.host.Run(ctxWithAppContext(), &process.Start{
		Source:  registry.NewID("test", "proc"),
		Options: namedOptions("my-service"),
		Context: []ctxapi.Pair{{Key: "attachment", Value: &testHostAttachment{
			closed: &closed, err: rollbackErr,
		}}},
	})

	require.Equal(t, existingPID, resultPID)
	require.ErrorIs(t, err, rollbackErr)
	require.Equal(t, 1, closed)
}

func TestHostHandleNameTakenRollsBackUnconsumedAttachments(t *testing.T) {
	th := newTestHost()
	closed := 0
	start := &process.Start{
		Options: namedOptions("contended-service"),
		Context: []ctxapi.Pair{{Key: "attachment", Value: &testHostAttachment{closed: &closed}}},
	}
	existingPID := pid.PID{Node: "test", Host: "test:host", UniqID: "winner"}

	resultPID, err := th.host.handleNameTaken(existingPID, start)
	require.NoError(t, err)
	require.Equal(t, existingPID, resultPID)
	require.Equal(t, 1, closed)
}

func TestHost_RunShortcutWithMessages(t *testing.T) {
	existingPID := pid.PID{Node: "test", Host: "test:host", UniqID: "existing-456"}
	th := newTestHost()
	th.pidReg.pids["my-service"] = existingPID
	th.start(t)
	defer th.stop()

	messages := []*relay.Message{{Topic: "hello"}}
	resultPID, err := th.host.Run(ctxWithAppContext(), &process.Start{
		Source:   registry.NewID("test", "proc"),
		Options:  namedOptions("my-service"),
		Messages: messages,
	})

	require.NoError(t, err)
	assert.Equal(t, existingPID, resultPID)
	assert.Equal(t, int32(0), th.factory.called.Load())
}

func TestHost_RunNameTakenAfterSpawn(t *testing.T) {
	existingPID := pid.PID{Node: "test", Host: "test:host", UniqID: "winner"}
	th := newTestHost(func(th *testHost) {
		th.lifecycle.onStartErr = topology.NameAlreadyRegisteredError(existingPID)
	})
	th.start(t)
	defer th.stop()

	resultPID, err := th.host.Run(ctxWithAppContext(), &process.Start{
		Source:  registry.NewID("test", "proc"),
		Options: namedOptions("contested-name"),
	})

	require.NoError(t, err)
	assert.Equal(t, existingPID, resultPID)
}

func TestHost_RunNameTakenWithMessages(t *testing.T) {
	existingPID := pid.PID{Node: "test", Host: "test:host", UniqID: "winner"}
	th := newTestHost(func(th *testHost) {
		th.lifecycle.onStartErr = topology.NameAlreadyRegisteredError(existingPID)
	})
	th.start(t)
	defer th.stop()

	messages := []*relay.Message{{Topic: "routed"}}
	resultPID, err := th.host.Run(ctxWithAppContext(), &process.Start{
		Source:   registry.NewID("test", "proc"),
		Options:  namedOptions("contested-name"),
		Messages: messages,
	})

	require.NoError(t, err)
	assert.Equal(t, existingPID, resultPID)
}

func TestHost_RunNoPIDRegistry(t *testing.T) {
	scheduler := actor.NewScheduler(nil)
	h := NewHost(
		registry.NewID("test", "host"),
		&hostapi.EntryConfig{},
		scheduler,
		&mockFactory{proc: &mockProcess{}},
		newTestPIDGen(),
		zap.NewNop(),
		// No WithPIDRegistry
	)

	_, err := h.Start(ctxWithAppContext())
	require.NoError(t, err)
	defer func() { _ = h.Stop(context.Background()) }()

	// Should not try shortcut without PIDRegistry
	resultPID, err := h.Run(ctxWithAppContext(), &process.Start{
		Source:  registry.NewID("test", "proc"),
		Options: namedOptions("my-service"),
	})

	require.NoError(t, err)
	assert.NotEqual(t, pid.PID{}, resultPID)
}

func TestHost_RunSchedulerError(t *testing.T) {
	schedulerErr := errors.New("scheduler submit failed")
	th := newTestHost(func(th *testHost) {
		th.lifecycle.onStartErr = schedulerErr
	})
	th.start(t)
	defer th.stop()

	_, err := th.host.Run(ctxWithAppContext(), &process.Start{
		Source: registry.NewID("test", "proc"),
	})

	assert.ErrorIs(t, err, schedulerErr)
}

func TestHost_RunNameTakenWithoutPID(t *testing.T) {
	// Edge case: ErrNameAlreadyRegistered but GetExistingPID fails
	th := newTestHost(func(th *testHost) {
		th.lifecycle.onStartErr = topology.ErrNameAlreadyRegistered
	})
	th.start(t)
	defer th.stop()

	_, err := th.host.Run(ctxWithAppContext(), &process.Start{
		Source:  registry.NewID("test", "proc"),
		Options: namedOptions("contested-name"),
	})

	// Should return the original error since we can't extract PID
	assert.ErrorIs(t, err, topology.ErrNameAlreadyRegistered)
}

func exclusiveOptions(name string) attrs.Bag {
	options := namedOptions(name)
	options.Set(process.ProcessNameConflictPolicyKey, process.NameConflictFail)
	return options
}

func TestHostRunFailPolicyRejectsRegisteredName(t *testing.T) {
	existingPID := pid.PID{Node: "test", Host: "test:host", UniqID: "holder"}
	th := newTestHost()
	th.pidReg.pids["my-service"] = existingPID
	th.start(t)
	defer th.stop()
	closed := 0

	resultPID, err := th.host.Run(ctxWithAppContext(), &process.Start{
		Source:  registry.NewID("test", "proc"),
		Options: exclusiveOptions("my-service"),
		Context: []ctxapi.Pair{{Key: "attachment", Value: &testHostAttachment{closed: &closed}}},
	})

	require.ErrorIs(t, err, topology.ErrNameAlreadyRegistered)
	require.ErrorContains(t, err, `"my-service"`)
	holder, ok := topology.GetExistingPID(err)
	require.True(t, ok)
	require.Equal(t, existingPID, holder)
	require.Equal(t, pid.PID{}, resultPID)
	require.Equal(t, int32(0), th.factory.called.Load())
	require.Equal(t, 1, closed)
}

func TestHostRunFailPolicyRejectsNameTakenAtSpawn(t *testing.T) {
	existingPID := pid.PID{Node: "test", Host: "test:host", UniqID: "winner"}
	th := newTestHost(func(th *testHost) {
		th.lifecycle.onStartErr = topology.NameAlreadyRegisteredError(existingPID)
	})
	th.start(t)
	defer th.stop()

	resultPID, err := th.host.Run(ctxWithAppContext(), &process.Start{
		Source:   registry.NewID("test", "proc"),
		Options:  exclusiveOptions("contested-name"),
		Messages: []*relay.Message{{Topic: "not-routed"}},
	})

	require.ErrorIs(t, err, topology.ErrNameAlreadyRegistered)
	require.ErrorContains(t, err, `"contested-name"`)
	holder, ok := topology.GetExistingPID(err)
	require.True(t, ok)
	require.Equal(t, existingPID, holder)
	require.Equal(t, pid.PID{}, resultPID)
}

func TestHostRunRejectsUnknownNameConflictPolicy(t *testing.T) {
	th := newTestHost()
	th.start(t)
	defer th.stop()
	options := namedOptions("my-service")
	options.Set(process.ProcessNameConflictPolicyKey, "replace")

	_, err := th.host.Run(ctxWithAppContext(), &process.Start{
		Source:  registry.NewID("test", "proc"),
		Options: options,
	})

	require.Error(t, err)
	require.Contains(t, err.Error(), "invalid process name conflict policy")
	require.Equal(t, int32(0), th.factory.called.Load())
}

// --- HandleNameTaken Tests ---

func TestHost_HandleNameTaken(t *testing.T) {
	th := newTestHost()

	existingPID := pid.PID{Node: "test", Host: "test:host", UniqID: "existing"}
	start := &process.Start{
		Options:  namedOptions("my-service"),
		Messages: []*relay.Message{{Topic: "test"}},
	}

	resultPID, err := th.host.handleNameTaken(existingPID, start)

	assert.NoError(t, err)
	assert.Equal(t, existingPID, resultPID)
}

func TestHost_HandleNameTakenNoMessages(t *testing.T) {
	th := newTestHost()

	existingPID := pid.PID{Node: "test", Host: "test:host", UniqID: "existing"}
	start := &process.Start{Options: namedOptions("my-service")}

	resultPID, err := th.host.handleNameTaken(existingPID, start)

	assert.NoError(t, err)
	assert.Equal(t, existingPID, resultPID)
}

// --- Send Tests ---

func TestHost_Send(t *testing.T) {
	th := newTestHost()
	th.start(t)
	defer th.stop()

	err := th.host.Send(&relay.Package{Target: pid.PID{}})
	// Error expected - process doesn't exist, but not shutdown error
	assert.NotErrorIs(t, err, ErrHostShuttingDown)
}

func TestHost_SendShuttingDown(t *testing.T) {
	th := newTestHost()
	th.start(t)
	th.stop()

	err := th.host.Send(&relay.Package{})
	assert.ErrorIs(t, err, ErrHostShuttingDown)
}

// --- Terminate Tests ---

func TestHost_Terminate(t *testing.T) {
	th := newTestHost()
	th.start(t)
	defer th.stop()

	err := th.host.Terminate(context.Background(), pid.PID{UniqID: "nonexistent"})
	assert.Error(t, err) // process doesn't exist
}

// --- PreparePID Tests ---

func TestHost_PreparePID_Generated(t *testing.T) {
	th := newTestHost()

	resultPID := th.host.preparePID(ctxWithAppContext(), &process.Start{
		Source: registry.NewID("test", "proc"),
	})

	assert.NotEqual(t, pid.PID{}, resultPID)
	assert.Equal(t, "test-node", resultPID.Node)
}

func TestHost_PreparePID_NilOptions(t *testing.T) {
	th := newTestHost()

	resultPID := th.host.preparePID(ctxWithAppContext(), &process.Start{
		Source:  registry.NewID("test", "proc"),
		Options: nil,
	})

	assert.NotEqual(t, pid.PID{}, resultPID)
	assert.Equal(t, "test-node", resultPID.Node)
}

// --- PrepareContext Tests ---

func TestHost_PrepareContext(t *testing.T) {
	th := newTestHost()
	th.start(t)
	defer th.stop()

	sourceID := registry.NewID("test", "proc")
	processID := pid.PID{Node: "test", Host: "test:host", UniqID: "proc-123"}
	opts := attrs.NewBag()
	opts.Set("custom_key", "custom_value")

	start := &process.Start{
		Source:  sourceID,
		Options: opts,
		Context: []ctxapi.Pair{
			{Key: "extra_key", Value: "extra_value"},
		},
	}

	ctx := th.host.prepareContext(ctxWithAppContext(), processID, start)

	fc := ctxapi.FrameFromContext(ctx)
	require.NotNil(t, fc)

	// Verify frame values
	idVal, ok := fc.Get(runtime.FrameIDKey)
	assert.True(t, ok)
	assert.Equal(t, sourceID, idVal)

	pidVal, ok := fc.Get(runtime.FramePIDKey)
	assert.True(t, ok)
	assert.Equal(t, processID, pidVal)

	optsVal, ok := fc.Get(runtime.FrameLifecycleOptionsKey)
	assert.True(t, ok)
	assert.Equal(t, opts, optsVal)

	extraVal, ok := fc.Get("extra_key")
	assert.True(t, ok)
	assert.Equal(t, "extra_value", extraVal)
}

func TestHost_PrepareContextEmptyContext(t *testing.T) {
	th := newTestHost()
	th.start(t)
	defer th.stop()

	start := &process.Start{
		Source: registry.NewID("test", "proc"),
	}

	ctx := th.host.prepareContext(ctxWithAppContext(), pid.PID{UniqID: "test"}, start)

	fc := ctxapi.FrameFromContext(ctx)
	require.NotNil(t, fc)
}

// --- Lifecycle Callback Tests ---

func TestHost_OnStart(t *testing.T) {
	th := newTestHost()

	err := th.host.OnStart(context.Background(), pid.PID{}, &mockProcess{})
	assert.NoError(t, err)
}

func TestHost_OnComplete(t *testing.T) {
	th := newTestHost()
	th.start(t)
	defer th.stop()

	// Create context with frame
	appCtx := ctxapi.NewAppContext()
	ctx := ctxapi.WithAppContext(context.Background(), appCtx)
	ctx, _ = ctxapi.OpenFrameContext(ctx)

	// Should not panic
	th.host.OnComplete(ctx, pid.PID{}, &runtime.Result{})
}

func TestHost_OnCompleteNoFrame(_ *testing.T) {
	th := newTestHost()

	// Should not panic with nil frame
	th.host.OnComplete(context.Background(), pid.PID{}, &runtime.Result{})
}

// --- SendMessages Tests ---

func TestHost_SendMessages(t *testing.T) {
	th := newTestHost()
	th.start(t)
	defer th.stop()

	target := pid.PID{Node: "test", Host: "test:host", UniqID: "target"}
	messages := []*relay.Message{
		{Topic: "topic1", Payloads: payload.Payloads{}},
		{Topic: "topic2", Payloads: payload.Payloads{}},
	}

	// Should not panic even if process doesn't exist
	th.host.sendMessages(target, messages)
}

func TestHost_SendMessagesEmpty(t *testing.T) {
	th := newTestHost()
	th.start(t)
	defer th.stop()

	target := pid.PID{Node: "test", Host: "test:host", UniqID: "target"}

	// Should not panic with empty messages
	th.host.sendMessages(target, nil)
}

type contextMessageProcess struct {
	ready     chan struct{}
	received  chan struct{}
	readyOnce sync.Once
	recvOnce  sync.Once
}

func (p *contextMessageProcess) Init(context.Context, string, payload.Payloads) error { return nil }

func (p *contextMessageProcess) Step(events []process.Event, out *process.StepOutput) error {
	p.readyOnce.Do(func() { close(p.ready) })
	for _, event := range events {
		if event.Type != process.EventMessage {
			continue
		}
		pkg, ok := event.Data.(*relay.Package)
		if !ok {
			continue
		}
		relay.ReleasePackage(pkg)
		p.recvOnce.Do(func() { close(p.received) })
		out.Done(nil)
		return nil
	}
	out.Idle()
	return nil
}

func (p *contextMessageProcess) Close() {}

func TestHostSendContextThroughLocalNode(t *testing.T) {
	th := newTestHost()
	th.start(t)
	defer th.stop()

	processID := pid.PID{Node: "test-node", Host: "test:host", UniqID: "context-send"}
	processID = processID.Precomputed()
	proc := &contextMessageProcess{ready: make(chan struct{}), received: make(chan struct{})}
	_, err := th.scheduler.Submit(context.Background(), processID, proc, "", nil)
	require.NoError(t, err)
	select {
	case <-proc.ready:
	case <-time.After(time.Second):
		t.Fatal("process did not reach idle state")
	}

	node := relaysys.NewNode("test-node")
	require.NoError(t, node.RegisterHost("test:host", th.host))
	pkg := relay.NewPackage(pid.PID{}, processID, "context", payload.New("value"))
	require.NoError(t, node.SendContext(context.Background(), pkg))
	select {
	case <-proc.received:
	case <-time.After(time.Second):
		t.Fatal("local host did not receive cancellable delivery")
	}
}

func TestHostSendContextRejectsUnknownAndCanceledDelivery(t *testing.T) {
	h := newTestHost()
	h.start(t)
	defer h.stop()

	unknown := relay.NewPackage(pid.PID{}, pid.PID{Host: "test:host", UniqID: "missing"}, "context", payload.New("value"))
	err := h.host.SendContext(context.Background(), unknown)
	require.ErrorIs(t, err, process.ErrProcessNotFound)
	relay.ReleasePackage(unknown)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	canceled := relay.NewPackage(pid.PID{}, pid.PID{Host: "test:host", UniqID: "missing"}, "context", payload.New("value"))
	err = h.host.SendContext(ctx, canceled)
	require.ErrorIs(t, err, context.Canceled)
	relay.ReleasePackage(canceled)
}

// --- Concurrent Operation Tests ---

func TestHost_ConcurrentRun(t *testing.T) {
	th := newTestHost()
	th.start(t)
	defer th.stop()

	const numGoroutines = 10
	var wg sync.WaitGroup
	errs := make(chan error, numGoroutines)

	for i := 0; i < numGoroutines; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := th.host.Run(ctxWithAppContext(), &process.Start{
				Source: registry.NewID("test", "proc"),
			})
			if err != nil {
				errs <- err
			}
		}()
	}

	wg.Wait()
	close(errs)

	for err := range errs {
		t.Errorf("unexpected error: %v", err)
	}
}

func TestHost_SequentialStartStop(_ *testing.T) {
	th := newTestHost()

	// Test sequential start/stop cycles
	for i := 0; i < 3; i++ {
		_, _ = th.host.Start(ctxWithAppContext())
		_ = th.host.Stop(context.Background())
	}
}

func TestHost_ConcurrentSend(t *testing.T) {
	th := newTestHost()
	th.start(t)
	defer th.stop()

	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = th.host.Send(&relay.Package{Target: pid.PID{UniqID: "test"}})
		}()
	}

	wg.Wait()
}

// --- Entry Security ---

type stubPolicy struct{ id registry.ID }

func (p stubPolicy) ID() registry.ID { return p.id }
func (p stubPolicy) Evaluate(_ secapi.Actor, _, _ string, _ attrs.Bag) secapi.Result {
	return secapi.Allow
}

type stubPolicyRegistry struct{ policy secapi.Policy }

func (r stubPolicyRegistry) GetPolicy(id registry.ID) (secapi.Policy, error) {
	if r.policy != nil && r.policy.ID() == id {
		return r.policy, nil
	}
	return nil, errors.New("policy not found")
}
func (r stubPolicyRegistry) GetPolicyGroup(registry.ID) (secapi.Scope, error) {
	return nil, errors.New("group not found")
}
func (r stubPolicyRegistry) ListGroups() []registry.ID   { return nil }
func (r stubPolicyRegistry) ListPolicies() []registry.ID { return nil }

func TestHost_RunAppliesEntrySecurity(t *testing.T) {
	entryPolicyID := registry.NewID("test", "entry_allow")
	launchPolicy := stubPolicy{id: registry.NewID("test", "launch_allow")}

	var gotActor secapi.Actor
	var gotScope secapi.Scope
	done := make(chan struct{})

	th := newTestHost(func(th *testHost) {
		th.factory.meta = &process.Meta{
			Security: &secapi.Config{
				Actor:    secapi.Actor{ID: "test:entry-actor"},
				Policies: []registry.ID{entryPolicyID},
			},
		}
		th.lifecycle.onStartFunc = func(ctx context.Context, _ pid.PID, _ process.Process) {
			gotActor, _ = secapi.GetActor(ctx)
			gotScope, _ = secapi.GetScope(ctx)
			close(done)
		}
	})
	ctx := secapi.WithRegistry(ctxWithAppContext(), stubPolicyRegistry{
		policy: stubPolicy{id: entryPolicyID},
	})
	_, err := th.host.Start(ctx)
	require.NoError(t, err)
	defer th.stop()

	_, err = th.host.Run(ctx, &process.Start{
		Source: registry.NewID("test", "proc"),
		Context: []ctxapi.Pair{
			secapi.ActorPair(secapi.Actor{ID: "test:launch-actor"}),
			secapi.ScopePair(securitysys.NewScope([]secapi.Policy{launchPolicy})),
		},
	})
	require.NoError(t, err)

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("process did not start")
	}
	assert.Equal(t, "test:entry-actor", gotActor.ID)
	require.NotNil(t, gotScope)
	assert.True(t, gotScope.Contains(entryPolicyID), "entry policy must be present")
	assert.True(t, gotScope.Contains(launchPolicy.ID()), "launch policy must be preserved")
}

func TestHost_Run_WorkerClassPlacement(t *testing.T) {
	t.Run("incompatible WASM spawn rejected and process closed", func(t *testing.T) {
		proc := &mockProcess{}
		factory := &mockFactory{
			proc: proc,
			meta: &process.Meta{WorkerClass: "wasm"},
		}
		th := newTestHost(func(h *testHost) {
			h.factory = factory
		})
		th.host.cfg = &hostapi.EntryConfig{
			HostConfig: hostapi.Config{WorkerClass: ""},
		}
		th.start(t)
		defer th.stop()

		runPID, err := th.host.Run(ctxWithAppContext(), &process.Start{
			Source: registry.NewID("test", "wasm_actor"),
		})
		require.Error(t, err)
		assert.Equal(t, pid.PID{}, runPID)
		assert.True(t, proc.closed.Load(), "process must be closed on mismatch")
		assert.Contains(t, err.Error(), "worker class mismatch")
	})

	t.Run("correctly classed spawn accepted", func(t *testing.T) {
		// Stay alive until host shutdown: a mock that immediately completes
		// may legitimately close before Run returns on a fast scheduler.
		proc := &mockProcess{stepFunc: func(_ []process.Event, out *process.StepOutput) error {
			out.Idle()
			return nil
		}}
		factory := &mockFactory{
			proc: proc,
			meta: &process.Meta{WorkerClass: "wasm"},
		}
		th := newTestHost(func(h *testHost) {
			h.factory = factory
		})
		th.host.cfg = &hostapi.EntryConfig{
			HostConfig: hostapi.Config{WorkerClass: "wasm"},
		}
		th.start(t)
		defer th.stop()

		runPID, err := th.host.Run(ctxWithAppContext(), &process.Start{
			Source: registry.NewID("test", "wasm_actor"),
		})
		require.NoError(t, err)
		defer func() { require.NoError(t, th.host.Terminate(context.Background(), runPID)) }()
		assert.NotEqual(t, pid.PID{}, runPID)
		assert.False(t, proc.closed.Load(), "process must not be closed on success")
	})

	t.Run("normal Lua unaffected on default host", func(t *testing.T) {
		// Stay alive until host shutdown: a mock that immediately completes
		// may legitimately close before Run returns on a fast scheduler.
		proc := &mockProcess{stepFunc: func(_ []process.Event, out *process.StepOutput) error {
			out.Idle()
			return nil
		}}
		factory := &mockFactory{
			proc: proc,
			meta: &process.Meta{WorkerClass: ""},
		}
		th := newTestHost(func(h *testHost) {
			h.factory = factory
		})
		th.host.cfg = &hostapi.EntryConfig{
			HostConfig: hostapi.Config{WorkerClass: ""},
		}
		th.start(t)
		defer th.stop()

		runPID, err := th.host.Run(ctxWithAppContext(), &process.Start{
			Source: registry.NewID("test", "lua_actor"),
		})
		require.NoError(t, err)
		defer func() { require.NoError(t, th.host.Terminate(context.Background(), runPID)) }()
		assert.NotEqual(t, pid.PID{}, runPID)
		assert.False(t, proc.closed.Load(), "process must not be closed on success")
	})

	t.Run("normal Lua rejected on WASM host and process closed", func(t *testing.T) {
		proc := &mockProcess{}
		factory := &mockFactory{
			proc: proc,
			meta: &process.Meta{WorkerClass: ""},
		}
		th := newTestHost(func(h *testHost) {
			h.factory = factory
		})
		th.host.cfg = &hostapi.EntryConfig{
			HostConfig: hostapi.Config{WorkerClass: "wasm"},
		}
		th.start(t)
		defer th.stop()

		runPID, err := th.host.Run(ctxWithAppContext(), &process.Start{
			Source: registry.NewID("test", "lua_actor"),
		})
		require.Error(t, err)
		assert.Equal(t, pid.PID{}, runPID)
		assert.True(t, proc.closed.Load(), "process must be closed on mismatch")
		assert.Contains(t, err.Error(), "worker class mismatch")
	})

	t.Run("malformed process class rejected and closed", func(t *testing.T) {
		proc := &mockProcess{}
		factory := &mockFactory{
			proc: proc,
			meta: &process.Meta{WorkerClass: "unsupported_class"},
		}
		th := newTestHost(func(h *testHost) {
			h.factory = factory
		})
		th.host.cfg = &hostapi.EntryConfig{
			HostConfig: hostapi.Config{WorkerClass: "wasm"},
		}
		th.start(t)
		defer th.stop()

		runPID, err := th.host.Run(ctxWithAppContext(), &process.Start{
			Source: registry.NewID("test", "unknown_actor"),
		})
		require.Error(t, err)
		assert.Equal(t, pid.PID{}, runPID)
		assert.True(t, proc.closed.Load(), "process must be closed on mismatch")
		assert.Contains(t, err.Error(), "worker class mismatch")
	})
}

// --- Interface Compliance ---

var _ process.Host = (*Host)(nil)
var _ topology.PIDRegistry = (*mockPIDRegistry)(nil)
var _ process.Lifecycle = (*mockLifecycle)(nil)

// drainingProcess waits after CANCEL for one more relay delivery, as a
// process does when its cleanup waits on a timer or a child exit.
type drainingProcess struct {
	cancelled chan struct{}
	once      sync.Once
}

func (p *drainingProcess) Init(context.Context, string, payload.Payloads) error { return nil }

func (p *drainingProcess) Step(events []process.Event, out *process.StepOutput) error {
	for _, event := range events {
		pkg, ok := event.Data.(*relay.Package)
		if event.Type != process.EventMessage || !ok {
			continue
		}
		for _, message := range pkg.Messages {
			switch message.Topic {
			case topology.TopicEvents:
				p.once.Do(func() { close(p.cancelled) })
			case "cleanup":
				relay.ReleasePackage(pkg)
				out.Done(nil)
				return nil
			}
		}
		relay.ReleasePackage(pkg)
	}
	out.Idle()
	return nil
}

func (p *drainingProcess) Close() {}

func TestHostStopDeliversToDrainingProcess(t *testing.T) {
	th := newTestHost()
	th.start(t)

	processID := pid.PID{Node: "test-node", Host: "test:host", UniqID: "draining"}
	processID = processID.Precomputed()
	proc := &drainingProcess{cancelled: make(chan struct{})}
	_, err := th.scheduler.Submit(context.Background(), processID, proc, "", nil)
	require.NoError(t, err)

	stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	stopped := make(chan error, 1)
	go func() { stopped <- th.host.Stop(stopCtx) }()

	select {
	case <-proc.cancelled:
	case <-time.After(time.Second):
		t.Fatal("process did not receive CANCEL")
	}
	// An overlapping, idempotent Stop must not close delivery while the first
	// call is still waiting for this process to finish cleanup.
	require.NoError(t, th.host.Stop(stopCtx))
	pkg := relay.NewPackage(pid.PID{}, processID, "cleanup", payload.New("tick"))
	require.NoError(t, th.host.Send(pkg), "a draining process must keep receiving deliveries")

	select {
	case err := <-stopped:
		require.NoError(t, err)
		require.NoError(t, stopCtx.Err(), "drain ran into the stop deadline")
	case <-time.After(6 * time.Second):
		t.Fatal("host drain did not complete")
	}

	late := relay.NewPackage(pid.PID{}, processID, "cleanup", payload.New("late"))
	require.ErrorIs(t, th.host.Send(late), ErrHostShuttingDown)
	relay.ReleasePackage(late)
}

func TestHost_RunRacingStartUsesStartedHost(t *testing.T) {
	th := newTestHost()
	defer th.stop()

	ran := make(chan error, 1)
	go func() {
		for {
			_, err := th.host.Run(ctxWithAppContext(), &process.Start{Source: registry.NewID("test", "proc")})
			if !errors.Is(err, ErrHostNotRunning) {
				ran <- err
				return
			}
		}
	}()
	th.start(t)

	select {
	case err := <-ran:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("Run never observed the started host")
	}
}
