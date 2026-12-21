// SPDX-License-Identifier: MPL-2.0

package kvbacked_test

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	hraft "github.com/hashicorp/raft"
	raftapi "github.com/wippyai/runtime/api/cluster/raft"
	"github.com/wippyai/runtime/api/payload"
	"github.com/wippyai/runtime/api/pid"
	relayapi "github.com/wippyai/runtime/api/relay"
	"github.com/wippyai/runtime/api/runtime"
	topapi "github.com/wippyai/runtime/api/topology"
	globalapi "github.com/wippyai/runtime/api/topology/namereg/global"
	"github.com/wippyai/runtime/cluster/raft/multiplex"
	systemkv "github.com/wippyai/runtime/system/kv"
	"github.com/wippyai/runtime/system/relay"
	systopology "github.com/wippyai/runtime/system/topology"
	"github.com/wippyai/runtime/system/topology/namereg/kvbacked"
	"go.uber.org/zap"
)

type receiverFunc func(*relayapi.Package) error

func (f receiverFunc) Send(pkg *relayapi.Package) error { return f(pkg) }

func TestConsistentNameFreeWhenExitDeliveredToMonitor(t *testing.T) {
	ctx := context.Background()
	node := relay.NewNode("node-1")
	router := relay.NewRouter(node, nil)
	topo := systopology.NewTopology(router, "node-1")
	pidReg := systopology.NewPIDRegistry()

	kvSvc := systemkv.NewService("names", nil)
	if _, err := kvSvc.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = kvSvc.Stop(context.Background()) })

	globalReg := kvbacked.NewService(kvSvc, "node-1", nil, nil)
	globalReg.SetTopology(topo)
	if err := node.RegisterHost(kvbacked.RegistryHostID, globalReg); err != nil {
		t.Fatal(err)
	}
	pidReg.SetGlobalRegistry(globalReg)
	lc := systopology.NewLifecycle(topo, pidReg, zap.NewNop())

	watcher := pid.PID{Node: "node-1", Host: "watcher", UniqID: "w1"}
	if err := topo.Register(watcher); err != nil {
		t.Fatal(err)
	}

	var onExit func(owner pid.PID)
	if err := node.RegisterHost("watcher", receiverFunc(func(pkg *relayapi.Package) error {
		defer relayapi.ReleasePackage(pkg)
		for _, msg := range pkg.Messages {
			if msg.Topic != topapi.TopicEvents {
				continue
			}
			for _, p := range msg.Payloads {
				if ev, ok := p.Data().(*topapi.ExitEvent); ok && ev.Kind == topapi.Exit && onExit != nil {
					onExit(ev.From)
				}
			}
		}
		return nil
	})); err != nil {
		t.Fatal(err)
	}

	// Topology.Complete iterates state.watchers (a Go map) in random order;
	// 64 trials trigger watcher-before-sysreg with probability 1 - 2^-64.
	for i := 0; i < 64; i++ {
		name := fmt.Sprintf("pool-%d", i)
		owner := pid.PID{Node: "node-1", Host: "app", UniqID: fmt.Sprintf("owner-%d", i)}
		successor := pid.PID{Node: "node-1", Host: "app", UniqID: fmt.Sprintf("next-%d", i)}

		if err := topo.Register(owner); err != nil {
			t.Fatal(err)
		}
		if err := topo.Monitor(watcher, owner); err != nil {
			t.Fatal(err)
		}
		if _, err := pidReg.Register(name, owner); err != nil {
			t.Fatal(err)
		}
		if _, err := globalReg.Register(ctx, name, owner); err != nil {
			t.Fatal(err)
		}

		var localErr, consistentErr, monitorErr error
		onExit = func(dead pid.PID) {
			_, localErr = pidReg.Register(name, successor)
			_, consistentErr = globalReg.Register(ctx, name, successor)
			monitorErr = topo.Monitor(watcher, dead)
		}

		lc.OnComplete(ctx, owner, &runtime.Result{})

		if localErr != nil {
			t.Fatalf("trial %d: LOCAL name still taken on EXIT: %v", i, localErr)
		}
		if consistentErr != nil {
			t.Fatalf("trial %d: CONSISTENT name still taken on EXIT (local succeeded, monitor(dead)=%v): %v (already_registered=%v)",
				i, monitorErr, consistentErr, errors.Is(consistentErr, globalapi.ErrNameAlreadyRegistered))
		}
		// Double release: when watcher runs before sysreg, sysreg's subsequent
		// EXIT delivery must not clobber successor's fresh registration.
		res, err := globalReg.Lookup(ctx, name)
		if err != nil || !res.Found || !res.PID.Equal(successor) {
			t.Fatalf("trial %d: successor registration clobbered after EXIT fanout: res=%+v err=%v", i, res, err)
		}
		pidReg.Remove(successor)
		_ = globalReg.Remove(ctx, successor)
	}
}

