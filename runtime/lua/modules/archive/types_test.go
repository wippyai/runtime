// SPDX-License-Identifier: MPL-2.0

package archive

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/wippyai/go-lua/types/io"
	"github.com/wippyai/go-lua/types/typ"
	"github.com/wippyai/runtime/runtime/lua/code"
	"github.com/wippyai/runtime/runtime/lua/modules/stream"
)

func TestArchiveIteratorTypes(t *testing.T) {
	manifest := ModuleTypes()
	entry, ok := manifest.LookupType("Entry")
	require.True(t, ok)
	for _, tc := range []struct {
		owner, method string
		yields        []typ.Type
	}{
		{"Reader", "entries", []typ.Type{typ.NewOptional(entry)}},
		{"Walker", "walk", []typ.Type{typ.NewOptional(entry), typ.NewOptional(stream.StreamType)}},
	} {
		t.Run(tc.method, func(t *testing.T) {
			obj, found := manifest.LookupType(tc.owner)
			require.True(t, found)
			require.IsType(t, (*typ.Interface)(nil), obj)
			var fn *typ.Function
			for _, method := range obj.(*typ.Interface).Methods {
				if method.Name == tc.method {
					fn = method.Type
					break
				}
			}
			require.NotNil(t, fn)
			require.Len(t, fn.Returns, 2)
			require.IsType(t, (*typ.Function)(nil), fn.Returns[0])
			require.IsType(t, (*typ.Interface)(nil), fn.Returns[1])
			generator := fn.Returns[0].(*typ.Function)
			require.Len(t, generator.Params, 2)
			require.False(t, generator.Params[0].Optional)
			require.True(t, typ.TypeEquals(fn.Returns[1], generator.Params[0].Type))
			require.True(t, generator.Params[1].Optional)
			require.Len(t, generator.Returns, len(tc.yields))
			for i, want := range tc.yields {
				require.True(t, typ.TypeEquals(generator.Returns[i], want), "yield %d: got %s, want %s", i, generator.Returns[i], want)
			}
		})
	}
}

func TestArchiveIteratorTypeChecking(t *testing.T) {
	checker := code.NewTypeChecker(code.TypeCheckConfig{Enabled: true, Strict: true}, nil)
	_, diagnostics, err := checker.Check(`
local archive = require("archive")
local function visit(data: string)
    local reader, err = archive.open(data, {format = "zip"})
    if err then return end
    for entry in reader:entries() do
        local name: string = entry.name
    end
    reader:close()
    local walker, scanErr = archive.scan(data, {format = "zip"})
    if scanErr then return end
    local step, state = walker:walk()
    for entry, member in step, state do
        local dir: boolean = entry.is_dir
        if member then member:read(1) end
    end
    walker:close()
end
return {visit = visit}
`, "archive_iterator.lua", map[string]*io.Manifest{"archive": ModuleTypes()})
	require.NoError(t, err)
	require.False(t, code.HasErrors(diagnostics), "unexpected diagnostics: %v", diagnostics)
}

func TestArchiveIteratorRejectsMismatchedState(t *testing.T) {
	checker := code.NewTypeChecker(code.TypeCheckConfig{Enabled: true, Strict: true}, nil)
	_, diagnostics, err := checker.Check(`
local archive = require("archive")
local function visit(data: string)
    local reader = archive.open(data)
    local walker = archive.scan(data)
    local _, state = reader:entries()
    local step = walker:walk()
    return step(state)
end
return {visit = visit}
`, "archive_iterator_invalid.lua", map[string]*io.Manifest{"archive": ModuleTypes()})
	require.NoError(t, err)
	require.True(t, code.HasErrors(diagnostics), "expected a mismatched-state diagnostic: %v", diagnostics)
	require.Len(t, diagnostics, 1)
	require.Contains(t, diagnostics[0].Message, "expected archive.WalkState, got archive.EntriesState")
}
