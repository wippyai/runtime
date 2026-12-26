// SPDX-License-Identifier: MPL-2.0

package wsrelay

import (
	"context"
	"errors"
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
	inbox chan chan *relay.Package
	wsRecordingHost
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

// Cross-node failover emits topology.MonitorDown rather than topology.Exit.
// That must also close with a restart status so clients reconnect.
func TestClose_TargetMonitorDownDoesNotLookLikeACleanClose(t *testing.T) {
	conn, inbox := startInboxRelay(t)
	target := targetPID(t)

	inbox <- relay.NewPackage(topology.SystemPID, pid.PID{}, topology.TopicEvents,
		payload.New(&topology.ExitEvent{From: target, Kind: topology.MonitorDown}))

	status, detail := readCloseStatus(t, conn)
	assert.NotEqual(t, websocket.StatusNormalClosure, status, "monitor down must not read as a normal closure: %s", detail)
	assert.Equal(t, websocket.StatusServiceRestart, status)
	assert.Contains(t, detail, "target process exited")
}

type failingSetupTopology struct {
	registerErr error
	monitorErr  error
	wsRecordingTopology
}

func (t *failingSetupTopology) Register(p pid.PID) error {
	if t.registerErr != nil {
		return t.registerErr
	}
	return t.wsRecordingTopology.Register(p)
}

func (t *failingSetupTopology) Monitor(caller, target pid.PID) error {
	if t.monitorErr != nil {
		return t.monitorErr
	}
	return t.wsRecordingTopology.Monitor(caller, target)
}

func (t *failingSetupTopology) Demonitor(caller, target pid.PID) error {
	t.events.add("demonitor")
	return t.wsRecordingTopology.Demonitor(caller, target)
}

type failingJoinNode struct {
	sendErr error
	wsRecordingNode
}

func (n *failingJoinNode) Send(pkg *relay.Package) error {
	if n.sendErr != nil && len(pkg.Messages) > 0 && pkg.Messages[0].Topic == JoinTopic {
		return n.sendErr
	}
	return n.wsRecordingNode.Send(pkg)
}

// Serve setup failures happen while a target is restarting or migrating; closing with
// StatusNormalClosure would prevent clients from reconnecting and skipping cleanup would leak resources.
func TestClose_ServeSetupFailuresDoNotLookLikeCleanCloseAndReleaseResources(t *testing.T) {
	cases := []struct {
		registerErr    error
		monitorErr     error
		joinErr        error
		name           string
		wantReason     string
		wantComplete   int
		wantDemonitors int
		wantStatus     websocket.StatusCode
	}{
		{
			name:           "register_failed",
			registerErr:    errors.New("register failed"),
			wantStatus:     websocket.StatusInternalError,
			wantReason:     "Failed to register WebSocket PID",
			wantComplete:   0,
			wantDemonitors: 0,
		},
		{
			name:           "monitor_failed",
			monitorErr:     errors.New("target gone"),
			wantStatus:     websocket.StatusServiceRestart,
			wantReason:     "Failed to monitor target PID",
			wantComplete:   1,
			wantDemonitors: 0,
		},
		{
			name:           "join_failed",
			joinErr:        errors.New("process not found"),
			wantStatus:     websocket.StatusServiceRestart,
			wantReason:     "Failed to send join notification",
			wantComplete:   1,
			wantDemonitors: 1,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			events := &wsEventLog{}
			appCtx, appFrame := contextapi.OpenFrameContext(context.Background())
			frameProbeKey := &contextapi.Key{Name: "wsrelay.setup.fail.probe." + tc.name, Inherit: true}
			require.NoError(t, appFrame.Set(frameProbeKey, wsFrameReleaseProbe{events: events}))
			appFrame.Seal()
			defer contextapi.ReleaseFrameContext(appFrame)

			host := &wsRecordingHost{events: events}
			topo := &failingSetupTopology{
				registerErr:         tc.registerErr,
				monitorErr:          tc.monitorErr,
				wsRecordingTopology: wsRecordingTopology{events: events},
			}
			node := &failingJoinNode{
				sendErr:         tc.joinErr,
				wsRecordingNode: wsRecordingNode{host: host},
			}
			manager := &RelayManager{
				appCtx:     appCtx,
				logger:     zap.NewNop(),
				pidGen:     &wsPIDGenerator{},
				node:       node,
				topo:       topo,
				transcoder: wsRecordingTranscoder{},
			}

			done := make(chan struct{})
			relayHandler := manager.CreateMiddleware(nil)(relayHeaderHandler())
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				defer close(done)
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
			defer server.Close()

			header := http.Header{"Origin": {server.URL}}
			conn, _, err := websocket.Dial(t.Context(), websocketURL(server.URL), &websocket.DialOptions{HTTPHeader: header}) //nolint:bodyclose // coder/websocket transfers the successful response body to Conn.
			require.NoError(t, err)
			defer func() { _ = conn.CloseNow() }()

			status, detail := readCloseStatus(t, conn)
			assert.NotEqual(t, websocket.StatusNormalClosure, status, "setup failure must not read as normal closure: %s", detail)
			assert.Equal(t, tc.wantStatus, status)
			assert.Contains(t, detail, tc.wantReason)

			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("relay handler did not return after setup failure")
			}

			assert.Equal(t, 1, host.attachCount())
			assert.Equal(t, 1, host.detachCount(), "setup failure must detach from relay host")
			assert.Equal(t, tc.wantComplete, topo.completeCount())
			assert.Equal(t, tc.wantDemonitors, events.count("demonitor"))
			assert.Equal(t, 1, events.count("frame-close"), "setup failure must release connection frame context")
		})
	}
}

