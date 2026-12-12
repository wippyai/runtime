// SPDX-License-Identifier: MPL-2.0

package loader

import (
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/stretchr/testify/require"
	"github.com/wippyai/runtime/api/attrs"
	ctxapi "github.com/wippyai/runtime/api/context"
	"github.com/wippyai/runtime/api/payload"
	"github.com/wippyai/runtime/api/registry"
	"github.com/wippyai/runtime/boot/loader/interpolate"
	tr "github.com/wippyai/runtime/system/payload"
	jsoncodec "github.com/wippyai/runtime/system/payload/json"
	"github.com/wippyai/runtime/system/payload/yaml"
)

// TestSuite holds common test setup and utilities
type TestSuite struct {
	transcoder payload.Transcoder
	processor  *EntryProcessor
	validator  *EntryValidator
}

// NewTestSuite creates a new test suite with common setup
func NewTestSuite() *TestSuite {
	transcoder := tr.NewTranscoder()
	jsoncodec.Register(transcoder)
	yaml.Register(transcoder)

	return &TestSuite{
		transcoder: transcoder,
		processor:  NewEntryProcessor(transcoder),
		validator:  NewEntryValidator(),
	}
}

// TestExtractDependenciesToEntries tests the main extraction functionality
func TestExtractDependenciesToEntries(t *testing.T) {
	suite := NewTestSuite()

	tests := []struct {
		name    string
		input   string
		format  payload.Format
		want    []registry.Entry
		wantErr bool
	}{
		{
			name: "single entry case",
			input: `{
				"namespace": "test",
				"name": "single-entry",
				"kind": "service",
				"meta": {
					"version": "1.0",
					"tags": ["test", "service"]
				},
				"url": "http://example.com",
				"port": 8080
			}`,
			format: payload.JSON,
			want: []registry.Entry{
				{
					ID: registry.ID{
						NS:   "test",
						Name: "single-entry",
					},
					Kind: "service",
					Meta: attrs.Bag{
						"version": "1.0",
						"tags":    []any{"test", "service"},
					},
					Data: payload.New(map[string]any{
						"namespace": "test",
						"name":      "single-entry",
						"kind":      "service",
						"meta": map[string]any{
							"version": "1.0",
							"tags":    []any{"test", "service"},
						},
						"url":  "http://example.com",
						"port": float64(8080),
					}),
				},
			},
			wantErr: false,
		},
		{
			name: "batch entries case",
			input: `{
				"namespace": "test",
				"meta": {
					"shared": "value"
				},
				"entries": [
					{
						"name": "entry1",
						"kind": "service",
						"meta": {
							"version": "1.0"
						},
						"data": {
							"url": "http://example1.com"
						}
					},
					{
						"name": "entry2",
						"kind": "endpoint",
						"meta": {
							"version": "2.0"
						},
						"data": {
							"path": "/api/v2"
						}
					}
				]
			}`,
			format: payload.JSON,
			want: []registry.Entry{
				{
					ID: registry.ID{
						NS:   "test",
						Name: "entry1",
					},
					Kind: "service",
					Meta: attrs.Bag{
						"version": "1.0",
						"shared":  "value",
					},
					Data: payload.New(map[string]any{
						"name": "entry1",
						"kind": "service",
						"meta": map[string]any{
							"version": "1.0",
							"shared":  "value",
						},
						"data": map[string]any{
							"url": "http://example1.com",
						},
					}),
				},
				{
					ID: registry.ID{
						NS:   "test",
						Name: "entry2",
					},
					Kind: "endpoint",
					Meta: attrs.Bag{
						"version": "2.0",
						"shared":  "value",
					},
					Data: payload.New(map[string]any{
						"name": "entry2",
						"kind": "endpoint",
						"meta": map[string]any{
							"version": "2.0",
							"shared":  "value",
						},
						"data": map[string]any{
							"path": "/api/v2",
						},
					}),
				},
			},
			wantErr: false,
		},
		{
			name: "missing namespace",
			input: `{
				"name": "test",
				"kind": "service"
			}`,
			format:  payload.JSON,
			want:    []registry.Entry{},
			wantErr: false,
		},
		{
			name:    "non-manifest top-level array is skipped",
			input:   `["3dm", "3ds", "7z"]`,
			format:  payload.JSON,
			want:    []registry.Entry{},
			wantErr: false,
		},
		{
			name: "non-manifest package json is skipped",
			input: `{
				"name": "binary-extensions",
				"version": "2.3.0",
				"type": "module",
				"exports": {
					".": "./index.js"
				}
			}`,
			format:  payload.JSON,
			want:    []registry.Entry{},
			wantErr: false,
		},
		{
			name: "entry with missing required fields",
			input: `{
				"namespace": "test",
				"entries": [
					{
						"data": {"url": "http://example.com"}
					}
				]
			}`,
			format:  payload.JSON,
			want:    nil,
			wantErr: true,
		},
		{
			name: "manifest-shaped file with invalid entries still errors",
			input: `{
				"namespace": "test",
				"entries": ["not an entry"]
			}`,
			format:  payload.JSON,
			want:    nil,
			wantErr: true,
		},
		{
			name: "empty entries array",
			input: `{
				"namespace": "test",
				"entries": []
			}`,
			format:  payload.JSON,
			want:    []registry.Entry{},
			wantErr: false,
		},
		{
			name: "YAML format test",
			input: `
namespace: test-yaml
entries:
 - name: service1
   kind: service
   meta:
     version: "1.0"
   config:
     port: 8080
 - name: service2
   kind: service
   meta:
     version: "2.0"
   config:
     port: 8081
`,
			format: payload.YAML,
			want: []registry.Entry{
				{
					ID: registry.ID{
						NS:   "test-yaml",
						Name: "service1",
					},
					Kind: "service",
					Meta: attrs.Bag{
						"version": "1.0",
					},
					Data: payload.New(map[string]any{
						"name": "service1",
						"kind": "service",
						"meta": map[string]any{
							"version": "1.0",
						},
						"config": map[string]any{
							"port": 8080,
						},
					}),
				},
				{
					ID: registry.ID{
						NS:   "test-yaml",
						Name: "service2",
					},
					Kind: "service",
					Meta: attrs.Bag{
						"version": "2.0",
					},
					Data: payload.New(map[string]any{
						"name": "service2",
						"kind": "service",
						"meta": map[string]any{
							"version": "2.0",
						},
						"config": map[string]any{
							"port": 8081,
						},
					}),
				},
			},
			wantErr: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := payload.NewPayload([]byte(tt.input), tt.format)

			got, err := suite.processor.ExtractDependenciesToEntries(ctxapi.NewRootContext(), p)
			if (err != nil) != tt.wantErr {
				t.Errorf("ExtractDependenciesToEntries() error = %v, wantErr %v", err, tt.wantErr)
				return
			}

			if !tt.wantErr {
				assertEntriesEqual(t, got, tt.want)
			}
		})
	}
}

