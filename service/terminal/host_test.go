// SPDX-License-Identifier: MPL-2.0

package terminal

import (
	"context"
	"errors"
	"math"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	lua "github.com/wippyai/go-lua"
	"github.com/wippyai/runtime/api/attrs"
	ctxapi "github.com/wippyai/runtime/api/context"
	"github.com/wippyai/runtime/api/event"
	logapi "github.com/wippyai/runtime/api/logs"
	"github.com/wippyai/runtime/api/payload"
	"github.com/wippyai/runtime/api/pid"
	"github.com/wippyai/runtime/api/process"
	"github.com/wippyai/runtime/api/registry"
	"github.com/wippyai/runtime/api/relay"
	"github.com/wippyai/runtime/api/runtime"
	secapi "github.com/wippyai/runtime/api/security"
	terminalapi "github.com/wippyai/runtime/api/service/terminal"
	"github.com/wippyai/runtime/boot"
	"github.com/wippyai/runtime/internal/uniqid"
	"github.com/wippyai/runtime/system/logs"
	"github.com/wippyai/runtime/system/scheduler/actor"
	"go.uber.org/zap"
)

func newTestPIDGen() *uniqid.PIDGenerator {
	return uniqid.NewPIDGenerator(uniqid.NewGenerator(), "test-node")
}

func TestNewHost(t *testing.T) {
	id := registry.ID{NS: "test", Name: "host1"}
	cfg := &terminalapi.HostConfig{}
	factory := &mockFactory{}
	logCtrl := logs.NewConfigurator(nil, zap.NewNop())
	log := zap.NewNop()

	h := NewHost(id, cfg, nil, factory, logCtrl, log)

	assert.NotNil(t, h)
	assert.Equal(t, id, h.id)
	assert.Equal(t, cfg, h.cfg)
	assert.NotNil(t, h.statusCh)
	assert.NotNil(t, h.doneCh)
}

func TestHost_Done(t *testing.T) {
	id := registry.ID{NS: "test", Name: "host1"}
	cfg := &terminalapi.HostConfig{}
	factory := &mockFactory{}
	logCtrl := logs.NewConfigurator(nil, zap.NewNop())
	log := zap.NewNop()

	h := NewHost(id, cfg, nil, factory, logCtrl, log)

	done := h.Done()
	assert.NotNil(t, done)

	select {
	case <-done:
		t.Fatal("done channel should not be closed initially")
	default:
	}
}

func TestHost_StartStop(t *testing.T) {
	id := registry.ID{NS: "test", Name: "host1"}
	cfg := &terminalapi.HostConfig{}
	factory := &mockFactory{}
	logCtrl := logs.NewConfigurator(nil, zap.NewNop())
	log := zap.NewNop()

	scheduler := actor.NewScheduler(&mockCommandRegistry{},
		actor.WithWorkers(1),
	)

	h := NewHost(id, cfg, scheduler, factory, logCtrl, log)

	statusCh, err := h.Start(context.Background())
	require.NoError(t, err)
	assert.NotNil(t, statusCh)
	assert.True(t, h.running.Load())

	err = h.Stop(context.Background())
	require.NoError(t, err)
	assert.False(t, h.running.Load())
}

func TestHost_HideLogsStopsAfterRunContextCanceled(t *testing.T) {
	runCtx, cancelRun := context.WithCancel(context.Background())
	ctx, err := boot.NewBootstrapContextWithParent(runCtx, zap.NewNop(), nil)
	require.NoError(t, err)
	require.NoError(t, boot.StartRuntimeServices(ctx))
	t.Cleanup(func() { require.NoError(t, boot.StopRuntimeServices(context.WithoutCancel(ctx))) })

	logCtrl := logs.NewConfigurator(event.GetBus(ctx), zap.NewNop())
	require.NoError(t, logCtrl.EnableTemporaryConfig(ctx, logapi.Config{StreamToEvents: true}))
	h := NewHost(registry.ID{NS: "test", Name: "host"}, &terminalapi.HostConfig{HideLogs: true},
		actor.NewScheduler(&mockCommandRegistry{}, actor.WithWorkers(1)), &mockFactory{}, logCtrl, zap.NewNop())
	_, err = h.Start(ctx)
	require.NoError(t, err)
	cancelRun()

	shutdownCtx, cancelShutdown := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	defer cancelShutdown()
	result := make(chan error, 1)
	go func() { result <- h.Stop(shutdownCtx) }()
	select {
	case err := <-result:
		require.NoError(t, err)
	case <-time.After(500 * time.Millisecond):
		cancelShutdown()
		<-result
		t.Fatal("terminal host waited for log configuration during shutdown")
	}
}

