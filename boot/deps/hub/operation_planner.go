// SPDX-License-Identifier: MPL-2.0

package hub

import (
	"fmt"
	"reflect"
	"strings"

	regapi "github.com/wippyai/runtime/api/registry"
)

func entriesEqual(a, b regapi.Entry) bool {
	if !idsEqual(a.ID, b.ID) || a.Kind != b.Kind || a.Registry != b.Registry {
		return false
	}
	if !reflect.DeepEqual(a.Meta, b.Meta) {
		return false
	}
	switch {
	case a.Data == nil && b.Data == nil:
		return true
	case a.Data == nil || b.Data == nil:
		return false
	}
	if a.Data.Format() != b.Data.Format() {
		return false
	}
	return reflect.DeepEqual(a.Data.Data(), b.Data.Data())
}

type operationPlanOptions struct {
	controlledModules map[string]struct{}
	mutableModules    map[string]struct{}
	// requirementTargets are resident entries whose linked value changes with
	// a requirement. They follow the linked graph even in immutable modules.
	requirementTargets map[string]struct{}
	originalKey        string
}

type operationPlanner struct {
	resolver regapi.DependencyResolver
}

func (p operationPlanner) plan(current regapi.State, desired []regapi.Entry, opts operationPlanOptions) ([]regapi.Operation, error) {
	currentByID := make(map[string]regapi.Entry, len(current))
	for _, entry := range current {
		currentByID[idKey(entry.ID)] = entry
	}

	desiredByID := make(map[string]regapi.Entry, len(desired))
	for _, entry := range desired {
		desiredByID[idKey(entry.ID)] = entry
	}

	recreate, err := p.kindReplacementClosure(currentByID, desiredByID, opts)
	if err != nil {
		return nil, err
	}

	ops := make([]regapi.Operation, 0)
	originalKey := opts.originalKey
	for key, entry := range desiredByID {
		if key == originalKey {
			continue
		}
		if existing, ok := currentByID[key]; ok {
			if entryConflict(existing, entry) {
				return nil, NewDependencyEntryConflictError(entry.ID.String(), entryModule(existing), entryModule(entry))
			}
			if _, replace := recreate[key]; replace {
				ops = append(ops,
					regapi.Operation{Kind: regapi.EntryDelete, Entry: existing},
					regapi.Operation{Kind: regapi.EntryCreate, Entry: entry},
				)
				continue
			}
			if !entriesEqual(existing, entry) {
				if _, linked := opts.requirementTargets[key]; !linked && preserveImmutableResidentEntry(existing, entry, opts.mutableModules) {
					continue
				}
				ops = append(ops, regapi.Operation{Kind: regapi.EntryUpdate, Entry: entry})
			}
		} else {
			ops = append(ops, regapi.Operation{Kind: regapi.EntryCreate, Entry: entry})
		}
	}

	var live *liveDependencyIndex
	for key, entry := range currentByID {
		if key == originalKey {
			continue
		}
		if _, ok := desiredByID[key]; ok {
			continue
		}
		if module := entryModule(entry); module != "" {
			if opts.controlledModules != nil {
				if _, ok := opts.controlledModules[module]; !ok {
					continue
				}
			}
			if p.resolver != nil {
				if live == nil {
					live = buildLiveDependencyIndex(currentByID, desiredByID, opts.controlledModules, p.resolver)
				}
				if live.hasDependent(entry) {
					continue
				}
			}
			ops = append(ops, regapi.Operation{Kind: regapi.EntryDelete, Entry: regapi.Entry{ID: entry.ID}})
		}
	}

	return ops, nil
}

// kindReplacementClosure returns the entries that must be recreated when an
// entry changes kind. Registry kinds are immutable, so the provider must be
// deleted and created. Every still-live dependent must cross that boundary in
// the same changeset; otherwise the delete would temporarily invalidate the
// resident graph.
func (p operationPlanner) kindReplacementClosure(
	currentByID map[string]regapi.Entry,
	desiredByID map[string]regapi.Entry,
	opts operationPlanOptions,
) (map[string]struct{}, error) {
	recreate := make(map[string]struct{})
	for key, current := range currentByID {
		if desired, ok := desiredByID[key]; ok && current.Kind != desired.Kind {
			recreate[key] = struct{}{}
		}
	}
	if len(recreate) == 0 || p.resolver == nil {
		return recreate, nil
	}

	universe := dependencyEntryUniverse(currentByID, desiredByID)

	for changed := true; changed; {
		changed = false
		for key, current := range currentByID {
			if _, already := recreate[key]; already {
				continue
			}
			effective, present := desiredByID[key]
			if !present {
				if missingDesiredEntryWillBeDeleted(current, opts.controlledModules) {
					continue
				}
				effective = current
			}
			if !entryDependsOnSet(effective, recreate, universe, p.resolver) {
				continue
			}
			if !present {
				return nil, NewDependencyEntryInvalidError(current.ID.String(), fmt.Sprintf("cannot replace registry entry kind for live dependent %s absent from desired state", current.ID.String()), "")
			}
			if key == opts.originalKey {
				return nil, NewDependencyEntryInvalidError(current.ID.String(), fmt.Sprintf("cannot replace registry entry kind for original operation target %s", current.ID.String()), "")
			}
			recreate[key] = struct{}{}
			changed = true
		}
	}
	return recreate, nil
}

