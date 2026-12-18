// SPDX-License-Identifier: MPL-2.0

package json

import (
	lua "github.com/wippyai/go-lua"
	luavalue "github.com/wippyai/runtime/runtime/lua/engine/value"
	"github.com/wippyai/runtime/runtime/lua/internal/jsondecode"
)

const maxNestingDepth = jsondecode.MaxNestingDepth

// ErrMaxDepthExceeded is returned when JSON nesting exceeds the limit.
var ErrMaxDepthExceeded = jsondecode.ErrMaxDepthExceeded

// Decode parses JSON data and returns a Lua value. JSON null decodes to nil,
// so null object members are absent from the result.
// It uses jsontext for direct token-to-Lua conversion without an intermediate
// map[string]any representation.
func Decode(data []byte) (lua.LValue, error) {
	return jsondecode.Decode(nil, data, lua.LNil)
}

// DecodeWithNulls parses JSON data like Decode, except that JSON null decodes
// to value.JSONNull: null object members stay present and null array elements
// keep their positions.
func DecodeWithNulls(data []byte) (lua.LValue, error) {
	return jsondecode.Decode(nil, data, luavalue.JSONNull)
}

// DecodeValue converts Go value to Lua value.
// Provided for callers converting already-decoded Go values. Decode bypasses
// it to avoid building an intermediate Go object graph.
func DecodeValue(value any) lua.LValue {
	switch converted := value.(type) {
	case bool:
		return lua.LBool(converted)
	case float64:
		return lua.LNumber(converted)
	case int64:
		return lua.LInteger(converted)
	case string:
		return lua.LString(converted)
	case []any:
		tb := &lua.LTable{
			Metatable: lua.LNil,
			Array:     make([]lua.LValue, len(converted)),
		}
		for i, item := range converted {
			tb.Array[i] = DecodeValue(item)
		}
		return tb
	case map[string]any:
		tb := &lua.LTable{
			Metatable: lua.LNil,
			Strdict:   make(map[string]lua.LValue, len(converted)),
		}
		for key, item := range converted {
			tb.Strdict[key] = DecodeValue(item)
		}
		return tb
	case nil:
		return lua.LNil
	}
	return lua.LNil
}
