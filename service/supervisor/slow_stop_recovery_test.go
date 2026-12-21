// SPDX-License-Identifier: MPL-2.0

package supervisor

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/wippyai/runtime/api/event"
	"github.com/wippyai/runtime/api/payload"
	"github.com/wippyai/runtime/api/pid"
	processapi "github.com/wippyai/runtime/api/process"
	"github.com/wippyai/runtime/api/registry"
	"github.com/wippyai/runtime/api/relay"
	"github.com/wippyai/runtime/api/runtime"
	supervisorapi "github.com/wippyai/runtime/api/service/supervisor"
	api "github.com/wippyai/runtime/api/supervisor"
	topologyapi "github.com/wippyai/runtime/api/topology"
	"github.com/wippyai/runtime/system/eventbus"
	systemsupervisor "github.com/wippyai/runtime/system/supervisor"
	"go.uber.org/zap"
)

func TestProcessServiceSlowStopRecoversOnRestart(t *testing.T) {
	node := &updateTestNode{attachments: make(chan updateAttachment, 8), cancels: make(chan *relay.Package, 8)}
	manager := &updateTestManager{starts: make(chan *processapi.Start, 8)}
	ctx, cancel := context.WithCancel(setupTestContext(node, &mockTopology{}, manager))
	defer cancel()
	bus := eventbus.NewBus()
	defer bus.Stop()
	sup := systemsupervisor.NewSupervisor(bus, zap.NewNop())
	require.NoError(t, sup.Start(ctx))
	defer func() {
		bound, cancelStop := context.WithTimeout(context.Background(), time.Second)
		defer cancelStop()
		_ = sup.StopContext(bound)
	}()

	m := NewManager(bus, &configTranscoder{}, newTestPIDGen(), zap.NewNop())
	id := registry.NewID("test", "slow-restart")
	entry := registry.Entry{
		ID:   id,
		Kind: supervisorapi.ProcessService,
		Data: payload.New(supervisorapi.ServiceConfig{
			Process: registry.NewID("test", "proc"),
			HostID:  "test-host",
			Lifecycle: api.LifecycleConfig{
				AutoStart:    true,
				StartTimeout: time.Second,
				StopTimeout:  50 * time.Millisecond,
				RetryPolicy: api.RetryPolicy{
					InitialDelay: 10 * time.Millisecond,
					MaxDelay:     10 * time.Millisecond,
					MaxAttempts:  1,
				},
			},
		}),
	}

	bus.Send(ctx, event.Event{System: registry.System, Kind: registry.TxBegin})
	require.NoError(t, m.Add(ctx, entry))
	bus.Send(ctx, event.Event{System: registry.System, Kind: registry.TxCommit})

	first := receiveUpdate(t, node.attachments)
	_ = receiveUpdate(t, manager.starts)
	require.Eventually(t, func() bool {
		state, err := sup.GetState(id.String())
		return err == nil && state.Status == api.StatusRunning
	}, time.Second, time.Millisecond)

	childPID := pid.PID{Node: "test-node", Host: "test-host", UniqID: "1"}
	first.ch <- relay.NewPackage(childPID, first.owner, topologyapi.TopicEvents,
		payload.New(&topologyapi.ExitEvent{Kind: topologyapi.OutdatedRejected, From: childPID}))

	receiveUpdate(t, node.cancels)
	require.Eventually(t, func() bool {
		state, err := sup.GetState(id.String())
		return err == nil && state.Status == api.StatusFailed
	}, time.Second, time.Millisecond)

	select {
	case <-manager.starts:
		t.Fatal("second process started before first process exited")
	case <-time.After(40 * time.Millisecond):
	}

	first.ch <- relay.NewPackage(childPID, first.owner, topologyapi.TopicEvents,
		payload.New(&topologyapi.ExitEvent{Kind: topologyapi.Exit, From: childPID, Result: &runtime.Result{}}))

	second := receiveUpdate(t, node.attachments)
	_ = receiveUpdate(t, manager.starts)
	require.Eventually(t, func() bool {
		state, err := sup.GetState(id.String())
		return err == nil && state.Status == api.StatusRunning
	}, time.Second, time.Millisecond)

	second.ch <- relay.NewPackage(pid.PID{}, second.owner, topologyapi.TopicEvents,
		payload.New(&topologyapi.ExitEvent{Kind: topologyapi.Exit, Result: &runtime.Result{}}))
}
