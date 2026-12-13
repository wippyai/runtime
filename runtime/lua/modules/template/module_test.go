// SPDX-License-Identifier: MPL-2.0

package template

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"runtime/debug"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	lua "github.com/wippyai/go-lua"
	ctxapi "github.com/wippyai/runtime/api/context"
	"github.com/wippyai/runtime/api/payload"
	"github.com/wippyai/runtime/api/registry"
	"github.com/wippyai/runtime/api/resource"
	"github.com/wippyai/runtime/api/security"
	templatecfg "github.com/wippyai/runtime/api/service/template"
	lua2payload "github.com/wippyai/runtime/runtime/lua/engine/payload"
	"github.com/wippyai/runtime/service/template/jet"
	payloadSystem "github.com/wippyai/runtime/system/payload"
	"github.com/wippyai/runtime/system/payload/json"
)

// mockResource implements the resource.Resource interface for testing
type mockResource struct {
	resValue any
	released bool
}

func (m *mockResource) Get() (any, error) {
	return m.resValue, nil
}

func (m *mockResource) Release() {
	m.released = true
}

// mockResourceRegistry is a simple mock for the resource registry
type mockResourceRegistry struct {
	resources map[registry.ID]resource.Resource[any]
}

func (m *mockResourceRegistry) Acquire(
	_ context.Context,
	id registry.ID,
	_ resource.AccessMode,
) (resource.Resource[any], error) {
	res, ok := m.resources[id]
	if !ok {
		return nil, resource.ErrNotFound
	}
	return res, nil
}

func (m *mockResourceRegistry) List() ([]registry.ID, error) {
	ids := make([]registry.ID, 0, len(m.resources))
	for id := range m.resources {
		ids = append(ids, id)
	}
	return ids, nil
}

func (m *mockResourceRegistry) Exists(id registry.ID) bool {
	_, ok := m.resources[id]
	return ok
}

// createTestTemplateSet creates a template set for testing
func createTestTemplateSet(t *testing.T) *jet.Set {
	cfg := &templatecfg.SetConfig{
		Engine: templatecfg.EngineConfig{
			DevelopmentMode: true,
			Delimiters: templatecfg.DelimiterConfig{
				Left:  "{{",
				Right: "}}",
			},
			Globals: map[string]any{
				"siteName": "Test Site",
				"version":  "1.0",
			},
		},
	}

	transcoder := payloadSystem.GlobalTranscoder()
	json.Register(transcoder)

	id := registry.NewID("", "test-templates")
	set, err := jet.NewSet(id, cfg, transcoder)
	require.NoError(t, err)

	err = set.AddTemplate("welcome", "Hello, {{ name }}!")
	require.NoError(t, err)

	err = set.AddTemplate("profile", "User: {{ user.name }}, Age: {{ user.age }}, Email: {{ user.email }}")
	require.NoError(t, err)

	err = set.AddTemplate("list", "Items: {{ range i, item := items }}{{ if i > 0 }}, {{ end }}{{ item }}{{ end }}")
	require.NoError(t, err)

	err = set.AddTemplate("global", "Site: {{ siteName }}, Version: {{ version }}")
	require.NoError(t, err)

	return set
}

func setupTestState(_ *testing.T, mockRes *mockResource) *lua.LState {
	transcoder := payloadSystem.GlobalTranscoder()
	json.Register(transcoder)
	lua2payload.Register(transcoder)

	mockRegistry := &mockResourceRegistry{
		resources: map[registry.ID]resource.Resource[any]{
			registry.ParseID("app:test_templates"): mockRes,
		},
	}

	ctx := security.SetStrictMode(ctxapi.NewRootContext(), false)
	ctx = payload.WithTranscoder(ctx, transcoder)
	ctx = resource.WithRegistry(ctx, mockRegistry)

	l := lua.NewState()
	l.SetContext(ctx)
	tbl, _ := Module.Build()
	l.SetGlobal(Module.Name, tbl)

	return l
}

func TestTemplateGet(t *testing.T) {
	templateSet := createTestTemplateSet(t)
	mockRes := &mockResource{resValue: templateSet}
	l := setupTestState(t, mockRes)
	defer l.Close()

	err := l.DoString(`
		local tmpl, err = templates.get("app:test_templates")
		if err then error(err) end
		local ok = tmpl:release()
		if not ok then error("release failed") end
	`)
	require.NoError(t, err)
	assert.True(t, mockRes.released, "Template resource was not released")
}

