// SPDX-License-Identifier: MPL-2.0

package internode

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/wippyai/runtime/api/cluster"
	"go.uber.org/zap"
)

func TestHandshake_ServerRejectsUnrecognizedClientBeforeChallenge(t *testing.T) {
	_, clientSigningKey, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	serverPublicKey, serverSigningKey, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)

	clientCfg := DefaultNodeConnectionConfig()
	clientCfg.RequireAuthentication = true
	clientCfg.AuthenticationKey = []byte("shared-secret")
	clientCfg.SigningKey = clientSigningKey
	clientCfg.ResolvePeerKey = func(id cluster.NodeID) (ed25519.PublicKey, bool) {
		return serverPublicKey, id == "node-B"
	}
	clientCfg.AuthorizePeer = func(id cluster.NodeID, _ net.Addr) bool { return id == "node-B" }

	serverCfg := DefaultNodeConnectionConfig()
	serverCfg.RequireAuthentication = true
	serverCfg.AuthenticationKey = []byte("shared-secret")
	serverCfg.SigningKey = serverSigningKey
	// Simulate node-B not yet seeing node-A in gossip after node-A restarts.
	serverCfg.ResolvePeerKey = func(cluster.NodeID) (ed25519.PublicKey, bool) { return nil, false }
	serverCfg.AuthorizePeer = func(cluster.NodeID, net.Addr) bool { return false }

	serverConn, clientConn := net.Pipe()
	clientErrCh := make(chan error, 1)
	serverErrCh := make(chan error, 1)

	go func() {
		nc, cerr := PerformClientHandshake(clientConn, clientCfg, zap.NewNop(), "node-A", testIncarnation, "node-B")
		if nc != nil {
			_ = nc.conn.Close()
		}
		clientErrCh <- cerr
	}()
	go func() {
		nc, serr := PerformServerHandshake(serverConn, serverCfg, zap.NewNop(), "node-B", testIncarnation)
		if nc != nil {
			_ = nc.conn.Close()
		}
		serverErrCh <- serr
	}()

	clientErr := <-clientErrCh
	serverErr := <-serverErrCh
	require.Error(t, serverErr)
	require.Error(t, clientErr, "client handshake must fail when server rejects unrecognized peer before challenge")
}

func TestManager_UnresumedAuthRejectionBacksOffAndRecovers(t *testing.T) {
	clientPub, clientKey, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	serverPub, serverKey, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)

	var serverKnowsClient atomic.Bool
	var resolveCalls atomic.Int32

	serverCfg := DefaultManagerConfig()
	serverCfg.LocalNodeID = "node-B"
	serverCfg.BindAddr = "127.0.0.1"
	serverCfg.BindPort = 0
	serverCfg.AutoPort = false
	serverCfg.Logger = zap.NewNop()
	serverCfg.RequireAuthentication = true
	serverCfg.AuthenticationKey = []byte("cluster-secret")
	serverCfg.SigningKey = serverKey
	serverCfg.ResolvePeerKey = func(id cluster.NodeID) (ed25519.PublicKey, bool) {
		resolveCalls.Add(1)
		if id == "node-A" && serverKnowsClient.Load() {
			return clientPub, true
		}
		return nil, false
	}
	serverCfg.AuthorizePeer = func(id cluster.NodeID, _ net.Addr) bool {
		return id == "node-A" && serverKnowsClient.Load()
	}
	serverCfg.AuthorizeIncarnation = func(cluster.NodeID, uint64) bool { return true }

	serverMgr := NewConnectionManager(serverCfg, nil)
	require.NoError(t, serverMgr.Start(context.Background(), func(cluster.NodeID, []byte) {}, func(cluster.NodeID) {}))
	t.Cleanup(func() { _ = serverMgr.Stop() })

	clientCfg := DefaultManagerConfig()
	clientCfg.LocalNodeID = "node-A"
	clientCfg.BindAddr = "127.0.0.1"
	clientCfg.BindPort = 0
	clientCfg.AutoPort = false
	clientCfg.Logger = zap.NewNop()
	clientCfg.InitialRetryDelay = 40 * time.Millisecond
	clientCfg.MaxRetryDelay = 400 * time.Millisecond
	clientCfg.RequireAuthentication = true
	clientCfg.AuthenticationKey = []byte("cluster-secret")
	clientCfg.SigningKey = clientKey
	clientCfg.ResolvePeerKey = func(id cluster.NodeID) (ed25519.PublicKey, bool) {
		return serverPub, id == "node-B"
	}
	clientCfg.AuthorizePeer = func(id cluster.NodeID, _ net.Addr) bool { return id == "node-B" }
	clientCfg.AuthorizeIncarnation = func(cluster.NodeID, uint64) bool { return true }

	clientMgr := NewConnectionManager(clientCfg, nil)
	require.NoError(t, clientMgr.Start(context.Background(), func(cluster.NodeID, []byte) {}, func(cluster.NodeID) {}))
	t.Cleanup(func() { _ = clientMgr.Stop() })

	clientMgr.AddManagedNode("node-B")
	clientMgr.EnsureConnection("node-B", "127.0.0.1", serverMgr.GetListenPort())

	// Wait 350ms while server still rejects node-A; with exponential backoff
	// (40 -> 80 -> 160 -> 320ms), attempts must stay bounded (far below a tight
	// reset-to-40ms storm).
	time.Sleep(350 * time.Millisecond)
	attemptsDuringReject := resolveCalls.Load()
	require.GreaterOrEqual(t, attemptsDuringReject, int32(1))
	require.LessOrEqual(t, attemptsDuringReject, int32(5), "rejected dials should back off instead of tight-looping")

	// Once gossip advertises node-A, the next retry establishes the link cleanly.
	serverMgr.AddManagedNode("node-A")
	serverKnowsClient.Store(true)
	require.Eventually(t, func() bool {
		_, ok := clientMgr.Link("node-B")
		return ok
	}, 3*time.Second, 20*time.Millisecond)
}
