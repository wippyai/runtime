// SPDX-License-Identifier: MPL-2.0

package kv

import (
	"context"
	"encoding/binary"
	"errors"
	"sync/atomic"
	"time"

	raftapi "github.com/wippyai/runtime/api/cluster/raft"
	apierror "github.com/wippyai/runtime/api/error"
	"github.com/wippyai/runtime/api/payload"
	"github.com/wippyai/runtime/api/pid"
	"github.com/wippyai/runtime/api/relay"
	kvapi "github.com/wippyai/runtime/api/store/kv"
	"go.uber.org/zap"
)

// KVRaftHostID is the relay host the kv engine registers so non-leader nodes can
// forward writes to the leader and receive the reply.
const KVRaftHostID pid.HostID = "storekv"

const (
	topicKVForwardReq    relay.Topic = "kv.forward.req"
	topicKVForwardResp   relay.Topic = "kv.forward.resp"
	topicKVReadReq       relay.Topic = "kv.read.req"
	topicKVReadResp      relay.Topic = "kv.read.resp"
	topicKVAuthorityReq  relay.Topic = "kv.authority.req"
	topicKVAuthorityResp relay.Topic = "kv.authority.resp"
)

// readResult is a forwarded leader-read reply. err carries errForwardNotLeader
// when the target was not the leader, so the caller re-resolves and retries.
type readResult struct {
	err     error
	value   []byte
	version kvapi.Version
	epoch   uint64
	found   bool
}

// maxForwardRetries bounds re-resolving the leader when a forwarded write lands
// on a node that just lost leadership.
const maxForwardRetries = 3

// maxForwardHops bounds re-forwarding: a non-leader member that receives a
// forwarded op relays it to the leader it can resolve, so a registry non-member
// (role=client, no raft state to call raft.Leader()) can forward to any member
// and still reach the leader. Each relay increments the hop; past this bound the
// op is rejected as not-leader rather than chained further.
const maxForwardHops byte = 2

// Bound outstanding inbound writes, including non-cancelable Raft futures.
const maxForwardConcurrent = 32

var errForwardOverloaded = staticErr("kv: forwarded write admission overloaded")

var kvCorrIDCounter atomic.Uint64

// forwardReplyGrace is added to raftApplyTimeout to size the follower's wait for
// a forward reply. The leader applies with raftApplyTimeout, so waiting strictly
// longer lets a slow-but-committed apply's reply arrive instead of spuriously
// timing out — keeping a successful forwarded write from surfacing as a timeout.
const forwardReplyGrace = 2 * time.Second

// forwardWaitTimeout is how long a forwarder waits for a reply before giving up.
const forwardWaitTimeout = raftApplyTimeout + forwardReplyGrace

// errForwardNotLeader marks a forwarded write that reached a non-leader. The op
// was rejected before acceptance, so the caller may safely re-resolve and retry.
// Losing leadership after acceptance is a different, uncertain outcome.
var errForwardNotLeader = staticErr("kv: forwarded write reached a non-leader")

// errForwardTimeout marks a forwarded write whose reply never arrived. Unlike a
// not-leader rejection the outcome is ambiguous — the leader may have committed
// it — so it MUST NOT be retried, or a committed non-idempotent op (Set/CAS/
// Delete) would apply twice. The caller surfaces it as an honest write error.
var errForwardTimeout = staticErr("kv: forwarded write timed out")

// errNoForwardLeader is returned when no leader can be resolved within retries.
var errNoForwardLeader = apierror.New(apierror.Unavailable, "kv: no raft leader for forwarded write").WithRetryable(apierror.True)

type staticErr string

func (e staticErr) Error() string { return string(e) }

// error-kind codes carried on the forward wire so the caller can reconstruct the
// sentinel (preserving errors.Is) instead of a flat string.
const (
	errNone byte = iota
	errKeyNotFound
	errLeaseNotFound
	errVersionMismatch
	errNotLeaderCode
	errOther
)