func TestLoader_LoadFSRejectsMalformedIndexEntry(t *testing.T) {
	suite := NewTestSuite()
	ldr := NewLoader(suite.transcoder, nil, interpolate.NewEntryInterpolator(suite.transcoder))
	fsys := fstest.MapFS{
		"_index.yaml": &fstest.MapFile{Data: []byte(`version: "1.0"
namespace: app
entries:
  - name: ok
    kind: service
  - name: broken
`)},
	}

	_, err := ldr.LoadFS(ctxapi.NewRootContext(), fsys)
	require.Error(t, err)
	require.Contains(t, err.Error(), "_index.yaml")
	require.Contains(t, err.Error(), "broken")
	require.True(t, strings.Contains(err.Error(), "kind"), "error should name the rejected field: %v", err)
}

func TestLoader_LoadFSSkipsMalformedNonManifestAsset(t *testing.T) {
	suite := NewTestSuite()
	ldr := NewLoader(suite.transcoder, nil, interpolate.NewEntryInterpolator(suite.transcoder))
	fsys := fstest.MapFS{
		"_index.yaml": &fstest.MapFile{Data: []byte(`version: "1.0"
namespace: app
entries:
  - name: ok
    kind: service
`)},
		"ui/node_modules/es-errors/tsconfig.json": &fstest.MapFile{Data: []byte(`{
  "extends": "./tsconfig.base.json",
  // JSONC comments are valid for tsconfig, but not for Wippy manifests.
  "compilerOptions": {}
}`)},
	}

	entries, err := ldr.LoadFS(ctxapi.NewRootContext(), fsys)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	require.Equal(t, "app:ok", entries[0].ID.String())
}

