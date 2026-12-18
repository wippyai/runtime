// SPDX-License-Identifier: MPL-2.0

// Package runner provides implementations for running registry operations
package runner

import (
	"context"
	"errors"
	"sort"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	apierror "github.com/wippyai/runtime/api/error"
	"github.com/wippyai/runtime/api/event"
	"github.com/wippyai/runtime/api/registry"
	"go.uber.org/zap"
)

// runnerBuilder defines the operations needed by BusRunner for state transitions
type runnerBuilder interface {
	ValidateOperation(registry.StateMap, registry.Operation) error
	ApplyOperation(registry.StateMap, registry.Operation) (registry.StateMap, error)
	BuildDelta(registry.State, registry.State) (registry.ChangeSet, error)
}

// privateStateBuilder can update the runner's unshared transaction map without
// copying it after every accepted entry. The initial and rollback maps are
// separate; entry delivery and acceptance still precede every state change.
type privateStateBuilder interface {
	ApplyOperationToPrivateState(registry.StateMap, registry.Operation) error
}

// changeSetSorter orders a changeset in dependency order when supported by the
// runner's builder.
type changeSetSorter interface {
	SortChangeSet(fromState registry.State, cs registry.ChangeSet) (registry.ChangeSet, error)
}

// BusRunner executes registry operations sequentially through an event bus, handling
// state transitions, rollbacks, and error handling. It maintains operation order
// and provides transactional semantics through the event bus.
type BusRunner struct {
	bus                     event.Bus
	builder                 runnerBuilder
	dispatch                registry.DispatchPolicy
	staleSource             registry.StaleEntrySource
	transactionParticipants func() []string
	kindHandled             func(registry.Kind) bool
	log                     *zap.Logger
	staleSourceMu           sync.RWMutex
	txSeq                   atomic.Uint64
	// waitTimeout caps how long a subscribed listener may hold an operation.
	// Zero leaves the wait bounded by the operation context alone, which is
	// what handlers that compile or analyze an entry need.
	waitTimeout time.Duration
}

// cleanupBudget bounds rollback and discard after the operation context is
// gone. The original context can no longer supply a deadline there, and no
// configured cap is required, so cleanup gets its own fixed budget: it must
// terminate, and it only replays operations whose listeners already answered.
const cleanupBudget = 30 * time.Second

// Option configures BusRunner behavior.
type Option func(*BusRunner)

// WithDispatchPolicy sets the dispatch policy for operations.
func WithDispatchPolicy(policy registry.DispatchPolicy) Option {
	return func(br *BusRunner) {
		br.dispatch = policy
	}
}

// WithEventWaitTimeout caps how long the runner waits for an accept or reject
// from a subscribed listener. A non-positive timeout removes the cap, leaving
// the wait bounded by the operation context.
func WithEventWaitTimeout(timeout time.Duration) Option {
	return func(br *BusRunner) {
		if timeout < 0 {
			timeout = 0
		}
		br.waitTimeout = timeout
	}
}

// WithKindHandlerCheck supplies the predicate that reports whether any
// registered handler replies to entry events for an entry kind. Entry events
// reach every registry handler on the bus and each filters by entry kind
// itself, so the bus alone cannot answer this; without the predicate the
// runner only knows whether anything is subscribed at all.
func WithKindHandlerCheck(fn func(registry.Kind) bool) Option {
	return func(br *BusRunner) {
		br.kindHandled = fn
	}
}

// WithTransactionParticipants configures the handlers that must acknowledge
// registry.begin/commit/discard before a transition can continue.
func WithTransactionParticipants(fn func() []string) Option {
	return func(br *BusRunner) {
		br.transactionParticipants = fn
	}
}

// WithStaleEntrySource configures the source consulted before TxCommit to
// re-apply resident entries whose externally resolved inputs changed during
// the transition.
func WithStaleEntrySource(source registry.StaleEntrySource) Option {
	return func(br *BusRunner) {
		br.staleSource = source
	}
}

