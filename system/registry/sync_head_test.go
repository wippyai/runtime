// SPDX-License-Identifier: MPL-2.0

package registry

import (
	"context"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	apierror "github.com/wippyai/runtime/api/error"
	"github.com/wippyai/runtime/api/payload"
	regapi "github.com/wippyai/runtime/api/registry"
	"github.com/wippyai/runtime/internal/version"
	"github.com/wippyai/runtime/system/registry/history/memory"
	"github.com/wippyai/runtime/system/registry/topology"
	"go.uber.org/zap"
)

// sharedWatchHistory wraps an in-memory history and adds HeadWatcher support
// so multi-node SyncHead / sequential-commit behavior can be tested deterministically
// without external database setup.
type sharedWatchHistory struct {
	*memory.Storage
	listeners []chan regapi.Version
	mu        sync.Mutex
}

func newSharedWatchHistory() *sharedWatchHistory {
	return &sharedWatchHistory{Storage: memory.New()}
}

func (h *sharedWatchHistory) Save(v regapi.Version, cs regapi.ChangeSet, head bool) error {
	if err := h.Storage.Save(v, cs, head); err != nil {
		// Mirror PostgreSQL shared history: duplicate version ID / head CAS
		// races surface as retryable Conflict errors.
		return apierror.New(apierror.Conflict, err.Error()).WithRetryable(apierror.True).WithCause(err)
	}
	if head {
		h.broadcast(v)
	}
	return nil
}

func (h *sharedWatchHistory) SetHead(v regapi.Version) error {
	if err := h.Storage.SetHead(v); err != nil {
		return err
	}
	h.broadcast(v)
	return nil
}

func (h *sharedWatchHistory) CompareAndSetHead(expected, target regapi.Version) error {
	if err := h.Storage.CompareAndSetHead(expected, target); err != nil {
		return err
	}
	if expected == nil || expected.ID() != target.ID() {
		h.broadcast(target)
	}
	return nil
}

func (h *sharedWatchHistory) WatchHead(ctx context.Context, onHead func(regapi.Version)) error {
	ch := make(chan regapi.Version, 16)
	h.mu.Lock()
	h.listeners = append(h.listeners, ch)
	h.mu.Unlock()
	defer func() {
		h.mu.Lock()
		for i, c := range h.listeners {
			if c == ch {
				h.listeners = append(h.listeners[:i], h.listeners[i+1:]...)
				break
			}
		}
		h.mu.Unlock()
	}()
	for {
		select {
		case <-ctx.Done():
			return nil
		case v := <-ch:
			if onHead != nil {
				onHead(v)
			}
		}
	}
}

func (h *sharedWatchHistory) broadcast(v regapi.Version) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, ch := range h.listeners {
		select {
		case ch <- v:
		default:
		}
	}
}

type recordingTransitionRunner struct {
	applied []regapi.ChangeSet
	mu      sync.Mutex
}

func (r *recordingTransitionRunner) Transition(_ context.Context, state regapi.State, changes regapi.ChangeSet, _ func(context.Context)) (regapi.State, error) {
	r.mu.Lock()
	r.applied = append(r.applied, append(regapi.ChangeSet(nil), changes...))
	r.mu.Unlock()

	stateMap := topology.NewStateMap(state)
	for _, op := range changes {
		switch op.Kind {
		case regapi.EntryCreate, regapi.EntryUpdate:
			stateMap[op.Entry.ID] = op.Entry
		case regapi.EntryDelete:
			delete(stateMap, op.Entry.ID)
		}
	}
	return topology.StateMapToSlice(stateMap), nil
}

func (r *recordingTransitionRunner) opsCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	total := 0
	for _, cs := range r.applied {
		total += len(cs)
	}
	return total
}

func newPeerRegistry(hist regapi.History) (*Reg, *recordingTransitionRunner) {
	resolver := topology.NewResolver()
	builder := topology.NewStateBuilder(zap.NewNop(), resolver)
	runner := &recordingTransitionRunner{}
	reg := NewRegistry(hist, runner, builder, resolver, zap.NewNop())
	return reg, runner
}

