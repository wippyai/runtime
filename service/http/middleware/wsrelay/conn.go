// SPDX-License-Identifier: MPL-2.0

package wsrelay

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	contextapi "github.com/wippyai/runtime/api/context"
	apierror "github.com/wippyai/runtime/api/error"
	"github.com/wippyai/runtime/api/payload"
	"github.com/wippyai/runtime/api/pid"
	"github.com/wippyai/runtime/api/process"
	"github.com/wippyai/runtime/api/registry"
	"github.com/wippyai/runtime/api/relay"
	"github.com/wippyai/runtime/api/runtime"
	"github.com/wippyai/runtime/api/topology"
	"go.uber.org/zap"
)

// Connection represents a single WebSocket connection and its relay
type Connection struct {
	config              RelayCommand
	connectedAt         time.Time
	ctx                 context.Context
	hardCtx             context.Context
	closeReason         atomic.Value
	frameCtx            contextapi.FrameContext
	host                relay.AttachableReceiver
	node                relay.Receiver
	topo                topology.Topology
	transcoder          payload.Transcoder
	logger              *zap.Logger
	msgCh               chan *relay.Package
	activityCh          chan struct{}
	heartbeatTicker     *time.Ticker
	idleTimer           *time.Timer
	cancelHard          context.CancelFunc
	conn                *websocket.Conn
	cancelCtx           context.CancelFunc
	readDone            chan struct{}
	currentTargetPID    pid.PID
	wsPID               pid.PID
	currentMessageTopic relay.Topic
	msgCount            atomic.Int64
	heartbeatInterval   time.Duration
	idleTimeout         time.Duration
	hardTimeout         time.Duration
	mu                  sync.RWMutex
	sendMu              sync.Mutex
	closeOnce           sync.Once
}

type relayTimeouts struct {
	heartbeatInterval time.Duration
	idleTimeout       time.Duration
	hardTimeout       time.Duration
}

// NewConnection creates a new WebSocket connection relay
func NewConnection(
	appCtx context.Context,
	fc contextapi.FrameContext,
	wsConn *websocket.Conn,
	targetPID pid.PID,
	config RelayCommand,
	messageTopic relay.Topic,
	serverID registry.ID,
	host relay.AttachableReceiver,
	node relay.Receiver,
	topo topology.Topology,
	transcoder payload.Transcoder,
	pidGen process.PIDGenerator,
	logger *zap.Logger,
) (*Connection, error) {
	// Validate dependencies
	if host == nil {
		return nil, ErrHostRequired
	}

	if node == nil {
		return nil, ErrNodeRequired
	}

	if topo == nil {
		return nil, ErrTopologyRequired
	}

	if transcoder == nil {
		return nil, ErrTranscoderRequired
	}

	if pidGen == nil {
		return nil, ErrPIDGeneratorRequired
	}

	if logger == nil {
		logger = zap.NewNop()
	}

	timeouts, err := parseRelayTimeouts(config)
	if err != nil {
		return nil, err
	}

	// Create context with cancellation
	ctx, cancel := context.WithCancel(appCtx)

	// Create a unique PID for this WebSocket connection
	wsPID := pidGen.Generate(serverID.String())

	config.Metadata = cloneMetadata(config.Metadata)

	// Create the connection instance
	conn := &Connection{
		ctx:                 ctx,
		frameCtx:            fc,
		cancelCtx:           cancel,
		conn:                wsConn,
		wsPID:               wsPID,
		currentTargetPID:    targetPID,
		currentMessageTopic: messageTopic,
		host:                host,
		node:                node,
		topo:                topo,
		transcoder:          transcoder,
		config:              config,
		heartbeatInterval:   timeouts.heartbeatInterval,
		idleTimeout:         timeouts.idleTimeout,
		hardTimeout:         timeouts.hardTimeout,
		connectedAt:         time.Now(),
		msgCh:               make(chan *relay.Package, 10),
		activityCh:          make(chan struct{}, 1),
		readDone:            make(chan struct{}),
		logger:              logger.With(zap.String("pid", wsPID.String())),
	}

	// Attach the WebSocket PID to the relay host
	_, err = host.Attach(wsPID, conn.msgCh)
	if err != nil {
		logger.Error("Failed to attach to host", zap.Error(err))
		cancel()
		return nil, NewAttachToRelayError(err)
	}

	return conn, nil
}

