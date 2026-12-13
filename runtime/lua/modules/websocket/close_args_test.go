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
		args   string
		reason string
		code   int
	}{
		{args: "", code: 1000},
		{args: "nil, 'done'", code: 1000, reason: "done"},
		{args: "1000, 'done'", code: 1000, reason: "done"},
		{args: "1011", code: 1011},
		{args: "3000", code: 3000},
		{args: "4999", code: 4999},
		{args: "1000, string.rep('é', 61) .. 'a'", code: 1000, reason: strings.Repeat("é", 61) + "a"},
		{args: "websocket.CLOSE_CODES.NO_STATUS", code: 1005},
		{args: "1005, ''", code: 1005},
		{args: "1004"},
		{args: "1005, 'ignored'"},
		{args: "1006"},
		{args: "1015"},
		{args: "2000"},
		{args: "5000"},
		{args: "1000.5"},
		{args: "'1000'"},
		{args: "1000, string.rep('é', 62)"},
		{args: "1000, string.char(255)"},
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
				require.Equal(t, tc.reason, y.Reason)
				return
			}
			require.Equal(t, lua.ResumeOK, state)
			require.Len(t, values, 2)
			require.Equal(t, lua.LNil, values[0])
			require.Equal(t, lua.Invalid, values[1].(*lua.Error).Kind())
		})
	}
}
