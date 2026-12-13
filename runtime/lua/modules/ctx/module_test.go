// SPDX-License-Identifier: MPL-2.0

package ctx

import (
	"context"
	"testing"

	lua "github.com/wippyai/go-lua"
	"github.com/wippyai/go-lua/compiler/check/tests/testutil"
	ctxapi "github.com/wippyai/runtime/api/context"
)

// setupContextWithValues creates a frame context with pre-set values
func setupContextWithValues(keyValues map[string]any) context.Context {
	ctx, fc := ctxapi.OpenFrameContext(context.Background())
	values := ctxapi.NewValues()
	for k, v := range keyValues {
		values.Set(k, v)
	}
	_ = fc.Set(ctxapi.ValuesCtx, values)
	return ctx
}

func TestModuleLoad(t *testing.T) {
	l := lua.NewState()
	defer l.Close()

	tbl, _ := Module.Build()
	l.SetGlobal(Module.Name, tbl)

	mod := l.GetGlobal("ctx")
	if mod.Type() != lua.LTTable {
		t.Fatal("module not registered")
	}

	modTbl := mod.(*lua.LTable)
	if modTbl.RawGetString("get").Type() != lua.LTFunction {
		t.Error("get function not registered")
	}
	if modTbl.RawGetString("all").Type() != lua.LTFunction {
		t.Error("all function not registered")
	}
}

func TestModuleLoadReuse(t *testing.T) {
	l1 := lua.NewState()
	defer l1.Close()
	l2 := lua.NewState()
	defer l2.Close()

	tbl, _ := Module.Build()
	l1.SetGlobal(Module.Name, tbl)
	l2.SetGlobal(Module.Name, tbl)

	mod1 := l1.GetGlobal("ctx").(*lua.LTable)
	mod2 := l2.GetGlobal("ctx").(*lua.LTable)

	if mod1 != mod2 {
		t.Error("module table should be reused across states")
	}
}

func TestGet(t *testing.T) {
	l := lua.NewState()
	defer l.Close()

	ctx := setupContextWithValues(map[string]any{
		"foo": "bar",
	})
	l.SetContext(ctx)

	tbl, _ := Module.Build()
	l.SetGlobal(Module.Name, tbl)

	err := l.DoString(`
		local val, err = ctx.get("foo")
		if err then
			error("get failed: " .. tostring(err))
		end
		if val ~= "bar" then
			error("expected 'bar', got '" .. tostring(val) .. "'")
		end
	`)
	if err != nil {
		t.Errorf("test failed: %v", err)
	}
}

func TestGetNotFound(t *testing.T) {
	l := lua.NewState()
	defer l.Close()
	lua.OpenErrors(l)

	ctx := setupContextWithValues(map[string]any{})
	l.SetContext(ctx)

	tbl, _ := Module.Build()
	l.SetGlobal(Module.Name, tbl)

	err := l.DoString(`
		local val, err = ctx.get("nonexistent")
		if val ~= nil then
			error("expected nil for nonexistent key")
		end
		if err == nil then
			error("expected error for nonexistent key")
		end
		if err:kind() ~= errors.NOT_FOUND then
			error("expected NOT_FOUND kind, got: " .. tostring(err:kind()))
		end
	`)
	if err != nil {
		t.Errorf("test failed: %v", err)
	}
}

func TestGetEmptyKey(t *testing.T) {
	l := lua.NewState()
	defer l.Close()
	lua.OpenErrors(l)

	ctx := setupContextWithValues(map[string]any{})
	l.SetContext(ctx)

	tbl, _ := Module.Build()
	l.SetGlobal(Module.Name, tbl)

	err := l.DoString(`
		local val, err = ctx.get("")
		if val ~= nil then
			error("expected nil for empty key")
		end
		if err == nil then
			error("expected error for empty key")
		end
		if err:kind() ~= errors.INVALID then
			error("expected INVALID kind, got: " .. tostring(err:kind()))
		end
	`)
	if err != nil {
		t.Errorf("test failed: %v", err)
	}
}

func TestAll(t *testing.T) {
	l := lua.NewState()
	defer l.Close()

	ctx := setupContextWithValues(map[string]any{
		"key1": "value1",
		"key2": 42.0,
		"key3": true,
	})
	l.SetContext(ctx)

	tbl, _ := Module.Build()
	l.SetGlobal(Module.Name, tbl)

	err := l.DoString(`
		local all, err = ctx.all()
		if err then
			error("all failed: " .. tostring(err))
		end

		if all.key1 ~= "value1" then
			error("key1 mismatch")
		end
		if all.key2 ~= 42 then
			error("key2 mismatch")
		end
		if all.key3 ~= true then
			error("key3 mismatch")
		end
	`)
	if err != nil {
		t.Errorf("test failed: %v", err)
	}
}

func TestAllEmpty(t *testing.T) {
	l := lua.NewState()
	defer l.Close()

	// No values in context
	ctx, _ := ctxapi.OpenFrameContext(context.Background())
	l.SetContext(ctx)

	tbl, _ := Module.Build()
	l.SetGlobal(Module.Name, tbl)

	err := l.DoString(`
		local all, err = ctx.all()
		if err then
			error("all failed: " .. tostring(err))
		end

		local count = 0
		for _ in pairs(all) do
			count = count + 1
		end
		if count ~= 0 then
			error("expected empty table")
		end
	`)
	if err != nil {
		t.Errorf("test failed: %v", err)
	}
}

