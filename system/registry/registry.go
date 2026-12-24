// SPDX-License-Identifier: MPL-2.0

package registry

import (
	"context"
	"errors"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"go.uber.org/zap"

	apierror "github.com/wippyai/runtime/api/error"
	"github.com/wippyai/runtime/api/registry"
	"github.com/wippyai/runtime/internal/version"
	regexp "github.com/wippyai/runtime/system/registry/expansion"
	"github.com/wippyai/runtime/system/registry/topology"
)

// indexedSortBuilder is the optional capability that lets Reg.Apply call
// SortChangeSetWithIndex instead of the legacy SortChangeSet. The in-tree
// *topology.StateBuilder satisfies it; out-of-tree builders fall back to the
// O(N x P x T) legacy path automatically.
type indexedSortBuilder interface {
	SortChangeSetWithIndex(fromState registry.State, cs registry.ChangeSet, depIdx *topology.DepIndex) (registry.ChangeSet, error)
}

type Reg struct {
	currentVersion    registry.Version
	runner            registry.Runner
	builder           registry.StateBuilder
	resolver          registry.DependencyResolver
	history           registry.History
	overlays          map[string]registry.State
	currentResolution *registry.DependencyResolution
	stateIndex        map[registry.ID]int
	directivesByKind  map[registry.Kind][]registry.Directive
	log               *zap.Logger
	depIndex          *topology.DepIndex
	overlayOwners     map[registry.ID]string
	overlayShadows    map[registry.ID]overlayShadow
	overlayGeneration map[string]uint64
	loadedCh          chan struct{}
	snapshot          atomic.Pointer[registry.Snapshot]
	state             registry.State
	baseline          registry.State
	stateRevision     uint64
	overlayEpoch      uint64
	overlayFloor      uint64
	versionNum        atomic.Uint64
	mu                sync.RWMutex
	applyMu           sync.Mutex
	loadedOnce        sync.Once
	stateLoaded       bool
}

// NewRegistry creates a new registry instance.
func NewRegistry(
	history registry.History,
	runner registry.Runner,
	builder registry.StateBuilder,
	resolver registry.DependencyResolver,
	log *zap.Logger,
	opts ...Option,
) *Reg {
	if log == nil {
		log = zap.NewNop()
	}
	reg := &Reg{
		history:           history,
		runner:            runner,
		builder:           builder,
		resolver:          resolver,
		state:             registry.State{},
		stateIndex:        make(map[registry.ID]int),
		overlays:          make(map[string]registry.State),
		overlayOwners:     make(map[registry.ID]string),
		overlayShadows:    make(map[registry.ID]overlayShadow),
		overlayGeneration: make(map[string]uint64),
		log:               log,
		currentVersion:    version.FromParent(nil, 0), // initial version
		loadedCh:          make(chan struct{}),
	}

	reg.versionNum.Store(0)
	reg.publishSnapshot()

	for _, opt := range opts {
		if opt != nil {
			opt(reg)
		}
	}

	return reg
}

// rebuildIndex rebuilds the stateIndex from the current state.
// Must be called with write lock held.
func (r *Reg) rebuildIndex() {
	r.stateIndex = make(map[registry.ID]int, len(r.state))
	for i, entry := range r.state {
		r.stateIndex[entry.ID] = i
	}
}

// rebuildDepIndex regenerates the inverse-dependency index from the current
// state. Must be called either with applyMu held (single-writer, no concurrent
// readers) or before the registry is exposed to callers. r.mu alone is not
// sufficient because sortWithIndex reads r.depIndex outside r.mu. Only useful
// when the builder is the in-tree topology builder; for other builders the
// index is left nil and Reg falls back to the legacy O(N x P x T) sort.
func (r *Reg) rebuildDepIndex() {
	if _, ok := r.builder.(indexedSortBuilder); !ok {
		r.depIndex = nil
		return
	}
	r.depIndex = topology.BuildDepIndex(r.state, r.resolver)
}

// sortWithIndex dispatches to SortChangeSetWithIndex when the builder
// supports it and an index is available; otherwise it falls back to the
// legacy SortChangeSet path. Lazily builds the index on first use so that
// callers who skipped LoadState (e.g. tests / no-history hosts) still pay
// the build cost once instead of running the legacy O(N) sort forever.
// Caller must hold applyMu.
func (r *Reg) sortWithIndex(fromState registry.State, cs registry.ChangeSet) (registry.ChangeSet, error) {
	if r.depIndex == nil {
		r.rebuildDepIndex()
	}
	if r.depIndex != nil {
		if swi, ok := r.builder.(indexedSortBuilder); ok {
			return swi.SortChangeSetWithIndex(fromState, cs, r.depIndex)
		}
	}
	return r.builder.SortChangeSet(fromState, cs)
}

// withEnvironmentRefresh adds to ops an update for every resident entry that
// resolves environment values through an env definition ops creates, updates
// or deletes, so the entry is built again against the changed environment in
// the same transition, and orders the result. The updates leave history alone
// and follow the definitions they read through. Caller must hold applyMu;
// snapshot is the state ops apply to.
func (r *Reg) withEnvironmentRefresh(snapshot registry.State, ops registry.ChangeSet) (registry.ChangeSet, error) {
	index := r.dependencyIndex(snapshot)
	if !index.TouchesEnvironment(ops) {
		return ops, nil
	}
	stateMap := topology.NewStateMap(snapshot)
	refresh := topology.EnvironmentRefresh(stateMap, index, ops)
	if len(refresh) == 0 {
		return ops, nil
	}
	r.log.Info("applying again the entries that read changed environment definitions", zap.Int("entries", len(refresh)))
	combined := appendRefreshOperations(append(registry.ChangeSet(nil), ops...), stateMap, refreshIDs(refresh))
	return r.sortWithRefresh(snapshot, combined, index, refresh)
}

