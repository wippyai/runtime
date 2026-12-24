// SPDX-License-Identifier: MPL-2.0

// Package kvbacked implements the cluster-wide name registry on top of the
// shared kv engine (under the reserved _sys:registry namespace) instead of a
// dedicated raft FSM. It satisfies both the globalapi.Registry (write) and
// topology.GlobalRegistry (composed lookup) facades so it is a drop-in for the
// FSM-backed global.Service. Consistent-scope ownership uses linearizable kv
// txns; Strong-scope orchestration is layered on the same keyspace.
package kvbacked

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hashicorp/go-msgpack/v2/codec"
	"github.com/wippyai/runtime/api/pid"
	kvapi "github.com/wippyai/runtime/api/store/kv"
	"github.com/wippyai/runtime/api/topology"
	globalapi "github.com/wippyai/runtime/api/topology/namereg/global"
	"github.com/wippyai/runtime/system/topology/namereg/global"
	"go.uber.org/zap"
)

// Reserved keyspace under the shared kv for the name registry.
const (
	registryPrefix = "_sys:registry:"
	activePrefix   = registryPrefix + "active:"
	pidxPrefix     = registryPrefix + "pidx:"
	nidxPrefix     = registryPrefix + "nidx:"
)

// maxResolveRetries bounds the conflict-resolution CAS loop when an override
// ResolveFunc awards a contested name to the incoming claimant. Exhaustion under
// sustained contention returns a retryable error rather than a hard failure.
const maxResolveRetries = 32

// maxUncertainRegisterRetries bounds retries when a Consistent register
// receives an ambiguous transport/leadership error and leader verification
// proves the write did not commit.
const maxUncertainRegisterRetries = 3

// reapRetryDeadline bounds background retries when a local process exits during
// a transient Raft leader election and its initial reap Txn fails.
const reapRetryDeadline = 15 * time.Second

func activeKey(name string) string { return activePrefix + name }

// pidIndexBase is the scan prefix for every name owned by p.
func pidIndexBase(p pid.PID) string { return pidxPrefix + p.String() + ":" }

// nodeIndexBase is the scan prefix for every name owned by a pid on node.
func nodeIndexBase(node pid.NodeID) string { return nidxPrefix + node + ":" }

func pidIndexKey(p pid.PID, name string) string { return pidIndexBase(p) + name }
func nodeIndexKey(p pid.PID, name string) string {
	return nodeIndexBase(p.Node) + p.String() + ":" + name
}

// activeValue is the stored payload of an active name binding.
type activeValue struct {
	PID  string `codec:"p"`
	Name string `codec:"n"`
	// AttemptID identifies the Strong registration that produced this active
	// record. It is separate from Entry.Epoch, which is the active Raft fence.
	AttemptID     string       `codec:"a,omitempty"`
	RequiredNodes []pid.NodeID `codec:"r,omitempty"`
	Incarnation   uint64       `codec:"i,omitempty"`
	Strong        bool         `codec:"s,omitempty"`
}

// indexValue is the payload of a reverse-index key: it carries the canonical
// (pid, name) so scans never parse identity back out of the physical key.
type indexValue struct {
	PID         string `codec:"p"`
	Name        string `codec:"n"`
	Incarnation uint64 `codec:"i,omitempty"`
}

func encode(v any) ([]byte, error) {
	var buf []byte
	if err := codec.NewEncoderBytes(&buf, &codec.MsgpackHandle{}).Encode(v); err != nil {
		return nil, err
	}
	return buf, nil
}

func decodeInto(data []byte, v any) error {
	return codec.NewDecoderBytes(data, &codec.MsgpackHandle{}).Decode(v)
}

func decodeActive(data []byte) (activeValue, error) {
	var v activeValue
	err := decodeInto(data, &v)
	if err == nil && v.Strong && v.AttemptID == "" {
		err = fmt.Errorf("missing Strong attempt identity")
	}
	return v, err
}

func decodeIndex(data []byte) (indexValue, error) {
	var v indexValue
	err := codec.NewDecoderBytes(data, &codec.MsgpackHandle{}).Decode(&v)
	return v, err
}

// leaderReadEngine is the optional forwarded-leader-read surface of the raft
// engine, giving read-your-writes on a follower after a forwarded write.
type leaderReadEngine interface {
	GetViaLeader(key string) (kvapi.Entry, error)
}

// barrierEngine is the optional leader-barrier surface: blocks until the local
// FSM has applied all committed commands so a subsequent local read is
// linearizable. Used before the Strong promote/expire decision.
type barrierEngine interface {
	BarrierLeader() error
}