// SetStaleEntrySource installs or replaces the stale entry source used before
// TxCommit.
func (br *BusRunner) SetStaleEntrySource(source registry.StaleEntrySource) {
	br.staleSourceMu.Lock()
	br.staleSource = source
	br.staleSourceMu.Unlock()
}

func (br *BusRunner) getStaleEntrySource() registry.StaleEntrySource {
	br.staleSourceMu.RLock()
	source := br.staleSource
	br.staleSourceMu.RUnlock()
	return source
}

// NewBusRunner creates a new BusRunner. This is a sequential bus, order of operations matter.
func NewBusRunner(bus event.Bus, log *zap.Logger, builder runnerBuilder, opts ...Option) *BusRunner {
	br := &BusRunner{
		bus:     bus,
		log:     log,
		builder: builder,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(br)
		}
	}
	return br
}

// Transition applies a series of operations to transform the registry from an
// initial state to a new state. The changeset is dispatched in the order
// provided by the upstream topological sort. Operations that reject with a
// NotFound-class error (indicating their listener could not find a sibling
// entry the listener depends on) are deferred and retried after the rest of
// the pass completes; the loop iterates until every operation has either been
// accepted, failed non-deferrably, or made zero progress in a full pass.
//
// This self-healing apply path makes boot ordering correct regardless of
// whether every cross-entry dependency is declared via a topology resolver
// pattern: declared deps short-circuit the loop to a single pass; undeclared
// deps converge in O(dependency depth) passes. The deterministic sort fixes
// in PR #270 are preserved upstream, so the order operations are tried in is
// stable across runs.
//
// If any operation fails non-deferrably, or no pass makes progress while
// rejections remain, abort runs first, then every accepted operation is rolled
// back to the initial state and the transaction is discarded. Every failed
// return runs abort exactly once.
func (br *BusRunner) Transition(
	ctx context.Context,
	initialState registry.State,
	cs registry.ChangeSet,
	abort func(context.Context),
) (registry.State, error) {
	currentState := newStateMap(initialState)
	originalState := newStateMap(initialState) // Keep a copy of the original state for rollbacks

	txPath := br.nextTransactionPath()
	txParticipants, err := br.registryTransactionParticipants()
	if err != nil {
		runAbort(ctx, abort)
		return stateMapToSlice(currentState), err
	}
	if err := br.dispatchTransaction(ctx, txParticipants, registry.TxBegin, txPath, nil); err != nil {
		runAbort(ctx, abort)
		return stateMapToSlice(currentState), err
	}

	nextState, err := br.applyChangeSet(ctx, currentState, cs)
	if err != nil {
		if ctx.Err() != nil {
			rolled := br.cancelTransition(ctx, txParticipants, txPath, originalState, nextState, nil, abort, err)
			return stateMapToSlice(rolled), err
		}
		br.log.Error("operation failed, initiating rollback", zap.Error(err))
		runAbort(ctx, abort)
		rolled := br.rollback(ctx, originalState, nextState)
		if discardErr := br.dispatchTransaction(ctx, txParticipants, registry.TxDiscard, txPath, err); discardErr != nil {
			br.log.Error("failed to discard transaction", zap.Error(discardErr))
		}
		return stateMapToSlice(rolled), err
	}
	currentState = nextState

	var refreshed []registry.ID
	if source := br.getStaleEntrySource(); source != nil {
		var settleErr error
		currentState, refreshed, settleErr = br.settleStaleEntries(ctx, currentState, source)
		if settleErr != nil {
			if ctx.Err() != nil {
				rolled := br.cancelTransition(ctx, txParticipants, txPath, originalState, currentState, refreshed, abort, settleErr)
				return stateMapToSlice(rolled), settleErr
			}
			br.log.Error("stale entry settle failed, initiating rollback", zap.Error(settleErr))
			runAbort(ctx, abort)
			rolled := br.rollbackWithRefreshed(ctx, originalState, currentState, refreshed)
			if discardErr := br.dispatchTransaction(ctx, txParticipants, registry.TxDiscard, txPath, settleErr); discardErr != nil {
				br.log.Error("failed to discard transaction", zap.Error(discardErr))
			}
			return stateMapToSlice(rolled), settleErr
		}
	}

	if ctxErr := ctx.Err(); ctxErr != nil {
		rolled := br.cancelTransition(ctx, txParticipants, txPath, originalState, currentState, refreshed, abort, ctxErr)
		return stateMapToSlice(rolled), ctxErr
	}
	if err := br.dispatchTransaction(ctx, txParticipants, registry.TxCommit, txPath, nil); err != nil {
		br.log.Error("transaction commit failed, initiating rollback", zap.Error(err))
		if ctx.Err() != nil {
			newState := br.cancelTransition(ctx, txParticipants, txPath, originalState, currentState, refreshed, abort, err)
			return stateMapToSlice(newState), err
		}
		runAbort(ctx, abort)
		newState := br.rollbackWithRefreshed(ctx, originalState, currentState, refreshed)
		if discardErr := br.dispatchTransaction(ctx, txParticipants, registry.TxDiscard, txPath, err); discardErr != nil {
			br.log.Error("failed to discard transaction after commit failure", zap.Error(discardErr))
		}
		return stateMapToSlice(newState), err
	}

	return stateMapToSlice(currentState), nil
}