// CloseReason returns the last recorded close reason for this connection.
func (c *Connection) CloseReason() string {
	if val := c.closeReason.Load(); val != nil {
		if reason, ok := val.(string); ok {
			return reason
		}
	}
	return ""
}

// Serve begins processing WebSocket communication
func (c *Connection) Serve() {
	err := c.topo.Register(c.wsPID)
	if err != nil {
		c.logger.Error("failed to register WebSocket PID", zap.Error(err))
		c.closeWith(websocket.StatusInternalError, "Failed to register WebSocket PID")
		c.cleanupResources(false, false, false, false)
		return
	}

	// Start monitoring the target PID
	if err := c.topo.Monitor(c.wsPID, c.currentTargetPID); err != nil {
		c.logger.Error("failed to monitor target PID", zap.Error(err))
		c.closeWith(websocket.StatusServiceRestart, "Failed to monitor target PID")
		c.cleanupResources(true, false, false, false)
		return
	}

	// Send initial join notification with metadata
	if err := c.sendJoinNotification(c.currentTargetPID); err != nil {
		c.logger.Error("failed to send join notification", zap.Error(err))
		c.closeWith(websocket.StatusServiceRestart, "Failed to send join notification")
		c.cleanupResources(true, true, false, false)
		return
	}

	// Serve a goroutine to handle reading from WebSocket (client -> pubsub)
	go c.handleWebSocketRead()

	// Main loop to process messages
	c.processMessages()
}

// processMessages handles incoming messages from relay and timer events.
// It exclusively owns heartbeatTicker, idleTimer, and the hard deadline.
func (c *Connection) processMessages() {
	defer c.cleanup()

	c.setHeartbeatInterval(c.heartbeatInterval)
	c.setIdleTimeout(c.idleTimeout)
	c.setHardTimeout(c.hardTimeout)

	for {
		heartbeatC := tickerChan(c.heartbeatTicker)
		idleC := timerChan(c.idleTimer)
		var hardC <-chan struct{}
		if c.hardCtx != nil {
			hardC = c.hardCtx.Done()
		}

		select {
		case <-c.ctx.Done():
			return

		case <-c.readDone:
			c.logger.Info("Read done, exiting message loop")
			return

		case <-c.activityCh:
			resetTimer(c.idleTimer, c.idleTimeout)

		case <-heartbeatC:
			c.sendHeartbeat()

		case <-idleC:
			c.logger.Debug("closing websocket connection due to idle timeout",
				zap.Duration("idle_timeout", c.idleTimeout))
			c.Close("idle timeout")
			return

		case <-hardC:
			if c.ctx.Err() != nil {
				return
			}
			c.logger.Debug("closing websocket connection due to hard timeout",
				zap.Duration("hard_timeout", c.hardTimeout))
			c.Close("hard timeout")
			return

		case pkg, ok := <-c.msgCh:
			if !ok {
				c.logger.Info("Message channel closed, exiting message loop")
				return
			}
			if pkg == nil {
				continue
			}

			done, activity := c.handleRelayPackage(pkg)
			if activity {
				resetTimer(c.idleTimer, c.idleTimeout)
			}
			if done {
				return
			}
		}
	}
}

func (c *Connection) notifyActivity() {
	if c.activityCh == nil {
		return
	}
	select {
	case c.activityCh <- struct{}{}:
	default:
	}
}

