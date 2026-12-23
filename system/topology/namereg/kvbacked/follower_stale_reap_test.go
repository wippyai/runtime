// SPDX-License-Identifier: MPL-2.0

package kvbacked

import (
	"context"
	"testing"

	"github.com/wippyai/runtime/api/pid"
	"github.com/wippyai/runtime/api/runtime"
	kvapi "github.com/wippyai/runtime/api/store/kv"
	globalapi "github.com/wippyai/runtime/api/topology/namereg/global"
	systemkv "github.com/wippyai/runtime/system/kv"
	"github.com/wippyai/runtime/system/relay"
	systopology "github.com/wippyai/runtime/system/topology"
)

// staleFollowerEngine simulates a Raft follower whose local FSM replica lags
// behind the leader: writes (Txn) and leader reads (GetViaLeader) hit leader,
// while local Get and Scan read the empty stale local replica.
type staleFollowerEngine struct {
	kvapi.Engine
	local  kvapi.Engine
	leader kvapi.Engine
}

func (e *staleFollowerEngine) Get(key string) (kvapi.Entry, error) {
	return e.local.Get(key)
}

func (e *staleFollowerEngine) Scan(prefix string, fn func(kvapi.Entry) bool) error {
	return e.local.Scan(prefix, fn)
}

func (e *staleFollowerEngine) GetViaLeader(key string) (kvapi.Entry, error) {
	return e.leader.Get(key)
}

func (e *staleFollowerEngine) Txn(ops []kvapi.TxnOp) (bool, error) {
	return e.leader.Txn(ops)
}

func newStaleFollowerPair(t *testing.T) (*staleFollowerEngine, kvapi.Engine) {
	t.Helper()
	leader := systemkv.NewService("leader", nil)
	if _, err := leader.Start(context.Background()); err != nil {
		t.Fatalf("start leader kv: %v", err)
	}
	t.Cleanup(func() { _ = leader.Stop(context.Background()) })

	local := systemkv.NewService("stale-follower", nil)
	if _, err := local.Start(context.Background()); err != nil {
		t.Fatalf("start local kv: %v", err)
	}
	t.Cleanup(func() { _ = local.Stop(context.Background()) })

	return &staleFollowerEngine{Engine: leader, local: local, leader: leader}, leader
}

func TestUnregisterIfOwner_SucceedsWhenLocalReplicaIsStale(t *testing.T) {
	ctx := context.Background()
	eng, leader := newStaleFollowerPair(t)
	followerSvc := NewService(eng, "node-1", nil, nil)
	leaderSvc := NewService(leader, "node-2", nil, nil)

	owner := pid.PID{Node: "node-1", Host: "fn#lua.1", UniqID: "0x00007"}
	other := pid.PID{Node: "node-1", Host: "fn#lua.2", UniqID: "0x00008"}

	if _, err := followerSvc.Register(ctx, "kickside.core.lifecycle:convergence", owner); err != nil {
		t.Fatalf("register on follower: %v", err)
	}
	// Confirm follower local replica is still stale (missing the key).
	if res, err := followerSvc.Lookup(ctx, "kickside.core.lifecycle:convergence"); err != nil || res.Found {
		t.Fatalf("expected stale follower Lookup miss, got res=%+v err=%v", res, err)
	}

	// Non-owner must not unregister.
	removed, err := followerSvc.UnregisterIfOwner(ctx, "kickside.core.lifecycle:convergence", other, globalapi.Consistent)
	if err != nil || removed {
		t.Fatalf("non-owner unregister must fail: removed=%v err=%v", removed, err)
	}

	// Owner must unregister cleanly via leader read even while local replica lags.
	removed, err = followerSvc.UnregisterIfOwner(ctx, "kickside.core.lifecycle:convergence", owner, globalapi.Consistent)
	if err != nil || !removed {
		t.Fatalf("owner UnregisterIfOwner on stale follower failed: removed=%v err=%v", removed, err)
	}

	res, err := leaderSvc.Lookup(ctx, "kickside.core.lifecycle:convergence")
	if err != nil || res.Found {
		t.Fatalf("expected name removed on leader, got res=%+v err=%v", res, err)
	}
}

func TestRemove_ReapsLocallyRegisteredNameWhenLocalScanIsStale(t *testing.T) {
	ctx := context.Background()
	eng, leader := newStaleFollowerPair(t)

	node := relay.NewNode("node-1")
	router := relay.NewRouter(node, nil)
	topo := systopology.NewTopology(router, "node-1")

	followerSvc := NewService(eng, "node-1", nil, nil)
	followerSvc.SetTopology(topo)
	if err := node.RegisterHost(RegistryHostID, followerSvc); err != nil {
		t.Fatalf("register sysreg host: %v", err)
	}
	leaderSvc := NewService(leader, "node-2", nil, nil)

	owner := pid.PID{Node: "node-1", Host: "kickside.core.lifecycle:migrations_applied#lua.283", UniqID: "0x00007"}
	if err := topo.Register(owner); err != nil {
		t.Fatalf("topo register: %v", err)
	}
	if _, err := followerSvc.Register(ctx, "kickside.core.lifecycle:convergence", owner); err != nil {
		t.Fatalf("register on follower: %v", err)
	}

	// Local replica has not yet applied the Raft entry.
	if res, err := followerSvc.Lookup(ctx, "kickside.core.lifecycle:convergence"); err != nil || res.Found {
		t.Fatalf("expected stale follower Lookup miss, got res=%+v err=%v", res, err)
	}
	// Process exits immediately on follower before local FSM catches up.
	topo.Complete(owner, &runtime.Result{})

	// Leader must no longer hold the binding.
	res, err := leaderSvc.Lookup(ctx, "kickside.core.lifecycle:convergence")
	if err != nil || res.Found {
		t.Fatalf("expected name reaped on leader after follower process exit, got res=%+v err=%v", res, err)
	}
}

func TestSwapOwner_MonitorsAndReapsNewOwner(t *testing.T) {
	ctx := context.Background()
	eng, leader := newStaleFollowerPair(t)

	node := relay.NewNode("node-1")
	router := relay.NewRouter(node, nil)
	topo := systopology.NewTopology(router, "node-1")

	takeOver := func(_ string, _, incoming pid.PID) pid.PID { return incoming }
	followerSvc := NewService(eng, "node-1", takeOver, nil)
	followerSvc.SetTopology(topo)
	if err := node.RegisterHost(RegistryHostID, followerSvc); err != nil {
		t.Fatalf("register sysreg host: %v", err)
	}
	leaderSvc := NewService(leader, "node-2", nil, nil)

	first := pid.PID{Node: "node-2", Host: "app", UniqID: "first"}
	second := pid.PID{Node: "node-1", Host: "app", UniqID: "second"}
	if _, err := leaderSvc.Register(ctx, "contested", first); err != nil {
		t.Fatalf("register first: %v", err)
	}
	if err := topo.Register(second); err != nil {
		t.Fatalf("topo register second: %v", err)
	}
	if _, err := followerSvc.Register(ctx, "contested", second); err != nil {
		t.Fatalf("swap to second: %v", err)
	}

	topo.Complete(second, &runtime.Result{})

	res, err := leaderSvc.Lookup(ctx, "contested")
	if err != nil || res.Found {
		t.Fatalf("expected swapped owner reaped on exit, got res=%+v err=%v", res, err)
	}
}
