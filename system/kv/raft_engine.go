// SPDX-License-Identifier: MPL-2.0

package kv

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	raftapi "github.com/wippyai/runtime/api/cluster/raft"
	"github.com/wippyai/runtime/api/relay"
	kvapi "github.com/wippyai/runtime/api/store/kv"
	"github.com/wippyai/runtime/cluster/raft/multiplex"
	"go.uber.org/zap"
)

// raftApplyTimeout bounds a single raft Apply.
const raftApplyTimeout = 5 * time.Second

// raftSubmitter is the narrow slice of raftapi.Service the engine needs:
// propose a command, learn leadership, and resolve the leader for forwarding.
// raftapi.Service satisfies it.
type raftSubmitter interface {
	Apply(cmd []byte, timeout time.Duration) (*raftapi.ApplyResponse, error)
	IsLeader() bool
	Leader() (raftapi.ServerID, raftapi.ServerAddress, error)
	Barrier(timeout time.Duration) error
	CommitIndex() uint64
}

// Authority snapshot envelopes deliberately stay below the relay's reliable
// user-message ceiling. The request bound covers encoded keys; the reply bound
// covers encoded keys and detached values.
const (
	maxAuthoritySnapshotKeys     = 256
	maxAuthoritySnapshotBytes    = 64 * 1024
	maxAuthoritySnapshotKeyBytes = 4 * 1024
	maxAuthorityConcurrent       = 32
)

// LinearizableEngine is a kvapi.Engine that can also serve barriered reads and
// scans stamped with the cluster commit index. Only the raft backend satisfies
// it; the kv-backed name registry requires it.
type LinearizableEngine interface {
	kvapi.Engine
	GetLinearizable(key string) (kvapi.Entry, error)
	ScanAtIndex(prefix string, fn func(kvapi.Entry) bool) (uint64, error)
}

// leaseSweepInterval is how often the leader scans for expired leases.
const leaseSweepInterval = time.Second

// RaftEngine implements kvapi.Engine over the shared cluster raft. Reads are
// local from the replicated FSM; writes are proposed through raft on the leader.
// A single RaftEngine is shared node-wide; store.kv.raft entries scope it by
// key namespace.
type RaftEngine struct { //nolint:govet // field order follows lock and lifecycle ownership
	raft             raftSubmitter
	watchOwner       *watchOwner
	ctx              context.Context
	fsm              *RaftFSM
	logger           *zap.Logger
	router           relay.Receiver
	fallbackPeers    func() []raftapi.ServerID
	deadlines        map[kvapi.LeaseID]time.Time
	pending          map[uint64]chan applyResult
	pendingReads     map[uint64]chan readResult
	pendingAuthority map[uint64]authorityWaiter
	cancel           context.CancelFunc
	localNode        string
	forwardWait      time.Duration
	wg               sync.WaitGroup
	leaseSeq         atomic.Uint64
	schedMu          sync.Mutex
	fwdMu            sync.Mutex
	authorityMu      sync.Mutex
	authoritySem     chan struct{}
	authorityStop    bool
	forwardMu        sync.Mutex
	forwardSem       chan struct{}
	forwardStop      bool
}

type authorityWaiter struct {
	peer string
	ch   chan authorityResult
	keys []string
}

type authorityResult struct { //nolint:govet // wire result keeps detached snapshot and status together
	snapshot kvapi.AuthoritySnapshot
	err      error
	// notLeader is a protocol-level rejection that permits leader resolution
	// and retry; all other relay failures are surfaced without replay.
	notLeader bool
}

// NewRaftEngine builds the shared engine. localNode scopes generated lease ids.
// router carries leader-forwarded writes; nil disables forwarding (writes then
// only succeed on the leader).
func NewRaftEngine(raft raftSubmitter, fsm *RaftFSM, localNode string, router relay.Receiver, logger *zap.Logger) *RaftEngine {
	if logger == nil {
		logger = zap.NewNop()
	}
	return &RaftEngine{
		raft:             raft,
		fsm:              fsm,
		watchOwner:       &watchOwner{},
		logger:           logger.Named("kv-raft"),
		router:           router,
		localNode:        localNode,
		forwardWait:      forwardWaitTimeout,
		deadlines:        make(map[kvapi.LeaseID]time.Time),
		pending:          make(map[uint64]chan applyResult),
		pendingReads:     make(map[uint64]chan readResult),
		pendingAuthority: make(map[uint64]authorityWaiter),
		authoritySem:     make(chan struct{}, maxAuthorityConcurrent),
		forwardSem:       make(chan struct{}, maxForwardConcurrent),
	}
}

