// SPDX-License-Identifier: MPL-2.0

package topology

import (
	"sort"

	"github.com/wippyai/runtime/api/registry"
)

// VisitDependencies walks the canonical topology edges without retaining an
// adjacency list. It is the low-allocation path for validation and auditing;
// callers that need materialized edges should use ResolveDependencies.
func VisitDependencies(state registry.StateMap, resolver registry.DependencyResolver, visit func(source, target registry.ID) error) error {
	return visitDependencyKeys(state, dependencyKeys(state, resolver), nil, nil, visit)
}

func dependencyKeys(state registry.StateMap, resolver registry.DependencyResolver) map[registry.ID]entryDepKeys {
	keysBySource := make(map[registry.ID]entryDepKeys)
	for id, entry := range state {
		keys := extractDepKeys(entry, resolver)
		if len(keys.direct)+len(keys.groups)+len(keys.ns)+len(keys.env) == 0 {
			continue
		}
		keysBySource[id] = keys
	}
	return keysBySource
}

// VisitDependencies validates a candidate state using this index's committed
// declarations and the complete candidate changeset. Membership for groups and
// namespaces comes from the candidate state; failed candidates never mutate the
// committed index. The caller serializes index access with registry mutation.
func (d *DepIndex) VisitDependencies(state registry.StateMap, changes registry.ChangeSet, resolver registry.DependencyResolver, visit func(source, target registry.ID) error) error {
	keys := make(map[registry.ID]entryDepKeys, len(d.ownDeps)+len(changes))
	for id, declared := range d.ownDeps {
		if _, present := state[id]; present {
			keys[id] = declared
		}
	}
	for _, change := range changes {
		if entry, present := state[change.Entry.ID]; present {
			keys[entry.ID] = extractDepKeys(entry, resolver)
		} else {
			delete(keys, change.Entry.ID)
		}
	}
	return visitDependencyKeys(state, keys, nil, nil, visit)
}

// variableStorages maps a variable's ID to the storage it reads from; an edge
// to a variable then also orders the consumer after that storage. It is nil
// outside change set sorting, where the state holds the variable and its own
// storage edge already.
func visitDependencyKeys(state registry.StateMap, keysBySource map[registry.ID]entryDepKeys, variables map[string][]registry.ID, variableStorages map[registry.ID]registry.ID, visit func(source, target registry.ID) error) error {
	var needGroups, needNamespace, needEnv bool
	for _, keys := range keysBySource {
		needGroups = needGroups || len(keys.groups) != 0
		needNamespace = needNamespace || len(keys.ns) != 0
		needEnv = needEnv || len(keys.env) != 0
		for _, name := range keys.env {
			kind, _ := parseDependency(name)
			needGroups = needGroups || kind == "group"
			needNamespace = needNamespace || kind == "namespace"
		}
	}
	if len(keysBySource) == 0 {
		return nil
	}

	var groups map[string][]registry.ID
	var namespaces map[string][]registry.ID
	indexVariables := needEnv && variables == nil
	if indexVariables {
		variables = make(map[string][]registry.ID)
	}
	if needGroups {
		groups = make(map[string][]registry.ID)
	}
	if needNamespace {
		namespaces = make(map[string][]registry.ID)
	}
	if needGroups || needNamespace || needEnv {
		for id, entry := range state {
			if indexVariables {
				if name := envVariableName(entry); name != "" {
					variables[name] = append(variables[name], id)
				}
			}
			if needGroups {
				for _, group := range entry.Meta.GetSlice(registry.TagGroups) {
					groups[group] = append(groups[group], id)
				}
			}
			if needNamespace && id.NS != "" {
				namespaces[id.NS] = append(namespaces[id.NS], id)
			}
		}
	}

	var (
		seen      map[registry.ID]uint64
		visitMark uint64
	)
	for id, keys := range keysBySource {
		if seen == nil {
			seen = make(map[registry.ID]uint64, len(state))
		}
		visitMark++
		add := func(target registry.ID) error {
			if target.Equal(id) {
				return nil
			}
			if _, exists := state[target]; !exists {
				return nil
			}
			if seen[target] == visitMark {
				return nil
			}
			seen[target] = visitMark
			return visit(id, target)
		}
		addVariable := func(target registry.ID) error {
			if err := add(target); err != nil {
				return err
			}
			if storage, declared := variableStorages[target]; declared {
				return add(storage)
			}
			return nil
		}
		for _, name := range keys.env {
			if targets := variables[name]; len(targets) > 0 {
				for _, target := range targets {
					if err := addVariable(target); err != nil {
						return err
					}
				}
				continue // Named variables win; do not also bind a relative ID.
			}
			kind, value := parseDependency(name)
			switch kind {
			case "group":
				for _, target := range groups[value] {
					if err := add(target); err != nil {
						return err
					}
				}
			case "namespace":
				for _, target := range namespaces[value] {
					if err := add(target); err != nil {
						return err
					}
				}
			default:
				if err := addVariable(resolveDependencyID(id.NS, value)); err != nil {
					return err
				}
			}
		}
		for _, target := range keys.direct {
			if err := add(target); err != nil {
				return err
			}
		}
		for _, group := range keys.groups {
			for _, target := range groups[group] {
				if err := add(target); err != nil {
					return err
				}
			}
		}
		for _, namespace := range keys.ns {
			for _, target := range namespaces[namespace] {
				if err := add(target); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// ResolveDependencies materializes the canonical topology edges for a state.
// Missing direct targets are ignored, matching the sorter. Group and namespace
// membership is indexed once, so callers do not need to duplicate dependency
// syntax or repeatedly scan the complete registry.
func ResolveDependencies(state registry.StateMap, resolver registry.DependencyResolver) map[registry.ID][]registry.ID {
	result := make(map[registry.ID][]registry.ID, len(state))
	_ = VisitDependencies(state, resolver, func(source, target registry.ID) error {
		result[source] = append(result[source], target)
		return nil
	})
	for id := range result {
		sort.Slice(result[id], func(i, j int) bool { return result[id][i].String() < result[id][j].String() })
	}
	return result
}