func (br *BusRunner) applyChangeSet(
	ctx context.Context,
	currentState registry.StateMap,
	cs registry.ChangeSet,
) (registry.StateMap, error) {
	remaining := append(registry.ChangeSet(nil), cs...)
	pass := 0

	for len(remaining) > 0 {
		pass++
		var (
			deferred       registry.ChangeSet
			lastDeferErr   error
			fatalErr       error
			fatalState     registry.StateMap
			progressed     bool
			retriedCount   int
			deferredFirstP = pass == 1
		)

		for _, op := range remaining {
			newState, opErr := br.applyOperation(ctx, currentState, op)
			if opErr == nil {
				currentState = newState
				if ctxErr := ctx.Err(); ctxErr != nil {
					return currentState, ctxErr
				}
				progressed = true
				if !deferredFirstP {
					retriedCount++
					br.log.Info("operation accepted on retry",
						zap.String("entry_id", op.Entry.ID.String()),
						zap.String("op_kind", op.Kind),
						zap.Int("pass", pass))
				}
				continue
			}
			if ctx.Err() != nil {
				return currentState, opErr
			}
			if isDeferrable(opErr) {
				lastDeferErr = opErr
				deferred = append(deferred, op)
				br.log.Info("operation deferred for retry",
					zap.String("entry_id", op.Entry.ID.String()),
					zap.String("op_kind", op.Kind),
					zap.Int("pass", pass),
					zap.Error(opErr))
				continue
			}
			fatalErr = opErr
			fatalState = newState
			break
		}

		if fatalErr != nil {
			return fatalState, fatalErr
		}

		if len(deferred) == 0 {
			if retriedCount > 0 {
				br.log.Info("apply converged after deferral",
					zap.Int("passes", pass),
					zap.Int("retried_ops", retriedCount))
			}
			break
		}

		if !progressed {
			unresolved := make([]registry.ID, 0, len(deferred))
			for _, op := range deferred {
				unresolved = append(unresolved, op.Entry.ID)
			}
			finalErr := NewUnresolvedDependenciesError(unresolved, lastDeferErr)
			br.log.Warn("operations rejected after retries",
				zap.Int("passes", pass),
				zap.Strings("unresolved", idStrings(unresolved)),
				zap.Error(finalErr))
			return currentState, finalErr
		}

		remaining = deferred
	}

	return currentState, nil
}

