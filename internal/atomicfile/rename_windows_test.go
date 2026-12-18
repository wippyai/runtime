// SPDX-License-Identifier: MPL-2.0
//go:build windows

package atomicfile

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

func setRenameRetryTimeout(t *testing.T, timeout time.Duration) {
	t.Helper()
	previous := renameRetryTimeout
	renameRetryTimeout = timeout
	t.Cleanup(func() { renameRetryTimeout = previous })
}

func failOSRename(t *testing.T, times int, errno error) *int {
	t.Helper()
	previous := osRename
	calls := 0
	osRename = func(oldpath, newpath string) error {
		calls++
		if times < 0 || calls <= times {
			return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: errno}
		}
		return previous(oldpath, newpath)
	}
	t.Cleanup(func() { osRename = previous })
	return &calls
}

func makeRenameDir(t *testing.T, dir string) (string, string) {
	t.Helper()
	src := filepath.Join(dir, "src")
	if err := os.MkdirAll(src, 0o755); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(src, "file.lua")
	if err := os.WriteFile(file, []byte("return true"), 0o600); err != nil {
		t.Fatal(err)
	}
	return src, file
}

func TestRenameRetriesTransientErrors(t *testing.T) {
	for _, errno := range []error{windows.ERROR_ACCESS_DENIED, windows.ERROR_SHARING_VIOLATION, windows.ERROR_LOCK_VIOLATION} {
		t.Run(errno.Error(), func(t *testing.T) {
			dir := t.TempDir()
			src, _ := makeRenameDir(t, dir)
			calls := failOSRename(t, 3, errno)

			dst := filepath.Join(dir, "dst")
			if err := Rename(src, dst); err != nil {
				t.Fatalf("Rename failed: %v", err)
			}
			if *calls != 4 {
				t.Fatalf("rename calls = %d, want 4", *calls)
			}
			if _, err := os.Stat(filepath.Join(dst, "file.lua")); err != nil {
				t.Fatalf("renamed file missing: %v", err)
			}
		})
	}
}

func TestRenameStopsAfterTimeout(t *testing.T) {
	setRenameRetryTimeout(t, 100*time.Millisecond)
	dir := t.TempDir()
	src, file := makeRenameDir(t, dir)
	failOSRename(t, -1, windows.ERROR_SHARING_VIOLATION)

	started := time.Now()
	err := Rename(src, filepath.Join(dir, "dst"))
	if !errors.Is(err, windows.ERROR_SHARING_VIOLATION) {
		t.Fatalf("Rename err = %v, want sharing violation", err)
	}
	if elapsed := time.Since(started); elapsed > 2*time.Second {
		t.Fatalf("Rename took %v, want bounded retry", elapsed)
	}
	if _, err := os.Stat(file); err != nil {
		t.Fatalf("source must remain: %v", err)
	}
}

func TestRenameDoesNotRetryPermanentErrors(t *testing.T) {
	dir := t.TempDir()
	src, _ := makeRenameDir(t, dir)
	calls := failOSRename(t, -1, windows.ERROR_PATH_NOT_FOUND)

	if err := Rename(src, filepath.Join(dir, "dst")); !errors.Is(err, windows.ERROR_PATH_NOT_FOUND) {
		t.Fatalf("Rename err = %v, want path not found", err)
	}
	if *calls != 1 {
		t.Fatalf("rename calls = %d, want 1", *calls)
	}
}
