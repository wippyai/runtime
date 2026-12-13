// SPDX-License-Identifier: MPL-2.0

package process

import (
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	lua "github.com/wippyai/go-lua"
	"github.com/wippyai/runtime/api/dispatcher"
	apierror "github.com/wippyai/runtime/api/error"
	"github.com/wippyai/runtime/api/pid"
	"github.com/wippyai/runtime/api/process"
	runtimeapi "github.com/wippyai/runtime/api/runtime"
	"github.com/wippyai/runtime/api/topology"
	"github.com/wippyai/runtime/cluster/internode"
	"go.uber.org/zap"
)

func configureAPIErrorMetadataExtractor(t testing.TB) {
	t.Helper()

	lua.SetErrorMetadataExtractor(func(err error) *lua.ErrorMetadata {
		// Match the boot extractor's canonical chain conversion, including
		// omission of an unspecified API kind ("Unknown" is not lua.Unknown).
		chain := apierror.BuildChain(err)
		if chain == nil {
			return nil
		}
		root := chain.Root()
		if root == nil || root.Kind == "" && root.Retryable == nil && len(root.Details) == 0 {
			return nil
		}
		meta := &lua.ErrorMetadata{Kind: lua.Kind(root.Kind)}
		if root.Retryable != nil {
			retryable := *root.Retryable
			meta.Retryable = &retryable
		}
		if len(root.Details) > 0 {
			meta.Details = make(map[string]any, len(root.Details))
			for key, value := range root.Details {
				meta.Details[key] = value
			}
		}
		return meta
	})
	t.Cleanup(func() {
		lua.SetErrorMetadataExtractor(nil)
	})
}

func TestSendYield_HandleResult_Success(t *testing.T) {
	l := lua.NewState()
	defer l.Close()

	yield := AcquireSendYield()
	defer yield.Release()

	result := yield.HandleResult(l, process.SendResult{Error: nil}, nil)
	assert.Len(t, result, 2)
	assert.Equal(t, lua.LTrue, result[0])
	assert.Equal(t, lua.LNil, result[1])
}

func TestSendYield_UnmanagedNodeIsUnavailable(t *testing.T) {
	configureAPIErrorMetadataExtractor(t)
	l := lua.NewState()
	defer l.Close()
	yield := AcquireSendYield()
	defer yield.Release()
	cfg := internode.DefaultManagerConfig()
	cfg.Logger = zap.NewNop()
	manager := internode.NewConnectionManager(cfg, nil)
	err := manager.SendToNode("departed", []byte("request"), internode.ClassPGBroadcast)
	require.ErrorIs(t, err, internode.ErrNodeNotManaged)
	result := yield.HandleResult(l, process.SendResult{Error: err}, nil)
	require.Len(t, result, 2)
	require.Equal(t, lua.LNil, result[0])
	luaErr, ok := lua.AsError(result[1])
	require.True(t, ok)
	require.Equal(t, lua.Unavailable, luaErr.Kind())
	require.Contains(t, luaErr.Error(), "departed")
}

func TestSendYield_HandleResult_Error(t *testing.T) {
	l := lua.NewState()
	defer l.Close()

	yield := AcquireSendYield()
	defer yield.Release()

	sendErr := errors.New("process not found")
	result := yield.HandleResult(l, process.SendResult{Error: sendErr}, nil)
	assert.Len(t, result, 2)
	assert.Equal(t, lua.LNil, result[0])
	assert.NotEqual(t, lua.LNil, result[1])

	// Verify error message contains the original error
	assert.Contains(t, result[1].String(), "not found")
}

func TestSendYield_HandleResult_DirectError(t *testing.T) {
	l := lua.NewState()
	defer l.Close()

	yield := AcquireSendYield()
	defer yield.Release()

	directErr := errors.New("direct error")
	result := yield.HandleResult(l, nil, directErr)
	assert.Len(t, result, 2)
	assert.Equal(t, lua.LNil, result[0])
	assert.NotEqual(t, lua.LNil, result[1])
}