// SetFallbackPeers configures a gossip-derived list of candidate Raft member
// peers used when this node's local Raft instance has no known leader yet
// (for example, while rejoining after eviction, waiting for AddVoter, or
// running outside the bounded Raft member set). Candidate peers re-forward to
// the current leader over the relay.
func (e *RaftEngine) SetFallbackPeers(fn func() []raftapi.ServerID) {
	e.fallbackPeers = fn
}

// lifecycleCtx returns the engine's active run context, or nil before Start.
func (e *RaftEngine) lifecycleCtx() context.Context {
	e.forwardMu.Lock()
	ctx := e.ctx
	e.forwardMu.Unlock()
	return ctx
}

// lifecycleDone returns the cancellation channel of the active run context, or
// nil when Start has not been called. A nil channel blocks forever in select
// without panicking, leaving operation deadlines in control.
func (e *RaftEngine) lifecycleDone() <-chan struct{} {
	if ctx := e.lifecycleCtx(); ctx != nil {
		return ctx.Done()
	}
	return nil
}

// Start launches the leader-side lease expiry sweeper.
func (e *RaftEngine) Start(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	e.forwardMu.Lock()
	if e.forwardStop {
		e.forwardMu.Unlock()
		return kvapi.ErrKVClosed
	}
	runCtx, cancel := context.WithCancel(ctx)
	e.ctx = runCtx
	e.cancel = cancel
	e.wg.Add(2)
	e.forwardMu.Unlock()

	go func() {
		defer e.wg.Done()
		<-runCtx.Done()
		e.fsm.watch.stopOwner(e.watchOwner)
	}()
	go e.leaseSweeper(runCtx)
	return nil
}

// Stop halts the sweeper.
func (e *RaftEngine) Stop() error {
	e.fsm.watch.stopOwner(e.watchOwner)
	e.forwardMu.Lock()
	e.forwardStop = true
	cancel := e.cancel
	e.forwardMu.Unlock()
	e.authorityMu.Lock()
	e.authorityStop = true
	e.authorityMu.Unlock()
	if cancel != nil {
		cancel()
	}
	e.wg.Wait()
	return nil
}

// acquireAuthority admits both local and forwarded reads through one bounded
// budget. The wait is caller-cancellable. A canceled non-cancelable raft call
// retains its permit until the underlying future resolves; Stop cancels the
// logical operation and returns without waiting for that future.
type authorityPermit struct {
	e           *RaftEngine
	completed   atomic.Bool
	transferred atomic.Bool
}

func (p *authorityPermit) release() {
	if p == nil || p.transferred.Load() {
		return
	}
	if p.completed.CompareAndSwap(false, true) {
		<-p.e.authoritySem
	}
}

func (p *authorityPermit) transfer() {
	if p != nil {
		p.transferred.Store(true)
	}
}

func (p *authorityPermit) complete() {
	if p == nil {
		return
	}
	if p.completed.CompareAndSwap(false, true) {
		<-p.e.authoritySem
	}
}