func TestHost_StartTwice(t *testing.T) {
	id := registry.ID{NS: "test", Name: "host1"}
	cfg := &terminalapi.HostConfig{}
	factory := &mockFactory{}
	logCtrl := logs.NewConfigurator(nil, zap.NewNop())
	log := zap.NewNop()

	scheduler := actor.NewScheduler(&mockCommandRegistry{},
		actor.WithWorkers(1),
	)

	h := NewHost(id, cfg, scheduler, factory, logCtrl, log)

	_, err := h.Start(context.Background())
	require.NoError(t, err)

	_, err = h.Start(context.Background())
	require.Error(t, err)

	_ = h.Stop(context.Background())
}

func TestHost_StopNotRunning(t *testing.T) {
	id := registry.ID{NS: "test", Name: "host1"}
	cfg := &terminalapi.HostConfig{}
	factory := &mockFactory{}
	logCtrl := logs.NewConfigurator(nil, zap.NewNop())
	log := zap.NewNop()

	h := NewHost(id, cfg, nil, factory, logCtrl, log)

	err := h.Stop(context.Background())
	require.NoError(t, err)
}

func TestHost_StopTwice_NoPanic(t *testing.T) {
	id := registry.ID{NS: "test", Name: "host1"}
	cfg := &terminalapi.HostConfig{}
	factory := &mockFactory{}
	logCtrl := logs.NewConfigurator(nil, zap.NewNop())
	log := zap.NewNop()

	scheduler := actor.NewScheduler(&mockCommandRegistry{},
		actor.WithWorkers(1),
	)

	h := NewHost(id, cfg, scheduler, factory, logCtrl, log)

	_, err := h.Start(context.Background())
	require.NoError(t, err)

	err = h.Stop(context.Background())
	require.NoError(t, err)

	assert.NotPanics(t, func() {
		err = h.Stop(context.Background())
	})
	require.NoError(t, err)
}

func TestHost_StopConcurrent_NoPanic(t *testing.T) {
	id := registry.ID{NS: "test", Name: "host1"}
	cfg := &terminalapi.HostConfig{}
	factory := &mockFactory{}
	logCtrl := logs.NewConfigurator(nil, zap.NewNop())
	log := zap.NewNop()

	scheduler := actor.NewScheduler(&mockCommandRegistry{},
		actor.WithWorkers(1),
	)

	h := NewHost(id, cfg, scheduler, factory, logCtrl, log)

	_, err := h.Start(context.Background())
	require.NoError(t, err)

	const stopCalls = 8
	errCh := make(chan error, stopCalls)
	var wg sync.WaitGroup
	wg.Add(stopCalls)

	for i := 0; i < stopCalls; i++ {
		go func() {
			defer wg.Done()
			errCh <- h.Stop(context.Background())
		}()
	}

	wg.Wait()
	close(errCh)

	for stopErr := range errCh {
		require.NoError(t, stopErr)
	}
}

func TestHost_StartStopRestartStop_NoPanic(t *testing.T) {
	id := registry.ID{NS: "test", Name: "host1"}
	cfg := &terminalapi.HostConfig{}
	factory := &mockFactory{}
	logCtrl := logs.NewConfigurator(nil, zap.NewNop())
	log := zap.NewNop()

	scheduler := actor.NewScheduler(&mockCommandRegistry{},
		actor.WithWorkers(1),
	)

	h := NewHost(id, cfg, scheduler, factory, logCtrl, log)

	_, err := h.Start(context.Background())
	require.NoError(t, err)
	require.NoError(t, h.Stop(context.Background()))

	_, err = h.Start(context.Background())
	require.NoError(t, err)

	assert.NotPanics(t, func() {
		err = h.Stop(context.Background())
	})
	require.NoError(t, err)
}

func TestHost_Run_NotRunning(t *testing.T) {
	id := registry.ID{NS: "test", Name: "host1"}
	cfg := &terminalapi.HostConfig{}
	factory := &mockFactory{}
	logCtrl := logs.NewConfigurator(nil, zap.NewNop())
	log := zap.NewNop()

	h := NewHost(id, cfg, nil, factory, logCtrl, log)

	_, err := h.Run(context.Background(), &process.Start{
		Source: registry.ID{NS: "test", Name: "process"},
	})
	require.Error(t, err)
	assert.Equal(t, ErrHostNotRunning, err)
}

