// SPDX-License-Identifier: MPL-2.0

package eventual

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/wippyai/runtime/api/cluster"
	apierror "github.com/wippyai/runtime/api/error"
	"github.com/wippyai/runtime/api/event"
	"github.com/wippyai/runtime/api/metrics"
	"github.com/wippyai/runtime/api/pid"
	"github.com/wippyai/runtime/api/relay"
	"github.com/wippyai/runtime/api/topology"
	"github.com/wippyai/runtime/api/topology/namereg/global"
	"github.com/wippyai/runtime/system/eventbus"
	"go.uber.org/zap"
)

var (
	// ErrServiceStopped is returned when calls land on a stopped service.
	ErrServiceStopped error = apierror.New(apierror.Unavailable, "eventualreg: service stopped")
	// ErrNameAlreadyRegistered is returned when a name conflicts with a
	// different PID held locally (the cluster-wide check is best-effort
	// because EVENTUAL is — by design — eventually consistent).
	ErrNameAlreadyRegistered = errors.New("eventualreg: name already registered")
)

// PeerInventory abstracts the source of "alive peer" node strings. The
// boot component wires this to the membership service.
type PeerInventory interface {
	// AlivePeers returns the node strings of all currently-alive peers,
	// excluding the local node.
	AlivePeers() []string
}

// MessageSender ships a targeted reliable frame to a specific peer.
// Used by the shard-pull anti-entropy path: when MergeRemoteState
// detects a digest mismatch, the service emits a FrameTypeShardRequest
// to the divergent peer; the peer's NotifyMsg path handles the
// response. Decoupled from membership so the package stays
// testable without spinning a memberlist.
type MessageSender interface {
	// Send delivers `payload` to `targetNode` reliably (TCP). The
	// payload already carries the eventualreg type byte; the sender
	// only wraps with the membership multiplex header.
	Send(targetNode string, payload []byte) error
}

// Config configures a Service.
type Config struct {
	// Peers supplies the current alive peer set.
	Peers PeerInventory
	// MetricsCollector may be nil.
	MetricsCollector metrics.Collector
	// Logger may be nil.
	Logger *zap.Logger
	// Bus delivers cluster.NodeLeft events so the service can reap a
	// departed node's live bindings. When nil, node-leave reaping is
	// disabled (tombstones still age out via wall-floor GC).
	Bus event.Bus
	// Sender ships targeted reliable frames for the shard-pull path.
	// When nil, mismatch detection still works but the recovery
	// channel is offline (convergence falls back to GC).
	Sender MessageSender
	// Revoker delivers name_revoked notifications to local processes that
	// lost a name to a different origin. It is the relay router: a package
	// targeted at the local PID on TopicEvents lands in that process's
	// mailbox. When nil, loss detection still mutates state correctly but no
	// signal is delivered.
	Revoker relay.Receiver
	// LocalNodeID is the string nodeID of this replica.
	LocalNodeID string
	// AntiEntropyPeriod is the cadence at which we expect Delegate.LocalState
	// to be invoked by the transport. Used for telemetry (convergence lag).
	// Default 10 s.
	AntiEntropyPeriod time.Duration
	// GCPeriod is the tombstone reap cadence. Default 20 s.
	GCPeriod time.Duration
	// WallFloor caps tombstone age when positive. Default 0 disables
	// time-based tombstone expiry; safe-counter GC remains enabled.
	WallFloor time.Duration
	// ShardRequestCooldown suppresses repeated shard requests to the
	// same peer within this window — keeps a sustained mismatch from
	// generating a request per push/pull tick. Default 5 s.
	ShardRequestCooldown time.Duration
	// BroadcastCap is the per-node cap on pending deltas before drop. Default 4096.
	BroadcastCap int
	// Standalone disables replication housekeeping only when no membership
	// or transport is configured. An empty peer list is not sufficient.
	Standalone bool
}