func TestTemplateRender(t *testing.T) {
	templateSet := createTestTemplateSet(t)
	mockRes := &mockResource{resValue: templateSet}
	l := setupTestState(t, mockRes)
	defer l.Close()

	err := l.DoString(`
		local tmpl, err = templates.get("app:test_templates")
		if err then error(err) end

		local result, err = tmpl:render("welcome", {name = "John"})
		if err then error(err) end

		tmpl:release()
		if result ~= "Hello, John!" then
			error("expected 'Hello, John!' got '" .. result .. "'")
		end
	`)
	require.NoError(t, err)
}

func TestTemplateRenderWithoutEscaping(t *testing.T) {
	cfg := &templatecfg.SetConfig{Engine: templatecfg.EngineConfig{Escape: templatecfg.EscapeNone}}
	set, err := jet.NewSet(registry.ParseID("app:test_templates"), cfg, payloadSystem.GlobalTranscoder())
	require.NoError(t, err)
	require.NoError(t, set.AddTemplate("subject", `{{ value }}`))

	l := setupTestState(t, &mockResource{resValue: set})
	defer l.Close()

	err = l.DoString(`
		local set, err = templates.get("app:test_templates")
		if err then error(err) end

		local value = [[R&D <"text"> 'draft']]
		local result, err = set:render("subject", {value = value})
		set:release()
		if err then error(err) end
		assert(result == value, "expected verbatim text, got " .. result)
	`)
	require.NoError(t, err)
}

func TestTemplateRenderWithNestedData(t *testing.T) {
	templateSet := createTestTemplateSet(t)
	mockRes := &mockResource{resValue: templateSet}
	l := setupTestState(t, mockRes)
	defer l.Close()

	err := l.DoString(`
		local tmpl, err = templates.get("app:test_templates")
		if err then error(err) end

		local result, err = tmpl:render("profile", {
			user = {
				name = "Alice",
				age = 30,
				email = "alice@example.com"
			}
		})
		if err then error(err) end

		tmpl:release()
		local expected = "User: Alice, Age: 30, Email: alice@example.com"
		if result ~= expected then
			error("expected '" .. expected .. "' got '" .. result .. "'")
		end
	`)
	require.NoError(t, err)
}

func TestTemplateRenderWithArray(t *testing.T) {
	templateSet := createTestTemplateSet(t)
	mockRes := &mockResource{resValue: templateSet}
	l := setupTestState(t, mockRes)
	defer l.Close()

	err := l.DoString(`
		local tmpl, err = templates.get("app:test_templates")
		if err then error(err) end

		local result, err = tmpl:render("list", {
			items = {"apple", "banana", "orange"}
		})
		if err then error(err) end

		tmpl:release()
		if result ~= "Items: apple, banana, orange" then
			error("expected 'Items: apple, banana, orange' got '" .. result .. "'")
		end
	`)
	require.NoError(t, err)
}

func TestTemplateRenderWithGlobals(t *testing.T) {
	templateSet := createTestTemplateSet(t)
	mockRes := &mockResource{resValue: templateSet}
	l := setupTestState(t, mockRes)
	defer l.Close()

	err := l.DoString(`
		local tmpl, err = templates.get("app:test_templates")
		if err then error(err) end

		local result, err = tmpl:render("global", {})
		if err then error(err) end

		tmpl:release()
		if result ~= "Site: Test Site, Version: 1.0" then
			error("expected 'Site: Test Site, Version: 1.0' got '" .. result .. "'")
		end
	`)
	require.NoError(t, err)
}

func TestTemplateRenderNotFound(t *testing.T) {
	templateSet := createTestTemplateSet(t)
	mockRes := &mockResource{resValue: templateSet}
	l := setupTestState(t, mockRes)
	defer l.Close()

	err := l.DoString(`
		local tmpl, err = templates.get("app:test_templates")
		if err then error(err) end

		local result, err = tmpl:render("nonexistent", {})

		tmpl:release()
		if not err then
			error("expected error")
		end
		if tostring(err) ~= "template not found" then
			error("expected 'template not found' got '" .. tostring(err) .. "'")
		end
	`)
	require.NoError(t, err)
}

func TestTemplateRenderAfterRelease(t *testing.T) {
	templateSet := createTestTemplateSet(t)
	mockRes := &mockResource{resValue: templateSet}
	l := setupTestState(t, mockRes)
	defer l.Close()

	err := l.DoString(`
		local tmpl, err = templates.get("app:test_templates")
		if err then error(err) end

		tmpl:release()

		local result, err = tmpl:render("welcome", {name = "Test"})
		if not err then
			error("expected error")
		end
		if tostring(err) ~= "template set is released" then
			error("expected 'template set is released' got '" .. tostring(err) .. "'")
		end
	`)
	require.NoError(t, err)
}

