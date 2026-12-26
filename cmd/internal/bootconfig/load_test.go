// SPDX-License-Identifier: MPL-2.0

package bootconfig

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFlattenMap(t *testing.T) {
	t.Run("flattens single level", func(t *testing.T) {
		input := map[string]any{
			"key1": "value1",
			"key2": 42,
		}

		result := flattenMap(input, "")

		assert.Equal(t, "value1", result["key1"])
		assert.Equal(t, 42, result["key2"])
		assert.Len(t, result, 2)
	})

	t.Run("flattens nested maps", func(t *testing.T) {
		input := map[string]any{
			"top": map[string]any{
				"middle": map[string]any{
					"bottom": "value",
				},
			},
		}

		result := flattenMap(input, "")

		assert.Equal(t, "value", result["top.middle.bottom"])
		assert.Len(t, result, 1)
	})

	t.Run("flattens mixed structure", func(t *testing.T) {
		input := map[string]any{
			"simple": "value",
			"nested": map[string]any{
				"enabled": true,
				"count":   10,
			},
			"deep": map[string]any{
				"level1": map[string]any{
					"level2": "deep_value",
				},
			},
		}

		result := flattenMap(input, "")

		assert.Equal(t, "value", result["simple"])
		assert.Equal(t, true, result["nested.enabled"])
		assert.Equal(t, 10, result["nested.count"])
		assert.Equal(t, "deep_value", result["deep.level1.level2"])
		assert.Len(t, result, 4)
	})

	t.Run("handles map[any]any from yaml", func(t *testing.T) {
		input := map[string]any{
			"section": map[any]any{
				"key":   "value",
				"count": 42,
			},
		}

		result := flattenMap(input, "")

		assert.Equal(t, "value", result["section.key"])
		assert.Equal(t, 42, result["section.count"])
		assert.Len(t, result, 2)
	})

	t.Run("applies prefix", func(t *testing.T) {
		input := map[string]any{
			"key": "value",
		}

		result := flattenMap(input, "prefix")

		assert.Equal(t, "value", result["prefix.key"])
		assert.Len(t, result, 1)
	})
}

