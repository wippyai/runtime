// SPDX-License-Identifier: MPL-2.0

package internode

import (
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/wippyai/runtime/api/cluster"
	"github.com/wippyai/runtime/api/metrics"
	"go.uber.org/zap"
)

// DefaultPortRangeStart defines the default start port for internode communication
const (
	DefaultPortRangeStart = 7950
	DefaultPortRangeEnd   = 7959
)

type ConnectionState int

// StateNone represents no connection state
const (
	StateNone ConnectionState = iota
	StateConnecting
	StateConnected
	StateRetrying
	StateDead
)

func (s ConnectionState) String() string {
	switch s {
	case StateNone:
		return "NONE"
	case StateConnecting:
		return "CONNECTING"
	case StateConnected:
		return "CONNECTED"
	case StateRetrying:
		return "RETRYING"
	case StateDead:
		return "DEAD"
	default:
		return "UNKNOWN"
	}
}

type ManagerTLSConfig struct {
	CertFile string `json:"cert_file"`
	KeyFile  string `json:"key_file"`
	CAFile   string `json:"ca_file"`
	Enabled  bool   `json:"enabled"`
}

type ManagerConfig struct {
	Logger        *zap.Logger
	AuthorizePeer func(cluster.NodeID, net.Addr) bool
	// AuthorizeIncarnation admits a handshaken peer process only when it is
	// the incarnation membership currently advertises for the node. A
	// refused connection is closed and the node is dialed again, so a
	// straggler of a replaced process never displaces its successor.
	AuthorizeIncarnation func(cluster.NodeID, uint64) bool
	ResolvePeerKey       func(cluster.NodeID) (ed25519.PublicKey, bool)
	BindAddr             string
	LocalNodeID          cluster.NodeID
	AuthenticationKey    []byte
	SigningKey           ed25519.PrivateKey
	TLS                  ManagerTLSConfig
	BindPort             int
	CommandQueueSize     int
	HandshakeTimeout     time.Duration
	OutboundQueueSize    int
	// GossipQueueCap bounds SWIM/memberlist-style gossip. Gossip is the only
	// intentionally lossy internode class; reliable actor and raft classes
	// queue while the peer remains managed and are discarded only on node
	// removal.
	GossipQueueCap int
	// LinkWindowBytes bounds the unacknowledged sequenced bytes in flight to
	// one peer. A full window pauses draining of sequenced classes until the
	// peer acknowledges; a single larger frame passes when nothing is in
	// flight.
	LinkWindowBytes int

	// InitialRetryDelay and MaxRetryDelay bound the redial backoff. A managed
	// peer is redialed until it is removed.
	InitialRetryDelay     time.Duration
	MaxRetryDelay         time.Duration
	DrainBatchSize        int
	MaxMessageSize        uint32
	AutoPort              bool
	RequireAuthentication bool
}

func DefaultManagerConfig() ManagerConfig {
	return ManagerConfig{
		HandshakeTimeout:      5 * time.Second,
		OutboundQueueSize:     256,
		MaxMessageSize:        512 * 1024 * 1024,
		TLS:                   ManagerTLSConfig{Enabled: false},
		InitialRetryDelay:     10 * time.Millisecond,
		MaxRetryDelay:         5 * time.Second,
		AutoPort:              true,
		BindPort:              DefaultPortRangeStart,
		DrainBatchSize:        32,
		CommandQueueSize:      256,
		GossipQueueCap:        1024,
		LinkWindowBytes:       16 << 20,
		RequireAuthentication: true,
	}
}

func (mc ManagerConfig) NodeConnectionConfig() NodeConnectionConfig {
	return NodeConnectionConfig{
		AuthorizePeer:         mc.AuthorizePeer,
		ResolvePeerKey:        mc.ResolvePeerKey,
		HandshakeTimeout:      mc.HandshakeTimeout,
		AuthenticationKey:     append([]byte(nil), mc.AuthenticationKey...),
		SigningKey:            append(ed25519.PrivateKey(nil), mc.SigningKey...),
		MaxMessageSize:        mc.MaxMessageSize,
		RequireAuthentication: mc.RequireAuthentication,
	}
}

type nodeCommand struct {
	Data any
	Type commandType
}

type commandType int

const (
	cmdConnect commandType = iota
	cmdConnected
	cmdDisconnected
	cmdKill
)

type connectData struct {
	Addr string
	Port int
	// redial marks the connect issued by the loop's own redial timer.
	redial bool
}

type connectedData struct {
	Connection *NodeConnection
}

// disconnectedData reports the end of a connection or of a failed dial. A
// failed dial carries no Connection.
type disconnectedData struct {
	Error       error
	Connection  *NodeConnection
	ShouldRetry bool
}

type nodeControlLoop struct {
	ctx        context.Context
	manager    *manager
	commands   chan nodeCommand
	connection *NodeConnection
	// successor is the preferred connection waiting for connection's run to
	// end before it takes over the node's queues.
	successor *NodeConnection
	logger    *zap.Logger
	cancel    context.CancelFunc
	nodeState *NodeState
	// retry is the pending redial timer; its callback is tracked by the
	// manager's wait group.
	retry  *time.Timer
	nodeID cluster.NodeID
	addr   string
	// sendMu fences command delivery against the loop's exit: senders hold
	// it shared, the exiting loop exclusively while it marks itself exited
	// and closes connections still queued.
	sendMu     sync.RWMutex
	state      ConnectionState
	retryDelay time.Duration
	port       int
	exited     bool
}

