// SPDX-License-Identifier: MPL-2.0

package registry

import (
	"context"

	"github.com/wippyai/runtime/api/registry"
	"github.com/wippyai/runtime/system/registry/runner"
	"go.uber.org/zap"
)

type staleSourceSetter interface {
	SetStaleEntrySource(source registry.StaleEntrySource)
}

// SetStaleEntrySource wires the stale entry source into both the registry and
// its runner so in-transaction and post-commit boundaries share one source.
func (r *Reg) SetStaleEntrySource(source registry.StaleEntrySource) {
	r.staleSourceMu.Lock()
	r.staleSource = source
	r.staleSourceMu.Unlock()
	r.forwardStaleSourceToRunner(source)
}

func (r *Reg) forwardStaleSourceToRunner(source registry.StaleEntrySource) {
	if setter, ok := r.runner.(staleSourceSetter); ok {
		setter.SetStaleEntrySource(source)
	}
}

func (r *Reg) getStaleEntrySource() registry.StaleEntrySource {
	r.staleSourceMu.RLock()
	source := r.staleSource
	r.staleSourceMu.RUnlock()
	return source
}

func (r *Reg) lockApply() {
	r.applyMu.Lock()
}

// unlockApply settles stale entries under the applyMu hold and then releases
// it. settleGateMu orders the final check and the unlock against SettleIfIdle's
// TryLock, so a change that arrives while the lock is held is settled either
// by this holder or by the caller that takes the lock next.
func (r *Reg) unlockApply(ctx context.Context) {
	settleCtx := context.WithoutCancel(ctx)
	for {
		r.settleGateMu.Lock()
		r.settleRequested = false
		r.settleGateMu.Unlock()

		if failed, err := r.settleLocked(settleCtx); err != nil {
			r.log.Error("failed to settle stale entries",
				zap.Strings("entries", idStrings(failed)), zap.Error(err))
		}

		r.settleGateMu.Lock()
		if r.settleRequested {
			r.settleGateMu.Unlock()
			continue
		}
		r.applyMu.Unlock()
		r.settleGateMu.Unlock()
		return
	}
}

// SettleIfIdle settles stale entries when no registry operation is running and
// returns the entries that could not be re-applied together with the failure.
// When an operation holds applyMu it leaves a request that the holder serves
// before releasing the lock, and returns at once.
func (r *Reg) SettleIfIdle(ctx context.Context) ([]registry.ID, error) {
	r.settleGateMu.Lock()
	if !r.applyMu.TryLock() {
		r.settleRequested = true
		r.settleGateMu.Unlock()
		return nil, nil
	}
	r.settleGateMu.Unlock()

	failed, err := r.settleLocked(ctx)
	r.unlockApply(ctx)
	return failed, err
}

// settleLocked re-applies stale entries in rounds until the source reports
// none. A re-applied entry can change what another entry resolves, so each
// round asks the source again; SettleRounds stops a settle that never
// converges. applyMu is held.
func (r *Reg) settleLocked(ctx context.Context) ([]registry.ID, error) {
	source := r.getStaleEntrySource()
	if source == nil {
		return nil, nil
	}
	var rounds runner.SettleRounds
	for {
		batch, err := source.DrainStale(ctx, registry.StaleDrainAll)
		if err != nil {
			return nil, err
		}
		resident := r.residentIDs(batch.Entries)
		if len(resident) == 0 {
			return nil, nil
		}
		if err := rounds.Next(resident, batch.Variables); err != nil {
			return resident, err
		}
		if _, failed, err := r.refreshEntriesLocked(ctx, resident); err != nil {
			return failed, err
		}
	}
}

func (r *Reg) residentIDs(ids []registry.ID) []registry.ID {
	r.mu.RLock()
	defer r.mu.RUnlock()
	resident := make([]registry.ID, 0, len(ids))
	for _, id := range ids {
		id = canonicalEntryID(id)
		if _, ok := r.stateIndex[id]; ok {
			resident = append(resident, id)
		}
	}
	return resident
}

func idStrings(ids []registry.ID) []string {
	out := make([]string, len(ids))
	for i, id := range ids {
		out[i] = id.String()
	}
	return out
}

// RefreshEntries dispatches an update for each listed entry currently held in
// effective state without advancing version history or altering state on success.
// Unknown ids are skipped.
func (r *Reg) RefreshEntries(ctx context.Context, ids []registry.ID) ([]registry.ID, error) {
	if len(ids) == 0 {
		return nil, nil
	}

	r.lockApply()
	defer r.unlockApply(ctx)

	applied, _, err := r.refreshEntriesLocked(ctx, ids)
	if err != nil {
		return nil, err
	}
	return applied, nil
}

func (r *Reg) refreshEntriesLocked(ctx context.Context, ids []registry.ID) (applied, failed []registry.ID, err error) {
	if len(ids) == 0 {
		return nil, nil, nil
	}

	r.mu.RLock()
	snapshot := make(registry.State, len(r.state))
	copy(snapshot, r.state)

	ops := make(registry.ChangeSet, 0, len(ids))
	seen := make(map[registry.ID]struct{}, len(ids))
	for _, rawID := range ids {
		id := canonicalEntryID(rawID)
		if _, dup := seen[id]; dup {
			continue
		}
		idx, ok := r.stateIndex[id]
		if !ok {
			continue
		}
		seen[id] = struct{}{}
		entry := r.state[idx]
		original := entry
		ops = append(ops, registry.Operation{
			Kind:          registry.EntryUpdate,
			Entry:         entry,
			OriginalEntry: &original,
		})
	}
	r.mu.RUnlock()

	if len(ops) == 0 {
		return nil, nil, nil
	}

	sorted, err := r.sortWithIndex(snapshot, ops)
	if err != nil {
		return nil, extractOperationIDs(ops), NewSortChangesError(err)
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	newState, err := r.runner.Transition(ctx, r.state, sorted, nil)
	if err != nil {
		r.log.Error("failed to refresh entries", zap.Error(err))
		failedIDs := extractOperationIDs(sorted)
		if newState != nil && ctx.Err() == nil {
			if rollbackErr := r.rollback(ctx, newState, r.state); rollbackErr != nil {
				return nil, failedIDs, NewApplyChangesError(err, rollbackErr)
			}
		}
		return nil, failedIDs, NewApplyChangesError(err, nil)
	}

	return extractOperationIDs(sorted), nil, nil
}

func extractOperationIDs(ops registry.ChangeSet) []registry.ID {
	ids := make([]registry.ID, len(ops))
	for i, op := range ops {
		ids[i] = op.Entry.ID
	}
	return ids
}

var (
	_ registry.EntryRefresher = (*Reg)(nil)
	_ registry.EntrySettler   = (*Reg)(nil)
)