// Service is the gossip-based name registry.
type Service struct {
	// lastShardRequest tracks per-peer cooldown for shard-pull requests.
	// Key: peer node string. Value: unix-nanos of the last request emitted.
	// Reads/writes are guarded by lastShardRequestMu.
	lastShardRequest map[string]int64
	// held keeps only requested shard IDs, not encoded registry snapshots.
	// Requests are installed before sending so a concurrent join cannot miss
	// them. BroadcastCap bounds pending requesters; overflow falls back to the
	// next anti-entropy round. Guarded by heldMu.
	held          map[string]*heldResponse
	membershipSub *eventbus.Subscriber
	tracker       *TombstoneTracker
	gc            *GCRunner
	tel           *telemetry
	logger        *zap.Logger
	state         *State
	queue         *BroadcastQueue
	// owned holds names this node registered live and still intends to keep, with
	// the pid/priority to re-assert them. Guarded by ownedMu.
	owned map[string]ownedReg
	// ownedByPID avoids scanning all registrations on every process exit,
	// including exits of processes that never owned a name. Guarded by ownedMu.
	ownedByPID map[string]map[string]struct{}
	waiters    waiters
	done       chan struct{}
	cfg        Config
	stopOnce   sync.Once
	// Keep one name's State dot and owned intent in order. Distinct shards can
	// mutate concurrently; ownedMu only protects the shared map itself.
	ownedMutations     [ShardCount]sync.Mutex
	ownedMu            sync.Mutex
	lastShardRequestMu sync.Mutex
	heldMu             sync.Mutex
	stopped            atomic.Bool
}

// ownedReg is a locally-held registration the service can re-assert.
type ownedReg struct {
	pid      pid.PID
	priority uint32
}

// NewService constructs a Service. Must call Start before use.
func NewService(cfg Config) *Service {
	if cfg.Logger == nil {
		cfg.Logger = zap.NewNop()
	}
	if cfg.AntiEntropyPeriod <= 0 {
		cfg.AntiEntropyPeriod = 10 * time.Second
	}
	if cfg.GCPeriod <= 0 {
		cfg.GCPeriod = 20 * time.Second
	}
	if cfg.BroadcastCap <= 0 {
		cfg.BroadcastCap = 4096
	}
	if cfg.ShardRequestCooldown <= 0 {
		cfg.ShardRequestCooldown = 5 * time.Second
	}

	cfg.Standalone = cfg.Standalone && cfg.Peers == nil && cfg.Sender == nil
	state := NewState(cfg.LocalNodeID)
	queue := NewBroadcastQueue(cfg.LocalNodeID, cfg.BroadcastCap, state.NodeString)
	tracker := NewTombstoneTracker()
	tel := newTelemetry(cfg.MetricsCollector, cfg.LocalNodeID)

	s := &Service{
		cfg:              cfg,
		state:            state,
		queue:            queue,
		tracker:          tracker,
		tel:              tel,
		logger:           cfg.Logger.Named("eventualreg"),
		lastShardRequest: map[string]int64{},
		owned:            map[string]ownedReg{},
		done:             make(chan struct{}),
		ownedByPID:       map[string]map[string]struct{}{},
	}

	gcCfg := GCConfig{
		State:     state,
		Tracker:   tracker,
		AliveFn:   func() map[string]struct{} { return s.aliveSet() },
		Period:    cfg.GCPeriod,
		WallFloor: cfg.WallFloor,
		OnSafe: func(n int) {
			tel.recordTombstoneGC("safe_counter", n)
		},
		OnWallFloor: func(n int) {
			tel.recordTombstoneGC("wall_floor", n)
		},
		OnReclaim: func(n int) {
			tel.recordNodeReclaim(n)
		},
	}
	s.gc = NewGCRunner(gcCfg)

	return s
}

// Start begins background tasks (GC reaper) and subscribes to cluster
// NodeLeft so a departed node's live bindings get reaped.
func (s *Service) Start(ctx context.Context) error {
	s.gc.Start()
	if s.cfg.Bus != nil {
		// One subscription keeps NodeLeft and NodeJoined in membership order.
		sub, err := eventbus.NewSubscriber(ctx, s.cfg.Bus, cluster.System, "", s.onMembershipEvent)
		if err != nil {
			return err
		}
		s.membershipSub = sub
	}
	s.logger.Info("eventualreg started",
		zap.String("node", s.cfg.LocalNodeID),
		zap.Duration("anti_entropy_period", s.cfg.AntiEntropyPeriod),
		zap.Duration("gc_period", s.cfg.GCPeriod))
	return nil
}

// Stop halts background tasks.
func (s *Service) Stop() error {
	s.stopOnce.Do(func() {
		s.stopped.Store(true)
		close(s.done)
		s.heldMu.Lock()
		clear(s.held)
		s.heldMu.Unlock()
		if s.membershipSub != nil {
			s.membershipSub.Close()
		}
		s.gc.Stop()
	})
	s.logger.Info("eventualreg stopped")
	return nil
}