func TestSpawnYield_HandleResult_Success(t *testing.T) {
	l := lua.NewState()
	defer l.Close()

	yield := AcquireSpawnYield()
	defer yield.Release()

	spawnedPID := pid.PID{Host: "test", UniqID: "spawned"}
	result := yield.HandleResult(l, process.SpawnResult{PID: spawnedPID}, nil)
	assert.Len(t, result, 2)
	assert.Equal(t, lua.LString(spawnedPID.String()), result[0])
	assert.Equal(t, lua.LNil, result[1])
}

func TestSpawnYield_HandleResult_Error(t *testing.T) {
	l := lua.NewState()
	defer l.Close()

	yield := AcquireSpawnYield()
	defer yield.Release()

	spawnErr := errors.New("spawn failed")
	result := yield.HandleResult(l, process.SpawnResult{Error: spawnErr}, nil)
	assert.Len(t, result, 2)
	assert.Equal(t, lua.LNil, result[0])
	assert.NotEqual(t, lua.LNil, result[1])
}

func TestSpawnYield_HandleResult_PreservesLuaErrorMetadata(t *testing.T) {
	l := lua.NewState()
	defer l.Close()

	yield := AcquireSpawnYield()
	defer yield.Release()

	original := lua.NewError("spawn failed").WithKind(lua.NotFound).WithRetryable(false)
	result := yield.HandleResult(l, process.SpawnResult{Error: original}, nil)
	assert.Len(t, result, 2)

	luaErr, ok := lua.AsError(result[1])
	assert.True(t, ok, "expected lua error userdata")
	assert.Equal(t, lua.NotFound, luaErr.Kind())
	assert.Equal(t, lua.TernaryFalse, luaErr.Retryable())
}

func TestTerminateYield_HandleResult_Success(t *testing.T) {
	l := lua.NewState()
	defer l.Close()

	yield := AcquireTerminateYield()
	defer yield.Release()

	result := yield.HandleResult(l, nil, nil)
	assert.Len(t, result, 2)
	assert.Equal(t, lua.LTrue, result[0])
	assert.Equal(t, lua.LNil, result[1])
}

func TestTerminateYield_HandleResult_Error(t *testing.T) {
	l := lua.NewState()
	defer l.Close()

	yield := AcquireTerminateYield()
	defer yield.Release()

	termErr := errors.New("terminate failed")
	result := yield.HandleResult(l, nil, termErr)
	assert.Len(t, result, 2)
	assert.Equal(t, lua.LNil, result[0])
	assert.NotEqual(t, lua.LNil, result[1])
}

func TestCancelYield_HandleResult_Success(t *testing.T) {
	l := lua.NewState()
	defer l.Close()

	yield := AcquireCancelYield()
	defer yield.Release()

	result := yield.HandleResult(l, nil, nil)
	assert.Len(t, result, 2)
	assert.Equal(t, lua.LTrue, result[0])
	assert.Equal(t, lua.LNil, result[1])
}

func TestLifecycleYield_HandleResult_PreservesErrorMetadata(t *testing.T) {
	configureAPIErrorMetadataExtractor(t)
	l := lua.NewState()
	defer l.Close()
	cancel := AcquireCancelYield()
	defer cancel.Release()
	terminate := AcquireTerminateYield()
	defer terminate.Release()

	for _, operation := range []struct {
		handle func(*lua.LState, any, error) []lua.LValue
		name   string
	}{
		{name: "cancel", handle: cancel.HandleResult},
		{name: "terminate", handle: terminate.HandleResult},
	} {
		t.Run(operation.name, func(t *testing.T) {
			for _, tc := range []struct {
				name      string
				err       error
				kind      lua.Kind
				retryable lua.Ternary
			}{
				{name: "exited process", err: process.ErrProcessNotFound, kind: lua.NotFound, retryable: lua.TernaryFalse},
				{name: "wrapped exited process", err: fmt.Errorf("cleanup: %w", process.ErrProcessNotFound), kind: lua.NotFound, retryable: lua.TernaryFalse},
				{name: "retryable failure", err: apierror.New(apierror.Unavailable, "try later").WithRetryable(apierror.True), kind: lua.Unavailable, retryable: lua.TernaryTrue},
				{name: "unspecified retryability", err: apierror.New(apierror.Unavailable, "try later"), kind: lua.Unavailable, retryable: lua.TernaryFalse},
				{name: "unspecified kind", err: apierror.New(apierror.Unknown, "try later").WithRetryable(apierror.True), kind: lua.Internal, retryable: lua.TernaryTrue},
				{name: "unclassified failure", err: errors.New("unexpected failure"), kind: lua.Internal, retryable: lua.TernaryFalse},
			} {
				t.Run(tc.name, func(t *testing.T) {
					values := operation.handle(l, nil, tc.err)
					require.Len(t, values, 2)
					assert.Equal(t, lua.LNil, values[0])
					err, ok := lua.AsError(values[1])
					require.True(t, ok)
					assert.Equal(t, tc.kind, err.Kind())
					assert.Equal(t, tc.retryable, err.Retryable())
					assert.ErrorIs(t, err, tc.err, "classification must preserve the original error chain")
				})
			}
		})
	}
}

