// SPDX-License-Identifier: MPL-2.0

package consumer

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/wippyai/runtime/api/payload"
	queueapi "github.com/wippyai/runtime/api/queue"
	"github.com/wippyai/runtime/api/registry"
	consumerapi "github.com/wippyai/runtime/api/service/queue/consumer"
)

type lifecycleDriver struct {
	out chan<- *queueapi.Delivery
	mockDriver
	stops atomic.Int32
	fail  bool
}

func (d *lifecycleDriver) Attach(_ context.Context, _ registry.ID, _ *queueapi.ConsumerOptions, out chan<- *queueapi.Delivery) (context.CancelFunc, error) {
	if d.fail {
		return nil, errors.New("attach failed")
	}
	d.out = out
	return func() { d.stops.Add(1) }, nil
}

func newLifecycleConsumer(d *lifecycleDriver, f *mockFuncRegistry) *Consumer {
	cfg := &consumerapi.Config{ConsumerOptions: queueapi.ConsumerOptions{
		Queue: registry.NewID("test", "jobs"), Func: registry.NewID("test", "handle"), Concurrency: 1, Prefetch: 1,
	}}
	return NewConsumer(registry.NewID("test", "consumer"), cfg, d, f, nil, nil)
}

func TestConsumerStopRetryWaitsForWorker(t *testing.T) {
	d := &lifecycleDriver{}
	entered, release := make(chan struct{}), make(chan struct{})
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	c := newLifecycleConsumer(d, &mockFuncRegistry{onCall: func() { close(entered); <-release }})
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	status, err := c.Start(ctx)
	require.NoError(t, err)
	settle := func(context.Context) error { return nil }
	delivery := &queueapi.Delivery{Message: queueapi.NewMessage(payload.New("x")), Ack: settle, Nack: settle}
	d.out <- delivery
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	expired, stop := context.WithCancel(ctx)
	stop()
	require.ErrorIs(t, c.Stop(expired), context.Canceled)
	select {
	case _, open := <-status:
		require.False(t, open)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	require.Eventually(t, func() bool { return d.stops.Load() == 1 }, time.Second, time.Millisecond)
	require.ErrorIs(t, c.Stop(expired), context.Canceled)
	_, err = c.Start(ctx)
	require.Error(t, err, "must not replace a live worker")
	close(release)
	require.NoError(t, c.Stop(ctx))
	require.True(t, delivery.Released())
	require.Equal(t, int32(1), d.stops.Load())
	_, err = c.Start(ctx)
	require.NoError(t, err)
	require.NoError(t, c.Stop(ctx))
	require.Equal(t, int32(2), d.stops.Load())
}

func TestConsumerStopAfterAttachFailure(t *testing.T) {
	d := &lifecycleDriver{fail: true}
	c := newLifecycleConsumer(d, &mockFuncRegistry{})
	requireRunReleased := func() {
		t.Helper()
		c.mu.Lock()
		defer c.mu.Unlock()
		require.Nil(t, c.run, "finished consumer retains the run context")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_, err := c.Start(ctx)
	require.Error(t, err)
	require.NoError(t, c.Stop(ctx))
	requireRunReleased()
	d.fail = false
	_, err = c.Start(ctx)
	require.NoError(t, err)
	require.NoError(t, c.Stop(ctx))
	requireRunReleased()
	require.Equal(t, int32(1), d.stops.Load())
}

func TestConsumerConcurrentStopDeadlines(t *testing.T) {
	d := &lifecycleDriver{}
	entered, release := make(chan struct{}), make(chan struct{})
	var unblock sync.Once
	defer unblock.Do(func() { close(release) })
	c := newLifecycleConsumer(d, &mockFuncRegistry{onCall: func() { close(entered); <-release }})
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	require.NoError(t, c.Stop(ctx))
	_, err := c.Start(ctx)
	require.NoError(t, err)
	settle := func(context.Context) error { return nil }
	d.out <- &queueapi.Delivery{Message: queueapi.NewMessage(payload.New("x")), Ack: settle, Nack: settle}
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	first := make(chan error, 1)
	go func() { first <- c.Stop(ctx) }()
	require.Eventually(t, func() bool { return d.stops.Load() == 1 }, time.Second, time.Millisecond)
	expired, stop := context.WithCancel(ctx)
	stop()
	require.ErrorIs(t, c.Stop(expired), context.Canceled)
	unblock.Do(func() { close(release) })
	select {
	case err := <-first:
		require.NoError(t, err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	require.Equal(t, int32(1), d.stops.Load())
}