type ConnectionManager interface {
	// Start begins serving peers. onMessage receives every delivered frame of
	// the default classes. onSessionEnd reports that the session with a node
	// ended — the node was removed, restarted, or ended its own session for
	// this node — after the last frame of that session was delivered.
	//
	// onMessage and class receivers run on the session's reader and must
	// return: delivery is ordered, so a handler that blocks holds back every
	// later frame of the node, and a session that ends while its handler is
	// blocked is signaled only when the handler returns. Until then no later
	// session of that node delivers anything, although the link reports
	// connected.
	//
	// onSessionEnd runs while end signals are fenced against Stop; it must
	// not call Stop, RemoveManagedNode or EvictOrphanNodes, and it must
	// return. Topology's HandleNodeExit, which only sends through the local
	// router, meets this.
	//
	// A manager is single-use: Start after Stop, or a second Start, fails.
	// Stop abandons session ends still waiting for an earlier session, so a
	// restarted manager could not keep the ordering; a new execution builds
	// a new manager.
	Start(ctx context.Context, onMessage func(nodeID cluster.NodeID, data []byte), onSessionEnd func(nodeID cluster.NodeID)) error
	Stop() error
	// Incarnation identifies this process to peers; a peer that observes a
	// new incarnation for a node ID knows the node restarted.
	Incarnation() uint64
	SendToNode(nodeID cluster.NodeID, data []byte, class Class) error
	// SendConnected queues data for a node whose link is connected and
	// reports whether it did, so a lossy class can take another path when no
	// link is up.
	SendConnected(nodeID cluster.NodeID, data []byte, class Class) bool
	// Link reports the connected link to a node.
	Link(nodeID cluster.NodeID) (cluster.Link, bool)
	EnsureConnection(nodeID cluster.NodeID, addr string, port int)
	DisconnectFromNode(nodeID cluster.NodeID)
	ConnectedNodes() []cluster.NodeID
	GetListenPort() int

	// AddManagedNode adds a node to be managed by lifecycle events
	AddManagedNode(nodeID cluster.NodeID)
	// RemoveManagedNode ends the node's session and discards its frames. A
	// nonzero incarnation names the departing process: a session already
	// bound to a different peer incarnation belongs to its successor and is
	// kept. Zero removes whatever is bound.
	RemoveManagedNode(nodeID cluster.NodeID, incarnation uint64)
	IsManaged(nodeID cluster.NodeID) bool

	// EvictOrphanNodes removes managed nodes that are not present in the
	// supplied authoritative set. Returns the count of evicted nodes.
	// Defensive sweep against the case where a `cluster.NodeLeft` event
	// is missed under partition / gossip storm — without this, the
	// per-node state in the connection manager and its underlying
	// state_manager grows monotonically as the cluster churns.
	EvictOrphanNodes(known map[cluster.NodeID]struct{}) int

	// RecordDropReason increments internode_dropped_total{reason=...} for
	// drop events that originate outside the per-class queue path
	// (RX-side delivery failure, TX-side encode failure, etc.). Lets
	// callers count drops without taking a dependency on the unexported
	// telemetry type.
	RecordDropReason(reason string)

	// RegisterClassReceiver wires an inbound dispatcher for a single
	// sub-protocol class. When a frame with this class arrives, the
	// per-class receiver is invoked instead of the default onMessage
	// callback registered via Start. Returns false if a receiver is
	// already registered for the class. The mesh-backed Raft transport
	// uses this to claim ClassRaftRPC; the default class set continues
	// to flow through Start's onMessage.
	RegisterClassReceiver(class Class, recv func(nodeID cluster.NodeID, data []byte)) bool
}

type manager struct {
	managedChanged chan struct{}
	ctx            context.Context
	listener       net.Listener
	cancel         context.CancelFunc
	logger         *zap.Logger
	onMessage      func(cluster.NodeID, []byte)
	tlsConfig      *tls.Config
	nodeStates     *NodeStateManager
	controlLoops   map[cluster.NodeID]*nodeControlLoop
	// classReceivers is accessed on every inbound frame (lookupClassReceiver
	// runs in the read hot path). Registrations happen only at boot, so we
	// keep the array behind an atomic.Pointer snapshot.
	classReceivers atomic.Pointer[[numClasses]func(cluster.NodeID, []byte)]
	config         ManagerConfig
	wg             sync.WaitGroup
	incarnation    uint64
	actualPort     int
	controlLoopsMu sync.Mutex
	registerMu     sync.Mutex
	managedMu      sync.Mutex
	// started marks the manager's single use.
	started atomic.Bool
}

func NewConnectionManager(config ManagerConfig, coll metrics.Collector) ConnectionManager {
	config.AuthenticationKey = append([]byte(nil), config.AuthenticationKey...)
	config.SigningKey = append(ed25519.PrivateKey(nil), config.SigningKey...)
	logger := config.Logger.Named("conn")
	tel := newTelemetry(coll)
	return &manager{
		config:       config,
		logger:       logger,
		nodeStates:   NewNodeStateManager(config, tel, logger),
		controlLoops: make(map[cluster.NodeID]*nodeControlLoop),
		incarnation:  randomNonZero(),
	}
}