// --- Public API ---

// RegisterOption configures a Register call.
type RegisterOption func(*registerOptions)

type registerOptions struct {
	priority uint32
}

// WithPriority sets the cross-origin conflict precedence for the registration.
// Higher priority wins concurrent cross-origin conflicts regardless of arrival
// order. Default 0.
func WithPriority(p uint32) RegisterOption {
	return func(o *registerOptions) { o.priority = p }
}

// Register associates `name` with `p` in the eventual cluster registry.
// Returns the registered PID and nil on success. Returns the existing PID and
// ErrNameAlreadyRegistered when the name is held locally by a different PID, or
// when a different-origin entry out-ranks this fresh claim (the caller lost the
// concurrent conflict — a name_revoked is also signaled to `p`). Other naming
// scopes store independent bindings; precedence belongs to composed resolution.
func (s *Service) Register(name string, p pid.PID) (pid.PID, error) {
	return s.register(name, p)
}

// RegisterWithOptions is Register with conflict-resolution options.
func (s *Service) RegisterWithOptions(name string, p pid.PID, opts ...RegisterOption) (pid.PID, error) {
	return s.register(name, p, opts...)
}

func (s *Service) register(name string, p pid.PID, opts ...RegisterOption) (pid.PID, error) {
	if s.stopped.Load() {
		return pid.PID{}, ErrServiceStopped
	}

	var o registerOptions
	for _, opt := range opts {
		opt(&o)
	}
	mutation := &s.ownedMutations[ShardFor(name)]
	mutation.Lock()
	res := s.state.Register(name, p, time.Now().UnixMilli(), o.priority)
	if res.Won {
		s.ownedMu.Lock()
		if old, exists := s.owned[name]; !exists || !old.pid.Equal(p) {
			s.forgetOwnedLocked(name)
			key := p.String()
			names := s.ownedByPID[key]
			if names == nil {
				names = make(map[string]struct{})
				s.ownedByPID[key] = names
			}
			names[name] = struct{}{}
		}
		s.owned[name] = ownedReg{pid: p, priority: o.priority}
		s.ownedMu.Unlock()
	}
	mutation.Unlock()
	if res.Won {
		s.waiters.wake(name)
	}
	if !res.Won {
		if res.Lost != nil {
			// Cross-origin loss: the local dot was minted and installed, so
			// broadcast it for cluster convergence, then signal the loser.
			s.broadcast(res.Entry)
			s.emitRevoke(res.Lost)
			s.tel.recordRegister("conflict_cross_origin")
			s.tel.setEntries(s.state.LiveCount(), s.state.TombstoneCount())
			s.tel.setQueueDepth(s.queue.Depth())
		} else {
			// Same-node, different PID: hard local rejection, no dot minted.
			s.tel.recordRegister("conflict_local")
		}
		return res.Winner.PID, ErrNameAlreadyRegistered
	}
	s.broadcast(res.Entry)
	s.tel.recordRegister("ok")
	s.tel.setEntries(s.state.LiveCount(), s.state.TombstoneCount())
	s.tel.setQueueDepth(s.queue.Depth())
	return p, nil
}

// A standalone service has no transport to drain the delta queue.
func (s *Service) broadcast(e *Entry) {
	if !s.cfg.Standalone {
		s.queue.Push(e)
	}
}

// emitRevoke delivers a name_revoked notification to the local process named by
// the lost binding. It fires once per transition naturally: State.Apply reports
// a LostBinding only when a merge changes the winner away from a local live dot,
// and re-applying the same remote winner is a MergeNoop with no LostBinding, so
// anti-entropy replays never re-signal. The Register immediate-loss path is also
// single-shot. The signal carries the exact {Name, PID} so a consumer can ignore
// a stale revoke whose PID no longer matches its current registration.
func (s *Service) emitRevoke(lost *LostBinding) {
	if lost == nil {
		return
	}
	s.tel.recordRevoke()
	if s.cfg.Revoker == nil {
		return
	}
	pkg := topology.CancelPackage(topology.SystemPID, lost.PID, "name revoked: "+lost.Name)
	if err := s.cfg.Revoker.Send(pkg); err != nil {
		s.logger.Debug("eventualreg: deliver name-revoked cancel failed",
			zap.String("name", lost.Name), zap.String("pid", lost.PID.String()), zap.Error(err))
	}
}