func TestLoad(t *testing.T) {
	t.Run("loads valid nested config", func(t *testing.T) {
		yamlContent := `version: "1.0"
metrics:
  buffer:
    size: 10000
  interceptor:
    enabled: true
prometheus:
  enabled: true
  address: localhost:9097
`
		tmpDir := t.TempDir()
		configPath := filepath.Join(tmpDir, "test.yaml")
		err := os.WriteFile(configPath, []byte(yamlContent), 0600)
		require.NoError(t, err)

		cfg, err := Load(configPath)
		require.NoError(t, err)
		require.NotNil(t, cfg)

		metricsCfg := cfg.Sub("metrics")
		require.NotNil(t, metricsCfg)

		assert.Equal(t, 10000, metricsCfg.GetInt("buffer.size", 0))
		assert.Equal(t, true, metricsCfg.GetBool("interceptor.enabled", false))

		promCfg := cfg.Sub("prometheus")
		require.NotNil(t, promCfg)

		assert.Equal(t, true, promCfg.GetBool("enabled", false))
		assert.Equal(t, "localhost:9097", promCfg.GetString("address", ""))
	})

	t.Run("loads config with Sub() access", func(t *testing.T) {
		yamlContent := `version: "1.0"
supervisor:
  host:
    buffer_size: 2048
    worker_count: 32
`
		tmpDir := t.TempDir()
		configPath := filepath.Join(tmpDir, "test.yaml")
		err := os.WriteFile(configPath, []byte(yamlContent), 0600)
		require.NoError(t, err)

		cfg, err := Load(configPath)
		require.NoError(t, err)
		require.NotNil(t, cfg)

		supervisorCfg := cfg.Sub("supervisor")
		require.NotNil(t, supervisorCfg)

		assert.Equal(t, 2048, supervisorCfg.GetInt("host.buffer_size", 0))
		assert.Equal(t, 32, supervisorCfg.GetInt("host.worker_count", 0))
	})

	t.Run("returns nil for missing file", func(t *testing.T) {
		cfg, err := Load("/nonexistent/path.yaml")
		assert.NoError(t, err)
		assert.Nil(t, cfg)
	})

	t.Run("returns nil for empty path", func(t *testing.T) {
		cfg, err := Load("")
		assert.NoError(t, err)
		assert.Nil(t, cfg)
	})

	t.Run("returns error for missing version", func(t *testing.T) {
		yamlContent := `metrics:
  enabled: true
`
		tmpDir := t.TempDir()
		configPath := filepath.Join(tmpDir, "test.yaml")
		err := os.WriteFile(configPath, []byte(yamlContent), 0600)
		require.NoError(t, err)

		cfg, err := Load(configPath)
		assert.Error(t, err)
		assert.Nil(t, cfg)
		assert.Contains(t, err.Error(), "missing version field")
	})

	t.Run("returns error for unsupported version", func(t *testing.T) {
		yamlContent := `version: "2.0"
metrics:
  enabled: true
`
		tmpDir := t.TempDir()
		configPath := filepath.Join(tmpDir, "test.yaml")
		err := os.WriteFile(configPath, []byte(yamlContent), 0600)
		require.NoError(t, err)

		cfg, err := Load(configPath)
		assert.Error(t, err)
		assert.Nil(t, cfg)
		assert.Contains(t, err.Error(), "unsupported version")
	})

	t.Run("returns error for invalid yaml", func(t *testing.T) {
		yamlContent := `version: "1.0"
metrics:
  enabled: [invalid yaml structure
`
		tmpDir := t.TempDir()
		configPath := filepath.Join(tmpDir, "test.yaml")
		err := os.WriteFile(configPath, []byte(yamlContent), 0600)
		require.NoError(t, err)

		cfg, err := Load(configPath)
		assert.Error(t, err)
		assert.Nil(t, cfg)
		assert.Contains(t, err.Error(), "failed to parse YAML")
	})

	t.Run("expands scoped OS environment references", func(t *testing.T) {
		t.Setenv("WIPPY_TEST_HISTORY_DSN", "postgres://user:pass@localhost/wippy?sslmode=disable")
		yamlContent := `version: "1.0"
registry:
  enable_history: true
  history_type: postgres
  history_dsn: ${env:WIPPY_TEST_HISTORY_DSN}
  history_schema: wippy_registry
`
		tmpDir := t.TempDir()
		configPath := filepath.Join(tmpDir, "test.yaml")
		err := os.WriteFile(configPath, []byte(yamlContent), 0600)
		require.NoError(t, err)

		cfg, err := Load(configPath)
		require.NoError(t, err)
		require.NotNil(t, cfg)

		registryCfg := cfg.Sub("registry")
		assert.Equal(t, "postgres://user:pass@localhost/wippy?sslmode=disable", registryCfg.GetString("history_dsn", ""))
		assert.Equal(t, "wippy_registry", registryCfg.GetString("history_schema", ""))
	})

	t.Run("publish load never reads the publisher environment", func(t *testing.T) {
		t.Setenv("WIPPY_TEST_PUBLISH_SECRET", "must-not-enter-pack-metadata")
		yamlContent := `version: "1.0"
registry:
  history_dsn: ${env:WIPPY_TEST_PUBLISH_SECRET}
`
		tmpDir := t.TempDir()
		configPath := filepath.Join(tmpDir, "test.yaml")
		require.NoError(t, os.WriteFile(configPath, []byte(yamlContent), 0o600))

		cfg, err := LoadForPublish(configPath)
		require.NoError(t, err)
		require.NotNil(t, cfg)
		assert.Equal(t, "${env:WIPPY_TEST_PUBLISH_SECRET}", cfg.GetString("registry.history_dsn", ""))
	})

	t.Run("keeps profile variables for later profile resolution", func(t *testing.T) {
		yamlContent := `version: "1.0"
vars:
  port: "18085"
profiles:
  dev:
    gateway:
      addr: ":${port}"
`
		tmpDir := t.TempDir()
		configPath := filepath.Join(tmpDir, "test.yaml")
		err := os.WriteFile(configPath, []byte(yamlContent), 0600)
		require.NoError(t, err)

		cfg, err := Load(configPath)
		require.NoError(t, err)
		require.NotNil(t, cfg)

		profilesCfg := cfg.Sub("profiles")
		assert.Equal(t, ":${port}", profilesCfg.GetString("dev.gateway.addr", ""))
	})

	t.Run("returns error for missing scoped OS environment reference", func(t *testing.T) {
		yamlContent := `version: "1.0"
registry:
  history_dsn: ${env:WIPPY_TEST_MISSING_DSN}
`
		tmpDir := t.TempDir()
		configPath := filepath.Join(tmpDir, "test.yaml")
		err := os.WriteFile(configPath, []byte(yamlContent), 0600)
		require.NoError(t, err)

		cfg, err := Load(configPath)
		require.Error(t, err)
		assert.Nil(t, cfg)
		assert.Contains(t, err.Error(), "WIPPY_TEST_MISSING_DSN")
	})
}

func TestLoadFilesMergesInOrder(t *testing.T) {
	tmpDir := t.TempDir()
	basePath := filepath.Join(tmpDir, "base.yaml")
	devPath := filepath.Join(tmpDir, "dev.yaml")
	workspacePath := filepath.Join(tmpDir, "workspace.yaml")
	require.NoError(t, os.WriteFile(basePath, []byte(`version: "1.0"
logger:
  level: info
  encoding: json
network:
  name: shared
profiles:
  dev:
    logger:
      encoding: console
`), 0o600))
	require.NoError(t, os.WriteFile(devPath, []byte(`version: "1.0"
logger:
  level: debug
network:
  bind: 127.0.0.1
profiles:
  dev:
    network:
      name: docker
`), 0o600))
	require.NoError(t, os.WriteFile(workspacePath, []byte(`version: "1.0"
workspace:
  replacements:
    acme/http: ../http
profiles:
  dev:
    logger:
      level: trace
`), 0o600))

	cfg, err := LoadFiles([]string{basePath, devPath, workspacePath})
	require.NoError(t, err)
	require.Equal(t, "debug", cfg.GetString("logger.level", ""))
	require.Equal(t, "json", cfg.GetString("logger.encoding", ""))
	require.Equal(t, "shared", cfg.GetString("network.name", ""))
	require.Equal(t, "127.0.0.1", cfg.GetString("network.bind", ""))
	require.Equal(t, "../http", cfg.GetString("workspace.replacements.acme/http", ""))
	require.Equal(t, "console", cfg.GetString("profiles.dev.logger.encoding", ""))
	require.Equal(t, "trace", cfg.GetString("profiles.dev.logger.level", ""))
	require.Equal(t, "docker", cfg.GetString("profiles.dev.network.name", ""))
}

