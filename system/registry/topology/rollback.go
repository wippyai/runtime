// SPDX-License-Identifier: MPL-2.0

package topology

import "github.com/wippyai/runtime/api/registry"

// DeltaSorter computes and orders state deltas.
type DeltaSorter interface {
	BuildDelta(registry.State, registry.State) (registry.ChangeSet, error)
	SortChangeSet(registry.State, registry.ChangeSet) (registry.ChangeSet, error)
}

// RollbackChangeSet orders the operations that return listeners from current
// to original: the state delta plus an update for each dispatched entry that
// both states hold unchanged, so its listener builds it again against the
// restored entries it depends on.
func RollbackChangeSet(builder DeltaSorter, current, original registry.State, dispatched map[registry.ID]struct{}) (registry.ChangeSet, error) {
	delta, err := builder.BuildDelta(current, original)
	if err != nil || len(dispatched) == 0 {
		return delta, err
	}
	inDelta := make(map[registry.ID]struct{}, len(delta))
	for _, op := range delta {
		inDelta[op.Entry.ID] = struct{}{}
	}
	currentIDs := make(map[registry.ID]struct{}, len(current))
	for _, entry := range current {
		currentIDs[entry.ID] = struct{}{}
	}
	resend := len(delta)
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
		delta = append(delta, registry.Operation{Kind: registry.EntryUpdate, Entry: entry})
	}
	if len(delta) == resend {
		return delta, nil
	}
	return builder.SortChangeSet(current, delta)
}
