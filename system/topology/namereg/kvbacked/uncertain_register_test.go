// SPDX-License-Identifier: MPL-2.0

package kvbacked

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/wippyai/runtime/api/pid"
	"github.com/wippyai/runtime/api/runtime"
	kvapi "github.com/wippyai/runtime/api/store/kv"
	globalapi "github.com/wippyai/runtime/api/topology/namereg/global"
	systemkv "github.com/wippyai/runtime/system/kv"
	"github.com/wippyai/runtime/system/relay"
	systopology "github.com/wippyai/runtime/system/topology"
	"go.uber.org/zap"
)

type uncertainKVEngine struct {
	leaderReadErr  error
	*systemkv.Service
	failNextTxn    func(ops []kvapi.TxnOp) (commitFirst bool, err error)
	failDeleteLeft int
	mu             sync.Mutex
	txnCalls       atomic.Int32
}

func (u *uncertainKVEngine) GetViaLeader(key string) (kvapi.Entry, error) {
	u.mu.Lock()
	err := u.leaderReadErr
	u.mu.Unlock()
	if err != nil {
		return kvapi.Entry{}, err
	}
	return u.Service.Get(key)
}

func (u *uncertainKVEngine) Txn(ops []kvapi.TxnOp) (bool, error) {
	u.txnCalls.Add(1)
	u.mu.Lock()
	fn := u.failNextTxn
	u.failNextTxn = nil
	failDel := u.failDeleteLeft
	isDelete := false
	for _, op := range ops {
		if op.Kind == kvapi.TxnDelete {
			isDelete = true
			break
		}
	}
	if isDelete && failDel > 0 {
		u.failDeleteLeft--
		u.mu.Unlock()
		return false, errors.New("kv: transient election error")
	}
	u.mu.Unlock()

	if fn != nil {
		commitFirst, err := fn(ops)
		if commitFirst {
			_, _ = u.Service.Txn(ops)
		}
		return false, err
	}
	return u.Service.Txn(ops)
}

func newUncertainHarness(t *testing.T) (*Service, *uncertainKVEngine, *systopology.Topology, *systopology.Lifecycle) {
	t.Helper()
	ctx := context.Background()
	baseKV := systemkv.NewService("uncertain-kv", nil)
	_, err := baseKV.Start(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = baseKV.Stop(context.Background()) })

	eng := &uncertainKVEngine{Service: baseKV}
	node := relay.NewNode("node-2")
	router := relay.NewRouter(node, nil)
	topo := systopology.NewTopology(router, "node-2")
	pidReg := systopology.NewPIDRegistry()

	svc := NewService(eng, "node-2", nil, zap.NewNop())
	svc.SetIncarnation(42)
	svc.SetTopology(topo)
	require.NoError(t, node.RegisterHost(RegistryHostID, svc))
	pidReg.SetGlobalRegistry(svc)
	lc := systopology.NewLifecycle(topo, pidReg, zap.NewNop())
	return svc, eng, topo, lc
}

func TestRegisterConsistent_UncertainWriteCommittedRecoversWithoutOrphan(t *testing.T) {
	svc, eng, topo, lc := newUncertainHarness(t)
	ctx := context.Background()

	owner := pid.PID{Node: "node-2", Host: "app", UniqID: "overseer-1"}
	require.NoError(t, topo.Register(owner))

	// Simulate forwarded write committing on old leader before leader dies and
	// follower times out waiting for kv.forward.resp.
	eng.mu.Lock()
	eng.failNextTxn = func(_ []kvapi.TxnOp) (bool, error) {
		return true, errors.New("kv: forwarded write timed out")
	}
	eng.mu.Unlock()

	out, err := svc.RegisterScope(ctx, "dataflow.overseer", owner, globalapi.Consistent)
	require.NoError(t, err)
	require.Equal(t, globalapi.RegisterStateActive, out.State)
	require.True(t, out.PID.Equal(owner))

	// Owner exit must cleanly reap the reconciled binding.
	lc.OnComplete(ctx, owner, &runtime.Result{})
	res, err := svc.Lookup(ctx, "dataflow.overseer")
	require.NoError(t, err)
	require.False(t, res.Found, "reconciled binding must be reaped when owner exits")
}

