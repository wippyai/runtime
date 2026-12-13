// SPDX-License-Identifier: MPL-2.0

package engine

import (
	"testing"

	"github.com/stretchr/testify/require"
	lua "github.com/wippyai/go-lua"
	typeio "github.com/wippyai/go-lua/types/io"
	"github.com/wippyai/go-lua/types/typ"
	ctxapi "github.com/wippyai/runtime/api/context"
)

func TestListenerValidatorsKeepDistinctConstraints(t *testing.T) {
	state := lua.NewState()
	defer state.Close()
	bound := func(minimum float64) *lua.LType {
		return lua.NewLType(typ.NewAnnotated(typ.Number, []typ.Annotation{{Name: "min", Arg: minimum}}))
	}
	low, high := bound(1), bound(10)
	require.True(t, low.Validate(state, lua.LNumber(5)))
	require.False(t, high.Validate(state, lua.LNumber(5)))
	subs := newTestSubscribeCtx()
	first, _, err := subs.addWithContract("count", 1, &listenerContract{declared: true, expected: low})
	require.NoError(t, err)
	_, _, err = subs.addWithContract("count", 1, &listenerContract{declared: true, expected: high})
	require.Error(t, err)
	again, _, err := subs.addWithContract("count", 1, &listenerContract{declared: true, expected: low})
	require.NoError(t, err)
	require.Same(t, first, again)
}

func TestHostSubscribeCanRetrieveLuaListenerChannel(t *testing.T) {
	proc := &Process{subs: newTestSubscribeCtx()}
	sub, _, err := proc.subs.addWithContract("count", 1, &listenerContract{declared: true, message: true})
	require.NoError(t, err)
	ch, err := proc.Subscribe("count", 8)
	require.NoError(t, err)
	require.Same(t, sub.channel, ch)
}

func TestYieldedHostSubscribeCanRetrieveLuaListenerChannel(t *testing.T) {
	proc := mustNewProcess(t, WithScript(`
        local first = assert(declare_channel())
        local again, err = process.subscribe("count", 8)
        assert(again == first, tostring(err))
    `, "host_subscribe.lua"), WithModuleBinder(bindProcessModule), WithModuleBinder(func(l *lua.LState) error {
		l.SetGlobal("declare_channel", l.NewFunction(func(l *lua.LState) int {
			req := &SubscribeRequest{Topic: "count"}
			req.SetListenerContract(nil, true)
			l.Push(req)
			return -1
		}))
		return nil
	}))
	ctx, fc := ctxapi.OpenFrameContext(t.Context())
	defer ctxapi.ReleaseFrameContext(fc)
	require.NoError(t, proc.Init(ctx, "", nil))
	defer proc.Close()
	require.NoError(t, runUntilDone(t, proc, 10))
}

func TestListenerValidatorsKeepModuleBindings(t *testing.T) {
	state := lua.NewState()
	defer state.Close()
	load := func(fieldType typ.Type) *lua.LType {
		t.Helper()
		moduleState := lua.NewState()
		t.Cleanup(moduleState.Close)
		manifest := typeio.NewManifest("listener")
		manifest.DefineType("Field", fieldType)
		manifest.DefineType("Record", typ.NewRecord().Field("value", typ.NewRef("", "Field")).Build())
		data, err := typeio.EncodeManifest(manifest)
		require.NoError(t, err)
		proto, err := lua.CompileString("return Record", "listener")
		require.NoError(t, err)
		proto.SetTypeInfo(data)
		moduleState.Push(moduleState.LoadProto(proto))
		require.NoError(t, moduleState.PCall(0, 1, nil))
		result := moduleState.Get(-1).(*lua.LType)
		moduleState.Pop(1)
		return result
	}
	numeric, text := load(typ.Integer), load(typ.String)
	equivalent := load(typ.Integer)
	data := state.NewTable()
	data.RawSetString("value", lua.LInteger(5))
	require.True(t, numeric.Validate(state, data))
	require.False(t, text.Validate(state, data))
	subs := newTestSubscribeCtx()
	_, _, err := subs.addWithContract("values", 1, &listenerContract{declared: true, expected: numeric})
	require.NoError(t, err)
	reused, created, err := subs.addWithContract("values", 1, &listenerContract{declared: true, expected: equivalent})
	require.NoError(t, err)
	require.False(t, created)
	require.Same(t, numeric, reused.contract.expected)
	_, _, err = subs.addWithContract("values", 1, &listenerContract{declared: true, expected: text})
	require.Error(t, err)
}