func errToKind(err error) (byte, string) {
	switch {
	case err == nil:
		return errNone, ""
	case errors.Is(err, kvapi.ErrKeyNotFound):
		return errKeyNotFound, ""
	case errors.Is(err, kvapi.ErrLeaseNotFound):
		return errLeaseNotFound, ""
	case errors.Is(err, kvapi.ErrVersionMismatch):
		return errVersionMismatch, ""
	case errors.Is(err, raftapi.ErrNotLeader), errors.Is(err, raftapi.ErrNoLeader), errors.Is(err, errNoForwardLeader):
		return errNotLeaderCode, ""
	default:
		return errOther, err.Error()
	}
}

func kindToErr(kind byte, msg string) error {
	switch kind {
	case errNone:
		return nil
	case errKeyNotFound:
		return kvapi.ErrKeyNotFound
	case errLeaseNotFound:
		return kvapi.ErrLeaseNotFound
	case errVersionMismatch:
		return kvapi.ErrVersionMismatch
	case errNotLeaderCode:
		return errForwardNotLeader
	default:
		// Remote text must never recreate a local control-flow sentinel.
		return errors.New(msg)
	}
}

// leadershipObserver is optionally implemented by the raft backend
// (*cluster/raft.Node) so forwarded ops wake immediately when an election
// completes instead of failing after a short fixed sleep.
type leadershipObserver interface {
	ObserveLeadership() raftapi.Leadership
}

// resolveForwardLeader returns a known Raft leader if one is available. When
// local Raft has no leader yet and hop == 0 with fallbackPeers configured, it
// returns ("", nil) as soon as at least one gossip-derived candidate peer is
// available so the caller can forward through a live Raft member immediately
// instead of blocking on local Raft rejoin/AddVoter.
func (e *RaftEngine) resolveForwardLeader(deadline time.Time, hop byte) (raftapi.ServerID, error) {
	obs, hasObs := e.raft.(leadershipObserver)
	for {
		var changed <-chan struct{}
		if hasObs {
			l := obs.ObserveLeadership()
			if l.LeaderID != "" {
				return l.LeaderID, nil
			}
			changed = l.Changed
		}
		leaderID, _, err := e.raft.Leader()
		if errors.Is(err, errNoRaftMember) {
			return "", errNoForwardLeader
		}
		if err == nil && leaderID != "" {
			return leaderID, nil
		}
		if hop == 0 && e.hasFallbackPeers() {
			return "", nil
		}
		rem := time.Until(deadline)
		if rem <= 0 {
			return "", errNoForwardLeader
		}
		wait := 50 * time.Millisecond
		if hasObs && (hop != 0 || e.fallbackPeers == nil) {
			wait = rem
		} else if rem < wait {
			wait = rem
		}
		timer := time.NewTimer(wait)
		select {
		case <-e.lifecycleDone():
			timer.Stop()
			return "", staticErr("kv: engine stopped")
		case <-changed:
			timer.Stop()
		case <-timer.C:
		}
	}
}

func (e *RaftEngine) hasFallbackPeers() bool {
	if e.fallbackPeers == nil {
		return false
	}
	for _, peer := range e.fallbackPeers() {
		if peer != "" && peer != e.localNode {
			return true
		}
	}
	return false
}

func (e *RaftEngine) tryFallbackForward(data []byte, hop byte) (applyResult, bool, error) {
	if e.fallbackPeers == nil {
		return applyResult{}, false, nil
	}
	for _, peer := range e.fallbackPeers() {
		if peer == "" || peer == e.localNode {
			continue
		}
		res, err := e.sendForward(peer, data, hop)
		if err == nil {
			return res, true, nil
		}
		if errors.Is(err, errForwardTimeout) {
			// Ambiguous outcome: the peer may have committed the write.
			return applyResult{}, false, err
		}
	}
	return applyResult{}, false, nil
}

func (e *RaftEngine) tryFallbackRead(key string, hop byte) (readResult, bool, error) {
	if e.fallbackPeers == nil {
		return readResult{}, false, nil
	}
	for _, peer := range e.fallbackPeers() {
		if peer == "" || peer == e.localNode {
			continue
		}
		res, transportErr := e.sendRead(peer, key, hop)
		if transportErr != nil || errors.Is(res.err, errForwardNotLeader) {
			continue
		}
		return res, true, res.err
	}
	return readResult{}, false, nil
}