func TestMonitorYield_HandleResult_Success(t *testing.T) {
	l := lua.NewState()
	defer l.Close()

	yield := AcquireMonitorYield()
	defer yield.Release()

	result := yield.HandleResult(l, nil, nil)
	assert.Len(t, result, 2)
	assert.Equal(t, lua.LTrue, result[0])
	assert.Equal(t, lua.LNil, result[1])
}

func TestMonitorYield_HandleResult_PreservesAlreadyMonitoringMetadata(t *testing.T) {
	configureAPIErrorMetadataExtractor(t)
	l := lua.NewState()
	defer l.Close()

	yield := AcquireMonitorYield()
	defer yield.Release()

	result := yield.HandleResult(l, nil, topology.ErrAlreadyMonitoring)
	require.Len(t, result, 2)
	assert.Equal(t, lua.LNil, result[0])
	assert.Equal(t, "already monitoring pid", result[1].String())

	luaErr, ok := lua.AsError(result[1])
	require.True(t, ok, "expected Lua error userdata")
	assert.Equal(t, lua.AlreadyExists, luaErr.Kind())
	assert.Equal(t, lua.TernaryFalse, luaErr.Retryable())
}

func TestMonitorYield_HandleResult_PreservesGenericAPIErrorMetadata(t *testing.T) {
	configureAPIErrorMetadataExtractor(t)
	l := lua.NewState()
	defer l.Close()

	yield := AcquireMonitorYield()
	defer yield.Release()

	monitorErr := apierror.New(apierror.Unavailable, "monitor backend unavailable").
		WithRetryable(apierror.True)
	result := yield.HandleResult(l, nil, monitorErr)
	require.Len(t, result, 2)
	assert.Equal(t, lua.LNil, result[0])
	assert.Equal(t, "monitor backend unavailable", result[1].String())

	luaErr, ok := lua.AsError(result[1])
	require.True(t, ok, "expected Lua error userdata")
	assert.Equal(t, lua.Unavailable, luaErr.Kind())
	assert.Equal(t, lua.TernaryTrue, luaErr.Retryable())
}

func TestMonitorYield_HandleResult_DefaultsUnstructuredErrors(t *testing.T) {
	l := lua.NewState()
	defer l.Close()

	yield := AcquireMonitorYield()
	defer yield.Release()

	result := yield.HandleResult(l, nil, errors.New("target unreachable"))
	require.Len(t, result, 2)
	assert.Equal(t, lua.LNil, result[0])
	assert.Equal(t, "target unreachable", result[1].String())

	luaErr, ok := lua.AsError(result[1])
	require.True(t, ok, "expected Lua error userdata")
	assert.Equal(t, lua.Internal, luaErr.Kind())
	assert.Equal(t, lua.TernaryFalse, luaErr.Retryable())
}

func TestUnmonitorYield_HandleResult_Success(t *testing.T) {
	l := lua.NewState()
	defer l.Close()

	yield := AcquireUnmonitorYield()
	defer yield.Release()

	result := yield.HandleResult(l, nil, nil)
	assert.Len(t, result, 2)
	assert.Equal(t, lua.LTrue, result[0])
	assert.Equal(t, lua.LNil, result[1])
}

func TestLinkYield_HandleResult_Success(t *testing.T) {
	l := lua.NewState()
	defer l.Close()

	yield := AcquireLinkYield()
	defer yield.Release()

	result := yield.HandleResult(l, nil, nil)
	assert.Len(t, result, 2)
	assert.Equal(t, lua.LTrue, result[0])
	assert.Equal(t, lua.LNil, result[1])
}

