// SPDX-License-Identifier: MPL-2.0

package tty

import (
	"testing"

	"github.com/stretchr/testify/require"
	luaapi "github.com/wippyai/runtime/api/runtime/lua"
	ttyapi "github.com/wippyai/runtime/api/tty"
	"github.com/wippyai/runtime/runtime/lua/code"
	ttysys "github.com/wippyai/runtime/system/tty"
)

func TestLuaSurfaceFrameSizeReachesSnapshot(t *testing.T) {
	service := ttysys.NewService()
	defer service.Close()
	shell := luaViewportState(t, service)
	require.NoError(t, shell.DoString(`
		view = assert(tty.viewport({width = 40, height = 12}))
		grant = assert(view:grant())
	`))

	producer := luaViewportState(t, service)
	producerCtx := viewportProcessContext(t, service, "producer")
	binding, err := service.Binding(luaString(t, shell, "grant"))
	require.NoError(t, err)
	port, err := binding.Resolve(producerCtx)
	require.NoError(t, err)
	require.NoError(t, ttyapi.WithPort(producerCtx, port))
	producer.SetContext(producerCtx)

	require.NoError(t, producer.DoString(`
		surface = assert(tty.surface())
		assert(surface:present({"same"}))
	`))
	require.NoError(t, shell.DoString(`
		local snapshot = view:snapshot()
		assert(snapshot.frame_width == nil and snapshot.frame_height == nil)
		assert(view:resize(90, 30))
	`))
	require.NoError(t, producer.DoString(`
		assert(surface:present({"same"}, {width = 40, height = 12}))
	`))
	require.NoError(t, shell.DoString(`
		local stale = view:snapshot()
		assert(stale.width == 90 and stale.height == 30)
		assert(stale.frame_width == 40 and stale.frame_height == 12)
		revision = stale.revision
	`))
	require.NoError(t, producer.DoString(`
		assert(surface:present({"same"}, {width = 90, height = 30}))
	`))
	require.NoError(t, shell.DoString(`
		local drawn = assert(view:snapshot(revision))
		assert(drawn.frame_width == 90 and drawn.frame_height == 30)
	`))
	require.NoError(t, producer.DoString(`
		for _, options in ipairs({
			{width = 90}, {height = 30}, {width = 0, height = 30}, {width = 90, height = 1.5},
			{width = "90", height = 30}, {width = 65536, height = 1}, {width = 1024, height = 1024},
		}) do
			local stats, err = surface:present({"other"}, options)
			assert(stats == nil and err, "size must be rejected")
		end
	`))
}

func TestLuaFrameSizeTypes(t *testing.T) {
	config := code.DefaultTypeCheckConfig()
	config.Enabled = true
	config.SkipUntyped = false
	checker := code.NewTypeChecker(config, []*luaapi.ModuleDef{Module})
	_, diagnostics, err := checker.Check(`
local tty = require("tty")
local surface = tty.surface()
surface:present({"row"}, {width = 80, height = 24})
local view = tty.viewport()
local snapshot = view:snapshot()
if snapshot then
    local width: integer? = snapshot.frame_width
    local height: integer? = snapshot.frame_height
end
`, "frame_size_types.lua", nil)
	require.NoError(t, err)
	require.False(t, code.HasErrors(diagnostics), "%v", diagnostics)
}
