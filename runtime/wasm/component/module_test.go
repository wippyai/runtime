// SPDX-License-Identifier: MPL-2.0

package component

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"slices"
	"testing"
	"testing/fstest"

	fsapi "github.com/wippyai/runtime/api/fs"
)

type testFSRegistry struct {
	fsByName map[string]fsapi.FS
}

func (r testFSRegistry) GetFS(name string) (fsapi.FS, bool) {
	v, ok := r.fsByName[name]
	return v, ok
}

func TestVerifyHash(t *testing.T) {
	data := []byte("wasm-bytes")
	sum := sha256.Sum256(data)
	valid := "sha256:" + hex.EncodeToString(sum[:])

	if err := VerifyHash(data, valid); err != nil {
		t.Fatalf("VerifyHash(valid) error = %v", err)
	}

	if err := VerifyHash(data, "sha256"); err == nil {
		t.Fatal("VerifyHash(invalid format) expected error")
	}

	if err := VerifyHash(data, "md5:abcd"); err == nil {
		t.Fatal("VerifyHash(unsupported algorithm) expected error")
	}

	if err := VerifyHash(data, "sha256:deadbeef"); err == nil {
		t.Fatal("VerifyHash(mismatch) expected error")
	}
}

func TestLoadWASM(t *testing.T) {
	mapFS := fstest.MapFS{
		"mod.wasm": {Data: []byte("hello wasm"), Mode: 0o644},
	}
	reg := testFSRegistry{
		fsByName: map[string]fsapi.FS{
			"app:test": fsapi.NewReadOnlyFS(mapFS),
		},
	}

	for _, name := range []string{"mod.wasm", "/mod.wasm"} {
		t.Run(name, func(t *testing.T) {
			data, err := LoadWASM(reg, "app:test", name)
			if err != nil {
				t.Fatalf("LoadWASM(%q): %v", name, err)
			}
			if string(data) != "hello wasm" {
				t.Fatalf("LoadWASM(%q) = %q, want hello wasm", name, data)
			}
		})
	}

	if _, err := LoadWASM(reg, "missing:fs", "mod.wasm"); err == nil {
		t.Fatal("LoadWASM() expected filesystem not found error")
	}

	if _, err := LoadWASM(reg, "app:test", "missing.wasm"); err == nil {
		t.Fatal("LoadWASM() expected open file error")
	}
}

// A registry provider can distinguish paths that have a leading slash.
type modulePathFS struct {
	fsapi.FS
	open func(string) (fs.File, error)
}

func (f modulePathFS) Open(name string) (fs.File, error) { return f.open(name) }

func TestLoadWASMProviderPath(t *testing.T) {
	files := fstest.MapFS{
		"rooted":   {Data: []byte("rooted")},
		"mod.wasm": {Data: []byte("relative")},
	}
	for _, tc := range []struct {
		name      string
		path      string
		firstErr  error
		wantData  string
		wantOpens []string
	}{
		{"configured name wins", "/mod.wasm", nil, "rooted", []string{"/mod.wasm"}},
		{"invalid name", "/mod.wasm", fs.ErrInvalid, "relative", []string{"/mod.wasm", "mod.wasm"}},
		{"missing name", "/mod.wasm", fs.ErrNotExist, "relative", []string{"/mod.wasm", "mod.wasm"}},
		{"permission denied", "/mod.wasm", fs.ErrPermission, "", []string{"/mod.wasm"}},
		{"invalid relative name", "/../mod.wasm", fs.ErrInvalid, "", []string{"/../mod.wasm"}},
		{"relative missing", "mod.wasm", fs.ErrNotExist, "", []string{"mod.wasm"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var opened []string
			source := modulePathFS{open: func(name string) (fs.File, error) {
				opened = append(opened, name)
				if name == tc.path {
					if tc.firstErr != nil {
						return nil, &fs.PathError{Op: "open", Path: name, Err: tc.firstErr}
					}
					return files.Open("rooted")
				}
				return files.Open(name)
			}}
			reg := testFSRegistry{fsByName: map[string]fsapi.FS{"assets": source}}
			data, err := LoadWASM(reg, "assets", tc.path)
			if !slices.Equal(opened, tc.wantOpens) {
				t.Fatalf("opened %q, want %q", opened, tc.wantOpens)
			}
			if tc.wantData == "" {
				if !errors.Is(err, tc.firstErr) {
					t.Fatalf("open error = %v, want %v", err, tc.firstErr)
				}
			} else if err != nil || string(data) != tc.wantData {
				t.Fatalf("loaded %q, %v; want %q", data, err, tc.wantData)
			}
		})
	}
}

func TestLoadAndVerifyWASM(t *testing.T) {
	data := []byte("component payload")
	sum := sha256.Sum256(data)
	valid := "sha256:" + hex.EncodeToString(sum[:])

	mapFS := fstest.MapFS{
		"component.wasm": {Data: data, Mode: fs.FileMode(0o644)},
	}
	reg := testFSRegistry{
		fsByName: map[string]fsapi.FS{
			"app:test": fsapi.NewReadOnlyFS(mapFS),
		},
	}

	got, err := LoadAndVerifyWASM(reg, "app:test", "component.wasm", valid)
	if err != nil {
		t.Fatalf("LoadAndVerifyWASM(valid) error = %v", err)
	}
	if string(got) != string(data) {
		t.Fatalf("LoadAndVerifyWASM(valid) data mismatch")
	}

	if _, err := LoadAndVerifyWASM(reg, "app:test", "component.wasm", "sha256:deadbeef"); err == nil {
		t.Fatal("LoadAndVerifyWASM(mismatch) expected error")
	}
}
