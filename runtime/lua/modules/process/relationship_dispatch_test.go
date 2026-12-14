// SPDX-License-Identifier: MPL-2.0

package process

import (
	"testing"

	"github.com/stretchr/testify/require"
	lua "github.com/wippyai/go-lua"
	"github.com/wippyai/runtime/api/dispatcher"
	apierror "github.com/wippyai/runtime/api/error"
	"github.com/wippyai/runtime/api/pid"
	luaapi "github.com/wippyai/runtime/api/runtime/lua"
	"github.com/wippyai/runtime/api/topology"
	sysprocess "github.com/wippyai/runtime/system/process"
	systopology "github.com/wippyai/runtime/system/topology"
)

type relationshipResult struct {
	data any
	err  error
	done bool
}

func (r *relationshipResult) CompleteYield(_ uint64, data any, err error) {
	r.data, r.err, r.done = data, err, true
}

func TestLuaProcessRelationshipDispatch(t *testing.T) {
	configureAPIErrorMetadataExtractor(t)
	caller := pid.PID{Host: "test", UniqID: "caller"}
	target := pid.PID{Host: "test", UniqID: "target"}
	l := newLuaWithScopedRegistries(t, caller, nil, nil, nil)
	l.SetGlobal("target", lua.LString(target.String()))

	for _, withTopology := range []bool{false, true} {
		name := "without topology"
		var topo topology.Topology
		if withTopology {
			name = "with topology"
			topo = systopology.NewTopology(nil, "")
			require.NoError(t, topo.Register(caller))
			require.NoError(t, topo.Register(target))
		}
		t.Run(name, func(t *testing.T) {
			handlers := map[dispatcher.CommandID]dispatcher.Handler{}
			sysprocess.NewDispatcher(nil, nil, topo, nil).RegisterAll(func(id dispatcher.CommandID, h dispatcher.Handler) {
				handlers[id] = h
			})
			call := func(method string, goKind apierror.Kind, luaKind lua.Kind) {
				t.Helper()
				fn, err := l.LoadString("return process." + method + "(target)")
				require.NoError(t, err)
				thread, cancel := l.NewThread()
				if cancel != nil {
					defer cancel()
				}
				thread.SetContext(l.Context())
				state, values, err := l.Resume(thread, fn)
				require.NoError(t, err)
				require.Equal(t, lua.ResumeYield, state)
				require.NotEmpty(t, values)
				yield, ok := values[len(values)-1].(interface {
					luaapi.YieldConverter
					luaapi.HandledYield
					luaapi.Releasable
				})
				require.True(t, ok)
				defer yield.Release()
				var result relationshipResult
				require.NoError(t, handlers[yield.CmdID()].Handle(l.Context(), yield.ToCommand(), 1, &result))
				require.True(t, result.done)
				back := yield.HandleResult(thread, result.data, result.err)
				state, values, err = l.Resume(thread, nil, back...)
				require.NoError(t, err)
				require.Equal(t, lua.ResumeOK, state)
				if goKind == "" {
					require.NoError(t, result.err)
					require.Equal(t, []lua.LValue{lua.LTrue, lua.LNil}, values)
					return
				}
				var classified apierror.Error
				require.ErrorAs(t, result.err, &classified)
				require.Equal(t, goKind, classified.Kind())
				require.Equal(t, apierror.False, classified.Retryable())
				if topo == nil {
					require.ErrorIs(t, result.err, sysprocess.NewTopologyNotAvailableError())
				}
				require.Len(t, values, 2)
				require.Equal(t, lua.LNil, values[0])
				luaErr, ok := lua.AsError(values[1])
				require.True(t, ok)
				require.Equal(t, luaKind, luaErr.Kind())
				require.Equal(t, lua.TernaryFalse, luaErr.Retryable())
			}

			call("unmonitor", "", lua.Unknown)
			call("unlink", "", lua.Unknown)
			if topo == nil {
				call("monitor", apierror.Internal, lua.Internal)
				call("link", apierror.Internal, lua.Internal)
				return
			}
			call("monitor", "", lua.Unknown)
			call("monitor", apierror.AlreadyExists, lua.AlreadyExists)
			call("unmonitor", "", lua.Unknown)
			call("unmonitor", "", lua.Unknown)
			call("link", "", lua.Unknown)
			require.Len(t, topo.GetLinks(caller), 1)
			call("unlink", "", lua.Unknown)
			call("unlink", "", lua.Unknown)
			require.Empty(t, topo.GetLinks(caller))
			topo.Remove(target)
			call("monitor", apierror.NotFound, lua.NotFound)
			call("link", apierror.NotFound, lua.Internal)
			call("unmonitor", "", lua.Unknown)
			call("unlink", "", lua.Unknown)
		})
	}
}
