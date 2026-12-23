// SPDX-License-Identifier: MPL-2.0

package process

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/wippyai/runtime/api/pid"
	globalapi "github.com/wippyai/runtime/api/topology/namereg/global"
)

type staleLookupOwnerRegistry struct {
	*fakeScopedRegistry
	ownerUnregCalls int
}

func (s *staleLookupOwnerRegistry) Lookup(_ context.Context, _ string, _ ...globalapi.LookupOption) (globalapi.LookupResult, error) {
	// Simulate a lagging Raft follower whose local replica has not yet applied
	// the forwarded Register entry.
	return globalapi.LookupResult{Found: false}, nil
}

func (s *staleLookupOwnerRegistry) UnregisterIfOwner(ctx context.Context, name string, owner pid.PID, mode globalapi.RegistrationMode) (bool, error) {
	s.ownerUnregCalls++
	res, err := s.fakeScopedRegistry.Lookup(ctx, name)
	if err != nil {
		return false, err
	}
	if !res.Found || res.PID != owner {
		return false, nil
	}
	return s.fakeScopedRegistry.UnregisterScope(ctx, name, mode)
}

func TestRegistryUnregister_Consistent_UsesOwnerUnregistrarDespiteStaleLookup(t *testing.T) {
	base := newFakeScopedRegistry()
	reg := &staleLookupOwnerRegistry{fakeScopedRegistry: base}
	holder := pid.PID{Host: "h1", UniqID: "holder", Node: "node-1"}
	other := pid.PID{Host: "h1", UniqID: "other", Node: "node-1"}

	_, err := reg.RegisterScope(context.Background(), "convergence", holder, globalapi.Consistent)
	require.NoError(t, err)

	// Non-holder must still get false.
	lOther := newLuaWithScopedRegistry(t, other, reg, false)
	require.NoError(t, lOther.DoString(`
		local ok, err = process.registry.unregister("convergence", process.registry.CONSISTENT)
		if ok or err ~= nil then error("expected false, nil for non-holder") end
	`))
	require.Equal(t, 1, reg.ownerUnregCalls)

	// Holder must succeed even though local Lookup returns Found=false.
	lHolder := newLuaWithScopedRegistry(t, holder, reg, false)
	require.NoError(t, lHolder.DoString(`
		local ok, err = process.registry.unregister("convergence", process.registry.CONSISTENT)
		if not ok then error("expected true, got " .. tostring(ok) .. " err=" .. tostring(err)) end
	`))
	require.Equal(t, 2, reg.ownerUnregCalls)

	res, err := base.Lookup(context.Background(), "convergence")
	require.NoError(t, err)
	require.False(t, res.Found, "name must be removed despite stale local Lookup")
}
