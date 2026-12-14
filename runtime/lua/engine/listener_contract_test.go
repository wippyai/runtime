// SPDX-License-Identifier: MPL-2.0

package engine

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	lua "github.com/wippyai/go-lua"
	typeio "github.com/wippyai/go-lua/types/io"
	"github.com/wippyai/go-lua/types/typ"
	ctxapi "github.com/wippyai/runtime/api/context"
	"github.com/wippyai/runtime/api/payload"
	"github.com/wippyai/runtime/api/pid"
	subscriptionreq "github.com/wippyai/runtime/runtime/lua/internal/subscription"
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
	first, _, err := subs.register("count", 1, nil, &listenerContract{declared: true, expected: low})
	require.NoError(t, err)
	_, _, err = subs.register("count", 1, nil, &listenerContract{declared: true, expected: high})
	require.Error(t, err)
	again, _, err := subs.register("count", 1, nil, &listenerContract{declared: true, expected: low})
	require.NoError(t, err)
	require.Same(t, first, again)
}

func TestHostSubscribeCanRetrieveLuaListenerChannel(t *testing.T) {
	proc := &Process{subs: newTestSubscribeCtx()}
	sub, _, err := proc.subs.register("count", 1, nil, &listenerContract{declared: true, message: true})
	require.NoError(t, err)
	ch, err := proc.Subscribe("count", 8)
	require.NoError(t, err)
	require.Same(t, sub.channel, ch)
}

func TestYieldedHostSubscribeCanRetrieveLuaListenerChannel(t *testing.T) {
	var proc *Process
	proc = mustNewProcess(t, WithScript(`
        local first = assert(declare_channel())
        local again, err = process.subscribe("count", 8)
        assert(again == first, tostring(err))
        assert(attach(first, false) == first)
        local replaced, conflict = attach(first, true)
        assert(replaced == nil and conflict ~= nil, "native handler replaced listener")
        assert(attach(first, false) == first)
        verify_listener()
    `, "host_subscribe.lua"), WithModuleBinder(bindProcessModule), WithModuleBinder(func(l *lua.LState) error {
		l.SetGlobal("declare_channel", l.NewFunction(func(l *lua.LState) int {
			handler := TopicHandler(func(context.Context, *lua.LState, pid.PID, string, []payload.Payload) lua.LValue {
				return lua.LString("original")
			})
			req := &SubscribeRequest{Topic: "count", BufSize: 1, Handler: handler}
			binding := &subscriptionreq.Listener[*SubscribeRequest, TopicHandler]{Request: req, Message: true, Handler: handler}
			// Mutating the host hook must not replace the declared handler.
			req.Handler = stringHandler
			return binding.Yield(l)
		}))
		l.SetGlobal("attach", l.NewFunction(func(l *lua.LState) int {
			req := &SubscribeRequest{Topic: "count", ExistingChannel: checkChannel(l, 1)}
			if l.CheckBool(2) {
				req.Handler = stringHandler
				req.RetainOnUpgrade = true
			}
			l.Push(req)
			return -1
		}))
		l.SetGlobal("verify_listener", l.NewFunction(func(l *lua.LState) int {
			sub, ok := proc.subs.get("count")
			require.True(t, ok)
			require.False(t, sub.retainOnUpgrade)
			handler, ok := proc.GetTopicHandler("count")
			require.True(t, ok)
			require.Equal(t, lua.LString("original"), handler(t.Context(), l, pid.PID{}, "count", nil))
			return 0
		}))
		return nil
	}))
	ctx, fc := ctxapi.OpenFrameContext(t.Context())
	defer ctxapi.ReleaseFrameContext(fc)
	require.NoError(t, proc.Init(ctx, "", nil))
	defer proc.Close()
	require.NoError(t, runUntilDone(t, proc, 20))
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
	_, _, err := subs.register("values", 1, nil, &listenerContract{declared: true, expected: numeric})
	require.NoError(t, err)
	reused, created, err := subs.register("values", 1, nil, &listenerContract{declared: true, expected: equivalent})
	require.NoError(t, err)
	require.False(t, created)
	require.Same(t, numeric, reused.contract.expected)
	_, _, err = subs.register("values", 1, nil, &listenerContract{declared: true, expected: text})
	require.Error(t, err)
}

func TestSubscribeExistingRequiresChannel(t *testing.T) {
	p := &Process{subs: newTestSubscribeCtx()}
	require.Error(t, p.SubscribeExisting("missing", nil))
	_, exists := p.subs.get("missing")
	require.False(t, exists)
}

func TestListenerChannelCannotBeReboundToAnotherTopic(t *testing.T) {
	p := &Process{subs: newTestSubscribeCtx()}
	sub, _, err := p.subs.register("count", 1, nil, &listenerContract{declared: true})
	require.NoError(t, err)
	alias := *sub.channel
	for _, ch := range []*Channel{sub.channel, &alias} {
		require.Error(t, p.SubscribeExisting("other", ch))
		_, exists := p.subs.get("other")
		require.False(t, exists)
	}
	require.NoError(t, p.SubscribeExisting("count", sub.channel))
	topic, err := p.subs.removeAndReturnTopic(sub.channel)
	require.NoError(t, err)
	require.Equal(t, "count", topic)
}

func TestNativeSubscribeRequestLayoutAndBindingIdentity(t *testing.T) {
	req := &SubscribeRequest{nil, nil, "count", 1, true, false}
	other := *req
	binding := &subscriptionreq.Listener[*SubscribeRequest, TopicHandler]{Request: &other, Message: true}
	_, contract := req.delivery([]lua.LValue{binding, req})
	require.False(t, contract.declared)
}
