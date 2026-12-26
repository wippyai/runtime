// SPDX-License-Identifier: MPL-2.0

package lazy

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/wippyai/runtime/api/dispatcher"
	"github.com/wippyai/runtime/api/payload"
	"github.com/wippyai/runtime/api/process"
	"github.com/wippyai/runtime/api/relay"
	"github.com/wippyai/runtime/api/runtime"
	"github.com/wippyai/runtime/system/scheduler/pool"
)

// Pool creates processes on demand and destroys them after idle timeout.
// Starts with zero processes, scales up to MaxWorkers based on load.
type Pool struct {
	executors   sync.Pool
	lastUsed    time.Time
	dispatcher  dispatcher.Dispatcher
	hooks       pool.ExecutionHooks
	gate        *pool.AdmissionGate
	reaper      *time.Timer
	done        chan struct{}
	factory     process.FactoryFunc
	activeExec  sync.Map
	idle        []process.Process
	waiters     []chan struct{}
	idleTimeout time.Duration
	active      int
	maxWorkers  int
	started     bool
	mu          sync.Mutex
	closed      atomic.Bool
}

// Config configures the lazy pool.
type Config struct {
	MaxWorkers  int
	IdleTimeout time.Duration
}

// New creates a lazy pool that starts with zero processes.
func New(factory process.FactoryFunc, d dispatcher.Dispatcher, cfg Config, hooks ...pool.ExecutionHooks) (*Pool, error) {
	if cfg.MaxWorkers <= 0 {
		cfg.MaxWorkers = 16
	}
	if cfg.IdleTimeout <= 0 {
		cfg.IdleTimeout = 30 * time.Second
	}

	var hooksCfg pool.ExecutionHooks
	if len(hooks) > 0 {
		hooksCfg = hooks[0]
	}

	l := &Pool{
		factory:     factory,
		dispatcher:  d,
		hooks:       hooksCfg,
		maxWorkers:  cfg.MaxWorkers,
		idleTimeout: cfg.IdleTimeout,
		idle:        make([]process.Process, 0, cfg.MaxWorkers),
		done:        make(chan struct{}),
		gate:        pool.NewAdmissionGate(),
	}
	l.executors.New = func() any {
		return pool.NewExecutor(d).WithExecutionHooks(hooksCfg)
	}
	return l, nil
}

// Start enables idle expiry. A registered but unused function needs no
// background goroutine or timer.
func (l *Pool) Start() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.started = true
	l.armReaperLocked()
}

func (l *Pool) armReaperLocked() {
	if l.started && !l.closed.Load() && l.reaper == nil && l.active == 0 && len(l.idle) != 0 {
		l.reaper = time.AfterFunc(l.idleTimeout, l.reapIdle)
	}
}

// Stop shuts down and destroys all processes.
func (l *Pool) Stop() {
	if l.closed.Swap(true) {
		return
	}

	l.mu.Lock()
	if l.reaper != nil {
		l.reaper.Stop()
		l.reaper = nil
	}
	l.mu.Unlock()

	l.gate.Stop()

	close(l.done)

	l.mu.Lock()
	for _, proc := range l.idle {
		proc.Close()
	}
	l.idle = nil
	l.mu.Unlock()
}

// Call executes using an idle or newly created process.
func (l *Pool) Call(ctx context.Context, method string, input payload.Payloads) (*runtime.Result, error) {
	if !l.gate.Begin() {
		return nil, pool.ErrPoolClosed
	}
	defer l.gate.End()

	proc, err := l.acquire(ctx)
	if err != nil {
		return nil, err
	}

	pid, _ := runtime.GetFramePID(ctx)
	executor := l.executors.Get().(*pool.Executor)
	l.activeExec.Store(pid.UniqID, executor)

	result := executor.Run(ctx, proc, method, input)
	replace := errors.Is(result.Error, process.ErrProcessReplacementRequested)
	if replace {
		result.Error = nil
	}

	l.activeExec.Delete(pid.UniqID)
	executor.Reset()
	l.executors.Put(executor)

	l.release(proc, replace)
	return result, nil
}

// Send implements relay.Receiver. Routes package to target execution.
func (l *Pool) Send(pkg *relay.Package) error {
	return l.SendContext(context.Background(), pkg)
}