func TestLoader_LoadFileSkipsMalformedNonManifestAsset(t *testing.T) {
	suite := NewTestSuite()
	ldr := NewLoader(suite.transcoder, nil, interpolate.NewEntryInterpolator(suite.transcoder))
	fsys := fstest.MapFS{
		"ui/node_modules/es-errors/tsconfig.json": &fstest.MapFile{Data: []byte(`{
  "extends": "./tsconfig.base.json",
  // JSONC comments are valid for tsconfig, but not for Wippy manifests.
  "compilerOptions": {}
}`)},
	}

	entries, err := ldr.LoadFile(ctxapi.NewRootContext(), fsys, "ui/node_modules/es-errors/tsconfig.json")
	require.NoError(t, err)
	require.Empty(t, entries)
}

// TestEntryProcessor tests the EntryProcessor functionality
func TestEntryProcessor(t *testing.T) {
	suite := NewTestSuite()

	t.Run("NewEntryProcessor", func(t *testing.T) {
		processor := NewEntryProcessor(suite.transcoder)
		require.NotNil(t, processor, "NewEntryProcessor returned nil")
		if processor.transcoder != suite.transcoder {
			t.Error("transcoder not set correctly")
		}
		if processor.validator == nil {
			t.Error("validator not initialized")
		}
	})

	t.Run("ProcessBatchEntries", func(t *testing.T) {
		content := &FileContent{
			Namespace: "test",
			Meta: attrs.Bag{
				"shared": "value",
			},
			RawEntries: []map[string]any{
				{
					"name": "test-entry",
					"kind": "service",
					"meta": map[string]any{
						"version": "1.0",
					},
				},
			},
		}

		entries, err := suite.processor.processBatchEntries(ctxapi.NewRootContext(), content)
		if err != nil {
			t.Fatalf("processBatchEntries failed: %v", err)
		}

		if len(entries) != 1 {
			t.Fatalf("expected 1 entry, got %d", len(entries))
		}

		entry := entries[0]
		if entry.ID.NS != "test" {
			t.Errorf("expected namespace 'test', got '%s'", entry.ID.NS)
		}
		if entry.ID.Name != "test-entry" {
			t.Errorf("expected name 'test-entry', got '%s'", entry.ID.Name)
		}
		if entry.Kind != "service" {
			t.Errorf("expected kind 'service', got '%s'", entry.Kind)
		}
	})

	t.Run("ProcessSingleEntry", func(t *testing.T) {
		content := &FileContent{
			Namespace: "test",
			Name:      "single-entry",
			Kind:      "service",
			Meta: attrs.Bag{
				"version": "1.0",
			},
			Data: map[string]any{
				"url":  "http://example.com",
				"port": 8080,
			},
		}

		entry, err := suite.processor.processSingleEntry(ctxapi.NewRootContext(), content, map[string]any{"data": content.Data})
		if err != nil {
			t.Fatalf("processSingleEntry failed: %v", err)
		}

		require.NotNil(t, entry, "expected non-nil entry")

		if entry.ID.NS != "test" {
			t.Errorf("expected namespace 'test', got '%s'", entry.ID.NS)
		}
		if entry.ID.Name != "single-entry" {
			t.Errorf("expected name 'single-entry', got '%s'", entry.ID.Name)
		}
		if entry.Kind != "service" {
			t.Errorf("expected kind 'service', got '%s'", entry.Kind)
		}
	})
}

