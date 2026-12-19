// SPDX-License-Identifier: MPL-2.0

package topology

import (
	"sort"

	"go.uber.org/zap"

	"github.com/wippyai/runtime/api/registry"
)

// SortChangeSet sorts a changeset by dependencies to ensure proper application order.
//
// Registry listeners apply each operation against the live subsystem graph. That
// means an entry that is still imported by another live entry cannot be deleted
// until the importer has been updated or deleted. Creates/updates form the
// target-side graph, deletes clean up the source-side graph, and extra
// operation-level edges preserve same-ID replacement and
// importer-before-dependency-delete cases.
//
// This entry point materializes a fresh DepIndex from fromState on every call,
// which is O(N x P x T) and is the legacy path. New callers should keep a
// long-lived DepIndex and use SortChangeSetWithIndex instead so the source-side
// scan becomes O(#deletes x #dependents).
func (b *StateBuilder) SortChangeSet(fromState registry.State, changeSet registry.ChangeSet) (registry.ChangeSet, error) {
	if len(changeSet) == 0 {
		return changeSet, nil
	}

	if !hasDeleteOp(changeSet) {
		// No source-side constraints to discover: the index is unused on this path.
		return b.SortChangeSetWithIndex(fromState, changeSet, nil)
	}

	depIdx := BuildDepIndex(fromState, b.resolver)
	return b.SortChangeSetWithIndex(fromState, changeSet, depIdx)
}

// SortChangeSetWithIndex is the indexed variant of SortChangeSet. Pass a
// long-lived DepIndex (built once at Reg start and maintained by Reg.Apply)
// to skip the per-call full-state scan. Passing a nil index is permitted when
// the changeset has no delete operations, because source-side constraints
// only apply to deletes.
func (b *StateBuilder) SortChangeSetWithIndex(fromState registry.State, changeSet registry.ChangeSet, depIdx *DepIndex) (registry.ChangeSet, error) {
	return b.SortChangeSetWithRefresh(fromState, changeSet, depIdx, nil)
}