func (e *RaftEngine) waitRetry(deadline time.Time) error {
	rem := time.Until(deadline)
	if rem <= 0 {
		return errNoForwardLeader
	}
	wait := 50 * time.Millisecond
	if rem < wait {
		wait = rem
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-e.lifecycleDone():
		return staticErr("kv: engine stopped")
	case <-timer.C:
		return nil
	}
}

// forwardToLeader sends a domain-tagged command to the raft leader and awaits
// the applied result, re-resolving the leader on a mid-flight election. `data`
// is the [KVDomain|cmd] blob exactly as a local Apply would receive.
func (e *RaftEngine) forwardToLeader(data []byte) (applyResult, error) {
	return e.forwardToLeaderHop(data, 0)
}

func (e *RaftEngine) hopResolveDeadline(hop byte) time.Time {
	wait := e.forwardWait
	if hop > 0 {
		// Bound leader resolution on a re-forwarding hop strictly below the
		// origin's forwardWait so a peer that cannot resolve a leader replies
		// with retryable errNotLeaderCode before the origin times out with an
		// ambiguous errForwardTimeout, letting fallbackPeers try the next peer.
		if half := e.forwardWait / 2; half < wait {
			wait = half
		}
		if wait > time.Second {
			wait = time.Second
		}
	}
	return time.Now().Add(wait)
}

func (e *RaftEngine) forwardToLeaderHop(data []byte, hop byte) (applyResult, error) {
	deadline := e.hopResolveDeadline(hop)
	for {
		leaderID, err := e.resolveForwardLeader(deadline, hop)
		if err != nil {
			return applyResult{}, err
		}
		if leaderID == "" {
			res, ok, ferr := e.tryFallbackForward(data, hop)
			if ok {
				return res, nil
			}
			if ferr != nil {
				return applyResult{}, ferr
			}
			if werr := e.waitRetry(deadline); werr != nil {
				return applyResult{}, werr
			}
			continue
		}
		if hop == 0 && leaderID == e.localNode && e.raft.IsLeader() {
			resp, applyErr := e.raft.Apply(data, raftApplyTimeout)
			if errors.Is(applyErr, raftapi.ErrNotLeader) {
				if werr := e.waitRetry(deadline); werr != nil {
					return applyResult{}, werr
				}
				continue
			}
			if applyErr != nil {
				return applyResult{}, applyErr
			}
			res, ok := resp.Response.(applyResult)
			if !ok {
				return applyResult{}, staticErr("kv: unexpected local apply response")
			}
			return res, nil
		}
		res, transportErr := e.sendForward(leaderID, data, hop)
		if errors.Is(transportErr, errForwardNotLeader) {
			if werr := e.waitRetry(deadline); werr != nil {
				return applyResult{}, werr
			}
			continue
		}
		if transportErr != nil {
			return applyResult{}, transportErr
		}
		return res, nil
	}
}

