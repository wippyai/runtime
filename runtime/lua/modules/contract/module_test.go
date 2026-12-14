// SPDX-License-Identifier: MPL-2.0

package contract

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	lua "github.com/wippyai/go-lua"
	"github.com/wippyai/runtime/api/attrs"
	ctxapi "github.com/wippyai/runtime/api/context"
	"github.com/wippyai/runtime/api/contract"
	"github.com/wippyai/runtime/api/payload"
	"github.com/wippyai/runtime/api/registry"
	"github.com/wippyai/runtime/api/runtime"
	secapi "github.com/wippyai/runtime/api/security"
	"github.com/wippyai/runtime/runtime/lua/engine"
	"github.com/wippyai/runtime/runtime/lua/engine/value"
	"github.com/wippyai/runtime/runtime/lua/modules/future"
)

type mockInstanceForTest struct {
	id        registry.ID
	contracts []contract.Contract
}

func (m *mockInstanceForTest) ID() registry.ID                 { return m.id }
func (m *mockInstanceForTest) Implements() []contract.Contract { return m.contracts }
func (m *mockInstanceForTest) Call(_ context.Context, _ string, _ payload.Payloads, _ runtime.Options) (*runtime.Result, error) {
	return nil, nil
}

type mockSecurityScopeForContractTest struct {
	id registry.ID
}

func (m *mockSecurityScopeForContractTest) With(secapi.Policy) secapi.Scope {
	return m
}

func (m *mockSecurityScopeForContractTest) Without(registry.ID) secapi.Scope {
	return m
}

func (m *mockSecurityScopeForContractTest) Evaluate(secapi.Actor, string, string, attrs.Bag) secapi.Result {
	return secapi.Allow
}

func (m *mockSecurityScopeForContractTest) Contains(policyID registry.ID) bool {
	return policyID == m.id
}

func (m *mockSecurityScopeForContractTest) Policies() []secapi.Policy {
	return nil
}

func TestModule_Info(t *testing.T) {
	info := Module.Info()
	assert.Equal(t, "contract", info.Name)
	assert.Contains(t, info.Class, "workflow")
	assert.Contains(t, info.Class, "nondeterministic")
}

func TestModule_Build(t *testing.T) {
	tbl, yields := Module.Build()
	require.NotNil(t, tbl)
	require.NotEmpty(t, yields)

	assert.Equal(t, 4, len(yields))
	assert.Equal(t, contract.Open, yields[0].CmdID)
	assert.Equal(t, contract.Call, yields[1].CmdID)
	assert.Equal(t, contract.AsyncCall, yields[2].CmdID)
	assert.Equal(t, contract.AsyncCancel, yields[3].CmdID)
}

func TestOpenYield_Pool(t *testing.T) {
	y := AcquireOpenYield()
	require.NotNil(t, y)

	y.BindingID = registry.ParseID("test/binding")
	y.Scope = attrs.NewBagFrom(map[string]any{"key": "value"})
	y.options = attrs.Bag{"retry": map[string]any{"max_attempts": 3}}
	y.hasOptions = true

	ReleaseOpenYield(y)

	y2 := AcquireOpenYield()
	assert.Equal(t, registry.ID{}, y2.BindingID)
	assert.Nil(t, y2.Scope)
	assert.Nil(t, y2.options)
	assert.False(t, y2.hasOptions)
	ReleaseOpenYield(y2)
}

func TestOpenYield_ToCommand(t *testing.T) {
	y := AcquireOpenYield()
	defer ReleaseOpenYield(y)

	y.BindingID = registry.NewID("ns", "binding")
	y.Scope = attrs.NewBagFrom(map[string]any{"foo": "bar"})

	cmd := y.ToCommand()
	openCmd, ok := cmd.(*contract.OpenCmd)
	require.True(t, ok)
	assert.Equal(t, "ns", openCmd.BindingID.NS)
	assert.Equal(t, "binding", openCmd.BindingID.Name)
	assert.Equal(t, "bar", openCmd.Scope["foo"])
}

