// SPDX-License-Identifier: MPL-2.0

package internode

import (
	"errors"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/wippyai/runtime/api/cluster"
	"github.com/wippyai/runtime/api/payload"
	"github.com/wippyai/runtime/api/pid"
	"github.com/wippyai/runtime/api/relay"
	"github.com/wippyai/runtime/system/eventbus"
	"go.uber.org/zap"
)

// TestServiceSendOwnershipMatchesTransactionalContract reproduces the
// sync.Pool double-release bug where internode.(*Service).Send released pkg
// unconditionally before SendToNode/Encode returned an error. Callers following
// the relay ownership contract then released pkg a second time on error,
// corrupting relay.packagePool and causing nil msg dereferences in unrelated
// receivers (such as kvbacked.(*Service).Send).
func TestServiceSendOwnershipMatchesTransactionalContract(t *testing.T) {
	t.Run("send_error_preserves_caller_ownership", func(t *testing.T) {
		connMan := newMockConnectionManager()
		connMan.sendError = NewNodeUnavailableError("node-1", ErrNodeNotManaged)
		codec := &mockCodec{encoded: []byte("wire")}
		svc := NewService(zap.NewNop(), connMan, codec, nil, ignoreSessionEnd, eventbus.NewBus(), &mockMembership{
			localNode: cluster.NodeInfo{ID: "node-3"},
		})

		probe := &deliveryReleaseProbe{}
		pkg := relay.NewServicePackage("node-3", "storekv", "node-1", "storekv", "kv.forward.req", payload.New([]byte("cmd")))
		pkg.Messages[0].SetRetentionLease(probe)

		err := svc.Send(pkg)
		require.Error(t, err)
		require.Zero(t, probe.releases, "failed Send must not release caller-owned package")
		require.Len(t, pkg.Messages, 1)
		require.NotNil(t, pkg.Messages[0])
		require.Equal(t, "kv.forward.req", pkg.Messages[0].Topic)

		relay.ReleasePackage(pkg)
		require.Equal(t, 1, probe.releases, "caller release after failed Send must release exactly once")
	})

	t.Run("encode_error_preserves_caller_ownership", func(t *testing.T) {
		connMan := newMockConnectionManager()
		codec := &mockCodec{encodeError: errors.New("encode boom")}
		svc := NewService(zap.NewNop(), connMan, codec, nil, ignoreSessionEnd, eventbus.NewBus(), &mockMembership{
			localNode: cluster.NodeInfo{ID: "node-3"},
		})

		probe := &deliveryReleaseProbe{}
		pkg := relay.NewServicePackage("node-3", "storekv", "node-1", "storekv", "kv.forward.req", payload.New([]byte("cmd")))
		pkg.Messages[0].SetRetentionLease(probe)

		err := svc.Send(pkg)
		require.Error(t, err)
		require.Zero(t, probe.releases, "encode failure must not release caller-owned package")
		require.Len(t, pkg.Messages, 1)
		require.NotNil(t, pkg.Messages[0])

		relay.ReleasePackage(pkg)
		require.Equal(t, 1, probe.releases)
	})

	t.Run("successful_send_transfers_ownership_and_releases_once", func(t *testing.T) {
		connMan := newMockConnectionManager()
		codec := &mockCodec{encoded: []byte("wire")}
		svc := NewService(zap.NewNop(), connMan, codec, nil, ignoreSessionEnd, eventbus.NewBus(), &mockMembership{
			localNode: cluster.NodeInfo{ID: "node-3"},
		})

		probe := &deliveryReleaseProbe{}
		pkg := relay.NewServicePackage("node-3", "storekv", "node-1", "storekv", "kv.forward.req", payload.New([]byte("cmd")))
		pkg.Messages[0].SetRetentionLease(probe)

		require.NoError(t, svc.Send(pkg))
		require.Equal(t, 1, probe.releases, "successful Send must release accepted package exactly once")
	})
}

// TestServiceSendFailureConcurrentWithPoolUsersRaceClean hammers failing
// Service.Send (with caller ReleasePackage on error) concurrently with active
// relay.NewPackage consumers. Before the fix, the double ReleasePackage into
// relay.packagePool raced with consumers reading pkg.Messages[0].Topic.
func TestServiceSendFailureConcurrentWithPoolUsersRaceClean(t *testing.T) {
	connMan := newMockConnectionManager()
	connMan.sendErr = NewNodeUnavailableError("node-1", ErrNodeNotManaged)
	codec := &mockCodec{encoded: []byte("wire")}
	svc := NewService(zap.NewNop(), connMan, codec, nil, ignoreSessionEnd, eventbus.NewBus(), &mockMembership{
		localNode: cluster.NodeInfo{ID: "node-3"},
	})

	var wg sync.WaitGroup
	for range 8 {
		wg.Add(2)
		go func() {
			defer wg.Done()
			for range 2000 {
				pkg := relay.NewServicePackage("node-3", "storekv", "node-1", "storekv", "kv.forward.req", payload.New([]byte("x")))
				if err := svc.Send(pkg); err != nil {
					relay.ReleasePackage(pkg)
				}
			}
		}()
		go func() {
			defer wg.Done()
			src := pid.PID{Node: "node-3", Host: "app", UniqID: "p1"}
			dst := pid.PID{Node: "node-3", Host: "sysreg", UniqID: "r1"}
			for range 2000 {
				pkg := relay.NewPackage(src, dst, "@pid/events", payload.New("exit"))
				for _, msg := range pkg.Messages {
					if msg == nil || msg.Topic != "@pid/events" {
						t.Errorf("corrupted pooled message: %+v", msg)
						relay.ReleasePackage(pkg)
						return
					}
				}
				relay.ReleasePackage(pkg)
			}
		}()
	}
	wg.Wait()
}
