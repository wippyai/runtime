// SPDX-License-Identifier: MPL-2.0

package clustertest

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/wippyai/runtime/api/cluster"
	raftapi "github.com/wippyai/runtime/api/cluster/raft"
	"github.com/wippyai/runtime/api/event"
	"github.com/wippyai/runtime/api/pid"
	"github.com/wippyai/runtime/api/runtime"
	globalapi "github.com/wippyai/runtime/api/topology/namereg/global"
	sysraft "github.com/wippyai/runtime/cluster/raft"
	sysrelay "github.com/wippyai/runtime/system/relay"
	systopology "github.com/wippyai/runtime/system/topology"
	"github.com/wippyai/runtime/system/topology/namereg/kvbacked"
	"go.uber.org/zap"
)

// mutableMembership is a minimal live cluster.Membership view for clustertest
// Raft MembershipHandler E2E proofs.
type mutableMembership struct {
	peers map[cluster.NodeID]cluster.NodeInfo
	local cluster.NodeInfo
	mu    sync.RWMutex
}

func newMutableMembership(localID cluster.NodeID, allIDs []cluster.NodeID) *mutableMembership {
	m := &mutableMembership{
		local: cluster.NodeInfo{ID: localID, Addr: localID, Meta: cluster.NodeMeta{"raft_eligible": "true"}},
		peers: make(map[cluster.NodeID]cluster.NodeInfo, len(allIDs)),
	}
	for _, id := range allIDs {
		if id == localID {
			continue
		}
		m.peers[id] = cluster.NodeInfo{ID: id, Addr: id, Meta: cluster.NodeMeta{"raft_eligible": "true"}}
	}
	return m
}

func (m *mutableMembership) Nodes() []cluster.NodeInfo {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]cluster.NodeInfo, 0, len(m.peers))
	for _, n := range m.peers {
		out = append(out, n)
	}
	return out
}

func (m *mutableMembership) LocalNode() cluster.NodeInfo {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.local
}

func (m *mutableMembership) UpdateMeta(updates map[string]string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.local.Meta == nil {
		m.local.Meta = cluster.NodeMeta{}
	}
	for k, v := range updates {
		m.local.Meta[k] = v
	}
}

func (m *mutableMembership) Drop(id cluster.NodeID) {
	m.mu.Lock()
	delete(m.peers, id)
	m.mu.Unlock()
}

