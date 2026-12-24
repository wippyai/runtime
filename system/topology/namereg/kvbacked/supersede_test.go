// SPDX-License-Identifier: MPL-2.0

package kvbacked

import (
	"context"
	"testing"

	"github.com/wippyai/runtime/api/pid"
	globalapi "github.com/wippyai/runtime/api/topology/namereg/global"
	systemkv "github.com/wippyai/runtime/system/kv"
)

func TestSupersedeNode_ReapsPriorIncarnationAndPreservesLive(t *testing.T) {
	engine := systemkv.NewService("supersede", nil)
	if _, err := engine.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = engine.Stop(context.Background()) })

	// Incarnation 100 on node-1 registers stale-svc.
	n1Old := NewService(engine, "node-1", nil, nil)
	n1Old.SetIncarnation(100)
	oldPID := pid.PID{Node: "node-1", Host: "proc", UniqID: "old-1"}
	if _, err := n1Old.Register(context.Background(), "stale-svc", oldPID); err != nil {
		t.Fatal(err)
	}

	// Peer node-2 registers peer-svc (must never be touched by node-1 supersede).
	n2 := NewService(engine, "node-2", nil, nil)
	n2.SetIncarnation(50)
	peerPID := pid.PID{Node: "node-2", Host: "proc", UniqID: "peer-1"}
	if _, err := n2.Register(context.Background(), "peer-svc", peerPID); err != nil {
		t.Fatal(err)
	}

	// Incarnation 200 on node-1 restarts and registers live-svc BEFORE supersede runs.
	n1New := NewService(engine, "node-1", nil, nil)
	n1New.SetIncarnation(200)
	newPID := pid.PID{Node: "node-1", Host: "proc", UniqID: "new-1"}
	if _, err := n1New.Register(context.Background(), "live-svc", newPID); err != nil {
		t.Fatal(err)
	}

	// Zero liveIncarnation is a safe no-op.
	if err := n2.SupersedeNode(context.Background(), "node-1", 0); err != nil {
		t.Fatal(err)
	}
	if res, err := n2.Lookup(context.Background(), "stale-svc"); err != nil || !res.Found {
		t.Fatalf("zero incarnation must not reap bindings: res=%+v err=%v", res, err)
	}

	// Superseding node-1 at incarnation 200 reaps inc=100 while preserving inc=200 and node-2.
	if err := n2.SupersedeNode(context.Background(), "node-1", 200); err != nil {
		t.Fatal(err)
	}
	if res, err := n2.Lookup(context.Background(), "stale-svc"); err != nil || res.Found {
		t.Fatalf("prior incarnation binding must be reaped: res=%+v err=%v", res, err)
	}
	if res, err := n2.Lookup(context.Background(), "live-svc"); err != nil || !res.Found || !res.PID.Equal(newPID) {
		t.Fatalf("live incarnation binding must survive supersede: res=%+v err=%v", res, err)
	}
	if res, err := n2.Lookup(context.Background(), "peer-svc"); err != nil || !res.Found || !res.PID.Equal(peerPID) {
		t.Fatalf("peer node binding must survive supersede: res=%+v err=%v", res, err)
	}

	// Survivor can now cleanly claim the previously deadlocked name.
	claimPID := pid.PID{Node: "node-2", Host: "proc", UniqID: "claim-1"}
	if _, err := n2.RegisterScope(context.Background(), "stale-svc", claimPID, globalapi.Consistent); err != nil {
		t.Fatalf("claiming reaped name must succeed: %v", err)
	}
}

func TestSupersedeNode_ReapsUnstampedBindingsAndPreservesSameIncarnation(t *testing.T) {
	engine := systemkv.NewService("supersede-unstamped", nil)
	if _, err := engine.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = engine.Stop(context.Background()) })

	// Legacy/unstamped registration (incarnation 0) on node-1.
	n1Unstamped := NewService(engine, "node-1", nil, nil)
	oldPID := pid.PID{Node: "node-1", Host: "proc", UniqID: "legacy"}
	if _, err := n1Unstamped.Register(context.Background(), "legacy-svc", oldPID); err != nil {
		t.Fatal(err)
	}

	// Superseding with incarnation 300 reaps unstamped binding.
	if err := n1Unstamped.SupersedeNode(context.Background(), "node-1", 300); err != nil {
		t.Fatal(err)
	}
	if res, err := n1Unstamped.Lookup(context.Background(), "legacy-svc"); err != nil || res.Found {
		t.Fatalf("unstamped binding must be reaped when live incarnation is known: res=%+v err=%v", res, err)
	}

	// Re-register with incarnation 300, then supersede with SAME incarnation 300 -> must be no-op.
	n1Live := NewService(engine, "node-1", nil, nil)
	n1Live.SetIncarnation(300)
	if _, err := n1Live.Register(context.Background(), "legacy-svc", oldPID); err != nil {
		t.Fatal(err)
	}
	if err := n1Live.SupersedeNode(context.Background(), "node-1", 300); err != nil {
		t.Fatal(err)
	}
	if res, err := n1Live.Lookup(context.Background(), "legacy-svc"); err != nil || !res.Found || !res.PID.Equal(oldPID) {
		t.Fatalf("same incarnation must not reap live binding: res=%+v err=%v", res, err)
	}
}
