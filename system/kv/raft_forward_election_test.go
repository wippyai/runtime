// SPDX-License-Identifier: MPL-2.0

package kv

import (
	"context"
	"sync"
	"testing"
	"time"

	hraft "github.com/hashicorp/raft"
	raftapi "github.com/wippyai/runtime/api/cluster/raft"
)

type electingRaft struct {
	fsm      *RaftFSM
	changed  chan struct{}
	leaderID raftapi.ServerID
	index    uint64
	mu       sync.Mutex
	leader   bool
}

func newElectingRaft(fsm *RaftFSM) *electingRaft {
	return &electingRaft{fsm: fsm, changed: make(chan struct{})}
}

func (r *electingRaft) elect(leaderID raftapi.ServerID, isSelf bool) {
	r.mu.Lock()
	r.leaderID = leaderID
	r.leader = isSelf
	close(r.changed)
	r.changed = make(chan struct{})
	r.mu.Unlock()
}

func (r *electingRaft) IsLeader() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.leader
}

func (r *electingRaft) Leader() (raftapi.ServerID, raftapi.ServerAddress, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.leaderID, r.leaderID, nil
}

func (r *electingRaft) ObserveLeadership() raftapi.Leadership {
	r.mu.Lock()
	defer r.mu.Unlock()
	return raftapi.Leadership{LeaderID: r.leaderID, Changed: r.changed}
}

func (r *electingRaft) Apply(cmd []byte, _ time.Duration) (*raftapi.ApplyResponse, error) {
	r.mu.Lock()
	isLeader := r.leader
	r.index++
	idx := r.index
	r.mu.Unlock()
	if !isLeader {
		return nil, raftapi.ErrNotLeader
	}
	res := r.fsm.Apply(&hraft.Log{Data: cmd[1:], Index: idx})
	return &raftapi.ApplyResponse{Response: res}, nil
}

func (r *electingRaft) Barrier(time.Duration) error { return nil }
func (r *electingRaft) CommitIndex() uint64         { return 1 }

// TestRaftEngine_ForwardWaitsThroughColdBootElection proves that a KV write or
// read arriving while no Raft leader is elected yet (e.g. concurrent 3-node
// cold boot taking >150ms to elect a leader) waits on ObserveLeadership and
// succeeds immediately once the leader is elected instead of failing with
// "kv: no raft leader for forwarded write".
func TestRaftEngine_ForwardWaitsThroughColdBootElection(t *testing.T) {
	router := &routerTo{engines: map[string]*RaftEngine{}}

	leaderFSM := NewRaftFSM()
	leaderRaft := newElectingRaft(leaderFSM)
	leaderEng := NewRaftEngine(leaderRaft, leaderFSM, "node-a", router, nil)
	leaderEng.forwardWait = 3 * time.Second

	followerFSM := NewRaftFSM()
	followerRaft := newElectingRaft(followerFSM)
	followerEng := NewRaftEngine(followerRaft, followerFSM, "node-b", router, nil)
	followerEng.forwardWait = 3 * time.Second

	router.engines["node-a"] = leaderEng
	router.engines["node-b"] = followerEng

	if err := leaderEng.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = leaderEng.Stop() })
	if err := followerEng.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = followerEng.Stop() })

	// Elect node-a after 400ms (well past the old 3*50ms=150ms retry ceiling).
	go func() {
		time.Sleep(400 * time.Millisecond)
		leaderRaft.elect("node-a", true)
		followerRaft.elect("node-a", false)
	}()

	// Write issued on follower while leader is still "" must succeed once node-a wins.
	v, err := followerEng.Set("boot:migration_lock", []byte("ready"))
	if err != nil || v == 0 {
		t.Fatalf("follower write during election window failed: v=%d err=%v", v, err)
	}
	got, err := followerEng.GetViaLeader("boot:migration_lock")
	if err != nil || string(got.Value) != "ready" {
		t.Fatalf("forwarded read after election failed: got=%+v err=%v", got, err)
	}
}

// TestRaftEngine_LocalNodeBecomesLeaderDuringElectionWait proves that if the
// local node itself wins the election while waiting in forwardToLeaderHop, it
// applies locally without deadlocking or looping.
func TestRaftEngine_LocalNodeBecomesLeaderDuringElectionWait(t *testing.T) {
	router := &routerTo{engines: map[string]*RaftEngine{}}
	fsm := NewRaftFSM()
	rn := newElectingRaft(fsm)
	eng := NewRaftEngine(rn, fsm, "node-self", router, nil)
	eng.forwardWait = 3 * time.Second
	router.engines["node-self"] = eng

	if err := eng.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = eng.Stop() })

	go func() {
		time.Sleep(350 * time.Millisecond)
		rn.elect("node-self", true)
	}()

	v, err := eng.Set("self:key", []byte("won"))
	if err != nil || v == 0 {
		t.Fatalf("self-elected leader write failed: v=%d err=%v", v, err)
	}
}

// TestRaftEngine_FallbackPeersForwardWriteAndReadWhenLocalLeaderUnknown proves
// that a rejoining or non-member node whose local Raft instance has no leader
// yet (before AddVoter lands) still forwards writes and reads through
// gossip-derived fallback peers (including 2-hop via a follower to the leader).
func TestRaftEngine_FallbackPeersForwardWriteAndReadWhenLocalLeaderUnknown(t *testing.T) {
	router := &routerTo{engines: map[string]*RaftEngine{}}

	leaderFSM := NewRaftFSM()
	leaderRaft := newElectingRaft(leaderFSM)
	leaderRaft.elect("node-3", true)
	leaderEng := NewRaftEngine(leaderRaft, leaderFSM, "node-3", router, nil)
	leaderEng.forwardWait = 3 * time.Second

	peerFSM := NewRaftFSM()
	peerRaft := newElectingRaft(peerFSM)
	peerRaft.elect("node-3", false)
	peerEng := NewRaftEngine(peerRaft, peerFSM, "node-2", router, nil)
	peerEng.forwardWait = 3 * time.Second

	// Rejoining node-1 has NO local Raft leader yet (evicted & waiting for AddVoter).
	rejoinFSM := NewRaftFSM()
	rejoinRaft := newElectingRaft(rejoinFSM)
	rejoinEng := NewRaftEngine(rejoinRaft, rejoinFSM, "node-1", router, nil)
	rejoinEng.forwardWait = 3 * time.Second
	rejoinEng.SetFallbackPeers(func() []raftapi.ServerID {
		return []raftapi.ServerID{"node-2", "node-3"}
	})

	router.engines["node-1"] = rejoinEng
	router.engines["node-2"] = peerEng
	router.engines["node-3"] = leaderEng

	for _, e := range []*RaftEngine{leaderEng, peerEng, rejoinEng} {
		if err := e.Start(context.Background()); err != nil {
			t.Fatal(err)
		}
		eng := e
		t.Cleanup(func() { _ = eng.Stop() })
	}

	// Write via 2-hop fallback (node-1 -> follower node-2 -> leader node-3).
	v, err := rejoinEng.Set("rejoin:boot", []byte("ok"))
	if err != nil || v == 0 {
		t.Fatalf("rejoining node write via fallback peer failed: v=%d err=%v", v, err)
	}
	got, err := rejoinEng.GetViaLeader("rejoin:boot")
	if err != nil || string(got.Value) != "ok" {
		t.Fatalf("rejoining node GetViaLeader via fallback peer failed: got=%+v err=%v", got, err)
	}
}
