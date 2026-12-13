// SPDX-License-Identifier: MPL-2.0

package stream

import (
	"testing"

	"github.com/stretchr/testify/require"
	lua "github.com/wippyai/go-lua"
	"github.com/wippyai/go-lua/types/io"
	streamapi "github.com/wippyai/runtime/api/stream"
	"github.com/wippyai/runtime/runtime/lua/code"
)

func TestStreamResultTypes(t *testing.T) {
	for _, tc := range []struct {
		name, body, wantError string
	}{
		{"EOF even without error", `local data, err = s:read(8)
 if err then return end
 local text: string = data`, "cannot assign string? to string"},
		{"checked read", `local data, err = s:read(8)
 if err or data == nil then return end
 local text: string = data`, ""},
		{"unchecked creation", `local sc = s:scanner()
 return sc:scan()`, "cannot call method on optional value"},
		{"checked creation and terminal text", `local sc, err = s:scanner("lines")
 if err then return end
 local ok, scanErr = sc:scan()
 if scanErr or ok then return end
 local message: string? = sc:err()
 return message`, ""},
		{"terminal text is not a structured error", `local sc, err = s:scanner()
 if err then return end
 local message = sc:err()
 if message then return message:kind() end`, "no method kind"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checker := code.NewTypeChecker(code.TypeCheckConfig{Enabled: true, Strict: true}, nil)
			src := "local stream = require('stream')\nlocal function inspect(s: stream.Stream)\n" + tc.body + "\nend\nreturn inspect"
			_, diagnostics, err := checker.Check(src, "inspect.lua", map[string]*io.Manifest{"stream": ModuleTypes()})
			require.NoError(t, err)
			if tc.wantError == "" {
				require.False(t, code.HasErrors(diagnostics), "%v", diagnostics)
				return
			}
			require.Len(t, diagnostics, 1)
			require.True(t, code.HasErrors(diagnostics))
			require.Contains(t, diagnostics[0].Message, tc.wantError)
		})
	}
}

func TestScannerTerminalErrorValue(t *testing.T) {
	l := lua.NewState()
	defer l.Close()
	ud := NewScanner(l, 1).(*lua.LUserData)
	l.SetGlobal("sc", ud)
	require.NoError(t, l.DoString(`assert(sc:err() == nil)`))
	y := AcquireScannerScanYield(1, ud.Value.(*Scanner))
	defer y.Release()
	got := y.HandleResult(l, streamapi.ScanResult{Error: "token too long"}, nil)
	require.Equal(t, []lua.LValue{lua.LFalse, lua.LNil}, got)
	require.NoError(t, l.DoString(`assert(sc:err() == "token too long")`))
}
