// SPDX-License-Identifier: MPL-2.0

package lazy

import (
	"runtime"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

func TestIdleBackingArrayReleasesProcesses(t *testing.T) {
	p, err := New(newMockFactory(0), &mockDispatcher{}, Config{MaxWorkers: 2, IdleTimeout: time.Millisecond})
	require.NoError(t, err)
	defer p.Stop()
	proc, err := p.acquire(t.Context())
	require.NoError(t, err)
	p.release(proc, false)
	storage := p.idle
	proc, err = p.acquire(t.Context())
	require.NoError(t, err)
	require.Nil(t, storage[0], "acquired process retained in idle storage")
	p.release(proc, false)
	p.lastUsed = time.Time{}
	p.reapIdle()
	require.Nil(t, storage[0], "closed process retained in idle storage")
}

func TestLazyPoolReapsAfterReuse(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p, err := New(newMockFactory(0), &mockDispatcher{}, Config{IdleTimeout: time.Second})
		require.NoError(t, err)
		p.Start()
		defer p.Stop()
		var closed atomic.Int32
		proc, err := p.acquire(t.Context())
		require.NoError(t, err)
		proc.(*mockProcess).closeFn = func() { closed.Add(1) }
		p.release(proc, false)
		time.Sleep(750 * time.Millisecond)
		proc, err = p.acquire(t.Context())
		require.NoError(t, err)
		time.Sleep(time.Second)
		require.Zero(t, closed.Load())
		p.release(proc, false)
		time.Sleep(750 * time.Millisecond)
		require.Zero(t, closed.Load())
		time.Sleep(time.Second)
		synctest.Wait()
		require.Equal(t, int32(1), closed.Load())
	})
}

func TestUnusedPoolsDoNotParkWorkers(t *testing.T) {
	const n = 1860
	pools := make([]*Pool, n)
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	base := runtime.NumGoroutine()
	for i := range pools {
		p, err := New(newMockFactory(0), &mockDispatcher{}, Config{})
		require.NoError(t, err)
		pools[i] = p
		p.Start()
	}
	defer func() {
		for _, p := range pools {
			p.Stop()
		}
	}()
	runtime.GC()
	runtime.ReadMemStats(&after)
	delta := runtime.NumGoroutine() - base
	t.Logf("%d started pools: goroutine delta=%d, live heap delta=%d", n, delta, int64(after.HeapAlloc)-int64(before.HeapAlloc))
	require.Less(t, delta, n/10)
}