func TestRegisterConsistent_UncertainWriteUncommittedRetriesAndSucceeds(t *testing.T) {
	svc, eng, topo, _ := newUncertainHarness(t)
	ctx := context.Background()

	owner := pid.PID{Node: "node-2", Host: "app", UniqID: "overseer-2"}
	require.NoError(t, topo.Register(owner))

	eng.mu.Lock()
	eng.failNextTxn = func(_ []kvapi.TxnOp) (bool, error) {
		return false, errors.New("kv: forwarded write timed out")
	}
	eng.mu.Unlock()

	out, err := svc.RegisterScope(ctx, "dataflow.overseer", owner, globalapi.Consistent)
	require.NoError(t, err)
	require.Equal(t, globalapi.RegisterStateActive, out.State)
	require.True(t, out.PID.Equal(owner))
	require.Equal(t, int32(2), eng.txnCalls.Load())
}

func TestRegisterConsistent_UncertainWriteUnavailableStillReapsOnExit(t *testing.T) {
	svc, eng, topo, lc := newUncertainHarness(t)
	ctx := context.Background()

	owner := pid.PID{Node: "node-2", Host: "app", UniqID: "overseer-crash"}
	require.NoError(t, topo.Register(owner))

	// Both Txn (after committing!) and follow-up leader read fail transiently,
	// forcing the caller to error out and exit; delete also fails twice during
	// the election window before Raft recovers.
	eng.mu.Lock()
	eng.failNextTxn = func(_ []kvapi.TxnOp) (bool, error) {
		return true, errors.New("kv: forwarded write timed out")
	}
	eng.leaderReadErr = errors.New("kv: no raft leader for forwarded write")
	eng.failDeleteLeft = 2
	eng.mu.Unlock()

	_, err := svc.RegisterScope(ctx, "dataflow.overseer", owner, globalapi.Consistent)
	require.Error(t, err)

	// Caller crashes and exits while leader is still briefly unavailable.
	lc.OnComplete(ctx, owner, &runtime.Result{Error: errors.New("caller crashed")})

	// Cluster recovers leadership; background reap retry must clear the zombie.
	eng.mu.Lock()
	eng.leaderReadErr = nil
	eng.mu.Unlock()

	require.Eventually(t, func() bool {
		res, lerr := svc.Lookup(ctx, "dataflow.overseer")
		return lerr == nil && !res.Found
	}, 5*time.Second, 25*time.Millisecond, "dead PID binding must be reaped once Raft recovers")
}

func TestRegisterConsistent_ContestedFastPathSkipsRaftTxnWrite(t *testing.T) {
	svc, eng, topo, _ := newUncertainHarness(t)
	ctx := context.Background()

	owner := pid.PID{Node: "node-2", Host: "app", UniqID: "owner-1"}
	standby := pid.PID{Node: "node-2", Host: "app", UniqID: "standby-1"}
	require.NoError(t, topo.Register(owner))
	require.NoError(t, topo.Register(standby))

	_, err := svc.RegisterScope(ctx, "wippy.relay:central", owner, globalapi.Consistent)
	require.NoError(t, err)
	before := eng.txnCalls.Load()

	for i := 0; i < 10; i++ {
		out, rerr := svc.RegisterScope(ctx, "wippy.relay:central", standby, globalapi.Consistent)
		require.ErrorIs(t, rerr, globalapi.ErrNameAlreadyRegistered)
		require.True(t, out.ExistingPID.Equal(owner))
	}
	require.Equal(t, before, eng.txnCalls.Load(), "contested standby register must not append failed Raft Txn entries")
}