// TestE2E_KVRegistry_ConsistentRecoveredOnDeadMemberEviction proves that when a
// 3-node Raft quorum hard-kills the follower owning a CONSISTENT singleton and
// MembershipHandler evicts the dead server via RemoveServer, OnNodeEvicted
// automatically reaps the stale binding and a surviving node claims the name
// with zero AlreadyExists deadlock.
func TestE2E_KVRegistry_ConsistentRecoveredOnDeadMemberEviction(t *testing.T) {
	if testing.Short() {
		t.Skip("real multi-node eviction recovery test")
	}
	c := NewCluster(t, 3)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	regs := make(map[string]*kvbacked.Service, len(c.Nodes()))
	mems := make(map[string]*mutableMembership, len(c.Nodes()))
	handlers := make([]*sysraft.MembershipHandler, 0, len(c.Nodes()))
	for _, n := range c.Nodes() {
		node := n
		reg := kvbacked.NewService(node.KV, node.ID, nil, nil)
		reg.SetLeaderFunc(node.Raft.IsLeader)
		regs[node.ID] = reg

		mem := newMutableMembership(node.ID, c.ids)
		mems[node.ID] = mem

		h := sysraft.NewMembershipHandler(node.Raft, mem, node.bus, sysraft.HandlerConfig{
			MaxVoters:         3,
			MaxStandbys:       2,
			ReconcileDebounce: 100 * time.Millisecond,
			ReconcileTimeout:  2 * time.Second,
			OnNodeEvicted: func(dead cluster.NodeID) {
				reapCtx, reapCancel := context.WithTimeout(ctx, 5*time.Second)
				defer reapCancel()
				_ = reg.RemoveNode(reapCtx, dead)
			},
		}, zap.NewNop())
		if err := h.Start(ctx); err != nil {
			t.Fatalf("start membership handler on %s: %v", node.ID, err)
		}
		handlers = append(handlers, h)
	}
	t.Cleanup(func() {
		for _, h := range handlers {
			h.Stop()
		}
	})

	owner := c.Follower()
	ownerPID := pid.PID{Node: owner.ID, Host: "proc", UniqID: "singleton-1"}
	if _, err := regs[owner.ID].RegisterScope(ctx, "cluster.singleton", ownerPID, globalapi.Consistent); err != nil {
		t.Fatalf("register singleton on %s: %v", owner.ID, err)
	}
	for _, n := range c.Nodes() {
		waitLookup(t, regs[n.ID], "cluster.singleton", ownerPID, 5*time.Second)
	}

	// Hard-kill owner (simulating SIGKILL / OOM with no Exit event).
	var survivor *Node
	for i, n := range c.Nodes() {
		if n == owner {
			c.Kill(i)
		} else if survivor == nil {
			survivor = n
		}
	}

	// Simulate gossip declaring the dead node left on every surviving member.
	for _, n := range c.Nodes() {
		if n == owner {
			continue
		}
		mems[n.ID].Drop(owner.ID)
		n.bus.Send(ctx, event.Event{
			System: cluster.System,
			Kind:   cluster.NodeLeft,
			Path:   owner.ID,
			Data:   cluster.NodeEvent{Node: cluster.NodeInfo{ID: owner.ID, Addr: owner.ID}},
		})
	}

	// Wait for Raft eviction -> OnNodeEvicted -> automatic reap across survivors.
	for _, n := range c.Nodes() {
		if n == owner {
			continue
		}
		waitNoLookup(t, regs[n.ID], "cluster.singleton", 10*time.Second)
	}

	// Surviving node cleanly claims the CONSISTENT singleton with zero deadlock.
	newPID := pid.PID{Node: survivor.ID, Host: "proc", UniqID: "singleton-2"}
	if _, err := regs[survivor.ID].RegisterScope(ctx, "cluster.singleton", newPID, globalapi.Consistent); err != nil {
		t.Fatalf("survivor claim after dead member eviction failed: %v", err)
	}
	for _, n := range c.Nodes() {
		if n == owner {
			continue
		}
		waitLookup(t, regs[n.ID], "cluster.singleton", newPID, 5*time.Second)
	}
}

// TestE2E_KVRegistry_ConsistentRecoveredOnLeaderKillAndEviction proves the same
// recovery path when the killed singleton owner IS the active Raft leader: a
// survivor wins election, evicts the dead ex-leader, reaps its CONSISTENT
// bindings, and claims the singleton cleanly.
func TestE2E_KVRegistry_ConsistentRecoveredOnLeaderKillAndEviction(t *testing.T) {
	if testing.Short() {
		t.Skip("real multi-node leader eviction recovery test")
	}
	c := NewCluster(t, 3)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	regs := make(map[string]*kvbacked.Service, len(c.Nodes()))
	mems := make(map[string]*mutableMembership, len(c.Nodes()))
	handlers := make([]*sysraft.MembershipHandler, 0, len(c.Nodes()))
	for _, n := range c.Nodes() {
		node := n
		reg := kvbacked.NewService(node.KV, node.ID, nil, nil)
		reg.SetLeaderFunc(node.Raft.IsLeader)
		regs[node.ID] = reg

		mem := newMutableMembership(node.ID, c.ids)
		mems[node.ID] = mem

		h := sysraft.NewMembershipHandler(node.Raft, mem, node.bus, sysraft.HandlerConfig{
			MaxVoters:         3,
			MaxStandbys:       2,
			ReconcileDebounce: 100 * time.Millisecond,
			ReconcileTimeout:  2 * time.Second,
			OnNodeEvicted: func(dead cluster.NodeID) {
				reapCtx, reapCancel := context.WithTimeout(ctx, 5*time.Second)
				defer reapCancel()
				_ = reg.RemoveNode(reapCtx, dead)
			},
		}, zap.NewNop())
		if err := h.Start(ctx); err != nil {
			t.Fatalf("start membership handler on %s: %v", node.ID, err)
		}
		handlers = append(handlers, h)
	}
	t.Cleanup(func() {
		for _, h := range handlers {
			h.Stop()
		}
	})

	leader := c.Leader()
	leaderPID := pid.PID{Node: leader.ID, Host: "proc", UniqID: "leader-singleton"}
	if _, err := regs[leader.ID].RegisterScope(ctx, "leader.singleton", leaderPID, globalapi.Consistent); err != nil {
		t.Fatalf("register singleton on leader %s: %v", leader.ID, err)
	}
	for _, n := range c.Nodes() {
		waitLookup(t, regs[n.ID], "leader.singleton", leaderPID, 5*time.Second)
	}

	for i, n := range c.Nodes() {
		if n == leader {
			c.Kill(i)
			break
		}
	}
	newLeader := c.WaitLeader(10 * time.Second)
	if newLeader == leader {
		t.Fatalf("leader did not change after kill")
	}

	for _, n := range c.Nodes() {
		if n == leader {
			continue
		}
		mems[n.ID].Drop(leader.ID)
		n.bus.Send(ctx, event.Event{
			System: cluster.System,
			Kind:   cluster.NodeLeft,
			Path:   leader.ID,
			Data:   cluster.NodeEvent{Node: cluster.NodeInfo{ID: leader.ID, Addr: leader.ID}},
		})
	}

	for _, n := range c.Nodes() {
		if n == leader {
			continue
		}
		waitNoLookup(t, regs[n.ID], "leader.singleton", 10*time.Second)
	}

	claimPID := pid.PID{Node: newLeader.ID, Host: "proc", UniqID: "promoted-singleton"}
	if _, err := regs[newLeader.ID].RegisterScope(ctx, "leader.singleton", claimPID, globalapi.Consistent); err != nil {
		t.Fatalf("new leader claim after ex-leader eviction failed: %v", err)
	}
	for _, n := range c.Nodes() {
		if n == leader {
			continue
		}
		waitLookup(t, regs[n.ID], "leader.singleton", claimPID, 5*time.Second)
	}
}

