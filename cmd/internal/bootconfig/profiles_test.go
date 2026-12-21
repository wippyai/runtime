// SPDX-License-Identifier: MPL-2.0

package bootconfig

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/wippyai/runtime/api/boot"
)

func TestApplyProfiles_MultipleProfilesComposeInOrder(t *testing.T) {
	cfg := boot.NewConfig(
		boot.WithSection("vars", map[string]any{
			"port": 8085,
		}),
		boot.WithSection("override", map[string]any{
			"app:gateway:addr": ":${port}",
			"app:db:kind":      "db.sql.sqlite",
		}),
		boot.WithSection("disable", map[string]any{
			"namespaces": []string{"legacy.**"},
		}),
		boot.WithSection("profiles", map[string]any{
			"pg.vars.port":                   18085,
			"pg.override.app:db:kind":        "db.sql.postgres",
			"pg.disable.namespaces.add":      []any{"kickside.research.**", "legacy.**"},
			"lean.disable.namespaces.remove": []any{"legacy.**"},
			"lean.disable.entries.add":       []any{"app:heavy_worker"},
		}),
	)

	resolved, err := ApplyProfiles(cfg, []string{"pg", "lean"})
	require.NoError(t, err)

	require.Equal(t, 18085, resolved.GetInt("vars.port", 0))
	require.Equal(t, "db.sql.postgres", resolved.GetString("override.app:db:kind", ""))
	require.Equal(t, []string{"kickside.research.**"}, valueAsStringSlice(t, resolved, "disable.namespaces"))
	require.Equal(t, []string{"app:heavy_worker"}, valueAsStringSlice(t, resolved, "disable.entries"))
	require.Empty(t, resolved.Sub("profiles").Keys())
}

func TestApplyProfiles_MissingProfileErrors(t *testing.T) {
	cfg := boot.NewConfig(boot.WithSection("profiles", map[string]any{
		"dev.vars.port": 8085,
	}))

	_, err := ApplyProfiles(cfg, []string{"prod"})
	require.Error(t, err)
	require.Contains(t, err.Error(), `profile "prod" not found`)
}

func TestApplyProfiles_InvalidDisableListErrors(t *testing.T) {
	cfg := boot.NewConfig(boot.WithSection("profiles", map[string]any{
		"bad.disable.namespaces.add": []any{"ok", 42},
	}))

	_, err := ApplyProfiles(cfg, []string{"bad"})
	require.Error(t, err)
	require.Contains(t, err.Error(), "disable.namespaces.add")
}

func TestResolveVariables_ExpandsVarsAfterProfiles(t *testing.T) {
	cfg := boot.NewConfig(
		boot.WithSection("vars", map[string]any{
			"port":       18085,
			"db_kind":    "db.sql.postgres",
			"worker_cnt": 8,
		}),
		boot.WithSection("override", map[string]any{
			"app:gateway:addr":      ":${port}",
			"app:db:kind":           "${db_kind}",
			"app:processes:workers": "${worker_cnt}",
		}),
	)

	resolved, err := ResolveVariables(cfg)
	require.NoError(t, err)
	require.Equal(t, ":18085", resolved.GetString("override.app:gateway:addr", ""))
	require.Equal(t, "db.sql.postgres", resolved.GetString("override.app:db:kind", ""))

	workers, ok := resolved.Get("override.app:processes:workers")
	require.True(t, ok)
	require.Equal(t, 8, workers)
}

func TestResolveVariables_RejectsOSEnvInterpolation(t *testing.T) {
	cfg := boot.NewConfig(
		boot.WithSection("vars", map[string]any{}),
		boot.WithSection("override", map[string]any{
			"app:db:password": "${env.KICKSIDE_PG_PASSWORD}",
		}),
	)

	_, err := ResolveVariables(cfg)
	require.Error(t, err)
	require.Contains(t, err.Error(), "OS environment interpolation")
}

func TestResolveVariables_MissingVarErrors(t *testing.T) {
	cfg := boot.NewConfig(boot.WithSection("override", map[string]any{
		"app:gateway:addr": ":${port}",
	}))

	_, err := ResolveVariables(cfg)
	require.Error(t, err)
	require.Contains(t, err.Error(), `variable "port" not found`)
}

func valueAsStringSlice(t *testing.T, cfg boot.Config, key string) []string {
	t.Helper()

	value, ok := cfg.Get(key)
	require.True(t, ok)
	out, ok := value.([]string)
	require.True(t, ok, "value %s is %T", key, value)
	return out
}

func TestApplyDefinedProfiles_AppliesDefinedAndReportsUndefinedInOrder(t *testing.T) {
	cfg := boot.NewConfig(
		boot.WithSection("logger", map[string]any{"level": "info"}),
		boot.WithSection("profiles", map[string]any{
			"local.workspace.replacements.acme/app": ".",
			"debug.logger.level":                    "debug",
		}),
	)

	resolved, undefined, err := ApplyDefinedProfiles(cfg, []string{"pg", "local", "cloud", "debug"})
	require.NoError(t, err)
	require.Equal(t, []string{"pg", "cloud"}, undefined)
	require.Equal(t, ".", resolved.GetString("workspace.replacements.acme/app", ""))
	require.Equal(t, "debug", resolved.GetString("logger.level", ""))
	require.Empty(t, resolved.Sub("profiles").Keys())
}