func TestStrongNameFreeWhenExitDeliveredToMonitor(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	node := relay.NewNode("node-1")
	router := relay.NewRouter(node, nil)
	topo := systopology.NewTopology(router, "node-1")
	pidReg := systopology.NewPIDRegistry()

	kvSvc := systemkv.NewService("names-strong", nil)
	if _, err := kvSvc.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = kvSvc.Stop(context.Background()) })

	globalReg := kvbacked.NewService(kvSvc, "node-1", nil, nil)
	globalReg.SetTopology(topo)
	globalReg.ConfigureStrong(kvbacked.StrongDeps{
		Members: func() ([]pid.NodeID, error) { return []pid.NodeID{"node-1"}, nil },
	})
	if err := globalReg.StartReconciler(ctx); err != nil {
		t.Fatal(err)
	}
	if err := node.RegisterHost(kvbacked.RegistryHostID, globalReg); err != nil {
		t.Fatal(err)
	}
	pidReg.SetGlobalRegistry(globalReg)
	lc := systopology.NewLifecycle(topo, pidReg, zap.NewNop())

	watcher := pid.PID{Node: "node-1", Host: "watcher", UniqID: "w1"}
	if err := topo.Register(watcher); err != nil {
		t.Fatal(err)
	}

	var onExit func(owner pid.PID)
	if err := node.RegisterHost("watcher", receiverFunc(func(pkg *relayapi.Package) error {
		defer relayapi.ReleasePackage(pkg)
		for _, msg := range pkg.Messages {
			if msg.Topic != topapi.TopicEvents {
				continue
			}
			for _, p := range msg.Payloads {
				if ev, ok := p.Data().(*topapi.ExitEvent); ok && ev.Kind == topapi.Exit && onExit != nil {
					onExit(ev.From)
				}
			}
		}
		return nil
	})); err != nil {
		t.Fatal(err)
	}

	// Register ONLY a STRONG name (no LOCAL name) to verify PIDRegistry.Remove
	// releases global bindings even when idToName has no local entry for owner.
	for i := 0; i < 32; i++ {
		name := fmt.Sprintf("strong-pool-%d", i)
		owner := pid.PID{Node: "node-1", Host: "app", UniqID: fmt.Sprintf("owner-%d", i)}
		successor := pid.PID{Node: "node-1", Host: "app", UniqID: fmt.Sprintf("next-%d", i)}

		if err := topo.Register(owner); err != nil {
			t.Fatal(err)
		}
		if err := topo.Monitor(watcher, owner); err != nil {
			t.Fatal(err)
		}
		out, err := globalReg.RegisterScope(ctx, name, owner, globalapi.Strong)
		if err != nil || out.State != globalapi.RegisterStateActive {
			t.Fatalf("trial %d: initial STRONG register failed: out=%+v err=%v", i, out, err)
		}

		var strongErr error
		var reservedBefore bool
		onExit = func(_ pid.PID) {
			_, reservedBefore = globalReg.IsStrongReserved(name)
			_, strongErr = globalReg.RegisterScope(ctx, name, successor, globalapi.Strong)
		}

		lc.OnComplete(ctx, owner, &runtime.Result{})

		if reservedBefore {
			t.Fatalf("trial %d: STRONG reservation still present on EXIT", i)
		}
		if strongErr != nil {
			t.Fatalf("trial %d: STRONG name still taken on EXIT: %v", i, strongErr)
		}
		res, err := globalReg.Lookup(ctx, name)
		if err != nil || !res.Found || !res.PID.Equal(successor) {
			t.Fatalf("trial %d: successor STRONG binding lost after EXIT fanout: res=%+v err=%v", i, res, err)
		}
		pidReg.Remove(successor)
	}
}