// TestE2E_KVRegistry_ConsistentRecoveredOnIncarnationSupersede proves that when
// a node crashes and restarts under the same NodeID with a fresh incarnation
// (without waiting for Raft voter eviction), SupersedeNode reaps stale
// prior-incarnation bindings cluster-wide while preserving bindings already
// registered by the new incarnation.
func TestE2E_KVRegistry_ConsistentRecoveredOnIncarnationSupersede(t *testing.T) {
	if testing.Short() {
		t.Skip("real multi-node incarnation supersede test")
	}
	c := NewCluster(t, 3)
	ctx := context.Background()

	ownerIdx := -1
	for i, n := range c.Nodes() {
		if !n.Raft.IsLeader() {
			ownerIdx = i
			break
		}
	}
	owner := c.Node(ownerIdx)
	ownerRegOld := kvbacked.NewService(owner.KV, owner.ID, nil, nil)
	ownerRegOld.SetIncarnation(101)
	stalePID := pid.PID{Node: owner.ID, Host: "proc", UniqID: "old-inc"}
	if _, err := ownerRegOld.RegisterScope(ctx, "restarted.singleton", stalePID, globalapi.Consistent); err != nil {
		t.Fatalf("register stale singleton: %v", err)
	}

	leader := c.Leader()
	leaderReg := kvbacked.NewService(leader.KV, leader.ID, nil, nil)
	leaderReg.SetLeaderFunc(leader.Raft.IsLeader)
	waitLookup(t, leaderReg, "restarted.singleton", stalePID, 5*time.Second)

	// Hard-kill and restart owner under the same NodeID with new incarnation 202.
	c.Kill(ownerIdx)
	c.Restart(ownerIdx)
	restarted := c.Node(ownerIdx)
	ownerRegNew := kvbacked.NewService(restarted.KV, restarted.ID, nil, nil)
	ownerRegNew.SetIncarnation(202)

	// New incarnation registers a fresh name before leader processes supersede.
	freshPID := pid.PID{Node: restarted.ID, Host: "proc", UniqID: "new-inc-fresh"}
	if _, err := ownerRegNew.RegisterScope(ctx, "restarted.fresh", freshPID, globalapi.Consistent); err != nil {
		t.Fatalf("register fresh name on restarted node: %v", err)
	}

	// Leader observes NodeJoined with new incarnation 202 and supersedes old bindings.
	leader = c.WaitLeader(10 * time.Second)
	leaderReg = kvbacked.NewService(leader.KV, leader.ID, nil, nil)
	leaderReg.SetLeaderFunc(leader.Raft.IsLeader)
	if err := leaderReg.SupersedeNode(ctx, restarted.ID, 202); err != nil {
		t.Fatalf("supersede node: %v", err)
	}

	// Stale inc=101 name is gone everywhere; new inc=202 name survives everywhere.
	for _, n := range c.Nodes() {
		nreg := kvbacked.NewService(n.KV, n.ID, nil, nil)
		waitNoLookup(t, nreg, "restarted.singleton", 5*time.Second)
		waitLookup(t, nreg, "restarted.fresh", freshPID, 5*time.Second)
	}

	// Restarted node cleanly re-claims the singleton name.
	reclaimPID := pid.PID{Node: restarted.ID, Host: "proc", UniqID: "reclaimed"}
	if _, err := ownerRegNew.RegisterScope(ctx, "restarted.singleton", reclaimPID, globalapi.Consistent); err != nil {
		t.Fatalf("reclaim after supersede failed: %v", err)
	}
	for _, n := range c.Nodes() {
		nreg := kvbacked.NewService(n.KV, n.ID, nil, nil)
		waitLookup(t, nreg, "restarted.singleton", reclaimPID, 5*time.Second)
	}
}

