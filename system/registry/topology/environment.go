// SPDX-License-Identifier: MPL-2.0

package topology

import (
	envapi "github.com/wippyai/runtime/api/env"
	"github.com/wippyai/runtime/api/registry"
)

// envVariableName follows the shortcut registered by system/env. Raw registry
// declarations and Go-authored typed configurations carry the same identity.
// Duplicate names retain runtime's first-registrant policy; static topology
// conservatively orders consumers after all declarants, not an invented winner.
func envVariableName(entry registry.Entry) string {
	if entry.Kind != envVariableKind {
		return ""
	}
	if entry.Data != nil {
		var name string
		switch data := entry.Data.Data().(type) {
		case map[string]any:
			name, _ = data["variable"].(string)
		case envapi.Variable:
			name = data.Name
		case *envapi.Variable:
			if data != nil {
				name = data.Name
			}
		}
		if name != "" {
			return name
		}
	}
	return entry.ID.String()
}

// envVariableStorage returns the storage a variable reads its value from, or
// the zero ID when the entry declares none. A consumer of the variable resolves
// its value through that storage when it is applied.
func envVariableStorage(entry registry.Entry) registry.ID {
	if entry.Kind != envVariableKind || entry.Data == nil {
		return registry.ID{}
	}
	switch data := entry.Data.Data().(type) {
	case map[string]any:
		if storage, _ := data["storage"].(string); storage != "" {
			return resolveDependencyID(entry.ID.NS, storage)
		}
	case envapi.Variable:
		return data.StorageID
	case *envapi.Variable:
		if data != nil {
			return data.StorageID
		}
	}
	return registry.ID{}
}

func environmentFallbackKey(namespace, name string) string {
	kind, value := parseDependency(name)
	switch kind {
	case "group":
		return groupPrefix + value
	case "namespace":
		return nsPrefix + value
	default:
		id := resolveDependencyID(namespace, value)
		return "id:" + id.String()
	}
}

// Candidate sorting needs resident aliases too: a variable outside the batch
// still shadows a relative ID inside it. The incremental path reads only the
// providers for referenced names, not every entry's payload. Rejected candidates
// never mutate this committed provider index.
//
// It also returns the storage each referenced variable reads from, keyed by the
// variable's ID, for variables referenced by name and for references that name
// no variable and resolve to a variable's ID. A consumer resolves its value
// through that storage when it is applied, and the variable can be resident and
// unchanged while its storage is part of the change set; visitDependencyKeys
// orders the consumer after that storage. Targets outside the change set
// create no edge.
func environmentVariablesForChanges(from registry.State, changes registry.ChangeSet, index *DepIndex, keys map[registry.ID]entryDepKeys) (map[string][]registry.ID, map[registry.ID]registry.ID) {
	var variables map[string][]registry.ID
	for _, declared := range keys {
		for _, name := range declared.env {
			if variables == nil {
				variables = make(map[string][]registry.ID)
			}
			variables[name] = nil
		}
	}
	if variables == nil {
		return nil, nil
	}
	byID := make(map[registry.ID]string)
	if index != nil {
		for name := range variables {
			for id := range index.variableNames[name] {
				byID[id] = name
			}
		}
	} else {
		for _, entry := range from {
			if name := envVariableName(entry); name != "" {
				if _, referenced := variables[name]; !referenced {
					continue
				}
				byID[entry.ID] = name
			}
		}
	}
	// Same-ID replacement input is normalized by operation kind, not execution
	// order. Apply removals first so a replacement keeps its new declaration.
	changed := make(map[registry.ID]*registry.Entry, len(changes))
	for i, operation := range changes {
		if operation.Kind == registry.EntryDelete {
			delete(byID, operation.Entry.ID)
			if _, replaced := changed[operation.Entry.ID]; !replaced {
				changed[operation.Entry.ID] = nil
			}
			continue
		}
		changed[operation.Entry.ID] = &changes[i].Entry
	}
	for _, operation := range changes {
		if operation.Kind == registry.EntryDelete {
			continue
		}
		name := envVariableName(operation.Entry)
		if _, referenced := variables[name]; referenced {
			byID[operation.Entry.ID] = name
		} else {
			delete(byID, operation.Entry.ID)
		}
	}
	for id, name := range byID {
		variables[name] = append(variables[name], id)
	}

	// The variables whose storage matters: those referenced by name, and the
	// IDs that unmatched references resolve to from each consumer.
	wanted := make(map[registry.ID]struct{}, len(byID))
	for id := range byID {
		wanted[id] = struct{}{}
	}
	for source, declared := range keys {
		for _, name := range declared.env {
			if len(variables[name]) > 0 {
				continue
			}
			if kind, value := parseDependency(name); kind == "direct" {
				wanted[resolveDependencyID(source.NS, value)] = struct{}{}
			}
		}
	}

	var storages map[registry.ID]registry.ID
	declare := func(variable, storage registry.ID) {
		if storage == (registry.ID{}) {
			return
		}
		if storages == nil {
			storages = make(map[registry.ID]registry.ID)
		}
		storages[variable] = storage
	}
	if index != nil {
		for id := range wanted {
			if _, isChanged := changed[id]; isChanged {
				continue
			}
			if storage, declared := index.variableStorages[id]; declared {
				declare(id, storage)
			}
		}
	} else {
		for _, entry := range from {
			if _, want := wanted[entry.ID]; !want {
				continue
			}
			if _, isChanged := changed[entry.ID]; isChanged {
				continue
			}
			declare(entry.ID, envVariableStorage(entry))
		}
	}
	for id, entry := range changed {
		if _, want := wanted[id]; want && entry != nil {
			declare(id, envVariableStorage(*entry))
		}
	}
	return variables, storages
}