func TestApplyOpenSecurityContext_InheritsAmbientSecurity(t *testing.T) {
	ctx := ctxapi.NewRootContext()
	ctx, fc := ctxapi.OpenFrameContext(ctx)
	defer ctxapi.ReleaseFrameContext(fc)

	actor := secapi.Actor{ID: "caller"}
	scope := &mockSecurityScopeForContractTest{id: registry.NewID("test", "ambient")}
	require.NoError(t, secapi.SetActor(ctx, actor))
	require.NoError(t, secapi.SetScope(ctx, scope))

	y := AcquireOpenYield()
	defer ReleaseOpenYield(y)

	applyOpenSecurityContext(ctx, y, secapi.Actor{}, false, nil, false)

	require.True(t, y.HasActor)
	assert.Equal(t, actor, y.Actor)
	require.True(t, y.HasScope)
	assert.Same(t, scope, y.SecurityScope)
}

func TestApplyOpenSecurityContext_ExplicitSecurityOverridesAmbient(t *testing.T) {
	ctx := ctxapi.NewRootContext()
	ctx, fc := ctxapi.OpenFrameContext(ctx)
	defer ctxapi.ReleaseFrameContext(fc)

	ambientActor := secapi.Actor{ID: "ambient"}
	ambientScope := &mockSecurityScopeForContractTest{id: registry.NewID("test", "ambient")}
	require.NoError(t, secapi.SetActor(ctx, ambientActor))
	require.NoError(t, secapi.SetScope(ctx, ambientScope))

	explicitActor := secapi.Actor{ID: "explicit"}
	explicitScope := &mockSecurityScopeForContractTest{id: registry.NewID("test", "explicit")}
	y := AcquireOpenYield()
	defer ReleaseOpenYield(y)

	applyOpenSecurityContext(ctx, y, explicitActor, true, explicitScope, true)

	require.True(t, y.HasActor)
	assert.Equal(t, explicitActor, y.Actor)
	require.True(t, y.HasScope)
	assert.Same(t, explicitScope, y.SecurityScope)
}

func TestOpenYield_CmdID(t *testing.T) {
	y := AcquireOpenYield()
	defer ReleaseOpenYield(y)
	assert.Equal(t, contract.Open, y.CmdID())
}

func TestCallYield_Pool(t *testing.T) {
	y := AcquireCallYield()
	require.NotNil(t, y)

	y.Method = "test_method"
	y.Args = payload.Payloads{payload.NewPayload("arg1", payload.JSON)}

	ReleaseCallYield(y)

	y2 := AcquireCallYield()
	assert.Empty(t, y2.Method)
	assert.Nil(t, y2.Args)
	ReleaseCallYield(y2)
}

func TestCallYield_ToCommand(t *testing.T) {
	y := AcquireCallYield()
	defer ReleaseCallYield(y)

	y.Method = "get_data"
	y.Args = payload.Payloads{payload.NewPayload(42, payload.JSON)}

	cmd := y.ToCommand()
	callCmd, ok := cmd.(*contract.CallCmd)
	require.True(t, ok)
	assert.Equal(t, "get_data", callCmd.Method)
	assert.Len(t, callCmd.Args, 1)
}

func TestCallYield_CmdID(t *testing.T) {
	y := AcquireCallYield()
	defer ReleaseCallYield(y)
	assert.Equal(t, contract.Call, y.CmdID())
}

func TestAsyncCallYield_Pool(t *testing.T) {
	y := AcquireAsyncCallYield()
	require.NotNil(t, y)

	y.Method = "async_method"
	y.Args = payload.Payloads{payload.NewPayload("data", payload.JSON)}
	y.Topic = "@future:test"

	ReleaseAsyncCallYield(y)

	y2 := AcquireAsyncCallYield()
	assert.Empty(t, y2.Method)
	assert.Nil(t, y2.Args)
	assert.Empty(t, y2.Topic)
	assert.Nil(t, y2.Future)
	ReleaseAsyncCallYield(y2)
}

