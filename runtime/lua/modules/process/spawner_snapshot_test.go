// SPDX-License-Identifier: MPL-2.0

package process

import (
	"testing"

	"github.com/stretchr/testify/require"
	lua "github.com/wippyai/go-lua"
	"github.com/wippyai/runtime/api/pid"
	"github.com/wippyai/runtime/api/relay"
)

func TestSpawnerMessageOwnership(t *testing.T) {
	l, _ := newLuaWithPID(t)
	require.NoError(t, l.DoString(`
   item = {nested={label="original"}}
   base = process.with_context({}):with_message("work", item, nil, false)
   branch = base:with_message("flush")
 `))
	launch := func(name string) *SpawnYield {
		l.SetTop(0)
		l.Push(l.GetGlobal(name))
		l.Push(lua.LString("app:worker"))
		l.Push(lua.LString("app:host"))
		require.Equal(t, -1, spawnerSpawn(l))
		y := l.Get(-1).(*SpawnYield)
		t.Cleanup(y.Release)
		return y
	}
	deliver := func(y *SpawnYield) {
		relay.ReleasePackage(relay.NewMessagePackage(pid.PID{}, pid.PID{}, y.Start.Messages...))
	}
	first := launch("base")
	require.Len(t, first.Start.Messages, 1)
	deliver(first)
	for _, name := range []string{"base", "branch"} {
		y := launch(name)
		msgs := y.Start.Messages
		require.NotNil(t, msgs[0])
		require.Equal(t, "work", msgs[0].Topic)
		require.Len(t, msgs[0].Payloads, 3)
		require.Equal(t, lua.LNil, msgs[0].Payloads[1].Data())
		require.Equal(t, lua.LFalse, msgs[0].Payloads[2].Data())
		if name == "branch" {
			require.Len(t, msgs, 2)
			require.Equal(t, "flush", msgs[1].Topic)
			require.Empty(t, msgs[1].Payloads)
		}
		deliver(y)
	}
}

func TestSpawnerSnapshotsTables(t *testing.T) {
	l, _ := newLuaWithPID(t)
	require.NoError(t, l.DoString(`
   item = {nested={label="original"}}
   builder = process.with_context({}):with_message("work", item)
   item.nested.label="changed"
 `))
	push := func() {
		l.SetTop(0)
		l.Push(l.GetGlobal("builder"))
		l.Push(lua.LString("app:worker"))
		l.Push(lua.LString("app:host"))
		l.Push(l.GetGlobal("item"))
	}
	nested := func(v any) *lua.LTable { return v.(*lua.LTable).RawGetString("nested").(*lua.LTable) }
	push()
	require.Equal(t, -1, spawnerExec(l))
	ex := l.Get(-1).(*ExecYield)
	defer ex.Release()
	require.NotSame(t, nested(l.GetGlobal("item")), nested(ex.Input[0].Data()))
	for i := 0; i < 2; i++ {
		push()
		require.Equal(t, -1, spawnerSpawn(l))
		y := l.Get(-1).(*SpawnYield)
		defer y.Release()
		require.NotSame(t, nested(l.GetGlobal("item")), nested(y.Start.Input[0].Data()))
		record := nested(y.Start.Messages[0].Payloads[0].Data())
		require.Equal(t, lua.LString("original"), record.RawGetString("label"))
		record.RawSetString("label", lua.LString("consumed"))
		relay.ReleasePackage(relay.NewMessagePackage(pid.PID{}, pid.PID{}, y.Start.Messages...))
	}
}

func TestSpawnerOverlayRejectsInvalidKey(t *testing.T) {
	l, _ := newLuaWithPID(t)
	require.NoError(t, l.DoString(`base = process.with_context({label="original"})`))
	require.ErrorContains(t, l.DoString(`base:with_context({[1]="invalid",label="changed"})`), "context keys must be strings")
	value, ok := l.GetGlobal("base").(*lua.LUserData).Value.(*Spawner).values.Get("label")
	require.True(t, ok)
	require.Equal(t, "original", value)
}
