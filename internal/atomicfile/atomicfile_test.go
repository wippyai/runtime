// SPDX-License-Identifier: MPL-2.0

package atomicfile

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
)

func assertDirEntries(t *testing.T, dir string, want ...string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read dir %s: %v", dir, err)
	}
	got := make([]string, 0, len(entries))
	for _, e := range entries {
		got = append(got, e.Name())
	}
	if len(got) != len(want) {
		t.Fatalf("dir %s entries = %v, want %v", dir, got, want)
	}
	wantSet := make(map[string]struct{}, len(want))
	for _, name := range want {
		wantSet[name] = struct{}{}
	}
	for _, name := range got {
		if _, ok := wantSet[name]; !ok {
			t.Fatalf("unexpected entry %q in dir %s (got %v, want %v)", name, dir, got, want)
		}
	}
}

func TestWriteReplacesExistingContentAndAppliesPerm(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "config.yaml")

	if err := os.WriteFile(target, []byte("old-content"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := Write(target, 0o600, func(w io.Writer) error {
		_, err := w.Write([]byte("new-content"))
		return err
	}); err != nil {
		t.Fatalf("Write failed: %v", err)
	}

	got, err := os.ReadFile(target)
	if err != nil {
		t.Fatalf("read target: %v", err)
	}
	if string(got) != "new-content" {
		t.Fatalf("content = %q, want %q", got, "new-content")
	}

	if runtime.GOOS != "windows" {
		info, err := os.Stat(target)
		if err != nil {
			t.Fatalf("stat target: %v", err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("perm = %o, want %o", info.Mode().Perm(), 0o600)
		}
	}

	assertDirEntries(t, dir, "config.yaml")
}

func TestWriteFileCreatesAndReplacesWithPerm(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "data.bin")

	if err := WriteFile(target, []byte("first"), 0o640); err != nil {
		t.Fatalf("first WriteFile failed: %v", err)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(target)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o640 {
			t.Fatalf("perm = %o, want %o", info.Mode().Perm(), 0o640)
		}
	}

	if err := WriteFile(target, []byte("second"), 0o755); err != nil {
		t.Fatalf("second WriteFile failed: %v", err)
	}
	got, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "second" {
		t.Fatalf("content = %q, want %q", got, "second")
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(target)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o755 {
			t.Fatalf("perm = %o, want %o", info.Mode().Perm(), 0o755)
		}
	}

	assertDirEntries(t, dir, "data.bin")
}

func TestWriteRemovesStagedFileAndPreservesDestinationOnWriteError(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target.txt")
	if err := os.WriteFile(target, []byte("original"), 0o644); err != nil {
		t.Fatal(err)
	}

	sentinel := errors.New("write failed")
	verifyCalled := false
	err := Write(target, 0o600, func(w io.Writer) error {
		if _, werr := w.Write([]byte("partial")); werr != nil {
			return werr
		}
		return sentinel
	}, WithVerify(func(string) error {
		verifyCalled = true
		return nil
	}))
	if err != sentinel { //nolint:errorlint // the callback's error is returned unwrapped
		t.Fatalf("err = %v, want the callback's error unwrapped", err)
	}
	if verifyCalled {
		t.Fatal("verify must not run when write fails")
	}

	got, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "original" {
		t.Fatalf("destination changed to %q, want %q", got, "original")
	}
	assertDirEntries(t, dir, "target.txt")
}

func TestWriteRemovesStagedFileAndPreservesDestinationOnVerifyError(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target.txt")
	if err := os.WriteFile(target, []byte("original"), 0o644); err != nil {
		t.Fatal(err)
	}

	sentinel := errors.New("verify failed")
	var stagedSeen string
	err := Write(target, 0o600, func(w io.Writer) error {
		_, err := w.Write([]byte("staged-payload"))
		return err
	}, WithVerify(func(stagedPath string) error {
		stagedSeen = stagedPath
		data, rerr := os.ReadFile(stagedPath)
		if rerr != nil {
			t.Fatalf("verify could not read staged file: %v", rerr)
		}
		if string(data) != "staged-payload" {
			t.Fatalf("staged content = %q, want %q", data, "staged-payload")
		}
		return sentinel
	}))
	if err != sentinel { //nolint:errorlint // the verify error is returned unwrapped
		t.Fatalf("err = %v, want the verify error unwrapped", err)
	}
	if stagedSeen == "" {
		t.Fatal("verify was not called")
	}
	if _, statErr := os.Stat(stagedSeen); !os.IsNotExist(statErr) {
		t.Fatalf("staged file %s still exists: %v", stagedSeen, statErr)
	}

	got, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "original" {
		t.Fatalf("destination changed to %q, want %q", got, "original")
	}
	assertDirEntries(t, dir, "target.txt")
}

func TestWriteRemovesStagedFileOnRenameError(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "non-empty-dir")
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(target, "child"), []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}

	err := WriteFile(target, []byte("replacement"), 0o600)
	var fileErr *Error
	if !errors.As(err, &fileErr) || fileErr.Op != "rename staged file" || fileErr.Path != target {
		t.Fatalf("err = %v, want *Error for the rename of %s", err, target)
	}

	child, err := os.ReadFile(filepath.Join(target, "child"))
	if err != nil {
		t.Fatalf("destination directory altered: %v", err)
	}
	if string(child) != "keep" {
		t.Fatalf("child content = %q, want %q", child, "keep")
	}
	assertDirEntries(t, dir, "non-empty-dir")
}

func TestWriteConcurrentSamePathSucceedsWithoutCorruption(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "shared.dat")

	payloadA := bytes.Repeat([]byte("A"), 64*1024)
	payloadB := bytes.Repeat([]byte("B"), 64*1024)

	const iterations = 25
	for i := 0; i < iterations; i++ {
		start := make(chan struct{})
		errs := make(chan error, 2)
		var wg sync.WaitGroup
		wg.Add(2)

		go func() {
			defer wg.Done()
			<-start
			errs <- WriteFile(target, payloadA, 0o600)
		}()
		go func() {
			defer wg.Done()
			<-start
			errs <- WriteFile(target, payloadB, 0o600)
		}()

		close(start)
		wg.Wait()
		close(errs)

		for err := range errs {
			if err != nil {
				t.Fatalf("iteration %d: concurrent WriteFile failed: %v", i, err)
			}
		}

		got, err := os.ReadFile(target)
		if err != nil {
			t.Fatalf("iteration %d: read target: %v", i, err)
		}
		if !bytes.Equal(got, payloadA) && !bytes.Equal(got, payloadB) {
			t.Fatalf("iteration %d: corrupted result of length %d", i, len(got))
		}
		assertDirEntries(t, dir, "shared.dat")
	}
}

func TestWriteRejectsInvalidInputs(t *testing.T) {
	if err := Write("", 0o600, func(io.Writer) error { return nil }); err == nil {
		t.Fatal("expected error for empty path")
	}
	if err := Write(filepath.Join(t.TempDir(), "file"), 0o600, nil); err == nil {
		t.Fatal("expected error for nil write callback")
	}
}