func TestAsyncCallYield_ToCommand(t *testing.T) {
	y := AcquireAsyncCallYield()
	defer ReleaseAsyncCallYield(y)

	y.Method = "fetch"
	y.Topic = "@future:abc123"

	cmd := y.ToCommand()
	asyncCmd, ok := cmd.(*contract.AsyncCallCmd)
	require.True(t, ok)
	assert.Equal(t, "fetch", asyncCmd.Method)
	assert.Equal(t, "@future:abc123", asyncCmd.Topic)
}

func TestAsyncCallYield_CmdID(t *testing.T) {
	y := AcquireAsyncCallYield()
	defer ReleaseAsyncCallYield(y)
	assert.Equal(t, contract.AsyncCall, y.CmdID())
}

func TestAsyncCancelYield_Pool(t *testing.T) {
	y := AcquireAsyncCancelYield()
	require.NotNil(t, y)

	y.Topic = "@future:cancel-test"

	ReleaseAsyncCancelYield(y)

	y2 := AcquireAsyncCancelYield()
	assert.Empty(t, y2.Topic)
	ReleaseAsyncCancelYield(y2)
}

func TestAsyncCancelYield_CmdID(t *testing.T) {
	y := AcquireAsyncCancelYield()
	defer ReleaseAsyncCancelYield(y)
	assert.Equal(t, contract.AsyncCancel, y.CmdID())
}

func TestYield_StringAndType(t *testing.T) {
	tests := []struct {
		name       string
		yield      lua.LValue
		wantString string
	}{
		{"OpenYield", AcquireOpenYield(), "<contract_open_yield>"},
		{"CallYield", AcquireCallYield(), "<contract_call_yield>"},
		{"AsyncCallYield", AcquireAsyncCallYield(), "<contract_async_call_yield>"},
		{"AsyncCancelYield", AcquireAsyncCancelYield(), "<contract_async_cancel_yield>"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.wantString, tt.yield.String())
			assert.Equal(t, lua.LTUserData, tt.yield.Type())
		})
	}
}

func TestOpenYield_HandleResult(t *testing.T) {
	l := lua.NewState()
	defer l.Close()

	y := AcquireOpenYield()
	defer ReleaseOpenYield(y)

	// Test with error
	results := y.HandleResult(l, nil, assert.AnError)
	require.Len(t, results, 2)
	assert.Equal(t, lua.LNil, results[0])
	assert.NotEqual(t, lua.LNil, results[1])

	// Test with nil data
	results = y.HandleResult(l, nil, nil)
	require.Len(t, results, 2)
	assert.Equal(t, lua.LNil, results[0])
	assert.NotEqual(t, lua.LNil, results[1])

	// Test with wrong type
	results = y.HandleResult(l, "wrong type", nil)
	require.Len(t, results, 2)
	assert.Equal(t, lua.LNil, results[0])
	assert.NotEqual(t, lua.LNil, results[1])

	// A successful dispatcher response must still carry an instance. This
	// protects the Lua boundary from wrapping a nil instance and letting
	// contract.is or instance method dispatch dereference it later.
	results = y.HandleResult(l, contract.OpenResult{}, nil)
	require.Len(t, results, 2)
	assert.Equal(t, lua.LNil, results[0])
	assert.Contains(t, results[1].String(), "contract instance is nil")

	// An interface containing a typed nil pointer is not itself equal to nil;
	// the boundary must reject that shape as well and preserve its error class.
	var typedNil *mockInstanceForTest
	results = y.HandleResult(l, contract.OpenResult{Instance: typedNil}, nil)
	require.Len(t, results, 2)
	assert.Equal(t, lua.LNil, results[0])
	luaErr, ok := lua.AsError(results[1])
	require.True(t, ok)
	assert.Equal(t, lua.Internal, luaErr.Kind())
	assert.Equal(t, lua.TernaryFalse, luaErr.Retryable())
}