func attachHandoffSocketWithPeer(t *testing.T, conn *Connection) *websocket.Conn {
	t.Helper()
	accepted := make(chan *websocket.Conn, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := websocket.Accept(w, r, nil)
		if err == nil {
			accepted <- ws
		}
	}))
	t.Cleanup(server.Close)
	peer, _, err := websocket.Dial(t.Context(), websocketURL(server.URL), nil) //nolint:bodyclose // coder/websocket transfers the successful response body to Conn.
	require.NoError(t, err)
	t.Cleanup(func() { _ = peer.CloseNow() })
	conn.conn = <-accepted
	t.Cleanup(func() { _ = conn.conn.CloseNow() })
	return peer
}

// Target handoff failures during live upgrade or failover must not look like a clean close.
func TestClose_HandoffFailuresDoNotLookLikeCleanClose(t *testing.T) {
	t.Run("monitor_new_target_failed", func(t *testing.T) {
		conn, _, topo := newHandoffConnection(t)
		peer := attachHandoffSocketWithPeer(t, conn)
		topo.monitor = func() error { return errors.New("monitor failed") }

		done := make(chan struct{})
		go func() {
			defer close(done)
			conn.handleTargetPIDChange(RelayCommand{TargetPID: handoffAddress("new")})
		}()

		status, detail := readCloseStatus(t, peer)
		assert.NotEqual(t, websocket.StatusNormalClosure, status, "handoff monitor failure must not read as normal closure: %s", detail)
		assert.Equal(t, websocket.StatusServiceRestart, status)
		assert.Contains(t, detail, "Failed to monitor new target PID")
		waitHandoff(t, done)
	})

	t.Run("join_new_target_failed", func(t *testing.T) {
		conn, node, _ := newHandoffConnection(t)
		peer := attachHandoffSocketWithPeer(t, conn)
		node.beforeSend = func(pkg *relay.Package) error {
			if len(pkg.Messages) > 0 && pkg.Messages[0].Topic == JoinTopic {
				return errors.New("join failed")
			}
			return nil
		}

		done := make(chan struct{})
		go func() {
			defer close(done)
			conn.handleTargetPIDChange(RelayCommand{TargetPID: handoffAddress("new")})
		}()

		status, detail := readCloseStatus(t, peer)
		assert.NotEqual(t, websocket.StatusNormalClosure, status, "handoff join failure must not read as normal closure: %s", detail)
		assert.Equal(t, websocket.StatusServiceRestart, status)
		assert.Contains(t, detail, "Failed to join new target PID")
		waitHandoff(t, done)
	})
}
