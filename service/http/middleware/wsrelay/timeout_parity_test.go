// SPDX-License-Identifier: MPL-2.0

package wsrelay

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	lua "github.com/wippyai/go-lua"
	contextapi "github.com/wippyai/runtime/api/context"
	"github.com/wippyai/runtime/api/payload"
	"github.com/wippyai/runtime/api/pid"
	"github.com/wippyai/runtime/api/registry"
	"github.com/wippyai/runtime/api/relay"
	httpapi "github.com/wippyai/runtime/api/service/http"
	luapayload "github.com/wippyai/runtime/runtime/lua/engine/payload"
	syspayload "github.com/wippyai/runtime/system/payload"
	jsonpayload "github.com/wippyai/runtime/system/payload/json"
	"go.uber.org/zap"
)

type timeoutCaptureNode struct {
	wsRecordingNode
	topics []relay.Topic
	mu     sync.Mutex
}

func (n *timeoutCaptureNode) Send(pkg *relay.Package) error {
	n.mu.Lock()
	for _, msg := range pkg.Messages {
		n.topics = append(n.topics, msg.Topic)
	}
	n.mu.Unlock()
	relay.ReleasePackage(pkg)
	return nil
}

func (n *timeoutCaptureNode) topicCount(topic relay.Topic) int {
	n.mu.Lock()
	defer n.mu.Unlock()
	count := 0
	for _, t := range n.topics {
		if t == topic {
			count++
		}
	}
	return count
}

type timeoutInboxHost struct {
	inbox chan chan *relay.Package
	wsRecordingHost
}

func (h *timeoutInboxHost) Attach(p pid.PID, inbox chan *relay.Package) (context.CancelFunc, error) {
	cancel, err := h.wsRecordingHost.Attach(p, inbox)
	if err != nil {
		return nil, err
	}
	h.inbox <- inbox
	return cancel, nil
}

type timeoutTestHarness struct {
	server *httptest.Server
	host   *timeoutInboxHost
	node   *timeoutCaptureNode
	topo   *wsRecordingTopology
	events *wsEventLog
	done   chan struct{}
}

func startTimeoutRelayHarness(t *testing.T, relayCfg RelayCommand, tc payload.Transcoder) (*timeoutTestHarness, *websocket.Conn, chan *relay.Package) {
	t.Helper()
	events := &wsEventLog{}
	appCtx, appFrame := contextapi.OpenFrameContext(context.Background())
	frameProbeKey := &contextapi.Key{Name: "wsrelay.timeout.frame.probe." + t.Name(), Inherit: true}
	require.NoError(t, appFrame.Set(frameProbeKey, wsFrameReleaseProbe{events: events}))
	appFrame.Seal()
	t.Cleanup(func() { contextapi.ReleaseFrameContext(appFrame) })

	host := &timeoutInboxHost{
		wsRecordingHost: wsRecordingHost{events: events},
		inbox:           make(chan chan *relay.Package, 4),
	}
	node := &timeoutCaptureNode{wsRecordingNode: wsRecordingNode{host: &host.wsRecordingHost}}
	topo := &wsRecordingTopology{events: events}
	if tc == nil {
		tc = newRealTestTranscoder()
	}

	manager := &RelayManager{
		appCtx:     appCtx,
		logger:     zap.NewNop(),
		pidGen:     &wsPIDGenerator{},
		node:       node,
		topo:       topo,
		transcoder: tc,
	}

	rawCfg, err := json.Marshal(relayCfg)
	require.NoError(t, err)

	done := make(chan struct{})
	var doneOnce sync.Once
	relayHandler := manager.CreateMiddleware(nil)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set(RelayHeader, string(rawCfg))
	}))

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		defer doneOnce.Do(func() { close(done) })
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
	conn, resp, err := websocket.Dial(t.Context(), websocketURL(server.URL), &websocket.DialOptions{HTTPHeader: header}) //nolint:bodyclose // coder/websocket owns resp.Body on upgrade.
	require.NoError(t, err)
	require.Equal(t, http.StatusSwitchingProtocols, resp.StatusCode)
	t.Cleanup(func() { _ = conn.CloseNow() })

	var inbox chan *relay.Package
	select {
	case inbox = <-host.inbox:
	case <-time.After(5 * time.Second):
		t.Fatal("connection never attached to relay host")
	}

	h := &timeoutTestHarness{
		server: server,
		host:   host,
		node:   node,
		topo:   topo,
		events: events,
		done:   done,
	}
	return h, conn, inbox
}