// Service is the kv-backed name registry.
type Service struct {
	reconciler atomic.Pointer[reconcilerLifecycle]
	engine     kvapi.Engine
	// Both capabilities observe the same immutable local KV publication as
	// the naming watch; individual Get calls cannot replace them.
	localRead   kvapi.LocalSnapshotReader
	localScan   kvapi.LocalSnapshotScanner
	leaderRead  leaderReadEngine
	topo        topology.Topology
	leaderFn    func() bool
	nonMember   func() bool
	strong      *strongState
	dissem      *global.Dissem
	logger      *zap.Logger
	barrier     func() error
	resolve     globalapi.ResolveFunc
	localOwned  map[string]map[string]struct{}
	self        pid.PID
	monitored   sync.Map
	selfNode    pid.NodeID
	incarnation atomic.Uint64
	// Serializes owner replacement with terminal failure so an old observation
	// cannot close readiness belonging to a later startup attempt.
	reconcilerMu sync.Mutex
	ownedMu      sync.Mutex
	ready        atomic.Bool
}

func (s *Service) trackOwned(p pid.PID, name string) {
	if p.Node != "" && p.Node != s.selfNode {
		return
	}
	key := p.String()
	s.ownedMu.Lock()
	if s.localOwned == nil {
		s.localOwned = make(map[string]map[string]struct{})
	}
	names := s.localOwned[key]
	if names == nil {
		names = make(map[string]struct{})
		s.localOwned[key] = names
	}
	names[name] = struct{}{}
	s.ownedMu.Unlock()
}

func (s *Service) untrackOwned(p pid.PID, name string) {
	key := p.String()
	s.ownedMu.Lock()
	if names := s.localOwned[key]; names != nil {
		delete(names, name)
		if len(names) == 0 {
			delete(s.localOwned, key)
		}
	}
	s.ownedMu.Unlock()
}

func (s *Service) takeOwned(p pid.PID) []string {
	key := p.String()
	s.ownedMu.Lock()
	names := s.localOwned[key]
	delete(s.localOwned, key)
	s.ownedMu.Unlock()
	if len(names) == 0 {
		return nil
	}
	out := make([]string, 0, len(names))
	for name := range names {
		out = append(out, name)
	}
	return out
}

func (s *Service) hasOwned(p pid.PID) bool {
	key := p.String()
	s.ownedMu.Lock()
	ok := len(s.localOwned[key]) > 0
	s.ownedMu.Unlock()
	return ok
}

// SetIncarnation records the local node's current process incarnation so
// bindings created by this node carry incarnation provenance and stale
// bindings from prior incarnations can be superseded race-free on restart.
func (s *Service) SetIncarnation(incarnation uint64) {
	s.incarnation.Store(incarnation)
}

func (s *Service) incarnationFor(p pid.PID) uint64 {
	if p.Node != "" && p.Node != s.selfNode {
		return 0
	}
	return s.incarnation.Load()
}

// ConfigureDissem attaches the active-binding dissemination plane so non-member
// nodes (no raft FSM) resolve names from the gossiped cache. The Dissem must be
// registered as the membership UserDelegate by the caller.
func (s *Service) ConfigureDissem(d *global.Dissem) { s.dissem = d }

// SetLeaderFunc sets the leadership predicate used by the dissem translator
// (leader broadcasts, followers apply locally).
func (s *Service) SetLeaderFunc(fn func() bool) {
	if fn != nil {
		s.leaderFn = fn
	}
}

// SetNonMember marks this node as a registry non-member (role=client, no raft
// FSM). When set and true, a Lookup that misses both the local replica and the
// dissem cache forward-resolves through the leader, so a freshly-joined client
// resolves names before gossip converges. Members leave it unset (a local miss
// is authoritative — no forward).
func (s *Service) SetNonMember(fn func() bool) { s.nonMember = fn }

// get reads a key through the leader when the backend supports it, so a write
// path observes its own and prior committed writes even on a follower.
func (s *Service) get(key string) (kvapi.Entry, error) {
	if s.leaderRead != nil {
		return s.leaderRead.GetViaLeader(key)
	}
	return s.engine.Get(key)
}

