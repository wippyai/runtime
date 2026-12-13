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
  for _,bad in ipairs({-1,-0.5,1.5,0/0,math.huge,-math.huge,2^63}) do
   local ok, err = pcall(channel.new,bad)
   assert(not ok and tostring(err):find("nonnegative integer capacity expected", 1, true), tostring(err))
  end
  local ok, err = pcall(channel.new,"4")
  assert(not ok and tostring(err):find("number expected, got string", 1, true), tostring(err))
  for _,ch in ipairs({channel.new(),channel.new(0),channel.new(-0.0),channel.new(nil)}) do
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
	belowUpper := math.Nextafter(float64(upper), 0)
	lower := math.Trunc(belowUpper)
	largest := lua.LInteger(math.MaxInt)
	l.SetGlobal("upper", upper)
	l.SetGlobal("below_upper", lua.LNumber(belowUpper))
	l.SetGlobal("lower", lua.LNumber(lower))
	l.SetGlobal("largest", largest)
	if largest < math.MaxInt64 {
		l.SetGlobal("integer_overflow", largest+1)
	}
	require.NoError(t, l.DoString(`
		assert(not pcall(channel.new, upper))
		if below_upper ~= lower then
			assert(not pcall(channel.new, below_upper))
		end
		if integer_overflow then
			assert(not pcall(channel.new, integer_overflow))
		end
		a = channel.new(lower)
		b = channel.new(largest)
	`))
	require.Equal(t, int(lower), l.GetGlobal("a").(*lua.LUserData).Value.(*Channel).Slots())
	require.Equal(t, math.MaxInt, l.GetGlobal("b").(*lua.LUserData).Value.(*Channel).Slots())
}
