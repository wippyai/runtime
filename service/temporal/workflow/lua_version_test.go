// SPDX-License-Identifier: MPL-2.0

package workflow

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	lua "github.com/wippyai/go-lua"
	ctxapi "github.com/wippyai/runtime/api/context"
	"github.com/wippyai/runtime/api/payload"
	"github.com/wippyai/runtime/api/process"
	"github.com/wippyai/runtime/api/registry"
	luaapi "github.com/wippyai/runtime/api/runtime/lua"
	"github.com/wippyai/runtime/internal/workflowversion"
	"github.com/wippyai/runtime/runtime/lua/code"
	"github.com/wippyai/runtime/runtime/lua/engine"
	enginepayload "github.com/wippyai/runtime/runtime/lua/engine/payload"
	"github.com/wippyai/runtime/service/temporal/dataconverter"
	syspayload "github.com/wippyai/runtime/system/payload"
	"github.com/wippyai/runtime/system/payload/msgpack"
	enumspb "go.temporal.io/api/enums/v1"
	historypb "go.temporal.io/api/history/v1"
	"go.uber.org/zap"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// Replay a completed Lua task both before and after a runtime change. The
// assertion lives in the workflow so a wrong branch changes the completion
// command even when the SDK does not compare returned payloads.
func replayLuaChange(t *testing.T, module *luaapi.ModuleDef, change, body string) {
	t.Helper()
	for _, marked := range []bool{false, true} {
		t.Run(fmt.Sprintf("marked=%t", marked), func(t *testing.T) {
			id := registry.NewID("test.workflow", "lua_version")
			ctx := ctxapi.NewRootContext()
			tc := syspayload.NewTranscoder()
			enginepayload.RegisterAllBasicFormats(tc)
			msgpack.Register(tc)
			payload.WithTranscoder(ctx, tc)
			dc := dataconverter.NewDataConverter(tc)
			manager, err := code.NewCodeManager(zap.NewNop(), nil, code.Config{Modules: []*luaapi.ModuleDef{module}})
			require.NoError(t, err)
			source := fmt.Sprintf("local m = require(%q)\nreturn function()\nlocal corrected = %t\n%s\nreturn 'done'\nend", module.Name, marked, body)
			require.NoError(t, manager.AddNode(ctx, code.Node{
				ID: id, Kind: luaapi.Workflow, Method: "main", Source: source,
			}, []code.Import{{ID: registry.NewID("", module.Name), Alias: module.Name}}))
			factory, err := engine.NewProcessFactory(manager).CreateFactory(id, engine.WithAllowedClasses(module.Class...))
			require.NoError(t, err)
			ctx = process.WithFactory(ctx, deliveryFactory{create: factory})
			h := newDeliveryHistory(t, dc, id.String(), nil)
			input, err := dc.ToPayloads(payload.Payloads{})
			require.NoError(t, err)
			h.events[0].GetWorkflowExecutionStartedEventAttributes().Input = input
			start := time.Unix(1700000000, 0)
			h.events[0].EventTime = timestamppb.New(start)
			started, done := h.task()
			h.events[started-1].EventTime = timestamppb.New(start.Add(2 * time.Second))
			if marked {
				h.version("wippy/lua/"+change, done)
			}
			result, err := dc.ToPayloads(payload.Payloads{payload.NewString("done")})
			require.NoError(t, err)
			h.add(&historypb.HistoryEvent{EventType: enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_COMPLETED,
				Attributes: &historypb.HistoryEvent_WorkflowExecutionCompletedEventAttributes{
					WorkflowExecutionCompletedEventAttributes: &historypb.WorkflowExecutionCompletedEventAttributes{WorkflowTaskCompletedEventId: done, Result: result},
				}})
			h.replay(ctx, id)
		})
	}
}

func TestLuaRuntimeVersionReplay(t *testing.T) {
	mod := &luaapi.ModuleDef{Name: "version_probe", Class: []string{luaapi.ClassDeterministic}, Build: func() (*lua.LTable, []luaapi.YieldType) {
		tbl := lua.CreateTable(0, 1)
		tbl.RawSetString("legacy", lua.LGoFunc(func(l *lua.LState) int {
			l.Push(lua.LBool(workflowversion.Legacy(l.Context(), "probe")))
			return 1
		}))
		return tbl, nil
	}}
	replayLuaChange(t, mod, "probe", "assert(m.legacy() ~= corrected)")
}
