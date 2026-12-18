// SPDX-License-Identifier: MPL-2.0

package wsrelay

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	contextapi "github.com/wippyai/runtime/api/context"
	"github.com/wippyai/runtime/api/payload"
	"github.com/wippyai/runtime/api/pid"
	"github.com/wippyai/runtime/api/relay"
	httpapi "github.com/wippyai/runtime/api/service/http"
	"github.com/wippyai/runtime/api/topology"
	"go.uber.org/zap"
)

// inboxHost hands the connection's inbox to the test so it can deliver what the relay would deliver.
type inboxHost struct {
	wsRecordingHost
	inbox chan chan *relay.Package
}

func (h *inboxHost) Attach(_ pid.PID, inbox chan *relay.Package) (context.CancelFunc, error) {
	h.inbox <- inbox
	return func() {}, nil
}

// startInboxRelay serves a relay whose single connection can be fed relay packages.
func startInboxRelay(t *testing.T) (*websocket.Conn, chan *relay.Package) {
	t.Helper()
	events := &wsEventLog{}
	host := &inboxHost{wsRecordingHost: wsRecordingHost{events: events}, inbox: make(chan chan *relay.Package, 1)}
	manager := &RelayManager{
		appCtx:     context.Background(),
		logger:     zap.NewNop(),
		pidGen:     &wsPIDGenerator{},
		node:       &wsRecordingNode{host: &host.wsRecordingHost},
		topo:       &wsRecordingTopology{events: events},
		transcoder: wsRecordingTranscoder{},
	}
	relayHandler := manager.CreateMiddleware(nil)(relayHeaderHandler())
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		ctx, frame := contextapi.OpenFrameContext(req.Context())
		defer contextapi.ReleaseFrameContext(frame)
		if err := frame.Set(httpapi.ServerKey(), host); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if err := frame.Set(httpapi.ServerIDKey(), "app:test"); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		relayHandler.ServeHTTP(w, req.WithContext(ctx))
	}))
	t.Cleanup(server.Close)

	header := http.Header{"Origin": {server.URL}}
	conn, _, err := websocket.Dial(t.Context(), websocketURL(server.URL), &websocket.DialOptions{HTTPHeader: header}) //nolint:bodyclose // coder/websocket transfers the successful response body to Conn.
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.CloseNow() })

	select {
	case inbox := <-host.inbox:
		return conn, inbox
	case <-time.After(5 * time.Second):
		t.Fatal("the connection never attached to the relay host")
		return nil, nil
	}
}

func targetPID(t *testing.T) pid.PID {
	t.Helper()
	target, err := pid.ParsePID("{target|1}")
	require.NoError(t, err)
	return target
}

func readCloseStatus(t *testing.T, conn *websocket.Conn) (websocket.StatusCode, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	_, _, err := conn.Read(ctx)
	require.Error(t, err)
	return websocket.CloseStatus(err), err.Error()
}

// A client reconnects only after a close it did not ask for. When the relay target ends, the socket is closed with a
// code that tells the client to come back.
func TestClose_TargetProcessExitDoesNotLookLikeACleanClose(t *testing.T) {
	conn, inbox := startInboxRelay(t)
	target := targetPID(t)

	inbox <- relay.NewPackage(target, pid.PID{}, topology.TopicEvents,
		payload.New(&topology.ExitEvent{From: target, Kind: topology.Exit}))

	status, detail := readCloseStatus(t, conn)
	assert.NotEqual(t, websocket.StatusNormalClosure, status, "a hub that ended must not read as a normal closure: %s", detail)
	assert.Equal(t, websocket.StatusServiceRestart, status)
	assert.Contains(t, detail, "target process exited")
}

// A close the target asks for is an intentional, normal closure.
func TestClose_CloseRequestedByTheTargetStaysNormal(t *testing.T) {
	conn, inbox := startInboxRelay(t)
	target := targetPID(t)

	inbox <- relay.NewPackage(target, pid.PID{}, CloseTopic, payload.NewString("done"))

	status, _ := readCloseStatus(t, conn)
	assert.Equal(t, websocket.StatusNormalClosure, status)
}