// settleStaleEntries re-applies, inside the transaction, the resident entries
// that definition changes made by this transition left stale. It returns the
// entries it re-applied so a rollback can restore them.
func (br *BusRunner) settleStaleEntries(
	ctx context.Context,
	currentState registry.StateMap,
	source registry.StaleEntrySource,
) (registry.StateMap, []registry.ID, error) {
	var rounds SettleRounds
	for {
		if err := ctx.Err(); err != nil {
			return currentState, rounds.Refreshed(), err
		}

		batch, err := source.DrainStale(ctx, registry.StaleDrainInTransaction)
		if err != nil {
			return currentState, rounds.Refreshed(), err
		}

		ops := buildResidentRefreshOps(currentState, batch.Entries)
		if len(ops) == 0 {
			return currentState, rounds.Refreshed(), nil
		}

		ids := make([]registry.ID, len(ops))
		for i, op := range ops {
			ids[i] = op.Entry.ID
		}
		if err := rounds.Next(ids, batch.Variables); err != nil {
			return currentState, rounds.Refreshed(), err
		}

		sortedOps, err := br.sortRefreshOps(currentState, ops)
		if err != nil {
			return currentState, rounds.Refreshed(), NewApplyChangeError(err)
		}

		nextState, err := br.applyChangeSet(ctx, currentState, sortedOps)
		if err != nil {
			return nextState, rounds.Refreshed(), err
		}
		currentState = nextState
	}
}

func (br *BusRunner) sortRefreshOps(state registry.StateMap, ops registry.ChangeSet) (registry.ChangeSet, error) {
	if len(ops) <= 1 {
		return ops, nil
	}
	sorter, ok := br.builder.(changeSetSorter)
	if !ok {
		return ops, nil
	}
	return sorter.SortChangeSet(stateMapToSlice(state), ops)
}

func buildResidentRefreshOps(state registry.StateMap, ids []registry.ID) registry.ChangeSet {
	if len(ids) == 0 || len(state) == 0 {
		return nil
	}
	ops := make(registry.ChangeSet, 0, len(ids))
	seen := make(map[registry.ID]struct{}, len(ids))
	for _, rawID := range ids {
		entry, ok := lookupStateEntry(state, rawID)
		if !ok {
			continue
		}
		canon := entry.ID.Canonical()
		if _, dup := seen[canon]; dup {
			continue
		}
		seen[canon] = struct{}{}
		original := entry
		ops = append(ops, registry.Operation{
			Kind:          registry.EntryUpdate,
			Entry:         entry,
			OriginalEntry: &original,
		})
	}
	return ops
}

func lookupStateEntry(state registry.StateMap, id registry.ID) (registry.Entry, bool) {
	if entry, ok := state[id]; ok {
		return entry, true
	}
	canon := id.Canonical()
	if entry, ok := state[canon]; ok {
		return entry, true
	}
	return registry.Entry{}, false
}

func (br *BusRunner) cancelTransition(
	ctx context.Context,
	participants []string,
	txPath event.Path,
	originalState, currentState registry.StateMap,
	refreshed []registry.ID,
	abort func(context.Context),
	cause error,
) registry.StateMap {
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), br.cleanupTimeout())
	defer cancel()

	runAbort(cleanupCtx, abort)
	rolled := br.rollbackWithRefreshed(cleanupCtx, originalState, currentState, refreshed)
	if err := br.dispatchTransaction(cleanupCtx, participants, registry.TxDiscard, txPath, cause); err != nil {
		br.log.Error("failed to discard canceled transaction", zap.Error(err))
	}
	return rolled
}

// runAbort withdraws the external state prepared for a failed transition
// before any accepted operation is reversed.
func runAbort(ctx context.Context, abort func(context.Context)) {
	if abort != nil {
		abort(ctx)
	}
}

// isDeferrable reports whether a failed operation can be retried after the
// rest of the changeset has been dispatched. Listener errors are wrapped by
// NewOperationRejectedError as apierror.Invalid with the original error
// chained as Cause, so the unwrap walk inspects every layer and returns true
// if any of them carries apierror.NotFound.
func isDeferrable(err error) bool {
	cur := err
	for cur != nil {
		var apiErr apierror.Error
		if errors.As(cur, &apiErr) {
			if apiErr.Kind() == apierror.NotFound {
				return true
			}
			cur = errors.Unwrap(apiErr)
			continue
		}
		cur = errors.Unwrap(cur)
	}
	return false
}