// Unregister tombstones a name. Returns true if the name was held by us.
func (s *Service) Unregister(name string) bool {
	if s.stopped.Load() {
		return false
	}
	mutation := &s.ownedMutations[ShardFor(name)]
	mutation.Lock()
	e := s.state.unregister(name, time.Now().UnixMilli(), s.cfg.Standalone)
	s.ownedMu.Lock()
	s.forgetOwnedLocked(name)
	s.ownedMu.Unlock()
	mutation.Unlock()
	if e == nil {
		s.tel.recordUnregister("not_found")
		return false
	}
	s.broadcast(e)
	s.tel.recordUnregister("ok")
	s.tel.setEntries(s.state.LiveCount(), s.state.TombstoneCount())
	s.tel.setQueueDepth(s.queue.Depth())
	return true
}

// ReleasePID tombstones every name this node holds for p, as Unregister does.
// A name whose owned binding is a different PID is left untouched.
func (s *Service) ReleasePID(p pid.PID) {
	if s.stopped.Load() {
		return
	}
	s.ownedMu.Lock()
	var names []string
	for name := range s.ownedByPID[p.String()] {
		names = append(names, name)
	}
	s.ownedMu.Unlock()

	for _, name := range names {
		s.releaseOwned(name, p)
	}
}

func (s *Service) releaseOwned(name string, p pid.PID) {
	mutation := &s.ownedMutations[ShardFor(name)]
	mutation.Lock()
	s.ownedMu.Lock()
	reg, ok := s.owned[name]
	if !ok || !reg.pid.Equal(p) {
		s.ownedMu.Unlock()
		mutation.Unlock()
		return
	}
	s.forgetOwnedLocked(name)
	s.ownedMu.Unlock()
	e := s.state.unregister(name, time.Now().UnixMilli(), s.cfg.Standalone)
	mutation.Unlock()
	if e == nil {
		s.tel.recordUnregister("not_found")
		return
	}
	s.broadcast(e)
	s.tel.recordUnregister("ok")
	s.tel.setEntries(s.state.LiveCount(), s.state.TombstoneCount())
	s.tel.setQueueDepth(s.queue.Depth())
}

// forgetOwnedLocked keeps forward intent and reverse ownership in sync. The
// caller holds ownedMu and the name's ownedMutations lock.
func (s *Service) forgetOwnedLocked(name string) {
	reg, ok := s.owned[name]
	if !ok {
		return
	}
	delete(s.owned, name)
	key := reg.pid.String()
	names := s.ownedByPID[key]
	delete(names, name)
	if len(names) == 0 {
		delete(s.ownedByPID, key)
	}
}

// Lookup returns the live PID for a name (Found=true), or a zero LookupResult
// if absent or tombstoned. EventualRegistry has no reverse-by-PID index, so
// ByPID(p) is unsupported — it returns Found=false with an empty NamesForPID
// slice.
func (s *Service) Lookup(_ context.Context, name string, opts ...global.LookupOption) (global.LookupResult, error) {
	var o global.LookupOptions
	for _, opt := range opts {
		opt(&o)
	}

	if o.ByPID != nil {
		return global.LookupResult{PID: *o.ByPID}, nil
	}

	p, found := s.state.Lookup(name)
	return global.LookupResult{
		PID:   p,
		Found: found,
	}, nil
}

// --- Transport hooks (called by delegate.go) ---

// DrainBroadcasts returns batched delta frames ready to send via UDP user
// broadcast. `headerOverhead` is the per-frame budget reserved by memberlist;
// `byteBudget` is the total cost (len(frame)+headerOverhead summed) the caller
// can transmit this round.
func (s *Service) DrainBroadcasts(headerOverhead, byteBudget int) [][]byte {
	frames := s.queue.Drain(headerOverhead, byteBudget)
	for _, f := range frames {
		s.tel.recordDeltaBytes("tx", "delta", len(f))
	}
	s.tel.setQueueDepth(s.queue.Depth())
	s.tel.setQueueDropped(s.queue.Dropped())
	return frames
}