// handleWebSocketRead continuously reads messages from WebSocket and forwards them to relay
func (c *Connection) handleWebSocketRead() {
	defer close(c.readDone)
	defer c.cancelCtx()

	for {
		select {
		case <-c.ctx.Done():
			return
		default:
			// Read from WebSocket
			msgType, data, err := c.conn.Read(c.ctx)
			if err != nil {
				closeStatus := websocket.CloseStatus(err)
				switch {
				case errors.Is(err, websocket.ErrMessageTooBig):
					c.mu.RLock()
					targetPID := c.currentTargetPID
					c.mu.RUnlock()
					c.logger.Warn("websocket message exceeds read limit, closing connection",
						zap.String("target_pid", targetPID.String()))
				case closeStatus != -1:
					c.logger.Debug("websocket closed by client",
						zap.Int("close_code", int(closeStatus)),
						zap.String("error", err.Error()))
				default:
					// this is DEBUG level simply because modern browsers and proxies love to close connection without close status
					c.logger.Debug("error reading from WebSocket", zap.Error(err))
				}
				return
			}

			// Increment message counter and signal application traffic for idle timeout reset
			c.msgCount.Add(1)
			c.notifyActivity()

			// Forward message to relay
			if err := c.forwardMessageToRelay(msgType, data); err != nil {
				c.logger.Error("error forwarding message to relay", zap.Error(err))
				return
			}
		}
	}
}

// forwardMessageToRelay converts WebSocket message to relay message and sends it
func (c *Connection) forwardMessageToRelay(msgType websocket.MessageType, data []byte) error {
	// Convert to relay payload
	var payloadData payload.Payload
	if msgType == websocket.MessageText {
		payloadData = payload.NewString(string(data))
	} else {
		payloadData = payload.NewPayload(data, payload.Bytes)
	}

	// Serialize enqueueing with a target handoff: an old-target command must
	// precede LEAVE, and a new-target command must follow JOIN. Do not hold the
	// state lock while Node.Send applies backpressure.
	c.sendMu.Lock()
	defer c.sendMu.Unlock()
	if err := c.ctx.Err(); err != nil {
		return err
	}

	// Read target PID and topic under lock
	c.mu.RLock()
	targetPID := c.currentTargetPID
	messageTopic := c.currentMessageTopic
	c.mu.RUnlock()

	// Send to target PID
	msg := relay.NewPackage(c.wsPID, targetPID, messageTopic, payloadData)
	err := c.node.Send(msg)
	if err != nil {
		relay.ReleasePackage(msg)
		c.logger.Error("Failed to send message to node", zap.Error(err))
	}
	return err
}

// handleRelayPackage processes a package received from relay.
// It returns done=true when the connection is closing, and activity=true when
// application traffic was forwarded to the WebSocket client.
func (c *Connection) handleRelayPackage(pkg *relay.Package) (done bool, activity bool) {
	defer relay.ReleasePackage(pkg)

	for _, msg := range pkg.Messages {
		if msg == nil {
			continue
		}

		// Handle exit events for the target PID
		if msg.Topic == topology.TopicEvents && len(msg.Payloads) > 0 {
			if c.handleExitEvent(msg.Payloads) {
				// Exit event was for current target PID, we're closing
				return true, false
			}
			continue
		}

		// Handle control messages
		if msg.Topic == ControlTopic && len(msg.Payloads) > 0 {
			c.handleControlMessage(msg.Payloads[0])
			if c.ctx.Err() != nil {
				return true, false
			}
			continue
		}

		// Handle close messages
		if msg.Topic == CloseTopic {
			c.handleCloseMessage(msg.Payloads)
			return true, false
		}

		// Forward regular messages to WebSocket
		if len(msg.Payloads) > 0 {
			if err := c.forwardPayloadToWebSocket(msg.Topic, msg.Payloads...); err != nil {
				c.logger.Error("error forwarding payload to WebSocket", zap.Error(err))
				c.cancelCtx()
				return true, false
			}
			activity = true
		}
	}

	return false, activity
}

// handleExitEvent processes exit events from relay
func (c *Connection) handleExitEvent(payloads []payload.Payload) bool {
	c.mu.RLock()
	targetPID := c.currentTargetPID
	c.mu.RUnlock()

	for _, p := range payloads {
		var exitEvent topology.ExitEvent
		switch data := p.Data().(type) {
		case *topology.ExitEvent:
			if data == nil {
				continue
			}
			exitEvent = *data
		case topology.ExitEvent:
			exitEvent = data
		default:
			continue
		}

		// Check if the exit event is for our current target PID
		if exitEvent.From.String() == targetPID.String() {
			c.logger.Debug("target PID exited, closing connection",
				zap.String("target_pid", targetPID.String()),
				zap.Any("result", exitEvent.Result))

			if exitEvent.Result != nil && exitEvent.Result.Error != nil {
				c.logger.Warn("target PID exited with error, closing connection",
					zap.String("target_pid", targetPID.String()),
					zap.Error(exitEvent.Result.Error))
			}

			c.closeWith(websocket.StatusServiceRestart, "target process exited")
			return true
		}
	}
	return false
}