func TestLinkYield_HandleResult_OtherUnavailableErrorRemainsInternal(t *testing.T) {
	configureAPIErrorMetadataExtractor(t)
	l := lua.NewState()
	defer l.Close()

	yield := AcquireLinkYield()
	defer yield.Release()
	backendErr := apierror.New(apierror.Unavailable, "relay unavailable").WithRetryable(apierror.True)
	result := yield.HandleResult(l, nil, backendErr)
	require.Len(t, result, 2)
	require.Equal(t, lua.LNil, result[0])
	luaErr, ok := lua.AsError(result[1])
	require.True(t, ok)
	require.Equal(t, lua.Internal, luaErr.Kind())
	require.Equal(t, lua.TernaryFalse, luaErr.Retryable())
	require.ErrorIs(t, luaErr, backendErr)
}

func TestUnlinkYield_HandleResult_Success(t *testing.T) {
	l := lua.NewState()
	defer l.Close()

	yield := AcquireUnlinkYield()
	defer yield.Release()

	result := yield.HandleResult(l, nil, nil)
	assert.Len(t, result, 2)
	assert.Equal(t, lua.LTrue, result[0])
	assert.Equal(t, lua.LNil, result[1])
}

func TestExecYield_HandleResult_PreservesLuaErrorMetadata(t *testing.T) {
	l := lua.NewState()
	defer l.Close()

	yield := AcquireExecYield()
	defer yield.Release()

	original := lua.NewError("child failed").WithKind(lua.NotFound).WithRetryable(false)
	result := yield.HandleResult(l, process.ExecResult{
		Result: &runtimeapi.Result{Error: original},
	}, nil)
	assert.Len(t, result, 2)

	luaErr, ok := lua.AsError(result[1])
	assert.True(t, ok, "expected lua error userdata")
	assert.Equal(t, lua.NotFound, luaErr.Kind())
	assert.Equal(t, lua.TernaryFalse, luaErr.Retryable())
}

func TestYieldPooling(t *testing.T) {
	// Test that yields are properly pooled and reusable
	y1 := AcquireSendYield()
	y1.From = pid.PID{Host: "test", UniqID: "from"}
	y1.Release()

	y2 := AcquireSendYield()
	// After release and re-acquire, fields should be reset
	assert.Equal(t, pid.PID{}, y2.From)
	y2.Release()
}

func TestYieldCmdID(t *testing.T) {
	tests := []struct {
		acquire  func() interface{ CmdID() dispatcher.CommandID }
		name     string
		expected dispatcher.CommandID
	}{
		{func() interface{ CmdID() dispatcher.CommandID } { return AcquireSendYield() }, "Send", process.Send},
		{func() interface{ CmdID() dispatcher.CommandID } { return AcquireSpawnYield() }, "Spawn", process.Spawn},
		{func() interface{ CmdID() dispatcher.CommandID } { return AcquireTerminateYield() }, "Terminate", process.Terminate},
		{func() interface{ CmdID() dispatcher.CommandID } { return AcquireCancelYield() }, "Cancel", process.Cancel},
		{func() interface{ CmdID() dispatcher.CommandID } { return AcquireMonitorYield() }, "Monitor", process.Monitor},
		{func() interface{ CmdID() dispatcher.CommandID } { return AcquireUnmonitorYield() }, "Unmonitor", process.Unmonitor},
		{func() interface{ CmdID() dispatcher.CommandID } { return AcquireLinkYield() }, "Link", process.Link},
		{func() interface{ CmdID() dispatcher.CommandID } { return AcquireUnlinkYield() }, "Unlink", process.Unlink},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			y := tt.acquire()
			assert.Equal(t, tt.expected, y.CmdID())
		})
	}
}

func TestSendYield_Release_ResetsFields(t *testing.T) {
	y := AcquireSendYield()
	y.From = pid.PID{Host: "test", UniqID: "from"}
	y.Topic = "hello"
	y.Release()

	y2 := AcquireSendYield()
	assert.Equal(t, pid.PID{}, y2.From, "From should be reset after release")
	assert.Equal(t, "", y2.Topic, "Topic should be reset after release")
	y2.Release()
}