// OnFrame is called by the delegate when an eventualreg frame arrives
// (UDP user-broadcast for delta frames, reliable TCP user-message for
// shard request/response). The first byte selects the parser:
//
//	FrameTypeDelta         → existing CRDT merge path
//	FrameTypeShardRequest  → encode + reply with the requested shards
//	FrameTypeShardResponse → merge each shard payload into local state
//
// Unknown frame types are dropped with a warn log.
func (s *Service) OnFrame(data []byte) {
	if s.stopped.Load() {
		return
	}
	if len(data) == 0 {
		return
	}
	ft := FrameType(data[0])
	body := data[1:]
	switch ft {
	case FrameTypeDelta:
		s.handleDeltaFrame(body)
	case FrameTypeShardRequest:
		s.handleShardRequestFrame(body)
	case FrameTypeShardResponse:
		s.handleShardResponseFrame(body)
	default:
		s.logger.Warn("eventualreg: unknown frame type", zap.Uint8("type", uint8(ft)))
	}
}

func (s *Service) handleDeltaFrame(body []byte) {
	s.tel.recordDeltaBytes("rx", "delta", len(body))
	entries, origins, err := DecodeFrame(body)
	if err != nil {
		s.logger.Warn("eventualreg: malformed delta frame", zap.Error(err))
		// Apply whatever we managed to decode.
	}
	for i := range entries {
		s.applyIncoming(&entries[i], origins[i])
	}
	s.tel.setEntries(s.state.LiveCount(), s.state.TombstoneCount())
}

func (s *Service) handleShardRequestFrame(body []byte) {
	sender, ids, err := DecodeShardRequestFrame(body)
	if err != nil {
		s.logger.Warn("eventualreg: malformed shard request", zap.Error(err))
		return
	}
	if s.cfg.Sender == nil {
		// No reply path; the requester will eventually retry on the next
		// mismatch detection. Telemetry stays silent — this is a
		// receive-side observation, not a request we emitted.
		return
	}
	var shards uint64
	for _, id := range ids {
		shards |= uint64(1) << id
	}
	response := &heldResponse{shards: shards}
	s.heldMu.Lock()
	if s.stopped.Load() {
		s.heldMu.Unlock()
		return
	}
	if s.held == nil {
		s.held = make(map[string]*heldResponse)
	}
	if _, exists := s.held[sender]; exists || len(s.held) < s.cfg.BroadcastCap {
		s.held[sender] = response
	}
	s.heldMu.Unlock()
	if s.sendShardResponse(sender, shards) {
		s.heldMu.Lock()
		// A concurrent request for the same node owns its own retry intent.
		if s.held[sender] == response {
			delete(s.held, sender)
		}
		s.heldMu.Unlock()
	}
}

// sendShardResponse regenerates a response from current state. It never holds
// heldMu while calling the transport, which can invoke membership callbacks.
func (s *Service) sendShardResponse(sender string, shards uint64) bool {
	if s.stopped.Load() {
		return false
	}
	payloads := make([][]byte, 0)
	payloadsSkipped := 0
	maxShardPayloadBytes := ReliableFrameMaxBytes - (2 + len(s.cfg.LocalNodeID))
	for id := uint16(0); id < ShardCount; id++ {
		if shards&(uint64(1)<<id) == 0 {
			continue
		}
		entries := s.state.ShardEntries(int(id))
		chunks, skipped, err := EncodeShardPayloadsBounded(id, entries, s.state.NodeString, maxShardPayloadBytes)
		if err != nil {
			s.logger.Warn("eventualreg: encode shard", zap.Uint16("shard", id), zap.Error(err))
			continue
		}
		payloadsSkipped += skipped
		payloads = append(payloads, chunks...)
	}
	if len(payloads) == 0 {
		if payloadsSkipped > 0 {
			s.logger.Warn("eventualreg: shard response entries exceeded reliable frame cap",
				zap.String("to", sender),
				zap.Int("skipped", payloadsSkipped),
				zap.Int("max_bytes", ReliableFrameMaxBytes))
		}
		return true
	}
	frames, sent, skipped, err := EncodeShardResponseFramesBounded(s.cfg.LocalNodeID, payloads, ReliableFrameMaxBytes)
	if err != nil {
		s.logger.Warn("eventualreg: encode response frame", zap.Error(err))
		return false
	}
	if skipped+payloadsSkipped > 0 {
		s.logger.Warn("eventualreg: shard response payloads exceeded reliable frame cap",
			zap.String("to", sender),
			zap.Int("skipped_payloads", skipped),
			zap.Int("skipped_entries", payloadsSkipped),
			zap.Int("max_bytes", ReliableFrameMaxBytes))
	}
	if len(frames) == 0 {
		return true
	}
	for _, frame := range frames {
		if err := s.cfg.Sender.Send(sender, frame); err != nil {
			s.logger.Debug("eventualreg: send shard response failed",
				zap.String("to", sender), zap.Error(err))
			return false
		}
	}
	s.tel.recordShardResponse("tx", sent)
	return true
}

