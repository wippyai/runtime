// SPDX-License-Identifier: MPL-2.0

package supervisor

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	ctxapi "github.com/wippyai/runtime/api/context"
	securitysys "github.com/wippyai/runtime/system/security"

	"github.com/wippyai/runtime/api/supervisor"
	"github.com/wippyai/runtime/internal/backoff"
)

type ctrlKind int

const (
	ctrlStart ctrlKind = iota
	ctrlStop
	ctrlFailed
	ctrlExit
	ctrlRestart
	ctrlCleanupFailed
)

// controllable defines the interface for service lifecycle control operations.
type controllable interface {
	Start() error
	Stop() error
}

type ctrlOp struct {
	cleanup  *startupAttempt
	ctx      context.Context
	retry    context.Context
	result   chan error
	stopWait chan (<-chan struct{})
	stopDone <-chan struct{}
	kind     ctrlKind
	attempt  int32
	graceful bool
}

// Controller manages the lifecycle of a service.
type Controller struct {
	service          supervisor.Service
	root             context.Context
	ctx              context.Context
	setupErr         error
	stopFailure      error // lifecycle goroutine only
	stateChanged     chan struct{}
	onStateChange    func(State)
	cancel           context.CancelFunc
	ops              chan ctrlOp
	startCancel      context.CancelFunc
	completionCancel context.CancelFunc
	state            *internalState
	startAttempt     *startupAttempt
	stopDone         <-chan struct{} // lifecycle goroutine only
	runStart         time.Time
	config           supervisor.LifecycleConfig
	startMu          sync.Mutex
	startWG          sync.WaitGroup
	startupCompleted atomic.Bool
	startStopped     bool
	stopTimedOut     bool // lifecycle goroutine only
}

// NewController creates a new service lifecycle controller with the specified configuration.
// It manages service state transitions and handles retry policies for failed services.
func NewController(
	ctx context.Context,
	service supervisor.Service,
	config supervisor.LifecycleConfig,
	onStateChange func(status supervisor.Status, details any),
) *Controller {
	var handler func(State)
	if onStateChange != nil {
		handler = func(state State) { onStateChange(state.Status, state.Details) }
	}
	return newController(ctx, service, config, handler)
}

// newController gives the supervisor complete state snapshots while preserving
// NewController's status/details callback for existing callers.
func newController(
	ctx context.Context,
	service supervisor.Service,
	config supervisor.LifecycleConfig,
	onStateChange func(State),
) *Controller {
	ctrl := &Controller{
		service:       service,
		config:        config,
		state:         newInternalState(),
		onStateChange: onStateChange,
		stateChanged:  make(chan struct{}, 1),
		root:          ctx,
		ops:           make(chan ctrlOp, 10),
	}
	ctrl.setupErr = config.RetryPolicy.Validate()

	// Create isolated FrameContext for this service lifecycle.
	ctx, fc := ctxapi.ForkFrameContext(ctx)

	if config.Security != nil && ctrl.setupErr == nil {
		var securityErr error
		ctx, securityErr = securitysys.WithSecurityConfigE(ctx, config.Security)
		if securityErr != nil {
			ctrl.setupErr = fmt.Errorf("resolve service security: %w", securityErr)
		}
	}

	// Seal the frame since this is service-level and won't be modified
	fc.Seal()

	ctrl.ctx, ctrl.cancel = context.WithCancel(ctx)

	go func() {
		defer func() {
			// A canceled startup may still own external resources and context
			// values until its eventual result has been cleaned up.
			ctrl.startWG.Wait()
			ctxapi.ReleaseFrameContext(fc)
		}()
		ctrl.supervise()
	}()
	return ctrl
}

// Start initiates the service and transitions it to the running state.
func (c *Controller) Start() error {
	return c.startContext(context.Background())
}