func TestLoadFilesRequiresEveryPath(t *testing.T) {
	tmpDir := t.TempDir()
	basePath := filepath.Join(tmpDir, "base.yaml")
	missingPath := filepath.Join(tmpDir, "missing.yaml")
	require.NoError(t, os.WriteFile(basePath, []byte("version: \"1.0\"\n"), 0o600))

	cfg, err := LoadFiles([]string{basePath, missingPath})
	require.Error(t, err)
	require.ErrorContains(t, err, missingPath)
	require.ErrorContains(t, err, "failed to read config file")
	require.Nil(t, cfg)
}

func TestLoadFilesIdentifiesInvalidFile(t *testing.T) {
	tmpDir := t.TempDir()
	basePath := filepath.Join(tmpDir, "base.yaml")
	invalidPath := filepath.Join(tmpDir, "invalid.yaml")
	require.NoError(t, os.WriteFile(basePath, []byte("version: \"1.0\"\n"), 0o600))
	require.NoError(t, os.WriteFile(invalidPath, []byte("logger:\n  level: debug\n"), 0o600))

	cfg, err := LoadFiles([]string{basePath, invalidPath})
	require.ErrorContains(t, err, invalidPath)
	require.ErrorContains(t, err, "missing version field")
	require.Nil(t, cfg)
}

func TestLoadFilesEmpty(t *testing.T) {
	cfg, err := LoadFiles(nil)
	require.NoError(t, err)
	require.Nil(t, cfg)
}

func TestLoadFilesRejectsEmptyExplicitPath(t *testing.T) {
	cfg, err := LoadFiles([]string{""})
	require.ErrorContains(t, err, "path is empty")
	require.Nil(t, cfg)
}

func TestBuildBootConfig(t *testing.T) {
	t.Run("builds config from flat sections", func(t *testing.T) {
		sections := map[string]map[string]any{
			"metrics": {
				"enabled": true,
				"size":    100,
			},
		}

		cfg, err := buildBootConfig(sections)
		require.NoError(t, err)
		require.NotNil(t, cfg)

		metricsCfg := cfg.Sub("metrics")
		assert.Equal(t, true, metricsCfg.GetBool("enabled", false))
		assert.Equal(t, 100, metricsCfg.GetInt("size", 0))
	})

	t.Run("builds config from nested sections", func(t *testing.T) {
		sections := map[string]map[string]any{
			"metrics": {
				"buffer": map[string]any{
					"size": 10000,
				},
				"interceptor": map[string]any{
					"enabled": true,
				},
			},
		}

		cfg, err := buildBootConfig(sections)
		require.NoError(t, err)
		require.NotNil(t, cfg)

		metricsCfg := cfg.Sub("metrics")
		assert.Equal(t, 10000, metricsCfg.GetInt("buffer.size", 0))
		assert.Equal(t, true, metricsCfg.GetBool("interceptor.enabled", false))
	})

	t.Run("skips version section", func(t *testing.T) {
		sections := map[string]map[string]any{
			"version": {
				"value": "1.0",
			},
			"metrics": {
				"enabled": true,
			},
		}

		cfg, err := buildBootConfig(sections)
		require.NoError(t, err)
		require.NotNil(t, cfg)

		versionCfg := cfg.Sub("version")
		assert.Len(t, versionCfg.Keys(), 0)
	})

	t.Run("returns nil for empty sections", func(t *testing.T) {
		sections := map[string]map[string]any{}

		cfg, err := buildBootConfig(sections)
		require.NoError(t, err)
		assert.Nil(t, cfg)
	})
}

func TestEvalCacheYAML(t *testing.T) {
	path := filepath.Join(t.TempDir(), "boot.yaml")
	require.NoError(t, os.WriteFile(path, []byte(`version: "1.0"
lua:
  eval:
    cache_size: 37
    cache_max_bytes: 33554432
    cache_ttl: 5m
`), 0600))
	cfg, err := Load(path)
	require.NoError(t, err)
	section := cfg.Sub("lua")
	assert.Equal(t, 37, section.GetInt("eval.cache_size", 0))
	assert.Equal(t, 32<<20, section.GetInt("eval.cache_max_bytes", 0))
	assert.Equal(t, 5*time.Minute, section.GetDuration("eval.cache_ttl", 0))
}