// environmentRefresh returns the ordered updates for the resident entries
// that resolve environment values through an env definition in changes, other
// than those changes touches.
func (r *Reg) environmentRefresh(snapshot registry.State, index *topology.DepIndex, changes registry.ChangeSet) (registry.ChangeSet, error) {
	stateMap := topology.NewStateMap(snapshot)
	refresh := topology.EnvironmentRefresh(stateMap, index, changes)
	if len(refresh) == 0 {
		return nil, nil
	}
	return r.sortWithRefresh(snapshot, appendRefreshOperations(nil, stateMap, refreshIDs(refresh)), index, refresh)
}

type refreshSortBuilder interface {
	SortChangeSetWithRefresh(registry.State, registry.ChangeSet, *topology.DepIndex, map[registry.ID][]registry.ID) (registry.ChangeSet, error)
}

// sortWithRefresh orders cs, in which the updates refresh names apply
// unchanged entries again; see topology.StateBuilder.SortChangeSetWithRefresh.
func (r *Reg) sortWithRefresh(snapshot registry.State, cs registry.ChangeSet, index *topology.DepIndex, refresh map[registry.ID][]registry.ID) (registry.ChangeSet, error) {
	if builder, ok := r.builder.(refreshSortBuilder); ok {
		return builder.SortChangeSetWithRefresh(snapshot, cs, index, refresh)
	}
	return r.sortWithIndex(snapshot, cs)
}

func refreshIDs(refresh map[registry.ID][]registry.ID) []registry.ID {
	ids := make([]registry.ID, 0, len(refresh))
	for id := range refresh {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i].String() < ids[j].String() })
	return ids
}

// dependencyIndex returns the inverse-dependency index of snapshot, the
// committed state. Caller must hold applyMu.
func (r *Reg) dependencyIndex(snapshot registry.State) *topology.DepIndex {
	if r.depIndex == nil {
		r.rebuildDepIndex()
	}
	if r.depIndex != nil {
		return r.depIndex
	}
	return topology.BuildDepIndex(snapshot, r.resolver)
}

// --- EntryReader Interface Implementation ---

func (r *Reg) GetAllEntries() ([]registry.Entry, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	result := make([]registry.Entry, len(r.state))
	copy(result, r.state)
	return result, nil
}

func (r *Reg) GetEntry(path registry.ID) (registry.Entry, error) {
	path = canonicalEntryID(path)
	r.mu.RLock()
	defer r.mu.RUnlock()

	if idx, ok := r.stateIndex[path]; ok {
		return r.state[idx], nil
	}

	return registry.Entry{}, NewEntryNotFoundError(path)
}

func (r *Reg) Snapshot() registry.Snapshot {
	current := r.snapshot.Load()
	if current == nil {
		return registry.Snapshot{}
	}
	entries := append(registry.State(nil), current.Entries...)
	return registry.Snapshot{
		Version:  current.Version,
		Entries:  entries,
		Registry: registry.StateMetadata{Resolution: current.Registry.Resolution.Canonical()},
	}
}

// publishSnapshot atomically exposes the state, version, and registry-owned
// metadata selected by one completed transition. Callers either hold r.mu for
// writes or are constructing an unpublished registry.
func (r *Reg) publishSnapshot() {
	entries := append(registry.State(nil), r.state...)
	r.snapshot.Store(&registry.Snapshot{
		Version:  r.currentVersion,
		Entries:  entries,
		Registry: registry.StateMetadata{Resolution: r.currentResolution},
	})
	r.stateRevision++
}

// StateRevision counts the states this registry has published. Durable
// versions, overlay changes and rollbacks each advance it, so views derived
// from the live state key on it; the history version changes only with
// durable versions. Like the state it identifies, it is read under the
// registry lock: a reader during a transition observes the committed state.
func (r *Reg) StateRevision() uint64 {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.stateRevision
}

// --- StateWriter Interface Implementation ---

const maxSharedApplyRetries = 8

func isRetryableVersionConflict(err error) bool {
	var apiErr apierror.Error
	return errors.As(err, &apiErr) && apiErr.Kind() == apierror.Conflict && apiErr.Retryable() == apierror.True
}

func (r *Reg) Apply(ctx context.Context, changes registry.ChangeSet) (registry.Version, error) {
	r.applyMu.Lock()
	defer r.applyMu.Unlock()

	_, shared := r.history.(registry.HeadWatcher)
	if !shared {
		return r.applyLocked(ctx, changes, nil)
	}

	backoff := 10 * time.Millisecond
	var lastErr error
	for attempt := range maxSharedApplyRetries {
		v, err := r.applyLocked(ctx, changes, nil)
		if err == nil {
			return v, nil
		}
		lastErr = err
		if !isRetryableVersionConflict(err) || attempt+1 >= maxSharedApplyRetries {
			return nil, err
		}
		r.log.Debug("shared registry apply conflicted with peer commit; resyncing and retrying",
			zap.Int("attempt", attempt+1),
			zap.Error(err))
		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
		if backoff < 80*time.Millisecond {
			backoff *= 2
		}
	}
	return nil, lastErr
}

// normalizeRegistryMetadata prevents entry-authored changes from assigning
// ownership. Ownership comes from the deployment source; root selection may
// change independently while the entry remains resident.
func normalizeRegistryMetadata(changes registry.ChangeSet, snapshot registry.State) registry.ChangeSet {
	state := make(registry.StateMap, len(snapshot)+len(changes))
	for _, entry := range snapshot {
		state[entry.ID] = entry
	}
	for i := range changes {
		op := &changes[i]
		switch op.Kind {
		case registry.EntryCreate:
			op.Entry.Registry = registry.EntryMetadata{Root: op.Entry.Registry.Root}
			state[op.Entry.ID] = op.Entry
		case registry.EntryUpdate:
			existing, ok := state[op.Entry.ID]
			if ok {
				op.Entry.Registry = existing.Registry
			}
			state[op.Entry.ID] = op.Entry
		case registry.EntryDelete:
			if existing, ok := state[op.Entry.ID]; ok {
				op.Entry = existing
			}
			delete(state, op.Entry.ID)
		}
	}
	return changes
}