// TestEntryValidator tests the EntryValidator functionality
func TestEntryValidator(t *testing.T) {
	suite := NewTestSuite()

	t.Run("ValidateFileContent", func(t *testing.T) {
		tests := []struct {
			content *FileContent
			name    string
			wantErr bool
		}{
			{
				name: "valid content",
				content: &FileContent{
					Namespace: "test",
					Name:      "test-entry",
					Kind:      "service",
				},
				wantErr: false,
			},
			{
				name:    "nil content",
				content: nil,
				wantErr: true,
			},
			{
				name: "empty namespace",
				content: &FileContent{
					Namespace: "",
					Name:      "test-entry",
					Kind:      "service",
				},
				wantErr: true,
			},
			{
				name: "whitespace namespace",
				content: &FileContent{
					Namespace: "   ",
					Name:      "test-entry",
					Kind:      "service",
				},
				wantErr: true,
			},
			{
				name: "no entries or single entry",
				content: &FileContent{
					Namespace: "test",
				},
				wantErr: true,
			},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				err := suite.validator.ValidateFileContent(tt.content)
				if (err != nil) != tt.wantErr {
					t.Errorf("ValidateFileContent() error = %v, wantErr %v", err, tt.wantErr)
				}
			})
		}
	})

	t.Run("ValidateRawEntry", func(t *testing.T) {
		tests := []struct {
			rawEntry map[string]any
			name     string
			index    int
			wantErr  bool
		}{
			{
				name: "valid entry",
				rawEntry: map[string]any{
					"name": "test-entry",
					"kind": "service",
				},
				index:   0,
				wantErr: false,
			},
			{
				name:     "nil entry",
				rawEntry: nil,
				index:    0,
				wantErr:  true,
			},
			{
				name: "missing name",
				rawEntry: map[string]any{
					"kind": "service",
				},
				index:   0,
				wantErr: true,
			},
			{
				name: "empty name",
				rawEntry: map[string]any{
					"name": "",
					"kind": "service",
				},
				index:   0,
				wantErr: true,
			},
			{
				name: "whitespace name",
				rawEntry: map[string]any{
					"name": "   ",
					"kind": "service",
				},
				index:   0,
				wantErr: true,
			},
			{
				name: "missing kind",
				rawEntry: map[string]any{
					"name": "test-entry",
				},
				index:   0,
				wantErr: true,
			},
			{
				name: "empty kind",
				rawEntry: map[string]any{
					"name": "test-entry",
					"kind": "",
				},
				index:   0,
				wantErr: true,
			},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				err := suite.validator.ValidateRawEntry(tt.rawEntry, tt.index)
				if (err != nil) != tt.wantErr {
					t.Errorf("ValidateRawEntry() error = %v, wantErr %v", err, tt.wantErr)
				}
			})
		}
	})

	t.Run("ValidateSingleEntry", func(t *testing.T) {
		tests := []struct {
			content *FileContent
			name    string
			wantErr bool
		}{
			{
				name: "valid single entry",
				content: &FileContent{
					Name: "test-entry",
					Kind: "service",
				},
				wantErr: false,
			},
			{
				name: "missing name",
				content: &FileContent{
					Kind: "service",
				},
				wantErr: true,
			},
			{
				name: "empty name",
				content: &FileContent{
					Name: "",
					Kind: "service",
				},
				wantErr: true,
			},
			{
				name: "missing kind",
				content: &FileContent{
					Name: "test-entry",
				},
				wantErr: true,
			},
			{
				name: "empty kind",
				content: &FileContent{
					Name: "test-entry",
					Kind: "",
				},
				wantErr: true,
			},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				err := suite.validator.ValidateSingleEntry(tt.content)
				if (err != nil) != tt.wantErr {
					t.Errorf("ValidateSingleEntry() error = %v, wantErr %v", err, tt.wantErr)
				}
			})
		}
	})
}

// TestErrorTypes tests the custom error types
func TestErrorTypes(t *testing.T) {
	t.Run("ValidationError", func(t *testing.T) {
		err := &ValidationError{
			Field:   "name",
			Message: "required field",
			Index:   0,
		}
		expected := "entry[0].name: required field"
		if err.Error() != expected {
			t.Errorf("ValidationError.Error() = %v, want %v", err.Error(), expected)
		}

		errNoIndex := &ValidationError{
			Field:   "namespace",
			Message: "required field",
			Index:   -1,
		}
		expectedNoIndex := "namespace: required field"
		if errNoIndex.Error() != expectedNoIndex {
			t.Errorf("ValidationError.Error() = %v, want %v", errNoIndex.Error(), expectedNoIndex)
		}
	})

	t.Run("ProcessingError", func(t *testing.T) {
		originalErr := fmt.Errorf("original error")
		err := &ProcessingError{
			Operation: "test",
			EntryID:   "test-entry",
			Err:       originalErr,
		}
		expected := "processing error in test for entry test-entry: original error"
		if err.Error() != expected {
			t.Errorf("ProcessingError.Error() = %v, want %v", err.Error(), expected)
		}

		if !errors.Is(errors.Unwrap(err), originalErr) {
			t.Errorf("errors.Unwrap(ProcessingError) = %v, want %v", errors.Unwrap(err), originalErr)
		}
	})
}