func (m *manager) Incarnation() uint64 { return m.incarnation }

func (m *manager) Start(ctx context.Context, onMessage func(nodeID cluster.NodeID, data []byte), onSessionEnd func(nodeID cluster.NodeID)) error {
	if !m.started.CompareAndSwap(false, true) {
		return errManagerSingleUse
	}
	if onMessage == nil || onSessionEnd == nil {
		return fmt.Errorf("internode message and session-end handlers are required")
	}
	if m.config.AuthorizeIncarnation == nil {
		return fmt.Errorf("internode incarnation authorizer is required")
	}
	if m.config.LinkWindowBytes <= 0 {
		return fmt.Errorf("internode link window must be positive, got %d", m.config.LinkWindowBytes)
	}
	if m.config.RequireAuthentication {
		if len(m.config.AuthenticationKey) == 0 {
			return fmt.Errorf("internode authentication key is required")
		}
		if len(m.config.SigningKey) != ed25519.PrivateKeySize {
			return fmt.Errorf("internode signing key is required")
		}
		if m.config.ResolvePeerKey == nil {
			return fmt.Errorf("internode peer key resolver is required")
		}
		if m.config.AuthorizePeer == nil {
			return fmt.Errorf("internode peer authorizer is required")
		}
	}
	m.ctx, m.cancel = context.WithCancel(ctx)
	m.onMessage = onMessage
	m.nodeStates.sessionEnded = onSessionEnd

	if m.config.TLS.Enabled {
		tlsConfig, err := loadTLSConfig(m.config.TLS)
		if err != nil {
			return NewLoadTLSError(err)
		}
		m.tlsConfig = tlsConfig
	}

	listener, actualPort, err := m.startListener()
	if err != nil {
		return NewStartListenerError(err)
	}

	m.listener = listener
	m.actualPort = actualPort
	m.logger.Info("TCP listener started", zap.String("address", m.config.BindAddr), zap.Int("port", actualPort))

	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		m.acceptLoop()
	}()

	return nil
}

func (m *manager) Stop() error {
	m.logger.Info("Stopping connection manager...")
	if m.cancel != nil {
		m.cancel()
	}
	if m.listener != nil {
		_ = m.listener.Close()
	}

	m.controlLoopsMu.Lock()
	for _, loop := range m.controlLoops {
		loop.cancel()
	}
	m.controlLoops = make(map[cluster.NodeID]*nodeControlLoop)
	m.controlLoopsMu.Unlock()

	m.wg.Wait()
	// Readers and retries have ended; ends still waiting for an earlier
	// session are abandoned, and Stop returns after any running end signal.
	m.nodeStates.stopSettling()
	m.logger.Info("Connection manager stopped")
	return nil
}

// ContextConnectionManager is optional transactional queue admission. Error
// means data was not retained; success does not guarantee remote delivery.
type ContextConnectionManager interface {
	SendToNodeContext(context.Context, cluster.NodeID, []byte, Class) error
}

func (m *manager) SendToNodeContext(ctx context.Context, nodeID cluster.NodeID, data []byte, class Class) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if m.ctx != nil {
		if err := m.ctx.Err(); err != nil {
			return err
		}
		admissionCtx, cancel := context.WithCancel(ctx)
		stop := context.AfterFunc(m.ctx, cancel)
		defer stop()
		defer cancel()
		ctx = admissionCtx
	}
	// Cancellation bounds admission, not delivery of an accepted message.
	return m.nodeStates.QueueMessageClassContext(ctx, nodeID, data, class)
}

func (m *manager) SendToNode(nodeID cluster.NodeID, data []byte, class Class) error {
	err := m.nodeStates.QueueMessageClass(nodeID, data, class)
	if err != nil {
		if errors.Is(err, ErrNodeNotManaged) {
			m.nodeStates.tel.recordDrop(class, "node_not_managed")
			return newNodeAdmissionError(nodeID, err)
		}
		// ErrQueueFull surfaces to the caller (broadcast path will count it).
		return err
	}
	return nil
}

func (m *manager) SendConnected(nodeID cluster.NodeID, data []byte, class Class) bool {
	if _, state := m.nodeStates.GetNodeConnection(nodeID); state != StateConnected {
		return false
	}
	return m.nodeStates.QueueMessageClass(nodeID, data, class) == nil
}

func (m *manager) Link(nodeID cluster.NodeID) (cluster.Link, bool) {
	conn, state := m.nodeStates.GetNodeConnection(nodeID)
	if state != StateConnected || conn == nil {
		return cluster.Link{}, false
	}
	return cluster.Link{Remote: conn.conn.RemoteAddr().String(), Dialed: conn.dialed}, true
}

