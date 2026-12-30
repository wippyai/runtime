// SPDX-License-Identifier: MPL-2.0

package supervisor

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	api "github.com/wippyai/runtime/api/supervisor"
)

// publications records the states a controller publishes, in order.
type publications chan State

func (p publications) publish(state State) { p <- state }

// drain returns the states published and not yet consumed.
func (p publications) drain() []State {
	var states []State
	for {
		select {
		case state := <-p:
			states = append(states, state)
		default:
			return states
		}
	}
}

func (p publications) await(t *testing.T, status api.Status) State {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case state := <-p:
			if state.Status == status {
				return state
			}
		case <-deadline:
			t.Fatalf("status %q was not published", status)
		}
	}
}

func publicationConfig() api.LifecycleConfig {
	return api.LifecycleConfig{StartTimeout: time.Minute, StopTimeout: time.Minute}
}

// requireOneStop asserts that states carry the stop exactly once per change and
// that the last one matches what State reports.
func requireOneStop(t *testing.T, c *Controller, states []State, statuses ...api.Status) {
	t.Helper()
	require.Len(t, states, len(statuses))
	for i, state := range states {
		assert.Equal(t, statuses[i], state.Status)
		assert.Equal(t, api.StatusStopped, state.Desired)
	}
	assert.Equal(t, c.State(), states[len(states)-1])
}

func TestControllerPublishesStopAfterServiceEnded(t *testing.T) {
	details := make(chan any, 1)
	states := make(publications, 32)
	c := newController(context.Background(), &mockService{
		startFunc: func(context.Context) (<-chan any, error) { return details, nil },
		stopFunc:  func(context.Context) error { return nil },
	}, publicationConfig(), states.publish)
	defer c.close()

	require.NoError(t, c.Start())
	details <- api.ErrExit
	ended := states.await(t, api.StatusExited)
	require.Equal(t, api.StatusRunning, ended.Desired)

	require.NoError(t, c.Stop())
	requireOneStop(t, c, states.drain(), api.StatusExited)

	require.NoError(t, c.Stop())
	assert.Empty(t, states.drain())
}

func TestControllerPublishesStopAfterTerminalStartFailure(t *testing.T) {
	failure := api.ErrTerminated
	states := make(publications, 32)
	c := newController(context.Background(), &mockService{
		startFunc: func(context.Context) (<-chan any, error) { return nil, failure },
		stopFunc:  func(context.Context) error { return nil },
	}, publicationConfig(), states.publish)
	defer c.close()

	require.ErrorIs(t, c.Start(), failure)
	states.drain()

	require.NoError(t, c.Stop())
	got := states.drain()
	requireOneStop(t, c, got, api.StatusExited)
	assert.Equal(t, failure, got[0].Details)
}

func TestControllerPublishesStopBeforeAnyStart(t *testing.T) {
	states := make(publications, 32)
	c := newController(context.Background(), &mockService{}, publicationConfig(), states.publish)
	defer c.close()

	require.NoError(t, c.Stop())
	requireOneStop(t, c, states.drain(), api.StatusUnknown)
}

func TestControllerPublishesStopOfRejectedConfiguration(t *testing.T) {
	config := publicationConfig()
	config.RetryPolicy.Intensity = &api.RestartIntensity{}
	states := make(publications, 32)
	c := newController(context.Background(), &mockService{}, config, states.publish)
	defer c.close()

	require.Error(t, c.Start())
	states.drain()

	require.NoError(t, c.Stop())
	requireOneStop(t, c, states.drain(), api.StatusExited)

	require.NoError(t, c.Stop())
	assert.Empty(t, states.drain())
}

func TestControllerPublishesOneTerminalStateStoppingRunningService(t *testing.T) {
	details := make(chan any)
	states := make(publications, 32)
	c := newController(context.Background(), &mockService{
		startFunc: func(context.Context) (<-chan any, error) { return details, nil },
		stopFunc:  func(context.Context) error { close(details); return nil },
	}, publicationConfig(), states.publish)
	defer c.close()

	require.NoError(t, c.Start())
	states.drain()

	require.NoError(t, c.Stop())
	requireOneStop(t, c, states.drain(), api.StatusStopping, api.StatusStopped)
}

func TestControllerPublishesOneTerminalStateStoppingRestartingService(t *testing.T) {
	config := publicationConfig()
	config.RetryPolicy = api.RetryPolicy{InitialDelay: time.Hour, MaxDelay: time.Hour}
	states := make(publications, 32)
	c := newController(context.Background(), &mockService{
		startFunc: func(context.Context) (<-chan any, error) { return nil, errors.New("unavailable") },
		stopFunc:  func(context.Context) error { return nil },
	}, config, states.publish)
	defer c.close()

	started := make(chan error, 1)
	go func() { started <- c.Start() }()
	states.await(t, api.StatusFailed)
	// A cleanup report for no startup attempt changes nothing. Its reply shows
	// that the failed start is handled and the retry is pending.
	require.NoError(t, c.runCommand(ctrlOp{kind: ctrlCleanupFailed}))
	states.drain()

	require.NoError(t, c.Stop())
	require.ErrorIs(t, <-started, context.Canceled)
	requireOneStop(t, c, states.drain(), api.StatusStopping, api.StatusStopped)
}

func TestControllerPublishesStartQueuedBehindPendingStartup(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	details := make(chan any)
	var starts atomic.Int32
	states := make(publications, 32)
	c := newController(context.Background(), &mockService{
		startFunc: func(context.Context) (<-chan any, error) {
			if starts.Add(1) == 1 {
				close(entered)
				<-release
				return nil, errors.New("abandoned")
			}
			return details, nil
		},
		stopFunc: func(context.Context) error { return nil },
	}, publicationConfig(), states.publish)
	defer c.close()

	ctx, cancel := context.WithCancel(context.Background())
	abandoned := make(chan error, 1)
	go func() { abandoned <- c.startContext(ctx) }()
	<-entered
	cancel()
	require.ErrorIs(t, <-abandoned, context.Canceled)
	canceled := states.await(t, api.StatusFailed)
	require.Equal(t, api.StatusStopped, canceled.Desired)

	queued := make(chan error, 1)
	go func() { queued <- c.Start() }()
	pending := states.await(t, api.StatusFailed)
	assert.Equal(t, api.StatusRunning, pending.Desired)

	close(release)
	require.NoError(t, <-queued)
}
