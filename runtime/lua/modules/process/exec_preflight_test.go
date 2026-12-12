// SPDX-License-Identifier: MPL-2.0

package process

import (
	"testing"

	"github.com/stretchr/testify/require"
	lua "github.com/wippyai/go-lua"
)

func TestBuilderExecRejectsDroppedLaunchSettings(t *testing.T) {
	for _, tc := range []struct{ name, chain, host, want string }{
		{"named", `:with_name("importer")`, "app:host", "with_name"},
		{"queued", `:with_message("import", "J7")`, "app:host", "with_message"},
		{"network", `:with_options({network="app:egress"})`, "app:host", "with_options"},
		{"terminal", `:with_options({terminal="grant"})`, "app:host", "with_options"},
		{"empty host", "", "", "host ID required"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l, _ := newLuaWithPID(t)
			require.NoError(t, l.DoString("builder = process.with_context({})"+tc.chain))
			err := l.DoString(`builder:exec("app:worker", "` + tc.host + `")`)
			require.ErrorContains(t, err, tc.want)
		})
	}
}

func TestBuilderExecAllowsEmptyOptions(t *testing.T) {
	l, _ := newLuaWithPID(t)
	require.NoError(t, l.DoString(`builder = process.with_options({}):with_context({trace="t"})`))
	l.Push(l.GetGlobal("builder"))
	l.Push(lua.LString("app:worker"))
	l.Push(lua.LString("app:host"))
	l.Push(lua.LFalse)
	require.Equal(t, -1, spawnerExec(l))
	y := l.Get(-1).(*ExecYield)
	defer y.Release()
	require.Len(t, y.Context, 1)
	require.Len(t, y.Input, 1)
	require.Equal(t, lua.LFalse, y.Input[0].Data())
}
