// SPDX-License-Identifier: MPL-2.0

package engine

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/wippyai/runtime/api/registry"
	luaapi "github.com/wippyai/runtime/api/runtime/lua"
	"github.com/wippyai/runtime/runtime/lua/code"
	"github.com/wippyai/runtime/runtime/lua/code/cache"
	"go.uber.org/zap"
)

type countingCacheReader struct {
	store  *cache.DiskStore
	probes map[string]int
	gets   atomic.Int32
	mu     sync.Mutex
}

func (r *countingCacheReader) Get(key string) (*cache.Entry, bool, error) {
	r.gets.Add(1)
	return r.store.Get(key)
}

func (r *countingCacheReader) Has(key string) bool {
	r.mu.Lock()
	r.probes[key]++
	r.mu.Unlock()
	_, ok, err := r.store.Get(key)
	return err == nil && ok
}

var (
	firstCallLibID   = registry.NewID("test", "lib")
	firstCallEntryID = registry.NewID("test", "entry")
	firstCallOtherID = registry.NewID("test", "other")
)

func firstCallCodeManager(t *testing.T, dir string, embedded cache.Reader) *code.Manager {
	t.Helper()
	cm, err := code.NewCodeManager(zap.NewNop(), nil, code.Config{
		EmbeddedCache: embedded,
		Cache: cache.Config{
			Enabled: true, CompileEnabled: true, Mode: cache.ModeReadWrite,
			Dir: dir, ToolchainIdentity: "test",
		},
	})
	require.NoError(t, err)
	ctx := context.Background()
	require.NoError(t, cm.AddNode(ctx, code.Node{
		ID: firstCallLibID, Kind: luaapi.Library, Source: `return { value = 7 }`,
	}, nil))
	require.NoError(t, cm.AddNode(ctx, code.Node{
		ID: firstCallEntryID, Kind: luaapi.Function, Method: "main",
		Source: `return { main = function() return lib.value end }`,
	}, []code.Import{{ID: firstCallLibID, Alias: "lib"}}))
	require.NoError(t, cm.AddNode(ctx, code.Node{
		ID: firstCallOtherID, Kind: luaapi.Function, Method: "main",
		Source: `return { main = function() return lib.value * 2 end }`,
	}, []code.Import{{ID: firstCallLibID, Alias: "lib"}}))
	return cm
}

func compiledCacheReader(t *testing.T) *countingCacheReader {
	t.Helper()
	dir := t.TempDir()
	producer := firstCallCodeManager(t, dir, nil)
	for _, id := range []registry.ID{firstCallEntryID, firstCallOtherID} {
		_, err := NewProcessFactory(producer).CreateFactory(id)
		require.NoError(t, err)
	}
	return &countingCacheReader{store: cache.NewDiskStore(dir), probes: map[string]int{}}
}

func TestCreateFactory_CompilesCachedEntryOnFirstCall(t *testing.T) {
	reader := compiledCacheReader(t)
	cm := firstCallCodeManager(t, t.TempDir(), reader)

	create, err := NewProcessFactory(cm).CreateFactory(firstCallEntryID)
	require.NoError(t, err)
	require.Zero(t, reader.gets.Load(), "an entry compiled before must not read the cache at registration")

	proc, err := create()
	require.NoError(t, err)
	require.NotNil(t, proc)
	require.NotZero(t, reader.gets.Load(), "the first call must compile the entry")

	gets := reader.gets.Load()
	_, err = create()
	require.NoError(t, err)
	require.Equal(t, gets, reader.gets.Load(), "later calls must reuse the first compile")
}

func TestCreateFactory_CompilesAtOnceWhenTheCacheCannotProveIt(t *testing.T) {
	reader := compiledCacheReader(t)
	cm := firstCallCodeManager(t, t.TempDir(), reader)
	ctx := context.Background()
	changedID := registry.NewID("test", "changed")
	require.NoError(t, cm.AddNode(ctx, code.Node{
		ID: changedID, Kind: luaapi.Function, Method: "main",
		Source: `return { main = function() return lib.value + 1 end }`,
	}, []code.Import{{ID: firstCallLibID, Alias: "lib"}}))

	_, err := NewProcessFactory(cm).CreateFactory(changedID)
	require.NoError(t, err)
	require.NotZero(t, reader.gets.Load(), "an entry without a compile artifact compiles at registration")
}

func TestCreateFactory_RejectsDeniedCachedEntryAtRegistration(t *testing.T) {
	reader := compiledCacheReader(t)
	cm := firstCallCodeManager(t, t.TempDir(), reader)

	_, err := NewProcessFactory(cm).CreateFactory(firstCallEntryID, WithMode(code.AllowListed))
	require.Error(t, err, "build options must reject a cached entry at registration")
}

func TestCreateFactory_ProbesEachArtifactOnce(t *testing.T) {
	reader := compiledCacheReader(t)
	cm := firstCallCodeManager(t, t.TempDir(), reader)

	for _, id := range []registry.ID{firstCallEntryID, firstCallOtherID} {
		_, err := NewProcessFactory(cm).CreateFactory(id)
		require.NoError(t, err)
	}
	require.Zero(t, reader.gets.Load())
	require.NotEmpty(t, reader.probes)
	for key, probes := range reader.probes {
		require.Equal(t, 1, probes, "entries that share a library must not probe its artifact again: %s", key)
	}
}