// patchDepIndex folds committed ops back into the inverse-dependency index so
// the next Apply can keep using O(1) source-side lookups. No-op when the
// builder doesn't expose the indexed sort.
func (r *Reg) patchDepIndex(ops registry.ChangeSet) {
	if r.depIndex == nil {
		return
	}
	r.depIndex.Patch(ops, r.resolver)
}

func (r *Reg) ApplyVersion(ctx context.Context, v registry.Version) error {
	r.applyMu.Lock()
	defer r.applyMu.Unlock()
	return r.transitionToVersionLocked(ctx, v, false)
}

// SyncHead synchronizes this registry instance to the current head stored in
// its shared history without mutating the stored history head. It is a no-op
// when the local current version already matches history.Head().
func (r *Reg) SyncHead(ctx context.Context) error {
	r.applyMu.Lock()
	defer r.applyMu.Unlock()
	return r.syncHeadLocked(ctx)
}

// WaitLoaded blocks until LoadState has initialized the registry baseline or
// ctx is canceled. Returns true once LoadState has completed.
func (r *Reg) WaitLoaded(ctx context.Context) bool {
	if r.loadedCh == nil {
		return false
	}
	select {
	case <-r.loadedCh:
		return true
	case <-ctx.Done():
		return false
	}
}

func (r *Reg) syncHeadLocked(ctx context.Context) error {
	if r.history == nil {
		return nil
	}
	head, err := r.history.Head()
	if err != nil {
		return NewGetVersionsError(err)
	}
	r.syncVersionNumBounds()
	r.advanceVersionNum(head.ID())

	r.mu.RLock()
	current := r.currentVersion
	r.mu.RUnlock()
	if current != nil && current.ID() == head.ID() {
		return nil
	}
	return r.transitionToVersionLocked(ctx, head, true)
}