// NewService builds the registry over engine. The engine must be linearizable
// for Strong-scope correctness (the raft backend); Consistent-scope works on
// any kvapi.Engine. resolve may be nil (defaults to first-write-wins).
func NewService(engine kvapi.Engine, selfNode pid.NodeID, resolve globalapi.ResolveFunc, logger *zap.Logger) *Service {
	if logger == nil {
		logger = zap.NewNop()
	}
	if resolve == nil {
		resolve = globalapi.DefaultResolve
	}
	s := &Service{
		engine:   engine,
		selfNode: selfNode,
		resolve:  resolve,
		logger:   logger.Named("kvreg"),
		leaderFn: func() bool { return true },
		self:     pid.PID{Node: selfNode, Host: RegistryHostID},
	}
	if lr, ok := engine.(leaderReadEngine); ok {
		s.leaderRead = lr
	}
	s.localRead, _ = engine.(kvapi.LocalSnapshotReader)
	s.localScan, _ = engine.(kvapi.LocalSnapshotScanner)
	if be, ok := engine.(barrierEngine); ok {
		s.barrier = be.BarrierLeader
	}
	return s
}

// Register registers name at Consistent scope.
func (s *Service) Register(ctx context.Context, name string, p pid.PID) (pid.PID, error) {
	out, err := s.RegisterScope(ctx, name, p, globalapi.Consistent)
	if err != nil {
		return out.ExistingPID, err
	}
	return out.PID, nil
}

// RegisterScope dispatches by scope. Local/Eventual are caller errors here.
func (s *Service) RegisterScope(ctx context.Context, name string, p pid.PID, mode globalapi.RegistrationMode) (globalapi.RegisterOutcome, error) {
	switch mode {
	case globalapi.Consistent:
		return s.registerConsistent(ctx, name, p)
	case globalapi.Strong:
		return s.registerStrong(ctx, name, p)
	default:
		return globalapi.RegisterOutcome{}, globalapi.ErrNotAvailable
	}
}

// checkConsistentConflict performs a read-only fast path before proposing a Raft
// write when the local replica already shows another owner. Confirming against
// the leader avoids appending failed CondAbsent Txn entries to the Raft log
// when standby processes contend on an already-owned singleton name.
func (s *Service) checkConsistentConflict(name string, incoming pid.PID) (globalapi.RegisterOutcome, bool, error) {
	localEnt, err := s.engine.Get(activeKey(name))
	if err != nil {
		return globalapi.RegisterOutcome{}, false, nil
	}
	localAV, derr := decodeActive(localEnt.Value)
	if derr != nil || localAV.PID == incoming.String() {
		return globalapi.RegisterOutcome{}, false, nil
	}
	e := localEnt
	if s.leaderRead != nil {
		le, lerr := s.leaderRead.GetViaLeader(activeKey(name))
		if lerr != nil {
			return globalapi.RegisterOutcome{}, false, nil
		}
		e = le
	}
	av, derr := decodeActive(e.Value)
	if derr != nil {
		return globalapi.RegisterOutcome{}, false, nil
	}
	existing, perr := pid.ParsePID(av.PID)
	if perr != nil {
		return globalapi.RegisterOutcome{}, false, nil
	}
	if existing.String() == incoming.String() {
		s.trackOwned(incoming, name)
		s.monitor(incoming)
		return globalapi.RegisterOutcome{PID: incoming, Epoch: e.Epoch, State: globalapi.RegisterStateActive}, true, nil
	}
	if av.Strong {
		return globalapi.RegisterOutcome{ExistingPID: existing}, true, globalapi.ErrNameAlreadyRegistered
	}
	winner := s.resolve(name, existing, incoming)
	if winner.String() == existing.String() {
		return globalapi.RegisterOutcome{PID: existing, ExistingPID: existing}, true, globalapi.ErrNameAlreadyRegistered
	}
	return globalapi.RegisterOutcome{}, false, nil
}

