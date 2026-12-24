// SPDX-License-Identifier: MPL-2.0

package sserelay

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	contextapi "github.com/wippyai/runtime/api/context"
	"github.com/wippyai/runtime/api/payload"
	"github.com/wippyai/runtime/api/pid"
	"github.com/wippyai/runtime/api/relay"
	"github.com/wippyai/runtime/api/topology"
	sysrelay "github.com/wippyai/runtime/system/relay"
	"go.uber.org/zap"
)

type sseRemoteCapture struct {
	mu     sync.Mutex
	topics []relay.Topic
	dests  []pid.PID
}

func (r *sseRemoteCapture) Send(pkg *relay.Package) error {
	r.mu.Lock()
	for _, msg := range pkg.Messages {
		r.topics = append(r.topics, msg.Topic)
	}
	r.dests = append(r.dests, pkg.Target)
	r.mu.Unlock()
	relay.ReleasePackage(pkg)
	return nil
}

func (r *sseRemoteCapture) hasTopic(topic relay.Topic) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, t := range r.topics {
		if t == topic {
			return true
		}
	}
	return false
}

// TestSSERelay_RoutesToRemoteNodeTargetViaRouter verifies detached SSE relay
// sessions use relay.GetRouter(ctx) so join/leave notifications to a target PID
// hosted on another cluster node succeed instead of failing with "cannot route
// to external node".
func TestSSERelay_RoutesToRemoteNodeTargetViaRouter(t *testing.T) {
	localNode := sysrelay.NewNode("node-2")
	remoteSink := &sseRemoteCapture{}
	router := sysrelay.NewRouter(localNode, remoteSink)

	appCtx := contextapi.NewRootContext()
	appCtx = relay.WithNode(appCtx, localNode)
	appCtx = relay.WithRouter(appCtx, router)
	appCtx = topology.WithTopology(appCtx, newMockTopology())
	appCtx = payload.WithTranscoder(appCtx, &mockTranscoder{})

	mgr := NewSSERelay(appCtx, zap.NewNop(), &testPIDGen{})
	handler := mgr.middlewareHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set(RelayHeader, `{"target_pid":"{node-1@app:central|0x00001}"}`)
	}), []string{"*"})

	reqCtx, cancelReq := context.WithCancel(context.Background())
	defer cancelReq()
	req := withFrame(t, newTestRequest(t, "http://example.com/sse").WithContext(reqCtx))
	w := httptest.NewRecorder()

	done := make(chan struct{})
	go func() {
		defer close(done)
		handler.ServeHTTP(w, req)
	}()

	require.Eventually(t, func() bool {
		return remoteSink.hasTopic(JoinTopic)
	}, 2*time.Second, 10*time.Millisecond, "SSE join notification must route to remote node via router")

	cancelReq()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("SSE handler did not exit after request cancellation")
	}

	require.True(t, remoteSink.hasTopic(LeaveTopic), "SSE leave notification must route to remote node via router")

	remoteSink.mu.Lock()
	defer remoteSink.mu.Unlock()
	for _, dst := range remoteSink.dests {
		require.Equal(t, pid.NodeID("node-1"), dst.Node)
	}
}

func TestSSERelay_FallsBackToLocalNodeWhenRouterAbsent(t *testing.T) {
	localNode := sysrelay.NewNode("node-local")
	appCtx := relay.WithNode(contextapi.NewRootContext(), localNode)

	mgr := NewSSERelay(appCtx, zap.NewNop(), &testPIDGen{})
	require.Equal(t, localNode, mgr.node)
}
