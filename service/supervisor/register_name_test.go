// SPDX-License-Identifier: MPL-2.0

package supervisor

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	lua "github.com/wippyai/go-lua"
	"github.com/wippyai/runtime/api/event"
	"github.com/wippyai/runtime/api/payload"
	"github.com/wippyai/runtime/api/pid"
	processapi "github.com/wippyai/runtime/api/process"
	"github.com/wippyai/runtime/api/registry"
	supervisorapi "github.com/wippyai/runtime/api/service/supervisor"
	"github.com/wippyai/runtime/api/supervisor"
	topologyapi "github.com/wippyai/runtime/api/topology"
	"github.com/wippyai/runtime/internal/uniqid"
	"github.com/wippyai/runtime/runtime/lua/engine"
	luapayload "github.com/wippyai/runtime/runtime/lua/engine/payload"
	processmod "github.com/wippyai/runtime/runtime/lua/modules/process"
	"github.com/wippyai/runtime/service/host"
	"github.com/wippyai/runtime/system/eventbus"
	systempayload "github.com/wippyai/runtime/system/payload"
	sysprocess "github.com/wippyai/runtime/system/process"
	sysrelay "github.com/wippyai/runtime/system/relay"
	"github.com/wippyai/runtime/system/scheduler"
	"github.com/wippyai/runtime/system/scheduler/actor"
	syssupervisor "github.com/wippyai/runtime/system/supervisor"
	systopology "github.com/wippyai/runtime/system/topology"
	"go.uber.org/zap"
)

// namedServiceStack is a process host wired with the production topology
// lifecycle and a local name registry.
type namedServiceStack struct {
	ctx    context.Context
	bus    event.Bus
	names  *systopology.PIDRegistry
	pidGen processapi.PIDGenerator
	hostID registry.ID
	procID registry.ID
}

// idleServiceScript never registers a name itself and stays alive until
// cancelled, so any name it holds comes from the spawn path.
const idleServiceScript = `return {main = function()
	local events = process.events()
	while true do
		if events:receive().kind == process.event.CANCEL then return end
	end
end}`

func newNamedServiceStack(t *testing.T) *namedServiceStack {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	bus := eventbus.NewBus()
	t.Cleanup(bus.Stop)
	factory := sysprocess.NewFactoryRegistry(bus, zap.NewNop())
	require.NoError(t, factory.Start(ctx))
	t.Cleanup(func() { _ = factory.Stop() })
	responses := make(chan event.Event, 1)
	sub, err := eventbus.NewSubscriber(ctx, bus, processapi.System, "factory.(accept|reject)", func(e event.Event) {
		responses <- e
	})
	require.NoError(t, err)
	t.Cleanup(sub.Close)

	node := sysrelay.NewNode("test-node")
	topo := systopology.NewTopology(sysrelay.NewRouter(node, nil), node.ID())
	names := systopology.NewPIDRegistry()
	lifecycle := sysprocess.NewLifecycleRegistry()
	lifecycle.Register("topology", systopology.NewLifecycle(topo, names, zap.NewNop()))
	sched := actor.NewScheduler(scheduler.NewRegistry(), actor.WithWorkers(1), actor.WithLifecycle(lifecycle))
	pidGen := uniqid.NewPIDGenerator(uniqid.NewGenerator(), node.ID())
	hostID := registry.NewID("test", "host")
	h := host.NewHost(hostID, nil, sched, factory, pidGen, zap.NewNop())
	lifecycle.Register("host", h)
	appCtx := setupTestContext(node, topo, sysprocess.NewManager(node, zap.NewNop()))
	transcoder := systempayload.NewTranscoder()
	luapayload.Register(transcoder)
	payload.WithTranscoder(appCtx, transcoder)
	processapi.WithFactory(appCtx, factory)
	require.NoError(t, node.RegisterHost(hostID.String(), h))
	require.NoError(t, node.RegisterHost(topologyapi.ControlHost, sysrelay.NewMailbox(ctx)))
	_, err = h.Start(appCtx)
	require.NoError(t, err)
	t.Cleanup(func() {
		stopCtx, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		require.NoError(t, h.Stop(stopCtx))
	})

	procID := registry.NewID("test", "proc")
	proto, err := lua.CompileString(idleServiceScript, "service.lua")
	require.NoError(t, err)
	bus.Send(ctx, event.Event{System: processapi.System, Kind: processapi.FactoryRegister, Path: procID.String(),
		Data: &processapi.FactoryEntry{Meta: processapi.Meta{Method: "main"}, Factory: func() (processapi.Process, error) {
			return engine.NewProcess(engine.WithProto(proto), engine.WithModuleBinder(func(l *lua.LState) error {
				engine.LoadModuleDef(l, engine.ChannelModule)
				mod, _ := processmod.Module.Build()
				l.SetGlobal("process", mod)
				return nil
			}))
		}}})
	select {
	case response := <-responses:
		require.Equal(t, processapi.FactoryAccept, response.Kind)
	case <-time.After(5 * time.Second):
		t.Fatal("process factory is not acknowledged")
	}

	return &namedServiceStack{ctx: appCtx, bus: bus, names: names, pidGen: pidGen, hostID: hostID, procID: procID}
}

