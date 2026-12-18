// SPDX-License-Identifier: MPL-2.0

package registry

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/wippyai/runtime/api/attrs"
	"github.com/wippyai/runtime/api/payload"
	regapi "github.com/wippyai/runtime/api/registry"
	"github.com/wippyai/runtime/internal/version"
	historymem "github.com/wippyai/runtime/system/registry/history/memory"
	"github.com/wippyai/runtime/system/registry/topology"
	"go.uber.org/zap"
)

func TestRefreshEntries_DispatchesResidentEntriesOnlyAndPreservesHistory(t *testing.T) {
	ctx := context.Background()
	reg, history, runner := newOverlayTestRegistryWithRunner(t)
	require.NoError(t, reg.LoadState(ctx, nil, version.FromParent(nil, regapi.RootVersion)))

	base := regapi.Entry{
		ID:   regapi.NewID("app", "base"),
		Kind: "test.resource",
		Data: payload.New("base-v1"),
	}
	consumer := regapi.Entry{
		ID:   regapi.NewID("app", "consumer"),
		Kind: "test.resource",
		Meta: attrs.NewBagFrom(map[string]any{regapi.TagDependsOn: "app:base"}),
		Data: payload.New("consumer-v1"),
	}
	v1, err := reg.Apply(ctx, regapi.ChangeSet{
		{Kind: regapi.EntryCreate, Entry: base},
		{Kind: regapi.EntryCreate, Entry: consumer},
	})
	require.NoError(t, err)

	overlayEntry := regapi.Entry{
		ID:   regapi.NewID("runtime", "overlay"),
		Kind: "test.resource",
		Meta: attrs.NewBag(),
		Data: payload.New("overlay-v1"),
	}
	_, err = reg.ApplyOverlay(ctx, "owner:a", 0, regapi.ChangeSet{
		{Kind: regapi.EntryCreate, Entry: overlayEntry},
	})
	require.NoError(t, err)

	versionBefore, err := reg.Current()
	require.NoError(t, err)
	versionsBefore, err := history.Versions()
	require.NoError(t, err)
	revisionBefore := reg.StateRevision()
	entriesBefore, err := reg.GetAllEntries()
	require.NoError(t, err)
	transitionsBefore := runner.TransitionCount()

	applied, err := reg.RefreshEntries(ctx, []regapi.ID{
		consumer.ID,
		regapi.NewID("app", "unknown"),
		{NS: "app", Name: "base"}, // non-canonical literal matches app:base
		consumer.ID,               // duplicate
		overlayEntry.ID,
	})
	require.NoError(t, err)

	assert.Equal(t, transitionsBefore+1, runner.TransitionCount())
	cs := runner.LastTransition()
	require.Len(t, cs, 3)

	// Dependency order: base before consumer.
	var baseIdx, consumerIdx int
	for i, op := range cs {
		assert.Equal(t, regapi.EntryUpdate, op.Kind)
		require.NotNil(t, op.OriginalEntry)
		assert.Equal(t, op.Entry, *op.OriginalEntry)
		switch op.Entry.ID {
		case base.ID:
			baseIdx = i
			assert.Equal(t, base, op.Entry)
		case consumer.ID:
			consumerIdx = i
			assert.Equal(t, consumer, op.Entry)
		case overlayEntry.ID:
			assert.Equal(t, overlayEntry, op.Entry)
		default:
			t.Fatalf("unexpected entry refreshed: %s", op.Entry.ID.String())
		}
	}
	assert.Less(t, baseIdx, consumerIdx, "dependency must refresh before dependant")
	assert.ElementsMatch(t, []regapi.ID{base.ID, consumer.ID, overlayEntry.ID}, applied)

	// Version, history, state revision, and entries remain untouched.
	versionAfter, err := reg.Current()
	require.NoError(t, err)
	assert.Equal(t, v1.ID(), versionBefore.ID())
	assert.Equal(t, versionBefore.ID(), versionAfter.ID())

	versionsAfter, err := history.Versions()
	require.NoError(t, err)
	assert.Len(t, versionsAfter, len(versionsBefore))

	headAfter, err := history.Head()
	require.NoError(t, err)
	assert.Equal(t, v1.ID(), headAfter.ID())

	assert.Equal(t, revisionBefore, reg.StateRevision())
	entriesAfter, err := reg.GetAllEntries()
	require.NoError(t, err)
	assert.ElementsMatch(t, entriesBefore, entriesAfter)
}

func TestRefreshEntries_SkipsWhenNoResidentIDs(t *testing.T) {
	ctx := context.Background()
	reg, _, runner := newOverlayTestRegistryWithRunner(t)
	require.NoError(t, reg.LoadState(ctx, nil, version.FromParent(nil, regapi.RootVersion)))

	before := runner.TransitionCount()

	applied, err := reg.RefreshEntries(ctx, nil)
	require.NoError(t, err)
	assert.Empty(t, applied)
	assert.Equal(t, before, runner.TransitionCount())

	applied, err = reg.RefreshEntries(ctx, []regapi.ID{regapi.NewID("app", "missing")})
	require.NoError(t, err)
	assert.Empty(t, applied)
	assert.Equal(t, before, runner.TransitionCount())
}

type rejectingRefreshRunner struct {
	base           TestRunner
	lastRollback   regapi.ChangeSet
	calls          int
	rejectNext     bool
	partialCorrupt bool
}