func (r *Reg) transitionToVersionLocked(ctx context.Context, v registry.Version, readOnly bool) error {
	var (
		snapshot    registry.State
		baseVersion registry.Version
	)

	r.mu.RLock()
	snapshot = make(registry.State, len(r.state))
	copy(snapshot, r.state)
	baseVersion = r.currentVersion
	r.mu.RUnlock()

	if baseVersion != nil && baseVersion.ID() == v.ID() {
		if !readOnly {
			if cas, ok := r.history.(registry.HeadCASHistory); ok {
				if err := cas.CompareAndSetHead(baseVersion, baseVersion); err != nil {
					return NewSetHeadError(baseVersion.ID(), err)
				}
			}
		}
		return nil
	}

	var currentVersionID uint
	if baseVersion != nil {
		currentVersionID = baseVersion.ID()
	}

	targetVersion := v
	if !readOnly {
		var err error
		targetVersion, err = r.findStoredVersion(v)
		if err != nil {
			return err
		}
	}
	var (
		targetState registry.State
		replayState *registry.ReplayState
		activate    registry.ReplayActivation
		err         error
	)
	if readOnly {
		targetState, replayState, err = r.readStateAtVersion(ctx, targetVersion)
	} else {
		targetState, replayState, activate, err = r.stateAtVersion(ctx, targetVersion)
	}
	if err != nil {
		return err
	}
	directiveCtx := ctx
	if r.stateLoaded && len(r.directivesByKind[registry.NamespaceDependency]) > 0 {
		directiveCtx = registry.WithDependencyReplayState(ctx, r.baseline, replayState)
	}

	r.log.Debug("resolving version transition",
		zap.Uint("from", currentVersionID),
		zap.Uint("to", targetVersion.ID()))

	var (
		allOps           registry.ChangeSet
		preparedEff      []registry.Effect
		planner          *regexp.Planner
		targetResolution *registry.DependencyResolution
		targetShadows    map[registry.ID]overlayShadow
		refresh          []registry.ID
	)
	if resolutionHistory, ok := r.history.(registry.ResolutionHistory); ok {
		stored, resolutionErr := resolutionHistory.GetDependencyResolution(targetVersion)
		if resolutionErr == nil {
			targetResolution = stored
		} else if !errors.Is(resolutionErr, registry.ErrDependencyResolutionNotFound) {
			return NewGetChangesetError(targetVersion.ID(), resolutionErr)
		}
	}

	if targetResolution != nil {
		if len(r.directivesByKind) == 0 {
			return NewExpandChangesError(errors.New("stored dependency resolution has no configured reconciler"))
		}
		planner = regexp.NewPlanner(r.directivesByKind, r.resolver, r.log.Named("expansion"))
		stateMap := topology.NewStateMap(targetState)
		reconciled := false
		for _, directive := range r.directivesByKind[registry.NamespaceDependency] {
			result, ok, reconcileErr := reconcileStoredResolution(directiveCtx, directive, snapshot, topology.StateMapToSlice(stateMap), targetResolution)
			if !ok {
				continue
			}
			if reconcileErr != nil {
				planner.RollbackEffects(ctx, preparedEff)
				return NewExpandChangesError(reconcileErr)
			}
			reconciled = reconciled || result.Applied
			if result.Resolution != nil {
				targetResolution = result.Resolution.Canonical()
			}
			refresh = append(refresh, result.Refresh...)
			prepared, prepareErr := planner.PrepareEffects(ctx, result.Effects)
			if prepareErr != nil {
				planner.RollbackEffects(ctx, prepared)
				planner.RollbackEffects(ctx, preparedEff)
				return NewPrepareEffectsError(prepareErr)
			}
			preparedEff = append(preparedEff, prepared...)
			additional := make(registry.ChangeSet, 0, len(result.Additional))
			for _, operation := range result.Additional {
				additional = append(additional, operation.Operation)
			}
			applyStateOperations(stateMap, additional)
		}
		if !reconciled {
			planner.RollbackEffects(ctx, preparedEff)
			return NewExpandChangesError(errors.New("stored dependency resolution has no configured reconciler"))
		}
		var buildErr error
		rebasedShadows, composeErr := r.composeOverlays(stateMap)
		if composeErr != nil {
			planner.RollbackEffects(ctx, preparedEff)
			return NewComputeTransitionError(composeErr)
		}
		targetShadows = rebasedShadows
		allOps, buildErr = r.builder.BuildDelta(snapshot, topology.StateMapToSlice(stateMap))
		if buildErr != nil {
			planner.RollbackEffects(ctx, preparedEff)
			return NewComputeTransitionError(buildErr)
		}
		allOps = appendRefreshOperations(allOps, stateMap, refresh)
	} else if len(r.directivesByKind) > 0 {
		planner = regexp.NewPlanner(r.directivesByKind, r.resolver, r.log.Named("expansion"))
		stateMap := topology.NewStateMap(targetState)
		declarations := topology.StateMapToSlice(stateMap)
		for _, entry := range declarations {
			if targetResolution != nil && entry.Kind == registry.NamespaceDependency {
				continue // One dependency expansion resolves the complete root graph.
			}
			if len(r.directivesByKind[entry.Kind]) == 0 {
				continue
			}
			intermediate := topology.StateMapToSlice(stateMap)
			plan, expandErr := planner.Expand(directiveCtx, registry.ChangeSet{{Kind: registry.EntryUpdate, Entry: entry}}, intermediate)
			if expandErr != nil {
				planner.RollbackEffects(ctx, preparedEff)
				return NewExpandChangesError(expandErr)
			}
			if !plan.Expanded {
				continue
			}
			plan.Ops, expandErr = planner.SortOps(intermediate, plan.Ops)
			if expandErr != nil {
				planner.RollbackEffects(ctx, plan.Effects)
				planner.RollbackEffects(ctx, preparedEff)
				return NewSortChangesError(expandErr)
			}
			ops, _ := plan.SplitScopes()
			prepared, prepareErr := planner.PrepareEffects(ctx, plan.Effects)
			if prepareErr != nil {
				planner.RollbackEffects(ctx, prepared)
				planner.RollbackEffects(ctx, preparedEff)
				return NewPrepareEffectsError(prepareErr)
			}
			preparedEff = append(preparedEff, prepared...)
			if plan.Resolution != nil {
				targetResolution = plan.Resolution.Canonical()
			}
			refresh = append(refresh, plan.Refresh...)
			applyStateOperations(stateMap, ops)
		}
		rebasedShadows, composeErr := r.composeOverlays(stateMap)
		if composeErr != nil {
			planner.RollbackEffects(ctx, preparedEff)
			return NewComputeTransitionError(composeErr)
		}
		targetShadows = rebasedShadows
		allOps, err = r.builder.BuildDelta(snapshot, topology.StateMapToSlice(stateMap))
		if err != nil {
			planner.RollbackEffects(ctx, preparedEff)
			return NewComputeTransitionError(err)
		}
		allOps = appendRefreshOperations(allOps, stateMap, refresh)
	} else {
		stateMap := topology.NewStateMap(targetState)
		rebasedShadows, composeErr := r.composeOverlays(stateMap)
		if composeErr != nil {
			return NewComputeTransitionError(composeErr)
		}
		targetShadows = rebasedShadows
		delta, err := r.builder.BuildDelta(snapshot, topology.StateMapToSlice(stateMap))
		if err != nil {
			return NewComputeTransitionError(err)
		}
		allOps = delta
	}

	resolutionHeadCAS, supportsAtomicResolutionHead := r.history.(registry.ResolutionHeadCASHistory)
	if !readOnly && targetResolution != nil && !supportsAtomicResolutionHead && activate == nil {
		if planner != nil {
			planner.RollbackEffects(ctx, preparedEff)
		}
		return NewSaveVersionError(ErrDurableResolutionUnsupported, nil)
	}

	// Topologically sort before dispatching to the runner. Same invariant as
	// Apply: reverse-dep order for deletes, forward-dep for creates/updates.
	// Rollback paths hit this branch since backward changesets rarely go
	// through expansion.
	if sorted, sortErr := r.builder.SortChangeSet(snapshot, allOps); sortErr == nil {
		allOps = sorted
	} else {
		if planner != nil {
			planner.RollbackEffects(ctx, preparedEff)
		}
		return NewSortChangesError(sortErr)
	}
	if preflightErr := r.validateDurableTransitionAgainstOverlays(allOps); preflightErr != nil {
		if planner != nil {
			planner.RollbackEffects(ctx, preparedEff)
		}
		return preflightErr
	}
	if refreshed, refreshErr := r.withEnvironmentRefresh(snapshot, allOps); refreshErr == nil {
		allOps = refreshed
	} else {
		if planner != nil {
			planner.RollbackEffects(ctx, preparedEff)
		}
		return NewSortChangesError(refreshErr)
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	if baseVersion != nil && r.currentVersion != nil && r.currentVersion.ID() != baseVersion.ID() {
		if planner != nil {
			planner.RollbackEffects(ctx, preparedEff)
		}
		return NewConcurrentApplyError(baseVersion.ID(), r.currentVersion.ID())
	}

	newState, err := r.runner.Transition(ctx, r.state, allOps, effectAbort(planner, preparedEff))
	if err != nil {
		r.log.Error("failed to apply squashed changeset", zap.Error(err))
		if newState != nil && ctx.Err() == nil {
			if rerr := r.rollback(ctx, newState, r.state, nil); rerr != nil {
				return NewApplyVersionChangesError(err, rerr)
			}
		}
		return NewApplyVersionChangesError(err, nil)
	}

	if planner != nil {
		if err := planner.CommitEffects(ctx, preparedEff); err != nil {
			r.log.Error("failed to commit effects", zap.Error(err))
			return NewCommitEffectsError(err, r.abortTransition(ctx, planner, preparedEff, newState, allOps))
		}
	}

	if !readOnly {
		var headUpdateErr error
		if activate != nil {
			headUpdateErr = activate(baseVersion, targetResolution)
		} else if targetResolution != nil {
			headUpdateErr = resolutionHeadCAS.CompareAndSetHeadWithDependencyResolution(baseVersion, targetVersion, targetResolution)
		} else {
			headUpdateErr = compareAndSetHistoryHead(r.history, baseVersion, targetVersion)
		}
		if headUpdateErr != nil {
			headErr := NewSetHeadError(targetVersion.ID(), headUpdateErr)
			if compensationErr := r.abortTransition(ctx, planner, preparedEff, newState, allOps); compensationErr != nil {
				return NewApplyVersionChangesError(headErr, compensationErr)
			}
			return headErr
		}
	}
	if planner != nil {
		if finalizeErr := planner.FinalizeEffects(ctx, preparedEff); finalizeErr != nil {
			r.log.Warn("failed to finalize effects after applying version", zap.Error(finalizeErr))
		}
	}

	r.state = newState
	r.overlayShadows = targetShadows
	r.rebuildIndex()
	r.rebuildDepIndex()
	r.currentVersion = targetVersion
	r.currentResolution = targetResolution
	r.advanceVersionNum(targetVersion.ID())
	r.publishSnapshot()

	r.log.Debug("version applied successfully", zap.Uint("version", targetVersion.ID()), zap.Bool("read_only_sync", readOnly))
	return nil
}

// stateAtVersion composes the immutable deployment baseline with the authored
// history at target. Live version selection must use the same authority model
// as cold boot; reversing operations against the expanded resident state can
// otherwise delete baseline entries hidden by an overlay.
func (r *Reg) stateAtVersion(ctx context.Context, target registry.Version) (registry.State, *registry.ReplayState, registry.ReplayActivation, error) {
	projection, activate, err := replayHistoryState(ctx, r.history, target)
	if err != nil {
		return nil, nil, nil, NewGetChangesetError(target.ID(), err)
	}
	return topology.StateMapToSlice(composeReplayState(r.baseline, projection)), projection, activate, nil
}

func (r *Reg) readStateAtVersion(ctx context.Context, target registry.Version) (registry.State, *registry.ReplayState, error) {
	projection, err := replayHistoryStateReadOnly(ctx, r.history, target)
	if err != nil {
		return nil, nil, NewGetChangesetError(target.ID(), err)
	}
	return topology.StateMapToSlice(composeReplayState(r.baseline, projection)), projection, nil
}

func compareAndSetHistoryHead(history registry.History, expected, target registry.Version) error {
	if expected == nil {
		return history.SetHead(target)
	}
	cas, ok := history.(registry.HeadCASHistory)
	if !ok {
		return errors.New("history does not support atomic head updates")
	}
	return cas.CompareAndSetHead(expected, target)
}

func (r *Reg) findStoredVersion(v registry.Version) (registry.Version, error) {
	if lookup, ok := r.history.(registry.VersionLookup); ok {
		stored, err := lookup.GetVersion(v.ID())
		if err != nil {
			return nil, NewGetVersionsError(err)
		}
		return stored, nil
	}
	versions, err := r.history.Versions()
	if err != nil {
		return nil, NewGetVersionsError(err)
	}
	for _, ver := range versions {
		if ver.ID() == v.ID() {
			return ver, nil
		}
	}
	return nil, NewVersionNotFoundError(v.ID())
}

func (r *Reg) collectBackwardChangesets(path []registry.Version, targetVersion registry.Version) (registry.ChangeSet, error) {
	commonAncestorIdx := -1
	for i, ver := range path {
		if ver.ID() <= r.currentVersion.ID() && ver.ID() <= targetVersion.ID() {
			commonAncestorIdx = i
			break
		}
	}
	if commonAncestorIdx < 0 {
		return nil, NewComputePathError(r.currentVersion.ID(), targetVersion.ID(), ErrNoCommonAncestor)
	}

	var reversedChangesets []registry.ChangeSet
	current := r.currentVersion
	for current != nil && current.ID() > path[commonAncestorIdx].ID() {
		cs, err := r.history.Get(current)
		if err != nil {
			return nil, NewGetChangesetError(current.ID(), err)
		}
		rev, err := r.builder.ReverseChangeset(cs)
		if err != nil {
			return nil, NewReverseChangesetError(err)
		}
		reversedChangesets = append(reversedChangesets, rev)
		current = current.Previous()
	}

	for i := commonAncestorIdx; i < len(path); i++ {
		if path[i].ID() > path[commonAncestorIdx].ID() {
			cs, err := r.history.Get(path[i])
			if err != nil {
				return nil, NewGetChangesetError(path[i].ID(), err)
			}
			reversedChangesets = append(reversedChangesets, cs)
		}
	}

	return r.builder.SquashChangesets(reversedChangesets), nil
}

// LoadState initializes registry state from baseline and history without creating new version records.
// This is used during boot to restore state from lockfile + history replay.
// For v0 (empty history): applies baseline directly
// For v1+: replays changesets v1..targetVersion on top of baseline, then applies final state once
func (r *Reg) LoadState(ctx context.Context, baseline registry.State, targetVersion registry.Version) error {
	r.applyMu.Lock()
	defer r.applyMu.Unlock()

	catchUp, err := r.loadStateLocked(ctx, baseline, targetVersion)
	if err != nil {
		return err
	}
	if !catchUp {
		return nil
	}

	const maxBootCatchUpIterations = 8
	for range maxBootCatchUpIterations {
		if err := r.syncHeadLocked(ctx); err != nil {
			return err
		}
		head, headErr := r.history.Head()
		if headErr != nil {
			return NewGetVersionsError(headErr)
		}
		r.mu.RLock()
		cur := r.currentVersion
		r.mu.RUnlock()
		if cur != nil && cur.ID() == head.ID() {
			return nil
		}
	}
	return r.syncHeadLocked(ctx)
}

func (r *Reg) loadStateLocked(ctx context.Context, baseline registry.State, targetVersion registry.Version) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	allocatorVersion := targetVersion.ID()
	if bounds, ok := r.history.(registry.VersionIDBounds); ok {
		maxID, err := bounds.MaxVersionID()
		if err != nil {
			return false, NewGetVersionsError(err)
		}
		if maxID > allocatorVersion {
			allocatorVersion = maxID
		}
	} else if versionsInHistory, versionsErr := r.history.Versions(); versionsErr != nil {
		// Forward-only histories cannot enumerate versions and have no branches to
		// preserve. Durable histories must enumerate successfully so a rewind does
		// not make the allocator reuse an existing branch ID.
		if targetVersion.ID() > registry.RootVersion {
			return false, NewGetVersionsError(versionsErr)
		}
	} else {
		for _, storedVersion := range versionsInHistory {
			if storedVersion.ID() > allocatorVersion {
				allocatorVersion = storedVersion.ID()
			}
		}
	}

	// Establish the registry's canonical-ID invariant once at the external
	// state boundary. Internal indexes and overlay ownership maps can then use
	// IDs directly without allocating and interning them on every scan.
	baseline = append(registry.State(nil), baseline...)
	for i := range baseline {
		baseline[i].ID = canonicalEntryID(baseline[i].ID)
	}
	if err := topology.ValidateUniqueEntryIDs("baseline", baseline); err != nil {
		return false, err
	}

	var planner *regexp.Planner
	var preparedEff []registry.Effect
	var resolution *registry.DependencyResolution
	if len(r.directivesByKind) > 0 {
		planner = regexp.NewPlanner(r.directivesByKind, r.resolver, r.log.Named("expansion"))
	}

	projection, activate, err := replayHistoryState(ctx, r.history, targetVersion)
	if err != nil {
		return false, NewGetChangesetError(targetVersion.ID(), err)
	}
	stateMap := composeReplayState(baseline, projection)
	directiveCtx := ctx
	if len(r.directivesByKind[registry.NamespaceDependency]) > 0 {
		directiveCtx = registry.WithDependencyReplayState(ctx, baseline, projection)
	}

	if resolutionHistory, ok := r.history.(registry.ResolutionHistory); ok {
		stored, err := resolutionHistory.GetDependencyResolution(targetVersion)
		if err == nil {
			resolution = stored
		} else if !errors.Is(err, registry.ErrDependencyResolutionNotFound) {
			return false, NewGetChangesetError(targetVersion.ID(), err)
		}
	}

	// A modern history version carries its exact graph. Reconcile that graph
	// once. Legacy versions are expanded once from their final declarations and
	// checkpointed after a successful transition.
	if resolution != nil {
		if planner == nil {
			return false, NewExpandChangesError(errors.New("stored dependency resolution has no configured reconciler"))
		}
		reconciled := false
		for _, directive := range r.directivesByKind[registry.NamespaceDependency] {
			snapshot := topology.StateMapToSlice(stateMap)
			result, ok, err := reconcileStoredResolution(directiveCtx, directive, baseline, snapshot, resolution)
			if !ok {
				continue
			}
			if err != nil {
				planner.RollbackEffects(ctx, preparedEff)
				return false, NewExpandChangesError(err)
			}
			reconciled = reconciled || result.Applied
			if result.Resolution != nil {
				resolution = result.Resolution.Canonical()
			}
			plan := &regexp.Plan{Effects: result.Effects, Resolution: result.Resolution, Expanded: result.Applied}
			for _, additional := range result.Additional {
				plan.Ops = append(plan.Ops, regexp.ScopedOp{Operation: additional.Operation, Scope: additional.Scope})
			}
			plan.Ops, err = planner.SortOps(snapshot, plan.Ops)
			if err != nil {
				planner.RollbackEffects(ctx, plan.Effects)
				planner.RollbackEffects(ctx, preparedEff)
				return false, NewSortChangesError(err)
			}
			ops, _ := plan.SplitScopes()
			prepared, err := planner.PrepareEffects(ctx, plan.Effects)
			if err != nil {
				planner.RollbackEffects(ctx, prepared)
				planner.RollbackEffects(ctx, preparedEff)
				return false, NewPrepareEffectsError(err)
			}
			preparedEff = append(preparedEff, prepared...)
			applyStateOperations(stateMap, ops)
		}
		if !reconciled {
			planner.RollbackEffects(ctx, preparedEff)
			return false, NewExpandChangesError(errors.New("stored dependency resolution has no configured reconciler"))
		}
	} else if planner != nil {
		declarations := topology.StateMapToSlice(stateMap)
		for _, entry := range declarations {
			if resolution != nil && entry.Kind == registry.NamespaceDependency {
				continue // One dependency expansion resolves the complete legacy root graph.
			}
			if len(r.directivesByKind[entry.Kind]) == 0 {
				continue
			}
			snapshot := topology.StateMapToSlice(stateMap)
			plan, err := planner.Expand(directiveCtx, registry.ChangeSet{{Kind: registry.EntryUpdate, Entry: entry}}, snapshot)
			if err != nil {
				planner.RollbackEffects(ctx, preparedEff)
				return false, NewExpandChangesError(err)
			}
			if !plan.Expanded {
				continue
			}
			plan.Ops, err = planner.SortOps(snapshot, plan.Ops)
			if err != nil {
				planner.RollbackEffects(ctx, plan.Effects)
				planner.RollbackEffects(ctx, preparedEff)
				return false, NewSortChangesError(err)
			}
			ops, _ := plan.SplitScopes()
			prepared, err := planner.PrepareEffects(ctx, plan.Effects)
			if err != nil {
				planner.RollbackEffects(ctx, prepared)
				planner.RollbackEffects(ctx, preparedEff)
				return false, NewPrepareEffectsError(err)
			}
			preparedEff = append(preparedEff, prepared...)
			if plan.Resolution != nil {
				resolution = plan.Resolution.Canonical()
			}
			applyStateOperations(stateMap, ops)
		}
	}

	if resolution != nil {
		if _, ok := r.history.(registry.ResolutionHeadCASHistory); !ok && activate == nil {
			if planner != nil {
				planner.RollbackEffects(ctx, preparedEff)
			}
			return false, NewSaveVersionError(ErrDurableResolutionUnsupported, nil)
		}
	}

	finalState := topology.StateMapToSlice(stateMap)
	newState, dispatched, err := r.transitionState(ctx, r.state, finalState, effectAbort(planner, preparedEff))
	if err != nil {
		r.log.Error("failed to load state", zap.String("version", targetVersion.String()), zap.Error(err))
		if newState != nil && ctx.Err() == nil {
			if rerr := r.rollback(ctx, newState, r.state, nil); rerr != nil {
				return false, NewLoadStateError(err, rerr)
			}
		}
		return false, NewLoadStateError(err, nil)
	}

	if planner != nil {
		if err := planner.CommitEffects(ctx, preparedEff); err != nil {
			r.log.Error("failed to commit load-state effects", zap.Error(err))
			return false, NewCommitEffectsError(err, r.abortTransition(ctx, planner, preparedEff, newState, dispatched))
		}
	}

	var headCheckErr error
	if activate != nil {
		headCheckErr = activate(targetVersion, resolution)
	} else if resolution != nil {
		headCheckErr = r.history.(registry.ResolutionHeadCASHistory).
			CompareAndSetHeadWithDependencyResolution(targetVersion, targetVersion, resolution)
	} else if cas, ok := r.history.(registry.HeadCASHistory); ok {
		headCheckErr = cas.CompareAndSetHead(targetVersion, targetVersion)
	}
	catchUp := false
	if headCheckErr != nil {
		// On a shared multi-node history (e.g. PostgreSQL), a peer replica
		// booting concurrently can advance HEAD past targetVersion while this
		// node is still finishing LoadState. Accept the already-applied
		// baseline state and immediately catch up to the live HEAD instead of
		// failing cold boot.
		if _, shared := r.history.(registry.HeadWatcher); shared {
			if latestHead, latestErr := r.history.Head(); latestErr == nil && latestHead.ID() != targetVersion.ID() {
				r.log.Info("shared registry head advanced during boot LoadState; catching up to latest head",
					zap.Uint("boot_version", targetVersion.ID()),
					zap.Uint("latest_version", latestHead.ID()))
				catchUp = true
				headCheckErr = nil
			}
		}
	}
	if headCheckErr != nil {
		return false, NewSaveVersionError(headCheckErr, r.abortTransition(ctx, planner, preparedEff, newState, dispatched))
	}
	if planner != nil {
		if finalizeErr := planner.FinalizeEffects(ctx, preparedEff); finalizeErr != nil {
			r.log.Warn("failed to finalize effects after loading state", zap.Error(finalizeErr))
		}
	}

	r.state = newState
	r.baseline = append(registry.State(nil), baseline...)
	// LoadState is the cold/reinitialization boundary. Overlays are deliberately
	// process-local and their owning controllers reconcile them after boot.
	r.overlays = make(map[string]registry.State)
	r.overlayOwners = make(map[registry.ID]string)
	r.overlayShadows = make(map[registry.ID]overlayShadow)
	r.overlayGeneration = make(map[string]uint64)
	// Invalidate snapshots retained across an explicit reload. A newly
	// constructed registry starts at epoch zero; a live registry never reuses a
	// generation token.
	if r.stateLoaded || r.overlayEpoch > 0 {
		r.overlayEpoch++
	}
	r.overlayFloor = r.overlayEpoch
	r.stateLoaded = true
	r.rebuildIndex()
	r.rebuildDepIndex()
	r.currentVersion = targetVersion
	r.currentResolution = resolution
	r.versionNum.Store(uint64(allocatorVersion))
	r.publishSnapshot()
	if r.loadedCh != nil {
		r.loadedOnce.Do(func() { close(r.loadedCh) })
	}

	return catchUp, nil
}