func idStrings(ids []registry.ID) []string {
	out := make([]string, len(ids))
	for i, id := range ids {
		out[i] = id.String()
	}
	return out
}

func (br *BusRunner) nextTransactionPath() event.Path {
	return "registry.tx/" + strconv.FormatUint(br.txSeq.Add(1), 10)
}

func (br *BusRunner) registryTransactionParticipants() ([]string, error) {
	if br.transactionParticipants == nil {
		return nil, nil
	}
	raw := br.transactionParticipants()
	seen := make(map[string]struct{}, len(raw))
	participants := make([]string, 0, len(raw))
	for _, id := range raw {
		if id == "" {
			continue
		}
		if _, exists := seen[id]; exists {
			return nil, NewDuplicateTransactionParticipantError(id)
		}
		seen[id] = struct{}{}
		participants = append(participants, id)
	}
	sort.Strings(participants)
	return participants, nil
}

type transactionWaiter struct {
	waiter event.AwaitWaiter
	id     string
}

func (br *BusRunner) dispatchTransaction(ctx context.Context, participants []string, kind event.Kind, txPath event.Path, data any) error {
	path := transactionEventPath(txPath, kind)
	waiters, err := br.prepareTransactionWaiters(ctx, participants, path)
	if err != nil {
		return err
	}
	defer closeTransactionWaiters(waiters)

	br.bus.Send(ctx, event.Event{
		System: registry.System,
		Kind:   kind,
		Path:   path,
		Data:   data,
	})

	accepted := 0
	rejected := false
	var rejectErr error
	for _, prepared := range waiters {
		result := prepared.waiter.Wait()
		if result.Accepted {
			accepted++
			br.log.Debug("received transaction accept event",
				zap.String("kind", kind),
				zap.String("path", path),
				zap.String("participant", prepared.id),
				zap.Int("accepted", accepted),
				zap.Int("expected", len(participants)))
			continue
		}

		if result.Event.Kind == "" {
			if ctx.Err() != nil {
				return NewTransactionRejectedError(kind, ctx.Err())
			}
			return NewTransactionTimeoutError(kind, br.waitTimeout, len(participants), accepted)
		}

		rejected = true
		if rejectErr == nil {
			rejectErr = result.Error
		} else if result.Error != nil {
			rejectErr = errors.Join(rejectErr, result.Error)
		}
	}
	if rejected {
		return NewTransactionRejectedError(kind, rejectErr)
	}
	return nil
}

func (br *BusRunner) prepareTransactionWaiters(ctx context.Context, participants []string, path event.Path) ([]transactionWaiter, error) {
	waiters := make([]transactionWaiter, 0, len(participants))
	for _, id := range participants {
		waiter, err := br.prepareWaiter(ctx, registry.TxResult, participantReplyPath(path, id))
		if err != nil {
			closeTransactionWaiters(waiters)
			return nil, err
		}
		waiters = append(waiters, transactionWaiter{id: id, waiter: waiter})
	}
	return waiters, nil
}

func closeTransactionWaiters(waiters []transactionWaiter) {
	for _, prepared := range waiters {
		prepared.waiter.Close()
	}
}

func transactionEventPath(txPath event.Path, kind event.Kind) event.Path {
	return txPath + "/" + kind
}

func participantReplyPath(path event.Path, participantID string) event.Path {
	return path + "/" + participantID
}

func (br *BusRunner) prepareWaiter(ctx context.Context, kind event.Kind, path event.Path) (event.AwaitWaiter, error) {
	awaitSvc := event.GetAwaitService(ctx)
	if awaitSvc == nil {
		return nil, NewAwaitServiceMissingError()
	}
	return awaitSvc.Prepare(ctx, registry.System, kind, path, br.awaitTimeout())
}

