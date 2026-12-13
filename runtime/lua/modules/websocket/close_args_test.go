// SPDX-License-Identifier: MPL-2.0

package websocket

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	lua "github.com/wippyai/go-lua"
)

func TestCloseArgumentsBeforeDispatch(t *testing.T) {
	l := lua.NewState()
	defer l.Close()
	bind(l)
	conn := (&WsConnectYield{}).HandleResult(l, uint64(1), nil)[0]
	l.SetGlobal("conn", conn)
	for _, tc := range []struct {
		args string
		code int
	}{
		{"", 1000}, {"1000, 'done'", 1000}, {"1011", 1011}, {"3000", 3000}, {"4999", 4999},
		{"1000,'" + strings.Repeat("a", 123) + "'", 1000},
		{"1004", 0}, {"websocket.CLOSE_CODES.NO_STATUS", 1005}, {"1005, 'ignored'", 0}, {"1006", 0}, {"1015", 0}, {"2000", 0}, {"5000", 0}, {"1000.5", 0}, {"'1000'", 0},
		{"1000,'" + strings.Repeat("é", 62) + "'", 0}, {"1000,string.char(255)", 0},
	} {
		t.Run(tc.args, func(t *testing.T) {
			fn, err := l.LoadString("return conn:close(" + tc.args + ")")
			require.NoError(t, err)
			th, cancel := l.NewThread()
			if cancel != nil {
				defer cancel()
			}
			state, values, err := l.Resume(th, fn)
			require.NoError(t, err)
			if tc.code != 0 {
				require.Equal(t, lua.ResumeYield, state)
				y := values[len(values)-1].(*WsCloseYield)
				defer y.Release()
				require.Equal(t, tc.code, y.Code)
				return
			}
			require.Equal(t, lua.ResumeOK, state)
			require.Len(t, values, 2)
			require.Equal(t, lua.LNil, values[0])
			require.Equal(t, lua.Invalid, values[1].(*lua.Error).Kind())
		})
	}
}
