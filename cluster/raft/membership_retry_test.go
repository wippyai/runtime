// SPDX-License-Identifier: MPL-2.0

package raft

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/wippyai/runtime/api/cluster"
	raftapi "github.com/wippyai/runtime/api/cluster/raft"
	"github.com/wippyai/runtime/system/eventbus"
	"go.uber.org/zap/zaptest"
)

type flakyAddVoterRaft struct {
	*fakeRaft
	failAddLeft    atomic.Int32
	failRemoveLeft atomic.Int32
	addAttempts    atomic.Int32
	removeAttempts atomic.Int32
}

func (f *flakyAddVoterRaft) AddVoter(id raftapi.ServerID, addr raftapi.ServerAddress, timeout time.Duration) error {
	f.addAttempts.Add(1)
	if f.failAddLeft.Add(-1) >= 0 {
		return errors.New("raft internode: transient rpc timeout")
	}
	return f.fakeRaft.AddVoter(id, addr, timeout)
}

func (f *flakyAddVoterRaft) RemoveServer(id raftapi.ServerID, timeout time.Duration) error {
	f.removeAttempts.Add(1)
	if f.failRemoveLeft.Add(-1) >= 0 {
		return errors.New("raft internode: transient remove timeout")
	}
	return f.fakeRaft.RemoveServer(id, timeout)
}

func TestMembershipHandler_RetriesFailedAddVoterUntilConverged(t *testing.T) {
	bus := eventbus.NewBus()
	defer bus.Stop()

	base := newFakeRaft(true, []raftapi.Server{
		{ID: "node-2", Address: "node-2", IsVoter: true},
		{ID: "node-3", Address: "node-3", IsVoter: true},
	})
	fr := &flakyAddVoterRaft{fakeRaft: base}
	fr.failAddLeft.Store(2)

	fm := &fakeMembership{
		local: mkNode("node-2", "10.0.0.2"),
		nodes: []cluster.NodeInfo{
			mkNode("node-1", "10.0.0.1"),
			mkNode("node-2", "10.0.0.2"),
			mkNode("node-3", "10.0.0.3"),
		},
	}

	h := NewMembershipHandler(fr, fm, bus, HandlerConfig{
		MaxVoters:         3,
		ReconcileDebounce: 20 * time.Millisecond,
		ReconcileTimeout:  200 * time.Millisecond,
	}, zaptest.NewLogger(t))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	require.NoError(t, h.Start(ctx))
	defer h.Stop()

	// No extra gossip events arrive after Start; the retry loop alone must
	// recover after the 2 transient AddVoter failures and promote node-1.
	require.Eventually(t, func() bool {
		servers, err := fr.GetConfiguration()
		if err != nil {
			return false
		}
		for _, srv := range servers {
			if srv.ID == "node-1" && srv.IsVoter {
				return true
			}
		}
		return false
	}, 2*time.Second, 15*time.Millisecond)

	attemptsAfterConverge := fr.addAttempts.Load()
	require.Equal(t, int32(3), attemptsAfterConverge)

	// Once converged, no further retries should fire.
	time.Sleep(100 * time.Millisecond)
	require.Equal(t, attemptsAfterConverge, fr.addAttempts.Load())
}

func TestMembershipHandler_RetriesFailedRemoveServerAndFiresOnNodeEvicted(t *testing.T) {
	bus := eventbus.NewBus()
	defer bus.Stop()

	base := newFakeRaft(true, []raftapi.Server{
		{ID: "node-1", Address: "node-1", IsVoter: true},
		{ID: "node-2", Address: "node-2", IsVoter: true},
		{ID: "node-3", Address: "node-3", IsVoter: true},
	})
	fr := &flakyAddVoterRaft{fakeRaft: base}
	fr.failRemoveLeft.Store(1)

	fm := &fakeMembership{
		local: mkNode("node-2", "10.0.0.2"),
		nodes: []cluster.NodeInfo{
			mkNode("node-2", "10.0.0.2"),
			mkNode("node-3", "10.0.0.3"),
		},
	}

	var mu sync.Mutex
	var evicted []cluster.NodeID
	h := NewMembershipHandler(fr, fm, bus, HandlerConfig{
		MaxVoters:         3,
		ReconcileDebounce: 20 * time.Millisecond,
		ReconcileTimeout:  200 * time.Millisecond,
		OnNodeEvicted: func(id cluster.NodeID) {
			mu.Lock()
			evicted = append(evicted, id)
			mu.Unlock()
		},
	}, zaptest.NewLogger(t))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	require.NoError(t, h.Start(ctx))
	defer h.Stop()

	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(evicted) == 1 && evicted[0] == "node-1"
	}, 2*time.Second, 15*time.Millisecond)
	require.Equal(t, int32(2), fr.removeAttempts.Load())
}