// handleControlMessage processes control messages from relay.
func (c *Connection) handleControlMessage(p payload.Payload) {
	command, raw, err := c.decodeControl(p)
	if err != nil {
		c.logger.Error("failed to unmarshal control payload", zap.Error(err))
		return
	}

	_, hasTarget := raw["target_pid"]
	_, hasMessageTopic := raw["message_topic"]
	_, hasMetadata := raw["metadata"]

	// Update target PID if provided. Full-duplex WebSocket relays always
	// require a target PID, so an explicit empty target_pid is rejected.
	// When target_pid is present, metadata and message_topic are applied
	// atomically with the validated handoff so ws.join carries the new
	// metadata and failed handoffs never leave partial routing updates.
	if hasTarget {
		if command.TargetPID == "" {
			c.logger.Warn("ignoring empty target_pid in control message: websocket relay requires a target PID")
		} else {
			c.applyTargetPIDChange(command, hasMetadata, hasMessageTopic)
			if c.ctx.Err() != nil {
				return
			}
		}
	} else if hasMessageTopic || hasMetadata {
		c.mu.Lock()
		if hasMessageTopic {
			if command.MessageTopic == "" {
				c.currentMessageTopic = MessageTopic
			} else {
				c.currentMessageTopic = command.MessageTopic
			}
		}
		if hasMetadata {
			c.config.Metadata = cloneMetadata(command.Metadata)
		}
		c.mu.Unlock()
	}

	if _, ok := raw["heartbeat_interval"]; ok {
		if command.HeartbeatInterval == "" {
			c.setHeartbeatInterval(DefaultHeartbeatInterval)
		} else {
			d, err := parseNonNegativeDuration(ErrInvalidHeartbeatInterval, command.HeartbeatInterval)
			if err != nil {
				c.logger.Warn("invalid heartbeat interval in control message",
					zap.String("value", command.HeartbeatInterval),
					zap.Error(err))
			} else {
				c.setHeartbeatInterval(d)
			}
		}
	}

	if _, ok := raw["idle_timeout"]; ok {
		if command.IdleTimeout == "" {
			c.setIdleTimeout(0)
		} else {
			d, err := parseNonNegativeDuration(ErrInvalidIdleTimeout, command.IdleTimeout)
			if err != nil {
				c.logger.Warn("invalid idle timeout in control message",
					zap.String("value", command.IdleTimeout),
					zap.Error(err))
			} else {
				c.setIdleTimeout(d)
			}
		}
	}

	if _, ok := raw["hard_timeout"]; ok {
		if command.HardTimeout == "" {
			c.setHardTimeout(0)
		} else {
			d, err := parseNonNegativeDuration(ErrInvalidHardTimeout, command.HardTimeout)
			if err != nil {
				c.logger.Warn("invalid hard timeout in control message",
					zap.String("value", command.HardTimeout),
					zap.Error(err))
			} else {
				c.setHardTimeout(d)
			}
		}
	}
}

func (c *Connection) decodeControl(p payload.Payload) (RelayCommand, map[string]json.RawMessage, error) {
	var cmd RelayCommand
	var raw map[string]json.RawMessage

	if p == nil {
		return cmd, nil, errors.New("nil control payload")
	}

	jsonBytes, err := c.controlPayloadToJSONBytes(p)
	if err == nil {
		jsonBytes = unwrapJSONString(jsonBytes)
		if err := json.Unmarshal(jsonBytes, &cmd); err != nil {
			return cmd, nil, err
		}
		if err := json.Unmarshal(jsonBytes, &raw); err != nil {
			return cmd, nil, err
		}
		return cmd, raw, nil
	}

	// Fallback for custom transcoders that implement Unmarshal without JSON Transcode.
	if c.transcoder == nil {
		return cmd, nil, err
	}
	if uerr := c.transcoder.Unmarshal(p, &cmd); uerr != nil {
		return cmd, nil, uerr
	}
	if uerr := c.transcoder.Unmarshal(p, &raw); uerr != nil {
		return cmd, nil, uerr
	}
	return cmd, raw, nil
}