func (r *rejectingRefreshRunner) Transition(ctx context.Context, from regapi.State, cs regapi.ChangeSet, abort func(context.Context)) (regapi.State, error) {
	r.calls++
	if !r.rejectNext {
		r.lastRollback = cs
		return r.base.Transition(ctx, from, cs, abort)
	}
	r.rejectNext = false
	if abort != nil {
		abort(ctx)
	}
	if r.partialCorrupt {
		// Simulate a partially applied/corrupted state returned by a failing runner so Reg.rollback must restore listeners.
		mutated := append(regapi.State(nil), from...)
		mutated[0].Data = payload.New("partial-corrupt")
		return mutated, errors.New("listener rejected refresh")
	}
	return from, errors.New("listener rejected refresh")
}

func TestRefreshEntries_RejectedUpdateRollsBackAndPreservesState(t *testing.T) {
	ctx := context.Background()
	history := historymem.New()
	resolver := topology.NewResolver()
	builder := topology.NewStateBuilder(zap.NewNop(), resolver)
	runner := &rejectingRefreshRunner{}
	reg := NewRegistry(history, runner, builder, resolver, zap.NewNop())

	entry := regapi.Entry{
		ID:   regapi.NewID("app", "service"),
		Kind: "test.resource",
		Data: payload.New("stable"),
	}
	v1, err := reg.Apply(ctx, regapi.ChangeSet{{Kind: regapi.EntryCreate, Entry: entry}})
	require.NoError(t, err)

	revisionBefore := reg.StateRevision()
	runner.rejectNext = true
	runner.partialCorrupt = true

	applied, err := reg.RefreshEntries(ctx, []regapi.ID{entry.ID})
	require.Error(t, err)
	assert.Nil(t, applied)

	// Rollback transition must have run to restore listeners to the committed entry.
	require.Len(t, runner.lastRollback, 1)
	assert.Equal(t, regapi.EntryUpdate, runner.lastRollback[0].Kind)
	assert.Equal(t, entry, runner.lastRollback[0].Entry)

	got, err := reg.GetEntry(entry.ID)
	require.NoError(t, err)
	assert.Equal(t, entry, got)

	cur, err := reg.Current()
	require.NoError(t, err)
	assert.Equal(t, v1.ID(), cur.ID())
	assert.Equal(t, revisionBefore, reg.StateRevision())
}

func TestRefreshEntries_FailedCompensationReconcilesState(t *testing.T) {
	ctx := context.Background()
	history := historymem.New()
	resolver := topology.NewResolver()
	builder := topology.NewStateBuilder(zap.NewNop(), resolver)
	runner := &failedCompensationRunner{}
	reg := NewRegistry(history, runner, builder, resolver, zap.NewNop())

	entry := regapi.Entry{ID: regapi.NewID("app", "svc"), Kind: regapi.EntryKind, Data: payload.New("ok")}
	require.NoError(t, reg.LoadState(ctx, regapi.State{entry}, version.FromParent(nil, regapi.RootVersion)))

	runner.armed = true
	applied, err := reg.RefreshEntries(ctx, []regapi.ID{entry.ID})
	require.Error(t, err)
	assert.Nil(t, applied)
	assert.Equal(t, 1, runner.calls) // identical state delta on rollback is empty
}

type hookHistory struct {
	regapi.History
	onSave func()
}

func (h *hookHistory) Save(v regapi.Version, cs regapi.ChangeSet, head bool) error {
	err := h.History.Save(v, cs, head)
	if err == nil && h.onSave != nil {
		h.onSave()
	}
	return err
}

type hookStaleSource struct {
	batches []regapi.StaleBatch
	mu      sync.Mutex
}

func (s *hookStaleSource) push(ids ...regapi.ID) {
	s.mu.Lock()
	s.batches = append(s.batches, regapi.StaleBatch{Entries: ids, Variables: []string{"HOOK_VAR"}})
	s.mu.Unlock()
}

func (s *hookStaleSource) DrainStale(_ context.Context, _ regapi.StaleDrainScope) (regapi.StaleBatch, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.batches) == 0 {
		return regapi.StaleBatch{}, nil
	}
	b := s.batches[0]
	s.batches = s.batches[1:]
	return b, nil
}

func TestPostCommitCatchUp_SettlesChangeBetweenCommitAndUnlock(t *testing.T) {
	ctx := context.Background()
	baseHistory := historymem.New()
	source := &hookStaleSource{}
	entry := regapi.Entry{
		ID:   regapi.NewID("app", "consumer"),
		Kind: "test.resource",
		Data: payload.New("v1"),
	}

	injected := false
	hist := &hookHistory{
		History: baseHistory,
		onSave: func() {
			if !injected {
				injected = true
				// Inject stale change strictly after runner.Transition committed
				// and history saved, before Reg releases applyMu.
				source.push(entry.ID)
			}
		},
	}

	resolver := topology.NewResolver()
	builder := topology.NewStateBuilder(zap.NewNop(), resolver)
	runner := NewTestRunner()
	reg := NewRegistry(hist, runner, builder, resolver, zap.NewNop(), WithStaleEntrySource(source))

	_, err := reg.Apply(ctx, regapi.ChangeSet{{Kind: regapi.EntryCreate, Entry: entry}})
	require.NoError(t, err)

	// Transition 1 was the primary Create; Transition 2 must be the post-commit
	// catch-up refresh executed before Apply released applyMu.
	require.Equal(t, 2, runner.TransitionCount())
	last := runner.LastTransition()
	require.Len(t, last, 1)
	assert.Equal(t, regapi.EntryUpdate, last[0].Kind)
	assert.Equal(t, entry.ID, last[0].Entry.ID)
}