// SortChangeSetWithRefresh sorts a changeset in which some updates apply an
// unchanged entry again because entries it reads through change. refresh maps
// the ID of each such update to the IDs whose operations it reads through.
//
// A refresh update keeps its dependency on the entries it reads: it never
// lets go of a dependency, so the rule that runs live dependents before a
// deleted dependency leaves it out. It runs after each listed operation, so
// it is built against the change, unless that operation depends on it.
// A nil depIdx is built from fromState when the changeset deletes entries.
func (b *StateBuilder) SortChangeSetWithRefresh(fromState registry.State, changeSet registry.ChangeSet, depIdx *DepIndex, refresh map[registry.ID][]registry.ID) (registry.ChangeSet, error) {
	if len(changeSet) == 0 {
		return changeSet, nil
	}
	if depIdx == nil && hasDeleteOp(changeSet) {
		depIdx = BuildDepIndex(fromState, b.resolver)
	}
	isRefresh := func(op registry.Operation) bool {
		if op.Kind != registry.EntryUpdate {
			return false
		}
		_, ok := refresh[op.Entry.ID]
		return ok
	}

	// Defense in depth: operate on a copy normalized to a stable lexicographic
	// order before computing constraint indexes. stableTopologicalOrder breaks
	// ties between independent operations by their index in changeSet, so a
	// caller passing the same logical set in different orders would otherwise
	// produce different output. Normalizing here makes SortChangeSet
	// input-order-invariant regardless of how upstream code populates its
	// slices.
	changeSet = sortChangeSetInputForStableOrder(changeSet)

	constraints := make(map[int]map[int]struct{})
	addConstraint := func(before, after int) {
		if before == after {
			return
		}
		if constraints[before] == nil {
			constraints[before] = make(map[int]struct{})
		}
		constraints[before][after] = struct{}{}
	}

	opIndexesByID := make(map[registry.ID][]int, len(changeSet))
	createUpdateIndexesByID := make(map[registry.ID][]int, len(changeSet))
	deleteIndexesByID := make(map[registry.ID][]int, len(changeSet))
	createUpdateEntries := make([]registry.Entry, 0, len(changeSet))

	for i, operation := range changeSet {
		opIndexesByID[operation.Entry.ID] = append(opIndexesByID[operation.Entry.ID], i)
		if operation.Kind == registry.EntryDelete {
			deleteIndexesByID[operation.Entry.ID] = append(deleteIndexesByID[operation.Entry.ID], i)
		} else {
			createUpdateIndexesByID[operation.Entry.ID] = append(createUpdateIndexesByID[operation.Entry.ID], i)
			createUpdateEntries = append(createUpdateEntries, operation.Entry)
		}
	}
	replacementIDs := make(map[registry.ID]struct{})
	for id, deleteIndexes := range deleteIndexesByID {
		if len(deleteIndexes) == 0 {
			continue
		}
		for _, index := range createUpdateIndexesByID[id] {
			if changeSet[index].Kind == registry.EntryCreate {
				replacementIDs[id] = struct{}{}
				break
			}
		}
	}

	// Same-ID replacement needs the old entry removed before the new entry can
	// be created. If live dependents still point at the old ID, the dependent
	// update/delete constraints below must run first.
	for id, deleteIndexes := range deleteIndexesByID {
		for _, deleteIndex := range deleteIndexes {
			for _, createUpdateIndex := range createUpdateIndexesByID[id] {
				if changeSet[createUpdateIndex].Kind == registry.EntryCreate {
					addConstraint(deleteIndex, createUpdateIndex)
				}
			}
		}
	}

	// Target-side dependencies: create/update dependencies before their
	// dependents, but only when both sides are part of this changeset.
	createUpdateUniverse := dependencyUniverse(createUpdateEntries, b.resolver, fromState, changeSet, depIdx)
	for i, operation := range changeSet {
		if operation.Kind == registry.EntryDelete {
			continue
		}
		for _, depID := range createUpdateUniverse[operation.Entry.ID] {
			for _, depIndex := range createUpdateIndexesByID[depID] {
				addConstraint(depIndex, i)
			}
		}
	}

	// Source-side dependencies: every live dependent must be updated or deleted
	// before a dependency can be removed. Missing dependent operations are left
	// unconstrained so the normal listener validation rejects invalid changesets.
	blockedReplacementIDs := make(map[registry.ID]struct{})
	if depIdx != nil && len(deleteIndexesByID) > 0 {
		stateByID := stateIDIndex(fromState)
		dependents := make(map[registry.ID]struct{})
		for id, deleteIndexes := range deleteIndexesByID {
			entry, ok := stateByID[id]
			if !ok {
				if b.log != nil {
					b.log.Warn("delete target missing from fromState; skipping source-side constraints",
						zap.String("entry_id", id.String()))
				}
				continue
			}
			clearIDSet(dependents)
			depIdx.Dependents(entry, dependents)
			if b.log != nil && b.log.Core().Enabled(zap.DebugLevel) {
				depIDs := make([]string, 0, len(dependents))
				for did := range dependents {
					depIDs = append(depIDs, did.String())
				}
				b.log.Debug("delete source-side dependents lookup",
					zap.String("delete_id", id.String()),
					zap.Strings("dependents", depIDs))
			}
			for dependentID := range dependents {
				hasDependentMutation := false
				for _, dependentIndex := range opIndexesByID[dependentID] {
					kind := changeSet[dependentIndex].Kind
					if kind != registry.EntryUpdate && kind != registry.EntryDelete {
						continue
					}
					if isRefresh(changeSet[dependentIndex]) {
						// It runs after the delete through its cause edge.
						hasDependentMutation = true
						continue
					}
					hasDependentMutation = true
					for _, deleteIndex := range deleteIndexes {
						addConstraint(dependentIndex, deleteIndex)
					}
				}
				if !hasDependentMutation {
					if _, replacing := replacementIDs[id]; replacing {
						blockedReplacementIDs[id] = struct{}{}
					}
				}
			}
		}
	}
	if len(blockedReplacementIDs) > 0 {
		ids := make([]registry.ID, 0, len(blockedReplacementIDs))
		for id := range blockedReplacementIDs {
			ids = append(ids, id)
		}
		return nil, NewReplacementDependencyCycleError(ids)
	}

	// Refresh updates follow the operations they read through. A cause that
	// depends on the refreshed entry keeps its order before it. Every edge is
	// decided against the constraints above, so the result does not depend on
	// the order the edges are considered in.
	var causeEdges [][2]int
	for i, operation := range changeSet {
		if !isRefresh(operation) {
			continue
		}
		var reachable map[int]struct{}
		for _, causeID := range refresh[operation.Entry.ID] {
			for _, causeIndex := range opIndexesByID[causeID] {
				if causeIndex == i {
					continue
				}
				if reachable == nil {
					reachable = reachableFrom(constraints, i)
				}
				if _, dependsOnRefresh := reachable[causeIndex]; dependsOnRefresh {
					continue
				}
				causeEdges = append(causeEdges, [2]int{causeIndex, i})
			}
		}
	}
	for _, edge := range causeEdges {
		addConstraint(edge[0], edge[1])
	}

	order, ok := stableTopologicalOrder(len(changeSet), constraints)
	if !ok {
		if ids := unsatisfiableReplacementCycleIDs(changeSet, deleteIndexesByID, createUpdateIndexesByID, constraints); len(ids) > 0 {
			return nil, NewReplacementDependencyCycleError(ids)
		}
		b.log.Warn("operation dependency cycle detected while sorting changeset; using deterministic fallback")
		return b.fallbackSortChangeSet(fromState, changeSet), nil
	}

	sortedChangeSet := make(registry.ChangeSet, 0, len(changeSet))
	for _, index := range order {
		sortedChangeSet = append(sortedChangeSet, changeSet[index])
	}

	return sortedChangeSet, nil
}