// heldResponse is a compact retry intent. One bit per shard also deduplicates
// wire requests; no encoded frame, input buffer or captured entry is retained.
type heldResponse struct {
	shards uint64
}

// takeHeld removes and returns the response held for node.
func (s *Service) takeHeld(node string) *heldResponse {
	s.heldMu.Lock()
	defer s.heldMu.Unlock()
	response := s.held[node]
	delete(s.held, node)
	return response
}

// onMembershipEvent dispatches membership changes in the order membership
// reported them.
func (s *Service) onMembershipEvent(e event.Event) {
	switch e.Kind {
	case cluster.NodeLeft:
		s.onNodeLeftEvent(e)
	case cluster.NodeJoined:
		s.onNodeJoinedEvent(e)
	}
}

// onNodeJoinedEvent sends the shard response held for a requester that was
// not yet a live member when it asked.
func (s *Service) onNodeJoinedEvent(e event.Event) {
	if s.stopped.Load() || s.cfg.Sender == nil {
		return
	}
	ne, ok := e.Data.(cluster.NodeEvent)
	if !ok {
		return
	}
	response := s.takeHeld(ne.Node.ID)
	if response != nil {
		s.sendShardResponse(ne.Node.ID, response.shards)
	}
}

func (s *Service) handleShardResponseFrame(body []byte) {
	sender, rest, err := DecodeShardResponseFrame(body)
	if err != nil {
		s.logger.Warn("eventualreg: malformed shard response", zap.Error(err))
		return
	}
	now := time.Now()
	count := 0
	for len(rest) > 0 {
		payload, consumed, err := DecodeShardPayload(rest)
		if err != nil {
			s.logger.Warn("eventualreg: decode shard payload",
				zap.String("from", sender), zap.Error(err))
			break
		}
		for i := range payload.Entries {
			s.applyIncoming(&payload.Entries[i], payload.Origins[i])
		}
		count++
		rest = rest[consumed:]
	}
	if count > 0 {
		s.tel.recordShardResponse("rx", count)
		s.tel.recordAntiEntropy("ok", float64(time.Since(now).Milliseconds()), count)
		s.tel.setEntries(s.state.LiveCount(), s.state.TombstoneCount())
		// Treat a bulk shard recovery as a cross-subsystem
		// re-registration burst, same shape as MergeShardPayload.
		s.tel.recordReregistration()
	}
}

// RequestShards emits a FrameTypeShardRequest to `peer` listing the
// shard indices the local node currently disagrees with. The cooldown
// suppresses repeated requests to the same peer inside
// `cfg.ShardRequestCooldown`. Returns true when the request was
// emitted (also true when the sender returned an error — telemetry
// captures the failure). Returns false when:
//
//   - a request to this peer fired recently (cooldown not elapsed)
//   - no sender is configured
//   - shardIDs is empty
//
// Designed so the delegate's MergeRemoteState can call it
// unconditionally on a digest mismatch without re-implementing rate
// limiting.
func (s *Service) RequestShards(peer string, shardIDs []uint16) bool {
	if s.stopped.Load() || s.cfg.Sender == nil || peer == "" || len(shardIDs) == 0 {
		return false
	}
	nowNs := time.Now().UnixNano()
	s.lastShardRequestMu.Lock()
	last := s.lastShardRequest[peer]
	cooldown := s.cfg.ShardRequestCooldown.Nanoseconds()
	if last != 0 && nowNs-last < cooldown {
		s.lastShardRequestMu.Unlock()
		s.tel.recordShardRequest("suppressed")
		return false
	}
	s.lastShardRequest[peer] = nowNs
	s.lastShardRequestMu.Unlock()

	frame, err := EncodeShardRequestFrame(s.cfg.LocalNodeID, shardIDs)
	if err != nil {
		s.logger.Warn("eventualreg: encode shard request", zap.Error(err))
		return false
	}
	if err := s.cfg.Sender.Send(peer, frame); err != nil {
		s.tel.recordShardRequest("send_error")
		s.logger.Debug("eventualreg: send shard request failed",
			zap.String("to", peer), zap.Error(err))
		return true
	}
	s.tel.recordShardRequest("sent")
	return true
}

