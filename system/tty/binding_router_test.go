// SPDX-License-Identifier: MPL-2.0

package tty

import (
	"testing"

	"github.com/stretchr/testify/require"
	ctxapi "github.com/wippyai/runtime/api/context"
	"github.com/wippyai/runtime/api/pid"
	"github.com/wippyai/runtime/api/relay"
	"github.com/wippyai/runtime/api/runtime"
	ttyapi "github.com/wippyai/runtime/api/tty"
	relaysys "github.com/wippyai/runtime/system/relay"
)

func TestBindingResolveUsesRouterForRemoteTarget(t *testing.T) {
	service := NewService()
	defer service.Close()

	localNode := relaysys.NewNode("node-2")
	remoteInbox := &inbox{packages: make(chan *relay.Package, 4)}
	router := relaysys.NewRouter(localNode, remoteInbox)

	ctx := ctxapi.NewRootContext()
	ctx = ttyapi.WithService(ctx, service)
	ctx = relay.WithNode(ctx, localNode)
	ctx = relay.WithRouter(ctx, router)
	ctx, frame := ctxapi.OpenFrameContext(ctx)
	defer frame.Close()
	remotePID := pid.PID{Node: "node-1", Host: "workers", UniqID: "remote-paint"}
	require.NoError(t, frame.Set(runtime.FramePIDKey, remotePID))
	allowTTY(ctx, t, "tty.mount", ttyapi.RightObserve, ttyapi.RightInput, ttyapi.RightResize)

	view, err := service.Create(ctx, 40, 12)
	require.NoError(t, err)
	binding, err := service.Binding(view.Grant())
	require.NoError(t, err)

	port, err := binding.Resolve(ctx)
	require.NoError(t, err)
	require.NoError(t, port.InputController().Start())

	require.NoError(t, view.SendInput(ttyapi.Event{Type: "key", Key: "a"}))
	pkg := <-remoteInbox.packages
	require.Equal(t, remotePID, pkg.To)
}