// TestE2E_KVRegistry_FollowerShortLivedRegisterUnregisterAndExitReap proves
// that on a real 3-node Raft quorum, rapid short-lived registrations on a
// Raft follower (matching short-lived function.lua invocations) always release
// cleanly both via UnregisterIfOwner and via topology process-exit reaping,
// never stranding a dead PID's CONSISTENT binding in Raft due to follower FSM
// replication lag.
func TestE2E_KVRegistry_FollowerShortLivedRegisterUnregisterAndExitReap(t *testing.T) {
	if testing.Short() {
		t.Skip("real multi-node follower reap test")
	}
	c := NewCluster(t, 3)
	ctx := context.Background()

	var follower, leader *Node
	for _, n := range c.Nodes() {
		if n.Raft.IsLeader() {
			leader = n
		} else if follower == nil {
			follower = n
		}
	}
	if follower == nil || leader == nil {
		t.Fatalf("expected both leader and follower")
	}

	followerRelay := sysrelay.NewNode(follower.ID)
	followerRouter := sysrelay.NewRouter(followerRelay, nil)
	followerTopo := systopology.NewTopology(followerRouter, follower.ID)

	followerReg := kvbacked.NewService(follower.KV, follower.ID, nil, nil)
	followerReg.SetTopology(followerTopo)
	if err := followerRelay.RegisterHost(kvbacked.RegistryHostID, followerReg); err != nil {
		t.Fatalf("register follower sysreg host: %v", err)
	}
	leaderReg := kvbacked.NewService(leader.KV, leader.ID, nil, nil)

	const name = "kickside.core.lifecycle:convergence"

	// 1. Rapid Register -> immediate UnregisterIfOwner on the Raft follower.
	for i := 0; i < 10; i++ {
		fnPID := pid.PID{Node: follower.ID, Host: "migrations_applied#lua.1", UniqID: fmt.Sprintf("u-%d", i)}
		if err := followerTopo.Register(fnPID); err != nil {
			t.Fatalf("iter %d: topo register: %v", i, err)
		}
		if _, err := followerReg.RegisterScope(ctx, name, fnPID, globalapi.Consistent); err != nil {
			t.Fatalf("iter %d: follower register: %v", i, err)
		}
		removed, err := followerReg.UnregisterIfOwner(ctx, name, fnPID, globalapi.Consistent)
		if err != nil || !removed {
			t.Fatalf("iter %d: follower UnregisterIfOwner failed: removed=%v err=%v", i, removed, err)
		}
		followerTopo.Complete(fnPID, &runtime.Result{})
	}

	// 2. Rapid Register -> immediate process exit (without explicit Unregister) on the Raft follower.
	for i := 0; i < 10; i++ {
		fnPID := pid.PID{Node: follower.ID, Host: "migrations_applied#lua.2", UniqID: fmt.Sprintf("e-%d", i)}
		if err := followerTopo.Register(fnPID); err != nil {
			t.Fatalf("exit iter %d: topo register: %v", i, err)
		}
		if _, err := followerReg.RegisterScope(ctx, name, fnPID, globalapi.Consistent); err != nil {
			t.Fatalf("exit iter %d: follower register: %v", i, err)
		}
		followerTopo.Complete(fnPID, &runtime.Result{})
	}

	// Peer / leader must immediately be able to claim the name with zero deadlock.
	peerPID := pid.PID{Node: leader.ID, Host: "converge", UniqID: "peer-claim"}
	if _, err := leaderReg.RegisterScope(ctx, name, peerPID, globalapi.Consistent); err != nil {
		t.Fatalf("leader claim after follower rapid exits failed: %v", err)
	}
	for _, n := range c.Nodes() {
		nreg := kvbacked.NewService(n.KV, n.ID, nil, nil)
		waitLookup(t, nreg, name, peerPID, 5*time.Second)
	}
}