func TestSyncHead_PropagatesCommitsAndRollbacksAcrossPeers(t *testing.T) {
	ctx := context.Background()
	hist := newSharedWatchHistory()

	baseline := regapi.State{
		{ID: regapi.NewID("core", "base"), Kind: regapi.EntryKind, Data: payload.New(map[string]any{"v": 0})},
	}

	reg1, _ := newPeerRegistry(hist)
	reg2, runner2 := newPeerRegistry(hist)

	v0 := version.New(regapi.RootVersion)
	require.NoError(t, reg1.LoadState(ctx, baseline, v0))
	require.NoError(t, reg2.LoadState(ctx, baseline, v0))

	// Node 1 commits a new endpoint entry (v1).
	route1 := regapi.Entry{
		ID:   regapi.NewID("workflows", "run_endpoint"),
		Kind: "http.endpoint",
		Data: payload.New(map[string]any{"path": "/api/v1/workflows/run"}),
	}
	v1, err := reg1.Apply(ctx, regapi.ChangeSet{{Kind: regapi.EntryCreate, Entry: route1}})
	require.NoError(t, err)
	require.Equal(t, uint(1), v1.ID())

	// Node 2 has not synced yet -> route1 is absent.
	_, err = reg2.GetEntry(route1.ID)
	require.Error(t, err)

	// Node 2 syncs to shared HEAD without mutating stored head.
	beforeOps := runner2.opsCount()
	require.NoError(t, reg2.SyncHead(ctx))
	require.Greater(t, runner2.opsCount(), beforeOps, "SyncHead must dispatch EntryCreate delta through runner")

	got, err := reg2.GetEntry(route1.ID)
	require.NoError(t, err)
	require.Equal(t, route1.ID, got.ID)
	cur2, err := reg2.Current()
	require.NoError(t, err)
	require.Equal(t, uint(1), cur2.ID())

	// Redundant SyncHead is a fast no-op.
	afterSyncOps := runner2.opsCount()
	require.NoError(t, reg2.SyncHead(ctx))
	require.Equal(t, afterSyncOps, runner2.opsCount())

	// Sequential commit on Node 2 allocates v2 (no PK collision with v1) and succeeds.
	route2 := regapi.Entry{
		ID:   regapi.NewID("webhooks", "ingress_endpoint"),
		Kind: "http.endpoint",
		Data: payload.New(map[string]any{"path": "/api/public/hooks/1"}),
	}
	v2, err := reg2.Apply(ctx, regapi.ChangeSet{{Kind: regapi.EntryCreate, Entry: route2}})
	require.NoError(t, err)
	require.Equal(t, uint(2), v2.ID())

	// Node 1 syncs to v2 and observes both routes.
	require.NoError(t, reg1.SyncHead(ctx))
	_, err = reg1.GetEntry(route1.ID)
	require.NoError(t, err)
	_, err = reg1.GetEntry(route2.ID)
	require.NoError(t, err)

	// Rollback on Node 1 to v0 propagates cleanly to Node 2, and subsequent
	// writes on Node 2 allocate v3 without colliding with v1/v2.
	require.NoError(t, reg1.ApplyVersion(ctx, v0))
	require.NoError(t, reg2.SyncHead(ctx))
	_, err = reg2.GetEntry(route1.ID)
	require.Error(t, err)
	_, err = reg2.GetEntry(route2.ID)
	require.Error(t, err)

	v3, err := reg2.Apply(ctx, regapi.ChangeSet{{Kind: regapi.EntryCreate, Entry: route2}})
	require.NoError(t, err)
	require.Equal(t, uint(3), v3.ID())
}