func newRealTestTranscoder() payload.Transcoder {
	tr := syspayload.NewTranscoder()
	jsonpayload.Register(tr)
	luapayload.Register(tr)
	return tr
}

func TestTimeout_ValidationRejectsInvalidAndNegativeDurationsBeforeUpgrade(t *testing.T) {
	cases := []struct {
		name     string
		header   string
		wantSub  string
		wantBody bool
	}{
		{
			name:    "invalid idle_timeout",
			header:  `{"target_pid":"{target|1}","idle_timeout":"not-a-duration"}`,
			wantSub: "idle_timeout",
		},
		{
			name:    "negative idle_timeout",
			header:  `{"target_pid":"{target|1}","idle_timeout":"-1s"}`,
			wantSub: "non-negative",
		},
		{
			name:    "invalid hard_timeout",
			header:  `{"target_pid":"{target|1}","hard_timeout":"bad"}`,
			wantSub: "hard_timeout",
		},
		{
			name:    "negative hard_timeout",
			header:  `{"target_pid":"{target|1}","hard_timeout":"-250ms"}`,
			wantSub: "non-negative",
		},
		{
			name:    "invalid heartbeat_interval",
			header:  `{"target_pid":"{target|1}","heartbeat_interval":"oops"}`,
			wantSub: "heartbeat_interval",
		},
		{
			name:    "negative heartbeat_interval",
			header:  `{"target_pid":"{target|1}","heartbeat_interval":"-5s"}`,
			wantSub: "non-negative",
		},
		{
			name:     "negative idle_timeout with downstream write",
			header:   `{"target_pid":"{target|1}","idle_timeout":"-1s"}`,
			wantSub:  "idle_timeout",
			wantBody: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			events := &wsEventLog{}
			manager := newRecordingRelayManager(context.Background(), events)
			handler := manager.middlewareHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set(RelayHeader, tc.header)
				if tc.wantBody {
					w.WriteHeader(http.StatusAccepted)
					_, _ = w.Write([]byte("downstream must not commit"))
				}
			}), nil, DefaultReadLimit)
			writer := newUpgradeRecordingWriter()

			handler.ServeHTTP(writer, websocketRequest("http://example.com/relay"))

			assert.Equal(t, http.StatusBadRequest, writer.Code)
			assert.Contains(t, writer.Body.String(), tc.wantSub)
			assert.NotContains(t, writer.Body.String(), "downstream must not commit")
			assert.Zero(t, writer.hijacks.Load(), "invalid timeout must fail before websocket upgrade")
			assert.Empty(t, events.snapshot(), "invalid timeout must not attach")
			assert.Zero(t, manager.topo.(*wsRecordingTopology).operationCount(), "invalid timeout must not mutate topology")
		})
	}
}

