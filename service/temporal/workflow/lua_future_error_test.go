// SPDX-License-Identifier: MPL-2.0

package workflow

import (
	"testing"

	lua "github.com/wippyai/go-lua"
	"github.com/wippyai/runtime/api/payload"
	"github.com/wippyai/runtime/api/pid"
	luaapi "github.com/wippyai/runtime/api/runtime/lua"
	"github.com/wippyai/runtime/runtime/lua/engine"
	"github.com/wippyai/runtime/runtime/lua/engine/value"
	"github.com/wippyai/runtime/runtime/lua/modules/future"
)

func TestLuaFutureErrorReplay(t *testing.T) {
	mod := &luaapi.ModuleDef{Name: "future_probe", Class: []string{luaapi.ClassDeterministic}, Build: func() (*lua.LTable, []luaapi.YieldType) {
		tbl := lua.CreateTable(0, 1)
		tbl.RawSetString("failed", lua.LGoFunc(func(l *lua.LState) int {
			f := future.New("test", engine.NewChannel(1))
			err := lua.NewLuaError(l, "unavailable").WithKind(lua.Unavailable).WithRetryable(true)
			f.CreateHandler()(l.Context(), l, pid.PID{}, "test", payload.Payloads{payload.NewPayload(err, payload.GoError)})
			value.PushTypedUserData(l, f, future.TypeName)
			return 1
		}))
		return tbl, nil
	}}
	replayLuaChange(t, mod, "future-error", `
    local err, complete = m.failed():error()
    assert(complete and err)
    assert(err:kind() == (corrected and "Unavailable" or "Internal"))
    assert(err:retryable() == corrected)
    `)
}
