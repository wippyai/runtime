// SPDX-License-Identifier: MPL-2.0

package websocket

import (
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	lua "github.com/wippyai/go-lua"
)

func TestWebSocketDurationUnits(t *testing.T) {
	for _, v := range []lua.LValue{lua.LInteger(250), lua.LNumber(250), lua.LString("250ms")} {
		d, ok := parseDuration(v)
		require.True(t, ok, "duration type %T", v)
		require.Equal(t, 250*time.Millisecond, d)
	}
}

func TestWebSocketDurationBounds(t *testing.T) {
	const maxMillis = math.MaxInt64 / int64(time.Millisecond)
	const minMillis = math.MinInt64 / int64(time.Millisecond)
	for _, ms := range []int64{minMillis, maxMillis} {
		for _, v := range []lua.LValue{lua.LInteger(ms), lua.LNumber(ms)} {
			d, ok := parseDuration(v)
			require.True(t, ok)
			require.Equal(t, time.Duration(ms)*time.Millisecond, d)
		}
	}
	for _, v := range []lua.LValue{lua.LInteger(maxMillis + 1), lua.LInteger(minMillis - 1), lua.LNumber(maxMillis + 1), lua.LNumber(minMillis - 1), lua.LNumber(math.NaN()), lua.LNumber(math.Inf(1))} {
		_, ok := parseDuration(v)
		require.False(t, ok)
	}
}
