// SPDX-License-Identifier: MPL-2.0

package html

import (
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	lua "github.com/wippyai/go-lua"
	"github.com/wippyai/go-lua/types/io"
	"github.com/wippyai/runtime/runtime/lua/code"
	"github.com/wippyai/runtime/runtime/lua/engine/loadlib"
)

func TestAttrBuilderContract(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		invalid    bool
	}{
		{"scoped policy", `local p: html.Policy = policy:allow_attrs("title"):on_elements("p")
return p:sanitize("hello")`, false},
		{"global policy", `return policy:allow_attrs("title"):globally():allow_elements("p"):sanitize("hello")`, false},
		{"checked pattern", `local b, err = policy:allow_attrs("class"):matching("^note$")
if err then return nil, err end
return b:on_elements("p"):sanitize("hello")`, false},
		{"finalized builder", `return policy:allow_attrs("title"):globally():matching("^note$")`, true},
		{"unchecked pattern", `local b = policy:allow_attrs("class"):matching("^note$")
return b:on_elements("p")`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checker := code.NewTypeChecker(code.TypeCheckConfig{Enabled: true, Strict: true}, nil)
			_, d, e := checker.Check("local html = require(\"html\")\nlocal policy = html.sanitize.new_policy()\n"+tc.body, "fragment.lua", map[string]*io.Manifest{"html": ModuleTypes()})
			require.NoError(t, e)
			require.Equal(t, tc.invalid, code.HasErrors(d), "diagnostics: %v", d)
		})
	}
}

func TestSanitizerSpecExample(t *testing.T) {
	spec, err := os.ReadFile("spec.md")
	require.NoError(t, err)
	markdown := strings.ReplaceAll(string(spec), "\r\n", "\n")
	_, section, found := strings.Cut(markdown, "\n## Example\n\n```lua\n")
	require.True(t, found, "missing Lua example")
	example, _, found := strings.Cut(section, "\n```")
	require.True(t, found, "missing end of Lua example")

	checker := code.NewTypeChecker(code.TypeCheckConfig{Enabled: true, Strict: true}, nil)
	_, diagnostics, err := checker.Check(example, "example.lua", map[string]*io.Manifest{"html": ModuleTypes()})
	require.NoError(t, err)
	require.False(t, code.HasErrors(diagnostics), "diagnostics: %v", diagnostics)

	l := lua.NewState()
	defer l.Close()
	lua.OpenBase(l)
	loadlib.OpenRestrictedPackage(l)
	l.Pop(1)
	tbl, _ := Module.Build()
	l.SetGlobal(Module.Name, tbl)
	require.NoError(t, l.DoString(example))
}