func TestExitReleaseDoesNotClobberUnregisteredOrTakenOverName(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	t.Run("unregistered_and_reregistered", func(t *testing.T) {
		node := relay.NewNode("node-1")
		router := relay.NewRouter(node, nil)
		topo := systopology.NewTopology(router, "node-1")
		pidReg := systopology.NewPIDRegistry()

		kvSvc := systemkv.NewService("unreg-test", nil)
		if _, err := kvSvc.Start(ctx); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = kvSvc.Stop(context.Background()) })

		globalReg := kvbacked.NewService(kvSvc, "node-1", nil, nil)
		globalReg.SetTopology(topo)
		globalReg.ConfigureStrong(kvbacked.StrongDeps{
			Members: func() ([]pid.NodeID, error) { return []pid.NodeID{"node-1"}, nil },
		})
		if err := globalReg.StartReconciler(ctx); err != nil {
			t.Fatal(err)
		}
		if err := node.RegisterHost(kvbacked.RegistryHostID, globalReg); err != nil {
			t.Fatal(err)
		}
		pidReg.SetGlobalRegistry(globalReg)
		lc := systopology.NewLifecycle(topo, pidReg, zap.NewNop())

		owner := pid.PID{Node: "node-1", Host: "app", UniqID: "old"}
		successor := pid.PID{Node: "node-1", Host: "app", UniqID: "new"}
		if err := topo.Register(owner); err != nil {
			t.Fatal(err)
		}
		if err := topo.Register(successor); err != nil {
			t.Fatal(err)
		}

		if _, err := globalReg.Register(ctx, "consistent", owner); err != nil {
			t.Fatal(err)
		}
		if _, err := globalReg.RegisterScope(ctx, "strong", owner, globalapi.Strong); err != nil {
			t.Fatal(err)
		}
		if removed, err := globalReg.Unregister(ctx, "consistent"); err != nil || !removed {
			t.Fatalf("unregister consistent: removed=%v err=%v", removed, err)
		}
		if removed, err := globalReg.UnregisterScope(ctx, "strong", globalapi.Strong); err != nil || !removed {
			t.Fatalf("unregister strong: removed=%v err=%v", removed, err)
		}

		if _, err := globalReg.Register(ctx, "consistent", successor); err != nil {
			t.Fatal(err)
		}
		if _, err := globalReg.RegisterScope(ctx, "strong", successor, globalapi.Strong); err != nil {
			t.Fatal(err)
		}

		lc.OnComplete(ctx, owner, &runtime.Result{})

		for _, name := range []string{"consistent", "strong"} {
			res, err := globalReg.Lookup(ctx, name)
			if err != nil || !res.Found || !res.PID.Equal(successor) {
				t.Fatalf("%s: expected successor %v to remain owner, got res=%+v err=%v", name, successor, res, err)
			}
		}
	})

	t.Run("taken_over_via_resolver", func(t *testing.T) {
		node := relay.NewNode("node-1")
		router := relay.NewRouter(node, nil)
		topo := systopology.NewTopology(router, "node-1")
		pidReg := systopology.NewPIDRegistry()

		kvSvc := systemkv.NewService("takeover-test", nil)
		if _, err := kvSvc.Start(ctx); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = kvSvc.Stop(context.Background()) })

		takeOver := func(_ string, _, incoming pid.PID) pid.PID { return incoming }
		globalReg := kvbacked.NewService(kvSvc, "node-1", takeOver, nil)
		globalReg.SetTopology(topo)
		if err := node.RegisterHost(kvbacked.RegistryHostID, globalReg); err != nil {
			t.Fatal(err)
		}
		pidReg.SetGlobalRegistry(globalReg)
		lc := systopology.NewLifecycle(topo, pidReg, zap.NewNop())

		owner := pid.PID{Node: "node-1", Host: "app", UniqID: "old"}
		successor := pid.PID{Node: "node-1", Host: "app", UniqID: "new"}
		if err := topo.Register(owner); err != nil {
			t.Fatal(err)
		}
		if _, err := globalReg.Register(ctx, "contested", owner); err != nil {
			t.Fatal(err)
		}
		if _, err := globalReg.Register(ctx, "contested", successor); err != nil {
			t.Fatal(err)
		}

		lc.OnComplete(ctx, owner, &runtime.Result{})

		res, err := globalReg.Lookup(ctx, "contested")
		if err != nil || !res.Found || !res.PID.Equal(successor) {
			t.Fatalf("expected successor %v to retain taken-over name, got res=%+v err=%v", successor, res, err)
		}
	})
}

