// SPDX-License-Identifier: MPL-2.0

package payload

import (
	"errors"
	"fmt"
	"sync"

	lua "github.com/wippyai/go-lua"
	"github.com/wippyai/runtime/api/payload"
	luavalue "github.com/wippyai/runtime/runtime/lua/engine/value"
)

const (
	UseDeepCopy = true // Set to true for deep copy, false for immutable in-place
)

// --- POOLING IMPLEMENTATION ---

// visitedMapPool holds maps used to track visited tables during recursive operations
// to prevent infinite loops and reduce GC pressure in hot paths.
var visitedMapPool = sync.Pool{
	New: func() any {
		// The pool creates a new map when it's empty.
		// We initialize with a small capacity; it will grow as needed.
		return make(map[*lua.LTable]*lua.LTable)
	},
}

// immutableVisitedMapPool is a separate pool for the immutable function,
// as the map value type is different (bool vs *lua.LTable).
var immutableVisitedMapPool = sync.Pool{
	New: func() any {
		return make(map[*lua.LTable]bool)
	},
}

// --- END POOLING IMPLEMENTATION ---

// ExportPayload exports a Lua value to a payload with optimized table handling.
func ExportPayload(value lua.LValue) payload.Payload {
	var processedValue lua.LValue
	if UseDeepCopy {
		processedValue = processAndDeepCopy(value)
	} else {
		processedValue = processAndImmutabilize(value)
	}
	return payload.NewPayload(processedValue, payload.Lua)
}

// ExportPayloads snapshots a reusable builder's arguments together. The caller
// copies supported Go values and returns nil for other userdata. A snapshot
// fails for executable or process-local state, including values reached
// through table keys and metatables.
func ExportPayloads(values []lua.LValue, copyUserdata func(any) *lua.LUserData) (payload.Payloads, error) {
	if len(values) == 0 {
		return nil, nil
	}
	tables := visitedMapPool.Get().(map[*lua.LTable]*lua.LTable)
	defer releaseVisited(tables)
	snapshot := graphCopy{tables: tables, copyUserdata: copyUserdata, builder: true}
	out := make(payload.Payloads, len(values))
	for i, v := range values {
		copied := snapshot.copyValue(v)
		if snapshot.failure != "" {
			return nil, fmt.Errorf("argument %d %s", i+1, snapshot.failure)
		}
		out[i] = payload.NewPayload(copied, payload.Lua)
	}
	return out, nil
}

type graphCopy struct {
	tables       map[*lua.LTable]*lua.LTable
	userdata     map[*lua.LUserData]lua.LValue
	copyUserdata func(any) *lua.LUserData
	failure      string
	builder      bool
}

func releaseVisited(visited map[*lua.LTable]*lua.LTable) {
	clear(visited)
	visitedMapPool.Put(visited)
}

// processAndImmutabilize processes a Lua value, making tables immutable in-place.
func processAndImmutabilize(value lua.LValue) lua.LValue {
	// Get a map from the pool.
	visited := immutableVisitedMapPool.Get().(map[*lua.LTable]bool)
	defer func() {
		// This ensures the next user gets a clean map.
		clear(visited)
		immutableVisitedMapPool.Put(visited)
	}()

	return makeTableImmutableRecursive(value, visited)
}

// processAndDeepCopy processes a Lua value, deep copying tables and clearing
// userdata other than the immutable JSON values, which cross by reference.
func processAndDeepCopy(value lua.LValue) lua.LValue {
	// Get a map from the pool instead of allocating a new one every time.
	visited := visitedMapPool.Get().(map[*lua.LTable]*lua.LTable)
	defer releaseVisited(visited)

	snapshot := graphCopy{tables: visited}
	return snapshot.copyValue(value)
}

