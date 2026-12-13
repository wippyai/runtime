// SPDX-License-Identifier: MPL-2.0

package tty

import (
	"testing"

	"github.com/stretchr/testify/require"
	luaapi "github.com/wippyai/runtime/api/runtime/lua"
	"github.com/wippyai/runtime/runtime/lua/code"
	"github.com/wippyai/runtime/runtime/lua/engine"
)

func TestAgentSurfaceSDKTypes(t *testing.T) {
	config := code.DefaultTypeCheckConfig()
	config.Enabled = true
	config.SkipUntyped = false
	checker := code.NewTypeChecker(config, []*luaapi.ModuleDef{Module})
	_, diagnostics, err := checker.Check(`
local tty = require("tty")
local owner = tty.viewport({width=120,height=40,page={foreground="#102030",background="#f0e0d0"}})
assert(owner:set_page({foreground="#ffffff",background="#000000"}))
assert(owner:set_page(nil))
local ref = owner:mount("{remote@agents|agent}", {observe=true,input=true,resize=true})
local view = tty.attach(ref)
view:send({type="key",key="enter",key_type="enter",action="press"})
view:send({type="mouse",action="press",button="left",x=1,y=1})
view:send({type="paste",text="echo hello"})
view:resize(100,30)
local changes = view:updates()
local revision, open = changes:receive()
local update_case = changes:case_receive()
local events = tty.events()
local input_case = events:case_receive()
local event, input_open = events:receive()
local handle, handle_error = owner:handle()
owner:revoke(ref)
view:close()
`, "agent_surface_types.lua", nil)
	require.NoError(t, err)
	require.False(t, code.HasErrors(diagnostics), "SDK rejects documented agent flow: %v", diagnostics)
}

func TestAgentSurfaceSDKRejectsInvalidInput(t *testing.T) {
	config := code.DefaultTypeCheckConfig()
	config.Enabled = true
	config.SkipUntyped = false
	checker := code.NewTypeChecker(config, []*luaapi.ModuleDef{Module})
	_, diagnostics, err := checker.Check(`
 local tty=require("tty")
 local view=tty.attach("ref")
 view:send({type="key",key="enter",key_type="enter",action="click"})
 `, "invalid_surface_input.lua", nil)
	require.NoError(t, err)
	require.True(t, code.HasErrors(diagnostics), "invalid input must be rejected by SDK types")
}

func TestNativeChannelsPreserveSelectValueTypes(t *testing.T) {
	config := code.DefaultTypeCheckConfig()
	config.Enabled = true
	config.SkipUntyped = false
	checker := code.NewTypeChecker(config, []*luaapi.ModuleDef{engine.ChannelModule, Module})
	_, diagnostics, err := checker.Check(`
local channel = require("channel")
local tty = require("tty")

local events = tty.events()
local view = tty.viewport()
local updates = view:updates()
local selected = channel.select({
    events:case_receive(),
    updates:case_receive(),
})

if selected.channel == events then
    local event: tty.TTYEvent = selected.value
    local event_type: string = event.type
else
    local revision: integer = selected.value
end
`, "native_channel_select_types.lua", nil)
	require.NoError(t, err)
	require.False(t, code.HasErrors(diagnostics), "native select types lost their value contract: %v", diagnostics)
}

func TestViewportUpdateReceiveCanEndWithoutRevision(t *testing.T) {
	config := code.DefaultTypeCheckConfig()
	config.Enabled = true
	config.SkipUntyped = false
	checker := code.NewTypeChecker(config, []*luaapi.ModuleDef{Module})
	const setup = `
local tty = require("tty")
local view = tty.viewport()
local updates = view:updates()
local revision, open = updates:receive()
`
	for _, tc := range []struct {
		name      string
		use       string
		wantError bool
	}{
		{"unchecked", "local n: integer = revision", true},
		{"closed", "if not open then local n: integer = revision end", true},
		{"open", "if open then local n: integer = revision end", false},
		{"early return", "if not open then return end local n: integer = revision", false},
		{"revision present", "if revision ~= nil then local n: integer = revision end", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, diagnostics, err := checker.Check(setup+tc.use, "viewport_receive.lua", nil)
			require.NoError(t, err)
			require.Equal(t, tc.wantError, code.HasErrors(diagnostics), "%v", diagnostics)
		})
	}
}
