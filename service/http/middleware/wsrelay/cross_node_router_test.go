// SPDX-License-Identifier: MPL-2.0

package wsrelay

import (
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/require"
	contextapi "github.com/wippyai/runtime/api/context"
	"github.com/wippyai/runtime/api/payload"
	"github.com/wippyai/runtime/api/pid"
	"github.com/wippyai/runtime/api/relay"
	httpapi "github.com/wippyai/runtime/api/service/http"
	"github.com/wippyai/runtime/api/topology"
	sysrelay "github.com/wippyai/runtime/system/relay"
	"go.uber.org/zap"
)

type crossNodeCaptureReceiver struct {
	mu     sync.Mutex
	topics []relay.Topic
	dests  []pid.PID
}

func (r *crossNodeCaptureReceiver) Send(pkg *relay.Package) error {
	r.mu.Lock()
	for _, msg := range pkg.Messages {
		r.topics = append(r.topics, msg.Topic)
	}
	r.dests = append(r.dests, pkg.Target)
	r.mu.Unlock()
	relay.ReleasePackage(pkg)
	return nil
}

func (r *crossNodeCaptureReceiver) hasTopic(topic relay.Topic) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, t := range r.topics {
		if t == topic {
			return true
		}
	}
	return false
}

func (r *crossNodeCaptureReceiver) snapshot() ([]relay.Topic, []pid.PID) {
	r.mu.Lock()
	defer r.mu.Unlock()
	topics := make([]relay.Topic, len(r.topics))
	copy(topics, r.topics)
	dests := make([]pid.PID, len(r.dests))
	copy(dests, r.dests)
	return topics, dests
}

// TestWebSocketRelay_RoutesToRemoteNodeTargetViaRouter reproduces the cluster
// failure where wsrelay held relay.GetNode(ctx) instead of relay.GetRouter(ctx)
// and failed sendJoinNotification with "cannot route to external node" whenever
// the target PID lived on another cluster node.
func TestWebSocketRelay_RoutesToRemoteNodeTargetViaRouter(t *testing.T) {
	localNode := sysrelay.NewNode("node-2")
	remoteSink := &crossNodeCaptureReceiver{}
	router := sysrelay.NewRouter(localNode, remoteSink)

	appCtx := contextapi.NewRootContext()
	appCtx = relay.WithNode(appCtx, localNode)
	appCtx = relay.WithRouter(appCtx, router)
	appCtx = topology.WithTopology(appCtx, &wsRecordingTopology{events: &wsEventLog{}})
	appCtx = payload.WithTranscoder(appCtx, wsRecordingTranscoder{})

	host := &wsRecordingHost{events: &wsEventLog{}}
	manager := NewWebSocketRelay(appCtx, zap.NewNop(), &wsPIDGenerator{})
	middleware := manager.CreateMiddleware(map[string]string{
		OptionAllowedOrigins: "*",
	})

	remoteTarget := "{node-1@app:central|0x00001}"
	inner := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set(RelayHeader, `{"target_pid":"`+remoteTarget+`"}`)
	})

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, fc := contextapi.OpenFrameContext(r.Context())
		defer contextapi.ReleaseFrameContext(fc)
		require.NoError(t, fc.Set(httpapi.ServerKey(), host))
		require.NoError(t, fc.Set(httpapi.ServerIDKey(), "app:gateway"))
		middleware(inner).ServeHTTP(w, r.WithContext(ctx))
	}))
	defer server.Close()

	conn, resp, err := websocket.Dial(t.Context(), websocketURL(server.URL), nil) //nolint:bodyclose // coder/websocket owns resp.Body on upgrade
	require.NoError(t, err)
	require.Equal(t, http.StatusSwitchingProtocols, resp.StatusCode)

	require.Eventually(t, func() bool {
		return remoteSink.hasTopic(JoinTopic)
	}, 2*time.Second, 10*time.Millisecond, "join notification must route to remote node via router")

	require.NoError(t, conn.Write(t.Context(), websocket.MessageText, []byte(`{"ping":true}`)))
	require.Eventually(t, func() bool {
		return remoteSink.hasTopic(MessageTopic)
	}, 2*time.Second, 10*time.Millisecond, "websocket messages must route to remote node via router")

	require.NoError(t, conn.Close(websocket.StatusNormalClosure, "done"))
	require.Eventually(t, func() bool {
		return remoteSink.hasTopic(LeaveTopic)
	}, 2*time.Second, 10*time.Millisecond, "leave notification must route to remote node via router")

	_, dests := remoteSink.snapshot()
	for _, dst := range dests {
		require.Equal(t, pid.NodeID("node-1"), dst.Node)
	}
}

func TestWebSocketRelay_FallsBackToLocalNodeWhenRouterAbsent(t *testing.T) {
	localNode := sysrelay.NewNode("node-local")
	appCtx := relay.WithNode(contextapi.NewRootContext(), localNode)

	manager := NewWebSocketRelay(appCtx, zap.NewNop(), &wsPIDGenerator{})
	require.Equal(t, localNode, manager.node)
}