// EnsureConnection records the peer's address and dials it unless a
// connection already exists. Both sides of a pair dial; the control loop keeps
// one connection when both succeed.
func (m *manager) EnsureConnection(nodeID cluster.NodeID, addr string, port int) {
	if m.nodeStates.GetNodeState(nodeID) == nil {
		m.logger.Error("EnsureConnection called for an unmanaged node. This is a logic error.", zap.String("node", nodeID))
		return
	}

	m.nodeStates.UpdateNodeAddress(nodeID, addr, port)
	_, currentState := m.nodeStates.GetNodeConnection(nodeID)
	if currentState == StateConnected {
		return
	}

	m.sendCommand(nodeID, nodeCommand{
		Type: cmdConnect,
		Data: connectData{Addr: addr, Port: port},
	})
}

func (m *manager) DisconnectFromNode(nodeID cluster.NodeID) {
	m.sendCommand(nodeID, nodeCommand{Type: cmdKill})
}

func (m *manager) ConnectedNodes() []cluster.NodeID {
	return m.nodeStates.GetConnectedNodes()
}

func (m *manager) AddManagedNode(nodeID cluster.NodeID) {
	defer m.notifyManagedChange()
	// Serialize membership and inbound admission with state detachment.
	m.controlLoopsMu.Lock()
	defer m.controlLoopsMu.Unlock()
	m.logger.Info("Adding new managed node", zap.String("node", nodeID))

	// If the node already has state, it was either:
	// (a) auto-managed by handleInboundConnection (possibly with an active
	//     or in-flight connection), or
	// (b) a stale entry left behind somehow.
	//
	// In case (a) we must not tear down the control loop because it may hold
	// a healthy connection or have a cmdConnected in flight. In case (b) the
	// state is already clean (RemoveManagedNode would have been called on
	// node leave). Either way, skipping teardown is safe.
	if m.nodeStates.GetNodeState(nodeID) != nil {
		m.logger.Debug("Node already managed, skipping teardown",
			zap.String("node", nodeID))
		return
	}

	// If there's an old control loop for this node (e.g. from a previous
	// incarnation that left and is now rejoining), tear it down first to
	// prevent the old loop from interfering with the new state.
	if oldLoop, exists := m.controlLoops[nodeID]; exists {
		m.logger.Info("Tearing down stale control loop for rejoining node", zap.String("node", nodeID))
		oldLoop.cancel()
		delete(m.controlLoops, nodeID)
	}

	m.nodeStates.CreateNodeState(nodeID)
}

func (m *manager) RemoveManagedNode(nodeID cluster.NodeID, incarnation uint64) {
	// Cancel the control loop directly and remove it from the map.
	// This is synchronous with respect to the map entry, preventing
	// races where a new node with the same ID starts before the old
	// loop has processed cmdKill.
	m.controlLoopsMu.Lock()
	state := m.nodeStates.GetNodeState(nodeID)
	if state != nil {
		// The incarnation check and the detach hold the queue lock, which a
		// handshake also holds while it rebinds the session to a restarted
		// peer: either the rebinding is seen here, or the rebinding sees the
		// state detached.
		state.queueMu.Lock()
		if bound := state.session.peerIncarnation; incarnation != 0 && bound != 0 && bound != incarnation {
			state.queueMu.Unlock()
			m.controlLoopsMu.Unlock()
			m.logger.Info("Keeping session of restarted node on departure of its previous incarnation",
				zap.String("node", nodeID))
			return
		}
		m.nodeStates.nodeStates.CompareAndDelete(nodeID, state)
		state.queueMu.Unlock()
	}
	m.logger.Info("Removing managed node", zap.String("node", nodeID))
	if loop, exists := m.controlLoops[nodeID]; exists {
		loop.cancel()
		delete(m.controlLoops, nodeID)
	}

	var departed *session
	if state == nil {
		// No session exists; the departure is still signaled, in order with
		// the node's other sessions, and a state admitted meanwhile follows it.
		departed = m.nodeStates.chainSession(nodeID, 0)
		departed.ended.Store(true)
		departed.settling = true
	}
	m.controlLoopsMu.Unlock()

	// Close connections and discard the session without holding the
	// lifecycle lock.
	if state == nil {
		m.nodeStates.signalDeparture(nodeID, departed)
		return
	}
	m.nodeStates.closeDetachedNodeState(nodeID, state)
}

func (m *manager) GetListenPort() int {
	return m.actualPort
}

func (m *manager) IsManaged(nodeID cluster.NodeID) bool {
	return m.nodeStates.GetNodeState(nodeID) != nil
}

// RecordDropReason exposes the unexported telemetry counter for callers that
// drop messages outside the per-class queue path (RX delivery failures, TX
// pre-send encode failures, etc.). The label "class" is set to "unknown"
// because those drop sites don't carry class context.
func (m *manager) RecordDropReason(reason string) {
	m.nodeStates.tel.recordDropReason(reason)
}

// RegisterClassReceiver claims a sub-protocol Class so inbound frames with
// that class bypass the default onMessage callback and go straight to recv.
// Idempotent: registering nil clears the receiver. Returns false if a
// non-nil receiver is already registered for that class.
//
// Registrations are rare (boot-time) but lookups happen on every inbound
// frame, so we publish a fresh snapshot via atomic.Pointer and lookups
// skip the mutex entirely.
func (m *manager) RegisterClassReceiver(class Class, recv func(cluster.NodeID, []byte)) bool {
	if int(class) >= numClasses {
		return false
	}
	m.registerMu.Lock()
	defer m.registerMu.Unlock()
	var next [numClasses]func(cluster.NodeID, []byte)
	if cur := m.classReceivers.Load(); cur != nil {
		next = *cur
	}
	if recv != nil && next[class] != nil {
		return false
	}
	next[class] = recv
	m.classReceivers.Store(&next)
	return true
}