func TestNewConnection_Validation(t *testing.T) {
	serverID := registry.NewID("app", "server")
	target := targetPID(t)
	host := &wsRecordingHost{}
	node := &wsRecordingNode{host: host}
	topo := &wsRecordingTopology{events: &wsEventLog{}}
	tc := wsRecordingTranscoder{}
	pg := &wsPIDGenerator{}

	_, err := NewConnection(context.Background(), nil, nil, target, RelayCommand{}, MessageTopic, serverID, nil, node, topo, tc, pg, zap.NewNop())
	assert.ErrorIs(t, err, ErrHostRequired)

	_, err = NewConnection(context.Background(), nil, nil, target, RelayCommand{}, MessageTopic, serverID, host, nil, topo, tc, pg, zap.NewNop())
	assert.ErrorIs(t, err, ErrNodeRequired)

	_, err = NewConnection(context.Background(), nil, nil, target, RelayCommand{}, MessageTopic, serverID, host, node, nil, tc, pg, zap.NewNop())
	assert.ErrorIs(t, err, ErrTopologyRequired)

	_, err = NewConnection(context.Background(), nil, nil, target, RelayCommand{}, MessageTopic, serverID, host, node, topo, nil, pg, zap.NewNop())
	assert.ErrorIs(t, err, ErrTranscoderRequired)

	_, err = NewConnection(context.Background(), nil, nil, target, RelayCommand{}, MessageTopic, serverID, host, node, topo, tc, nil, zap.NewNop())
	assert.ErrorIs(t, err, ErrPIDGeneratorRequired)

	_, err = NewConnection(context.Background(), nil, nil, target, RelayCommand{HeartbeatInterval: "bad"}, MessageTopic, serverID, host, node, topo, tc, pg, zap.NewNop())
	assert.ErrorIs(t, err, ErrInvalidHeartbeatInterval)

	_, err = NewConnection(context.Background(), nil, nil, target, RelayCommand{HeartbeatInterval: "-1s"}, MessageTopic, serverID, host, node, topo, tc, pg, zap.NewNop())
	assert.ErrorIs(t, err, ErrInvalidHeartbeatInterval)

	_, err = NewConnection(context.Background(), nil, nil, target, RelayCommand{IdleTimeout: "bad"}, MessageTopic, serverID, host, node, topo, tc, pg, zap.NewNop())
	assert.ErrorIs(t, err, ErrInvalidIdleTimeout)

	_, err = NewConnection(context.Background(), nil, nil, target, RelayCommand{IdleTimeout: "-1s"}, MessageTopic, serverID, host, node, topo, tc, pg, zap.NewNop())
	assert.ErrorIs(t, err, ErrInvalidIdleTimeout)

	_, err = NewConnection(context.Background(), nil, nil, target, RelayCommand{HardTimeout: "bad"}, MessageTopic, serverID, host, node, topo, tc, pg, zap.NewNop())
	assert.ErrorIs(t, err, ErrInvalidHardTimeout)

	_, err = NewConnection(context.Background(), nil, nil, target, RelayCommand{HardTimeout: "-1s"}, MessageTopic, serverID, host, node, topo, tc, pg, zap.NewNop())
	assert.ErrorIs(t, err, ErrInvalidHardTimeout)

	assert.Zero(t, host.attachCount(), "failed validation must not attach to relay host")

	// Valid zero/nil-logger construction clones metadata and succeeds.
	meta := map[string]any{"role": "admin"}
	conn, err := NewConnection(context.Background(), nil, nil, target, RelayCommand{
		TargetPID:         target.String(),
		HeartbeatInterval: "0s",
		IdleTimeout:       "0s",
		HardTimeout:       "0s",
		Metadata:          meta,
	}, MessageTopic, serverID, host, node, topo, tc, pg, nil)
	require.NoError(t, err)
	meta["role"] = "user"
	assert.Equal(t, "admin", conn.config.Metadata["role"])
	assert.Equal(t, time.Duration(0), conn.heartbeatInterval)
	assert.Equal(t, time.Duration(0), conn.idleTimeout)
	assert.Equal(t, time.Duration(0), conn.hardTimeout)
	conn.Close("idle timeout")
	assert.Equal(t, "idle timeout", conn.CloseReason())
	conn.cleanupResources(false, false, false, false)
}

func TestTimeout_IdleTimeoutFiresAndHeartbeatsDoNotResetIt(t *testing.T) {
	h, conn, _ := startTimeoutRelayHarness(t, RelayCommand{
		TargetPID:         "{target|1}",
		HeartbeatInterval: "25ms",
		IdleTimeout:       "120ms",
	}, nil)

	status, detail := readCloseStatus(t, conn)
	assert.Equal(t, websocket.StatusNormalClosure, status)
	assert.Contains(t, detail, "idle timeout")

	select {
	case <-h.done:
	case <-time.After(5 * time.Second):
		t.Fatal("relay handler did not finish after idle timeout")
	}

	assert.GreaterOrEqual(t, h.node.topicCount(HeartbeatTopic), 2, "heartbeats should have fired without resetting idle_timeout")
	assert.Equal(t, 1, h.node.topicCount(JoinTopic))
	assert.Equal(t, 1, h.node.topicCount(LeaveTopic), "target must receive ws.leave on idle timeout")
	assert.Equal(t, 1, h.host.attachCount())
	assert.Equal(t, 1, h.host.detachCount())
	assert.Equal(t, 1, h.topo.registerCount())
	assert.Equal(t, 1, h.topo.completeCount())
	assert.Equal(t, 1, h.events.count("frame-close"))
}