func reconcileStoredResolution(
	ctx context.Context,
	directive registry.Directive,
	current registry.State,
	target registry.State,
	resolution *registry.DependencyResolution,
) (registry.DirectiveResult, bool, error) {
	if reconciler, ok := directive.(registry.ResolutionTransitionDirective); ok {
		result, err := reconciler.ReconcileResolutionTransition(ctx, current, target, resolution)
		return result, true, err
	}
	if reconciler, ok := directive.(registry.ResolutionDirective); ok {
		result, err := reconciler.ReconcileResolution(ctx, target, resolution)
		return result, true, err
	}
	return registry.DirectiveResult{}, false, nil
}

// appendRefreshOperations re-adds an update for each entry a directive marked
// for refresh when the state delta dropped it as unchanged. An entry that the
// delta already changes, or that the target state does not hold, is skipped.
func appendRefreshOperations(ops registry.ChangeSet, stateMap registry.StateMap, refresh []registry.ID) registry.ChangeSet {
	if len(refresh) == 0 {
		return ops
	}
	planned := make(map[registry.ID]struct{}, len(ops)+len(refresh))
	for _, op := range ops {
		planned[canonicalEntryID(op.Entry.ID)] = struct{}{}
	}
	for _, id := range refresh {
		id = canonicalEntryID(id)
		if _, exists := planned[id]; exists {
			continue
		}
		entry, ok := stateMap[id]
		if !ok {
			continue
		}
		planned[id] = struct{}{}
		ops = append(ops, registry.Operation{Kind: registry.EntryUpdate, Entry: entry})
	}
	return ops
}

