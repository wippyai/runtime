// SPDX-License-Identifier: MPL-2.0

package process

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	lua "github.com/wippyai/go-lua"
	ctxapi "github.com/wippyai/runtime/api/context"
	"github.com/wippyai/runtime/api/pid"
	"github.com/wippyai/runtime/api/topology"
	runtimelua "github.com/wippyai/runtime/runtime/lua"
	"github.com/wippyai/runtime/system/topology/namereg/eventual"
)

func TestEventualServiceBoundInContextSatisfiesLuaRegistrar(t *testing.T) {
	ctx := ctxapi.NewRootContext()
	svc := eventual.NewService(eventual.Config{LocalNodeID: "node-1"})
	ctx = topology.WithEventualRegistry(ctx, svc)

	require.NotNil(t, topology.GetEventualRegistry(ctx))
	require.NotNil(t, getEventualRegistrar(ctx))
}

func TestEventualRegistrationErrorKinds(t *testing.T) {
	lua.SetErrorMetadataExtractor(runtimelua.ErrorMetadata)
	t.Cleanup(func() { lua.SetErrorMetadataExtractor(nil) })
	svc := eventual.NewService(eventual.Config{LocalNodeID: "node-1"})
	require.NoError(t, svc.Start(context.Background()))
	t.Cleanup(func() { require.NoError(t, svc.Stop()) })
	owner := pid.PID{Node: "node-1", Host: "app", UniqID: "owner"}
	_, err := svc.Register("taken", owner)
	require.NoError(t, err)
	caller := pid.PID{Node: "node-1", Host: "app", UniqID: "caller"}
	l := newLuaWithScopedRegistries(t, caller, &fakePIDRegistry{}, nil, svc)
	require.NoError(t, l.DoString(`
		local r = process.registry
		local ok, err = r.register("taken", nil, r.EVENTUAL)
		assert(ok == nil and err:kind() == "AlreadyExists", tostring(err))
	`))
	require.NoError(t, svc.Stop())
	require.NoError(t, l.DoString(`
		local r = process.registry
		local ok, err = r.register("unclaimed", nil, r.EVENTUAL)
		assert(ok == nil and err:kind() == "Unavailable", tostring(err:kind()))
	`))
}
