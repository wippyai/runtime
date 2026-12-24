// SPDX-License-Identifier: MPL-2.0

package kv

import (
	"context"
	"errors"
	"sync"
	"time"

	ctxapi "github.com/wippyai/runtime/api/context"
	"github.com/wippyai/runtime/api/pid"
	"github.com/wippyai/runtime/api/relay"
	kvapi "github.com/wippyai/runtime/api/store/kv"
	"github.com/wippyai/runtime/api/topology"
	"go.uber.org/zap"
)

// LockHostID is the relay host the lock service registers to receive holder exit
// events for auto-release.
const LockHostID pid.HostID = "syslock"

// lockPrefix is the reserved system namespace for distributed locks in the kv.
const lockPrefix = "_sys:lock:"

var lockServiceKey = &ctxapi.Key{Name: "kv.lock.service"}

// LockService implements distributed locks over the shared kv: a lock is a
// SetIfAbsent of the holder PID at _sys:lock:<name> (linearizable via raft +
// leader-forwarding). It auto-releases a holder's locks when the holder process
// exits (topology monitor). Discovery departures do not prove a holder exited.
type LockService struct {
	engine    kvapi.Engine
	topo      topology.Topology
	logger    *zap.Logger
	localHeld map[string]map[string]struct{}
	self      pid.PID
	monitored sync.Map // holder pid string -> struct{}
	heldMu    sync.Mutex
}

func (s *LockService) get(key string) (kvapi.Entry, error) {
	if lr, ok := s.engine.(interface {
		GetViaLeader(string) (kvapi.Entry, error)
	}); ok {
		return lr.GetViaLeader(key)
	}
	return s.engine.Get(key)
}

func (s *LockService) trackHeld(holder pid.PID, name string) {
	key := holder.String()
	s.heldMu.Lock()
	if s.localHeld == nil {
		s.localHeld = make(map[string]map[string]struct{})
	}
	names := s.localHeld[key]
	if names == nil {
		names = make(map[string]struct{})
		s.localHeld[key] = names
	}
	names[name] = struct{}{}
	s.heldMu.Unlock()
}

func (s *LockService) untrackHeld(holder pid.PID, name string) {
	key := holder.String()
	s.heldMu.Lock()
	if names := s.localHeld[key]; names != nil {
		delete(names, name)
		if len(names) == 0 {
			delete(s.localHeld, key)
		}
	}
	s.heldMu.Unlock()
}

func (s *LockService) takeHeld(holder pid.PID) []string {
	key := holder.String()
	s.heldMu.Lock()
	names := s.localHeld[key]
	delete(s.localHeld, key)
	s.heldMu.Unlock()
	if len(names) == 0 {
		return nil
	}
	out := make([]string, 0, len(names))
	for name := range names {
		out = append(out, name)
	}
	return out
}

func (s *LockService) syncLeaderBarrier() {
	if be, ok := s.engine.(interface{ BarrierLeader() error }); ok {
		_ = be.BarrierLeader()
	}
}

// NewLockService builds the service. topo may be nil to disable process-exit
// monitoring (node-leave reaping still works via ReapNode).
func NewLockService(engine kvapi.Engine, topo topology.Topology, localNode string, logger *zap.Logger) *LockService {
	if logger == nil {
		logger = zap.NewNop()
	}
	return &LockService{
		engine: engine,
		topo:   topo,
		logger: logger.Named("kv-lock"),
		self:   pid.PID{Node: localNode, Host: LockHostID},
	}
}

func lockKey(name string) string { return lockPrefix + name }

// Acquire takes the lock for holder if free; returns true when acquired.
// Pre-tracks and monitors local holders before proposing so an uncertain Raft
// write (e.g. forwarded write timing out during leader failover after commit)
// is reconciled against the leader and never leaves an orphaned lock if holder
// exits.
func (s *LockService) Acquire(name string, holder pid.PID) (bool, error) {
	const maxUncertainRetries = 3
	for attempt := 0; attempt < maxUncertainRetries; attempt++ {
		s.trackHeld(holder, name)
		s.monitor(holder)
		_, stored, err := s.engine.SetIfAbsent(lockKey(name), []byte(holder.String()))
		if err == nil {
			if !stored {
				s.untrackHeld(holder, name)
			}
			return stored, nil
		}
		if errors.Is(err, kvapi.ErrKVClosed) {
			return false, err
		}
		e, gerr := s.get(lockKey(name))
		if gerr == nil {
			if string(e.Value) == holder.String() {
				return true, nil
			}
			s.untrackHeld(holder, name)
			return false, nil
		}
		if errors.Is(gerr, kvapi.ErrKeyNotFound) {
			// The uncertain write provably did not commit; SetIfAbsent is
			// idempotent for the same holder, so retry on the new leader.
			if attempt+1 < maxUncertainRetries {
				time.Sleep(50 * time.Millisecond)
				continue
			}
			s.untrackHeld(holder, name)
			return false, err
		}
		// Reconciliation failed (quorum unavailable); leave holder tracked and
		// monitored so ReapPID cleans up if the write did commit and holder exits.
		return false, err
	}
	return false, nil
}