func (s *Service) registerConsistent(ctx context.Context, name string, p pid.PID) (globalapi.RegisterOutcome, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if out, handled, err := s.checkConsistentConflict(name, p); handled {
		return out, err
	}
	inc := s.incarnationFor(p)
	val, err := encode(activeValue{PID: p.String(), Name: name, Incarnation: inc})
	if err != nil {
		return globalapi.RegisterOutcome{}, err
	}
	idx, err := encode(indexValue{PID: p.String(), Name: name, Incarnation: inc})
	if err != nil {
		return globalapi.RegisterOutcome{}, err
	}

	for attempt := 0; attempt < maxUncertainRegisterRetries; attempt++ {
		if err := ctx.Err(); err != nil {
			return globalapi.RegisterOutcome{}, err
		}
		// Track and monitor local ownership BEFORE proposing the Raft Txn so
		// an uncertain write (e.g. forwarded write timing out after commit
		// during leader failover) is always reaped if p exits.
		s.trackOwned(p, name)
		s.monitor(p)

		committed, err := s.engine.Txn([]kvapi.TxnOp{
			// A STRONG reservation in flight for this name blocks a CONSISTENT bind
			// Strong and Consistent share the global owner record: a pending Strong
			// attempt owns this global name until it promotes or expires.
			{Kind: kvapi.TxnCheck, Cond: kvapi.CondAbsent, Key: pendingKey(name)},
			{Kind: kvapi.TxnPut, Cond: kvapi.CondAbsent, Key: activeKey(name), Value: val},
			{Kind: kvapi.TxnPut, Cond: kvapi.CondAny, Key: pidIndexKey(p, name), Value: idx},
			{Kind: kvapi.TxnPut, Cond: kvapi.CondAny, Key: nodeIndexKey(p, name), Value: idx},
		})
		if err != nil {
			if errors.Is(err, kvapi.ErrKVClosed) || ctx.Err() != nil {
				return globalapi.RegisterOutcome{}, err
			}
			// Reconcile the uncertain outcome against the leader. Because the
			// Txn guards CondAbsent on both pending and active keys, a write
			// that committed returns Active (never crashing the caller or
			// leaking an owner), a conflict enters resolveConflict, and a
			// provably uncommitted write can safely retry on the new leader.
			e, gerr := s.get(activeKey(name))
			if gerr == nil {
				av, derr := decodeActive(e.Value)
				if derr == nil && av.PID == p.String() && (inc == 0 || av.Incarnation == inc) {
					return globalapi.RegisterOutcome{PID: p, Epoch: e.Epoch, State: globalapi.RegisterStateActive}, nil
				}
				s.untrackOwned(p, name)
				return s.resolveConflict(ctx, name, p)
			}
			if errors.Is(gerr, kvapi.ErrKeyNotFound) {
				if pe, perr := s.get(pendingKey(name)); perr == nil {
					s.untrackOwned(p, name)
					existing := pid.PID{}
					if ph, derr := decodePending(pe.Value); derr == nil {
						existing, _ = pid.ParsePID(ph.PID)
					}
					return globalapi.RegisterOutcome{ExistingPID: existing}, globalapi.ErrPendingConflict
				}
				if attempt+1 < maxUncertainRegisterRetries {
					timer := time.NewTimer(50 * time.Millisecond)
					select {
					case <-ctx.Done():
						timer.Stop()
						return globalapi.RegisterOutcome{}, ctx.Err()
					case <-timer.C:
					}
					continue
				}
				s.untrackOwned(p, name)
				return globalapi.RegisterOutcome{}, err
			}
			// Leader read also failed; keep p tracked and monitored so exit
			// reaping cleans up if the uncertain Txn did commit.
			return globalapi.RegisterOutcome{}, err
		}
		if committed {
			return s.committedOutcome(name, p), nil
		}
		return s.resolveConflict(ctx, name, p)
	}
	return globalapi.RegisterOutcome{}, globalapi.ErrNotReady
}

// committedOutcome reads the committed epoch for a newly registered binding.
// Because the Txn already succeeded, a transient post-commit read failure must
// never fail the registration and orphan the committed binding.
func (s *Service) committedOutcome(name string, p pid.PID) globalapi.RegisterOutcome {
	for i := 0; i < 3; i++ {
		if e, err := s.get(activeKey(name)); err == nil {
			return globalapi.RegisterOutcome{PID: p, Epoch: e.Epoch, State: globalapi.RegisterStateActive}
		}
	}
	if e, err := s.engine.Get(activeKey(name)); err == nil {
		return globalapi.RegisterOutcome{PID: p, Epoch: e.Epoch, State: globalapi.RegisterStateActive}
	}
	return globalapi.RegisterOutcome{PID: p, State: globalapi.RegisterStateActive}
}

