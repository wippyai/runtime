// SPDX-License-Identifier: MPL-2.0

package websocket

import (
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
