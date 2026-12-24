// SPDX-License-Identifier: MPL-2.0

package kv

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	raftapi "github.com/wippyai/runtime/api/cluster/raft"
	apierror "github.com/wippyai/runtime/api/error"
)

func TestRaftEngine_ErrToKindMapsNoLeaderToRetryableNotLeader(t *testing.T) {
	for _, err := range []error{raftapi.ErrNotLeader, raftapi.ErrNoLeader, errNoForwardLeader} {
		kind, msg := errToKind(err)
		require.Equal(t, errNotLeaderCode, kind)
		require.Empty(t, msg)
		require.ErrorIs(t, kindToErr(kind, msg), errForwardNotLeader)
	}

	var apiErr apierror.Error
	require.True(t, errors.As(errNoForwardLeader, &apiErr))
	require.Equal(t, apierror.Unavailable, apiErr.Kind())
	require.Equal(t, apierror.True, apiErr.Retryable())
}

type blindFallbackRaft struct {
	*fakeRaft
}

func (*blindFallbackRaft) Leader() (raftapi.ServerID, raftapi.ServerAddress, error) {
	return "", "", raftapi.ErrNoLeader
}

// TestRaftEngine_FallbackForwardSkipsPeerWithoutLeaderAndSucceedsOnLivePeer
// proves that when a rejoining node's first fallback peer cannot resolve a
// leader, that peer promptly rejects with retryable errNotLeaderCode instead of
// encoding errOther or timing out the origin, allowing tryFallbackForward to
// continue to the next live peer and commit cleanly.
func TestRaftEngine_FallbackForwardSkipsPeerWithoutLeaderAndSucceedsOnLivePeer(t *testing.T) {
	router := &routerTo{}

	leaderFSM := NewRaftFSM()
	leaderRaft := &fakeRaft{fsm: leaderFSM, leader: true, leaderID: "node-3"}
	leaderEng := NewRaftEngine(leaderRaft, leaderFSM, "node-3", router, nil)
	leaderEng.forwardWait = 400 * time.Millisecond

	blindFSM := NewRaftFSM()
	blindRaft := &blindFallbackRaft{fakeRaft: &fakeRaft{fsm: blindFSM, leader: false}}
	blindEng := NewRaftEngine(blindRaft, blindFSM, "node-2", router, nil)
	blindEng.forwardWait = 400 * time.Millisecond

	rejoinFSM := NewRaftFSM()
	rejoinRaft := &blindFallbackRaft{fakeRaft: &fakeRaft{fsm: rejoinFSM, leader: false}}
	rejoinEng := NewRaftEngine(rejoinRaft, rejoinFSM, "node-1", router, nil)
	rejoinEng.forwardWait = 600 * time.Millisecond
	rejoinEng.SetFallbackPeers(func() []raftapi.ServerID {
		return []raftapi.ServerID{"node-2", "node-3"}
	})

	router.engines = map[string]*RaftEngine{
		"node-1": rejoinEng,
		"node-2": blindEng,
		"node-3": leaderEng,
	}

	ctx := context.Background()
	for _, e := range []*RaftEngine{leaderEng, blindEng, rejoinEng} {
		require.NoError(t, e.Start(ctx))
		eng := e
		t.Cleanup(func() { _ = eng.Stop() })
	}

	ver, err := rejoinEng.Set("rejoin-key", []byte("ok"))
	require.NoError(t, err)
	require.NotZero(t, ver)

	got, err := rejoinEng.GetViaLeader("rejoin-key")
	require.NoError(t, err)
	require.Equal(t, "ok", string(got.Value))
}