func (c *Connection) controlPayloadToJSONBytes(p payload.Payload) ([]byte, error) {
	switch p.Format() {
	case payload.JSON:
		switch v := p.Data().(type) {
		case []byte:
			return v, nil
		case string:
			return []byte(v), nil
		default:
			return json.Marshal(v)
		}
	case payload.String:
		switch v := p.Data().(type) {
		case string:
			return []byte(v), nil
		case []byte:
			return v, nil
		default:
			return nil, fmt.Errorf("unexpected string payload data type %T", p.Data())
		}
	default:
		if c.transcoder == nil {
			return nil, ErrTranscoderRequired
		}
		tp, err := c.transcoder.Transcode(p, payload.JSON)
		if err != nil {
			return nil, err
		}
		switch v := tp.Data().(type) {
		case []byte:
			return v, nil
		case string:
			return []byte(v), nil
		default:
			return json.Marshal(v)
		}
	}
}

func unwrapJSONString(data []byte) []byte {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || trimmed[0] != '"' {
		return data
	}
	var embedded string
	if err := json.Unmarshal(trimmed, &embedded); err != nil {
		return data
	}
	return []byte(embedded)
}

func (c *Connection) setHeartbeatInterval(d time.Duration) {
	c.heartbeatInterval = d
	if c.heartbeatTicker != nil {
		c.heartbeatTicker.Stop()
		c.heartbeatTicker = nil
	}
	if d > 0 {
		c.heartbeatTicker = time.NewTicker(d)
	}
}

func (c *Connection) setIdleTimeout(d time.Duration) {
	c.idleTimeout = d
	if c.idleTimer != nil {
		stopAndDrainTimer(c.idleTimer)
		c.idleTimer = nil
	}
	if d > 0 {
		c.idleTimer = time.NewTimer(d)
	}
}

// Anchor the cap to connection creation, even after a control update.
// The loop and socket writes share the deadline so a slow reader cannot
// prevent the loop from enforcing it.
func (c *Connection) setHardTimeout(d time.Duration) {
	if c.cancelHard != nil {
		c.cancelHard()
		c.cancelHard = nil
		c.hardCtx = nil
	}
	c.hardTimeout = d
	if d > 0 {
		c.hardCtx, c.cancelHard = context.WithDeadline(c.ctx, c.connectedAt.Add(d))
	}
}

func (c *Connection) stopTimers() {
	if c.heartbeatTicker != nil {
		c.heartbeatTicker.Stop()
		c.heartbeatTicker = nil
	}
	if c.idleTimer != nil {
		stopAndDrainTimer(c.idleTimer)
		c.idleTimer = nil
	}
	c.setHardTimeout(0)
}

// handleTargetPIDChange processes a change in target PID.
func (c *Connection) handleTargetPIDChange(command RelayCommand) {
	c.applyTargetPIDChange(command, len(command.Metadata) > 0, command.MessageTopic != "")
}