// LocalDigest builds the digest for outgoing push/pull.
func (s *Service) LocalDigest() Digest {
	return MakeDigest(s.state)
}

// LocalShardPayload returns the bulk-transfer payload for a shard.
func (s *Service) LocalShardPayload(shardID uint16) ([]byte, error) {
	if int(shardID) >= ShardCount {
		return nil, errors.New("eventualreg: shard out of range")
	}
	entries := s.state.ShardEntries(int(shardID))
	buf, err := EncodeShardPayload(nil, shardID, entries, s.state.NodeString)
	if err != nil {
		return nil, err
	}
	s.tel.recordDeltaBytes("tx", "full_shard", len(buf))
	return buf, nil
}

// MergeShardPayload applies a peer's shard data and updates trackers.
// `start` is the wall time when the round began (for convergence-lag
// telemetry). `peer` is recorded for diagnostics only.
func (s *Service) MergeShardPayload(peer string, data []byte, start time.Time) error {
	s.tel.recordDeltaBytes("rx", "full_shard", len(data))
	payload, _, err := DecodeShardPayload(data)
	if err != nil {
		s.tel.recordAntiEntropy("decode_error", float64(time.Since(start).Milliseconds()), 0)
		return err
	}
	for i := range payload.Entries {
		s.applyIncoming(&payload.Entries[i], payload.Origins[i])
	}
	// Bulk shard receipt during rejoin counts as cluster-wide re-registrations
	// flowing back into this node — surfaces in the soak gate so a flood
	// would be caught.
	s.tel.recordReregistration()
	s.tel.recordAntiEntropy("ok", float64(time.Since(start).Milliseconds()), 1)
	s.tel.setEntries(s.state.LiveCount(), s.state.TombstoneCount())
	_ = peer
	return nil
}

// OnPeerDigest records that `peer` has acknowledged its own state up to its
// CV; we use this for tombstone GC. The digest itself doesn't carry a CV
// (only hashes), so callers must provide it separately. For memberlist
// push/pull, the CV travels alongside in the LocalState multiplex.
func (s *Service) OnPeerDigest(peer string, peerCV []uint64) {
	s.tracker.RecordAck(peer, peerCV)
}

// OnPeerLeft drops a peer from the tombstone tracker so it stops blocking GC.
func (s *Service) OnPeerLeft(peer string) {
	s.tracker.ForgetPeer(peer)
}

// onNodeLeftEvent handles cluster.NodeLeft: it reaps every live binding whose
// resolved PID lives on the departed node and drops the peer from the
// tombstone tracker. Every surviving node runs this deterministically on the
// same NodeLeft, so the reap converges via gossip.
func (s *Service) onNodeLeftEvent(e event.Event) {
	if s.stopped.Load() {
		return
	}
	ne, ok := e.Data.(cluster.NodeEvent)
	if !ok {
		return
	}
	node := ne.Node.ID
	if node == "" || node == s.cfg.LocalNodeID {
		return
	}
	s.takeHeld(node)
	s.handleNodeLeft(node)
}

// handleNodeLeft tombstones every live binding whose resolved PID lives on the
// departed node, forgets the peer in the GC tracker, and drops its shard-pull
// cooldown. The departed node is the origin of its own names, so the reap must
// tombstone the foreign-origin dot in place (State.ReapNode) — Unregister only
// touches the local origin's dot and would be a no-op for a departed peer's
// bindings.
func (s *Service) handleNodeLeft(node string) {
	tombstones := s.state.ReapNode(node)
	for _, e := range tombstones {
		s.broadcast(e)
	}
	if len(tombstones) > 0 {
		s.tel.setEntries(s.state.LiveCount(), s.state.TombstoneCount())
		s.tel.setQueueDepth(s.queue.Depth())
	}

	s.lastShardRequestMu.Lock()
	delete(s.lastShardRequest, node)
	s.lastShardRequestMu.Unlock()

	s.OnPeerLeft(node)
	if len(tombstones) > 0 {
		s.logger.Info("eventualreg: reaped departed node bindings",
			zap.String("node", node), zap.Int("count", len(tombstones)))
	}
}

