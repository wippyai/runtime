// SPDX-License-Identifier: MPL-2.0

package topology

import (
	"slices"
	"sort"
	"strings"

	"github.com/wippyai/runtime/api/registry"
)

const (
	envVariableKind      registry.Kind = "env.variable"
	envStoragePrefix                   = "env.storage."
	envStorageRouterKind registry.Kind = "env.storage.router"
)

func isEnvDefinition(kind registry.Kind) bool {
	return kind == envVariableKind || strings.HasPrefix(kind, envStoragePrefix)
}

// envVariableStorageTemplated reports whether a variable names its storage
// through an environment placeholder, so the storage it reads is known only
// when the variable is decoded.
func envVariableStorageTemplated(entry registry.Entry) bool {
	if entry.Kind != envVariableKind || entry.Data == nil {
		return false
	}
	data, ok := entry.Data.Data().(map[string]any)
	if !ok {
		return false
	}
	storage, _ := data["storage"].(string)
	return strings.Contains(storage, "${")
}

// TouchesEnvironment reports whether changes create, update or delete an env
// definition, by the entry's kind before or after the change.
func (d *DepIndex) TouchesEnvironment(changes registry.ChangeSet) bool {
	for _, op := range changes {
		if isEnvDefinition(op.Entry.Kind) {
			return true
		}
		if _, ok := d.envDefinitions[op.Entry.ID]; ok {
			return true
		}
	}
	return false
}

// EnvironmentRefresh returns the resident entries that resolve environment
// values through a definition the change set creates, updates or deletes.
//
// A changed variable reaches every entry that references its old or new name,
// or its ID. A changed storage reaches the variables that read it, the router
// storages that list it, and every variable whose storage is a placeholder. An
// entry reached this way that is itself an env definition reaches further.
// Entries the change set touches are left out: it dispatches them already.
//
// The result maps each entry to the definitions that reach it: the change
// set's own, or other entries in the result. SortChangeSetWithRefresh orders
// the entry after their operations.
//
// state and index describe the registry before the change set.
func EnvironmentRefresh(state registry.StateMap, index *DepIndex, changes registry.ChangeSet) map[registry.ID][]registry.ID {
	if index == nil || !index.TouchesEnvironment(changes) {
		return nil
	}
	touched := make(map[registry.ID]struct{}, len(changes))
	var queue []registry.Entry
	for _, op := range changes {
		touched[op.Entry.ID] = struct{}{}
		if isEnvDefinition(op.Entry.Kind) {
			queue = append(queue, op.Entry)
		}
		if prev, ok := state[op.Entry.ID]; ok && isEnvDefinition(prev.Kind) {
			queue = append(queue, prev)
		}
	}
	if len(queue) == 0 {
		return nil
	}

	type definition struct {
		id   registry.ID
		kind registry.Kind
		name string
	}
	visited := make(map[registry.ID]struct{})
	expanded := make(map[definition]struct{})
	refresh := make(map[registry.ID][]registry.ID)
	var cause registry.ID
	reach := func(id registry.ID) {
		if id.Equal(cause) {
			return
		}
		if _, dispatched := touched[id]; !dispatched {
			if _, resident := state[id]; resident {
				refresh[id] = append(refresh[id], cause)
			}
		}
		if _, seen := visited[id]; seen {
			return
		}
		visited[id] = struct{}{}
		if entry, resident := state[id]; resident && isEnvDefinition(entry.Kind) {
			queue = append(queue, entry)
		}
	}

	for len(queue) > 0 {
		entry := queue[0]
		queue = queue[1:]
		key := definition{id: entry.ID, kind: entry.Kind, name: envVariableName(entry)}
		if _, done := expanded[key]; done {
			continue
		}
		expanded[key] = struct{}{}
		cause = entry.ID

		if entry.Kind == envVariableKind {
			for id := range index.env[envVariableName(entry)] {
				reach(id)
			}
			for id := range index.envFallback["id:"+entry.ID.String()] {
				reach(id)
			}
			continue
		}
		for variable, storage := range index.variableStorages {
			if storage.Equal(entry.ID) {
				reach(variable)
			}
		}
		for id := range index.templatedVariables {
			reach(id)
		}
		for id := range index.direct[entry.ID] {
			if dependent, ok := state[id]; ok && dependent.Kind == envStorageRouterKind {
				reach(id)
			}
		}
	}
	if len(refresh) == 0 {
		return nil
	}
	for id, causes := range refresh {
		sort.Slice(causes, func(i, j int) bool { return causes[i].String() < causes[j].String() })
		refresh[id] = slices.CompactFunc(causes, func(a, b registry.ID) bool { return a.Equal(b) })
	}
	return refresh
}
