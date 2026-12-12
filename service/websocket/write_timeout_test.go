// SPDX-License-Identifier: MPL-2.0

package websocket

import (
	"context"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/require"
	wsapi "github.com/wippyai/runtime/api/service/websocket"
)

func TestSendHonorsConnectionWriteTimeout(t *testing.T) {
	for _, tc := range []struct {
		name          string
		writeTimeout  time.Duration
		callerTimeout time.Duration
	}{
		{"configured timeout", 25 * time.Millisecond, 5 * time.Second},
		{"shorter caller deadline", 5 * time.Second, 25 * time.Millisecond},
		{"default uses caller deadline", 0, 25 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := readOnlyServer(t)
			defer srv.Close()
			ctx, store := setupTestContext()
			defer store.Close()
			d := NewDispatcher()
			var id uint64
			d.executeConnect(ctx, wsapi.ConnectCmd{URL: "ws" + srv.URL[4:], WriteTimeout: tc.writeTimeout}, 1, &testReceiver{fn: func(_ uint64, data any, err error) {
				require.NoError(t, err)
				id = data.(uint64)
			}})
			entry, err := GetRegistry(ctx).get(id)
			require.NoError(t, err)
			// Hold the writer so the next send must wait, independent of socket buffer sizes.
			writer, err := entry.conn.Writer(ctx, websocket.MessageText)
			require.NoError(t, err)
			defer writer.Close()
			parent, cancel := context.WithTimeout(ctx, tc.callerTimeout)
			defer cancel()
			var sendErr error
			d.executeSend(parent, wsapi.SendCmd{ConnID: id, Data: []byte("blocked")}, 2, &testReceiver{fn: func(_ uint64, _ any, err error) { sendErr = err }})
			require.Error(t, sendErr)
			if tc.writeTimeout > 0 && tc.writeTimeout < tc.callerTimeout {
				require.NoError(t, parent.Err())
			} else {
				require.ErrorIs(t, parent.Err(), context.DeadlineExceeded)
			}
		})
	}
}
