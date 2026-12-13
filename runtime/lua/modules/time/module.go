// SPDX-License-Identifier: MPL-2.0

package time

import (
	stdtime "time"

	lua "github.com/wippyai/go-lua"
	"github.com/wippyai/runtime/runtime/lua/engine/value"
)

// Time wraps time.Time for Lua userdata.
type Time struct {
	time    stdtime.Time
	utcView bool
}

// wall returns the calendar representation. Values from now retain their
// monotonic reading for comparisons and subtraction.
func (t *Time) wall() stdtime.Time {
	if t.utcView {
		return t.time.UTC()
	}
	return t.time
}

// Duration wraps time.Duration for Lua userdata.
type Duration struct {
	duration stdtime.Duration
}

// Location wraps time.Location for Lua userdata.
type Location struct {
	location *stdtime.Location
}

// Pre-created location values (cached, immutable)
var utcLocation = &Location{location: stdtime.UTC}

// CopyValue creates a receiver-owned clock value with its canonical metatable.
// Timers and tickers belong to the process that registered them.
func CopyValue(v any) *lua.LUserData {
	switch v := v.(type) {
	case *Time:
		return copyClockValue(v, timeTypeName)
	case *Duration:
		return copyClockValue(v, durationTypeName)
	case *Location:
		return copyClockValue(v, locationTypeName)
	default:
		return nil
	}
}

func copyClockValue[T any](v *T, typeName string) *lua.LUserData {
	if v == nil {
		return nil
	}
	copied := *v
	return &lua.LUserData{Value: &copied, Metatable: value.GetTypeMetatable(nil, typeName)}
}