// sendForward performs one forward round-trip to leaderNode. A errForwardNotLeader
// transport error means the target rejected as non-leader (caller retries).
func (e *RaftEngine) sendForward(leaderNode string, data []byte, hop byte) (applyResult, error) {
	corr := kvCorrIDCounter.Add(1)
	ch := make(chan applyResult, 1)
	e.fwdMu.Lock()
	e.pending[corr] = ch
	e.fwdMu.Unlock()
	defer func() {
		e.fwdMu.Lock()
		delete(e.pending, corr)
		e.fwdMu.Unlock()
	}()

	env := make([]byte, 9+len(data))
	binary.BigEndian.PutUint64(env[:8], corr)
	env[8] = hop
	copy(env[9:], data)

	pkg := relay.NewServicePackage(e.localNode, KVRaftHostID, leaderNode, KVRaftHostID,
		topicKVForwardReq, payload.New(env))
	if err := e.router.Send(pkg); err != nil {
		relay.ReleasePackage(pkg)
		return applyResult{}, err
	}

	timer := time.NewTimer(e.forwardWait)
	defer timer.Stop()

	obs, hasObs := e.raft.(leadershipObserver)
	var leaderChanged <-chan struct{}
	var graceTimer *time.Timer
	var graceCh <-chan time.Time
	defer func() {
		if graceTimer != nil {
			graceTimer.Stop()
		}
	}()
	armLeadershipWatch := func() {
		if !hasObs || graceTimer != nil {
			leaderChanged = nil
			return
		}
		l := obs.ObserveLeadership()
		if l.LeaderID != "" && l.LeaderID != leaderNode {
			grace := 500 * time.Millisecond
			if e.forwardWait < grace {
				grace = e.forwardWait
			}
			graceTimer = time.NewTimer(grace)
			graceCh = graceTimer.C
			leaderChanged = nil
			return
		}
		leaderChanged = l.Changed
	}
	armLeadershipWatch()

	for {
		select {
		case res := <-ch:
			if errors.Is(res.Err, errForwardNotLeader) {
				return applyResult{}, errForwardNotLeader
			}
			return res, nil
		case <-leaderChanged:
			armLeadershipWatch()
		case <-graceCh:
			select {
			case res := <-ch:
				if errors.Is(res.Err, errForwardNotLeader) {
					return applyResult{}, errForwardNotLeader
				}
				return res, nil
			default:
				return applyResult{}, errForwardTimeout
			}
		case <-timer.C:
			// Final non-blocking check: a response that arrived simultaneously with
			// the timeout must not be dropped (else an applied write is mistaken for a
			// timeout). A genuine timeout returns errForwardTimeout, which the caller
			// does NOT retry — the write may have committed, so retrying could
			// double-apply.
			select {
			case res := <-ch:
				if errors.Is(res.Err, errForwardNotLeader) {
					return applyResult{}, errForwardNotLeader
				}
				return res, nil
			default:
				return applyResult{}, errForwardTimeout
			}
		case <-e.lifecycleDone():
			return applyResult{}, staticErr("kv: engine stopped")
		}
	}
}

// GetViaLeader reads a key from the raft leader's applied state, giving
// read-your-writes after a forwarded write even on a follower. On the leader
// (or with no router) it reads locally.
func (e *RaftEngine) GetViaLeader(key string) (kvapi.Entry, error) {
	if e.raft.IsLeader() || e.router == nil {
		return e.Get(key)
	}
	return e.forwardRead(key)
}

func (e *RaftEngine) forwardRead(key string) (kvapi.Entry, error) {
	res, err := e.forwardReadHop(key, 0)
	if err != nil {
		return kvapi.Entry{}, err
	}
	if !res.found {
		return kvapi.Entry{}, kvapi.ErrKeyNotFound
	}
	return kvapi.Entry{Key: key, Value: res.value, Version: res.version, Epoch: res.epoch}, nil
}

func (e *RaftEngine) forwardReadHop(key string, hop byte) (readResult, error) {
	deadline := e.hopResolveDeadline(hop)
	transportAttempts := 0
	for {
		leaderID, err := e.resolveForwardLeader(deadline, hop)
		if err != nil {
			return readResult{}, err
		}
		if leaderID == "" {
			res, ok, rerr := e.tryFallbackRead(key, hop)
			if ok {
				return res, rerr
			}
			if werr := e.waitRetry(deadline); werr != nil {
				return readResult{}, werr
			}
			continue
		}
		if hop == 0 && leaderID == e.localNode && e.raft.IsLeader() {
			ent, ok := e.fsm.get(key)
			if !ok {
				return readResult{found: false}, nil
			}
			return readResult{found: true, value: ent.Value, version: ent.Version, epoch: ent.Epoch}, nil
		}
		res, transportErr := e.sendRead(leaderID, key, hop)
		if errors.Is(res.err, errForwardNotLeader) {
			if werr := e.waitRetry(deadline); werr != nil {
				return readResult{}, werr
			}
			continue
		}
		if transportErr != nil {
			transportAttempts++
			if transportAttempts >= maxForwardRetries {
				return readResult{}, errNoForwardLeader
			}
			if werr := e.waitRetry(deadline); werr != nil {
				return readResult{}, werr
			}
			continue
		}
		// Decoder failures must survive both a direct read and a re-forwarding
		// hop; a found flag alone does not make a malformed value valid.
		return res, res.err
	}
}