func (m *manager) lookupClassReceiver(class Class) func(cluster.NodeID, []byte) {
	if int(class) >= numClasses {
		return nil
	}
	snap := m.classReceivers.Load()
	if snap == nil {
		return nil
	}
	return snap[class]
}

// EvictOrphanNodes walks the controlLoops + nodeStates and removes any
// node not in `known`. Returns the count of removals. Caller passes a
// snapshot of the membership view as the authoritative truth.
func (m *manager) EvictOrphanNodes(known map[cluster.NodeID]struct{}) int {
	if known == nil {
		return 0
	}
	// Find orphans under the controlLoops lock so we get a consistent
	// snapshot of which nodes the manager believes are alive.
	var orphans []cluster.NodeID
	m.controlLoopsMu.Lock()
	for nodeID := range m.controlLoops {
		if _, ok := known[nodeID]; !ok && nodeID != m.config.LocalNodeID {
			orphans = append(orphans, nodeID)
		}
	}
	m.controlLoopsMu.Unlock()

	// Also catch nodes that have nodeState but no controlLoop (auto-managed
	// from inbound connection that never produced traffic).
	m.nodeStates.nodeStates.Range(func(key, _ any) bool {
		nodeID := key.(cluster.NodeID)
		if nodeID == m.config.LocalNodeID {
			return true
		}
		if _, ok := known[nodeID]; ok {
			return true
		}
		// Avoid double-add if already in the orphans slice from controlLoops.
		for _, existing := range orphans {
			if existing == nodeID {
				return true
			}
		}
		orphans = append(orphans, nodeID)
		return true
	})

	for _, nodeID := range orphans {
		m.RemoveManagedNode(nodeID, 0)
		m.nodeStates.tel.recordEviction("orphan")
	}
	return len(orphans)
}

func (m *manager) sendCommand(nodeID cluster.NodeID, cmd nodeCommand) {
	m.controlLoopsMu.Lock()
	loop, exists := m.controlLoops[nodeID]
	if !exists {
		// Before creating a loop, verify the underlying state exists.
		state := m.nodeStates.GetNodeState(nodeID)
		if state == nil {
			m.controlLoopsMu.Unlock()
			m.logger.Debug("Dropping command for unmanaged node", zap.String("node", nodeID))
			cmd.release()
			return
		}

		ctx, cancel := context.WithCancel(m.ctx)
		loop = &nodeControlLoop{
			nodeID:     nodeID,
			nodeState:  state,
			manager:    m,
			commands:   make(chan nodeCommand, m.config.CommandQueueSize),
			state:      StateNone,
			ctx:        ctx,
			cancel:     cancel,
			logger:     m.logger.With(zap.String("node", nodeID)),
			retryDelay: m.config.InitialRetryDelay,
		}
		m.controlLoops[nodeID] = loop

		m.wg.Add(1)
		go func() {
			defer m.wg.Done()
			defer m.cleanupControlLoop(nodeID, loop)
			loop.run()
		}()
	}
	m.controlLoopsMu.Unlock()

	loop.deliver(cmd)
}

// release closes a connection carried by a command that no loop will handle.
func (cmd nodeCommand) release() {
	if data, ok := cmd.Data.(connectedData); ok && data.Connection != nil {
		data.Connection.Close()
	}
}

// deliver hands cmd to the loop, or releases it when the loop has ended.
func (loop *nodeControlLoop) deliver(cmd nodeCommand) {
	loop.sendMu.RLock()
	defer loop.sendMu.RUnlock()
	if loop.exited {
		cmd.release()
		return
	}
	select {
	case loop.commands <- cmd:
	case <-loop.ctx.Done():
		cmd.release()
	}
}

// exit marks the loop ended and releases every command still queued; no
// command is accepted afterwards.
func (loop *nodeControlLoop) exit() {
	loop.sendMu.Lock()
	defer loop.sendMu.Unlock()
	loop.exited = true
	for {
		select {
		case cmd := <-loop.commands:
			cmd.release()
		default:
			return
		}
	}
}

func (m *manager) cleanupControlLoop(nodeID cluster.NodeID, self *nodeControlLoop) {
	m.controlLoopsMu.Lock()
	// Only delete the map entry if it still points to THIS loop.
	// A replacement loop may have been created (e.g. by AddManagedNode
	// tearing down the old loop and sendCommand creating a new one).
	if current, exists := m.controlLoops[nodeID]; exists && current == self {
		delete(m.controlLoops, nodeID)
	}
	m.controlLoopsMu.Unlock()
	m.logger.Debug("Control loop cleaned up", zap.String("node", nodeID))
}