// TestE2E_KVRegistry_EvictedNodeRejoinsWithExistingDataDir reproduces the
// rolling-restart / double-kill rejoin scenario on a real 3-node Raft quorum:
// a follower is killed, evicted via RemoveServer while down, and restarted
// with its existing durable Raft DataDir (whose log predates RemoveServer).
// It proves:
//  1. Before AddVoter re-adds the restarted node, SetFallbackPeers allows KV
//     writes and leader reads to succeed immediately without "no raft leader".
//  2. Once the leader calls AddVoter, ShutdownOnRemove=false allows the
//     restarted node to replay its own prior RemoveServer log entry without
//     shutting down its Raft instance, converge to Follower with a live leader,
//     and replicate all post-eviction KV state.
func TestE2E_KVRegistry_EvictedNodeRejoinsWithExistingDataDir(t *testing.T) {
	if testing.Short() {
		t.Skip("real multi-node evicted rejoin test")
	}
	c := NewCluster(t, 3)

	victimIdx := -1
	for i, n := range c.Nodes() {
		if !n.Raft.IsLeader() {
			victimIdx = i
			break
		}
	}
	if victimIdx < 0 {
		t.Fatalf("no follower found")
	}
	victimID := c.Node(victimIdx).ID

	// Kill victim while keeping its durable Raft DataDir intact.
	c.Kill(victimIdx)

	// Surviving leader evicts dead victim from Raft configuration and commits
	// new KV state after the removal entry.
	leader := c.WaitLeader(10 * time.Second)
	if err := leader.Raft.RemoveServer(victimID, 5*time.Second); err != nil {
		t.Fatalf("leader RemoveServer(%s): %v", victimID, err)
	}
	if _, err := leader.KV.Set("post-evict:key", []byte("after-remove")); err != nil {
		t.Fatalf("leader KV.Set after eviction: %v", err)
	}

	// Restart victim with the SAME DataDir (pre-eviction Raft config on disk).
	c.Restart(victimIdx)
	rejoined := c.Node(victimIdx)

	var survivors []raftapi.ServerID
	for i, n := range c.Nodes() {
		if i != victimIdx {
			survivors = append(survivors, n.ID)
		}
	}
	rejoined.KV.SetFallbackPeers(func() []raftapi.ServerID { return survivors })

	// 1. Even BEFORE AddVoter re-adds victim to Raft, KV writes and leader
	//    reads on the restarting node must succeed immediately via fallback peers.
	if _, err := rejoined.KV.Set("rejoin:boot:key", []byte("booted")); err != nil {
		t.Fatalf("rejoined node KV.Set before AddVoter failed: %v", err)
	}
	got, err := rejoined.KV.GetViaLeader("post-evict:key")
	if err != nil || string(got.Value) != "after-remove" {
		t.Fatalf("rejoined node GetViaLeader before AddVoter failed: got=%+v err=%v", got, err)
	}

	// 2. Leader re-adds victim via AddVoter. Victim must replay RemoveServer +
	//    AddVoter without shutting down (ShutdownOnRemove=false) and catch up.
	leader = c.WaitLeader(10 * time.Second)
	if err := leader.Raft.AddVoter(victimID, victimID, 5*time.Second); err != nil {
		t.Fatalf("leader AddVoter(%s): %v", victimID, err)
	}

	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		lid, _, lerr := rejoined.Raft.Leader()
		ent, gerr := rejoined.KV.Get("post-evict:key")
		if lerr == nil && lid != "" && rejoined.Raft.IsMember() && gerr == nil && string(ent.Value) == "after-remove" {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	lid, _, lerr := rejoined.Raft.Leader()
	ent, gerr := rejoined.KV.Get("post-evict:key")
	t.Fatalf("rejoined node failed to rejoin Raft & catch up: state=%v leader=%q (err=%v) isMember=%v post-evict=(%q, %v)",
		rejoined.Raft.State(), lid, lerr, rejoined.Raft.IsMember(), string(ent.Value), gerr)
}