// applyTargetPIDChange performs target handoff and applies optional metadata
// and message_topic updates atomically with the validated target switch.
func (c *Connection) applyTargetPIDChange(command RelayCommand, hasMetadata, hasMessageTopic bool) {
	newTarget, err := pid.ParsePID(command.TargetPID)
	if err != nil {
		c.logger.Error("invalid target PID in control command", zap.Error(err))
		return
	}

	c.mu.RLock()
	oldTarget := c.currentTargetPID
	changed := oldTarget.String() != newTarget.String()
	metadata := c.config.Metadata
	c.mu.RUnlock()
	if hasMetadata {
		metadata = cloneMetadata(command.Metadata)
	}

	if changed {
		// Stop monitoring the old target
		if err := c.topo.Demonitor(c.wsPID, oldTarget); err != nil {
			c.logger.Warn("error releasing monitor for old target", zap.Error(err))
		}

		// Start monitoring the new target
		if err := c.topo.Monitor(c.wsPID, newTarget); err != nil {
			c.logger.Error("failed to monitor new target PID", zap.Error(err))
			c.closeWith(websocket.StatusServiceRestart, "Failed to monitor new target PID")
			return
		}

		c.sendMu.Lock()
		if c.ctx.Err() != nil {
			c.sendMu.Unlock()
			if err := c.topo.Demonitor(c.wsPID, newTarget); err != nil {
				c.logger.Warn("error releasing canceled target monitor", zap.Error(err))
			}
			return
		}
		// Send leave to old target
		if err := c.enqueueClientNotification(oldTarget, LeaveTopic, metadata); err != nil {
			c.logger.Error("error sending leave on target change", zap.Error(err))
		}

		// Publish the new route only after JOIN was accepted by the relay.
		if err := c.enqueueClientNotification(newTarget, JoinTopic, metadata); err != nil {
			c.logger.Error("error sending join on target change", zap.Error(err))
			c.cancelCtx()
			c.sendMu.Unlock()
			if err := c.topo.Demonitor(c.wsPID, newTarget); err != nil {
				c.logger.Warn("error releasing failed target monitor", zap.Error(err))
			}
			c.closeWith(websocket.StatusServiceRestart, "Failed to join new target PID")
			return
		}
	}

	c.mu.Lock()
	c.currentTargetPID = newTarget
	if hasMetadata {
		c.config.Metadata = metadata
	}
	if hasMessageTopic {
		if command.MessageTopic == "" {
			c.currentMessageTopic = MessageTopic
		} else {
			c.currentMessageTopic = command.MessageTopic
		}
	}
	c.mu.Unlock()
	if changed {
		c.sendMu.Unlock()
	}
}

// handleCloseMessage processes a close message from relay
func (c *Connection) handleCloseMessage(payloads []payload.Payload) {
	reason := "Connection closed by server"

	if len(payloads) > 0 {
		// Try to extract reason and code from payload
		payloadData := payloads[0].Data()
		if str, ok := payloadData.(string); ok {
			reason = str
		} else if data, err := json.Marshal(payloadData); err == nil {
			reason = string(data)
		}
	}

	c.logger.Debug("received close command", zap.String("reason", reason))
	c.Close(reason)
}

// forwardPayloadToWebSocket sends payloads to the WebSocket client
// with topic information and support for multiple payloads
func (c *Connection) forwardPayloadToWebSocket(topic relay.Topic, payloads ...payload.Payload) error {
	if len(payloads) == 0 {
		return nil
	}

	// Process each payload as a separate message
	for _, p := range payloads {
		// Create a wrapper object that includes the topic and data
		wrapper := struct {
			Data  any    `json:"data"`
			Topic string `json:"topic"`
		}{
			Topic: topic,
		}

		// Process different payload types
		switch p.Format() {
		case payload.String:
			// For string payloads, use the string data directly
			if str, ok := p.Data().(string); ok {
				wrapper.Data = str
			} else {
				wrapper.Data = fmt.Sprintf("%v", p.Data())
			}

		case payload.JSON:
			// For JSON payloads, use the data as-is without double parsing
			if bytes, ok := p.Data().([]byte); ok {
				// Raw JSON bytes - pass as raw message
				// This avoids unnecessary unmarshaling and remarshaling
				rawMsg := json.RawMessage(bytes)
				wrapper.Data = rawMsg
			} else if str, ok := p.Data().(string); ok {
				// JSON string - convert to raw message
				rawMsg := json.RawMessage(str)
				wrapper.Data = rawMsg
			} else {
				// Already a structured object, use directly
				wrapper.Data = p.Data()
			}

		case payload.Bytes:
			// For binary data, encode as base64 string for JSON compatibility
			if bytes, ok := p.Data().([]byte); ok {
				wrapper.Data = base64.StdEncoding.EncodeToString(bytes)
			} else {
				return ErrExpectedBytesPayload
			}
		case payload.YAML, payload.Golang, payload.GoError:
			fallthrough
		default:
			// Try to transcode to JSON for all other formats
			pj, err := c.transcoder.Transcode(p, payload.JSON)
			if err != nil {
				return NewTranscodeError(err)
			}

			// Use the transcoded JSON data directly as a RawMessage
			if jsonBytes, ok := pj.Data().([]byte); ok {
				wrapper.Data = json.RawMessage(jsonBytes)
			} else {
				wrapper.Data = pj.Data()
			}
		}

		// Marshal the wrapper to JSON and send it
		jsonData, err := json.Marshal(wrapper)
		if err != nil {
			return NewMarshalError("message wrapper", err)
		}

		// Write to WebSocket as text message
		writeCtx := c.ctx
		if c.hardCtx != nil {
			writeCtx = c.hardCtx
		}
		if err := c.conn.Write(writeCtx, websocket.MessageText, jsonData); err != nil {
			if c.hardCtx != nil && errors.Is(c.hardCtx.Err(), context.DeadlineExceeded) && c.ctx.Err() == nil {
				c.closeReason.Store("hard timeout")
			}
			return NewWebSocketWriteError(err)
		}
	}

	return nil
}