// unsatisfiableReplacementCycleIDs returns same-ID delete/create replacements
// whose required delete -> create edge is part of a cycle. Those cycles cannot
// be repaired by choosing a different sequential order: some live dependent
// must remain attached to the old ID until after the replacement is created,
// while the replacement cannot be created until the old ID is deleted.
func unsatisfiableReplacementCycleIDs(
	changeSet registry.ChangeSet,
	deleteIndexesByID map[registry.ID][]int,
	createUpdateIndexesByID map[registry.ID][]int,
	constraints map[int]map[int]struct{},
) []registry.ID {
	ids := make([]registry.ID, 0)
	for id, deleteIndexes := range deleteIndexesByID {
		cyclic := false
		for _, createIndex := range createUpdateIndexesByID[id] {
			if changeSet[createIndex].Kind != registry.EntryCreate {
				continue
			}
			for _, deleteIndex := range deleteIndexes {
				if hasConstraintPath(constraints, createIndex, deleteIndex, make(map[int]struct{})) {
					cyclic = true
					break
				}
			}
			if cyclic {
				break
			}
		}
		if cyclic {
			ids = append(ids, id)
		}
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i].String() < ids[j].String() })
	return ids
}

// reachableFrom returns the operations that must follow from under constraints.
func reachableFrom(constraints map[int]map[int]struct{}, from int) map[int]struct{} {
	seen := map[int]struct{}{from: {}}
	stack := []int{from}
	for len(stack) > 0 {
		current := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		for next := range constraints[current] {
			if _, ok := seen[next]; !ok {
				seen[next] = struct{}{}
				stack = append(stack, next)
			}
		}
	}
	return seen
}