func TestTemplateSetToString(t *testing.T) {
	templateSet := createTestTemplateSet(t)
	mockRes := &mockResource{resValue: templateSet}
	l := setupTestState(t, mockRes)
	defer l.Close()

	err := l.DoString(`
		local tmpl, err = templates.get("app:test_templates")
		if err then error(err) end

		local str1 = tostring(tmpl)
		tmpl:release()
		local str2 = tostring(tmpl)

		if str1 ~= "template.Set{}" then
			error("expected 'template.Set{}' got '" .. str1 .. "'")
		end
		if str2 ~= "template.Set{released}" then
			error("expected 'template.Set{released}' got '" .. str2 .. "'")
		end
	`)
	require.NoError(t, err)
}

func TestModuleInfo(t *testing.T) {
	info := Module.Info()
	assert.Equal(t, "templates", info.Name)
	assert.Equal(t, "Template rendering engine", info.Description)
}

func TestTemplateRenderDependencyCycles(t *testing.T) {
	for _, tc := range []struct {
		sources            map[string]string
		name, entry, chain string
	}{
		{map[string]string{"a": `{{ extends "a" }}`}, "self-extends", "a", "/a -> /a"},
		{map[string]string{"a": `{{ extends "b" }}`, "b": `{{ extends "a" }}`}, "mutual-extends", "a", "/a -> /b -> /a"},
		{map[string]string{"a": `{{ import "a" }}`}, "self-import", "a", "/a -> /a"},
		{map[string]string{"a": `{{ import "b" }}`, "b": `{{ import "a" }}`}, "mutual-import", "a", "/a -> /b -> /a"},
		{map[string]string{
			"a": `{{ import "b" }}`, "b": `{{ import "c" }}`, "c": `{{ import "a" }}`,
		}, "three-imports", "a", "/a -> /b -> /c -> /a"},
		{map[string]string{"entry": `{{ import "a" }}valid`, "a": `{{ extends "a" }}`}, "entry", "entry", "/entry -> /a -> /a"},
		{map[string]string{"entry": `{{ include target }}`, "a": `{{ import "a" }}`}, "cold-include", "entry", "/a -> /a"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const child = "WIPPY_LUA_TEMPLATE_CYCLE_TEST"
			if os.Getenv(child) != t.Name() {
				cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^"+t.Name()+"$")
				cmd.Env = append(os.Environ(), child+"="+t.Name(), "GOTRACEBACK=none")
				output, err := cmd.CombinedOutput()
				require.NoError(t, err, "%s", output)
				return
			}
			defer debug.SetMaxStack(debug.SetMaxStack(512 << 10))

			set := createTestTemplateSet(t)
			for name, source := range tc.sources {
				require.NoError(t, set.AddTemplate(name, source))
			}
			l := setupTestState(t, &mockResource{resValue: set})
			defer l.Close()
			message := "failed to get compiled template"
			if tc.name == "cold-include" {
				message = "template render failed"
			}
			require.NoError(t, l.DoString(fmt.Sprintf(`
				local set, err = templates.get("app:test_templates")
				assert(set, tostring(err))
				local result, err = set:render(%q, {target = "a"})
				assert(result == nil and err ~= nil)
				local msg = tostring(err)
				assert(err:kind() == "Internal", msg)
				assert(err:retryable() == false, msg)
				assert(string.find(msg, %q, 1, true), msg)
				assert(string.find(msg, %q, 1, true), msg)
				local healthy, healthy_err = set:render("welcome", {name = "Jet"})
				assert(healthy == "Hello, Jet!", tostring(healthy_err))
				assert(set:release())
			`, tc.entry, message, "template dependency cycle: "+tc.chain)))
		})
	}
}

func TestTemplateRenderRequiresNamedVariables(t *testing.T) {
	set := createTestTemplateSet(t)
	l := setupTestState(t, &mockResource{resValue: set})
	defer l.Close()
	require.NoError(t, l.DoString(`
 local views = assert(templates.get("app:test_templates"))
 for _,data in ipairs({{"a","b"},{[7]="x"},{[1]="x",siteName="Override"},{[false]="x"}}) do
   local result,err=views:render("global",data)
   assert(result==nil and err:kind()=="Invalid" and not err:retryable())
 end
 local named = {name="Jet", [7]="removed", [false]="removed"}
 named[7], named[false] = nil, nil
 assert(views:render("welcome",named)=="Hello, Jet!")
 local result,err=views:render("list",{items={"a","b"}})
 assert(err==nil and result=="Items: a, b")
 assert(views:render("global",{})=="Site: Test Site, Version: 1.0")
 assert(views:render("global")=="Site: Test Site, Version: 1.0")
 assert(views:release())
 `))
}
