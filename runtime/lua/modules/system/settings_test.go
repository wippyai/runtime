// SPDX-License-Identifier: MPL-2.0

package system

import (
	"math"
	"runtime"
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
    assert(gc.get_percent() == 100)
    assert(gc.get_percent(false) == 100)
    assert(gc.set_percent(-1) == 100)
    assert(gc.set_percent(-1, false) == 100)
    local observed = assert(gc.get_percent(true))
    local previous = assert(gc.set_percent(150, true))
    assert(observed == -1 and previous == -1, "disabled setting was lost")
    assert(gc.set_percent(previous) == 150)
    assert(gc.get_percent(true) == observed)
    assert(gc.get_percent() == 100)
    assert(not pcall(gc.set_percent, 200, "invalid"))
    assert(gc.get_percent(true) == -1)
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

func TestInvalidNumericSettingsLeaveRuntimeUnchanged(t *testing.T) {
	const limit = 1 << 30
	procs := runtime.GOMAXPROCS(0)
	defer debug.SetMemoryLimit(debug.SetMemoryLimit(limit))
	defer debug.SetGCPercent(debug.SetGCPercent(137))
	l := lua.NewState()
	defer l.Close()
	lua.OpenErrors(l)
	l.SetContext(security.SetStrictMode(ctxapi.NewRootContext(), false))
	tbl, _ := Module.Build()
	l.SetGlobal("system", tbl)

	for _, tc := range []struct {
		value      lua.LValue
		name, call string
	}{
		{lua.LInteger(1 << 31), "GC overflow", "gc.set_percent"},
		{lua.LInteger(1<<32 + 1), "GC wraparound", "gc.set_percent"},
		{lua.LNumber(-1.5), "fractional GC", "gc.set_percent"},
		{lua.LNumber(math.Inf(-1)), "infinite GC", "gc.set_percent"},
		{lua.LNumber(math.NaN()), "NaN GC", "gc.set_percent"},
		{lua.LNumber(limit + 1.5), "fractional bytes", "memory.set_limit"},
		{lua.LNumber(-1.5), "fractional unlimited", "memory.set_limit"},
		{lua.LNumber(1 << 63), "overflow bytes", "memory.set_limit"},
		{lua.LNumber(math.NaN()), "NaN bytes", "memory.set_limit"},
		{lua.LInteger(1<<32 + 1), "processor count wraparound", "runtime.max_procs"},
		{lua.LNumber(1.5), "fractional processor count", "runtime.max_procs"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l.SetGlobal("input", tc.value)
			err := l.DoString(`
				local previous, err = system.` + tc.call + `(input)
				assert(previous == nil and err:kind() == errors.INVALID and not err:retryable())
			`)
			require.Equal(t, procs, runtime.GOMAXPROCS(0))
			require.Equal(t, 137, debug.SetGCPercent(137))
			require.Equal(t, int64(limit), debug.SetMemoryLimit(limit))
			require.NoError(t, err)
		})
	}
}

func TestGCPercentBoundaries(t *testing.T) {
	defer debug.SetGCPercent(debug.SetGCPercent(137))
	l := lua.NewState()
	defer l.Close()
	l.SetContext(security.SetStrictMode(ctxapi.NewRootContext(), false))
	tbl, _ := Module.Build()
	l.SetGlobal("system", tbl)
	require.NoError(t, l.DoString(`
		local gc = system.gc
		assert(gc.set_percent(-4294967296) == 137)
		assert(gc.get_percent(true) == -1)
		assert(gc.set_percent(2147483647, true) == -1)
		assert(gc.get_percent() == 2147483647)
		assert(gc.set_percent(150.0) == 2147483647)
		assert(gc.get_percent() == 150)
	`))
}