// startContext starts the service while honoring the caller's lifecycle
// context. The controller root remains independent so a canceled supervisor
// run can still perform a bounded Stop afterward.
func (c *Controller) startContext(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	c.startMu.Lock()
	if c.startStopped {
		c.startMu.Unlock()
		return context.Canceled
	}
	c.state.setDesiredStatus(supervisor.StatusRunning)
	c.startMu.Unlock()
	if c.setupErr != nil {
		c.updateState(supervisor.StatusExited, c.setupErr)
		return c.setupErr
	}
	if c.config.Startup == supervisor.StartupComplete {
		// A new run satisfies dependents only after it completes again.
		c.startupCompleted.Store(false)
		waitCtx, cancel := context.WithCancel(ctx)
		stopPropagation := context.AfterFunc(c.ctx, cancel)
		c.startMu.Lock()
		c.completionCancel = cancel
		if c.startStopped {
			cancel()
		}
		c.startMu.Unlock()
		defer func() {
			stopPropagation()
			cancel()
			c.startMu.Lock()
			c.completionCancel = nil
			c.startMu.Unlock()
		}()
		ctx = waitCtx
	}
	if err := c.runCommand(ctrlOp{kind: ctrlStart, ctx: ctx}); err != nil {
		return err
	}
	if c.config.Startup == supervisor.StartupComplete {
		waiter, ok := c.service.(interface{ WaitCompletion(context.Context) error })
		if !ok {
			return ErrStartupCompletionUnsupported
		}
		if err := waiter.WaitCompletion(ctx); err != nil {
			return err
		}
		// Completion satisfies dependencies for this registration's lifetime,
		// independently of terminal status delivery or later stop commands.
		c.startupCompleted.Store(true)
	}
	return nil
}

func (c *Controller) dependencySatisfied() bool {
	return c.startupCompleted.Load() || c.State().Status == supervisor.StatusRunning
}

// Stop gracefully stops the service and transitions it to the stopped state.
func (c *Controller) Stop() error {
	return c.StopContext(context.Background())
}

// StopContext stops the service with ctx as an additional shutdown bound.
func (c *Controller) StopContext(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if c.setupErr != nil {
		c.state.setDesiredStatus(supervisor.StatusStopped)
		c.publishDesired()
		c.cancel()
		return nil
	}
	c.state.setDesiredStatus(supervisor.StatusStopped)
	c.startMu.Lock()
	completionCancel := c.completionCancel
	c.startMu.Unlock()
	if completionCancel != nil {
		completionCancel()
	}
	return c.runCommand(ctrlOp{kind: ctrlStop, ctx: ctx})
}

func (c *Controller) cancelStart() {
	c.startMu.Lock()
	// Supervisor shutdown and retirement are final for this controller.
	// Remember them even if a queued start has not registered its cancel yet.
	c.startStopped = true
	cancel := c.startCancel
	completionCancel := c.completionCancel
	c.startMu.Unlock()
	if cancel != nil {
		cancel()
	}
	if completionCancel != nil {
		completionCancel()
	}
}

// close releases the controller's supervision context after the service has
// been stopped or detached from the supervisor. Stop intentionally does not
// cancel this context because callers may retry a failed stop; once a
// controller is replaced or removed there is no future lifecycle work for it.
func (c *Controller) close() {
	c.cancel()
}

func (c *Controller) setStartCancel(cancel context.CancelFunc) bool {
	c.startMu.Lock()
	defer c.startMu.Unlock()
	if c.startStopped {
		cancel()
		return false
	}
	c.startCancel = cancel
	return true
}

func (c *Controller) clearStartCancel() {
	c.startMu.Lock()
	c.startCancel = nil
	c.startMu.Unlock()
}

func (c *Controller) startMayCompleteInBackground() bool {
	state := c.State()
	if err, ok := state.Details.(error); ok && isTerminalError(err) {
		return false
	}
	return state.Desired == supervisor.StatusRunning &&
		state.Status == supervisor.StatusFailed &&
		(c.config.RetryPolicy.MaxAttempts == 0 || int(state.RetryCount) < c.config.RetryPolicy.MaxAttempts)
}

func (c *Controller) startStateChanged() <-chan struct{} {
	return c.stateChanged
}

