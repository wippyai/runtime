// SPDX-License-Identifier: MPL-2.0

package kv

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	raftapi "github.com/wippyai/runtime/api/cluster/raft"
	"github.com/wippyai/runtime/api/pid"
	relayapi "github.com/wippyai/runtime/api/relay"
	"github.com/wippyai/runtime/api/runtime"
	kvapi "github.com/wippyai/runtime/api/store/kv"
	"github.com/wippyai/runtime/system/relay"
	systopology "github.com/wippyai/runtime/system/topology"
	"go.uber.org/zap"
)

type observableFakeRaft struct {
	leaderID raftapi.ServerID
	changed  chan struct{}
	mu       sync.Mutex
	isLeader bool
}

func newObservableFakeRaft(leader raftapi.ServerID) *observableFakeRaft {
	return &observableFakeRaft{
		leaderID: leader,
		changed:  make(chan struct{}),
	}
}

func (f *observableFakeRaft) setLeader(id raftapi.ServerID, isLeader bool) {
	f.mu.Lock()
	f.leaderID = id
	f.isLeader = isLeader
	old := f.changed
	f.changed = make(chan struct{})
	f.mu.Unlock()
	close(old)
}

func (f *observableFakeRaft) Apply(_ []byte, _ time.Duration) (*raftapi.ApplyResponse, error) {
	return nil, raftapi.ErrNotLeader
}

func (f *observableFakeRaft) IsLeader() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.isLeader
}

func (f *observableFakeRaft) Leader() (raftapi.ServerID, raftapi.ServerAddress, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.leaderID, raftapi.ServerAddress(f.leaderID), nil
}

func (f *observableFakeRaft) Barrier(_ time.Duration) error { return nil }

func (f *observableFakeRaft) CommitIndex() uint64 { return 1 }

func (f *observableFakeRaft) ObserveLeadership() raftapi.Leadership {
	f.mu.Lock()
	defer f.mu.Unlock()
	state := raftapi.Follower
	if f.isLeader {
		state = raftapi.Leader
	}
	return raftapi.Leadership{
		State:    state,
		LeaderID: f.leaderID,
		Changed:  f.changed,
	}
}

type noopReceiver struct{}

func (noopReceiver) Send(pkg *relayapi.Package) error {
	relayapi.ReleasePackage(pkg)
	return nil
}

func TestRaftEngine_ForwardWriteAbortsPromptlyWhenLeadershipChanges(t *testing.T) {
	fsm := NewRaftFSM()
	r := newObservableFakeRaft("node-1")
	node := relay.NewNode("node-2")
	router := relay.NewRouter(node, noopReceiver{})

	eng := NewRaftEngine(r, fsm, "node-2", router, zap.NewNop())
	eng.forwardWait = 7 * time.Second
	require.NoError(t, eng.Start(context.Background()))
	t.Cleanup(func() { _ = eng.Stop(context.Background()) })

	// Shift leadership away from node-1 shortly after forwarding begins.
	go func() {
		time.Sleep(50 * time.Millisecond)
		r.setLeader("node-3", false)
	}()

	start := time.Now()
	_, err := eng.Set("k", []byte("v"))
	elapsed := time.Since(start)

	require.ErrorIs(t, err, errForwardTimeout)
	require.Less(t, elapsed, 2*time.Second, "forwarded write should not stall for full 7s after leadership moves away")
}

type uncertainLockEngine struct {
	*Service
	mu          sync.Mutex
	failSetOnce bool
	commitFirst bool
}

func (u *uncertainLockEngine) GetViaLeader(key string) (kvapi.Entry, error) {
	return u.Service.Get(key)
}

func (u *uncertainLockEngine) SetIfAbsent(key string, value []byte) (kvapi.Version, bool, error) {
	u.mu.Lock()
	fail := u.failSetOnce
	commit := u.commitFirst
	u.failSetOnce = false
	u.mu.Unlock()
	if fail {
		if commit {
			_, _, _ = u.Service.SetIfAbsent(key, value)
		}
		return 0, false, errors.New("kv: forwarded write timed out")
	}
	return u.Service.SetIfAbsent(key, value)
}

func TestLock_UncertainAcquireCommittedReconcilesAndReaps(t *testing.T) {
	ctx := context.Background()
	base := NewService("lock-uncertain", nil)
	_, err := base.Start(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = base.Stop(context.Background()) })

	eng := &uncertainLockEngine{Service: base, failSetOnce: true, commitFirst: true}
	node := relay.NewNode("node-2")
	router := relay.NewRouter(node, nil)
	topo := systopology.NewTopology(router, "node-2")
	ls := NewLockService(eng, topo, "node-2", zap.NewNop())
	require.NoError(t, node.RegisterHost(LockHostID, ls))

	holder := pid.PID{Node: "node-2", Host: "app", UniqID: "worker-1"}
	require.NoError(t, topo.Register(holder))

	acquired, err := ls.Acquire("migration", holder)
	require.NoError(t, err)
	require.True(t, acquired)

	// Exiting holder must release the reconciled lock.
	topo.Complete(holder, &runtime.Result{})
	_, held, err := ls.Holder("migration")
	require.NoError(t, err)
	require.False(t, held)
}
