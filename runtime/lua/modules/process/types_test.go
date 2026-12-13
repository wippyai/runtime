// SPDX-License-Identifier: MPL-2.0

package process

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/wippyai/go-lua/types/contract"
	"github.com/wippyai/go-lua/types/effect"
	"github.com/wippyai/go-lua/types/io"
	"github.com/wippyai/go-lua/types/query/core"
	"github.com/wippyai/go-lua/types/typ"
	"github.com/wippyai/runtime/runtime/lua/code"
)

func TestSetOptionsTypeAcceptsPartialUpdates(t *testing.T) {
	tc := code.NewTypeChecker(code.TypeCheckConfig{Enabled: true, Strict: true}, nil)

	_, diagnostics, err := tc.Check(`
local process = require("process")
process.set_options({ trap_links = true })
process.set_options({ upgradable = true })
process.set_options({})

local options = process.get_options()
local trap_links: boolean = options.trap_links
local upgradable: boolean = options.upgradable
`, "process_options_types.lua", map[string]*io.Manifest{"process": ModuleTypes()})
	require.NoError(t, err)
	require.False(t, code.HasErrors(diagnostics), "unexpected diagnostics: %v", diagnostics)
}

func TestTypedListenMessageData(t *testing.T) {
	for _, test := range []struct {
		name, options, expression, want string
		invalid                         bool
	}{
		{"message", "{message = true, type = Request}", "item:data().count", "integer", false},
		{"raw", "{type = Request}", "item.count", "integer", false},
		{"wrong_message_field", "{message = true, type = Request}", "item:data().count", "string", true},
		{"wrong_raw_field", "{type = Request}", "item.count", "string", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			tc := code.NewTypeChecker(code.TypeCheckConfig{Enabled: true, Strict: true}, nil)
			source := `
local process = require("process")
type Request = {count: integer}
local stream, err = process.listen("request", ` + test.options + `)
if not stream then error(tostring(err)) end
local item, ok = stream:receive()
if ok then
 local count: ` + test.want + ` = ` + test.expression + `
end
`
			_, diagnostics, err := tc.Check(source, test.name+".lua", map[string]*io.Manifest{"process": ModuleTypes()})
			require.NoError(t, err)
			require.Equal(t, test.invalid, code.HasErrors(diagnostics), "diagnostics: %v", diagnostics)
		})
	}
}

func TestUntypedListenMessageCompatibility(t *testing.T) {
	tc := code.NewTypeChecker(code.TypeCheckConfig{Enabled: true, Strict: true}, nil)
	_, diagnostics, err := tc.Check(`
local process = require("process")
local messages, err = process.listen("request", {message = true})
if err then error(tostring(err)) end
local msg: process.Message = messages:receive()
local sender: string = msg:from()
local topic: string = msg:topic()
local raw = process.listen("raw")
local legacy = process.listen("legacy", {})
local function dynamic(message: boolean)
 return process.listen("dynamic", {message = message})
end
`, "listen_compatibility.lua", map[string]*io.Manifest{"process": ModuleTypes()})
	require.NoError(t, err)
	require.False(t, code.HasErrors(diagnostics), "diagnostics: %v", diagnostics)
}

func TestListenRequiresCheckingForFailure(t *testing.T) {
	checker := code.NewTypeChecker(code.TypeCheckConfig{Enabled: true, Strict: true}, nil)
	for _, options := range []string{"", ", {message = true}", ", {type = Item}", ", {message = true, type = Item}", ", {message = want}", ", {message = want, type = Item}"} {
		t.Run(options, func(t *testing.T) {
			const prefix = `local process = require("process")
type Item = {value: integer}
local function setup(want: boolean)
local ch, err = process.listen("jobs"`
			for _, test := range []struct {
				guard      string
				diagnostic bool
			}{
				{"", true}, {"if err then error(tostring(err)) end", false},
			} {
				source := prefix + options + ")\n" + test.guard + "\nreturn ch:case_receive()\nend"
				_, diagnostics, err := checker.Check(source, "listen.lua", map[string]*io.Manifest{"process": ModuleTypes()})
				require.NoError(t, err)
				require.Equal(t, test.diagnostic, code.HasErrors(diagnostics), "%v", diagnostics)
			}
		})
	}
}

// The checker caches module manifests. Structural signature comparison alone
// does not check function effects.
func TestCachedListenOverloadsPreserveErrorEffects(t *testing.T) {
	data, err := ModuleTypes().Encode()
	require.NoError(t, err)
	manifest, err := io.DecodeManifest(data)
	require.NoError(t, err)
	listen, ok := core.Field(manifest.Export, "listen")
	require.True(t, ok)
	overloads, ok := listen.(*typ.Union)
	require.True(t, ok)
	require.Len(t, overloads.Members, 6)
	for _, member := range overloads.Members {
		spec := contract.ExtractSpec(member)
		require.NotNil(t, spec, "%s", member)
		row := spec.EffectRow()
		require.True(t, row.HasThrow(), "%s", member)
		require.Equal(t, &effect.ErrorReturn{ValueIndex: 0, ErrorIndex: 1}, row.GetErrorReturn(0), "%s", member)
	}
}
