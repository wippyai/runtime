// SPDX-License-Identifier: MPL-2.0

package eventual

import (
	"fmt"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
)

type temporarilyAlone struct{}

func (temporarilyAlone) AlivePeers() []string { return nil }

func TestStandaloneChurnReclaimsNames(t *testing.T) {
	s := NewService(Config{LocalNodeID: "local", Standalone: true})
	defer s.Stop()
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	for i := range 10000 {
		name := fmt.Sprintf("worker-%d", i)
		p := makePID("local", "h", name)
		_, err := s.Register(name, p)
		require.NoError(t, err)
		if i%2 == 0 {
			s.ReleasePID(p)
		} else {
			require.True(t, s.Unregister(name))
		}
	}
	runtime.GC()
	runtime.ReadMemStats(&after)
	t.Logf("10k exits: tombstones=%d pending=%d heap delta=%d", s.state.TombstoneCount(), s.queue.Depth(), int64(after.HeapAlloc)-int64(before.HeapAlloc))
	require.Zero(t, s.state.TombstoneCount())
	require.Zero(t, s.state.LiveCount())
	require.Zero(t, s.state.nodeRefs[s.state.localNode])
	require.Zero(t, s.queue.Depth())
	require.Empty(t, s.ownedByPID)
	require.Empty(t, s.owned)
	for i := range s.state.shards {
		require.Empty(t, s.state.shards[i].entries)
	}
}

func TestPeerIsolationStillReplicatesDeletes(t *testing.T) {
	for _, cfg := range []Config{{LocalNodeID: "local"}, {LocalNodeID: "local", Standalone: true, Peers: temporarilyAlone{}}} {
		s := NewService(cfg)
		_, err := s.Register("name", makePID("local", "h", "1"))
		require.NoError(t, err)
		require.True(t, s.Unregister("name"))
		s.gc.runOnce()
		require.Equal(t, int64(1), s.state.TombstoneCount())
		require.Equal(t, 2, s.queue.Depth())
		require.NoError(t, s.Stop())
	}
}

func TestBroadcastDrainClearsStaleEntries(t *testing.T) {
	s := NewState("local")
	q := NewBroadcastQueue("local", 4, s.NodeString)
	e, _ := reg(s, "name", makePID("local", "h", "1"), 1)
	require.True(t, q.Push(e))
	slots := q.pending
	require.NotEmpty(t, q.Drain(0, 4096))
	require.Zero(t, q.Depth())
	require.Nil(t, slots[0])
}