// resolveConflict handles a contested Consistent register: dedupe on identical
// PID, otherwise consult ResolveFunc and CAS-swap if the incoming claimant wins.
func (s *Service) resolveConflict(ctx context.Context, name string, incoming pid.PID) (globalapi.RegisterOutcome, error) {
	for attempt := 0; attempt < maxResolveRetries; attempt++ {
		e, err := s.get(activeKey(name))
		if errors.Is(err, kvapi.ErrKeyNotFound) {
			// Active absent but the register was rejected: a STRONG reservation is
			// pending for this name. Report it rather than re-registering forever.
			if pe, perr := s.get(pendingKey(name)); perr == nil {
				s.untrackOwned(incoming, name)
				existing := pid.PID{}
				if ph, derr := decodePending(pe.Value); derr == nil {
					existing, _ = pid.ParsePID(ph.PID)
				}
				return globalapi.RegisterOutcome{ExistingPID: existing}, globalapi.ErrPendingConflict
			}
			return s.registerConsistent(ctx, name, incoming)
		}
		if err != nil {
			return globalapi.RegisterOutcome{}, err
		}
		av, derr := decodeActive(e.Value)
		if derr != nil {
			return globalapi.RegisterOutcome{}, derr
		}
		existing, perr := pid.ParsePID(av.PID)
		if perr != nil {
			return globalapi.RegisterOutcome{}, perr
		}
		if existing.String() == incoming.String() {
			s.trackOwned(incoming, name)
			s.monitor(incoming)
			return globalapi.RegisterOutcome{PID: incoming, Epoch: e.Epoch, State: globalapi.RegisterStateActive}, nil
		}
		if av.Strong {
			s.untrackOwned(incoming, name)
			// Precedence: a CONSISTENT register can never displace a STRONG owner,
			// regardless of what a custom ResolveFunc returns.
			return globalapi.RegisterOutcome{ExistingPID: existing}, globalapi.ErrNameAlreadyRegistered
		}
		winner := s.resolve(name, existing, incoming)
		if winner.String() == existing.String() {
			s.untrackOwned(incoming, name)
			return globalapi.RegisterOutcome{PID: existing, ExistingPID: existing}, globalapi.ErrNameAlreadyRegistered
		}
		s.trackOwned(incoming, name)
		s.monitor(incoming)
		swapped, serr := s.swapOwner(name, e.Version, existing, incoming)
		if serr != nil {
			if !errors.Is(serr, kvapi.ErrKVClosed) {
				if ne, gerr := s.get(activeKey(name)); gerr == nil {
					if nav, nderr := decodeActive(ne.Value); nderr == nil && nav.PID == incoming.String() {
						s.untrackOwned(existing, name)
						return globalapi.RegisterOutcome{PID: incoming, Epoch: ne.Epoch, State: globalapi.RegisterStateActive}, nil
					}
				}
			}
			return globalapi.RegisterOutcome{}, serr
		}
		if swapped {
			s.untrackOwned(existing, name)
			return s.committedOutcome(name, incoming), nil
		}
	}
	s.untrackOwned(incoming, name)
	return globalapi.RegisterOutcome{}, globalapi.ErrNotReady
}

func (s *Service) swapOwner(name string, expectVer kvapi.Version, old, incoming pid.PID) (bool, error) {
	inc := s.incarnationFor(incoming)
	val, err := encode(activeValue{PID: incoming.String(), Name: name, Incarnation: inc})
	if err != nil {
		return false, err
	}
	idx, err := encode(indexValue{PID: incoming.String(), Name: name, Incarnation: inc})
	if err != nil {
		return false, err
	}
	return s.engine.Txn([]kvapi.TxnOp{
		{Kind: kvapi.TxnCheck, Cond: kvapi.CondVersion, Key: activeKey(name), Expect: expectVer},
		{Kind: kvapi.TxnPut, Cond: kvapi.CondAny, Key: activeKey(name), Value: val},
		{Kind: kvapi.TxnDelete, Cond: kvapi.CondAny, Key: pidIndexKey(old, name)},
		{Kind: kvapi.TxnDelete, Cond: kvapi.CondAny, Key: nodeIndexKey(old, name)},
		{Kind: kvapi.TxnPut, Cond: kvapi.CondAny, Key: pidIndexKey(incoming, name), Value: idx},
		{Kind: kvapi.TxnPut, Cond: kvapi.CondAny, Key: nodeIndexKey(incoming, name), Value: idx},
	})
}

// Unregister removes the Consistent-scope registration for a name.
func (s *Service) Unregister(ctx context.Context, name string) (bool, error) {
	return s.UnregisterScope(ctx, name, globalapi.Consistent)
}