// Release frees the lock iff held by holder; returns true when released. The
// holder check and delete are atomic via CompareAndDelete on the leader-read
// version, so a follower release immediately after acquire succeeds even before
// local FSM catchup and a concurrent reap+reacquire cannot be clobbered.
func (s *LockService) Release(name string, holder pid.PID) (bool, error) {
	e, err := s.get(lockKey(name))
	if err != nil {
		if errors.Is(err, kvapi.ErrKeyNotFound) {
			s.untrackHeld(holder, name)
			return false, nil
		}
		return false, err
	}
	if string(e.Value) != holder.String() {
		s.untrackHeld(holder, name)
		return false, nil
	}
	deleted, err := s.engine.CompareAndDelete(lockKey(name), e.Version)
	if err == nil && deleted {
		s.untrackHeld(holder, name)
	}
	return deleted, err
}

// Holder returns the current lock holder, or (zero, false) if free.
func (s *LockService) Holder(name string) (pid.PID, bool, error) {
	e, err := s.engine.Get(lockKey(name))
	if err != nil {
		if errors.Is(err, kvapi.ErrKeyNotFound) {
			return pid.PID{}, false, nil
		}
		return pid.PID{}, false, err
	}
	p, perr := pid.ParsePID(string(e.Value))
	if perr != nil {
		return pid.PID{}, false, nil
	}
	return p, true, nil
}

func (s *LockService) monitor(holder pid.PID) {
	if s.topo == nil {
		return
	}
	key := holder.String()
	if _, loaded := s.monitored.LoadOrStore(key, struct{}{}); loaded {
		return
	}
	if err := s.topo.Monitor(s.self, holder); err != nil {
		s.monitored.Delete(key)
		s.logger.Debug("lock monitor failed", zap.String("holder", key), zap.Error(err))
	}
}

// ReapPID releases every lock held by p (called on holder process exit).
// PIDs are compared by String() because pid.PID carries an unexported cached
// string that makes struct == unreliable. Locally acquired locks are drained
// first via leader reads so a short-lived holder exiting on a Raft follower
// before local FSM catchup still releases its locks.
func (s *LockService) ReapPID(p pid.PID) {
	want := p.String()
	s.monitored.Delete(want)
	for _, name := range s.takeHeld(p) {
		if _, err := s.Release(name, p); err != nil {
			s.logger.Debug("lock reap tracked release failed", zap.String("name", name), zap.Error(err))
		}
	}
	s.reap(func(h pid.PID) bool { return h.String() == want })
}

// ReapNode releases every lock held by a PID on the node. The caller must
// establish that those holders cannot still execute; gossip loss is not proof.
func (s *LockService) ReapNode(node pid.NodeID) {
	s.syncLeaderBarrier()
	s.reap(func(h pid.PID) bool { return h.Node == node })
}

// reap deletes every lock whose holder matches, guarded by the version observed
// during the scan. CompareAndDelete makes a reap that races a release+reacquire
// a no-op (OK=false, err=nil) instead of an unconditional delete: two nodes
// reaping the same departed holder, or a reap arriving after the lock was
// re-acquired by a live holder, can never destroy the new holder's lock. The
// scan reads the local (possibly stale) snapshot; the version guard is what
// makes acting on that snapshot safe.
func (s *LockService) reap(match func(pid.PID) bool) {
	type victim struct {
		key     string
		version kvapi.Version
	}
	var victims []victim
	_ = s.engine.Scan(lockPrefix, func(e kvapi.Entry) bool {
		if p, err := pid.ParsePID(string(e.Value)); err == nil && match(p) {
			victims = append(victims, victim{key: e.Key, version: e.Version})
		}
		return true
	})
	for _, v := range victims {
		if _, err := s.engine.CompareAndDelete(v.key, v.version); err != nil && !errors.Is(err, kvapi.ErrKeyNotFound) {
			s.logger.Debug("lock reap delete failed", zap.String("key", v.key), zap.Error(err))
		}
	}
}

// Send implements relay.Receiver: it reaps locks of holders whose exit events
// arrive on the topology events topic.
func (s *LockService) Send(pkg *relay.Package) error {
	defer relay.ReleasePackage(pkg)
	for _, msg := range pkg.Messages {
		if msg.Topic != topology.TopicEvents {
			continue
		}
		for _, p := range msg.Payloads {
			if ev, ok := p.Data().(*topology.ExitEvent); ok {
				switch ev.Kind {
				case topology.Exit:
					s.ReapPID(ev.From)
				case topology.MonitorDown:
					s.monitored.Delete(ev.From.String())
				}
			}
		}
	}
	return nil
}

// WithLockService stores the lock service in the app context.
func WithLockService(ctx context.Context, ls *LockService) context.Context {
	ac := ctxapi.AppFromContext(ctx)
	if ac == nil {
		return ctx
	}
	if ac.Get(lockServiceKey) == nil {
		ac.With(lockServiceKey, ls)
	}
	return ctx
}

// GetLockService retrieves the lock service from the context, or nil.
func GetLockService(ctx context.Context) *LockService {
	ac := ctxapi.AppFromContext(ctx)
	if ac == nil {
		return nil
	}
	if v := ac.Get(lockServiceKey); v != nil {
		if ls, ok := v.(*LockService); ok {
			return ls
		}
	}
	return nil
}

var _ relay.Receiver = (*LockService)(nil)