func TestExitReleasePreservesRemoteAndNodeDownPaths(t *testing.T) {
	ctx := context.Background()
	node := relay.NewNode("node-1")
	router := relay.NewRouter(node, nil)
	topo := systopology.NewTopology(router, "node-1")
	pidReg := systopology.NewPIDRegistry()

	kvSvc := systemkv.NewService("remote-test", nil)
	if _, err := kvSvc.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = kvSvc.Stop(context.Background()) })

	globalReg := kvbacked.NewService(kvSvc, "node-1", nil, nil)
	globalReg.SetTopology(topo)
	if err := node.RegisterHost(kvbacked.RegistryHostID, globalReg); err != nil {
		t.Fatal(err)
	}
	pidReg.SetGlobalRegistry(globalReg)

	remote := pid.PID{Node: "node-2", Host: "app", UniqID: "remote-owner"}
	if _, err := globalReg.Register(ctx, "remote-svc", remote); err != nil {
		t.Fatal(err)
	}

	// Local PIDRegistry.Remove must not release a remote node's binding.
	pidReg.Remove(remote)
	res, err := globalReg.Lookup(ctx, "remote-svc")
	if err != nil || !res.Found || !res.PID.Equal(remote) {
		t.Fatalf("local PIDRegistry.Remove released remote PID's name: res=%+v err=%v", res, err)
	}

	// MonitorDown (node disconnect) must not reap a remote live owner.
	sysregPID := pid.PID{Node: "node-1", Host: kvbacked.RegistryHostID}
	downPkg := relayapi.NewPackage(remote, sysregPID, topapi.TopicEvents,
		payload.New(&topapi.ExitEvent{From: remote, Kind: topapi.MonitorDown}))
	if err := globalReg.Send(downPkg); err != nil {
		t.Fatal(err)
	}
	res, err = globalReg.Lookup(ctx, "remote-svc")
	if err != nil || !res.Found || !res.PID.Equal(remote) {
		t.Fatalf("MonitorDown released remote PID's name: res=%+v err=%v", res, err)
	}

	// Confirmed Exit delivered to sysreg still reaps the remote PID's name.
	exitPkg := relayapi.NewPackage(remote, sysregPID, topapi.TopicEvents,
		payload.New(&topapi.ExitEvent{From: remote, Kind: topapi.Exit}))
	if err := globalReg.Send(exitPkg); err != nil {
		t.Fatal(err)
	}
	res, err = globalReg.Lookup(ctx, "remote-svc")
	if err != nil || res.Found {
		t.Fatalf("confirmed Exit did not reap remote PID's name: res=%+v err=%v", res, err)
	}
}

func TestDoubleReleaseIsHarmless(t *testing.T) {
	ctx := context.Background()
	kvSvc := systemkv.NewService("double-release", nil)
	if _, err := kvSvc.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = kvSvc.Stop(context.Background()) })

	globalReg := kvbacked.NewService(kvSvc, "node-1", nil, nil)
	pidReg := systopology.NewPIDRegistry(systopology.WithGlobalRegistry(globalReg))

	owner := pid.PID{Node: "node-1", Host: "app", UniqID: "owner"}
	successor := pid.PID{Node: "node-1", Host: "app", UniqID: "successor"}
	if _, err := globalReg.Register(ctx, "shared", owner); err != nil {
		t.Fatal(err)
	}

	// First release via PIDRegistry.Remove (pre-EXIT path).
	pidReg.Remove(owner)
	if _, err := globalReg.Register(ctx, "shared", successor); err != nil {
		t.Fatalf("successor register after first release: %v", err)
	}

	// Second release via watcher path (EXIT delivered to sysreg) and direct Remove.
	sysregPID := pid.PID{Node: "node-1", Host: kvbacked.RegistryHostID}
	exitPkg := relayapi.NewPackage(owner, sysregPID, topapi.TopicEvents,
		payload.New(&topapi.ExitEvent{From: owner, Kind: topapi.Exit}))
	if err := globalReg.Send(exitPkg); err != nil {
		t.Fatal(err)
	}
	if err := globalReg.Remove(ctx, owner); err != nil {
		t.Fatal(err)
	}

	res, err := globalReg.Lookup(ctx, "shared")
	if err != nil || !res.Found || !res.PID.Equal(successor) {
		t.Fatalf("second release clobbered successor: res=%+v err=%v", res, err)
	}
}