// makeTableImmutableRecursive makes a table and all nested tables immutable.
func makeTableImmutableRecursive(value lua.LValue, visited map[*lua.LTable]bool) lua.LValue {
	table, ok := value.(*lua.LTable)
	if !ok {
		if err, isErr := value.(error); isErr {
			var luaErr *lua.Error
			if errors.As(err, &luaErr) {
				return value
			}
		}
		if ud, isUserdata := value.(*lua.LUserData); isUserdata {
			if luavalue.IsJSONValue(ud) {
				return ud
			}
			if ud.Value == nil {
				return lua.LNil
			}
			if err, ok := ud.Value.(error); ok {
				return lua.WrapError(err, "export")
			}
			return lua.LNil
		}
		return value
	}

	if visited[table] {
		return table
	}
	visited[table] = true

	if table.Array != nil {
		for i, v := range table.Array {
			table.Array[i] = makeTableImmutableRecursive(v, visited)
		}
	}
	if table.Strdict != nil {
		for key, v := range table.Strdict {
			table.Strdict[key] = makeTableImmutableRecursive(v, visited)
		}
	}
	if table.Dict != nil {
		for key, v := range table.Dict {
			table.Dict[key] = makeTableImmutableRecursive(v, visited)
		}
	}

	table.Immutable = true
	return table
}

// deepCopyTable creates a deep copy of a table, recursively copying nested tables.
func (g *graphCopy) deepCopyTable(original *lua.LTable) *lua.LTable {
	if newTable, ok := g.tables[original]; ok {
		return newTable
	}

	// Preserve scalar storage metadata; copy every mutable backing below.
	newTable := new(lua.LTable)
	*newTable = *original
	newTable.Metatable = lua.LNil
	newTable.Immutable = false
	g.tables[original] = newTable

	if original.Metatable != lua.LNil {
		if mt, ok := original.Metatable.(*lua.LTable); ok {
			newTable.Metatable = g.deepCopyTable(mt)
		} else {
			newTable.Metatable = g.copyValue(original.Metatable)
		}
	}
	if original.Array != nil {
		newTable.Array = make([]lua.LValue, len(original.Array))
		for i, v := range original.Array {
			newTable.Array[i] = g.copyValue(v)
		}
	}
	if original.Strdict != nil {
		newTable.Strdict = make(map[string]lua.LValue, len(original.Strdict))
		for key, v := range original.Strdict {
			newTable.Strdict[key] = g.copyValue(v)
		}
	}
	if original.Dict != nil {
		newTable.Dict = make(map[lua.LValue]lua.LValue, len(original.Dict))
		for key, v := range original.Dict {
			newKey := g.copyValue(key)
			if newKey == lua.LNil && g.builder {
				g.failure = "contains a table key that cannot be transferred"
				return newTable
			}
			newValue := g.copyValue(v)
			newTable.Dict[newKey] = newValue
		}
	}
	if original.Keys != nil {
		newTable.Keys = make([]lua.LValue, len(original.Keys))
		newTable.K2i = make(map[lua.LValue]int, len(original.K2i))
		for i, key := range original.Keys {
			newKey := g.copyValue(key)
			newTable.Keys[i] = newKey
			newTable.K2i[newKey] = i
		}
	}

	return newTable
}

// copyValue retains identity within this snapshot.
func (g *graphCopy) copyValue(value lua.LValue) lua.LValue {
	switch v := value.(type) {
	case *lua.LTable:
		return g.deepCopyTable(v)
	case *lua.Error:
		return v
	case *lua.LUserData:
		if luavalue.IsJSONValue(v) {
			return v
		}
		if copied := g.userdata[v]; copied != nil {
			return copied
		}
		if g.copyUserdata != nil && v.Value != nil {
			if copied := g.copyUserdata(v.Value); copied != nil {
				g.rememberUserdata(v, copied)
				if v.Metatable != copied.Metatable {
					copied.Metatable = g.copyValue(v.Metatable)
				}
				return copied
			}
		}
		if err, ok := v.Value.(error); ok {
			copied := lua.WrapError(err, "export")
			if g.builder {
				g.rememberUserdata(v, copied)
			}
			return copied
		}
		if g.builder && g.failure == "" {
			g.failure = "contains userdata that cannot be transferred"
		}
		return lua.LNil
	case nil, *lua.LNilType, lua.LBool, lua.LString, lua.LInteger, lua.LNumber, *lua.LType:
		return value
	default:
		// A closure can retain its defining environment even without any
		// upvalues. Threads and host-defined values may also own live state.
		if g.builder {
			if g.failure == "" {
				g.failure = "contains " + value.Type().String() + " that cannot be transferred"
			}
			return lua.LNil
		}
		return value
	}
}

func (g *graphCopy) rememberUserdata(source *lua.LUserData, copied lua.LValue) {
	if g.userdata == nil {
		g.userdata = make(map[*lua.LUserData]lua.LValue)
	}
	g.userdata[source] = copied
}