func (loop *nodeControlLoop) run() {
	loop.logger.Debug("Control loop started")
	defer loop.logger.Debug("Control loop stopped")

	// Every exit cancels the loop first, so a sender blocked on the full
	// command queue is released before exit fences further delivery.
	defer func() {
		loop.cancel()
		loop.exit()
	}()
	for {
		select {
		case <-loop.ctx.Done():
			loop.cleanup()
			return

		case cmd := <-loop.commands:
			if loop.handleCommand(cmd) {
				loop.cleanup()
				return
			}
		}
	}
}

func (loop *nodeControlLoop) handleCommand(cmd nodeCommand) bool {
	switch cmd.Type {
	case cmdConnect:
		data, _ := cmd.Data.(connectData)
		loop.handleConnect(data)
	case cmdConnected:
		data, _ := cmd.Data.(connectedData)
		loop.handleConnected(data)
	case cmdDisconnected:
		data, _ := cmd.Data.(disconnectedData)
		loop.handleDisconnected(data)
	case cmdKill:
		loop.handleKill()
		return true
	}
	return false
}

func (loop *nodeControlLoop) handleConnect(data connectData) {
	loop.addr = data.Addr
	loop.port = data.Port
	loop.logger.Debug("handleConnect called",
		zap.String("addr", data.Addr),
		zap.Int("port", data.Port),
		zap.String("state", loop.state.String()))
	if loop.state == StateConnecting || loop.state == StateConnected || loop.state == StateDead {
		return
	}
	// One dial chain per loop: a request while a redial is pending replaces
	// the pending redial. When the timer already fired, its own connect is
	// on the way and dials instead.
	if loop.state == StateRetrying && !data.redial {
		if !loop.retry.Stop() {
			return
		}
		loop.manager.wg.Done()
	}
	loop.retry = nil
	loop.state = StateConnecting
	if !loop.manager.nodeStates.setNodeStateForState(loop.nodeID, loop.nodeState, loop.state) {
		return
	}

	addr, port := loop.addr, loop.port
	loop.manager.wg.Add(1)
	go func() {
		defer loop.manager.wg.Done()
		loop.attemptConnection(addr, port)
	}()
}

// handleConnected keeps one connection per peer. A connection from a
// restarted peer (new incarnation) ends the old session and replaces the
// current connection regardless of dial direction. Otherwise a second
// connection replaces the current one only when it is preferred and the
// current one is not; both ends apply the same rule, so they settle on the
// same socket without exchanging messages.
func (loop *nodeControlLoop) handleConnected(data connectedData) {
	candidate := data.Connection
	loop.logger.Debug("handleConnected called",
		zap.String("state", loop.state.String()),
		zap.Bool("dialed", candidate.dialed))
	if loop.state == StateDead {
		candidate.Close()
		return
	}
	// Membership is consulted when the connection is bound, not when it was
	// handshaken: a connection that waited to reach the loop may belong to a
	// process membership has since replaced.
	if !loop.manager.config.AuthorizeIncarnation(loop.nodeID, candidate.peerIncarnation) {
		loop.logger.Debug("Refusing a process membership does not advertise")
		candidate.Close()
		if candidate.dialed && loop.connection == nil {
			loop.handleDisconnected(disconnectedData{
				Error:       newIncarnationNotAdvertisedError(loop.nodeID, candidate.peerIncarnation),
				ShouldRetry: true,
			})
		}
		return
	}
	switch loop.manager.nodeStates.bindPeerIncarnation(loop.nodeID, loop.nodeState, candidate.peerIncarnation) {
	case incarnationRejected:
		candidate.Close()
		return
	case incarnationRestarted:
		loop.logger.Info("Peer restarted; replacing its session")
		if loop.connection == nil {
			loop.adopt(candidate)
			return
		}
		if loop.successor != nil {
			loop.successor.Close()
		}
		loop.successor = candidate
		loop.connection.Close()
		return
	case incarnationBound:
	}
	if loop.connection == nil {
		loop.adopt(candidate)
		return
	}
	current := loop.connection
	if loop.successor != nil {
		current = loop.successor
	}
	if !loop.preferred(candidate) || loop.preferred(current) {
		candidate.Close()
		return
	}
	// The successor takes over once the current connection's run has ended,
	// so a single reader and writer serve the session at any time.
	if loop.successor != nil {
		loop.successor.Close()
	}
	loop.successor = candidate
	loop.connection.Close()
}

// preferred reports whether conn was dialed by the lower node ID of the pair.
func (loop *nodeControlLoop) preferred(conn *NodeConnection) bool {
	return conn.dialed == (loop.manager.config.LocalNodeID < loop.nodeID)
}

// adopt makes conn the node's connection and starts serving it.
func (loop *nodeControlLoop) adopt(conn *NodeConnection) {
	loop.connection = conn
	loop.state = StateConnected
	if !loop.manager.nodeStates.setNodeConnectionForState(loop.nodeID, loop.nodeState, conn, loop.state) {
		conn.Close()
		loop.connection = nil
		loop.state = StateNone
		return
	}
	loop.logger.Info("Connection established successfully", zap.Bool("dialed", conn.dialed))

	// Bind the connection to the node's session. Its writer resumes the
	// session, replays unacknowledged frames, then drains the queues.
	conn.bindSession(loop.manager.nodeStates, loop.nodeID, loop.nodeState, loop.manager.config.DrainBatchSize)

	loop.manager.wg.Add(1)
	go func() {
		defer loop.manager.wg.Done()
		loop.monitorConnection(conn)
	}()
}