func applyStateOperations(stateMap registry.StateMap, ops registry.ChangeSet) {
	for _, op := range ops {
		id := canonicalEntryID(op.Entry.ID)
		switch op.Kind {
		case registry.EntryCreate, registry.EntryUpdate:
			op.Entry.ID = id
			stateMap[id] = op.Entry
		case registry.EntryDelete:
			delete(stateMap, id)
		}
	}
}

func canonicalizeChangeSetIDs(changes registry.ChangeSet) {
	for i := range changes {
		changes[i].Entry.ID = canonicalEntryID(changes[i].Entry.ID)
		if changes[i].OriginalEntry != nil {
			original := *changes[i].OriginalEntry
			original.ID = canonicalEntryID(original.ID)
			changes[i].OriginalEntry = &original
		}
	}
}

func canonicalEntryID(id registry.ID) registry.ID {
	return id.Canonical()
}

// effectAbort returns the abort a runner calls when a transition fails: it
// rolls back the prepared effects before any listener operation is reversed.
// Effects stage the external state the transition's entries are built against
// (embedded packs, module sources, unpacked module trees); withdrawing them
// first makes every reverse operation observe the pre-transition world.
func effectAbort(planner *regexp.Planner, effects []registry.Effect) func(context.Context) {
	if planner == nil || len(effects) == 0 {
		return nil
	}
	return func(ctx context.Context) {
		planner.RollbackEffects(ctx, effects)
	}
}

