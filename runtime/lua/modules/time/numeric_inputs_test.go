// SPDX-License-Identifier: MPL-2.0

package time

import (
	"math"
	"testing"

	lua "github.com/wippyai/go-lua"
)

func TestNumericDurationBounds(t *testing.T) {
	l := lua.NewState()
	defer l.Close()
	tbl, _ := Module.Build()
	l.SetGlobal("time", tbl)
	if err := l.DoString(`
  for _,bad in ipairs({math.huge,-math.huge,0/0,2^63,-(2^64)}) do
   local d,err=time.parse_duration(bad)
   assert(d==nil and errors.is(err,errors.INVALID))
   assert(not pcall(function() return time.unix(0,0):add(bad) end))
  end
  assert(time.parse_duration(math.maxinteger):nanoseconds()==math.maxinteger)
  assert(time.parse_duration(-(2^63)):nanoseconds()==math.mininteger)
  assert(time.parse_duration(0.5*time.SECOND):milliseconds()==500)
 `); err != nil {
		t.Fatal(err)
	}
}

func TestWaitDurationBounds(t *testing.T) {
	l := lua.NewState()
	defer l.Close()
	for _, v := range []float64{math.NaN(), math.Inf(1), math.Inf(-1), 0x1p63, -0x1p64} {
		l.Push(lua.LNumber(v))
		if _, err := ParseDuration(l, 1); err == nil {
			t.Errorf("accepted %g", v)
		}
		l.Pop(1)
	}
}