func TestApplyDefinedProfiles_PreservesSelectionOrder(t *testing.T) {
	cfg := boot.NewConfig(boot.WithSection("profiles", map[string]any{
		"a.workspace.replacements.acme/app": "./a",
		"b.workspace.replacements.acme/app": "./b",
	}))

	resolved, undefined, err := ApplyDefinedProfiles(cfg, []string{"b", "a"})
	require.NoError(t, err)
	require.Empty(t, undefined)
	require.Equal(t, "./a", resolved.GetString("workspace.replacements.acme/app", ""))
}

func TestApplyProfiles_RejectsUndefinedNameAfterDefinedOnes(t *testing.T) {
	cfg := boot.NewConfig(boot.WithSection("profiles", map[string]any{
		"dev.vars.port": 8085,
	}))

	_, err := ApplyProfiles(cfg, []string{"dev", "prod"})
	require.Error(t, err)
	require.Contains(t, err.Error(), `profile "prod" not found`)
}

func TestResolveVariablesIn_ResolvesOnlyNamedSections(t *testing.T) {
	cfg := boot.NewConfig(
		boot.WithSection("vars", map[string]any{"module_root": "../modules"}),
		boot.WithSection("workspace", map[string]any{
			"replacements.acme/app": "${module_root}/app",
		}),
		boot.WithSection("override", map[string]any{
			"app:gateway:addr": ":${port}",
		}),
	)

	resolved, err := ResolveVariablesIn(cfg, "workspace")
	require.NoError(t, err)
	require.Equal(t, "../modules/app", resolved.GetString("workspace.replacements.acme/app", ""))
	require.Equal(t, ":${port}", resolved.GetString("override.app:gateway:addr", ""))
}

func TestResolveVariablesIn_ReportsMissingVariableInNamedSection(t *testing.T) {
	cfg := boot.NewConfig(boot.WithSection("workspace", map[string]any{
		"replacements.acme/app": "${missing}/app",
	}))

	_, err := ResolveVariablesIn(cfg, "workspace")
	require.Error(t, err)
	require.Contains(t, err.Error(), `resolve workspace.replacements.acme/app`)
	require.Contains(t, err.Error(), `variable "missing" not found`)
}

func TestResolveVariables_ResolvesVarReferencesInDependencyOrder(t *testing.T) {
	vars := map[string]any{
		"host":       "localhost",
		"port":       9090,
		"public_url": "http://${host}:${port}",
		"api_url":    "${public_url}/api",
		"v0":         "base",
		"v1":         "${v0}-1",
		"v2":         "${v1}-2",
		"v3":         "${v2}-3",
		"v4":         "${v3}-4",
		"v5":         "${v4}-5",
		"v6":         "${v5}-6",
		"v7":         "${v6}-7",
		"v8":         "${v7}-8",
		"v9":         "${v8}-9",
	}
	cfg := boot.NewConfig(
		boot.WithSection("vars", vars),
		boot.WithSection("override", map[string]any{
			"app:url":   "${api_url}",
			"app:chain": "${v9}",
		}),
	)

	resolved, err := ResolveVariables(cfg)
	require.NoError(t, err)
	require.Equal(t, "http://localhost:9090", resolved.GetString("vars.public_url", ""))
	require.Equal(t, "http://localhost:9090/api", resolved.GetString("vars.api_url", ""))
	require.Equal(t, "http://localhost:9090/api", resolved.GetString("override.app:url", ""))
	require.Equal(t, "base-1-2-3-4-5-6-7-8-9", resolved.GetString("vars.v9", ""))
	require.Equal(t, "base-1-2-3-4-5-6-7-8-9", resolved.GetString("override.app:chain", ""))
}

func TestResolveVariables_ReportsCircularVarReference(t *testing.T) {
	cases := []struct {
		name  string
		vars  map[string]any
		names []string
	}{
		{
			name:  "self",
			vars:  map[string]any{"a": "${a}"},
			names: []string{"a"},
		},
		{
			name:  "pair",
			vars:  map[string]any{"a": "${b}", "b": "${a}"},
			names: []string{"a", "b"},
		},
		{
			name:  "triple",
			vars:  map[string]any{"a": "${b}", "b": "${c}", "c": "${a}"},
			names: []string{"a", "b", "c"},
		},
		{
			name:  "vars prefix",
			vars:  map[string]any{"a": "${vars.b}", "b": "${a}"},
			names: []string{"a", "b"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := boot.NewConfig(boot.WithSection("vars", tc.vars))
			_, err := ResolveVariables(cfg)
			require.Error(t, err)
			require.Contains(t, err.Error(), "circular variable reference")
			for _, name := range tc.names {
				require.Contains(t, err.Error(), name)
			}
		})
	}
}

func TestResolveVariablesIn_ExpandsReferencedVarsWithoutMutatingVars(t *testing.T) {
	cfg := boot.NewConfig(
		boot.WithSection("vars", map[string]any{
			"host":        "localhost",
			"public_url":  "http://${host}:9090",
			"api_url":     "${public_url}/api",
			"pack_only_x": "${defined_in_pack}",
		}),
		boot.WithSection("workspace", map[string]any{
			"endpoint": "${api_url}",
		}),
	)

	resolved, err := ResolveVariablesIn(cfg, "workspace")
	require.NoError(t, err)
	require.Equal(t, "http://localhost:9090/api", resolved.GetString("workspace.endpoint", ""))
	require.Equal(t, "${public_url}/api", resolved.GetString("vars.api_url", ""))
	require.Equal(t, "${defined_in_pack}", resolved.GetString("vars.pack_only_x", ""))
}