// abortTransition undoes a transition whose listener operations were accepted
// but which cannot be kept: effects roll back first, for the same reason as
// effectAbort, then listener state returns to the committed state.
func (r *Reg) abortTransition(ctx context.Context, planner *regexp.Planner, effects []registry.Effect, newState registry.State, dispatched registry.ChangeSet) error {
	if planner != nil {
		planner.RollbackEffects(ctx, effects)
	}
	return r.rollback(ctx, newState, r.state, dispatched)
}

// rollback returns listeners from one state to another. Dispatched holds the
// operations listeners accepted on the way to from; each entry among them that
// both states hold unchanged is dispatched again after the entries it depends
// on are restored.
func (r *Reg) rollback(ctx context.Context, from, to registry.State, dispatched registry.ChangeSet) error {
	r.log.Debug("attempting to rollback")

	var ids map[registry.ID]struct{}
	if len(dispatched) > 0 {
		ids = make(map[registry.ID]struct{}, len(dispatched))
		for _, op := range dispatched {
			ids[op.Entry.ID] = struct{}{}
		}
	}
	cs, err := topology.RollbackChangeSet(r.builder, from, to, ids)
	if err != nil {
		return NewComputeTransitionError(err)
	}
	if len(cs) == 0 {
		return nil
	}
	partial, err := r.runner.Transition(ctx, from, cs, nil)
	if err == nil {
		return nil // success
	}

	r.state = partial // we remain in a desynced state
	r.rebuildIndex()
	r.rebuildDepIndex()
	r.reconcileKnownOverlaysAfterFailedRollback()
	r.publishSnapshot()

	return err
}

