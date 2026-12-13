// SPDX-License-Identifier: MPL-2.0

package system

import (
	"math"
	"runtime/debug"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	lua "github.com/wippyai/go-lua"
	ctxapi "github.com/wippyai/runtime/api/context"
	"github.com/wippyai/runtime/api/security"
)

// Only the test process owns these settings. Do not run in parallel.
func TestSettingsRoundTrip(t *testing.T) {
	l := lua.NewState()
	defer l.Close()
	l.SetContext(security.SetStrictMode(ctxapi.NewRootContext(), false))
	tbl, _ := Module.Build()
	l.SetGlobal("system", tbl)
	t.Run("disabled GC", func(t *testing.T) {
		defer debug.SetGCPercent(debug.SetGCPercent(-1))
		require.NoError(t, l.DoString(`
    local gc = system.gc
    local observed = assert(gc.get_percent())
    local previous = assert(gc.set_percent(150))
    assert(observed == -1 and previous == -1, "disabled setting was lost")
    assert(gc.set_percent(previous) == 150)
    assert(gc.get_percent() == observed)
  `))
	})
	for _, limit := range []int64{math.MaxInt64, 1<<53 + 1} {
		t.Run("memory", func(t *testing.T) {
			defer debug.SetMemoryLimit(debug.SetMemoryLimit(limit))
			require.NoError(t, l.DoString(`
    local memory = system.memory
    local observed = assert(memory.get_limit())
    local previous = assert(memory.set_limit(1073741824))
    assert(memory.set_limit(previous) == 1073741824)
    assert(memory.set_limit(observed) == previous)
    local restored = memory.get_limit()
    assert(observed == restored)
  `))
			require.Equal(t, limit, debug.SetMemoryLimit(-1))
		})
	}
}

func TestConcurrentGCPercentReads(t *testing.T) {
	defer debug.SetGCPercent(debug.SetGCPercent(137))
	var workers sync.WaitGroup
	for range 8 {
		workers.Go(func() {
			l := lua.NewState()
			defer l.Close()
			l.SetContext(security.SetStrictMode(ctxapi.NewRootContext(), false))
			for range 100 {
				getGCPercent(l)
				if l.Get(-1) != lua.LNil || l.Get(-2) != lua.LNumber(137) {
					t.Error("GC target changed while reading")
					return
				}
				l.Pop(2)
			}
		})
	}
	workers.Wait()
}