func TestTimeout_IdleTimeoutResetByInboundClientMessages(t *testing.T) {
	h, conn, _ := startTimeoutRelayHarness(t, RelayCommand{
		TargetPID:         "{target|1}",
		HeartbeatInterval: "0s",
		IdleTimeout:       "120ms",
	}, nil)

	start := time.Now()
	for i := 0; i < 4; i++ {
		time.Sleep(55 * time.Millisecond)
		require.NoError(t, conn.Write(t.Context(), websocket.MessageText, []byte("ping-app")))
	}

	require.Eventually(t, func() bool {
		return h.node.topicCount(MessageTopic) == 4
	}, time.Second, 10*time.Millisecond)
	assert.GreaterOrEqual(t, time.Since(start), 200*time.Millisecond, "inbound messages must keep connection alive past initial idle_timeout")

	// Now go idle; connection should close after idle_timeout.
	status, detail := readCloseStatus(t, conn)
	assert.Equal(t, websocket.StatusNormalClosure, status)
	assert.Contains(t, detail, "idle timeout")

	select {
	case <-h.done:
	case <-time.After(5 * time.Second):
		t.Fatal("relay handler did not finish after idle timeout")
	}
	assert.Equal(t, 1, h.node.topicCount(LeaveTopic))
}

func TestTimeout_IdleTimeoutResetByOutboundServerMessages(t *testing.T) {
	h, conn, inbox := startTimeoutRelayHarness(t, RelayCommand{
		TargetPID:         "{target|1}",
		HeartbeatInterval: "0s",
		IdleTimeout:       "120ms",
	}, nil)

	target := targetPID(t)
	start := time.Now()
	for i := 0; i < 4; i++ {
		time.Sleep(55 * time.Millisecond)
		inbox <- relay.NewPackage(target, pid.PID{}, "server.update", payload.NewString("hello"))
		readCtx, cancel := context.WithTimeout(t.Context(), time.Second)
		_, data, err := conn.Read(readCtx)
		cancel()
		require.NoError(t, err)
		assert.Contains(t, string(data), `"server.update"`)
	}
	assert.GreaterOrEqual(t, time.Since(start), 200*time.Millisecond, "outbound messages must keep connection alive past initial idle_timeout")

	// Now stop sending; connection should close after idle_timeout.
	status, detail := readCloseStatus(t, conn)
	assert.Equal(t, websocket.StatusNormalClosure, status)
	assert.Contains(t, detail, "idle timeout")

	select {
	case <-h.done:
	case <-time.After(5 * time.Second):
		t.Fatal("relay handler did not finish after idle timeout")
	}
	assert.Equal(t, 1, h.node.topicCount(LeaveTopic))
}

func TestTimeout_HardTimeoutEnforcedDespiteContinuousTraffic(t *testing.T) {
	h, conn, _ := startTimeoutRelayHarness(t, RelayCommand{
		TargetPID:         "{target|1}",
		HeartbeatInterval: "0s",
		IdleTimeout:       "500ms",
		HardTimeout:       "150ms",
	}, nil)

	stopWriter := make(chan struct{})
	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		ticker := time.NewTicker(25 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stopWriter:
				return
			case <-ticker.C:
				if err := conn.Write(t.Context(), websocket.MessageText, []byte("keep-active")); err != nil {
					return
				}
			}
		}
	}()

	status, detail := readCloseStatus(t, conn)
	close(stopWriter)
	<-writerDone

	assert.Equal(t, websocket.StatusNormalClosure, status)
	assert.Contains(t, detail, "hard timeout")

	select {
	case <-h.done:
	case <-time.After(5 * time.Second):
		t.Fatal("relay handler did not finish after hard timeout")
	}
	assert.GreaterOrEqual(t, h.node.topicCount(MessageTopic), 1)
	assert.Equal(t, 1, h.node.topicCount(LeaveTopic), "target must receive ws.leave on hard timeout")
	assert.Equal(t, 1, h.host.attachCount())
	assert.Equal(t, 1, h.host.detachCount())
	assert.Equal(t, 1, h.topo.registerCount())
	assert.Equal(t, 1, h.topo.completeCount())
	assert.Equal(t, 1, h.events.count("frame-close"))
}

