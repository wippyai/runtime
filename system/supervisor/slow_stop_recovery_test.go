// SPDX-License-Identifier: MPL-2.0

package supervisor

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/wippyai/runtime/api/event"
	"github.com/wippyai/runtime/api/registry"
	"github.com/wippyai/runtime/api/supervisor"
)

type concurrencyTracker struct {
	current atomic.Int32
	peak    atomic.Int32
}

func (c *concurrencyTracker) enter() {
	n := c.current.Add(1)
	for {
		prev := c.peak.Load()
		if n <= prev || c.peak.CompareAndSwap(prev, n) {
			return
		}
	}
}

func (c *concurrencyTracker) leave() {
	c.current.Add(-1)
}

type slowStopService struct {
	tracker    *concurrencyTracker
	release    chan struct{}
	stopCalled chan struct{}
	statusCh   chan any
	stopOnce   sync.Once
	starts     atomic.Int32
	mu         sync.Mutex
	stops      atomic.Int32
	slowFirst  bool
}

func newSlowStopService(tracker *concurrencyTracker, slowFirst bool) *slowStopService {
	return &slowStopService{
		tracker:    tracker,
		release:    make(chan struct{}),
		stopCalled: make(chan struct{}),
		slowFirst:  slowFirst,
	}
}

func (s *slowStopService) Start(ctx context.Context) (<-chan any, error) {
	run := s.starts.Add(1)
	s.tracker.enter()
	ch := make(chan any, 2)
	s.mu.Lock()
	s.statusCh = ch
	s.mu.Unlock()

	if run == 1 && s.slowFirst {
		go func() {
			<-s.release
			s.tracker.leave()
			close(ch)
		}()
	} else {
		go func() {
			<-ctx.Done()
			s.tracker.leave()
			close(ch)
		}()
	}
	return ch, nil
}