func entryDependsOnSet(
	entry regapi.Entry,
	targets map[string]struct{},
	universe dependencyEntryUniverseView,
	resolver regapi.DependencyResolver,
) bool {
	dependencies := append([]string(nil), entry.Meta.GetSlice(regapi.TagDependsOn)...)
	dependencies = append(dependencies, resolver.Extract(entry)...)
	for _, dep := range dependencies {
		switch depType, value := parseDependencyRef(dep); depType {
		case "direct":
			if _, ok := targets[idKey(resolveDependencyRef(entry.ID.NS, value))]; ok {
				return true
			}
		case "group":
			for _, id := range universe.groups[value] {
				if _, ok := targets[idKey(id)]; ok {
					return true
				}
			}
		case "namespace":
			for _, id := range universe.ns[value] {
				if _, ok := targets[idKey(id)]; ok {
					return true
				}
			}
		}
	}
	return false
}

// liveDependencyIndex stores references from entries that survive this plan.
// A deletion candidate is absent from desired and belongs to a controlled
// module, so it cannot be one of these reference sources.
type liveDependencyIndex struct {
	direct     map[regapi.ID]struct{}
	groups     map[string]struct{}
	namespaces map[string]struct{}
}

func buildLiveDependencyIndex(current, desired map[string]regapi.Entry, controlled map[string]struct{}, resolver regapi.DependencyResolver) *liveDependencyIndex {
	index := &liveDependencyIndex{direct: make(map[regapi.ID]struct{}), groups: make(map[string]struct{}), namespaces: make(map[string]struct{})}
	for key, entry := range current {
		if next, ok := desired[key]; ok {
			entry = next
		} else if missingDesiredEntryWillBeDeleted(entry, controlled) {
			continue
		}
		dependencies := append([]string(nil), entry.Meta.GetSlice(regapi.TagDependsOn)...)
		dependencies = append(dependencies, resolver.Extract(entry)...)
		for _, dep := range dependencies {
			switch kind, value := parseDependencyRef(dep); kind {
			case "direct":
				index.direct[resolveDependencyRef(entry.ID.NS, value)] = struct{}{}
			case "group":
				index.groups[value] = struct{}{}
			case "namespace":
				index.namespaces[value] = struct{}{}
			}
		}
	}
	return index
}

func (index *liveDependencyIndex) hasDependent(entry regapi.Entry) bool {
	if _, ok := index.direct[entry.ID]; ok {
		return true
	}
	if _, ok := index.namespaces[entry.ID.NS]; ok && entry.ID.NS != "" {
		return true
	}
	for _, group := range entry.Meta.GetSlice(regapi.TagGroups) {
		if _, ok := index.groups[group]; ok {
			return true
		}
	}
	return false
}

func missingDesiredEntryWillBeDeleted(entry regapi.Entry, controlledModules map[string]struct{}) bool {
	module := entryModule(entry)
	if module == "" {
		return false
	}
	if controlledModules == nil {
		return true
	}
	_, ok := controlledModules[module]
	return ok
}

type dependencyEntryUniverseView struct {
	groups map[string][]regapi.ID
	ns     map[string][]regapi.ID
}

func dependencyEntryUniverse(entrySets ...map[string]regapi.Entry) dependencyEntryUniverseView {
	universe := dependencyEntryUniverseView{
		groups: make(map[string][]regapi.ID),
		ns:     make(map[string][]regapi.ID),
	}
	for _, entries := range entrySets {
		for _, entry := range entries {
			for _, group := range entry.Meta.GetSlice(regapi.TagGroups) {
				universe.groups[group] = append(universe.groups[group], entry.ID)
			}
			if entry.ID.NS != "" {
				universe.ns[entry.ID.NS] = append(universe.ns[entry.ID.NS], entry.ID)
			}
		}
	}
	return universe
}

func parseDependencyRef(dep string) (depType string, value string) {
	if strings.HasPrefix(dep, "group:") {
		return "group", strings.TrimPrefix(dep, "group:")
	}
	if strings.HasPrefix(dep, "ns:") {
		return "namespace", strings.TrimPrefix(dep, "ns:")
	}
	return "direct", dep
}

func resolveDependencyRef(sourceNS string, dep string) regapi.ID {
	if strings.Contains(dep, ":") {
		return regapi.ParseID(dep)
	}
	return regapi.NewID(sourceNS, dep)
}

// preserveImmutableResidentEntry prevents metadata normalization from
// rewriting an installed artifact that was not selected as mutable.
func preserveImmutableResidentEntry(existing, desired regapi.Entry, mutableModules map[string]struct{}) bool {
	if mutableModules == nil {
		return false
	}
	if existing.Registry != desired.Registry {
		return false
	}
	module := entryModule(desired)
	if module == "" || module != entryModule(existing) {
		return false
	}
	if _, mutable := mutableModules[module]; mutable {
		return false
	}
	return true
}

func entryConflict(existing, desired regapi.Entry) bool {
	desiredModule := entryModule(desired)
	if desiredModule == "" {
		return false
	}
	existingModule := entryModule(existing)
	return existingModule == "" || existingModule != desiredModule
}
