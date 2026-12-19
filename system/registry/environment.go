// SPDX-License-Identifier: MPL-2.0

package registry

import (
	"context"

	envapi "github.com/wippyai/runtime/api/env"
	"github.com/wippyai/runtime/api/registry"
	"go.uber.org/zap"
)

var _ envapi.Applier = (*Reg)(nil)

// ApplyEnvironment runs change and applies again every resident entry that
// resolves the variables it changed, in one transition that leaves history and
// the version alone. When the transition fails, change's undo runs before the
// entries are rolled back, so they are built again against the restored
// values. Registry operations and other environment changes wait for it; a
// registry listener calling it deadlocks, as with Apply.
func (r *Reg) ApplyEnvironment(ctx context.Context, change envapi.Change) error {
	r.applyMu.Lock()
	defer r.applyMu.Unlock()

	variables, undo, err := change(ctx)
	if err != nil || len(variables) == 0 {
		return err
	}
	var undoErr error
	restore := func(ctx context.Context) {
		if undo != nil {
			undoErr = undo(ctx)
		}
	}

	r.mu.RLock()
	snapshot := make(registry.State, len(r.state))
	copy(snapshot, r.state)
	r.mu.RUnlock()

	// The variables keep their definitions; they seed the entries to apply.
	seeds := make(map[registry.ID]struct{}, len(variables))
	for _, id := range variables {
		seeds[canonicalEntryID(id)] = struct{}{}
	}
	changed := make(registry.ChangeSet, 0, len(variables))
	for _, entry := range snapshot {
		if _, seed := seeds[entry.ID]; seed {
			changed = append(changed, registry.Operation{Kind: registry.EntryUpdate, Entry: entry})
		}
	}
	ops, err := r.environmentRefresh(snapshot, r.dependencyIndex(snapshot), changed)
	if err != nil {
		restore(ctx)
		return NewApplyEnvironmentError(NewSortChangesError(err), undoErr)
	}
	if len(ops) == 0 {
		return nil
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	r.log.Info("applying entries again with changed environment values", zap.Int("entries", len(ops)))
	newState, err := r.runner.Transition(ctx, r.state, ops, restore)
	if err != nil {
		if newState != nil && ctx.Err() == nil {
			if rerr := r.rollback(ctx, newState, r.state, nil); rerr != nil {
				return NewApplyChangesError(NewApplyEnvironmentError(err, undoErr), rerr)
			}
		}
		return NewApplyEnvironmentError(err, undoErr)
	}
	return nil
}