func TestHost_Run_ShuttingDown(t *testing.T) {
	id := registry.ID{NS: "test", Name: "host1"}
	cfg := &terminalapi.HostConfig{}
	factory := &mockFactory{}
	logCtrl := logs.NewConfigurator(nil, zap.NewNop())
	log := zap.NewNop()

	scheduler := actor.NewScheduler(&mockCommandRegistry{},
		actor.WithWorkers(1),
	)

	h := NewHost(id, cfg, scheduler, factory, logCtrl, log)
	_, _ = h.Start(context.Background())
	h.shutdown.Store(true)

	_, err := h.Run(context.Background(), &process.Start{
		Source: registry.ID{NS: "test", Name: "process"},
	})
	require.Error(t, err)

	h.shutdown.Store(false)
	_ = h.Stop(context.Background())
}

type securityCaptureProcess struct {
	actor chan secapi.Actor
}

func (p *securityCaptureProcess) Init(ctx context.Context, _ string, _ payload.Payloads) error {
	actor, _ := secapi.GetActor(ctx)
	p.actor <- actor
	return nil
}

func (*securityCaptureProcess) Step([]process.Event, *process.StepOutput) error { return nil }
func (*securityCaptureProcess) Close()                                          {}

type securityFactory struct {
	proc process.Process
	meta *process.Meta
}

func (f securityFactory) Create(registry.ID) (process.Process, *process.Meta, error) {
	return f.proc, f.meta, nil
}

func TestHost_RunAppliesEntrySecurity(t *testing.T) {
	actorCh := make(chan secapi.Actor, 1)
	factory := securityFactory{
		proc: &securityCaptureProcess{actor: actorCh},
		meta: &process.Meta{Security: &secapi.Config{
			Actor: secapi.Actor{ID: "test:entry-actor"},
		}},
	}
	scheduler := actor.NewScheduler(&mockCommandRegistry{}, actor.WithWorkers(1))
	h := NewHost(
		registry.NewID("test", "host"),
		&terminalapi.HostConfig{},
		scheduler,
		factory,
		logs.NewConfigurator(nil, zap.NewNop()),
		zap.NewNop(),
	)
	ctx := process.WithPIDGenerator(ctxapi.NewRootContext(), newTestPIDGen())
	_, err := h.Start(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, h.Stop(context.Background())) })

	_, err = h.Run(ctx, &process.Start{
		Source: registry.NewID("test", "process"),
		Context: []ctxapi.Pair{
			secapi.ActorPair(secapi.Actor{ID: "test:launch-actor"}),
		},
	})
	require.NoError(t, err)

	select {
	case got := <-actorCh:
		assert.Equal(t, "test:entry-actor", got.ID)
	case <-time.After(3 * time.Second):
		t.Fatal("terminal process did not initialize")
	}
}

func TestHost_Send_ShuttingDown(t *testing.T) {
	id := registry.ID{NS: "test", Name: "host1"}
	cfg := &terminalapi.HostConfig{}
	factory := &mockFactory{}
	logCtrl := logs.NewConfigurator(nil, zap.NewNop())
	log := zap.NewNop()

	scheduler := actor.NewScheduler(&mockCommandRegistry{}, actor.WithWorkers(1))
	h := NewHost(id, cfg, scheduler, factory, logCtrl, log)
	_, err := h.Start(context.Background())
	require.NoError(t, err)
	require.NoError(t, h.Stop(context.Background()))

	err = h.Send(&relay.Package{})
	require.ErrorIs(t, err, ErrHostShuttingDown)
}

type terminationProbe struct {
	drainingProcess
	closed chan struct{}
}

func (p *terminationProbe) Close() { close(p.closed) }

func TestHost_TerminateWithoutScheduler(t *testing.T) {
	h := NewHost(registry.NewID("test", "host1"), &terminalapi.HostConfig{}, nil, &mockFactory{}, nil, nil)
	require.ErrorIs(t, h.Terminate(context.Background(), pid.PID{}), ErrHostNotRunning)
}

