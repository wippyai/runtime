// SPDX-License-Identifier: MPL-2.0

package fs

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	lua "github.com/wippyai/go-lua"
	fsapi "github.com/wippyai/runtime/api/fs"
)

type resultFile struct {
	fsapi.File
	read   bool
	short  bool
	closes int
}

func (f *resultFile) Read(p []byte) (int, error) {
	if f.read {
		return 0, io.EOF
	}
	f.read = true
	return copy(p, "tail"), io.EOF
}

func (f *resultFile) Write(p []byte) (int, error) {
	if f.short {
		return len(p) - 1, nil
	}
	return len(p), nil
}

func (f *resultFile) Close() error { f.closes++; return errors.New("late close failure") }

type resultFS struct {
	fsapi.FS
	dst *resultFile
}

func (f resultFS) OpenFile(string, int, os.FileMode) (fsapi.File, error) { return f.dst, nil }

func TestLuaFinalReadWithEOF(t *testing.T) {
	l := lua.NewState()
	defer l.Close()
	ud := l.NewUserData()
	ud.Value = &File{file: &resultFile{}}
	l.Push(ud)
	require.Equal(t, 2, fileRead(l))
	require.Equal(t, lua.LString("tail"), l.Get(-2))
	require.Equal(t, lua.LNil, l.Get(-1))
	l.SetTop(1)
	require.Equal(t, 2, fileRead(l))
	require.Equal(t, lua.LNil, l.Get(-2))
	require.Equal(t, lua.NotFound, requireLuaError(t, l.Get(-1)).Kind())
}

func TestLuaFileShortWrite(t *testing.T) {
	l := lua.NewState()
	defer l.Close()
	ud := l.NewUserData()
	ud.Value = &File{file: &resultFile{short: true}}
	l.Push(ud)
	l.Push(lua.LString("text"))
	require.Equal(t, 2, fileWrite(l))
	require.Equal(t, lua.LFalse, l.Get(-2))
	require.ErrorIs(t, requireLuaError(t, l.Get(-1)), io.ErrShortWrite)
}

func TestWritefileChecksClose(t *testing.T) {
	for _, short := range []bool{false, true} {
		dst := &resultFile{short: short}
		l, n := callWrite(t, NewFS(resultFS{dst: dst}, "."), "out", lua.LString("data"), nil)
		defer l.Close()
		require.Equal(t, 1, dst.closes)
		require.Equal(t, 2, n)
		require.Equal(t, lua.LFalse, l.Get(-2))
		e := requireLuaError(t, l.Get(-1))
		if short {
			require.ErrorIs(t, e, io.ErrShortWrite)
		}
		require.ErrorContains(t, e, "late close failure")
	}
}

func TestWritefileBadSourcePreservesDestination(t *testing.T) {
	fs, backend, cleanup := newAtomicTestFS(t, nil)
	defer cleanup()
	path := filepath.Join(backend.root, "out")
	require.NoError(t, os.WriteFile(path, []byte("old"), 0600))
	l, n := callWrite(t, fs, "out", lua.LTrue, nil)
	defer l.Close()
	require.Equal(t, 2, n)
	require.Equal(t, lua.LFalse, l.Get(-2))
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "old", string(data))
}

type missingReader struct{ err error }

func (p missingReader) GetReader(context.Context) (io.Reader, error) { return nil, p.err }

func TestWritefileReaderAcquisitionBeforeTruncate(t *testing.T) {
	fs, backend, cleanup := newAtomicTestFS(t, nil)
	defer cleanup()
	path := filepath.Join(backend.root, "out")
	require.NoError(t, os.WriteFile(path, []byte("old"), 0600))
	for _, err := range []error{errors.New("source unavailable"), nil} {
		l, n := callWrite(t, fs, "out", &lua.LUserData{Value: missingReader{err}}, nil)
		defer l.Close()
		require.Equal(t, 2, n)
		require.Equal(t, lua.LFalse, l.Get(-2))
		require.Equal(t, lua.Internal, requireLuaError(t, l.Get(-1)).Kind())
		data, readErr := os.ReadFile(path)
		require.NoError(t, readErr)
		require.Equal(t, "old", string(data))
	}
}

func TestExclusiveCollisionKind(t *testing.T) {
	filesystem, backend, cleanup := newAtomicTestFS(t, nil)
	defer cleanup()
	path := filepath.Join(backend.root, "out")
	require.NoError(t, os.WriteFile(path, []byte("old"), 0600))
	for _, operation := range []string{"open", "writefile"} {
		t.Run(operation, func(t *testing.T) {
			l := lua.NewState()
			defer l.Close()
			l.SetContext(t.Context())
			ud := l.NewUserData()
			ud.Value = filesystem
			l.Push(ud)
			l.Push(lua.LString("out"))
			if operation == "writefile" {
				l.Push(lua.LString("new"))
			}
			l.Push(lua.LString("wx"))
			require.Equal(t, 2, fsMethods[operation](l))
			require.Equal(t, lua.AlreadyExists, requireLuaError(t, l.Get(-1)).Kind())
		})
	}
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "old", string(data))
}
