// SPDX-License-Identifier: MPL-2.0

package time

import (
	"math"
	"testing"

	lua "github.com/wippyai/go-lua"
	"github.com/wippyai/go-lua/types/typ"
)

func TestExactTimeInputs(t *testing.T) {
	l := lua.NewState()
	defer l.Close()
	tbl, _ := Module.Build()
	l.SetGlobal("time", tbl)
	for name, script := range map[string]string{
		"components": `
  assert(not pcall(time.date, 2024, 1.5, 1, 0, 0, 0, 0))
  assert(not pcall(time.fixed_zone, "offset", 0.5))
  local epoch = time.unix(0,0)
  assert(not pcall(function() return epoch:add_date(0,0,1.5) end))
  assert(time.date(2024, 2.0, 30, 0, 0, 0, 0):day()==1)
 `,
		"unix": `
  assert(not pcall(time.unix, 1.75, 0))
  assert(not pcall(time.unix, 0, math.huge))
  assert(not pcall(time.unix, 2^63, 0))
  assert(time.unix(0, 9007199254740993):unix_nano()==9007199254740993)
  assert(time.unix(0, -1):unix_nano()==-1)
 `,
		"duration": `
  for _,bad in ipairs({math.huge,-math.huge,0/0,2^63,-(2^64)}) do
   local d,err=time.parse_duration(bad)
   assert(d==nil and errors.is(err,errors.INVALID))
   assert(not pcall(function() return time.unix(0,0):add(bad) end))
  end
  assert(time.parse_duration(math.maxinteger):nanoseconds()==math.maxinteger)
  assert(time.parse_duration(-(2^63)):nanoseconds()==math.mininteger)
  assert(time.parse_duration(0.5*time.SECOND):milliseconds()==500)
 `,
	} {
		t.Run(name, func(t *testing.T) {
			if err := l.DoString(script); err != nil {
				t.Fatal(err)
			}
		})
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

func TestWaitErrorTypes(t *testing.T) {
	record := ModuleTypes().Export.(*typ.Record)
	for _, name := range []string{"sleep", "after"} {
		fn := record.GetField(name).Type.(*typ.Function)
		if len(fn.Returns) != 2 || !typ.TypeEquals(fn.Returns[1], typ.NewOptional(typ.LuaError)) {
			t.Errorf("%s returns %v", name, fn.Returns)
		}
	}
}
