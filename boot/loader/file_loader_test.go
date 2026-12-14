// SPDX-License-Identifier: MPL-2.0

package loader

import (
	"errors"
	"io/fs"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/wippyai/runtime/api/payload"
	"go.uber.org/zap"
)

type faultFS struct {
	fs.FS
	openErr  error
	readErr  error
	openPath string
	readPath string
}

func (f faultFS) Open(name string) (fs.File, error) {
	if name == f.openPath {
		return nil, f.openErr
	}
	file, err := f.FS.Open(name)
	if err != nil {
		return nil, err
	}
	if name == f.readPath {
		return &faultReadFile{File: file, err: f.readErr}, nil
	}
	return file, nil
}

type faultReadFile struct {
	fs.File
	err error
}

func (f *faultReadFile) Read([]byte) (int, error) { return 0, f.err }

func TestB01LoadFSOpenFailureIsAtomic(t *testing.T) {
	cause := errors.New("injected open failure")
	fSys := faultFS{FS: fstest.MapFS{
		"a.json": &fstest.MapFile{Data: []byte(`{"ok":true}`)},
		"z.yaml": &fstest.MapFile{Data: []byte("ok: true")},
	}, openPath: "z.yaml", openErr: cause}

	got, err := NewFileLoader(zap.NewNop()).LoadFS(fSys)
	require.Error(t, err)
	require.Nil(t, got)
	require.True(t, errors.Is(err, cause), "error must preserve cause: %v", err)
	require.True(t, strings.Contains(err.Error(), "z.yaml"), "error must identify path: %v", err)
}

func TestB02LoadFSReadFailureIsAtomic(t *testing.T) {
	cause := errors.New("injected read failure")
	fSys := faultFS{FS: fstest.MapFS{
		"a.json": &fstest.MapFile{Data: []byte(`{"ok":true}`)},
		"z.yaml": &fstest.MapFile{Data: []byte("ok: true")},
	}, readPath: "z.yaml", readErr: cause}

	got, err := NewFileLoader(zap.NewNop()).LoadFS(fSys)
	require.Error(t, err)
	require.Nil(t, got)
	require.True(t, errors.Is(err, cause), "error must preserve cause: %v", err)
	require.Contains(t, err.Error(), "z.yaml")
}

func TestB03LoadDirUnreadableSupportedFile(t *testing.T) {
	cause := errors.New("unreadable manifest")
	fSys := faultFS{FS: fstest.MapFS{
		"dir/a.json": &fstest.MapFile{Data: []byte(`{"ok":true}`)},
		"dir/z.yml":  &fstest.MapFile{Data: []byte("ok: true")},
	}, readPath: "dir/z.yml", readErr: cause}

	got, err := NewFileLoader(zap.NewNop()).LoadDir(fSys, "dir")
	require.Error(t, err)
	require.Nil(t, got)
	require.True(t, errors.Is(err, cause), "error must preserve cause: %v", err)
	require.Contains(t, err.Error(), "dir/z.yml")
}

func TestB04NilLoggerLoaderFailure(t *testing.T) {
	cause := errors.New("injected open failure")
	fSys := faultFS{FS: fstest.MapFS{"bad.json": &fstest.MapFile{}}, openPath: "bad.json", openErr: cause}

	got, err := NewFileLoader(nil).LoadFS(fSys)
	require.Error(t, err)
	require.Nil(t, got)
	require.True(t, errors.Is(err, cause))
}

func TestFileLoader_SkipTemporalDirs(t *testing.T) {
	t.Setenv("SKIP_TEMPORAL_TESTS", "1")

	loader := NewFileLoader(zap.NewNop())
	fsys := fstest.MapFS{
		"test/temporal/case.yaml":  &fstest.MapFile{Data: []byte("k: v")},
		"test/_temporal/case.yaml": &fstest.MapFile{Data: []byte("k: v")},
		"test/other/case.yaml":     &fstest.MapFile{Data: []byte("k: v")},
	}

	results, err := loader.LoadFS(fsys)
	require.NoError(t, err)
	require.Len(t, results, 1)
	assert.Equal(t, "test/other/case.yaml", results[0].Source())
}

func TestFileLoader_SkipSQSDirs(t *testing.T) {
	t.Setenv("SKIP_SQS_TESTS", "1")

	loader := NewFileLoader(zap.NewNop())
	fsys := fstest.MapFS{
		"test/sqs/case.yaml":   &fstest.MapFile{Data: []byte("k: v")},
		"test/other/case.yaml": &fstest.MapFile{Data: []byte("k: v")},
	}

	results, err := loader.LoadFS(fsys)
	require.NoError(t, err)
	require.Len(t, results, 1)
	assert.Equal(t, "test/other/case.yaml", results[0].Source())
}