// transitionState dispatches the delta from one state to another and returns
// the resulting state with the operations it dispatched.
func (r *Reg) transitionState(ctx context.Context, from, to registry.State, abort func(context.Context)) (registry.State, registry.ChangeSet, error) {
	r.log.Debug("transitioning state")

	cs, terr := r.builder.BuildDelta(from, to)
	if terr != nil {
		if abort != nil {
			abort(ctx)
		}
		return nil, nil, NewComputeTransitionError(terr)
	}

	if len(cs) == 0 {
		return from, nil, nil
	}

	if cs, terr = r.withEnvironmentRefresh(from, cs); terr != nil {
		if abort != nil {
			abort(ctx)
		}
		return nil, nil, NewSortChangesError(terr)
	}

	state, err := r.runner.Transition(ctx, from, cs, abort)
	return state, cs, err
}

func (r *Reg) Current() (registry.Version, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	if r.currentVersion == nil {
		return nil, ErrNoCurrentVersion
	}

	return r.currentVersion, nil
}

func (r *Reg) History() registry.History {
	return r.history
}

// RegisterDependencyPattern adds a pattern for dependency extraction.
// Implements registry.Registry interface.
func (r *Reg) RegisterDependencyPattern(pattern registry.DependencyPattern) error {
	r.applyMu.Lock()
	defer r.applyMu.Unlock()
	if r.resolver == nil {
		return ErrDependencyResolverNotInit
	}
	if err := r.resolver.RegisterPattern(pattern); err != nil {
		return err
	}
	r.depIndex = nil
	return nil
}

// --- Helper Functions ---

func (r *Reg) nextVersionID(head registry.Version) uint {
	if head == nil {
		return 0
	}
	r.syncVersionNumBounds()
	return uint(r.versionNum.Add(1))
}

func (r *Reg) advanceVersionNum(id uint) {
	target := uint64(id)
	for {
		cur := r.versionNum.Load()
		if cur >= target {
			return
		}
		if r.versionNum.CompareAndSwap(cur, target) {
			return
		}
	}
}

func (r *Reg) syncVersionNumBounds() {
	if r.history == nil {
		return
	}
	bounds, ok := r.history.(registry.VersionIDBounds)
	if !ok {
		return
	}
	maxID, err := bounds.MaxVersionID()
	if err != nil {
		return
	}
	r.advanceVersionNum(maxID)
}

// enrichChangeset creates a copy of the changeset with OriginalEntry populated for reversal
func (r *Reg) enrichChangeset(changes registry.ChangeSet) registry.ChangeSet {
	stateMap := make(map[registry.ID]registry.Entry, len(r.state))
	for _, entry := range r.state {
		stateMap[entry.ID] = entry
	}

	enriched := make(registry.ChangeSet, len(changes))
	for i, op := range changes {
		enriched[i] = op
		switch op.Kind {
		case registry.EntryUpdate, registry.EntryDelete:
			if originalEntry, exists := stateMap[op.Entry.ID]; exists {
				enriched[i].OriginalEntry = &originalEntry
			} else {
				r.log.Warn("entry not found in state for enrichment",
					zap.String("operation", op.Kind),
					zap.String("entry_id", op.Entry.ID.String()))
			}
		}
	}

	return enriched
}

// DependencyResolver returns the registry's dependency resolver for external use
func (r *Reg) DependencyResolver() registry.DependencyResolver {
	return r.resolver
}
