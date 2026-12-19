// SPDX-License-Identifier: MPL-2.0

package topology

import "github.com/wippyai/runtime/api/registry"

// DeltaSorter computes and orders state deltas.
type DeltaSorter interface {
	BuildDelta(registry.State, registry.State) (registry.ChangeSet, error)
	SortChangeSet(registry.State, registry.ChangeSet) (registry.ChangeSet, error)
}

// RollbackChangeSet orders the operations that return listeners from current
// to original: the state delta, and an update for each dispatched entry that
// both states hold unchanged, so its listener builds it again against the
// restored entries. Those updates are sorted as refreshes that read through
// the env definitions the delta restores.
func RollbackChangeSet(builder DeltaSorter, current, original registry.State, dispatched map[registry.ID]struct{}) (registry.ChangeSet, error) {
	delta, err := builder.BuildDelta(current, original)
	if err != nil || len(dispatched) == 0 {
		return delta, err
	}
	inDelta := make(map[registry.ID]struct{}, len(delta))
	var definitions []registry.ID
	for _, op := range delta {
		inDelta[op.Entry.ID] = struct{}{}
		if isEnvDefinition(op.Entry.Kind) {
			definitions = append(definitions, op.Entry.ID)
		}
	}
	currentIDs := make(map[registry.ID]struct{}, len(current))
	for _, entry := range current {
		currentIDs[entry.ID] = struct{}{}
	}
	refresh := make(map[registry.ID][]registry.ID)
	combined := append(registry.ChangeSet(nil), delta...)
	for _, entry := range original {
		if _, ok := dispatched[entry.ID]; !ok {
			continue
		}
		if _, changed := inDelta[entry.ID]; changed {
			continue
		}
		if _, held := currentIDs[entry.ID]; !held {
			continue
		}
		refresh[entry.ID] = definitions
		combined = append(combined, registry.Operation{Kind: registry.EntryUpdate, Entry: entry})
	}
	if len(refresh) == 0 {
		return delta, nil
	}
	if sorter, ok := builder.(interface {
		SortChangeSetWithRefresh(registry.State, registry.ChangeSet, *DepIndex, map[registry.ID][]registry.ID) (registry.ChangeSet, error)
	}); ok {
		return sorter.SortChangeSetWithRefresh(current, combined, nil, refresh)
	}
	return builder.SortChangeSet(current, combined)
}