func (c *Controller) runCommand(op ctrlOp) error {
	op.result = make(chan error, 1)
	var opDone <-chan struct{}
	if op.ctx != nil {
		opDone = op.ctx.Done()
	}
	select {
	case c.ops <- op:
		select {
		case err := <-op.result:
			if err != nil && !errors.Is(err, context.Canceled) {
				return NewStopError(err)
			}
			return err
		case <-opDone:
			return op.ctx.Err()
		case <-c.ctx.Done():
			return NewSupervisorStoppedError(c.ctx.Err())
		}
	case <-opDone:
		return op.ctx.Err()
	case <-c.ctx.Done():
		return NewSupervisorStoppedError(c.ctx.Err())
	}
}

func (c *Controller) supervise() {
	var startCh chan<- error
	var exitCh chan any
	var pendingRestart <-chan struct{}
	var ctx context.Context
	var cancel context.CancelFunc
	var retryCancel context.CancelFunc
	retryBackoff := backoff.NewCalculator(c.config.RetryPolicy)
	restarts := restartWindow{policy: c.config.RetryPolicy.Intensity}
	cancelRetry := func() {
		if retryCancel != nil {
			retryCancel()
			retryCancel = nil
		}
	}
	defer cancelRetry()
	scheduleRetry := func(attempt int32) {
		cancelRetry()
		var retryCtx context.Context
		retryCtx, retryCancel = context.WithCancel(c.ctx)
		delay := retryBackoff.NextInterval()
		if attempt == 0 {
			// A planned code restart waits the initial interval but does not
			// consume the failure backoff sequence.
			retryBackoff.Reset()
		}
		go c.tryRetry(retryCtx, attempt, delay, c.startAttempt)
	}

	respondStart := func(err error) {
		if startCh != nil {
			select {
			case startCh <- err:
			case <-c.root.Done():
			}
			startCh = nil
		}
	}

	respondAndCancel := func(err error) {
		respondStart(err)
		if cancel != nil {
			cancel()
			cancel = nil
		}
	}

	for {
		select {
		case <-c.ctx.Done():
			if cancel != nil {
				cancel()
				cancel = nil
			}
			if startCh != nil {
				select {
				case startCh <- context.Canceled:
				case <-c.root.Done():
				}
			}
			return

		case op := <-c.ops:
			var err error
			switch op.kind {
			case ctrlCleanupFailed:
				if op.cleanup == c.startAttempt {
					cancelRetry()
					err = NewStartCleanupError(op.cleanup.cleanupErr)
					c.updateState(supervisor.StatusFailed, err)
					respondAndCancel(err)
				}
			case ctrlStop:
				cancelRetry()
				pendingRestart = nil
				if ctx == nil {
					break
				}
				stopCtx, cancelStop := boundControllerStopContext(ctx, op.ctx)
				err = c.tryStop(stopCtx)
				cancelStop()
				if err == nil {
					c.startAttempt = nil
				}
				c.stopFailure = err
				if cancel != nil {
					cancel()
					cancel = nil
				}
				if exitCh != nil {
					select {
					case <-exitCh:
					case <-c.ctx.Done():
					}
					exitCh = nil
				}
				respondAndCancel(context.Canceled)

			case ctrlExit, ctrlRestart:
				if op.stopDone != nil {
					if op.stopDone != pendingRestart {
						break
					}
					pendingRestart, c.stopFailure, c.startAttempt = nil, nil, nil
				}
				cancelRetry()
				if op.kind == ctrlRestart && op.graceful && ctx != nil {
					err = c.tryStop(context.WithoutCancel(ctx))
					c.stopFailure = err
					if err != nil {
						var stopDone <-chan struct{}
						if c.stopTimedOut && c.state.getDesiredStatus() == supervisor.StatusRunning {
							stopDone, pendingRestart = c.stopDone, c.stopDone
						}
						c.updateState(supervisor.StatusFailed, err)
						if op.stopWait != nil {
							op.stopWait <- stopDone
						}
						respondAndCancel(err)
						break
					}
				}
				if op.stopWait != nil {
					close(op.stopWait)
				}
				c.updateState(supervisor.StatusExited, nil)
				respondAndCancel(context.Canceled)
				if op.kind == ctrlRestart && c.state.getDesiredStatus() == supervisor.StatusRunning {
					c.state.resetRetryCount()
					retryBackoff.Reset()
					c.runStart = time.Time{}
					scheduleRetry(0)
				}

			case ctrlFailed:
				attempt := c.state.incRetryCount()
				c.updateState(supervisor.StatusFailed, c.State().Details)
				if c.state.getDesiredStatus() == supervisor.StatusRunning {
					if !c.runStart.IsZero() && time.Since(c.runStart) >= c.config.StableThreshold {
						c.state.resetRetryCount()
						retryBackoff.Reset()
						attempt = 1
					}
					c.runStart = time.Time{}
					if c.config.RetryPolicy.MaxAttempts == 0 || int(attempt) < c.config.RetryPolicy.MaxAttempts {
						scheduleRetry(attempt)
					}
				}
				continue

			case ctrlStart:
				if op.retry != nil && op.retry.Err() != nil {
					break
				}
				cancelRetry()
				if op.ctx != nil {
					if startErr := op.ctx.Err(); startErr != nil {
						c.state.setDesiredStatus(supervisor.StatusStopped)
						err = startErr
						break
					}
				}
				if c.state.getDesiredStatus() != supervisor.StatusRunning {
					err = context.Canceled
					break
				}
				if c.state.getCurrentStatus() == supervisor.StatusRunning {
					break
				}
				if c.stopFailure != nil {
					err = NewStartCleanupError(c.stopFailure)
					c.updateState(supervisor.StatusFailed, err)
					respondAndCancel(err)
					break
				}
				if pending := c.startAttempt; pending != nil && !pending.admitted {
					select {
					case <-pending.done:
						if pending.cleanupErr != nil {
							err = NewStartCleanupError(pending.cleanupErr)
							c.updateState(supervisor.StatusFailed, err)
							respondAndCancel(err)
							break
						}
					default:
						go c.queueAfterStartup(op, pending)
						c.publishDesired()
						continue
					}
					if err != nil {
						break
					}
				}
				if op.retry == nil {
					retryBackoff.Reset()
				}
				if op.retry != nil && op.attempt > 0 && !restarts.admit(time.Now()) {
					err = NewRestartIntensityError(*c.config.RetryPolicy.Intensity)
					c.updateState(supervisor.StatusExited, err)
					respondAndCancel(err)
					break
				}
				ctx, cancel = context.WithCancel(c.ctx)
				var stopStartPropagation func() bool
				if op.ctx != nil {
					stopStartPropagation = context.AfterFunc(op.ctx, cancel)
				}
				if !c.setStartCancel(cancel) {
					if stopStartPropagation != nil {
						stopStartPropagation()
					}
					err = context.Canceled
					break
				}
				detailsCh, sErr := c.tryStart(ctx, cancel)
				if stopStartPropagation != nil {
					stopStartPropagation()
				}
				c.clearStartCancel()
				if sErr != nil {
					if op.ctx != nil && op.ctx.Err() != nil {
						// The lifecycle operation was canceled by the supervisor
						// run context. Do not leave Desired=Running, otherwise the
						// retry policy can resurrect this generation after commit
						// cancellation. The root controller context remains alive
						// for an independent bounded Stop.
						c.state.setDesiredStatus(supervisor.StatusStopped)
						err = op.ctx.Err()
						c.updateState(supervisor.StatusFailed, err)
						respondAndCancel(err)
						break
					}
					if startCh == nil && op.result != nil {
						startCh = op.result
						op.result = nil
					}
					if isTerminalError(sErr) {
						c.updateState(supervisor.StatusExited, sErr)
						respondAndCancel(sErr)
						break
					}
					if c.state.getDesiredStatus() != supervisor.StatusRunning {
						respondStart(context.Canceled)
						break
					}
					attempt := c.state.incRetryCount()
					if c.config.RetryPolicy.MaxAttempts != 0 && int(attempt) >= c.config.RetryPolicy.MaxAttempts {
						err = context.DeadlineExceeded
						respondStart(err)
						break
					}
					scheduleRetry(attempt)
					break
				}
				pendingRestart = nil
				exitCh = make(chan any, 1)
				go c.monitor(ctx, exitCh, detailsCh)
				respondStart(nil)
			}

			// A command can change the desired status without a transition.
			c.publishDesired()

			if op.result != nil {
				select {
				case op.result <- err:
				case <-c.root.Done():
				}
			}
		}
	}
}