func (loop *nodeControlLoop) handleDisconnected(data disconnectedData) {
	loop.logger.Debug("handleDisconnected called",
		zap.String("state", loop.state.String()),
		zap.Bool("should_retry", data.ShouldRetry),
		zap.Error(data.Error))
	if loop.state == StateDead {
		return
	}
	// Only the end of the serving connection, or a failed dial while none is
	// serving, changes state. Reports from a replaced socket, or from a dial
	// that ended after another connection was adopted, change nothing.
	if data.Connection != loop.connection {
		return
	}
	// Queued and unacknowledged frames stay with the session; the next
	// connection resumes it. Reset retry backoff only when the dropped
	// connection had actually completed session RESUME so an immediate peer
	// close after handshake (e.g. client auth race) still backs off cleanly.
	wasResumed := false
	if loop.connection != nil {
		wasResumed = loop.connection.wasResumed()
		loop.connection.Close()
		loop.connection = nil
	}
	if wasResumed {
		loop.retryDelay = loop.manager.config.InitialRetryDelay
	}
	if loop.successor != nil {
		next := loop.successor
		loop.successor = nil
		loop.adopt(next)
		return
	}
	addr, port, hasAddr := loop.manager.nodeStates.getNodeAddressForState(loop.nodeID, loop.nodeState)
	if !hasAddr {
		addr, port = loop.addr, loop.port
		hasAddr = addr != "" && port != 0
	}
	if data.ShouldRetry && hasAddr {
		loop.state = StateRetrying
		loop.retryDelay = min(loop.retryDelay*2, loop.manager.config.MaxRetryDelay)
		loop.manager.wg.Add(1)
		loop.retry = time.AfterFunc(loop.retryDelay, func() {
			defer loop.manager.wg.Done()
			current, currentPort, ok := loop.manager.nodeStates.getNodeAddressForState(loop.nodeID, loop.nodeState)
			if !ok {
				current, currentPort = addr, port
			}
			loop.sendCommandToSelf(nodeCommand{Type: cmdConnect, Data: connectData{Addr: current, Port: currentPort, redial: true}})
		})
	} else {
		loop.state = StateNone
	}
	loop.manager.nodeStates.setNodeConnectionForState(loop.nodeID, loop.nodeState, nil, loop.state)
}

func (loop *nodeControlLoop) handleKill() {
	loop.state = StateDead
}

func (loop *nodeControlLoop) cleanup() {
	if loop.retry != nil && loop.retry.Stop() {
		loop.manager.wg.Done()
	}
	if loop.successor != nil {
		loop.successor.Close()
		loop.successor = nil
	}
	if loop.connection != nil {
		loop.connection.Close()
		loop.connection = nil
	}
	loop.manager.nodeStates.setNodeConnectionForState(loop.nodeID, loop.nodeState, nil, StateNone)
}

func (loop *nodeControlLoop) sendCommandToSelf(cmd nodeCommand) {
	loop.deliver(cmd)
}

func (loop *nodeControlLoop) attemptConnection(addr string, port int) {
	if loop.ctx.Err() != nil {
		return
	}
	targetAddr := net.JoinHostPort(addr, fmt.Sprintf("%d", port))
	loop.logger.Debug("Attempting outbound connection", zap.String("target_addr", targetAddr))
	var conn net.Conn
	var err error
	if loop.manager.tlsConfig != nil {
		dialer := &tls.Dialer{
			NetDialer: &net.Dialer{Timeout: loop.manager.config.HandshakeTimeout},
			Config:    loop.manager.tlsConfig,
		}
		conn, err = dialer.DialContext(loop.ctx, "tcp", targetAddr)
	} else {
		dialer := &net.Dialer{Timeout: loop.manager.config.HandshakeTimeout}
		conn, err = dialer.DialContext(loop.ctx, "tcp", targetAddr)
	}
	if err != nil {
		loop.sendDisconnected(nil, err, true)
		return
	}
	nodeConn, err := PerformClientHandshake(conn, loop.manager.config.NodeConnectionConfig(), loop.logger, loop.manager.config.LocalNodeID, loop.manager.incarnation, loop.nodeID)
	if err != nil {
		loop.sendDisconnected(nil, err, true)
		return
	}

	loop.sendCommandToSelf(nodeCommand{Type: cmdConnected, Data: connectedData{Connection: nodeConn}})
}

func (loop *nodeControlLoop) monitorConnection(conn *NodeConnection) {
	if conn == nil {
		return
	}
	err := conn.Run(func(class Class, msg []byte) {
		if recv := loop.manager.lookupClassReceiver(class); recv != nil {
			recv(loop.nodeID, msg)
			return
		}
		loop.manager.onMessage(loop.nodeID, msg)
	})
	shouldRetry := false
	if err != nil {
		var connErr *ConnectionError
		if errors.As(err, &connErr) {
			shouldRetry = connErr.ShouldRetry()
		}
	}
	loop.sendDisconnected(conn, err, shouldRetry)
}