// TestMergeMeta tests the metadata merging functionality
func TestMergeMeta(t *testing.T) {
	suite := NewTestSuite()

	tests := []struct {
		base     attrs.Bag
		override attrs.Bag
		want     attrs.Bag
		name     string
	}{
		{
			name: "override string slices",
			base: attrs.Bag{
				"tags":    []string{"base1", "base2"},
				"version": "1.0",
			},
			override: attrs.Bag{
				"tags": []string{"override1", "base1"},
				"env":  "prod",
			},
			want: attrs.Bag{
				"tags":    []string{"override1", "base1"}, // Override completely
				"version": "1.0",
				"env":     "prod",
			},
		},
		{
			name: "merge with nil values",
			base: attrs.Bag{
				"key": "value",
			},
			override: nil,
			want: attrs.Bag{
				"key": "value",
			},
		},
		{
			name: "merge empty override",
			base: nil,
			override: attrs.Bag{
				"key": "value",
			},
			want: attrs.Bag{
				"key": "value",
			},
		},
		{
			name: "merge with interface slices",
			base: attrs.Bag{
				"tags": []any{"base1", "base2"},
			},
			override: attrs.Bag{
				"tags": []any{"override1"},
			},
			want: attrs.Bag{
				"tags": []any{"override1"}, // Notify replacement
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := suite.processor.mergeMetadata(tt.base, tt.override)
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("mergeMetadata() = %v, want %v", got, tt.want)
			}
		})
	}
}

// TestLegacyFunctions tests backward compatibility functions
func TestLegacyFunctions(t *testing.T) {
	suite := NewTestSuite()

	t.Run("Legacy ExtractDependenciesToEntries", func(t *testing.T) {
		input := `{
			"namespace": "test",
			"name": "legacy-test",
			"kind": "service",
			"meta": {
				"version": "1.0"
			}
		}`
		p := payload.NewPayload([]byte(input), payload.JSON)

		entries, err := ExtractDependenciesToEntries(p, suite.transcoder)
		if err != nil {
			t.Fatalf("Legacy ExtractDependenciesToEntries failed: %v", err)
		}

		if len(entries) != 1 {
			t.Fatalf("expected 1 entry, got %d", len(entries))
		}

		entry := entries[0]
		if entry.ID.Name != "legacy-test" {
			t.Errorf("expected name 'legacy-test', got '%s'", entry.ID.Name)
		}
	})

	t.Run("Legacy mergeMeta", func(t *testing.T) {
		base := attrs.Bag{"key": "value"}
		override := attrs.Bag{"key": "override"}

		processor := NewEntryProcessor(nil)
		result := processor.mergeMetadata(base, override)
		if result["key"] != "override" {
			t.Errorf("expected 'override', got '%v'", result["key"])
		}
	})
}

// Helper functions

// assertEntriesEqual compares two slices of entries for equality
func assertEntriesEqual(t *testing.T, got, want []registry.Entry) {
	t.Helper()

	if len(got) != len(want) {
		t.Errorf("ExtractDependenciesToEntries() got %d entries, want %d", len(got), len(want))
		// Debug output
		for i, entry := range got {
			t.Logf("Got entry[%d]: ID=%v, Kind=%s", i, entry.ID, entry.Kind)
		}
		return
	}

	for i := range got {
		// Check ID (compare NS and Name only, ignore cached str field)
		if got[i].ID.NS != want[i].ID.NS || got[i].ID.Name != want[i].ID.Name {
			t.Errorf("Entry[%d].ID = %v, want %v", i, got[i].ID, want[i].ID)
		}

		// Check Kind
		if got[i].Kind != want[i].Kind {
			t.Errorf("Entry[%d].Kind = %v, want %v", i, got[i].Kind, want[i].Kind)
		}

		// Check Meta
		if !reflect.DeepEqual(got[i].Meta, want[i].Meta) {
			t.Errorf("Entry[%d].Meta = %+v, want %+v", i, got[i].Meta, want[i].Meta)
		}

		// For Data, check that it's not nil
		if got[i].Data == nil {
			t.Errorf("Entry[%d].Data is nil", i)
			continue
		}
	}
}