func TestHost_Terminate(t *testing.T) {
	scheduler := actor.NewScheduler(&mockCommandRegistry{}, actor.WithWorkers(1))
	h := NewHost(registry.NewID("test", "host1"), &terminalapi.HostConfig{}, scheduler, &mockFactory{}, nil, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_, err := h.Start(ctx)
	require.NoError(t, err)
	defer func() { cancel(); _ = h.Stop(context.Background()) }()
	target := pid.PID{Node: "test-node", Host: "test:host1", UniqID: "terminal-child"}
	target = target.Precomputed()
	proc := &terminationProbe{drainingProcess: drainingProcess{cancelled: make(chan struct{})}, closed: make(chan struct{})}
	_, err = scheduler.Submit(ctx, target, proc, "", nil)
	require.NoError(t, err)
	require.NoError(t, h.Terminate(ctx, target))
	select {
	case <-proc.closed:
	case <-time.After(2 * time.Second):
		t.Fatal("terminal process still running after termination request")
	}
	require.ErrorIs(t, h.Terminate(ctx, target), process.ErrProcessNotFound)
}

func TestHost_PreparePID_WithOptions(t *testing.T) {
	id := registry.ID{NS: "test", Name: "host1"}
	cfg := &terminalapi.HostConfig{}
	factory := &mockFactory{}
	logCtrl := logs.NewConfigurator(nil, zap.NewNop())
	log := zap.NewNop()

	h := NewHost(id, cfg, nil, factory, logCtrl, log)

	start := &process.Start{Options: attrs.NewBag()}

	appCtx := ctxapi.NewAppContext()
	ctx := ctxapi.WithAppContext(context.Background(), appCtx)
	ctx = process.WithPIDGenerator(ctx, newTestPIDGen())
	resultPID := h.preparePID(ctx, start)
	assert.NotEqual(t, pid.PID{}, resultPID)
	assert.Equal(t, "test-node", resultPID.Node)
}

func TestHost_PreparePID_Generated(t *testing.T) {
	id := registry.ID{NS: "test", Name: "host1"}
	cfg := &terminalapi.HostConfig{}
	factory := &mockFactory{}
	logCtrl := logs.NewConfigurator(nil, zap.NewNop())
	log := zap.NewNop()

	h := NewHost(id, cfg, nil, factory, logCtrl, log)

	start := &process.Start{}

	appCtx := ctxapi.NewAppContext()
	ctx := ctxapi.WithAppContext(context.Background(), appCtx)
	ctx = process.WithPIDGenerator(ctx, newTestPIDGen())
	resultPID := h.preparePID(ctx, start)
	assert.NotEqual(t, pid.PID{}, resultPID)
	assert.Equal(t, "test-node", resultPID.Node)
}

func TestHost_PrepareContext(t *testing.T) {
	id := registry.ID{NS: "test", Name: "host1"}
	cfg := &terminalapi.HostConfig{}
	factory := &mockFactory{}
	logCtrl := logs.NewConfigurator(nil, zap.NewNop())
	log := zap.NewNop()

	h := NewHost(id, cfg, nil, factory, logCtrl, log)
	h.ctx = context.Background()

	processID := pid.PID{Node: "test", Host: "host", UniqID: "test1"}
	opts := attrs.NewBag()
	opts.Set(process.ProcessParentKey, pid.PID{Host: "parent", UniqID: "proc"})
	start := &process.Start{
		Source:  registry.ID{NS: "test", Name: "process"},
		Input:   []payload.Payload{payload.New("arg1"), payload.New("arg2")},
		Options: opts,
	}

	ctx := ctxapi.NewRootContext()
	frameCtx := h.prepareContext(ctx, processID, start)

	fc := ctxapi.FrameFromContext(frameCtx)
	require.NotNil(t, fc)

	val, ok := fc.Get(runtime.FramePIDKey)
	assert.True(t, ok)
	assert.Equal(t, processID, val)

	val, ok = fc.Get(runtime.FrameIDKey)
	assert.True(t, ok)
	assert.Equal(t, start.Source, val)

	val, ok = fc.Get(runtime.FrameLifecycleOptionsKey)
	assert.True(t, ok)
	assert.Equal(t, start.Options, val)

	val, ok = fc.Get(terminalapi.Key())
	assert.True(t, ok)
	tc, ok := val.(*terminalapi.PipeContext)
	assert.True(t, ok)
	assert.Equal(t, []string{"arg1", "arg2"}, tc.Args)
}

func TestHost_OnStart(t *testing.T) {
	id := registry.ID{NS: "test", Name: "host1"}
	cfg := &terminalapi.HostConfig{}
	factory := &mockFactory{}
	logCtrl := logs.NewConfigurator(nil, zap.NewNop())
	log := zap.NewNop()

	h := NewHost(id, cfg, nil, factory, logCtrl, log)

	assert.NotPanics(t, func() {
		_ = h.OnStart(context.Background(), pid.PID{}, nil)
	})
}

func TestHost_OnComplete(t *testing.T) {
	id := registry.ID{NS: "test", Name: "host1"}
	cfg := &terminalapi.HostConfig{}
	factory := &mockFactory{}
	logCtrl := logs.NewConfigurator(nil, zap.NewNop())
	log := zap.NewNop()

	h := NewHost(id, cfg, nil, factory, logCtrl, log)
	h.ctx = context.Background()

	ctx := ctxapi.NewRootContext()
	ctx, _ = ctxapi.OpenFrameContext(ctx)

	go func() {
		time.Sleep(10 * time.Millisecond)
		h.OnComplete(ctx, pid.PID{}, nil)
	}()

	select {
	case <-h.Done():
	case <-time.After(time.Second):
		t.Fatal("done channel not closed")
	}
}

func TestHost_OnCompleteTwice_NoPanic(t *testing.T) {
	id := registry.ID{NS: "test", Name: "host1"}
	cfg := &terminalapi.HostConfig{}
	factory := &mockFactory{}
	logCtrl := logs.NewConfigurator(nil, zap.NewNop())
	log := zap.NewNop()

	h := NewHost(id, cfg, nil, factory, logCtrl, log)
	h.ctx = context.Background()

	ctx := ctxapi.NewRootContext()
	ctx, _ = ctxapi.OpenFrameContext(ctx)

	assert.NotPanics(t, func() {
		h.OnComplete(ctx, pid.PID{}, nil)
	})
	assert.NotPanics(t, func() {
		h.OnComplete(ctx, pid.PID{}, nil)
	})
}

func TestCompletionExitCode(t *testing.T) {
	tests := []struct {
		result     *runtime.Result
		name       string
		wantOutput string
		wantCode   int
	}{
		{
			name:     "nil result",
			result:   nil,
			wantCode: 0,
		},
		{
			name:     "error result",
			result:   &runtime.Result{Error: errors.New("boom")},
			wantCode: 1,
		},
		{
			name:       "string output",
			result:     &runtime.Result{Value: payload.NewString("hello")},
			wantCode:   0,
			wantOutput: "hello",
		},
		{
			name:     "int exit code",
			result:   &runtime.Result{Value: payload.New(7)},
			wantCode: 7,
		},
		{
			name:     "uint exit code",
			result:   &runtime.Result{Value: payload.New(uint8(3))},
			wantCode: 3,
		},
		{
			name:     "float exit code",
			result:   &runtime.Result{Value: payload.New(4.9)},
			wantCode: 4,
		},
		{
			name:     "lua number exit code",
			result:   &runtime.Result{Value: payload.NewPayload(lua.LNumber(5), payload.Lua)},
			wantCode: 5,
		},
		{
			name:     "overflowing uint exit code",
			result:   &runtime.Result{Value: payload.New(uint64(math.MaxUint64))},
			wantCode: 1,
		},
		{
			name:     "nan exit code",
			result:   &runtime.Result{Value: payload.New(math.NaN())},
			wantCode: 1,
		},
		{
			name:     "infinite exit code",
			result:   &runtime.Result{Value: payload.New(math.Inf(1))},
			wantCode: 1,
		},
		{
			name:     "true exit code",
			result:   &runtime.Result{Value: payload.New(true)},
			wantCode: 0,
		},
		{
			name:     "false exit code",
			result:   &runtime.Result{Value: payload.New(false)},
			wantCode: 1,
		},
		{
			name:     "lua false exit code",
			result:   &runtime.Result{Value: payload.NewPayload(lua.LBool(false), payload.Lua)},
			wantCode: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotCode, gotOutput := completionExitCode(tt.result)
			assert.Equal(t, tt.wantCode, gotCode)
			assert.Equal(t, tt.wantOutput, gotOutput)
		})
	}
}

var (
	_ process.Host   = (*Host)(nil)
	_ relay.Receiver = (*Host)(nil)
)