// awaitTimeout translates the configured cap into an AwaitService budget.
// Without a cap the wait follows the operation context, so a listener doing
// real work is never cut off by a fixed guess.
func (br *BusRunner) awaitTimeout() time.Duration {
	if br.waitTimeout > 0 {
		return br.waitTimeout
	}
	return event.ContextBoundAwait
}

// cleanupTimeout bounds the post-cancellation cleanup context.
func (br *BusRunner) cleanupTimeout() time.Duration {
	if br.waitTimeout > 0 {
		return br.waitTimeout
	}
	return cleanupBudget
}

// hasListener reports whether an accept or reject can ever arrive for an
// operation. The bus answers the coarse half: whether anything at all is
// subscribed to registry operation events. The kind predicate answers the rest,
// because every registry handler subscribes to the same operation events and
// filters by entry kind inside its own handler.
func (br *BusRunner) hasListener(op registry.Operation) bool {
	if !br.bus.HasSubscribers(registry.System, op.Kind) {
		return false
	}
	if br.kindHandled == nil {
		return true
	}
	return br.kindHandled(op.Entry.Kind)
}

func (br *BusRunner) applyOperation(
	ctx context.Context,
	state registry.StateMap,
	op registry.Operation,
) (registry.StateMap, error) {
	if err := br.builder.ValidateOperation(state, op); err != nil {
		existing, exists := state[op.Entry.ID]
		existingKind := ""
		if exists {
			existingKind = existing.Kind
		}
		br.log.Warn("invalid operation",
			zap.String("op_kind", op.Kind),
			zap.String("entry_id", op.Entry.ID.String()),
			zap.String("entry_kind", op.Entry.Kind),
			zap.Bool("exists", exists),
			zap.String("existing_kind", existingKind),
			zap.Error(err))
		return state, NewInvalidOperationError(err)
	}

	if op.Entry.Kind == "" {
		// resolve from reg or fail
		entry, ok := state[op.Entry.ID]
		if !ok {
			return state, NewEntryKindNotFoundError(op.Entry.ID)
		}

		op.Entry.Kind = entry.Kind
	}

	mode := registry.DispatchEvents
	if br.dispatch != nil {
		mode = br.dispatch.Mode(op)
	}
	if mode == registry.DispatchInternal {
		// with entry events we dont propagate any events and handle them internally
		// use registry.entry for dynamic configs
		newState, err := br.applyPrivateStateOperation(state, op)
		if err != nil {
			return state, NewApplyChangeError(err)
		}

		return newState, nil
	}

	if !br.hasListener(op) {
		br.log.Error("no listener answers registry operations for this entry kind",
			zap.String("id", op.Entry.ID.String()),
			zap.String("kind", op.Entry.Kind),
			zap.String("operation", op.Kind))
		return state, NewNoListenerError(op.Entry.ID, op.Entry.Kind)
	}

	waiter, err := br.prepareWaiter(ctx, registry.EntryResult, op.Entry.ID.String())
	if err != nil {
		return state, err
	}
	defer waiter.Close()

	// send the operation event
	br.bus.Send(ctx, event.Event{
		System: registry.System,
		Kind:   op.Kind,
		Path:   op.Entry.ID.String(),
		Data:   op.Entry,
	})

	result := waiter.Wait()
	if result.Accepted {
		br.log.Debug("received accept event",
			zap.String("id", op.Entry.ID.String()),
			zap.String("system", result.Event.System),
			zap.String("kind", result.Event.Kind))

		newState, err := br.applyPrivateStateOperation(state, op)
		if err != nil {
			return state, NewApplyChangeError(err)
		}
		return newState, nil
	}

	if result.Event.Kind != "" {
		br.log.Debug("received reject event",
			zap.String("id", op.Entry.ID.String()))
		return state, NewOperationRejectedError(op.Entry.ID, result.Error)
	}

	if ctx.Err() != nil {
		return state, NewOperationCanceledError(op.Entry.ID, op.Entry.Kind, ctx.Err())
	}
	br.log.Error("event handler timeout - subscribed listener did not accept or reject in time",
		zap.String("id", op.Entry.ID.String()),
		zap.String("kind", op.Entry.Kind),
		zap.String("operation", op.Kind),
		zap.Duration("timeout", br.waitTimeout),
		zap.String("hint", "raise or clear registry.event_wait_timeout when the handler legitimately needs longer"))
	return state, NewEventHandlerTimeoutError(br.waitTimeout, op.Entry.ID, op.Entry.Kind)
}