func hasConstraintPath(constraints map[int]map[int]struct{}, from, target int, seen map[int]struct{}) bool {
	if from == target {
		return true
	}
	if _, visited := seen[from]; visited {
		return false
	}
	seen[from] = struct{}{}
	for next := range constraints[from] {
		if hasConstraintPath(constraints, next, target, seen) {
			return true
		}
	}
	return false
}

func hasDeleteOp(changeSet registry.ChangeSet) bool {
	for _, op := range changeSet {
		if op.Kind == registry.EntryDelete {
			return true
		}
	}
	return false
}

func stateIDIndex(state registry.State) map[registry.ID]registry.Entry {
	out := make(map[registry.ID]registry.Entry, len(state))
	for _, entry := range state {
		out[entry.ID] = entry
	}
	return out
}

func clearIDSet(set map[registry.ID]struct{}) {
	for k := range set {
		delete(set, k)
	}
}

func dependencyUniverse(entries []registry.Entry, resolver registry.DependencyResolver, from registry.State, changes registry.ChangeSet, index *DepIndex) map[registry.ID][]registry.ID {
	if len(entries) == 0 {
		return nil
	}
	state := make(registry.StateMap, len(entries))
	for _, entry := range entries {
		state[entry.ID] = entry
	}
	keys := dependencyKeys(state, resolver)
	variables, storages := environmentVariablesForChanges(from, changes, index, keys)
	result := make(map[registry.ID][]registry.ID, len(state))
	_ = visitDependencyKeys(state, keys, variables, storages, func(source, target registry.ID) error {
		result[source] = append(result[source], target)
		return nil
	})
	for id := range result {
		sort.Slice(result[id], func(i, j int) bool { return result[id][i].String() < result[id][j].String() })
	}
	return result
}

func stableTopologicalOrder(count int, constraints map[int]map[int]struct{}) ([]int, bool) {
	indegree := make([]int, count)
	dependents := make(map[int][]int, len(constraints))
	for before, afterSet := range constraints {
		for after := range afterSet {
			dependents[before] = append(dependents[before], after)
			indegree[after]++
		}
	}
	for _, list := range dependents {
		sort.Ints(list)
	}

	ready := make([]int, 0, count)
	for i := 0; i < count; i++ {
		if indegree[i] == 0 {
			ready = append(ready, i)
		}
	}

	order := make([]int, 0, count)
	for len(ready) > 0 {
		index := ready[0]
		ready = ready[1:]
		order = append(order, index)
		for _, dependent := range dependents[index] {
			indegree[dependent]--
			if indegree[dependent] == 0 {
				ready = appendSortedInt(ready, dependent)
			}
		}
	}

	return order, len(order) == count
}

func appendSortedInt(values []int, value int) []int {
	pos := sort.SearchInts(values, value)
	values = append(values, 0)
	copy(values[pos+1:], values[pos:])
	values[pos] = value
	return values
}

// sortChangeSetInputForStableOrder returns a copy of changeSet sorted by
// (entry.ID.NS, entry.ID.Name, kind). The output of SortChangeSet uses element
// indexes to break topological-sort ties, so without this normalization the
// caller's slice order leaks into the sorted result.
func sortChangeSetInputForStableOrder(changeSet registry.ChangeSet) registry.ChangeSet {
	normalized := make(registry.ChangeSet, len(changeSet))
	copy(normalized, changeSet)
	sort.SliceStable(normalized, func(i, j int) bool {
		a, b := normalized[i].Entry.ID, normalized[j].Entry.ID
		if a.NS != b.NS {
			return a.NS < b.NS
		}
		if a.Name != b.Name {
			return a.Name < b.Name
		}
		return normalized[i].Kind < normalized[j].Kind
	})
	return normalized
}