func (c *Controller) monitor(ctx context.Context, exitCh chan<- any, detailsCh <-chan any) {
	defer func() {
		if exitCh != nil {
			close(exitCh)
		}
	}()
	for {
		select {
		case <-ctx.Done():
			return
		case details, ok := <-detailsCh:
			if !ok {
				if c.state.getDesiredStatus() == supervisor.StatusRunning {
					select {
					case c.ops <- ctrlOp{kind: ctrlFailed}:
					case <-ctx.Done():
					}
				}
				return
			}
			if restart, ok := details.(supervisor.Restart); ok {
				var stopWait chan (<-chan struct{})
				if restart.Graceful {
					stopWait = make(chan (<-chan struct{}), 1)
				}
				select {
				case c.ops <- ctrlOp{kind: ctrlRestart, graceful: restart.Graceful, stopWait: stopWait}:
				case <-ctx.Done():
					return
				}
				if stopWait == nil {
					return
				}
				var stopDone <-chan struct{}
				select {
				case stopDone = <-stopWait:
				case <-ctx.Done():
					select {
					case stopDone = <-stopWait:
					default:
						return
					}
				}
				if stopDone == nil {
					return
				}
				close(exitCh)
				exitCh = nil
				// Keep watching detailsCh until the old incarnation ends and Stop returns.
				for ok := true; ok; {
					select {
					case _, ok = <-detailsCh:
					case <-c.ctx.Done():
						return
					}
				}
				select {
				case <-stopDone:
				case <-c.ctx.Done():
					return
				}
				select {
				case c.ops <- ctrlOp{kind: ctrlRestart, stopDone: stopDone}:
				case <-c.ctx.Done():
				}
				return
			}
			if err, isErr := details.(error); isErr && isTerminalError(err) {
				select {
				case c.ops <- ctrlOp{kind: ctrlExit}:
				case <-ctx.Done():
				}
				return
			}
			state := c.state.updateDetailsState(details)
			if c.onStateChange != nil {
				c.onStateChange(state)
			}
		}
	}
}