func TestGetDifferentTypes(t *testing.T) {
	l := lua.NewState()
	defer l.Close()

	ctx := setupContextWithValues(map[string]any{
		"str":  "hello",
		"num":  123.45,
		"bool": true,
		"obj":  map[string]any{"name": "test", "count": float64(5)},
		"arr":  []any{float64(1), float64(2), float64(3)},
	})
	l.SetContext(ctx)

	tbl, _ := Module.Build()
	l.SetGlobal(Module.Name, tbl)

	err := l.DoString(`
		-- String
		local v, _ = ctx.get("str")
		if v ~= "hello" then error("string mismatch") end

		-- Number
		v, _ = ctx.get("num")
		if v ~= 123.45 then error("number mismatch") end

		-- Boolean
		v, _ = ctx.get("bool")
		if v ~= true then error("bool mismatch") end

		-- Table (object)
		v, _ = ctx.get("obj")
		if type(v) ~= "table" then error("expected table, got " .. type(v)) end
		if v.name ~= "test" then error("name mismatch") end
		if v.count ~= 5 then error("count mismatch") end

		-- Array
		v, _ = ctx.get("arr")
		if type(v) ~= "table" then error("expected table for array") end
		if v[1] ~= 1 or v[2] ~= 2 or v[3] ~= 3 then error("array mismatch") end
	`)
	if err != nil {
		t.Errorf("test failed: %v", err)
	}
}

func TestNoValues(t *testing.T) {
	l := lua.NewState()
	defer l.Close()
	lua.OpenErrors(l)

	// Don't set context - values bag won't exist
	tbl, _ := Module.Build()
	l.SetGlobal(Module.Name, tbl)

	err := l.DoString(`
		local val, err = ctx.get("key")
		if val ~= nil then
			error("expected nil without values")
		end
		if err == nil then
			error("expected error without values")
		end
		-- No values bag means NOT_FOUND for any key
		if err:kind() ~= errors.NOT_FOUND then
			error("expected NOT_FOUND kind, got: " .. tostring(err:kind()))
		end
	`)
	if err != nil {
		t.Errorf("test failed: %v", err)
	}
}

func TestContextIntegerPrecisionAndDetachedTables(t *testing.T) {
	l := lua.NewState()
	defer l.Close()
	const id int64 = 9007199254740993
	l.SetContext(setupContextWithValues(map[string]any{
		"id": id, "meta": map[string]any{"sequence": []any{id}, "active": false},
	}))
	tbl, _ := Module.Build()
	l.SetGlobal(Module.Name, tbl)
	if err := l.DoString(`
 local values, err = ctx.all()
 assert(err == nil)
 original = values.meta.sequence[1]
 values.meta.sequence[1] = 0
 values.meta.active = true
 local meta, read_err = ctx.get("meta")
 assert(read_err == nil and meta.active == false)
 fresh = meta.sequence[1]
 direct = ctx.get("id")
 `); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"direct", "original", "fresh"} {
		if v := l.GetGlobal(key); v != lua.LInteger(id) {
			t.Errorf("%s = %v (%T), want exact integer %d", key, v, v, id)
		}
	}
}

func TestMissingExecutionContext(t *testing.T) {
	l := lua.NewState()
	defer l.Close()
	l.SetContext(nil)
	for name, op := range map[string]lua.LGoFunc{"get": get, "all": all} {
		l.SetTop(0)
		if name == "get" {
			l.Push(lua.LString("trace"))
		}
		n := op(l)
		e, ok := l.Get(-1).(*lua.Error)
		if n != 2 || l.Get(-2) != lua.LNil || !ok || e.Kind() != lua.Internal {
			t.Errorf("%s should return nil, Internal, got %v %v", name, l.Get(-2), l.Get(-1))
		}
	}
}

func TestContextKeyConversions(t *testing.T) {
	l := lua.NewState()
	defer l.Close()
	keyErr := lua.NewLuaError(l, "some key")
	l.SetGlobal("key_err", keyErr)
	l.SetContext(setupContextWithValues(map[string]any{"7": "integer", "1.5": "float", keyErr.String(): "error"}))
	tbl, _ := Module.Build()
	l.SetGlobal(Module.Name, tbl)
	if err := l.DoString(`
		assert(ctx.get(7) == "integer")
		assert(ctx.get(1.5) == "float")
		assert(ctx.get(key_err) == "error")
	`); err != nil {
		t.Fatal(err)
	}
}

func TestContextAccessTypes(t *testing.T) {
	opts := []testutil.Option{testutil.WithStdlib(), testutil.WithManifest("ctx", ModuleTypes())}
	for _, tc := range []struct {
		source  string
		invalid bool
	}{
		{`local v, err = ctx.get("key")`, false},
		{`local v, err = ctx.get(7)`, false},
		{`local v, err = ctx.get(1.5)`, false},
		{`local _, err = ctx.get("missing")
 if err then ctx.get(err) end`, false},
		{`local v, err = ctx.get(false)`, true},
		{`local values = ctx.all()
 local required: {[string]: any} = values`, false},
		{`local values = ctx.all()
 local invalid: string = values`, true},
		{`local v, err = ctx.get({})`, true},
		{`local values, err = ctx.all()
 if err then return end
 local required: {[string]: any} = values
 local v = required["key"]`, false},
		{`local values, err = ctx.all()
 if err then return end
 local v: string = values`, true},
	} {
		r := testutil.Check("local ctx = require('ctx')\n"+tc.source, opts...)
		if r.HasError() != tc.invalid {
			t.Errorf("unexpected type check for %s: %v", tc.source, r.Errors)
		}
	}
}
