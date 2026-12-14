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

func TestOverlappingSpawnerLaunchesOwnMessageStorage(t *testing.T) {
	l, _ := newLuaWithPID(t)
	require.NoError(t, l.DoString(`builder = process.with_context({}):with_message("work", "data")`))
	var launches []*SpawnYield
	for _, spawn := range []func(*lua.LState) int{spawnerSpawn, spawnerSpawnLinked, spawnerSpawnMonitored, spawnerSpawnLinkedMonitored} {
		l.SetTop(0)
		l.Push(l.GetGlobal("builder"))
		l.Push(lua.LString("app:worker"))
		l.Push(lua.LString("app:host"))
		require.Equal(t, -1, spawn(l))
		y := l.Get(-1).(*SpawnYield)
		t.Cleanup(y.Release)
		launches = append(launches, y)
	}
	for _, y := range launches {
		msgs := y.Start.Messages
		require.Len(t, msgs, 1)
		require.NotNil(t, msgs[0])
		require.Equal(t, "work", msgs[0].Topic)
		require.Len(t, msgs[0].Payloads, 1)
		require.NotNil(t, msgs[0].Payloads[0])
		require.Equal(t, lua.LString("data"), msgs[0].Payloads[0].Data())
		msgs[0].Payloads[0] = nil
		relay.ReleasePackage(relay.NewMessagePackage(pid.PID{}, pid.PID{}, msgs...))
	}
}