func (c *Controller) tryStart(ctx context.Context, cancel context.CancelFunc) (<-chan any, error) {
	c.updateState(
		supervisor.StatusStarting,
		fmt.Sprintf("attempt %d", c.state.getRetryCount()+1),
	)
	attempt := c.beginStartup(ctx)
	defer func() { attempt.decision <- attempt.admitted }()

	select {
	case result := <-attempt.result:
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if result.err != nil {
			if isTerminalError(result.err) {
				return nil, result.err
			}
			c.updateState(supervisor.StatusFailed, result.err)
			return nil, result.err
		}
		attempt.admitted = true
		c.runStart = time.Now()
		c.updateState(supervisor.StatusRunning, nil)
		return result.ch, nil
	case <-time.After(c.config.StartTimeout):
		cancel()
		c.updateState(supervisor.StatusFailed, "start timeout")
		return nil, ErrStartTimeout
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-c.ctx.Done():
		c.updateState(supervisor.StatusExited, "controller exited")
		return nil, supervisor.ErrExit
	}
}

type controllerStopBoundError struct {
	cause error
}

func (e *controllerStopBoundError) Error() string { return e.cause.Error() }
func (e *controllerStopBoundError) Unwrap() error { return e.cause }

func boundControllerStopContext(parent, bound context.Context) (context.Context, context.CancelFunc) {
	// Cleanup retains service values but is bounded independently of its run.
	parent = context.WithoutCancel(parent)
	deadlineCtx := parent
	cancelDeadline := func() {}
	if deadline, ok := bound.Deadline(); ok {
		deadlineCtx, cancelDeadline = context.WithDeadlineCause(
			parent,
			deadline,
			&controllerStopBoundError{cause: context.DeadlineExceeded},
		)
	}
	ctx, cancel := context.WithCancelCause(deadlineCtx)
	propagate := func() {
		cause := bound.Err()
		if cause == nil {
			cause = context.Canceled
		}
		cancel(&controllerStopBoundError{cause: cause})
	}
	stopPropagation := context.AfterFunc(bound, propagate)
	if bound.Err() != nil {
		propagate()
	}
	return ctx, func() {
		stopPropagation()
		cancel(nil)
		cancelDeadline()
	}
}