// sendJoinNotification sends a join notification to the target PID
func (c *Connection) sendJoinNotification(targetPID pid.PID) error {
	c.sendMu.Lock()
	defer c.sendMu.Unlock()
	c.mu.RLock()
	metadata := c.config.Metadata
	c.mu.RUnlock()
	return c.enqueueClientNotification(targetPID, JoinTopic, metadata)
}

// enqueueClientNotification requires sendMu, keeping lifecycle notifications
// in the same per-sender FIFO as application commands.
func (c *Connection) enqueueClientNotification(targetPID pid.PID, topic relay.Topic, metadata map[string]any) error {
	// Create a join info structure that includes both client PID and metadata
	joinInfo := JoinInfo{
		ClientPID: c.wsPID.String(),
		Metadata:  metadata,
	}

	// Marshal the client info to JSON
	joinData, err := json.Marshal(joinInfo)
	if err != nil {
		if topic == LeaveTopic {
			return NewMarshalLeaveInfoError(err)
		}
		return NewMarshalJoinInfoError(err)
	}

	// Create and send a single package containing both the client PID and metadata
	joinMsg := relay.NewPackage(
		c.wsPID,
		targetPID,
		topic,
		payload.NewPayload(joinData, payload.JSON),
	)

	if err := c.node.Send(joinMsg); err != nil {
		relay.ReleasePackage(joinMsg)
		return err
	}
	return nil
}

// sendLeaveNotification sends a leave notification to the target PID
func (c *Connection) sendLeaveNotification(targetPID pid.PID) error {
	c.sendMu.Lock()
	defer c.sendMu.Unlock()
	c.mu.RLock()
	metadata := c.config.Metadata
	c.mu.RUnlock()
	return c.enqueueClientNotification(targetPID, LeaveTopic, metadata)
}

// sendHeartbeat sends a heartbeat message to the current target PID
func (c *Connection) sendHeartbeat() {
	c.mu.RLock()
	targetPID := c.currentTargetPID
	metadata := c.config.Metadata
	c.mu.RUnlock()

	// Create a structured heartbeat info object
	heartbeatInfo := HeartbeatInfo{
		ClientPID:    c.wsPID.String(),
		Uptime:       time.Since(c.connectedAt).String(),
		MessageCount: c.msgCount.Load(),
		Metadata:     metadata,
	}

	// Marshal the heartbeat info to JSON
	heartbeatData, err := json.Marshal(heartbeatInfo)
	if err != nil {
		c.logger.Warn("error marshaling heartbeat info", zap.Error(err))
		return
	}

	// Create and send a single heartbeat message
	heartbeatMsg := relay.NewPackage(
		c.wsPID,
		targetPID,
		HeartbeatTopic,
		payload.NewPayload(heartbeatData, payload.JSON),
	)

	if err := c.node.Send(heartbeatMsg); err != nil {
		relay.ReleasePackage(heartbeatMsg)
		c.logger.Warn("error sending heartbeat", zap.Error(err))
	}
}

// Close closes the WebSocket connection with the specified reason as a normal closure.
func (c *Connection) Close(reason string) {
	c.closeWith(websocket.StatusNormalClosure, reason)
}