func (s *namedServiceStack) service(id, name string) *Service {
	return NewService(registry.NewID("test", id), supervisorapi.ServiceConfig{
		Process:   s.procID,
		HostID:    s.hostID.String(),
		Register:  name,
		Lifecycle: supervisor.LifecycleConfig{StopTimeout: 5 * time.Second},
	}, s.pidGen)
}

func (s *namedServiceStack) stop(t *testing.T, svc *Service) {
	t.Helper()
	stopCtx, cancel := context.WithTimeout(s.ctx, 5*time.Second)
	defer cancel()
	require.NoError(t, svc.Stop(stopCtx))
}

func TestServiceRegisterNameIsAddressableWhenStartReturns(t *testing.T) {
	stack := newNamedServiceStack(t)
	svc := stack.service("hub", "hub")

	_, err := svc.Start(stack.ctx)
	require.NoError(t, err)

	holder, ok := stack.names.Lookup("hub")
	require.True(t, ok, "a started service is addressable by its registered name")
	require.Equal(t, svc.childPID, holder)

	// The name is released with the process, so a later incarnation claims it.
	stack.stop(t, svc)
	_, ok = stack.names.Lookup("hub")
	require.False(t, ok)
	next := stack.service("hub", "hub")
	_, err = next.Start(stack.ctx)
	require.NoError(t, err)
	holder, ok = stack.names.Lookup("hub")
	require.True(t, ok)
	require.Equal(t, next.childPID, holder)
	stack.stop(t, next)
}

func TestServiceRegisterNameTakenFailsStart(t *testing.T) {
	stack := newNamedServiceStack(t)
	first := stack.service("first", "hub")
	_, err := first.Start(stack.ctx)
	require.NoError(t, err)
	defer stack.stop(t, first)

	second := stack.service("second", "hub")
	_, err = second.Start(stack.ctx)
	require.ErrorIs(t, err, topologyapi.ErrNameAlreadyRegistered)
	require.ErrorContains(t, err, `"hub"`)
	require.ErrorContains(t, err, first.childPID.String())

	current, ok := stack.names.Lookup("hub")
	require.True(t, ok)
	require.Equal(t, first.childPID, current, "a failed start leaves the holder in place")
}

// lookupService records whether a name resolves at the moment it starts.
type lookupService struct {
	names    *systopology.PIDRegistry
	name     string
	resolved chan pid.PID
}

func (s *lookupService) Start(context.Context) (<-chan any, error) {
	holder, ok := s.names.Lookup(s.name)
	if !ok {
		close(s.resolved)
	} else {
		s.resolved <- holder
	}
	return make(chan any), nil
}

func (*lookupService) Stop(context.Context) error { return nil }

func TestDependentResolvesRegisteredNameAtItsStart(t *testing.T) {
	stack := newNamedServiceStack(t)
	sup := syssupervisor.NewSupervisor(stack.bus, zap.NewNop())
	require.NoError(t, sup.Start(stack.ctx))
	defer func() { require.NoError(t, sup.Stop()) }()

	named := stack.service("hub", "hub")
	dependent := &lookupService{names: stack.names, name: "hub", resolved: make(chan pid.PID, 1)}
	stack.bus.Send(stack.ctx, event.Event{System: registry.System, Kind: registry.TxBegin})
	stack.bus.Send(stack.ctx, event.Event{System: supervisor.System, Kind: supervisor.ServiceRegister, Path: "test:hub",
		Data: &supervisor.Entry{Service: named, Config: supervisor.LifecycleConfig{AutoStart: true}}})
	stack.bus.Send(stack.ctx, event.Event{System: supervisor.System, Kind: supervisor.ServiceRegister, Path: "test:client",
		Data: &supervisor.Entry{Service: dependent, Config: supervisor.LifecycleConfig{AutoStart: true, Requires: []string{"test:hub"}}}})
	stack.bus.Send(stack.ctx, event.Event{System: registry.System, Kind: registry.TxCommit})

	select {
	case holder, ok := <-dependent.resolved:
		require.True(t, ok, "the required service's name is registered when the dependent starts")
		state, err := sup.GetState("test:hub")
		require.NoError(t, err)
		require.Equal(t, supervisor.StatusRunning, state.Status)
		require.Equal(t, stack.hostID.String(), holder.Host)
	case <-time.After(5 * time.Second):
		t.Fatal("dependent does not start")
	}
}