func (e *RaftEngine) sendRead(leaderNode, key string, hop byte) (readResult, error) {
	corr := kvCorrIDCounter.Add(1)
	ch := make(chan readResult, 1)
	e.fwdMu.Lock()
	e.pendingReads[corr] = ch
	e.fwdMu.Unlock()
	defer func() {
		e.fwdMu.Lock()
		delete(e.pendingReads, corr)
		e.fwdMu.Unlock()
	}()

	env := make([]byte, 9+len(key))
	binary.BigEndian.PutUint64(env[:8], corr)
	env[8] = hop
	copy(env[9:], key)

	pkg := relay.NewServicePackage(e.localNode, KVRaftHostID, leaderNode, KVRaftHostID,
		topicKVReadReq, payload.New(env))
	if err := e.router.Send(pkg); err != nil {
		relay.ReleasePackage(pkg)
		return readResult{}, err
	}
	timer := time.NewTimer(e.forwardWait)
	defer timer.Stop()

	obs, hasObs := e.raft.(leadershipObserver)
	var leaderChanged <-chan struct{}
	var graceTimer *time.Timer
	var graceCh <-chan time.Time
	defer func() {
		if graceTimer != nil {
			graceTimer.Stop()
		}
	}()
	armLeadershipWatch := func() {
		if !hasObs || graceTimer != nil {
			leaderChanged = nil
			return
		}
		l := obs.ObserveLeadership()
		if l.LeaderID != "" && l.LeaderID != leaderNode {
			grace := 200 * time.Millisecond
			if e.forwardWait < grace {
				grace = e.forwardWait
			}
			graceTimer = time.NewTimer(grace)
			graceCh = graceTimer.C
			leaderChanged = nil
			return
		}
		leaderChanged = l.Changed
	}
	armLeadershipWatch()

	for {
		select {
		case res := <-ch:
			return res, nil
		case <-leaderChanged:
			armLeadershipWatch()
		case <-graceCh:
			select {
			case res := <-ch:
				return res, nil
			default:
				return readResult{err: errForwardNotLeader}, nil
			}
		case <-timer.C:
			select {
			case res := <-ch:
				return res, nil
			default:
				return readResult{err: errForwardNotLeader}, nil
			}
		case <-e.lifecycleDone():
			return readResult{}, staticErr("kv: engine stopped")
		}
	}
}

// Send implements relay.Receiver: the leader side serves forwarded writes and
// reads, the follower side delivers replies to the waiting caller.
func (e *RaftEngine) Send(pkg *relay.Package) error {
	defer relay.ReleasePackage(pkg)
	for _, msg := range pkg.Messages {
		switch msg.Topic {
		case topicKVForwardReq:
			e.handleForwardReq(pkg.Source, msg)
		case topicKVForwardResp:
			e.handleForwardResp(msg)
		case topicKVReadReq:
			e.handleReadReq(pkg.Source, msg)
		case topicKVReadResp:
			e.handleReadResp(msg)
		case topicKVAuthorityReq:
			e.handleAuthorityReq(pkg.IngressNode, pkg.Source, msg)
		case topicKVAuthorityResp:
			e.handleAuthorityResp(pkg.IngressNode, pkg.Source, msg)
		}
	}
	return nil
}

func (e *RaftEngine) handleReadReq(source pid.PID, msg *relay.Message) {
	if len(msg.Payloads) == 0 {
		return
	}
	env, ok := msg.Payloads[0].Data().([]byte)
	if !ok || len(env) < 9 {
		return
	}
	corr := binary.BigEndian.Uint64(env[:8])
	hop := env[8]
	key := string(env[9:])

	if e.raft.IsLeader() {
		e.forwardMu.Lock()
		stopped := e.forwardStop
		e.forwardMu.Unlock()
		if stopped {
			e.replyRead(source.Node, corr, readResult{err: errForwardNotLeader})
			return
		}
		var res readResult
		if ent, err := e.Get(key); err == nil {
			res.found, res.value, res.version, res.epoch = true, ent.Value, ent.Version, ent.Epoch
		}
		e.replyRead(source.Node, corr, res)
		return
	}
	if hop >= maxForwardHops {
		e.replyRead(source.Node, corr, readResult{err: errForwardNotLeader})
		return
	}
	// Reject inbound re-forwards before Start (e.ctx == nil) or after Stop so
	// an early peer RPC arriving during boot never races Start or dereferences
	// a nil engine context, and Stop waits for every active re-forward.
	e.forwardMu.Lock()
	if e.forwardStop || e.ctx == nil || e.ctx.Err() != nil {
		e.forwardMu.Unlock()
		e.replyRead(source.Node, corr, readResult{err: errForwardNotLeader})
		return
	}
	e.wg.Add(1)
	e.forwardMu.Unlock()
	go func() {
		defer e.wg.Done()
		res, err := e.forwardReadHop(key, hop+1)
		if err != nil {
			res = readResult{err: errForwardNotLeader}
		}
		e.replyRead(source.Node, corr, res)
	}()
}