func TestFileLoader_SkipsNodeModules(t *testing.T) {
	loader := NewFileLoader(zap.NewNop())
	fsys := fstest.MapFS{
		"_index.yaml":                  &fstest.MapFile{Data: []byte("version: \"1.0\"\nnamespace: app\nentries: []\n")},
		"node_modules/pkg/config.json": &fstest.MapFile{Data: []byte(`{"name":"not-a-wippy-entry"}`)},
		"src/node_modules/pkg/x.yaml":  &fstest.MapFile{Data: []byte("not: loaded\n")},
	}

	results, err := loader.LoadFS(fsys)
	require.NoError(t, err)
	require.Len(t, results, 1)
	assert.Equal(t, "_index.yaml", results[0].Source())
}

func TestFileLoader(t *testing.T) {
	// Setup test dependencies
	logger := zap.NewNop()
	loader := NewFileLoader(logger)

	t.Run("LoadFile", func(t *testing.T) {
		testCases := []struct {
			name          string
			files         fstest.MapFS
			fileToLoad    string
			expectedError bool
		}{
			{
				name: "valid JSON file",
				files: fstest.MapFS{
					"config.json": &fstest.MapFile{Data: []byte(`{"key": "value"}`)},
				},
				fileToLoad:    "config.json",
				expectedError: false,
			},
			{
				name: "valid YAML file",
				files: fstest.MapFS{
					"config.yaml": &fstest.MapFile{Data: []byte("key: value")},
				},
				fileToLoad:    "config.yaml",
				expectedError: false,
			},
			{
				name: "valid YML file",
				files: fstest.MapFS{
					"config.yml": &fstest.MapFile{Data: []byte("key: value")},
				},
				fileToLoad:    "config.yml",
				expectedError: false,
			},
			{
				name: "unsupported file format",
				files: fstest.MapFS{
					"config.txt": &fstest.MapFile{Data: []byte("plain text")},
				},
				fileToLoad:    "config.txt",
				expectedError: true,
			},
			{
				name: "non-existent file",
				files: fstest.MapFS{
					"config.json": &fstest.MapFile{Data: []byte(`{"key": "value"}`)},
				},
				fileToLoad:    "nonexistent.json",
				expectedError: true,
			},
			{
				name: "invalid JSON content",
				files: fstest.MapFS{
					"invalid.json": &fstest.MapFile{Data: []byte(`{"key": invalid}`)},
				},
				fileToLoad:    "invalid.json",
				expectedError: false, // Raw content loading should succeed
			},
			{
				name: "invalid YAML content",
				files: fstest.MapFS{
					"invalid.yaml": &fstest.MapFile{Data: []byte("key: : invalid")},
				},
				fileToLoad:    "invalid.yaml",
				expectedError: false, // Raw content loading should succeed
			},
		}

		for _, tc := range testCases {
			t.Run(tc.name, func(t *testing.T) {
				// Use the in-memory filesystem
				fsys := tc.files

				// Load the test file
				result, err := loader.LoadFile(fsys, tc.fileToLoad)

				if tc.expectedError {
					require.Error(t, err)
					require.Nil(t, result)
				} else {
					require.NoError(t, err)
					require.NotNil(t, result)
					assert.Equal(t, tc.fileToLoad, result.Source())
					assert.NotNil(t, result.Data())
				}
			})
		}
	})

	t.Run("LoadFS", func(t *testing.T) {
		testCases := []struct {
			files         fstest.MapFS
			name          string
			expectedCount int
			expectedError bool
		}{
			{
				name: "mixed valid files",
				files: fstest.MapFS{
					"config1.json": &fstest.MapFile{Data: []byte(`{"key": "value1"}`)},
					"config2.yaml": &fstest.MapFile{Data: []byte("key: value2")},
					"config3.yml":  &fstest.MapFile{Data: []byte("key: value3")},
					"readme.txt":   &fstest.MapFile{Data: []byte("ignored file")},
				},
				expectedCount: 3, // Only .json, .yaml, and .yml files
				expectedError: false,
			},
			{
				name: "nested directories",
				files: fstest.MapFS{
					"dir1/config1.json":    &fstest.MapFile{Data: []byte(`{"key": "value1"}`)},
					"dir2/config2.yaml":    &fstest.MapFile{Data: []byte("key: value2")},
					"dir3/sub/config3.yml": &fstest.MapFile{Data: []byte("key: value3")},
					"readme.txt":           &fstest.MapFile{Data: []byte("ignored file")},
				},
				expectedCount: 3,
				expectedError: false,
			},
			{
				name: "empty directory",
				files: fstest.MapFS{
					"readme.txt": &fstest.MapFile{Data: []byte("ignored file")},
				},
				expectedCount: 0,
				expectedError: false,
			},
			{
				name: "invalid file contents",
				files: fstest.MapFS{
					"valid.json":   &fstest.MapFile{Data: []byte(`{"key": "value"}`)},
					"invalid.json": &fstest.MapFile{Data: []byte(`{"key": invalid}`)},
					"valid.yaml":   &fstest.MapFile{Data: []byte("key: value")},
					"invalid.yaml": &fstest.MapFile{Data: []byte("key: : invalid")},
					"ignored.txt":  &fstest.MapFile{Data: []byte("text content")},
				},
				expectedCount: 4, // All .json and .yaml files should be loaded, even if invalid
				expectedError: false,
			},
		}

		for _, tc := range testCases {
			t.Run(tc.name, func(t *testing.T) {
				// Use the in-memory filesystem
				fsys := tc.files

				// Load all files from the directory
				results, err := loader.LoadFS(fsys)

				if tc.expectedError {
					require.Error(t, err)
					require.Nil(t, results)
				} else {
					require.NoError(t, err)
					require.Len(t, results, tc.expectedCount)

					// Verify each loaded file
					for _, result := range results {
						require.NotNil(t, result)
						assert.Contains(t, []payload.Format{payload.JSON, payload.YAML}, result.Format())
						assert.NotEmpty(t, result.Source())
						assert.NotNil(t, result.Data())
					}
				}
			})
		}
	})
}

