// SPDX-License-Identifier: MPL-2.0

package code

import (
	"context"
	"fmt"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/wippyai/go-lua/compiler/parse"
	"github.com/wippyai/runtime/api/registry"
	api "github.com/wippyai/runtime/api/runtime/lua"
	"github.com/wippyai/runtime/runtime/lua/code/cache"
	"go.uber.org/zap"
)

func largeLuaSource() string {
	var b strings.Builder
	b.WriteString("local M = {}\n")
	for i := range 300 {
		fmt.Fprintf(&b, "function M.f%d(a, b)\n  local t = { a = a, b = b, n = %d }\n  if a > b then return t.a + t.n else return t.b - t.n end\nend\n", i, i)
	}
	b.WriteString("return { main = function() return M.f1(1, 2) + lib.value end }\n")
	return b.String()
}

func mallocs(fn func()) uint64 {
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	fn()
	runtime.ReadMemStats(&after)
	return after.Mallocs - before.Mallocs
}

func TestManager_AddNodeSkipsParseOfSourceCompiledBefore(t *testing.T) {
	cfg := Config{Cache: cache.Config{
		Enabled: true, CompileEnabled: true, Mode: cache.ModeReadWrite,
		Dir: t.TempDir(), ToolchainIdentity: "test",
	}}
	libID := registry.NewID("test", "lib")
	lib := Node{ID: libID, Kind: api.Library, Source: `return { value = 1 }`}
	entry := Node{ID: registry.NewID("test", "big"), Kind: api.Function, Method: "main", Source: largeLuaSource()}
	deps := []Import{{ID: libID, Alias: "lib"}}
	ctx := context.Background()

	newManager := func() *Manager {
		cm, err := NewCodeManager(zap.NewNop(), nil, cfg)
		require.NoError(t, err)
		require.NoError(t, cm.AddNode(ctx, lib, nil))
		return cm
	}
	producer := newManager()
	require.NoError(t, producer.AddNode(ctx, entry, deps))
	_, err := producer.Compile(entry.ID, nil)
	require.NoError(t, err)

	parseCost := mallocs(func() {
		_, err := parse.Parse(strings.NewReader(entry.Source), entry.ID.String())
		require.NoError(t, err)
	})
	consumer := newManager()
	addCost := mallocs(func() { require.NoError(t, consumer.AddNode(ctx, entry, deps)) })
	require.Less(t, addCost, parseCost/4,
		"AddNode parsed a source that the cache proves compiled before")

	changed := newManager()
	broken := entry
	broken.Source = entry.Source + "\nlocal = 1\n"
	require.Error(t, changed.AddNode(ctx, broken, deps), "a changed source must still be parsed")
}