func (e *RaftEngine) acquireAuthority(ctx context.Context) (*authorityPermit, error) {
	e.authorityMu.Lock()
	if e.authorityStop {
		e.authorityMu.Unlock()
		return nil, kvapi.ErrKVClosed
	}
	e.authorityMu.Unlock()
	select {
	case e.authoritySem <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	e.authorityMu.Lock()
	if e.authorityStop {
		e.authorityMu.Unlock()
		<-e.authoritySem
		return nil, kvapi.ErrKVClosed
	}
	e.authorityMu.Unlock()
	return &authorityPermit{e: e}, nil
}

// tryAcquireAuthority admits an inbound request without allowing unbounded
// request goroutines to accumulate behind a stalled barrier.
func (e *RaftEngine) tryAcquireAuthority() *authorityPermit {
	e.authorityMu.Lock()
	defer e.authorityMu.Unlock()
	if e.authorityStop {
		return nil
	}
	select {
	case e.authoritySem <- struct{}{}:
		return &authorityPermit{e: e}
	default:
		return nil
	}
}

// propose submits a command through raft. On the leader it applies directly; on
// a follower it forwards to the leader over the relay (when a router is wired).
func (e *RaftEngine) propose(c command) (applyResult, error) {
	return e.proposeRaw(encodeCommand(c))
}

// proposeRaw submits an already-encoded kv command (single command or txn)
// through raft, forwarding to the leader on a follower.
func (e *RaftEngine) proposeRaw(cmd []byte) (applyResult, error) {
	data := append([]byte{multiplex.KVDomain}, cmd...)
	resp, err := e.raft.Apply(data, raftApplyTimeout)
	if errors.Is(err, raftapi.ErrNotLeader) && e.router != nil {
		res, ferr := e.forwardToLeader(data)
		if ferr != nil {
			return applyResult{}, ferr
		}
		return res, res.Err
	}
	if err != nil {
		return applyResult{}, err
	}
	res, ok := resp.Response.(applyResult)
	if !ok {
		return applyResult{}, fmt.Errorf("kv: unexpected apply response %T", resp.Response)
	}
	return res, res.Err
}

// --- kvapi.Engine reads (local) ---

func (e *RaftEngine) Get(key string) (kvapi.Entry, error) {
	ent, ok := e.fsm.get(key)
	if !ok {
		return kvapi.Entry{}, kvapi.ErrKeyNotFound
	}
	return ent, nil
}

func (e *RaftEngine) Scan(prefix string, fn func(kvapi.Entry) bool) error {
	e.fsm.scan(prefix, fn)
	return nil
}

// BarrierLeader blocks until the local FSM has applied every committed command,
// so a subsequent local read is linearizable. It is a no-op off the leader
// (hashicorp raft Barrier is a leader operation).
func (e *RaftEngine) BarrierLeader() error {
	if !e.raft.IsLeader() {
		return nil
	}
	return e.raft.Barrier(raftApplyTimeout)
}

// GetLinearizable issues a raft barrier so the local FSM has applied every
// committed command, then reads the key locally.
func (e *RaftEngine) GetLinearizable(key string) (kvapi.Entry, error) {
	if err := e.raft.Barrier(raftApplyTimeout); err != nil {
		return kvapi.Entry{}, err
	}
	return e.Get(key)
}

// ScanAtIndex barriers on the leader, then reads entries and their applied KV
// index from one immutable snapshot. Other Raft domains may have newer indexes.
func (e *RaftEngine) ScanAtIndex(prefix string, fn func(kvapi.Entry) bool) (uint64, error) {
	if err := e.raft.Barrier(raftApplyTimeout); err != nil {
		return 0, err
	}
	snap := e.fsm.snap.Load()
	snap.scan(prefix, fn)
	return snap.index, nil
}

func (e *RaftEngine) Watch(ctx context.Context, prefix string) (kvapi.Watcher, error) {
	return e.fsm.watch.watch(ctx, prefix, e.watchOwner)
}

// --- kvapi.Engine writes (proposed) ---

func (e *RaftEngine) Set(key string, value []byte) (kvapi.Version, error) {
	res, err := e.propose(command{Op: opSet, Key: key, Value: value})
	return res.Version, err
}

func (e *RaftEngine) Delete(key string) error {
	_, err := e.propose(command{Op: opDelete, Key: key})
	return err
}

func (e *RaftEngine) SetIfAbsent(key string, value []byte) (kvapi.Version, bool, error) {
	res, err := e.propose(command{Op: opSetIfAbsent, Key: key, Value: value})
	return res.Version, res.OK, err
}

func (e *RaftEngine) CompareAndDelete(key string, expect kvapi.Version) (bool, error) {
	res, err := e.propose(command{Op: opCompareAndDelete, Key: key, Expect: expect})
	return res.OK, err
}

func (e *RaftEngine) Txn(ops []kvapi.TxnOp) (bool, error) {
	res, err := e.proposeRaw(encodeTxn(ops))
	return res.OK, err
}

func (e *RaftEngine) CompareAndSwap(key string, expect kvapi.Version, value []byte) (kvapi.Version, bool, error) {
	res, err := e.propose(command{Op: opCAS, Key: key, Value: value, Expect: expect})
	return res.Version, res.OK, err
}

func (e *RaftEngine) SetWithLease(key string, value []byte, lease kvapi.LeaseID) (kvapi.Version, error) {
	res, err := e.propose(command{Op: opSetWithLease, Key: key, Value: value, LeaseID: lease})
	return res.Version, err
}

func (e *RaftEngine) SetIfAbsentWithLease(key string, value []byte, lease kvapi.LeaseID) (kvapi.Version, bool, error) {
	res, err := e.propose(command{Op: opSetIfAbsentWithLease, Key: key, Value: value, LeaseID: lease})
	return res.Version, res.OK, err
}

// --- leases ---

func (e *RaftEngine) GrantLease(_ context.Context, ttl time.Duration) (kvapi.Lease, error) {
	seq := e.leaseSeq.Add(1)
	id := kvapi.LeaseID(fmt.Sprintf("%s-lease-%d", e.localNode, seq))
	expiresAt := time.Now().Add(ttl)
	if _, err := e.propose(command{Op: opLeaseGrant, LeaseID: id, TTLms: ttl.Milliseconds(), ExpiresAtMs: expiresAt.UnixMilli()}); err != nil {
		return nil, err
	}
	e.trackLease(id, expiresAt)

	h := newLease(id, ttl)
	h.keepAlive = func(_ context.Context) error {
		renewed := time.Now().Add(ttl)
		if _, err := e.propose(command{Op: opLeaseRenew, LeaseID: id, TTLms: ttl.Milliseconds(), ExpiresAtMs: renewed.UnixMilli()}); err != nil {
			return err
		}
		e.trackLease(id, renewed)
		return nil
	}
	h.revoke = func(_ context.Context) error {
		_, err := e.propose(command{Op: opLeaseRevoke, LeaseID: id})
		e.forgetLease(id)
		return err
	}
	return h, nil
}

func (e *RaftEngine) trackLease(id kvapi.LeaseID, deadline time.Time) {
	e.schedMu.Lock()
	e.deadlines[id] = deadline
	e.schedMu.Unlock()
}

func (e *RaftEngine) forgetLease(id kvapi.LeaseID) {
	e.schedMu.Lock()
	delete(e.deadlines, id)
	e.schedMu.Unlock()
}

// leaseSweeper proposes a revoke for each expired lease while this node is the
// leader. On gaining leadership it re-arms deadlines from the replicated absolute
// deadline of each lease, so a lease honors its original expiry across any number
// of leadership changes instead of having its clock reset. Followers never expire
// leases.
func (e *RaftEngine) leaseSweeper(ctx context.Context) {
	defer e.wg.Done()
	ticker := time.NewTicker(leaseSweepInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if !e.raft.IsLeader() {
				continue
			}
			// Re-arm every tick so the leader picks up leases granted anywhere
			// in the cluster (e.g. a TTL'd write issued on a follower, applied
			// via forwarding), not only on a leadership change. rearmFromState
			// only adds leases not already scheduled, so this is idempotent.
			e.rearmFromState()
			e.sweepExpired()
		}
	}
}

func (e *RaftEngine) rearmFromState() {
	leases := e.fsm.leaseSnapshot()
	e.schedMu.Lock()
	for id, expiresAtMs := range leases {
		if _, ok := e.deadlines[id]; !ok {
			e.deadlines[id] = time.UnixMilli(expiresAtMs)
		}
	}
	e.schedMu.Unlock()
}

func (e *RaftEngine) sweepExpired() {
	now := time.Now()
	var expired []kvapi.LeaseID
	e.schedMu.Lock()
	for id, dl := range e.deadlines {
		if !dl.After(now) {
			expired = append(expired, id)
		}
	}
	e.schedMu.Unlock()

	for _, id := range expired {
		if _, err := e.propose(command{Op: opLeaseRevoke, LeaseID: id}); err != nil {
			e.logger.Debug("lease revoke failed", zap.String("lease", string(id)), zap.Error(err))
			continue
		}
		e.forgetLease(id)
	}
}

var (
	_ kvapi.Engine       = (*RaftEngine)(nil)
	_ LinearizableEngine = (*RaftEngine)(nil)
)