func (c *Controller) tryStop(ctx context.Context) error {
	c.stopTimedOut = false
	status := c.state.getCurrentStatus()
	if status == supervisor.StatusStopped || status == supervisor.StatusExited {
		return nil
	}
	c.updateState(supervisor.StatusStopping, nil)
	resultCh := make(chan error, 1)
	done := make(chan struct{})
	c.stopDone = done
	stopCtx, cancel := context.WithTimeout(ctx, c.config.StopTimeout)
	defer cancel()
	pending := c.startAttempt
	go func() {
		defer close(done)
		var err error
		if pending != nil && !pending.admitted {
			select {
			case <-pending.done:
				if pending.lateSuccess && pending.cleanupErr == nil {
					err = pending.cleanupErr
				} else {
					err = c.service.Stop(stopCtx)
				}
			case <-stopCtx.Done():
				err = stopCtx.Err()
			}
		} else {
			err = c.service.Stop(stopCtx)
		}
		select {
		case resultCh <- err:
		case <-stopCtx.Done():
		}
	}()
	select {
	case err := <-resultCh:
		var boundErr *controllerStopBoundError
		if errors.As(context.Cause(ctx), &boundErr) {
			c.updateState(supervisor.StatusFailed, boundErr)
			return boundErr
		}
		if err != nil {
			c.updateState(supervisor.StatusFailed, err)
			return err
		}
		c.updateState(supervisor.StatusStopped, nil)
		return err
	case <-stopCtx.Done():
		cause := context.Cause(ctx)
		var boundErr *controllerStopBoundError
		if errors.As(cause, &boundErr) {
			c.updateState(supervisor.StatusFailed, boundErr)
			return boundErr
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			c.updateState(supervisor.StatusFailed, ctxErr)
			return ctxErr
		}
		c.stopTimedOut = true
		c.updateState(supervisor.StatusFailed, "stop timeout after "+c.config.StopTimeout.String())
		return NewStopTimeoutError(c.config.StopTimeout)
	}
}

func (c *Controller) tryRetry(ctx context.Context, attempt int32, delay time.Duration, pending *startupAttempt) {
	if int(attempt) >= c.config.RetryPolicy.MaxAttempts && c.config.RetryPolicy.MaxAttempts != 0 {
		return
	}
	if c.state.getDesiredStatus() != supervisor.StatusRunning {
		return
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-timer.C:
		if pending != nil {
			select {
			case <-pending.done:
			case <-ctx.Done():
				return
			}
		}
		if c.state.getDesiredStatus() != supervisor.StatusRunning {
			return
		}
		select {
		case c.ops <- ctrlOp{kind: ctrlStart, attempt: attempt, retry: ctx}:
		case <-ctx.Done():
		}
	case <-ctx.Done():
	}
}

// State returns the current public state of the service, including status,
// details, desired state, retry count, and last update time.
func (c *Controller) State() State {
	return c.state.publicState()
}

// Service returns the service instance this controller supervises. It is fixed
// for the controller's lifetime; adopting a replacement instance means retiring
// the controller and creating a new one.
func (c *Controller) Service() supervisor.Service {
	return c.service
}

func (c *Controller) updateState(status supervisor.Status, details any) {
	c.publish(c.state.updateState(status, details))
}

// publishDesired publishes a desired status that no transition carries.
func (c *Controller) publishDesired() {
	if state, ok := c.state.unpublishedDesired(); ok {
		c.publish(state)
	}
}

func (c *Controller) publish(state State) {
	if c.onStateChange != nil {
		c.onStateChange(state)
	}
	select {
	case c.stateChanged <- struct{}{}:
	default:
	}
}