func (e *RaftEngine) replyRead(node pid.NodeID, corr uint64, res readResult) {
	if e.router == nil {
		return
	}
	var flags byte
	if res.found {
		flags |= 1
	}
	if errors.Is(res.err, errForwardNotLeader) {
		flags |= 2
	}
	out := make([]byte, 29+len(res.value))
	binary.BigEndian.PutUint64(out[:8], corr)
	out[8] = flags
	binary.BigEndian.PutUint64(out[9:17], res.version)
	binary.BigEndian.PutUint64(out[17:25], res.epoch)
	binary.BigEndian.PutUint32(out[25:29], uint32(len(res.value)))
	copy(out[29:], res.value)

	pkg := relay.NewServicePackage(e.localNode, KVRaftHostID, node, KVRaftHostID,
		topicKVReadResp, payload.New(out))
	if err := e.router.Send(pkg); err != nil {
		relay.ReleasePackage(pkg)
		e.logger.Debug("kv: send read response failed", zap.Error(err))
	}
}

func (e *RaftEngine) handleReadResp(msg *relay.Message) {
	if len(msg.Payloads) == 0 {
		return
	}
	out, ok := msg.Payloads[0].Data().([]byte)
	if !ok || len(out) < 29 {
		return
	}
	corr := binary.BigEndian.Uint64(out[:8])
	flags := out[8]
	res := readResult{
		found:   flags&1 != 0,
		version: binary.BigEndian.Uint64(out[9:17]),
		epoch:   binary.BigEndian.Uint64(out[17:25]),
	}
	if flags&2 != 0 {
		res.err = errForwardNotLeader
	}
	vlen := binary.BigEndian.Uint32(out[25:29])
	if 29+int(vlen) <= len(out) {
		res.value = append([]byte(nil), out[29:29+int(vlen)]...)
	} else if res.found {
		// A found entry whose value is truncated is a malformed frame; surface an
		// error rather than returning a silently-empty value.
		res.err = staticErr("kv: read response truncated")
	}

	e.fwdMu.Lock()
	ch, found := e.pendingReads[corr]
	e.fwdMu.Unlock()
	if !found {
		return
	}
	select {
	case ch <- res:
	default:
	}
}

func (e *RaftEngine) handleForwardReq(source pid.PID, msg *relay.Message) {
	if len(msg.Payloads) == 0 {
		return
	}
	env, ok := msg.Payloads[0].Data().([]byte)
	if !ok || len(env) < 9 {
		return
	}
	corr := binary.BigEndian.Uint64(env[:8])
	hop := env[8]
	// Admission must never wait on the shared internode receive pump: Raft
	// replies needed to commit this write arrive through that same pump.
	e.forwardMu.Lock()
	if e.forwardStop || (e.ctx != nil && e.ctx.Err() != nil) {
		e.forwardMu.Unlock()
		e.replyForward(source.Node, corr, applyResult{Err: kvapi.ErrKVClosed})
		return
	}
	if e.ctx == nil {
		e.forwardMu.Unlock()
		e.replyForward(source.Node, corr, applyResult{Err: raftapi.ErrNotLeader})
		return
	}
	runCtx := e.ctx
	select {
	case e.forwardSem <- struct{}{}:
	default:
		e.forwardMu.Unlock()
		e.replyForward(source.Node, corr, applyResult{Err: errForwardOverloaded})
		return
	}
	// Send releases the package immediately after this handler returns.
	data := append([]byte(nil), env[9:]...)
	e.wg.Add(1)
	e.forwardMu.Unlock()
	go e.serveForward(runCtx, source.Node, corr, hop, data)
}