// stubRaftSubmitter applies KV commands directly into a local RaftFSM when
// quorum is healthy and blocks until unblocked when quorum is lost.
type stubRaftSubmitter struct {
	fsm        *systemkv.RaftFSM
	blockCh    chan struct{}
	noQuorum   atomic.Bool
	applyCalls atomic.Int64
	index      atomic.Uint64
}

func (s *stubRaftSubmitter) Apply(cmd []byte, timeout time.Duration) (*raftapi.ApplyResponse, error) {
	s.applyCalls.Add(1)
	if s.noQuorum.Load() {
		select {
		case <-s.blockCh:
			return nil, raftapi.ErrNotLeader
		case <-time.After(timeout):
			return nil, context.DeadlineExceeded
		}
	}
	if len(cmd) == 0 || cmd[0] != multiplex.KVDomain {
		return nil, fmt.Errorf("unexpected domain")
	}
	idx := s.index.Add(1)
	resp := s.fsm.Apply(&hraft.Log{Index: idx, Term: 1, Data: cmd[1:]})
	return &raftapi.ApplyResponse{Index: idx, Response: resp}, nil
}

func (s *stubRaftSubmitter) IsLeader() bool { return !s.noQuorum.Load() }

func (s *stubRaftSubmitter) Leader() (raftapi.ServerID, raftapi.ServerAddress, error) {
	if s.noQuorum.Load() {
		return "", "", raftapi.ErrNotLeader
	}
	return "node-1", "node-1", nil
}

func (s *stubRaftSubmitter) Barrier(time.Duration) error { return nil }
func (s *stubRaftSubmitter) CommitIndex() uint64         { return s.index.Load() }

func TestRaftModePIDRegistryRemoveDoesNotBlockWithoutQuorum(t *testing.T) {
	ctx := context.Background()
	node := relay.NewNode("node-1")
	router := relay.NewRouter(node, nil)
	topo := systopology.NewTopology(router, "node-1")
	pidReg := systopology.NewPIDRegistry()

	fsm := systemkv.NewRaftFSM()
	submitter := &stubRaftSubmitter{fsm: fsm, blockCh: make(chan struct{})}
	t.Cleanup(func() { close(submitter.blockCh) })

	raftEngine := systemkv.NewRaftEngine(submitter, fsm, "node-1", nil, nil)
	if err := raftEngine.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = raftEngine.Stop() })

	globalReg := kvbacked.NewService(raftEngine, "node-1", nil, nil)
	globalReg.SetTopology(topo)
	if err := node.RegisterHost(kvbacked.RegistryHostID, globalReg); err != nil {
		t.Fatal(err)
	}
	pidReg.SetGlobalRegistry(globalReg)

	owner := pid.PID{Node: "node-1", Host: "app", UniqID: "raft-owner"}
	if err := topo.Register(owner); err != nil {
		t.Fatal(err)
	}
	if _, err := globalReg.Register(ctx, "raft-svc", owner); err != nil {
		t.Fatal(err)
	}

	// Simulate quorum loss: Apply would block until timeout/unblock.
	submitter.noQuorum.Store(true)
	callsBefore := submitter.applyCalls.Load()

	done := make(chan struct{})
	go func() {
		pidReg.Remove(owner)
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(200 * time.Millisecond):
		t.Fatal("PIDRegistry.Remove blocked on Raft consensus when quorum was lost")
	}
	if got := submitter.applyCalls.Load(); got != callsBefore {
		t.Fatalf("PIDRegistry.Remove proposed %d Raft writes in Raft mode, want 0", got-callsBefore)
	}

	// Restore quorum: the existing watcher path (sysreg receiving EXIT) still
	// releases the name via Raft.
	submitter.noQuorum.Store(false)
	topo.Complete(owner, &runtime.Result{})

	res, err := globalReg.Lookup(ctx, "raft-svc")
	if err != nil || res.Found {
		t.Fatalf("watcher path did not release name after quorum returned: res=%+v err=%v", res, err)
	}
}