// State returns the underlying State for tests and tooling. Not for hot paths.
func (s *Service) State() *State { return s.state }

// Tracker returns the tombstone tracker for tests and tooling.
func (s *Service) Tracker() *TombstoneTracker { return s.tracker }

// CVSnapshot is a convenience for callers that need to attach our CV to push/pull.
func (s *Service) CVSnapshot() []uint64 { return s.state.CVSnapshot() }

// --- topology.EventualRegistry adapter ---

// Ensure Service satisfies topology.EventualRegistry.
var _ topology.EventualRegistry = (*Service)(nil)
var _ topology.EventualAwaiter = (*Service)(nil)

// --- internal ---

func (s *Service) applyIncoming(e *Entry, originStr string) {
	// Intern origin if we haven't seen it before so cv tracks it.
	internedOrigin := s.state.internNode(originStr)
	e.Node = internedOrigin

	outcome, fwd, lost := s.state.Apply(e)
	if outcome != MergeNoop {
		s.waiters.wake(e.Name)
	}

	// Epidemic forwarding: a frame that changed local state is new information,
	// so re-broadcast it. The origin emits each delta one-shot to only
	// GossipNodes peers; without forwarding the rest of the cluster converges
	// solely via slow anti-entropy. Loop-free because a re-applied entry is a
	// MergeNoop and is not re-queued. A superseded prior-incarnation dot forwards
	// the re-minted local dot instead. The queued entry is a copy: State retains
	// the forwarded dot and may mutate it on later merges.
	if fwd != nil {
		cp := *fwd
		s.broadcast(&cp)
		s.tel.setQueueDepth(s.queue.Depth())
	}

	// A state-changing dot this replica accepts for its own origin is a
	// tombstone, such as a peer's node-left reap of a binding this node still
	// owns. Re-assert the owned name so it is re-minted above the tombstone and
	// the cluster converges back to live.
	if e.Node == s.state.LocalNode() &&
		(outcome == MergeApplied || outcome == MergeDeleteWins || outcome == MergeConflictResolved) {
		s.reassertOwned(e.Name)
	}

	switch outcome {
	case MergeApplied:
		// nothing extra
	case MergeConflictResolved:
		s.tel.recordMergeConflict("concurrent")
		// A local-origin live binding lost to a different origin: signal the
		// home process. Deduped per lost dot, so anti-entropy re-applying the
		// same winner does not re-fire.
		if lost != nil {
			s.emitRevoke(lost)
		}
	case MergeDeleteWins:
		s.tel.recordMergeConflict("delete_wins")
	case MergeSuperseded:
		s.tel.recordMergeConflict("prior_incarnation")
	case MergeNoop:
		if e.Deleted {
			// Late-arriving tombstone for an entry we no longer have.
			s.tel.recordTombstoneLate()
		}
	}
}

// reassertOwned re-registers a name this node still owns whose live binding was
// overwritten by a stale same-origin dot (see applyIncoming). It no-ops when the
// name is not owned or already resolves to our pid, so it fires at most once per
// stale override and cannot loop.
func (s *Service) reassertOwned(name string) {
	mutation := &s.ownedMutations[ShardFor(name)]
	mutation.Lock()
	s.ownedMu.Lock()
	reg, ok := s.owned[name]
	s.ownedMu.Unlock()
	if !ok || s.stopped.Load() {
		mutation.Unlock()
		return
	}
	if cur, found := s.state.Lookup(name); found && cur.Equal(reg.pid) {
		mutation.Unlock()
		return
	}
	res := s.state.Register(name, reg.pid, time.Now().UnixMilli(), reg.priority)
	mutation.Unlock()
	if !res.Won || res.Entry == nil {
		return
	}
	s.waiters.wake(name)
	s.broadcast(res.Entry)
	s.tel.recordReregistration()
	s.tel.setEntries(s.state.LiveCount(), s.state.TombstoneCount())
	s.tel.setQueueDepth(s.queue.Depth())
}

// aliveSet returns the current alive peer set (including self) as a lookup
// map. Used by GC to compute safe counters.
func (s *Service) aliveSet() map[string]struct{} {
	out := map[string]struct{}{}
	if s.cfg.Peers != nil {
		for _, p := range s.cfg.Peers.AlivePeers() {
			out[p] = struct{}{}
		}
	}
	out[s.cfg.LocalNodeID] = struct{}{}
	return out
}
