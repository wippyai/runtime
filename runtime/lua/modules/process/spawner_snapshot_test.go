// SPDX-License-Identifier: MPL-2.0

package process

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	lua "github.com/wippyai/go-lua"
	"github.com/wippyai/runtime/api/payload"
	"github.com/wippyai/runtime/api/pid"
	"github.com/wippyai/runtime/api/relay"
	luaconv "github.com/wippyai/runtime/runtime/lua/engine/payload"
	clock "github.com/wippyai/runtime/runtime/lua/modules/time"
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
   base = process.with_context({})
   builder = base:with_message("work", item)
   item.nested.label="changed"
 `))
	push := func(builder string) {
		l.SetTop(0)
		l.Push(l.GetGlobal(builder))
		l.Push(lua.LString("app:worker"))
		l.Push(lua.LString("app:host"))
		l.Push(l.GetGlobal("item"))
	}
	nested := func(v any) *lua.LTable { return v.(*lua.LTable).RawGetString("nested").(*lua.LTable) }
	push("base")
	require.Equal(t, -1, spawnerExec(l))
	ex := l.Get(-1).(*ExecYield)
	defer ex.Release()
	require.NotSame(t, nested(l.GetGlobal("item")), nested(ex.Input[0].Data()))
	source := nested(l.GetGlobal("item"))
	for _, label := range []lua.LString{"changed", "next launch"} {
		source.RawSetString("label", label)
		push("builder")
		require.Equal(t, -1, spawnerSpawn(l))
		y := l.Get(-1).(*SpawnYield)
		defer y.Release()
		require.NotSame(t, nested(l.GetGlobal("item")), nested(y.Start.Input[0].Data()))
		record := nested(y.Start.Messages[0].Payloads[0].Data())
		require.Equal(t, label, record.RawGetString("label"))
		record.RawSetString("label", lua.LString("consumed"))
		require.Equal(t, label, source.RawGetString("label"))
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

func TestSpawnerPreservesAliasedArguments(t *testing.T) {
	l, _ := newLuaWithPID(t)
	require.NoError(t, l.DoString(`
		child = {}
		child.self = child
		record = {child = child}
		builder = process.with_context({}):with_message("job", record, child)
	`))
	prepare := func() {
		l.SetTop(0)
		l.Push(l.GetGlobal("builder"))
		l.Push(lua.LString("app:worker"))
		l.Push(lua.LString("app:host"))
		l.Push(l.GetGlobal("record"))
		l.Push(l.GetGlobal("child"))
	}
	check := func(t *testing.T, values payload.Payloads) {
		t.Helper()
		require.Len(t, values, 2)
		root := values[0].Data().(*lua.LTable)
		child := values[1].Data().(*lua.LTable)
		require.Same(t, child, root.RawGetString("child"))
		require.Same(t, child, child.RawGetString("self"))
		require.NotSame(t, l.GetGlobal("child"), child)
	}
	prepare()
	require.Equal(t, -1, spawnerSpawn(l))
	spawn := l.Get(-1).(*SpawnYield)
	defer spawn.Release()
	defer relay.ReleaseMessage(spawn.Start.Messages[0])
	t.Run("spawn", func(t *testing.T) { check(t, spawn.Start.Input) })
	t.Run("message", func(t *testing.T) { check(t, spawn.Start.Messages[0].Payloads) })
	require.NoError(t, l.DoString("builder = process.with_context({})"))
	prepare()
	require.Equal(t, -1, spawnerExec(l))
	exec := l.Get(-1).(*ExecYield)
	defer exec.Release()
	t.Run("exec", func(t *testing.T) { check(t, exec.Input) })
}

func TestSpawnerSnapshotsTimeValues(t *testing.T) {
	l, _ := newLuaWithPID(t)
	mod, _ := clock.Module.Build()
	l.SetGlobal("time", mod)
	require.NoError(t, l.DoString(`
		local stamp = time.unix(123, 456)
		local duration = assert(time.parse_duration("2s"))
		local zone = time.fixed_zone("TEST", 3600)
		box = {stamp=stamp, duration=duration, zone=zone, [stamp]=duration}
		builder = process.with_context({}):with_message("at", box, stamp)
	`))
	l.SetTop(0)
	l.Push(l.GetGlobal("builder"))
	l.Push(lua.LString("app:worker"))
	l.Push(lua.LString("app:host"))
	l.Push(l.GetGlobal("box"))
	box := l.GetGlobal("box").(*lua.LTable)
	original := box.RawGetString("stamp")
	custom := l.NewUserData()
	custom.Value = original.(*lua.LUserData).Value
	meta := l.NewTable()
	meta.RawSetString("owner", custom)
	meta.RawSetString("box", box)
	meta.Immutable = true
	custom.Metatable = meta
	box.RawSetString("custom", custom)
	l.Push(original)
	require.Equal(t, -1, spawnerSpawn(l))
	command := l.Get(-1).(*SpawnYield)
	defer command.Release()
	defer relay.ReleaseMessage(command.Start.Messages[0])
	for _, values := range []payload.Payloads{command.Start.Input, command.Start.Messages[0].Payloads} {
		stamp, ok := values[1].Data().(*lua.LUserData)
		require.True(t, ok, "timestamp arrived as %T", values[1].Data())
		require.NotSame(t, original, stamp)
		require.NotSame(t, original.(*lua.LUserData).Value, stamp.Value)
		delivered := values[0].Data().(*lua.LTable)
		copied := delivered.RawGetString("custom").(*lua.LUserData)
		copiedMeta := copied.Metatable.(*lua.LTable)
		require.NotSame(t, meta, copiedMeta)
		require.Same(t, copied, copiedMeta.RawGetString("owner"))
		require.Same(t, delivered, copiedMeta.RawGetString("box"))
		l.SetGlobal("delivered", delivered)
		l.SetGlobal("stamp", stamp)
		require.NoError(t, l.DoString(`
			assert(rawequal(delivered.stamp, stamp))
			assert(rawequal(delivered[stamp], delivered.duration))
			assert(stamp:unix() == 123)
			assert(delivered.duration:seconds() == 2)
			assert(delivered.zone:string() == "TEST")
		`))
	}
	require.Equal(t, lua.LNil, luaconv.ExportPayload(original).Data())
}

func TestSpawnerKeepsWrappedErrorKeyIdentity(t *testing.T) {
	l, _ := newLuaWithPID(t)
	key := l.NewUserData()
	key.Value = errors.New("upstream failure")
	l.SetGlobal("cause", key)
	require.NoError(t, l.DoString(`
        entries = {[cause] = "kept"}
        assert(next(entries) == cause)
        builder = process.with_context({}):with_message("errors", entries, cause)
    `))
	l.SetTop(0)
	l.Push(l.GetGlobal("builder"))
	l.Push(lua.LString("app:worker"))
	l.Push(lua.LString("app:host"))
	require.Equal(t, -1, spawnerSpawn(l))
	y := l.Get(-1).(*SpawnYield)
	defer y.Release()
	msg := y.Start.Messages[0]
	defer relay.ReleaseMessage(msg)
	entries := msg.Payloads[0].Data().(*lua.LTable)
	cause := msg.Payloads[1].Data().(*lua.Error)
	require.Equal(t, lua.LString("kept"), entries.RawGetH(cause))
	k, v := entries.Next(lua.LNil)
	require.Same(t, cause, k)
	require.Equal(t, lua.LString("kept"), v)
}

func TestSpawnerRejectsUntransferableTableKeys(t *testing.T) {
	l, _ := newLuaWithPID(t)
	timer := l.NewUserData()
	timer.Value = &clock.Timer{}
	l.SetGlobal("timer", timer)
	require.NoError(t, l.DoString(`
        local nested = {entries = {[timer] = "must not disappear"}}
        local plain = process.with_context({})
        local with_messages = plain:with_message("first", 1):with_message("second", nested)
        local function rejects(f)
            local ok, err = pcall(f)
            assert(not ok and tostring(err):find("table key", 1, true), tostring(err))
        end
        rejects(function() return plain:spawn("app:worker", "app:host", nested) end)
        rejects(function() return plain:exec("app:worker", "app:host", nested) end)
        rejects(function() return with_messages:spawn("app:worker", "app:host") end)
        assert(nested.entries[timer] == "must not disappear")
    `))
}

func TestSpawnerRejectsUntransferableValues(t *testing.T) {
	l, _ := newLuaWithPID(t)
	handle := l.NewUserData()
	handle.Value = &clock.Timer{}
	l.SetGlobal("timer", handle)
	require.NoError(t, l.DoString(`
        local plain = process.with_context({})
        local worker, host = "app:worker", "app:host"
        local function rejects(f, expected)
            local ok, err = pcall(f)
            assert(not ok and tostring(err):find(expected, 1, true), tostring(err))
        end
        rejects(function() return plain:exec(worker, host, nil, timer) end, "argument 2 contains userdata")
        local nested = {records = {{value = timer}}}
        rejects(function() return plain:spawn(worker, host, nested) end, "argument 1 contains userdata")
        local staged = plain:with_message("first", nil, false):with_message("second", nested)
        rejects(function() return staged:spawn(worker, host) end, 'startup message 2 ("second"): argument 1 contains userdata')
        assert(nested.records[1].value == timer)
    `))
	require.Equal(t, lua.LNil, luaconv.ExportPayload(handle).Data())
}

func TestSpawnerRejectsExecutableAndThreadState(t *testing.T) {
	for _, tc := range []struct{ name, expr, problem string }{
		{"closure", "bump", "function"},
		{"native", "math.abs", "function"},
		{"thread", "coroutine.create(bump)", "thread"},
		{"table", "{child = {bump}}", "function"},
		{"key", "{[bump] = 1}", "table key"},
		{"metatable", "setmetatable({}, {__index = bump})", "function"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l, _ := newLuaWithPID(t)
			require.NoError(t, l.DoString(`
				local state = {count = 0}
				local function bump() state.count = state.count + 1 end
				local input = `+tc.expr+`
				local builder = process.with_context({})
				local function rejects(fn, where)
					local ok, err = pcall(fn)
					assert(not ok and tostring(err):find(where, 1, true), tostring(err))
					assert(tostring(err):find("`+tc.problem+`", 1, true), tostring(err))
				end
				local worker, host = "app:worker", "app:host"
				rejects(function() builder:exec(worker, host, state, input) end, "argument 2")
				rejects(function() builder:spawn(worker, host, input) end, "argument 1")
				local queued = builder:with_message("first", state):with_message("next", input)
				rejects(function() queued:spawn(worker, host) end, 'startup message 2 ("next")')
				assert(state.count == 0)
			`))
		})
	}
}
