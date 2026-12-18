// SPDX-License-Identifier: MPL-2.0

package system

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	lua "github.com/wippyai/go-lua"
	ctxapi "github.com/wippyai/runtime/api/context"
	"github.com/wippyai/runtime/api/registry"
	"github.com/wippyai/runtime/api/security"
	"github.com/wippyai/runtime/api/supervisor"
)

type timestampServiceInfo struct{ state supervisor.ServiceState }

func (s timestampServiceInfo) GetState(registry.ID) (supervisor.ServiceState, error) {
	return s.state, nil
}

func (s timestampServiceInfo) GetAllStates() []supervisor.ServiceState {
	return []supervisor.ServiceState{s.state}
}

func TestSupervisorNanosecondTimestamps(t *testing.T) {
	l := lua.NewState()
	defer l.Close()
	ctx := security.SetStrictMode(ctxapi.NewRootContext(), false)
	l.SetContext(supervisor.WithServiceInfo(ctx, timestampServiceInfo{state: supervisor.ServiceState{
		ID:         registry.NewID("test", "worker"),
		StartedAt:  time.Unix(1700000000, 1),
		LastUpdate: time.Unix(1700000000, 2),
	}}))
	tbl, _ := Module.Build()
	l.SetGlobal("system", tbl)
	require.NoError(t, l.DoString(`
		local state=assert(system.supervisor.state("test:worker"))
		local states=assert(system.supervisor.states())
		assert(#states==1)
		for _,s in ipairs({state,states[1]}) do
			assert(s.started_at==1700000000000000001)
			assert(s.last_update==1700000000000000002)
			assert(s.last_update-s.started_at==1)
		end
	`))
}
