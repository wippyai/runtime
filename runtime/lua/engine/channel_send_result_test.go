// SPDX-License-Identifier: MPL-2.0

package engine

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/wippyai/go-lua/types/typ"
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
