// SPDX-License-Identifier: MPL-2.0

// Package atomicfile publishes files through a synced, uniquely named staged
// file in the destination directory followed by an atomic rename and parent
// directory sync.
package atomicfile

import (
	"errors"
	"io"
	"os"
	"path/filepath"
)

// Error reports a failure of Write's own file operations: staging, mode,
// sync, close, rename or directory sync. Errors returned by the write callback
// or the verify function are never wrapped in Error.
type Error struct {
	Err  error
	Op   string
	Path string
}

func (e *Error) Error() string {
	return e.Op + " " + e.Path + ": " + e.Err.Error()
}

func (e *Error) Unwrap() error {
	return e.Err
}

type options struct {
	verify func(stagedPath string) error
}

// Option configures Write.
type Option func(*options)

// WithVerify runs fn on the closed, synced staged file before it is renamed
// over the destination. If fn returns an error, Write returns it as is, removes
// the staged file and leaves the destination unchanged.
func WithVerify(fn func(stagedPath string) error) Option {
	return func(o *options) {
		o.verify = fn
	}
}

// Write replaces path with the bytes write produces. The content is staged in a
// uniquely named file in path's directory, given perm, synced, verified when
// WithVerify is set, renamed over path, and the directory is synced.
//
// Errors from write and from the verify function are returned as is; Write's
// own I/O failures are returned as *Error. Until the rename
// succeeds, path is unchanged and the staged file is removed. A directory sync
// failure is reported after path already holds the new content.
func Write(path string, perm os.FileMode, write func(io.Writer) error, opts ...Option) error {
	if path == "" {
		return errors.New("atomicfile: empty destination path")
	}
	if write == nil {
		return errors.New("atomicfile: nil write callback")
	}

	var cfg options
	for _, opt := range opts {
		opt(&cfg)
	}

	dir := filepath.Dir(path)
	base := filepath.Base(path)

	staged, err := os.CreateTemp(dir, "."+base+".tmp-*")
	if err != nil {
		return &Error{Op: "create staged file", Path: path, Err: err}
	}
	stagedPath := staged.Name()

	closed := false
	renamed := false
	defer func() {
		if !closed {
			_ = staged.Close()
		}
		if !renamed {
			_ = os.Remove(stagedPath)
		}
	}()

	if err := write(staged); err != nil {
		return err
	}
	if err := staged.Chmod(perm); err != nil {
		return &Error{Op: "chmod staged file", Path: path, Err: err}
	}
	if err := staged.Sync(); err != nil {
		return &Error{Op: "sync staged file", Path: path, Err: err}
	}

	closed = true
	if err := staged.Close(); err != nil {
		return &Error{Op: "close staged file", Path: path, Err: err}
	}

	if cfg.verify != nil {
		if err := cfg.verify(stagedPath); err != nil {
			return err
		}
	}

	if err := Rename(stagedPath, path); err != nil {
		return &Error{Op: "rename staged file", Path: path, Err: err}
	}
	renamed = true

	if err := SyncDir(dir); err != nil {
		return &Error{Op: "sync directory", Path: dir, Err: err}
	}

	return nil
}

// WriteFile replaces path with data and applies perm atomically.
func WriteFile(path string, data []byte, perm os.FileMode) error {
	return Write(path, perm, func(w io.Writer) error {
		_, err := w.Write(data)
		return err
	})
}