func TestSharedHistory_PlanAndApplySyncBeforeMutation(t *testing.T) {
	ctx := context.Background()
	hist := newSharedWatchHistory()

	reg1, _ := newPeerRegistry(hist)
	reg2, _ := newPeerRegistry(hist)

	v0 := version.New(regapi.RootVersion)
	require.NoError(t, reg1.LoadState(ctx, nil, v0))
	require.NoError(t, reg2.LoadState(ctx, nil, v0))

	// Node 1 commits v1 while Node 2's snapshot is still at v0.
	staleSnap := reg2.Snapshot()
	require.Equal(t, uint(0), staleSnap.Version.ID())

	e1 := regapi.Entry{ID: regapi.NewID("mod", "a"), Kind: regapi.EntryKind, Data: payload.New(map[string]any{"n": 1})}
	v1, err := reg1.Apply(ctx, regapi.ChangeSet{{Kind: regapi.EntryCreate, Entry: e1}})
	require.NoError(t, err)
	require.Equal(t, uint(1), v1.ID())

	// Fenced Plan against stale v0 syncs Node 2 to v1 and rejects with base conflict.
	e2 := regapi.Entry{ID: regapi.NewID("mod", "b"), Kind: regapi.EntryKind, Data: payload.New(map[string]any{"n": 2})}
	_, err = reg2.Plan(ctx, staleSnap.Version, regapi.ChangeSet{{Kind: regapi.EntryCreate, Entry: e2}})
	require.Error(t, err)

	// Node 2 is now caught up to v1, so a fresh snapshot plans and applies cleanly as v2.
	freshSnap := reg2.Snapshot()
	require.Equal(t, uint(1), freshSnap.Version.ID())
	plan, err := reg2.Plan(ctx, freshSnap.Version, regapi.ChangeSet{{Kind: regapi.EntryCreate, Entry: e2}})
	require.NoError(t, err)
	v2, err := reg2.ApplyPlan(ctx, plan)
	require.NoError(t, err)
	require.Equal(t, uint(2), v2.ID())

	// Unfenced Apply on Node 1 (still locally at v1) automatically catches up to v2 and commits v3.
	e3 := regapi.Entry{ID: regapi.NewID("mod", "c"), Kind: regapi.EntryKind, Data: payload.New(map[string]any{"n": 3})}
	v3, err := reg1.Apply(ctx, regapi.ChangeSet{{Kind: regapi.EntryCreate, Entry: e3}})
	require.NoError(t, err)
	require.Equal(t, uint(3), v3.ID())
	_, err = reg1.GetEntry(e2.ID)
	require.NoError(t, err)
	_, err = reg1.GetEntry(e3.ID)
	require.NoError(t, err)
}

type hookTransitionRunner struct {
	base   *recordingTransitionRunner
	onCall func()
	once   sync.Once
}

func (h *hookTransitionRunner) Transition(ctx context.Context, state regapi.State, changes regapi.ChangeSet, abort func(context.Context)) (regapi.State, error) {
	if h.onCall != nil {
		h.once.Do(h.onCall)
	}
	return h.base.Transition(ctx, state, changes, abort)
}

// TestLoadState_SharedHistoryCatchesUpWhenHeadAdvancesDuringBoot proves that
// when multiple replicas cold-boot simultaneously against a shared history at
// v0 and a faster peer advances HEAD to v1/v2 while a slower peer is still
// inside LoadState(baseline, v0), the slower peer catches up cleanly to the
// live HEAD instead of crashing with "history head changed".
func TestLoadState_SharedHistoryCatchesUpWhenHeadAdvancesDuringBoot(t *testing.T) {
	ctx := context.Background()
	hist := newSharedWatchHistory()

	baseline := regapi.State{
		{ID: regapi.NewID("core", "base"), Kind: regapi.EntryKind, Data: payload.New(map[string]any{"v": 0})},
	}
	v0 := version.New(regapi.RootVersion)

	// Fast peer finishes LoadState(v0).
	fastPeer, _ := newPeerRegistry(hist)
	require.NoError(t, fastPeer.LoadState(ctx, baseline, v0))

	// Slow peer starts LoadState(v0); midway through its transition, fastPeer
	// commits v1 and v2 to the shared history (simulating concurrent K8s boot).
	bootEntry1 := regapi.Entry{ID: regapi.NewID("uploads", "endpoint"), Kind: "http.endpoint", Data: payload.New(map[string]any{"path": "/api/v1/uploads"})}
	bootEntry2 := regapi.Entry{ID: regapi.NewID("automations", "endpoint"), Kind: "http.endpoint", Data: payload.New(map[string]any{"path": "/api/v1/automations"})}

	slowBase := &recordingTransitionRunner{}
	slowRunner := &hookTransitionRunner{
		base: slowBase,
		onCall: func() {
			v1, err := fastPeer.Apply(ctx, regapi.ChangeSet{{Kind: regapi.EntryCreate, Entry: bootEntry1}})
			require.NoError(t, err)
			require.Equal(t, uint(1), v1.ID())
			v2, err := fastPeer.Apply(ctx, regapi.ChangeSet{{Kind: regapi.EntryCreate, Entry: bootEntry2}})
			require.NoError(t, err)
			require.Equal(t, uint(2), v2.ID())
		},
	}
	resolver := topology.NewResolver()
	builder := topology.NewStateBuilder(zap.NewNop(), resolver)
	slowPeer := NewRegistry(hist, slowRunner, builder, resolver, zap.NewNop())

	// Must NOT fail with "history head changed"; must converge to v2.
	require.NoError(t, slowPeer.LoadState(ctx, baseline, v0))

	cur, err := slowPeer.Current()
	require.NoError(t, err)
	require.Equal(t, uint(2), cur.ID())
	_, err = slowPeer.GetEntry(bootEntry1.ID)
	require.NoError(t, err)
	_, err = slowPeer.GetEntry(bootEntry2.ID)
	require.NoError(t, err)
}