// fallbackSortChangeSet keeps SortChangeSet's historical no-error behavior for
// cyclic dependency graphs. It prefers install/update before cleanup, but the
// result may still be invalid and must be rejected by normal apply validation.
func (b *StateBuilder) fallbackSortChangeSet(fromState registry.State, changeSet registry.ChangeSet) registry.ChangeSet {
	deleteOps := make([]registry.Operation, 0, len(changeSet))
	createUpdateOps := make([]registry.Operation, 0, len(changeSet))
	for _, operation := range changeSet {
		if operation.Kind == registry.EntryDelete {
			deleteOps = append(deleteOps, operation)
		} else {
			createUpdateOps = append(createUpdateOps, operation)
		}
	}

	sortedChangeSet := make(registry.ChangeSet, 0, len(changeSet))
	if len(createUpdateOps) > 0 {
		sortedCreateUpdates := b.sortCreateUpdateOperations(createUpdateOps)
		sortedChangeSet = append(sortedChangeSet, sortedCreateUpdates...)
	}
	if len(deleteOps) > 0 {
		sortedDeletes := b.sortDeleteOperations(fromState, deleteOps)
		sortedChangeSet = append(sortedChangeSet, sortedDeletes...)
	}
	return sortedChangeSet
}

// sortDeleteOperations sorts delete operations in reverse dependency order.
func (b *StateBuilder) sortDeleteOperations(fromState registry.State, deleteOps []registry.Operation) []registry.Operation {
	// Build map for O(1) lookup of current state entries
	fromStateMap := make(map[registry.ID]registry.Entry, len(fromState))
	for _, entry := range fromState {
		fromStateMap[entry.ID] = entry
	}

	// Extract entries with correct dependency information from current state
	deleteEntries := make([]registry.Entry, 0, len(deleteOps))
	for _, operation := range deleteOps {
		if stateEntry, exists := fromStateMap[operation.Entry.ID]; exists {
			// Use entry from current state (has correct dependencies)
			deleteEntries = append(deleteEntries, stateEntry)
		} else {
			// Fallback to operation entry if not found in current state
			deleteEntries = append(deleteEntries, operation.Entry)
		}
	}

	// Sort by dependencies with cycle fallback
	sortedEntries := b.sortEntriesWithFallback(deleteEntries)

	// Map back to operations in reverse order (dependents before dependencies)
	result := make([]registry.Operation, 0, len(deleteOps))
	for i := len(sortedEntries) - 1; i >= 0; i-- {
		entry := sortedEntries[i]
		for _, operation := range deleteOps {
			if operation.Entry.ID.Equal(entry.ID) {
				result = append(result, operation)
				break
			}
		}
	}

	return result
}

// sortCreateUpdateOperations sorts create and update operations in forward dependency order
func (b *StateBuilder) sortCreateUpdateOperations(createUpdateOps []registry.Operation) []registry.Operation {
	// Extract entries from operations
	entries := make([]registry.Entry, 0, len(createUpdateOps))
	for _, operation := range createUpdateOps {
		entries = append(entries, operation.Entry)
	}

	// Sort by dependencies with cycle fallback
	sortedEntries := b.sortEntriesWithFallback(entries)

	// Map back to operations in forward order (dependencies before dependents)
	result := make([]registry.Operation, 0, len(createUpdateOps))
	for _, entry := range sortedEntries {
		for _, operation := range createUpdateOps {
			if operation.Entry.ID.Equal(entry.ID) {
				result = append(result, operation)
				break
			}
		}
	}

	return result
}

// sortEntriesWithFallback sorts entries by dependencies with graceful cycle handling
func (b *StateBuilder) sortEntriesWithFallback(entries []registry.Entry) []registry.Entry {
	sortedEntries, err := SortEntriesByDependency(entries, b.resolver)
	if err != nil {
		// On cycle detection, fall back to lexicographical sort
		sortedEntries = make([]registry.Entry, len(entries))
		copy(sortedEntries, entries)
		sort.Slice(sortedEntries, func(i, j int) bool {
			return sortedEntries[i].ID.String() < sortedEntries[j].ID.String()
		})
	}
	return sortedEntries
}
