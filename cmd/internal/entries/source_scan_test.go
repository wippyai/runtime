// SPDX-License-Identifier: MPL-2.0

package entries

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/wippyai/runtime/api/boot"
	contextapi "github.com/wippyai/runtime/api/context"
	"github.com/wippyai/runtime/api/payload"
	regapi "github.com/wippyai/runtime/api/registry"
	"github.com/wippyai/runtime/boot/deps/lock"
	transcoder "github.com/wippyai/runtime/system/payload"
	"go.uber.org/zap"
)

type countingLoader struct {
	loads int
}

func (l *countingLoader) LoadFS(context.Context, fs.FS) ([]regapi.Entry, error) {
	l.loads++
	return []regapi.Entry{{ID: regapi.NewID("app", "loaded"), Kind: "registry.entry"}}, nil
}

func (l *countingLoader) LoadDir(context.Context, fs.FS, string) ([]regapi.Entry, error) {
	return nil, nil
}

func (l *countingLoader) LoadFile(context.Context, fs.FS, string) ([]regapi.Entry, error) {
	return nil, nil
}

var scannedEntries = []regapi.Entry{{ID: regapi.NewID("app", "scanned"), Kind: "registry.entry"}}

func TestSourceScanFeedsTheFirstLoadOfTheSameDirectory(t *testing.T) {
	dir := t.TempDir()
	ldr := &countingLoader{}
	ctx := WithSourceScan(context.Background())
	RememberSourceScan(ctx, dir, scannedEntries)

	loaded, err := loadEntriesFromModulePath(ctx, lock.ModuleLoadPath{Path: dir}, ldr, nil, zap.NewNop())
	require.NoError(t, err)
	require.Zero(t, ldr.loads, "the scanned directory must not be read again")
	require.Equal(t, scannedEntries, loaded)

	loaded, err = loadEntriesFromModulePath(ctx, lock.ModuleLoadPath{Path: dir}, ldr, nil, zap.NewNop())
	require.NoError(t, err)
	require.Equal(t, 1, ldr.loads, "a later load must read the files again")
	require.NotEqual(t, scannedEntries, loaded)
}

func TestSourceScanIsNotUsedForAnotherDirectory(t *testing.T) {
	ldr := &countingLoader{}
	ctx := WithSourceScan(context.Background())
	RememberSourceScan(ctx, t.TempDir(), scannedEntries)

	_, err := loadEntriesFromModulePath(ctx, lock.ModuleLoadPath{Path: t.TempDir()}, ldr, nil, zap.NewNop())
	require.NoError(t, err)
	require.Equal(t, 1, ldr.loads)
}

func TestSourceScanIsNotUsedWhenTheModuleExcludesSources(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "wippy.yaml"),
		[]byte("organization: test\nmodule: mod\nexclude:\n  - \"*.test.lua\"\n"), 0o644))
	ldr := &countingLoader{}
	ctx := WithSourceScan(context.Background())
	RememberSourceScan(ctx, dir, scannedEntries)

	_, err := loadEntriesFromModulePath(ctx, lock.ModuleLoadPath{Path: dir, Module: "test/mod"}, ldr, nil, zap.NewNop())
	require.NoError(t, err)
	require.Equal(t, 1, ldr.loads, "a filtered module view differs from the scan")
}

func TestSourceScanIsDroppedAfterTheFirstEntryRead(t *testing.T) {
	scanned, other := t.TempDir(), t.TempDir()
	ldr := &countingLoader{}
	ctx := WithSourceScan(contextapi.WithAppContext(context.Background(), contextapi.NewAppContext()))
	ctx = boot.WithLoader(ctx, ldr)
	ctx = payload.WithTranscoder(ctx, transcoder.GlobalTranscoder())
	RememberSourceScan(ctx, scanned, scannedEntries)

	_, err := readEntriesFromModulePaths(ctx, []lock.ModuleLoadPath{{Path: other}}, zap.NewNop())
	require.NoError(t, err)
	_, err = readEntriesFromModulePaths(ctx, []lock.ModuleLoadPath{{Path: scanned}}, zap.NewNop())
	require.NoError(t, err)
	require.Equal(t, 2, ldr.loads, "a source reload must not get the entries of the start scan")
}