func TestTimeout_ZeroAndOmittedDisableTimers(t *testing.T) {
	h, conn, _ := startTimeoutRelayHarness(t, RelayCommand{
		TargetPID:         "{target|1}",
		HeartbeatInterval: "0s",
		IdleTimeout:       "0s",
		HardTimeout:       "0s",
	}, nil)

	time.Sleep(100 * time.Millisecond)
	require.NoError(t, conn.Write(t.Context(), websocket.MessageText, []byte("still-alive")))
	require.Eventually(t, func() bool {
		return h.node.topicCount(MessageTopic) == 1
	}, time.Second, 10*time.Millisecond)
	assert.Equal(t, 0, h.node.topicCount(HeartbeatTopic), "heartbeat_interval=0s must disable heartbeats")

	require.NoError(t, conn.Close(websocket.StatusNormalClosure, "client done"))
	select {
	case <-h.done:
	case <-time.After(5 * time.Second):
		t.Fatal("relay handler did not finish after client close")
	}
	assert.Equal(t, 1, h.node.topicCount(LeaveTopic))
}

func TestControl_RuntimeTimeoutEnableDisableAndPayloadFormats(t *testing.T) {
	t.Run("enable idle_timeout at runtime via ws.control", func(t *testing.T) {
		h, conn, inbox := startTimeoutRelayHarness(t, RelayCommand{
			TargetPID:         "{target|1}",
			HeartbeatInterval: "0s",
		}, nil)

		// Initially disabled: stays open.
		time.Sleep(60 * time.Millisecond)
		require.NoError(t, conn.Write(t.Context(), websocket.MessageText, []byte("before-control")))

		// Enable idle_timeout via ws.control using a Lua table payload.
		l := lua.NewState()
		defer l.Close()
		tbl := l.NewTable()
		tbl.RawSetString("idle_timeout", lua.LString("80ms"))
		inbox <- relay.NewPackage(targetPID(t), pid.PID{}, ControlTopic, payload.NewPayload(tbl, payload.Lua))

		status, detail := readCloseStatus(t, conn)
		assert.Equal(t, websocket.StatusNormalClosure, status)
		assert.Contains(t, detail, "idle timeout")

		select {
		case <-h.done:
		case <-time.After(5 * time.Second):
			t.Fatal("relay handler did not finish after runtime idle timeout")
		}
		assert.Equal(t, 1, h.node.topicCount(LeaveTopic))
	})

	t.Run("disable idle_timeout at runtime via ws.control JSON string", func(t *testing.T) {
		h, conn, inbox := startTimeoutRelayHarness(t, RelayCommand{
			TargetPID:         "{target|1}",
			HeartbeatInterval: "0s",
			IdleTimeout:       "120ms",
		}, nil)

		// Clear idle_timeout via ws.control using Lua LString (json.encode style).
		inbox <- relay.NewPackage(targetPID(t), pid.PID{}, ControlTopic,
			payload.NewPayload(lua.LString(`{"idle_timeout":""}`), payload.Lua))

		time.Sleep(180 * time.Millisecond)
		require.NoError(t, conn.Write(t.Context(), websocket.MessageText, []byte("still-open")))
		require.Eventually(t, func() bool {
			return h.node.topicCount(MessageTopic) == 1
		}, time.Second, 10*time.Millisecond)

		require.NoError(t, conn.Close(websocket.StatusNormalClosure, "done"))
		select {
		case <-h.done:
		case <-time.After(5 * time.Second):
			t.Fatal("relay handler did not finish after client close")
		}
	})

	t.Run("invalid control durations and empty target_pid do not override", func(t *testing.T) {
		conn, _, _ := newHandoffConnection(t)
		conn.transcoder = newRealTestTranscoder()
		conn.setHeartbeatInterval(20 * time.Millisecond)
		conn.setIdleTimeout(40 * time.Millisecond)
		conn.setHardTimeout(60 * time.Millisecond)
		t.Cleanup(conn.stopTimers)

		oldTarget := conn.currentTargetPID
		conn.handleControlMessage(payload.NewString(`{
			"target_pid": "",
			"heartbeat_interval": "bad",
			"idle_timeout": "-1s",
			"hard_timeout": "nope"
		}`))

		assert.Equal(t, oldTarget, conn.currentTargetPID, "wsrelay must reject empty target_pid")
		assert.Equal(t, 20*time.Millisecond, conn.heartbeatInterval)
		assert.Equal(t, 40*time.Millisecond, conn.idleTimeout)
		assert.Equal(t, 60*time.Millisecond, conn.hardTimeout)
	})

	t.Run("disable hard_timeout at runtime via ws.control", func(t *testing.T) {
		for _, rawClear := range []string{`{"hard_timeout":""}`, `{"hard_timeout":"0s"}`} {
			t.Run(rawClear, func(t *testing.T) {
				h, conn, inbox := startTimeoutRelayHarness(t, RelayCommand{
					TargetPID:         "{target|1}",
					HeartbeatInterval: "0s",
					HardTimeout:       "120ms",
				}, nil)

				inbox <- relay.NewPackage(targetPID(t), pid.PID{}, ControlTopic, payload.NewString(rawClear))

				time.Sleep(180 * time.Millisecond)
				require.NoError(t, conn.Write(t.Context(), websocket.MessageText, []byte("still-open")))
				require.Eventually(t, func() bool {
					return h.node.topicCount(MessageTopic) == 1
				}, time.Second, 10*time.Millisecond)

				require.NoError(t, conn.Close(websocket.StatusNormalClosure, "done"))
				select {
				case <-h.done:
				case <-time.After(5 * time.Second):
					t.Fatal("relay handler did not finish after client close")
				}
			})
		}
	})

	t.Run("handoff atomically clears metadata and resets message_topic before ws.join", func(t *testing.T) {
		for _, metaJSON := range []string{`{}`, `null`} {
			t.Run("metadata_"+metaJSON, func(t *testing.T) {
				conn, node, _ := newHandoffConnection(t)
				conn.transcoder = newRealTestTranscoder()
				conn.currentMessageTopic = "custom.topic"
				conn.config.Metadata = map[string]any{"user_id": "alice"}

				cmdJSON := fmt.Sprintf(`{"target_pid":%q,"metadata":%s,"message_topic":""}`, handoffAddress("new"), metaJSON)
				conn.handleControlMessage(payload.NewString(cmdJSON))
				require.NoError(t, conn.forwardMessageToRelay(websocket.MessageText, []byte("after")))

				delivered := node.snapshot()
				require.Len(t, delivered, 3)
				assert.Equal(t, LeaveTopic, delivered[0].topic)
				assert.Equal(t, JoinTopic, delivered[1].topic)
				assert.Equal(t, handoffPID("new"), delivered[1].target)
				assert.Empty(t, delivered[1].join.Metadata, "ws.join must receive cleared metadata")
				assert.Equal(t, MessageTopic, delivered[2].topic, "inbound messages must route to default ws.message")
				assert.Equal(t, handoffPID("new"), delivered[2].target)
			})
		}
	})

	t.Run("invalid target_pid handoff does not partially overwrite metadata or topic", func(t *testing.T) {
		conn, node, _ := newHandoffConnection(t)
		conn.transcoder = newRealTestTranscoder()
		conn.currentMessageTopic = "custom.topic"
		conn.config.Metadata = map[string]any{"user_id": "alice"}

		conn.handleControlMessage(payload.NewString(`{"target_pid":"invalid","metadata":{},"message_topic":""}`))

		assert.Equal(t, handoffPID("old"), conn.currentTargetPID)
		assert.Equal(t, "custom.topic", conn.currentMessageTopic)
		assert.Equal(t, "alice", conn.config.Metadata["user_id"])
		assert.Empty(t, node.snapshot())
	})

	t.Run("decodeControl rejects nil payload cleanly", func(t *testing.T) {
		conn, _, _ := newHandoffConnection(t)
		_, _, err := conn.decodeControl(nil)
		require.Error(t, err)
	})

	t.Run("decodeControl supports JSON, String, Golang map, Lua table, and Lua JSON string", func(t *testing.T) {
		conn, _, _ := newHandoffConnection(t)
		conn.transcoder = newRealTestTranscoder()

		l := lua.NewState()
		defer l.Close()
		tbl := l.NewTable()
		tbl.RawSetString("idle_timeout", lua.LString("5s"))
		tbl.RawSetString("hard_timeout", lua.LString("1m"))

		cases := []struct {
			p    payload.Payload
			name string
		}{
			{
				name: "JSON bytes",
				p:    payload.NewPayload([]byte(`{"idle_timeout":"5s","hard_timeout":"1m"}`), payload.JSON),
			},
			{
				name: "JSON string",
				p:    payload.NewPayload(`{"idle_timeout":"5s","hard_timeout":"1m"}`, payload.JSON),
			},
			{
				name: "String JSON",
				p:    payload.NewString(`{"idle_timeout":"5s","hard_timeout":"1m"}`),
			},
			{
				name: "Golang map",
				p:    payload.NewPayload(map[string]any{"idle_timeout": "5s", "hard_timeout": "1m"}, payload.Golang),
			},
			{
				name: "Lua table",
				p:    payload.NewPayload(tbl, payload.Lua),
			},
			{
				name: "Lua json.encode string",
				p:    payload.NewPayload(lua.LString(`{"idle_timeout":"5s","hard_timeout":"1m"}`), payload.Lua),
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				cmd, raw, err := conn.decodeControl(tc.p)
				require.NoError(t, err)
				assert.Equal(t, "5s", cmd.IdleTimeout)
				assert.Equal(t, "1m", cmd.HardTimeout)
				assert.Contains(t, raw, "idle_timeout")
				assert.Contains(t, raw, "hard_timeout")
			})
		}
	})
}