// closeWith closes the WebSocket connection with the given status and reason. A close the client did not ask
// for and the target did not request carries a status other than a normal closure, so the client reconnects.
func (c *Connection) closeWith(status websocket.StatusCode, reason string) {
	c.closeOnce.Do(func() {
		c.closeReason.Store(reason)

		if c.conn != nil {
			if err := c.conn.Close(status, reason); err != nil {
				c.logger.Error("error closing WebSocket connection", zap.Error(err))
			}
		}
		c.cancelCtx()
	})
}

// cleanup performs cleanup operations when the connection is closed
func (c *Connection) cleanup() {
	c.cleanupResources(true, true, true, true)
}

func (c *Connection) cleanupResources(registered, monitored, joined, waitRead bool) {
	c.stopTimers()
	c.cancelCtx()

	// Get target PID under lock
	c.mu.RLock()
	targetPID := c.currentTargetPID
	c.mu.RUnlock()

	if monitored {
		// Release monitoring of the target PID
		if err := c.topo.Demonitor(c.wsPID, targetPID); err != nil {
			c.logger.Warn("error releasing monitor during cleanup", zap.Error(err))
		}
	}

	if joined {
		// Send leave notification
		if err := c.sendLeaveNotification(targetPID); err != nil {
			c.logger.Error("error sending leave message", zap.Error(err))
		}
	}

	if c.conn != nil {
		_ = c.conn.CloseNow()
	}

	if waitRead {
		<-c.readDone
	}

	if registered {
		// Notify topology about our exit
		result := &runtime.Result{
			Value: payload.NewString("websocket connection closed"),
			Error: nil,
		}

		c.topo.Complete(c.wsPID, result)
	}

	// Detach from host (must happen before closing msgCh)
	c.host.Detach(c.wsPID)

	// Close message channel to prevent leaks
	close(c.msgCh)

	// Release frame context to return it to pool
	if c.frameCtx != nil {
		contextapi.ReleaseFrameContext(c.frameCtx)
	}

	c.logger.Debug("websocket connection closed")
}

func parseRelayTimeouts(config RelayCommand) (relayTimeouts, error) {
	timeouts := relayTimeouts{
		heartbeatInterval: DefaultHeartbeatInterval,
	}

	if config.HeartbeatInterval != "" {
		d, err := parseNonNegativeDuration(ErrInvalidHeartbeatInterval, config.HeartbeatInterval)
		if err != nil {
			return relayTimeouts{}, err
		}
		timeouts.heartbeatInterval = d
	}

	if config.IdleTimeout != "" {
		d, err := parseNonNegativeDuration(ErrInvalidIdleTimeout, config.IdleTimeout)
		if err != nil {
			return relayTimeouts{}, err
		}
		timeouts.idleTimeout = d
	}

	if config.HardTimeout != "" {
		d, err := parseNonNegativeDuration(ErrInvalidHardTimeout, config.HardTimeout)
		if err != nil {
			return relayTimeouts{}, err
		}
		timeouts.hardTimeout = d
	}

	return timeouts, nil
}

func parseNonNegativeDuration(sentinel apierror.Builder, raw string) (time.Duration, error) {
	d, err := time.ParseDuration(raw)
	if err != nil {
		return 0, newParseDurationError(sentinel, raw, err)
	}
	if d < 0 {
		return 0, newNegativeDurationError(sentinel, raw)
	}
	return d, nil
}

func tickerChan(t *time.Ticker) <-chan time.Time {
	if t == nil {
		return nil
	}
	return t.C
}

func timerChan(t *time.Timer) <-chan time.Time {
	if t == nil {
		return nil
	}
	return t.C
}

func stopAndDrainTimer(t *time.Timer) {
	if t == nil {
		return
	}
	if !t.Stop() {
		select {
		case <-t.C:
		default:
		}
	}
}

func resetTimer(t *time.Timer, d time.Duration) {
	if t == nil || d <= 0 {
		return
	}
	stopAndDrainTimer(t)
	t.Reset(d)
}

func cloneMetadata(src map[string]any) map[string]any {
	if src == nil {
		return nil
	}
	dst := make(map[string]any, len(src))
	for k, v := range src {
		dst[k] = v
	}
	return dst
}
