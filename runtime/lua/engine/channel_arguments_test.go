// SPDX-License-Identifier: MPL-2.0

package engine

import (
	"math"
	"testing"

	"github.com/stretchr/testify/require"
	lua "github.com/wippyai/go-lua"
)

func TestChannelCapacityArguments(t *testing.T) {
	l := lua.NewState()
	defer l.Close()
	LoadModuleDef(l, ChannelModule)
	require.NoError(t, l.DoString(`
  for _,bad in ipairs({-1,1.5,0/0,math.huge,-math.huge,2^63,"4"}) do
   assert(not pcall(channel.new,bad), "accepted capacity "..tostring(bad))
  end
  for _,ch in ipairs({channel.new(),channel.new(0),channel.new(nil)}) do
   assert(channel.select{ch:case_send(1), default=true}.default)
  end
  local ch=channel.new(1.0)
  assert(ch:send(false))
  assert(channel.select{ch:case_send(2),default=true}.default)
 `))
}

func TestChannelCapacityNativeIntBoundary(t *testing.T) {
	l := lua.NewState()
	defer l.Close()
	LoadModuleDef(l, ChannelModule)

	const upper = lua.LNumber(math.MaxInt + 1)
	lower := math.Trunc(math.Nextafter(float64(upper), 0))
	l.SetGlobal("upper", upper)
	l.SetGlobal("lower", lua.LNumber(lower))
	l.SetGlobal("largest", lua.LInteger(math.MaxInt))
	require.NoError(t, l.DoString(`
		assert(not pcall(channel.new, upper))
		a = channel.new(lower)
		b = channel.new(largest)
	`))
	require.Equal(t, int(lower), l.GetGlobal("a").(*lua.LUserData).Value.(*Channel).Slots())
	require.Equal(t, math.MaxInt, l.GetGlobal("b").(*lua.LUserData).Value.(*Channel).Slots())
}

func TestChannelSelectRequiresCaseOrDefault(t *testing.T) {
	p := startChannelProcess(t, `
  assert(channel.select({},true).default)
  assert(channel.select{false,default=true}.default)
  assert(not pcall(channel.select,{}))
  assert(not pcall(channel.select,{false, ignored="no case"}))
  return true
 `)
	defer p.Close()
	require.NoError(t, runUntilDone(t, p, 10))
}