// UnregisterScope removes the registration for the given scope.
func (s *Service) UnregisterScope(ctx context.Context, name string, mode globalapi.RegistrationMode) (bool, error) {
	if mode == globalapi.Strong {
		return s.unregisterStrong(ctx, name)
	}
	e, err := s.get(activeKey(name))
	if errors.Is(err, kvapi.ErrKeyNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	av, derr := decodeActive(e.Value)
	if derr != nil {
		return false, derr
	}
	owner, perr := pid.ParsePID(av.PID)
	if perr != nil {
		return false, perr
	}
	committed, err := s.engine.Txn([]kvapi.TxnOp{
		{Kind: kvapi.TxnCheck, Cond: kvapi.CondVersion, Key: activeKey(name), Expect: e.Version},
		{Kind: kvapi.TxnDelete, Cond: kvapi.CondAny, Key: activeKey(name)},
		{Kind: kvapi.TxnDelete, Cond: kvapi.CondAny, Key: pidIndexKey(owner, name)},
		{Kind: kvapi.TxnDelete, Cond: kvapi.CondAny, Key: nodeIndexKey(owner, name)},
	})
	if err != nil {
		return false, err
	}
	if committed {
		s.untrackOwned(owner, name)
	}
	return committed, nil
}

// UnregisterIfOwner removes name only if owner currently holds it, verifying
// ownership through the leader (when replicated) and applying a version-checked
// delete. Unlike Lookup followed by UnregisterScope, this is immune to stale
// follower replicas and closes the check-then-delete race.
func (s *Service) UnregisterIfOwner(_ context.Context, name string, owner pid.PID, mode globalapi.RegistrationMode) (bool, error) {
	if mode == globalapi.Strong {
		if s.strong == nil {
			return false, nil
		}
		removed, err := s.strong.unreserveIfOwner(name, owner)
		if err == nil && removed {
			s.untrackOwned(owner, name)
		}
		return removed, err
	}
	return s.unregisterConsistentIfOwner(name, owner)
}

func (s *Service) unregisterConsistentIfOwner(name string, owner pid.PID) (bool, error) {
	e, err := s.get(activeKey(name))
	if errors.Is(err, kvapi.ErrKeyNotFound) {
		s.untrackOwned(owner, name)
		return false, nil
	}
	if err != nil {
		return false, err
	}
	av, derr := decodeActive(e.Value)
	if derr != nil {
		return false, derr
	}
	current, perr := pid.ParsePID(av.PID)
	if perr != nil {
		return false, perr
	}
	if current.String() != owner.String() {
		s.untrackOwned(owner, name)
		return false, nil
	}
	committed, err := s.engine.Txn([]kvapi.TxnOp{
		{Kind: kvapi.TxnCheck, Cond: kvapi.CondVersion, Key: activeKey(name), Expect: e.Version},
		{Kind: kvapi.TxnDelete, Cond: kvapi.CondAny, Key: activeKey(name)},
		{Kind: kvapi.TxnDelete, Cond: kvapi.CondAny, Key: pidIndexKey(owner, name)},
		{Kind: kvapi.TxnDelete, Cond: kvapi.CondAny, Key: nodeIndexKey(owner, name)},
	})
	if err != nil {
		return false, err
	}
	if committed {
		s.untrackOwned(owner, name)
	}
	return committed, nil
}

// Lookup reads a name from the local kv replica (stale-tolerant).
func (s *Service) Lookup(_ context.Context, name string, opts ...globalapi.LookupOption) (globalapi.LookupResult, error) {
	var o globalapi.LookupOptions
	for _, opt := range opts {
		opt(&o)
	}
	if o.ByPID != nil {
		names := s.namesForPID(*o.ByPID)
		return globalapi.LookupResult{PID: *o.ByPID, NamesForPID: names, Found: len(names) > 0}, nil
	}
	e, err := s.engine.Get(activeKey(name))
	if errors.Is(err, kvapi.ErrKeyNotFound) {
		if s.dissem != nil {
			if p, ok := s.dissem.Lookup(name); ok {
				return globalapi.LookupResult{PID: p, Found: true}, nil
			}
		}
		// Non-member cold-miss: forward-resolve through the leader so a client
		// that joined before gossip converged still resolves an active name.
		if s.nonMember != nil && s.nonMember() {
			if s.leaderRead == nil {
				return globalapi.LookupResult{}, globalapi.ErrNotAvailable
			}
			fe, ferr := s.leaderRead.GetViaLeader(activeKey(name))
			if errors.Is(ferr, kvapi.ErrKeyNotFound) {
				return globalapi.LookupResult{Found: false}, nil
			}
			if ferr != nil {
				return globalapi.LookupResult{}, fmt.Errorf("resolve non-member name %q: %w", name, ferr)
			}
			av, derr := decodeActive(fe.Value)
			if derr != nil {
				return globalapi.LookupResult{}, derr
			}
			p, perr := pid.ParsePID(av.PID)
			if perr != nil {
				return globalapi.LookupResult{}, perr
			}
			return globalapi.LookupResult{PID: p, Found: true}, nil
		}
		return globalapi.LookupResult{Found: false}, nil
	}
	if err != nil {
		return globalapi.LookupResult{}, err
	}
	av, derr := decodeActive(e.Value)
	if derr != nil {
		return globalapi.LookupResult{}, derr
	}
	p, perr := pid.ParsePID(av.PID)
	if perr != nil {
		return globalapi.LookupResult{}, perr
	}
	return globalapi.LookupResult{PID: p, Found: true}, nil
}

func (s *Service) namesForPID(p pid.PID) []string {
	var names []string
	_ = s.engine.Scan(pidIndexBase(p), func(e kvapi.Entry) bool {
		if iv, err := decodeIndex(e.Value); err == nil {
			names = append(names, iv.Name)
		}
		return true
	})
	return names
}

// Remove removes all names registered to p. In addition to scanning the local
// reverse index, it drains locally tracked bindings for p so a short-lived
// process exiting on a Raft follower before its local FSM applies the register
// log entry still reaps its names via leader reads/writes.
func (s *Service) Remove(_ context.Context, p pid.PID) error {
	seen := make(map[string]struct{})
	for _, name := range s.takeOwned(p) {
		seen[name] = struct{}{}
		s.deleteBinding(p, name)
	}
	type victim struct {
		p    pid.PID
		name string
	}
	var victims []victim
	_ = s.engine.Scan(pidIndexBase(p), func(e kvapi.Entry) bool {
		iv, err := decodeIndex(e.Value)
		if err != nil {
			return true
		}
		if _, done := seen[iv.Name]; done {
			return true
		}
		vp, perr := pid.ParsePID(iv.PID)
		if perr != nil {
			return true
		}
		seen[iv.Name] = struct{}{}
		victims = append(victims, victim{p: vp, name: iv.Name})
		return true
	})
	for _, v := range victims {
		s.deleteBinding(v.p, v.name)
	}
	return nil
}

// RemoveNode removes all names owned by processes on nodeID. Its caller must
// first prove those processes cannot still execute; discovery is not a fence.
func (s *Service) RemoveNode(_ context.Context, nodeID pid.NodeID) error {
	s.syncLeaderBarrier()
	s.reap(nodeIndexBase(nodeID))
	return nil
}

// SupersedeNode removes all names owned by processes on nodeID whose stored
// incarnation differs from liveIncarnation. Because a restarted node's new
// process incarnation proves no process from any prior incarnation can execute,
// any binding stamped with a different (or absent) incarnation is safely reaped
// while bindings already registered by liveIncarnation remain untouched.
func (s *Service) SupersedeNode(_ context.Context, nodeID pid.NodeID, liveIncarnation uint64) error {
	if nodeID == "" || liveIncarnation == 0 {
		return nil
	}
	s.syncLeaderBarrier()
	type victim struct {
		p       pid.PID
		name    string
		nidxVer kvapi.Version
	}
	var victims []victim
	_ = s.engine.Scan(nodeIndexBase(nodeID), func(e kvapi.Entry) bool {
		iv, err := decodeIndex(e.Value)
		if err != nil {
			return true
		}
		if iv.Incarnation == liveIncarnation {
			return true
		}
		p, perr := pid.ParsePID(iv.PID)
		if perr != nil {
			return true
		}
		victims = append(victims, victim{p: p, name: iv.Name, nidxVer: e.Version})
		return true
	})
	for _, v := range victims {
		s.deleteSupersededBinding(v.p, v.name, v.nidxVer, liveIncarnation)
	}
	return nil
}

func (s *Service) syncLeaderBarrier() {
	if s.barrier != nil && s.leaderFn != nil && s.leaderFn() {
		if err := s.barrier(); err != nil {
			s.logger.Debug("kvreg leader barrier before reap failed", zap.Error(err))
		}
	}
}

// reap deletes every binding referenced by the reverse-index keys under base.
// Idempotent: a key already removed by a concurrent reaper is harmless.
func (s *Service) reap(base string) {
	type victim struct {
		p    pid.PID
		name string
	}
	var victims []victim
	_ = s.engine.Scan(base, func(e kvapi.Entry) bool {
		iv, err := decodeIndex(e.Value)
		if err != nil {
			return true
		}
		p, perr := pid.ParsePID(iv.PID)
		if perr != nil {
			return true
		}
		victims = append(victims, victim{p: p, name: iv.Name})
		return true
	})
	for _, v := range victims {
		s.deleteBinding(v.p, v.name)
	}
}

// deleteBinding reaps p's binding for name. p's stale reverse-index keys are
// always removed, but the active binding is deleted only if it still belongs to
// p (version-guarded) — so reaping a dead PID never clobbers a name that a live
// PID has since taken over. When a transient Raft/KV error prevents immediate
// reaping on a replicated engine (e.g. process exit during leader election), a
// bounded background retry finishes reaping without blocking the relay pump.
func (s *Service) deleteBinding(p pid.PID, name string) {
	if s.deleteBindingOnce(p, name) || s.localOnly() {
		return
	}
	go s.retryDeleteBinding(p, name)
}

func (s *Service) deleteBindingOnce(p pid.PID, name string) bool {
	for attempt := 0; attempt < 4; attempt++ {
		ops := []kvapi.TxnOp{
			{Kind: kvapi.TxnDelete, Cond: kvapi.CondAny, Key: pidIndexKey(p, name)},
			{Kind: kvapi.TxnDelete, Cond: kvapi.CondAny, Key: nodeIndexKey(p, name)},
		}
		e, gerr := s.get(activeKey(name))
		if gerr != nil && !errors.Is(gerr, kvapi.ErrKeyNotFound) {
			if errors.Is(gerr, kvapi.ErrKVClosed) {
				return true
			}
			s.logger.Debug("kvreg reap active lookup failed", zap.String("name", name), zap.Error(gerr))
			return false
		}
		if gerr == nil {
			if av, derr := decodeActive(e.Value); derr == nil {
				if owner, perr := pid.ParsePID(av.PID); perr == nil && owner.String() == p.String() {
					ops = append(ops,
						kvapi.TxnOp{Kind: kvapi.TxnCheck, Cond: kvapi.CondVersion, Key: activeKey(name), Expect: e.Version},
						kvapi.TxnOp{Kind: kvapi.TxnDelete, Cond: kvapi.CondAny, Key: activeKey(name)},
					)
				}
			}
		}
		committed, err := s.engine.Txn(ops)
		if err != nil {
			if errors.Is(err, kvapi.ErrKVClosed) {
				return true
			}
			s.logger.Debug("kvreg reap delete failed", zap.String("name", name), zap.Error(err))
			return false
		}
		if committed {
			s.untrackOwned(p, name)
			return true
		}
	}
	return false
}

func (s *Service) retryDeleteBinding(p pid.PID, name string) {
	deadline := time.Now().Add(reapRetryDeadline)
	backoff := 50 * time.Millisecond
	for time.Now().Before(deadline) {
		timer := time.NewTimer(backoff)
		if run := s.reconciler.Load(); run != nil {
			select {
			case <-run.ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
		} else {
			<-timer.C
		}
		if s.deleteBindingOnce(p, name) {
			return
		}
		if backoff < 500*time.Millisecond {
			backoff *= 2
			if backoff > 500*time.Millisecond {
				backoff = 500 * time.Millisecond
			}
		}
	}
}

// deleteSupersededBinding atomically removes a stale prior-incarnation binding
// without disturbing a binding already written by liveIncarnation (even if the
// restarted node reused the same PID string).
func (s *Service) deleteSupersededBinding(p pid.PID, name string, nidxVer kvapi.Version, liveIncarnation uint64) {
	ops := []kvapi.TxnOp{
		{Kind: kvapi.TxnCheck, Cond: kvapi.CondVersion, Key: nodeIndexKey(p, name), Expect: nidxVer},
		{Kind: kvapi.TxnDelete, Cond: kvapi.CondAny, Key: nodeIndexKey(p, name)},
		{Kind: kvapi.TxnDelete, Cond: kvapi.CondAny, Key: pidIndexKey(p, name)},
	}
	if e, err := s.get(activeKey(name)); err == nil {
		if av, derr := decodeActive(e.Value); derr == nil {
			if av.Incarnation == liveIncarnation {
				return
			}
			if owner, perr := pid.ParsePID(av.PID); perr == nil && owner.String() == p.String() {
				ops = append(ops,
					kvapi.TxnOp{Kind: kvapi.TxnCheck, Cond: kvapi.CondVersion, Key: activeKey(name), Expect: e.Version},
					kvapi.TxnOp{Kind: kvapi.TxnDelete, Cond: kvapi.CondAny, Key: activeKey(name)},
				)
			}
		}
	}
	if _, err := s.engine.Txn(ops); err != nil {
		s.logger.Debug("kvreg supersede delete failed", zap.String("name", name), zap.Error(err))
	}
}

// IsStrongReserved reports a local Strong reservation for name. Implemented in
// the Strong-scope layer; no reservation exists at Consistent scope.
func (s *Service) IsStrongReserved(name string) (pid.PID, bool) {
	return s.strongReserved(name)
}

// NameReady reports whether the join-epoch barrier has completed.
func (s *Service) NameReady() bool {
	return s.nameReady()
}

var (
	_ globalapi.Registry = (*Service)(nil)
)
