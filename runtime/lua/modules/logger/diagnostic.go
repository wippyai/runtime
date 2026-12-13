// SPDX-License-Identifier: MPL-2.0

package logger

import (
	"math"
	"slices"
	"strconv"

	lua "github.com/wippyai/go-lua"
	"github.com/wippyai/runtime/runtime/lua/engine/value"
)

// Snapshot a structured error before handing it to the logging backend. Only
// a table containing exactly the keys 1..n needs an n-element output slice.
func diagnosticTable(t *lua.LTable, path []*lua.LTable) any {
	if slices.Contains(path, t) {
		return "<recursive table>"
	}
	path = append(path, t)
	convert := func(v lua.LValue) any {
		switch v := v.(type) {
		case *lua.LTable:
			return diagnosticTable(v, path)
		case lua.LNumber:
			// Match Zap's JSON float encoding inside reflected maps and slices.
			n := float64(v)
			if math.IsNaN(n) || math.IsInf(n, 0) {
				return strconv.FormatFloat(n, 'g', -1, 64)
			}
			return n
		default:
			return value.ToGoAny(v)
		}
	}

	if n, ok := diagnosticSequenceLength(t); ok {
		sequence := make([]any, n)
		for i := range sequence {
			sequence[i] = convert(t.RawGetInt(i + 1))
		}
		return sequence
	}

	fields := make(map[string]any, len(t.Strdict)+len(t.Dict))
	if len(t.Array) == 0 && len(t.Dict) == 0 {
		for k, v := range t.Strdict {
			if v != lua.LNil {
				fields[k] = convert(v)
			}
		}
		return fields
	}
	ambiguous := false
	t.ForEach(func(k, v lua.LValue) {
		if ambiguous {
			return
		}
		key := k.String()
		if _, exists := fields[key]; exists {
			ambiguous = true
			return
		}
		fields[key] = convert(v)
	})
	if ambiguous {
		return "<ambiguous table keys>"
	}
	return fields
}

// A sparse key can be much larger than the number of entries. Checking at
// most count positions keeps the conversion independent of that key's value.
func diagnosticSequenceLength(t *lua.LTable) (int, bool) {
	if len(t.Strdict) != 0 {
		return 0, false
	}
	if len(t.Dict) == 0 {
		last := t.Len()
		if last == 0 {
			return 0, t.Array != nil && t.Strdict == nil && t.Dict == nil
		}
		return last, !slices.Contains(t.Array[:last], lua.LNil)
	}
	count := 0
	t.ForEach(func(_, _ lua.LValue) { count++ })
	if count == 0 {
		return 0, false
	}
	for i := 1; i <= count; i++ {
		if t.RawGetInt(i) == lua.LNil {
			return 0, false
		}
	}
	return count, true
}
