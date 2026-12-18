// SPDX-License-Identifier: MPL-2.0

//go:build windows

package wappextract

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/wippyai/wapp"
	"golang.org/x/sys/windows"
)

func makeDir(t *testing.T, dir string) (string, string) {
	t.Helper()
	src := filepath.Join(dir, "src")
	if err := os.MkdirAll(src, 0755); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(src, "file.lua")
	if err := os.WriteFile(file, []byte("return true"), 0600); err != nil {
		t.Fatal(err)
	}
	return src, file
}

func holdFile(t *testing.T, path string) windows.Handle {
	t.Helper()
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	handle, err := windows.CreateFile(name, windows.GENERIC_READ, windows.FILE_SHARE_READ, nil,
		windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		t.Fatalf("open %s: %v", path, err)
	}
	return handle
}

func requireHandleBlocksDirectoryRename(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	src, file := makeDir(t, dir)
	handle := holdFile(t, file)
	defer windows.CloseHandle(handle)
	if err := os.Rename(src, filepath.Join(dir, "probe")); err == nil {
		t.Skip("platform does not block a directory rename while a file handle is open")
	}
}

func TestExtractWappToDirRetriesTransientActivationErrors(t *testing.T) {
	requireHandleBlocksDirectoryRename(t)
	dir := t.TempDir()
	wappPath := filepath.Join(dir, "mod.wapp")
	writeTestWapp(t, wappPath, []wapp.Entry{{
		ID:   wapp.NewID("app", "svc"),
		Kind: "service",
		Data: map[string]any{"ok": true},
	}}, nil)
	targetDir := filepath.Join(dir, "mod")
	if err := os.MkdirAll(targetDir, 0755); err != nil {
		t.Fatal(err)
	}
	previousPath := filepath.Join(targetDir, "previous.lua")
	if err := os.WriteFile(previousPath, []byte("return true"), 0600); err != nil {
		t.Fatal(err)
	}

	handle := holdFile(t, previousPath)
	done := make(chan struct{})
	go func() {
		time.Sleep(200 * time.Millisecond)
		_ = windows.CloseHandle(handle)
		close(done)
	}()

	err := ExtractWappToDirKeepSource(wappPath, targetDir)
	<-done
	if err != nil {
		t.Fatalf("activation with transient errors failed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(targetDir, "_index.yaml")); err != nil {
		t.Fatalf("extracted index missing: %v", err)
	}
	assertOnlyEntries(t, dir, "mod", "mod.wapp")
}

func TestExtractWappToDirActivatesWhileNewTreeIsBrieflyHeld(t *testing.T) {
	requireHandleBlocksDirectoryRename(t)
	dir := t.TempDir()
	wappPath := filepath.Join(dir, "mod.wapp")
	writeTestWapp(t, wappPath, []wapp.Entry{{
		ID:   wapp.NewID("app", "svc"),
		Kind: "service",
		Data: map[string]any{"ok": true},
	}}, nil)
	targetDir := filepath.Join(dir, "mod")
	if err := os.MkdirAll(targetDir, 0755); err != nil {
		t.Fatal(err)
	}

	done := make(chan struct{})
	err := ExtractWappToDirKeepSourceWith(wappPath, targetDir, func(tree string) error {
		handle := holdFile(t, filepath.Join(tree, "_index.yaml"))
		go func() {
			time.Sleep(200 * time.Millisecond)
			_ = windows.CloseHandle(handle)
			close(done)
		}()
		return nil
	})
	<-done
	if err != nil {
		t.Fatalf("activation with briefly held new tree failed: %v", err)
	}
	assertOnlyEntries(t, dir, "mod", "mod.wapp")
}

func TestExtractWappToDirHeldDestinationKeepsPrevious(t *testing.T) {
	requireHandleBlocksDirectoryRename(t)
	dir := t.TempDir()
	wappPath := filepath.Join(dir, "mod.wapp")
	writeTestWapp(t, wappPath, []wapp.Entry{{
		ID:   wapp.NewID("app", "svc"),
		Kind: "service",
		Data: map[string]any{"ok": true},
	}}, nil)
	targetDir := filepath.Join(dir, "mod")
	if err := os.MkdirAll(targetDir, 0755); err != nil {
		t.Fatal(err)
	}
	previousPath := filepath.Join(targetDir, "previous.lua")
	if err := os.WriteFile(previousPath, []byte("return true"), 0600); err != nil {
		t.Fatal(err)
	}

	handle := holdFile(t, previousPath)
	err := ExtractWappToDirKeepSource(wappPath, targetDir)
	_ = windows.CloseHandle(handle)
	if err == nil || !strings.Contains(err.Error(), "move existing directory aside") {
		t.Fatalf("err = %v, want move aside failure", err)
	}
	if _, err := os.Stat(previousPath); err != nil {
		t.Fatalf("previous tree must remain usable: %v", err)
	}
	assertOnlyEntries(t, dir, "mod", "mod.wapp")

	if err := ExtractWappToDirKeepSource(wappPath, targetDir); err != nil {
		t.Fatalf("activation after release failed: %v", err)
	}
	assertOnlyEntries(t, dir, "mod", "mod.wapp")
}