func (br *BusRunner) applyPrivateStateOperation(state registry.StateMap, op registry.Operation) (registry.StateMap, error) {
	if builder, ok := br.builder.(privateStateBuilder); ok {
		return state, builder.ApplyOperationToPrivateState(state, op)
	}
	return br.builder.ApplyOperation(state, op)
}

func (br *BusRunner) rollback(
	ctx context.Context,
	originalState, currentState registry.StateMap,
) registry.StateMap {
	return br.rollbackWithRefreshed(ctx, originalState, currentState, nil)
}

func (br *BusRunner) rollbackWithRefreshed(
	ctx context.Context,
	originalState, currentState registry.StateMap,
	refreshed []registry.ID,
) registry.StateMap {
	br.log.Debug("starting rollback")

	// Convert states to registry.State format for BuildDelta
	fromState := stateMapToSlice(currentState)
	toState := stateMapToSlice(originalState)

	// Use BuildDelta to generate ordered operations
	delta, err := br.builder.BuildDelta(fromState, toState)
	if err != nil {
		br.log.Error("failed to build rollback delta", zap.Error(err))
		return currentState
	}

	br.log.Debug("rollback delta calculated", zap.Any("delta", delta))

	reapplied := make(map[registry.ID]struct{}, len(delta))
	// Apply rollback operations
	for _, op := range delta {
		br.log.Debug("applying rollback operation",
			zap.String("kind", op.Kind),
			zap.String("id", op.Entry.ID.String()),
			zap.Any("meta", op.Entry.Meta))

		reapplied[op.Entry.ID.Canonical()] = struct{}{}
		newState, err := br.applyOperation(ctx, currentState, op)
		if err != nil {
			br.log.Error("failed to apply rollback operation",
				zap.Any("operation", op),
				zap.Error(err))
			// Continue trying other operations instead of returning
			continue
		}
		currentState = newState
	}

	if len(refreshed) == 0 || len(delta) == 0 {
		return currentState
	}

	// Entries refreshed in-place during boundary 1 are identical between
	// originalState and currentState, so BuildDelta omits them. Re-apply their
	// original entries now that the primary delta has rolled back.
	var restoreIDs []registry.ID
	for _, id := range refreshed {
		canon := id.Canonical()
		if _, done := reapplied[canon]; done {
			continue
		}
		if _, exists := lookupStateEntry(originalState, id); exists {
			restoreIDs = append(restoreIDs, id)
		}
	}
	restoreOps := buildResidentRefreshOps(originalState, restoreIDs)
	if len(restoreOps) == 0 {
		return currentState
	}
	if sorted, sortErr := br.sortRefreshOps(currentState, restoreOps); sortErr == nil {
		restoreOps = sorted
	}
	for _, op := range restoreOps {
		newState, err := br.applyOperation(ctx, currentState, op)
		if err != nil {
			br.log.Error("failed to restore refreshed entry during rollback",
				zap.String("id", op.Entry.ID.String()),
				zap.Error(err))
			continue
		}
		currentState = newState
	}
	return currentState
}

// newStateMap creates a StateMap from a State slice
func newStateMap(state registry.State) registry.StateMap {
	m := make(registry.StateMap)
	for _, entry := range state {
		m[entry.ID] = entry
	}
	return m
}

// stateMapToSlice converts a StateMap to a State slice
func stateMapToSlice(sm registry.StateMap) registry.State {
	slice := make(registry.State, 0, len(sm))
	for _, entry := range sm {
		slice = append(slice, entry)
	}
	return slice
}