func TestIsContract_NilInstanceValuesReturnFalse(t *testing.T) {
	l := lua.NewState()
	defer l.Close()

	assertFalse := func(t *testing.T, value any) {
		t.Helper()
		l.SetTop(0)
		ud := l.NewUserData()
		ud.Value = value
		l.Push(ud)
		l.Push(lua.LString("test:contract"))
		require.Equal(t, 1, isContract(l))
		assert.Equal(t, lua.LFalse, l.Get(-1))
	}

	assertFalse(t, (*InstanceWrapper)(nil))
	assertFalse(t, &InstanceWrapper{})

	var typedNil *mockInstanceForTest
	assertFalse(t, &InstanceWrapper{instance: typedNil})
}

func TestOpenYield_HandleResult_WithOptions(t *testing.T) {
	l := lua.NewState()
	defer l.Close()

	y := AcquireOpenYield()
	defer ReleaseOpenYield(y)

	y.options = attrs.Bag{"retry": map[string]any{"max_attempts": 3}}
	y.hasOptions = true

	mockInst := &mockInstanceForTest{id: registry.NewID("test", "binding")}
	results := y.HandleResult(l, contract.OpenResult{Instance: mockInst}, nil)
	require.Len(t, results, 2)
	assert.Equal(t, lua.LNil, results[1])

	ud, ok := results[0].(*lua.LUserData)
	require.True(t, ok)
	wrapper, ok := ud.Value.(*InstanceWrapper)
	require.True(t, ok)
	assert.True(t, wrapper.hasOptions)
	retryVal, exists := wrapper.options["retry"]
	require.True(t, exists)
	retryMap := retryVal.(map[string]any)
	assert.Equal(t, 3, retryMap["max_attempts"])
}

func TestCallYield_HandleResult(t *testing.T) {
	l := lua.NewState()
	defer l.Close()

	y := AcquireCallYield()
	defer ReleaseCallYield(y)

	// Test with error
	results := y.HandleResult(l, nil, assert.AnError)
	require.Len(t, results, 2)
	assert.Equal(t, lua.LNil, results[0])
	assert.NotEqual(t, lua.LNil, results[1])

	// Test with successful result
	results = y.HandleResult(l, contract.CallResult{Value: "hello"}, nil)
	require.Len(t, results, 2)
	assert.Equal(t, lua.LTString, results[0].Type())
	assert.Equal(t, lua.LNil, results[1])

	// Test with result error
	results = y.HandleResult(l, contract.CallResult{Error: assert.AnError}, nil)
	require.Len(t, results, 2)
	assert.Equal(t, lua.LNil, results[0])
	assert.NotEqual(t, lua.LNil, results[1])

	// Test various data types
	testCases := []struct {
		value    any
		name     string
		expected lua.LValueType
	}{
		{true, "bool", lua.LTBool},
		{42, "int", lua.LTInteger},
		{3.14, "float64", lua.LTNumber},
		{"test", "string", lua.LTString},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			y := AcquireCallYield()
			defer ReleaseCallYield(y)
			results := y.HandleResult(l, contract.CallResult{Value: tc.value}, nil)
			require.Len(t, results, 2)
			assert.Equal(t, tc.expected, results[0].Type())
			assert.Equal(t, lua.LNil, results[1])
		})
	}
}

func TestAsyncCancelYield_HandleResult(t *testing.T) {
	l := lua.NewState()
	defer l.Close()

	y := AcquireAsyncCancelYield()
	defer ReleaseAsyncCancelYield(y)

	// Test with error
	results := y.HandleResult(l, nil, assert.AnError)
	require.Len(t, results, 2)
	assert.Equal(t, lua.LNil, results[0])
	assert.NotEqual(t, lua.LNil, results[1])

	// Test success
	results = y.HandleResult(l, nil, nil)
	require.Len(t, results, 2)
	assert.Equal(t, lua.LTrue, results[0])
	assert.Equal(t, lua.LNil, results[1])
}