func (e *RaftEngine) serveForward(ctx context.Context, node pid.NodeID, corr uint64, hop byte, data []byte) {
	defer e.wg.Done()
	result := make(chan applyResult, 1)
	responseDone := make(chan struct{})
	defer close(responseDone)
	go func() {
		// Cancellation stops logical response handling, but a Raft Apply cannot
		// be canceled. Keep its permit until it actually completes so shutdown
		// or a stalled future cannot bypass the concurrency bound.
		defer func() { <-e.forwardSem }()
		result <- e.applyForward(ctx, hop, data)
		// Keep response delivery within the same budget as the future.
		<-responseDone
	}()
	select {
	case <-ctx.Done():
		return
	case res := <-result:
		if ctx.Err() == nil {
			e.replyForward(node, corr, res)
		}
	}
}

func (e *RaftEngine) applyForward(ctx context.Context, hop byte, data []byte) applyResult {
	if ctx.Err() != nil {
		return applyResult{Err: kvapi.ErrKVClosed}
	}
	if e.raft.IsLeader() {
		var res applyResult
		resp, err := e.raft.Apply(data, raftApplyTimeout)
		switch {
		case err != nil:
			res = applyResult{Err: err}
		case resp.Response != nil:
			if r, isRes := resp.Response.(applyResult); isRes {
				res = r
			}
		}
		return res
	}
	if hop >= maxForwardHops {
		return applyResult{Err: raftapi.ErrNotLeader}
	}
	res, err := e.forwardToLeaderHop(data, hop+1)
	if err != nil {
		return applyResult{Err: err}
	}
	return res
}

func (e *RaftEngine) replyForward(node pid.NodeID, corr uint64, res applyResult) {
	if e.router == nil {
		return
	}
	kind, msg := errToKind(res.Err)
	out := make([]byte, 18+len(msg))
	binary.BigEndian.PutUint64(out[:8], corr)
	binary.BigEndian.PutUint64(out[8:16], res.Version)
	if res.OK {
		out[16] = 1
	}
	out[17] = kind
	copy(out[18:], msg)

	pkg := relay.NewServicePackage(e.localNode, KVRaftHostID, node, KVRaftHostID,
		topicKVForwardResp, payload.New(out))
	if err := e.router.Send(pkg); err != nil {
		relay.ReleasePackage(pkg)
		e.logger.Debug("kv: send forward response failed", zap.Error(err))
	}
}

func (e *RaftEngine) handleForwardResp(msg *relay.Message) {
	if len(msg.Payloads) == 0 {
		return
	}
	out, ok := msg.Payloads[0].Data().([]byte)
	if !ok || len(out) < 8 {
		return
	}
	corr := binary.BigEndian.Uint64(out[:8])

	e.fwdMu.Lock()
	ch, found := e.pending[corr]
	e.fwdMu.Unlock()
	if !found {
		return
	}
	res := decodeForwardWriteResponse(out)
	select {
	case ch <- res:
	default:
	}
}

// Only a canonical explicit not-leader rejection permits a retry. Malformed
// replies are uncertain outcomes even if some bytes resemble a rejection.
func decodeForwardWriteResponse(out []byte) applyResult {
	if len(out) < 18 {
		return applyResult{Err: staticErr("kv: write response header truncated")}
	}
	if out[16] > 1 {
		return applyResult{Err: staticErr("kv: write response invalid success flag")}
	}
	kind := out[17]
	if kind > errOther {
		return applyResult{Err: staticErr("kv: write response unknown error kind")}
	}
	if kind != errOther && len(out) != 18 {
		return applyResult{Err: staticErr("kv: write response trailing data")}
	}
	if kind != errNone && out[16] != 0 {
		return applyResult{Err: staticErr("kv: write response contradictory result")}
	}
	version := binary.BigEndian.Uint64(out[8:16])
	if kind == errNotLeaderCode && version != 0 {
		return applyResult{Err: staticErr("kv: write response rejection has a version")}
	}
	return applyResult{Version: version, OK: out[16] == 1, Err: kindToErr(kind, string(out[18:]))}
}