func TestFileLoaderSkipDirectoryBoundaries(t *testing.T) {
	t.Setenv("SKIP_TEST_DIRS", "cache,generated/assets")
	f := fstest.MapFS{
		"src/cache/pkg/a.yaml":           {},
		"src/precache/pkg/b.yaml":        {},
		"src/generated/assets/c.yaml":    {},
		"src/pregenerated/assets/d.yaml": {},
		"src/vendor_node_modules/e.yaml": {},
		"src/node_modules/f.yaml":        {},
	}
	loader := NewFileLoader(nil)
	for _, root := range []string{".", "src", "src/cache/pkg", "src/precache/pkg"} {
		t.Run(root, func(t *testing.T) {
			var got []*FilePayload
			var err error
			if root == "." {
				got, err = loader.LoadFS(f)
			} else {
				got, err = loader.LoadDir(f, root)
			}
			require.NoError(t, err)
			var names []string
			for _, file := range got {
				names = append(names, file.Source())
			}
			switch root {
			case "src/cache/pkg":
				require.Empty(t, names)
			case "src/precache/pkg":
				require.Equal(t, []string{"src/precache/pkg/b.yaml"}, names)
			default:
				require.ElementsMatch(t, []string{"src/precache/pkg/b.yaml", "src/pregenerated/assets/d.yaml", "src/vendor_node_modules/e.yaml"}, names)
			}
		})
	}
}

func TestFileLoaderPrunesExcludedTrees(t *testing.T) {
	t.Setenv("SKIP_TEST_DIRS", "cache,generated/assets")
	files := fstest.MapFS{
		"src/generated/assets/pkg/ignored.yaml": {},
		"src/cache/pkg/ignored.yaml":            {},
		"src/precache/visible.yaml":             {},
	}
	loader := NewFileLoader(nil)
	for _, tc := range []struct{ root, denied string }{
		{".", "src/generated/assets"},
		{"src", "src/generated/assets"},
		{"src/generated/assets/pkg", "src/generated/assets/pkg"},
		{"src/cache/pkg", "src/cache/pkg"},
	} {
		t.Run(tc.root, func(t *testing.T) {
			var got []*FilePayload
			var err error
			f := deniedDirFS{MapFS: files, denied: tc.denied}
			if tc.root == "." {
				got, err = loader.LoadFS(f)
			} else {
				got, err = loader.LoadDir(f, tc.root)
			}
			require.NoError(t, err)
			if tc.root == "." || tc.root == "src" {
				require.Len(t, got, 1)
				require.Equal(t, "src/precache/visible.yaml", got[0].Source())
			} else {
				require.Empty(t, got)
			}
		})
	}
}

type deniedDirFS struct {
	fstest.MapFS
	denied string
}

func (f deniedDirFS) ReadDir(name string) ([]fs.DirEntry, error) {
	if name == f.denied {
		return nil, fs.ErrPermission
	}
	return f.MapFS.ReadDir(name)
}

func TestFileLoaderExcludedAncestorWithFileRoot(t *testing.T) {
	t.Setenv("SKIP_TEST_DIRS", "generated/assets")
	const name = "src/generated/assets/pkg/manifest.yaml"
	files := fstest.MapFS{name: {}}
	loader := NewFileLoader(nil)
	got, err := loader.LoadDir(files, name)
	require.NoError(t, err)
	require.Empty(t, got)
	selected, err := loader.LoadFile(files, name)
	require.NoError(t, err)
	require.Equal(t, name, selected.Source())

	// Access errors outside an excluded tree must still reach the caller.
	_, err = loader.LoadFS(deniedDirFS{MapFS: files, denied: "src/generated"})
	require.ErrorIs(t, err, fs.ErrPermission)
}