func TestTimeout_ConcurrentTeardownHasNoLeaks(t *testing.T) {
	t.Parallel()
	const count = 12
	for i := 0; i < count; i++ {
		t.Run(fmt.Sprintf("conn_%d", i), func(t *testing.T) {
			t.Parallel()
			cfg := RelayCommand{
				TargetPID:         "{target|1}",
				HeartbeatInterval: "15ms",
			}
			switch i % 3 {
			case 0:
				cfg.IdleTimeout = "45ms"
			case 1:
				cfg.HardTimeout = "45ms"
			case 2:
				cfg.IdleTimeout = "5s"
				cfg.HardTimeout = "5s"
			}

			h, conn, _ := startTimeoutRelayHarness(t, cfg, nil)
			if i%3 == 2 {
				require.NoError(t, conn.Close(websocket.StatusNormalClosure, "client closed"))
			} else {
				status, _ := readCloseStatus(t, conn)
				assert.Equal(t, websocket.StatusNormalClosure, status)
			}

			select {
			case <-h.done:
			case <-time.After(5 * time.Second):
				t.Fatalf("connection %d handler did not return", i)
			}
			assert.Equal(t, 1, h.host.attachCount())
			assert.Equal(t, 1, h.host.detachCount())
			assert.Equal(t, 1, h.topo.registerCount())
			assert.Equal(t, 1, h.topo.completeCount())
			assert.Equal(t, 1, h.events.count("frame-close"))
			assert.Equal(t, 1, h.node.topicCount(LeaveTopic))
		})
	}
}

