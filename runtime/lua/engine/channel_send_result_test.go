// SPDX-License-Identifier: MPL-2.0

package engine

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/wippyai/go-lua/types/typ"
	luaapi "github.com/wippyai/runtime/api/runtime/lua"
	"github.com/wippyai/runtime/runtime/lua/code"
)

func TestBlockedChannelSendErrorResult(t *testing.T) {
	p := startChannelProcess(t, `
  local ch, done = channel.new(), channel.new()
  coroutine.spawn(function()
   local accepted, err = ch:send("pending")
   done:send(accepted == nil and err ~= nil)
  end)
  coroutine.yield()
  ch:close()
  local failed = done:receive()
  assert(failed)
  assert(not pcall(function() ch:send("late") end))
  return true
 `)
	defer p.Close()
	require.NoError(t, runUntilDone(t, p, 20))
	for _, method := range channelType.Methods {
		if method.Name == "send" {
			require.Len(t, method.Type.Returns, 2)
			require.True(t, typ.TypeEquals(method.Type.Returns[0], typ.NewOptional(typ.Boolean)))
			require.True(t, typ.TypeEquals(method.Type.Returns[1], typ.NewOptional(typ.LuaError)))
			return
		}
	}
	t.Fatal("missing channel send method")
}

func TestChannelSendResultNarrowing(t *testing.T) {
	cfg := code.DefaultTypeCheckConfig()
	cfg.Enabled = true
	cfg.SkipUntyped = false
	checker := code.NewTypeChecker(cfg, []*luaapi.ModuleDef{ChannelModule})
	const setup = `
local channel = require("channel")
local ch = channel.new(1)
local accepted, err = ch:send(42)
`
	for _, tc := range []struct {
		name      string
		body      string
		wantError bool
	}{
		{"unconditional", "local ok: boolean = accepted", true},
		{"successful send", "if err then return end local ok: boolean = accepted", false},
		{"failed send", "if err then local ok: boolean = accepted end", true},
		{"value guard", "if accepted then local ok: boolean = accepted end", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, diagnostics, err := checker.Check(setup+tc.body, "send.lua", nil)
			require.NoError(t, err)
			require.Equal(t, tc.wantError, code.HasErrors(diagnostics), "%v", diagnostics)
		})
	}
}