func TestFutureCancelImplMarksFutureCanceled(t *testing.T) {
	l := lua.NewState()
	defer l.Close()

	f := newFuture("@future:test", engine.NewChannel(1))
	ud := l.NewUserData()
	ud.Value = f
	l.Push(ud)

	require.Equal(t, -1, future.Methods["cancel"](l))
	require.True(t, f.IsCanceled())
	yield, ok := l.Get(-1).(*AsyncCancelYield)
	require.True(t, ok)
	require.Equal(t, "@future:test", yield.Topic)
	ReleaseAsyncCancelYield(yield)
}

func TestPoolConcurrency(_ *testing.T) {
	const goroutines = 50
	const iterations = 100

	done := make(chan struct{})

	// Test all yield pools concurrently
	for i := 0; i < goroutines; i++ {
		go func() {
			for j := 0; j < iterations; j++ {
				y1 := AcquireOpenYield()
				y1.BindingID = registry.ParseID("test/binding")
				ReleaseOpenYield(y1)

				y2 := AcquireCallYield()
				y2.Method = "test"
				ReleaseCallYield(y2)

				y3 := AcquireAsyncCallYield()
				y3.Topic = "@future:test"
				ReleaseAsyncCallYield(y3)

				y4 := AcquireAsyncCancelYield()
				y4.Topic = "@future:cancel"
				ReleaseAsyncCancelYield(y4)
			}
			done <- struct{}{}
		}()
	}

	for i := 0; i < goroutines; i++ {
		<-done
	}
}

func TestSchemaDefinitionPreservesNull(t *testing.T) {
	const document = `{"const":null,"enum":[null,"next"]}`
	quoted, err := json.Marshal(document)
	require.NoError(t, err)
	for _, input := range []any{json.RawMessage(document), json.RawMessage(quoted), document,
		map[string]any{"const": nil, "enum": []any{nil, "next"}}} {
		v, err := schemaDefinitionValue(nil, contract.SchemaDefinition{Format: "application/schema+json", Definition: input})
		require.NoError(t, err)
		def := v.(*lua.LTable)
		require.Same(t, value.JSONNull, def.RawGetString("const"))
		enum := def.RawGetString("enum").(*lua.LTable)
		require.Same(t, value.JSONNull, enum.RawGetInt(1))
		require.Equal(t, lua.LString("next"), enum.RawGetInt(2))
	}
}

type defaultBindingRegistry struct{ contract.Registry }

func (defaultBindingRegistry) GetDefaultBinding(context.Context, registry.ID) (registry.ID, error) {
	return registry.ParseID("app:primary"), nil
}

type scopeDefinition struct{ contract.Contract }

func (scopeDefinition) ID() registry.ID { return registry.ParseID("app:service") }

func TestContractOpenExplicitScope(t *testing.T) {
	for _, binding := range []lua.LValue{lua.LNil, lua.LString("app:primary?region=query&source=query")} {
		t.Run(binding.String(), func(t *testing.T) {
			l := lua.NewState()
			defer l.Close()
			ctx, fc := ctxapi.OpenFrameContext(ctxapi.NewRootContext())
			defer ctxapi.ReleaseFrameContext(fc)
			require.NoError(t, secapi.SetActor(ctx, secapi.Actor{ID: "caller"}))
			require.NoError(t, secapi.SetScope(ctx, &mockSecurityScopeForContractTest{}))
			l.SetContext(ctx)
			values := ctxapi.NewValues()
			values.Set("region", "context")
			values.Set("source", "context")
			ud := l.NewUserData()
			ud.Value = &Wrapper{definition: scopeDefinition{}, registry: defaultBindingRegistry{}, values: values}
			l.Push(ud)
			l.Push(binding)
			scope := l.NewTable()
			scope.RawSetString("region", lua.LString("explicit"))
			scope.RawSetString("extra", lua.LString("new"))
			l.Push(scope)
			require.Equal(t, -1, contractOpen(l))
			y := l.Get(-1).(*OpenYield)
			defer y.Release()
			require.Equal(t, "app:primary", y.BindingID.String())
			assert.Equal(t, "explicit", y.Scope["region"])
			assert.Equal(t, "new", y.Scope["extra"])
			assert.Equal(t, "context", y.Scope["source"])
		})
	}
}