// TestApply_SharedHistoryRetriesOnConcurrentVersionConflict proves that when a
// peer commits version N+1 to a shared history while this node is mid-Transition
// on base N, Apply rolls back, resyncs to N+1, and commits cleanly as N+2.
func TestApply_SharedHistoryRetriesOnConcurrentVersionConflict(t *testing.T) {
	ctx := context.Background()
	hist := newSharedWatchHistory()
	v0 := version.New(regapi.RootVersion)

	peer1, _ := newPeerRegistry(hist)
	require.NoError(t, peer1.LoadState(ctx, nil, v0))
	entry1 := regapi.Entry{ID: regapi.NewID("security", "scope_a"), Kind: "security.policy", Data: payload.New(map[string]any{"scope": "a"})}
	entry2 := regapi.Entry{ID: regapi.NewID("security", "scope_b"), Kind: "security.policy", Data: payload.New(map[string]any{"scope": "b"})}

	peer2Base := &recordingTransitionRunner{}
	peer2Runner := &hookTransitionRunner{base: peer2Base}
	resolver := topology.NewResolver()
	builder := topology.NewStateBuilder(zap.NewNop(), resolver)
	peer2 := NewRegistry(hist, peer2Runner, builder, resolver, zap.NewNop())
	require.NoError(t, peer2.LoadState(ctx, nil, v0))

	peer2Runner.onCall = func() {
		// While peer2 is mid-Transition on v0 (having allocated v1), peer1
		// wins v1 in the shared history.
		v1, err := peer1.Apply(ctx, regapi.ChangeSet{{Kind: regapi.EntryCreate, Entry: entry1}})
		require.NoError(t, err)
		require.Equal(t, uint(1), v1.ID())
	}

	v2, err := peer2.Apply(ctx, regapi.ChangeSet{{Kind: regapi.EntryCreate, Entry: entry2}})
	require.NoError(t, err)
	require.Equal(t, uint(2), v2.ID())

	// Both entries must exist on peer2, and syncing peer1 converges both nodes.
	_, err = peer2.GetEntry(entry1.ID)
	require.NoError(t, err)
	_, err = peer2.GetEntry(entry2.ID)
	require.NoError(t, err)

	require.NoError(t, peer1.SyncHead(ctx))
	_, err = peer1.GetEntry(entry2.ID)
	require.NoError(t, err)
}

// TestApplyAt_ReturnsRetryableConflictWithoutAutoRetry verifies that pinned
// ApplyAt calls do NOT silently rebase on top of a concurrent peer commit, and
// instead surface a structured retryable Conflict error.
func TestApplyAt_ReturnsRetryableConflictWithoutAutoRetry(t *testing.T) {
	ctx := context.Background()
	hist := newSharedWatchHistory()
	v0 := version.New(regapi.RootVersion)

	peer1, _ := newPeerRegistry(hist)
	require.NoError(t, peer1.LoadState(ctx, nil, v0))
	entry1 := regapi.Entry{ID: regapi.NewID("security", "pinned_a"), Kind: "security.policy", Data: payload.New(map[string]any{"scope": "a"})}
	entry2 := regapi.Entry{ID: regapi.NewID("security", "pinned_b"), Kind: "security.policy", Data: payload.New(map[string]any{"scope": "b"})}

	peer2Base := &recordingTransitionRunner{}
	peer2Runner := &hookTransitionRunner{base: peer2Base}
	resolver := topology.NewResolver()
	builder := topology.NewStateBuilder(zap.NewNop(), resolver)
	peer2 := NewRegistry(hist, peer2Runner, builder, resolver, zap.NewNop())
	require.NoError(t, peer2.LoadState(ctx, nil, v0))

	peer2Runner.onCall = func() {
		_, err := peer1.Apply(ctx, regapi.ChangeSet{{Kind: regapi.EntryCreate, Entry: entry1}})
		require.NoError(t, err)
	}

	base, err := peer2.Current()
	require.NoError(t, err)
	_, err = peer2.ApplyAt(ctx, base, regapi.ChangeSet{{Kind: regapi.EntryCreate, Entry: entry2}})
	require.Error(t, err)
	var apiErr apierror.Error
	require.ErrorAs(t, err, &apiErr)
	require.Equal(t, apierror.Conflict, apiErr.Kind())
	require.Equal(t, apierror.True, apiErr.Retryable())
}