func TestHardTimeoutBoundsBlockedWrite(t *testing.T) {
	h, _, inbox := startTimeoutRelayHarness(t, RelayCommand{
		TargetPID: "{target|1}", HeartbeatInterval: "0s", HardTimeout: "1s",
	}, nil)

	// Keep the client connected without reading. Reuse the same string to
	// exceed the socket buffer without allocating a large test message.
	data := strings.Repeat("x", 64<<10)
	msgs := make([]payload.Payload, 256)
	for i := range msgs {
		msgs[i] = payload.NewString(data)
	}
	inbox <- relay.NewPackage(targetPID(t), pid.PID{}, "server.update", msgs...)
	select {
	case <-h.done:
		require.Equal(t, 1, h.node.topicCount(LeaveTopic))
	case <-time.After(4 * time.Second):
		t.Fatal("blocked write outlived the hard timeout")
	}
}

func TestHardTimeoutControlUsesOriginalConnectionTime(t *testing.T) {
	c, _, _ := newHandoffConnection(t)
	c.transcoder = newRealTestTranscoder()
	c.connectedAt = time.Now().Add(-time.Minute)
	t.Cleanup(c.stopTimers)
	c.setHardTimeout(2 * time.Minute)
	first := c.hardCtx
	c.handleControlMessage(payload.NewString(`{"hard_timeout":"2m"}`))
	deadline, ok := c.hardCtx.Deadline()
	require.True(t, ok)
	require.Equal(t, c.connectedAt.Add(2*time.Minute), deadline)
	require.ErrorIs(t, first.Err(), context.Canceled)
	c.handleControlMessage(payload.NewString(`{"hard_timeout":"30s"}`))
	require.ErrorIs(t, c.hardCtx.Err(), context.DeadlineExceeded)
	c.handleControlMessage(payload.NewString(`{"hard_timeout":"0s"}`))
	require.Nil(t, c.hardCtx)
	require.NoError(t, c.ctx.Err())
}