func (loop *nodeControlLoop) sendDisconnected(conn *NodeConnection, err error, shouldRetry bool) {
	loop.sendCommandToSelf(nodeCommand{Type: cmdDisconnected, Data: disconnectedData{Error: err, Connection: conn, ShouldRetry: shouldRetry}})
}

func (m *manager) startListener() (net.Listener, int, error) {
	if m.config.AutoPort {
		return m.tryPortRange()
	}
	addr := net.JoinHostPort(m.config.BindAddr, strconv.Itoa(m.config.BindPort))
	listener, err := m.listen(addr)
	if err != nil {
		return nil, 0, err
	}
	return listener, listener.Addr().(*net.TCPAddr).Port, nil
}

func (m *manager) tryPortRange() (net.Listener, int, error) {
	startPort := m.config.BindPort
	if startPort == 0 {
		listener, err := m.listen(net.JoinHostPort(m.config.BindAddr, "0"))
		if err != nil {
			return nil, 0, err
		}
		return listener, listener.Addr().(*net.TCPAddr).Port, nil
	}
	for port := startPort; port <= DefaultPortRangeEnd; port++ {
		addr := net.JoinHostPort(m.config.BindAddr, strconv.Itoa(port))
		if listener, err := m.listen(addr); err == nil {
			return listener, port, nil
		}
	}
	addr := net.JoinHostPort(m.config.BindAddr, "0")
	listener, err := m.listen(addr)
	if err != nil {
		return nil, 0, err
	}
	return listener, listener.Addr().(*net.TCPAddr).Port, nil
}

func (m *manager) listen(addr string) (net.Listener, error) {
	lc := &net.ListenConfig{}
	if m.tlsConfig != nil {
		ln, err := lc.Listen(m.ctx, "tcp", addr)
		if err != nil {
			return nil, err
		}
		return tls.NewListener(ln, m.tlsConfig), nil
	}
	return lc.Listen(m.ctx, "tcp", addr)
}

func (m *manager) acceptLoop() {
	m.logger.Debug("Accept loop started", zap.Int("listen_port", m.actualPort))
	for {
		conn, err := m.listener.Accept()
		if err != nil {
			if m.ctx.Err() != nil {
				m.logger.Debug("Accept loop stopping (context cancelled)")
				return
			}
			m.logger.Error("Failed to accept connection", zap.Error(err))
			continue
		}
		m.logger.Debug("Accepted inbound TCP connection",
			zap.String("remote_addr", conn.RemoteAddr().String()),
			zap.String("local_addr", conn.LocalAddr().String()))
		m.wg.Add(1)
		go func() {
			defer m.wg.Done()
			m.handleInboundConnection(conn)
		}()
	}
}

func (m *manager) handleInboundConnection(conn net.Conn) {
	m.logger.Debug("Handling inbound connection",
		zap.String("remote_addr", conn.RemoteAddr().String()),
		zap.String("local_node", m.config.LocalNodeID))

	nodeConn, err := PerformServerHandshake(conn, m.config.NodeConnectionConfig(), m.logger, m.config.LocalNodeID, m.incarnation)
	if err != nil {
		m.logger.Warn("Inbound handshake failed", zap.Error(err), zap.String("remote_addr", conn.RemoteAddr().String()))
		return
	}
	remoteNodeID := nodeConn.RemoteNodeID()
	m.logger.Debug("Inbound handshake succeeded", zap.String("remote_node", remoteNodeID))

	if m.nodeStates.GetNodeState(remoteNodeID) == nil {
		// Auto-management admits only the process membership advertises;
		// binding in the loop checks again, against the membership of then.
		if m.config.AuthorizePeer == nil || !m.config.AuthorizePeer(remoteNodeID, conn.RemoteAddr()) ||
			!m.config.AuthorizeIncarnation(remoteNodeID, nodeConn.peerIncarnation) {
			m.logger.Warn("Rejecting unmanaged inbound node", zap.String("node", remoteNodeID))
			nodeConn.Close()
			return
		}
		m.logger.Info("Auto-managing authorized inbound node", zap.String("node", remoteNodeID))
		m.AddManagedNode(remoteNodeID)
	}

	m.logger.Debug("Accepting inbound connection, sending cmdConnected", zap.String("remote_node", remoteNodeID))
	m.sendCommand(remoteNodeID, nodeCommand{
		Type: cmdConnected,
		Data: connectedData{Connection: nodeConn},
	})
}

func loadTLSConfig(cfg ManagerTLSConfig) (*tls.Config, error) {
	cert, err := tls.LoadX509KeyPair(cfg.CertFile, cfg.KeyFile)
	if err != nil {
		return nil, NewLoadKeyPairError(err)
	}

	caCertPool := x509.NewCertPool()
	caCert, err := os.ReadFile(cfg.CAFile)
	if err != nil {
		return nil, NewReadCACertError(err)
	}
	if ok := caCertPool.AppendCertsFromPEM(caCert); !ok {
		return nil, ErrFailedToAppendCACerts
	}

	return &tls.Config{
		Certificates: []tls.Certificate{cert},
		RootCAs:      caCertPool,
		ClientCAs:    caCertPool,
		ClientAuth:   tls.RequireAndVerifyClientCert,
		MinVersion:   tls.VersionTLS12,
	}, nil
}
