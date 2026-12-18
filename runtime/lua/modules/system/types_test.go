// SPDX-License-Identifier: MPL-2.0

package system

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/wippyai/go-lua/types/io"
	"github.com/wippyai/runtime/runtime/lua/code"
)

func TestVersionTypeManifest(t *testing.T) {
	t.Run("returns string", func(t *testing.T) {
		tc := code.NewTypeChecker(code.TypeCheckConfig{Enabled: true, Strict: true}, nil)
		_, diagnostics, err := tc.Check(`
local value: string = require("system").version()
`, "system_version.lua", map[string]*io.Manifest{"system": ModuleTypes()})
		require.NoError(t, err)
		require.False(t, code.HasErrors(diagnostics), "unexpected diagnostics: %v", diagnostics)
	})

	t.Run("rejects number assignment", func(t *testing.T) {
		tc := code.NewTypeChecker(code.TypeCheckConfig{Enabled: true, Strict: true}, nil)
		_, diagnostics, err := tc.Check(`
local value: number = require("system").version()
`, "system_version_invalid.lua", map[string]*io.Manifest{"system": ModuleTypes()})
		require.NoError(t, err)
		require.True(t, code.HasErrors(diagnostics), "expected a type diagnostic")
	})
}

func TestMemoryLimitResultTypes(t *testing.T) {
	data, err := ModuleTypes().Encode()
	require.NoError(t, err)
	manifest, err := io.DecodeManifest(data)
	require.NoError(t, err)
	for _, call := range []string{"system.memory.get_limit()", "system.memory.set_limit(1073741824)"} {
		for _, tc := range []struct {
			name, use string
			invalid   bool
		}{
			{"checked", "if err then return nil, err end\nlocal bytes: integer = value\nreturn bytes", false},
			{"number", "local bytes: number = value\nreturn bytes", false},
			{"restore", "return system.memory.set_limit(value)", false},
			{"arithmetic", "return value + 1024", false},
			{"wrong type", "local bytes: string = value\nreturn bytes", true},
			{"checked wrong type", "if err then return nil, err end\nlocal bytes: string = value\nreturn bytes", true},
		} {
			t.Run(call+"/"+tc.name, func(t *testing.T) {
				checker := code.NewTypeChecker(code.TypeCheckConfig{Enabled: true, Strict: true}, nil)
				source := "local system = require('system')\nlocal value, err = " + call + "\n" + tc.use
				_, diagnostics, err := checker.Check(source, "memory_limit.lua", map[string]*io.Manifest{"system": manifest})
				require.NoError(t, err)
				require.Equal(t, tc.invalid, code.HasErrors(diagnostics), "diagnostics: %v", diagnostics)
			})
		}
	}
}

func TestGCPercentCallTypes(t *testing.T) {
	data, err := ModuleTypes().Encode()
	require.NoError(t, err)
	manifest, err := io.DecodeManifest(data)
	require.NoError(t, err)
	for _, tc := range []struct {
		call    string
		invalid bool
	}{
		{"get_percent()", false},
		{"get_percent(true)", false},
		{"set_percent(100)", false},
		{"set_percent(-1, true)", false},
		{"set_percent(100, 'yes')", true},
		{"get_percent(42)", true},
	} {
		t.Run(tc.call, func(t *testing.T) {
			checker := code.NewTypeChecker(code.TypeCheckConfig{Enabled: true, Strict: true}, nil)
			source := "local gc = require('system').gc\nlocal p: number = gc." + tc.call + "\nreturn p"
			_, diagnostics, err := checker.Check(source, "gc_percent.lua", map[string]*io.Manifest{"system": manifest})
			require.NoError(t, err)
			require.Equal(t, tc.invalid, code.HasErrors(diagnostics), "diagnostics: %v", diagnostics)
		})
	}
}

func TestNanosecondTimestampTypes(t *testing.T) {
	data, err := ModuleTypes().Encode()
	require.NoError(t, err)
	manifest, err := io.DecodeManifest(data)
	require.NoError(t, err)
	for _, item := range []string{
		"system.hosts.processes('test')[1].started_at",
		"system.supervisor.state('test:worker').started_at",
		"system.supervisor.state('test:worker').last_update",
		"system.supervisor.states()[1].started_at",
		"system.supervisor.states()[1].last_update",
	} {
		t.Run(item, func(t *testing.T) {
			for _, target := range []string{"integer", "number", "string"} {
				checker := code.NewTypeChecker(code.TypeCheckConfig{Enabled: true, Strict: true}, nil)
				source := "local system = require('system')\nlocal stamp: " + target + " = " + item + "\nreturn stamp"
				_, diagnostics, err := checker.Check(source, "timestamps.lua", map[string]*io.Manifest{"system": manifest})
				require.NoError(t, err)
				require.Equal(t, target == "string", code.HasErrors(diagnostics), "target %s, diagnostics: %v", target, diagnostics)
			}
		})
	}
}