// SendContext implements relay.ContextSender. Routes package to target
// execution while honoring cancellation before queue admission.
func (l *Pool) SendContext(ctx context.Context, pkg *relay.Package) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	v, ok := l.activeExec.Load(pkg.Target.UniqID)
	if !ok {
		return process.ErrProcessNotFound
	}
	return v.(*pool.Executor).SendContext(ctx, pkg)
}

// acquire gets an idle process or creates a new one.
// Waits if at max workers until one becomes available or ctx is canceled.
func (l *Pool) acquire(ctx context.Context) (process.Process, error) {
	for {
		// Check context first
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-l.done:
			return nil, pool.ErrPoolClosed
		default:
		}

		l.mu.Lock()

		// Try to get idle process
		if len(l.idle) > 0 {
			proc := l.idle[len(l.idle)-1]
			l.idle[len(l.idle)-1] = nil
			l.idle = l.idle[:len(l.idle)-1]
			l.active++
			l.mu.Unlock()
			return proc, nil
		}

		// Check if we can create more
		if l.active < l.maxWorkers {
			l.active++
			l.mu.Unlock()

			// Create new process outside lock
			proc, err := l.factory()
			if err != nil {
				l.mu.Lock()
				l.active--
				l.armReaperLocked()
				// Wake one waiter on factory error
				if len(l.waiters) > 0 {
					waiter := l.waiters[0]
					l.waiters[0] = nil
					l.waiters = l.waiters[1:]
					l.mu.Unlock()
					select {
					case waiter <- struct{}{}:
					default:
					}
				} else {
					l.mu.Unlock()
				}
				return nil, err
			}

			return proc, nil
		}

		// At max workers - wait for signal via channel
		waiter := make(chan struct{}, 1)
		l.waiters = append(l.waiters, waiter)
		l.mu.Unlock()

		// Wait for worker release or context cancellation
		select {
		case <-waiter:
			// Woken up - retry
		case <-ctx.Done():
			// Remove from waiters
			l.mu.Lock()
			for i, w := range l.waiters {
				if w == waiter {
					l.waiters = slices.Delete(l.waiters, i, i+1)
					break
				}
			}
			l.mu.Unlock()
			return nil, ctx.Err()
		case <-l.done:
			return nil, pool.ErrPoolClosed
		}
	}
}

// release returns process to idle pool unless it requested replacement.
func (l *Pool) release(proc process.Process, replace bool) {
	l.mu.Lock()

	l.active--
	l.lastUsed = time.Now()
	if replace {
		l.armReaperLocked()
		if len(l.waiters) > 0 {
			waiter := l.waiters[0]
			l.waiters[0] = nil
			l.waiters = l.waiters[1:]
			l.mu.Unlock()
			proc.Close()
			select {
			case waiter <- struct{}{}:
			default:
			}
			return
		}
		l.mu.Unlock()
		proc.Close()
		return
	}

	// Wake one waiter if any
	if len(l.waiters) > 0 {
		l.idle = append(l.idle, proc)
		l.armReaperLocked()
		waiter := l.waiters[0]
		l.waiters[0] = nil
		l.waiters = l.waiters[1:]
		l.mu.Unlock()
		select {
		case waiter <- struct{}{}:
		default:
		}
		return
	}

	if l.closed.Load() {
		l.mu.Unlock()
		proc.Close()
		return
	}

	l.idle = append(l.idle, proc)
	l.armReaperLocked()
	l.mu.Unlock()
}

// reapIdle checks lastUsed again since another call may have finished
// during the timeout. Only the last release after activity arms a new timer.
func (l *Pool) reapIdle() {
	l.mu.Lock()
	defer l.mu.Unlock()

	l.reaper = nil
	if l.closed.Load() || l.active > 0 || len(l.idle) == 0 {
		return
	}
	if remaining := l.idleTimeout - time.Since(l.lastUsed); remaining > 0 {
		l.reaper = time.AfterFunc(remaining, l.reapIdle)
		return
	}
	for _, proc := range l.idle {
		proc.Close()
	}
	clear(l.idle)
	l.idle = l.idle[:0]
}
