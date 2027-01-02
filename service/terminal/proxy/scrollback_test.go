// SPDX-License-Identifier: MPL-2.0

package proxy

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	ttyapi "github.com/wippyai/runtime/api/tty"
)

func newScrollbackProxy(t testing.TB, surface ttyapi.Surface, width, height int, options ...Option) *Proxy {
	t.Helper()
	proxy, err := New(&testProcess{input: make(chan []byte, 1)}, surface, width, height, options...)
	require.NoError(t, err)
	return proxy
}

func writeNumberedLines(t testing.TB, proxy *Proxy, count int) {
	t.Helper()
	var out strings.Builder
	for i := 1; i <= count; i++ {
		fmt.Fprintf(&out, "\r\n%d", i)
	}
	_, err := proxy.writeOutput([]byte(out.String()))
	require.NoError(t, err)
}

func resize(t *testing.T, proxy *Proxy, width, height int) {
	t.Helper()
	require.NoError(t, proxy.handle(ttyapi.Event{Type: "resize", Width: width, Height: height}))
}

func TestProxyDefaultScrollbackFollowsViewportWidth(t *testing.T) {
	for _, options := range [][]Option{nil, {WithScrollback(0)}} {
		for width, lines := range map[int]int{1: 256, 80: 256, 81: 252, 150: 136, 200: 102, 65535: 1} {
			proxy := newScrollbackProxy(t, &testSurface{}, width, 4, options...)
			require.Equal(t, lines, proxy.historyLimit(), "width %d", width)
		}
	}
}

func TestProxyRequestedScrollbackSurvivesResize(t *testing.T) {
	proxy := newScrollbackProxy(t, &testSurface{}, 80, 2, WithScrollback(5000))
	require.Equal(t, 5000, proxy.historyLimit())
	writeNumberedLines(t, proxy, 6000)
	require.Equal(t, 5000, proxy.historyLen())

	resize(t, proxy, 200, 2)
	require.Equal(t, 5000, proxy.historyLimit())
	require.Equal(t, 5000, proxy.historyLen())

	resize(t, proxy, 80, 10)
	require.Equal(t, 5000, proxy.historyLimit())
}

func TestProxyRequestedScrollbackBelowDefaultIsHonoured(t *testing.T) {
	proxy := newScrollbackProxy(t, &testSurface{}, 80, 2, WithScrollback(10))
	writeNumberedLines(t, proxy, 100)
	require.Equal(t, 10, proxy.historyLen())
	resize(t, proxy, 40, 2)
	require.Equal(t, 10, proxy.historyLimit())
}

func TestProxyRequestedScrollbackStaysWithinCellBudget(t *testing.T) {
	proxy := newScrollbackProxy(t, &testSurface{}, 209, 4, WithScrollback(MaxScrollback))
	require.Equal(t, MaxScrollback, proxy.historyLimit())
	writeNumberedLines(t, proxy, MaxScrollback+10)

	for _, width := range []int{210, 1000, 65535, 80} {
		resize(t, proxy, width, 4)
		limit := proxy.historyLimit()
		require.Equal(t, min(MaxScrollback, requestedScrollbackCellBudget/width), limit, "width %d", width)
		require.LessOrEqual(t, proxy.historyLen(), limit)
		require.LessOrEqual(t, proxy.historyLen()*width, requestedScrollbackCellBudget)
	}
}

func TestProxyRejectsScrollbackOutsideRange(t *testing.T) {
	for _, lines := range []int{-1, MaxScrollback + 1} {
		_, err := New(&testProcess{input: make(chan []byte, 1)}, &testSurface{}, 80, 24, WithScrollback(lines))
		require.ErrorIs(t, err, ErrInvalidScrollback, "lines %d", lines)
	}
}

func TestProxyWheelReachesRequestedHistory(t *testing.T) {
	surface := &testSurface{}
	proxy := newScrollbackProxy(t, surface, 80, 2, WithScrollback(3000))
	// Lines 1..3002 leave 3000 of them above a two-row screen after the
	// initial blank line is evicted.
	writeNumberedLines(t, proxy, 3002)
	for range 3000/scrollLinesPerWheel + 1 {
		require.NoError(t, proxy.handle(wheel("wheel_up")))
	}
	require.Equal(t, []string{"1", "2"}, surface.rows)
}

// fullHistoryProxy and freshProxy show the same live screen; only their
// retained history differs.
func presentProxies(t testing.TB) (fresh, full *Proxy) {
	t.Helper()
	fresh = newScrollbackProxy(t, &testSurface{}, 80, 24, WithScrollback(MaxScrollback))
	full = newScrollbackProxy(t, &testSurface{}, 80, 24, WithScrollback(MaxScrollback))
	line := "\r\n" + strings.Repeat("x", 80)
	_, err := fresh.writeOutput([]byte(strings.Repeat(line, 24)))
	require.NoError(t, err)
	_, err = full.writeOutput([]byte(strings.Repeat(line, MaxScrollback+30)))
	require.NoError(t, err)
	require.Equal(t, MaxScrollback, full.historyLen())
	return fresh, full
}

func TestProxyPresentCostIsIndependentOfHistoryLength(t *testing.T) {
	fresh, full := presentProxies(t)
	allocations := func(proxy *Proxy) float64 {
		return testing.AllocsPerRun(50, func() { require.NoError(t, proxy.present()) })
	}
	live := allocations(fresh)
	require.Equal(t, live, allocations(full))
	full.viewOffset = MaxScrollback
	require.Equal(t, live, allocations(full))
}

func BenchmarkProxyPresentHistory(b *testing.B) {
	fresh, full := presentProxies(b)
	for _, history := range []struct {
		proxy  *Proxy
		name   string
		offset int
	}{
		{name: "empty", proxy: fresh},
		{name: "full_live", proxy: full},
		{name: "full_scrolled", proxy: full, offset: MaxScrollback},
	} {
		b.Run(history.name, func(b *testing.B) {
			history.proxy.viewOffset = history.offset
			b.ReportAllocs()
			for b.Loop() {
				if err := history.proxy.present(); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