func (s *slowStopService) Stop(ctx context.Context) error {
	s.stops.Add(1)
	s.stopOnce.Do(func() { close(s.stopCalled) })
	s.mu.Lock()
	ch := s.statusCh
	s.mu.Unlock()
	if ch == nil {
		return nil
	}
	if s.starts.Load() == 1 && s.slowFirst {
		select {
		case <-ch:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

func (s *slowStopService) sendStatus(v any) {
	s.mu.Lock()
	ch := s.statusCh
	s.mu.Unlock()
	ch <- v
}

func registerWithConfig(h *testSupervisorHarness, id string, svc supervisor.Service, cfg supervisor.LifecycleConfig) {
	h.sup.handleEvent(event.Event{System: registry.System, Kind: registry.TxBegin})
	h.sup.handleEvent(event.Event{
		System: supervisor.System,
		Kind:   supervisor.ServiceRegister,
		Path:   id,
		Data:   &supervisor.Entry{Service: svc, Config: cfg},
	})
	h.sup.handleEvent(event.Event{System: registry.System, Kind: registry.TxCommit})
}

func (h *testSupervisorHarness) logsContain(fragment string) bool {
	for _, entry := range h.logs.All() {
		if strings.Contains(entry.Message, fragment) {
			return true
		}
		for _, v := range entry.ContextMap() {
			if strings.Contains(fmt.Sprintf("%v", v), fragment) {
				return true
			}
		}
	}
	return false
}

func TestSlowStopRestart_RecoversAfterExit(t *testing.T) {
	h := newTestHarness(t)
	h.start(context.Background())
	defer h.stop()

	tracker := &concurrencyTracker{}
	svc := newSlowStopService(tracker, true)
	released := false
	defer func() {
		if !released {
			close(svc.release)
		}
	}()

	const id = "test:code-restart"
	registerWithConfig(h, id, svc, supervisor.LifecycleConfig{
		AutoStart:    true,
		StartTimeout: time.Second,
		StopTimeout:  50 * time.Millisecond,
		RetryPolicy: supervisor.RetryPolicy{
			InitialDelay: 10 * time.Millisecond,
			MaxDelay:     10 * time.Millisecond,
			MaxAttempts:  1,
		},
	})
	awaitCondition(t, "initial incarnation running", func() bool {
		state, err := h.sup.GetState(id)
		return err == nil && state.Status == supervisor.StatusRunning
	})

	svc.sendStatus(supervisor.Restart{Graceful: true})

	// tryStop publishes StatusFailed before the restart handler attaches the
	// timeout error and logs it. Keep the old instance blocked until both are visible.
	awaitCondition(t, "stop timeout visible in status and logs", func() bool {
		state, err := h.sup.GetState(id)
		return err == nil && state.Status == supervisor.StatusFailed &&
			strings.Contains(fmt.Sprint(state.Details), "timed out") && h.logsContain("timed out")
	})
	require.Equal(t, int32(1), svc.starts.Load(), "second incarnation must not start before first exits")
	require.Equal(t, int32(1), tracker.current.Load())

	// A manual Start while waiting must not create a second incarnation.
	h.sup.mu.RLock()
	ctrl := h.sup.controllers[id]
	h.sup.mu.RUnlock()
	require.Error(t, ctrl.Start())
	require.Equal(t, int32(1), svc.starts.Load())

	close(svc.release)
	released = true

	awaitCondition(t, "service restarts after slow stop ends", func() bool {
		state, err := h.sup.GetState(id)
		return err == nil && state.Status == supervisor.StatusRunning && svc.starts.Load() == 2
	})
	require.Equal(t, int32(1), tracker.peak.Load(), "two incarnations must never run at the same time")
}

func TestSlowStopRestart_OldProcessNeverEnds(t *testing.T) {
	h := newTestHarness(t)
	h.start(context.Background())
	defer h.stop()

	tracker := &concurrencyTracker{}
	svc := newSlowStopService(tracker, true)
	defer close(svc.release)

	const id = "test:stuck-restart"
	registerWithConfig(h, id, svc, supervisor.LifecycleConfig{
		AutoStart:    true,
		StartTimeout: time.Second,
		StopTimeout:  50 * time.Millisecond,
		RetryPolicy: supervisor.RetryPolicy{
			InitialDelay: 10 * time.Millisecond,
			MaxDelay:     10 * time.Millisecond,
			MaxAttempts:  1,
		},
	})
	awaitCondition(t, "initial incarnation running", func() bool {
		state, err := h.sup.GetState(id)
		return err == nil && state.Status == supervisor.StatusRunning
	})

	svc.sendStatus(supervisor.Restart{Graceful: true})

	awaitCondition(t, "service failed after stop timeout", func() bool {
		state, err := h.sup.GetState(id)
		return err == nil && state.Status == supervisor.StatusFailed
	})

	time.Sleep(150 * time.Millisecond)

	state, err := h.sup.GetState(id)
	require.NoError(t, err)
	require.Equal(t, supervisor.StatusFailed, state.Status)
	require.Equal(t, int32(1), svc.starts.Load())
	require.Equal(t, int32(1), tracker.peak.Load())
}

func TestSlowStopRestart_StopWhileWaiting(t *testing.T) {
	t.Run("old process exits after stop", func(t *testing.T) {
		tracker := &concurrencyTracker{}
		svc := newSlowStopService(tracker, true)
		released := false
		defer func() {
			if !released {
				close(svc.release)
			}
		}()

		ctrl := NewController(t.Context(), svc, supervisor.LifecycleConfig{
			StartTimeout: time.Second,
			StopTimeout:  50 * time.Millisecond,
			RetryPolicy: supervisor.RetryPolicy{
				InitialDelay: 10 * time.Millisecond,
				MaxDelay:     10 * time.Millisecond,
				MaxAttempts:  1,
			},
		}, nil)
		defer ctrl.close()

		require.NoError(t, ctrl.Start())
		svc.sendStatus(supervisor.Restart{Graceful: true})
		require.Eventually(t, func() bool {
			return ctrl.State().Status == supervisor.StatusFailed
		}, time.Second, time.Millisecond)

		require.Error(t, ctrl.Stop())
		require.Equal(t, supervisor.StatusStopped, ctrl.State().Desired)

		close(svc.release)
		released = true

		time.Sleep(80 * time.Millisecond)
		require.Equal(t, int32(1), svc.starts.Load(), "service must not restart after Stop while waiting")
		require.Equal(t, int32(1), tracker.peak.Load())
	})

	t.Run("old process exits during stop and later start succeeds", func(t *testing.T) {
		tracker := &concurrencyTracker{}
		svc := newSlowStopService(tracker, true)
		released := false
		defer func() {
			if !released {
				close(svc.release)
			}
		}()

		ctrl := NewController(t.Context(), svc, supervisor.LifecycleConfig{
			StartTimeout: time.Second,
			StopTimeout:  50 * time.Millisecond,
			RetryPolicy: supervisor.RetryPolicy{
				InitialDelay: 10 * time.Millisecond,
				MaxDelay:     10 * time.Millisecond,
				MaxAttempts:  1,
			},
		}, nil)
		defer ctrl.close()

		require.NoError(t, ctrl.Start())
		svc.sendStatus(supervisor.Restart{Graceful: true})
		require.Eventually(t, func() bool {
			return ctrl.State().Status == supervisor.StatusFailed
		}, time.Second, time.Millisecond)

		close(svc.release)
		released = true
		require.NoError(t, ctrl.Stop())
		require.NoError(t, ctrl.Start())
		require.Equal(t, supervisor.StatusRunning, ctrl.State().Status)
		time.Sleep(50 * time.Millisecond)
		require.Equal(t, supervisor.StatusRunning, ctrl.State().Status)
		require.Equal(t, int32(2), svc.starts.Load())
		require.Equal(t, int32(1), tracker.peak.Load())
		require.NoError(t, ctrl.Stop())
	})
}

func TestSlowStopRestart_ShutdownWhileWaiting(t *testing.T) {
	h := newTestHarness(t)
	h.start(context.Background())

	tracker := &concurrencyTracker{}
	svc := newSlowStopService(tracker, true)
	defer close(svc.release)

	healthy := newCountingService()
	registerInstanceWithDeps(h, "test:healthy", healthy, true, nil)
	awaitCondition(t, "healthy running", healthy.isRunning)

	const id = "test:waiting-shutdown"
	registerWithConfig(h, id, svc, supervisor.LifecycleConfig{
		AutoStart:    true,
		StartTimeout: time.Second,
		StopTimeout:  50 * time.Millisecond,
		RetryPolicy: supervisor.RetryPolicy{
			InitialDelay: 10 * time.Millisecond,
			MaxDelay:     10 * time.Millisecond,
			MaxAttempts:  1,
		},
	})
	awaitCondition(t, "initial incarnation running", func() bool {
		state, err := h.sup.GetState(id)
		return err == nil && state.Status == supervisor.StatusRunning
	})

	svc.sendStatus(supervisor.Restart{Graceful: true})
	awaitCondition(t, "service failed after stop timeout", func() bool {
		state, err := h.sup.GetState(id)
		return err == nil && state.Status == supervisor.StatusFailed
	})

	stopCtx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	require.NoError(t, h.sup.StopContext(stopCtx))
	require.False(t, healthy.isRunning(), "healthy sibling must stop during shutdown")
	require.Equal(t, int32(1), svc.starts.Load(), "shutdown must not start another incarnation")
	require.Equal(t, int32(1), tracker.peak.Load())
}

func TestSlowStopRestart_ReplacementWhileWaitingAsToday(t *testing.T) {
	h := newTestHarness(t)
	h.start(context.Background())
	defer h.stop()

	v1Tracker := &concurrencyTracker{}
	v1 := newSlowStopService(v1Tracker, true)
	released := false
	defer func() {
		if !released {
			close(v1.release)
		}
	}()

	const id = "test:replace-while-waiting"
	registerWithConfig(h, id, v1, supervisor.LifecycleConfig{
		AutoStart:    true,
		StartTimeout: time.Second,
		StopTimeout:  50 * time.Millisecond,
		RetryPolicy: supervisor.RetryPolicy{
			InitialDelay: 10 * time.Millisecond,
			MaxDelay:     10 * time.Millisecond,
			MaxAttempts:  1,
		},
	})
	awaitCondition(t, "v1 running", func() bool {
		state, err := h.sup.GetState(id)
		return err == nil && state.Status == supervisor.StatusRunning
	})

	v1.sendStatus(supervisor.Restart{Graceful: true})
	awaitCondition(t, "v1 failed after stop timeout", func() bool {
		state, err := h.sup.GetState(id)
		return err == nil && state.Status == supervisor.StatusFailed
	})

	v2Tracker := &concurrencyTracker{}
	v2 := newSlowStopService(v2Tracker, false)
	registerWithConfig(h, id, v2, supervisor.LifecycleConfig{
		AutoStart:    false,
		StartTimeout: time.Second,
		StopTimeout:  time.Second,
	})

	awaitCondition(t, "replacement adopted as today", func() bool {
		state, err := h.sup.GetState(id)
		return err == nil && state.Status == supervisor.StatusRunning && v2.starts.Load() == 1
	})

	close(v1.release)
	released = true
	time.Sleep(80 * time.Millisecond)

	require.Equal(t, int32(1), v1.starts.Load(), "retired controller must not restart old service after replacement")
	require.Equal(t, int32(1), v2.starts.Load())
	h.sup.mu.RLock()
	ctrl := h.sup.controllers[id]
	h.sup.mu.RUnlock()
	require.NotNil(t, ctrl)
	require.Same(t, v2, ctrl.Service())
}
