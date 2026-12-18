// SPDX-License-Identifier: MPL-2.0

package process_test

import (
	"context"
	"strings"
	"testing"
	"time"

	lua "github.com/wippyai/go-lua"
	"github.com/wippyai/go-lua/compiler/parse"
	"github.com/wippyai/go-lua/types/io"
	apierror "github.com/wippyai/runtime/api/error"
	"github.com/wippyai/runtime/runtime/lua/code"
	"github.com/wippyai/runtime/runtime/lua/engine"
	processmod "github.com/wippyai/runtime/runtime/lua/modules/process"

	"github.com/stretchr/testify/require"
)

func TestTypedListenFiltersAtProcessDelivery(t *testing.T) {
	tc := setupProcessLeakTest(t, 2)
	defer tc.Close(t)
	frame, receiver := tc.frameCtxPID(t)
	script := `
 local process = require("process")
 type Request = {count: integer}
 local stream, err = process.listen("request", {message = true, type = Request})
 if not stream then return nil, tostring(err) end
 type Other = {count: string}
 local incompatible, conflict = pcall(process.listen, "request", {message = true, type = Other})
 if incompatible or not conflict then return nil, "changed validation type" end
 local untyped, missing = pcall(process.listen, "request", {message = true})
 if untyped or not missing then return nil, "removed validation" end
 local repeated, retryErr = process.listen("request", {message = true, type = Request})
 if retryErr or repeated ~= stream then return nil, "lost original channel" end
 type Independent = {count: integer}
 local shared, sharedErr = process.listen("request", {message = true, type = Independent})
 if sharedErr or shared ~= stream then return nil, "equivalent declaration lost channel" end
 local self = process.pid()
 process.send(self, "request", {count = "invalid"})
 process.send(self, "request", {count = 17})
 local msg, ok = stream:receive()
 if not ok then return nil, "listener closed" end
 if msg:from() ~= tostring(self) then return nil, "sender changed" end
 if msg:topic() ~= "request" then return nil, "topic changed" end
 if msg:data().count ~= 17 then return nil, "unvalidated data delivered" end
 process.unlisten(stream)
 return 17
 `
	checker := code.NewTypeChecker(code.TypeCheckConfig{Enabled: true, Strict: true}, nil)
	manifest, diagnostics, err := checker.Check(script, "typed_listener", map[string]*io.Manifest{"process": processmod.ModuleTypes()})
	require.NoError(t, err)
	require.False(t, code.HasErrors(diagnostics), "diagnostics: %v", diagnostics)
	options, err := code.CompileOptionsForManifest(manifest)
	require.NoError(t, err)
	chunk, err := parse.Parse(strings.NewReader(script), "typed_listener")
	require.NoError(t, err)
	proto, err := lua.CompileWithOptions(chunk, "typed_listener", options)
	require.NoError(t, err)
	proc, err := engine.NewProcess(engine.WithProto(proto), engine.WithModuleBinder(func(l *lua.LState) error {
		engine.LoadModuleDef(l, engine.ChannelModule)
		mod, _ := processmod.Module.Build()
		l.SetGlobal("process", mod)
		return nil
	}))
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(frame, 5*time.Second)
	defer cancel()
	result, err := tc.scheduler.Execute(ctx, receiver, proc, "", nil)
	require.NoError(t, err)
	require.NotNil(t, result)
	require.Nil(t, result.Error, "script: %v", result.Error)
	require.Equal(t, int64(17), extractProcessInt64(result.Value.Data()))
}

func TestListenRejectsConflictingDeliveryModes(t *testing.T) {
	tc := setupProcessLeakTest(t, 2)
	defer tc.Close(t)
	frame, receiver := tc.frameCtxPID(t)
	proc := newProcessLeakProcess(t, `
 local me = process.pid()
 local invalid, bad = process.listen("")
 assert(invalid == nil and bad:kind() == "Invalid")
 local called, missing, invalidOption = pcall(process.listen, "jobs", {message="yes"})
 assert(called and missing == nil and invalidOption:kind() == "Invalid")
 assert(select("#", process.listen("jobs")) == 1)
 local raw = assert(process.listen("jobs"))
 assert(raw == process.listen("jobs", {message=false}))
 assert(process.send(me, "jobs", 1))
 local mixed, err = pcall(process.listen, "jobs", {message=true})
 assert(not mixed and err:kind() == "AlreadyExists" and not err:retryable())
 local child = coroutine.create(function() return process.listen("jobs", {message=true}) end)
 local ran, childErr = coroutine.resume(child)
 assert(not ran and childErr:kind() == "AlreadyExists")
 assert(process.send(me, "jobs", 2))
 assert(raw:receive()==1 and raw:receive()==2)
 assert(process.unlisten(raw))
 local envelopes = assert(process.listen("jobs", {message=true}))
 local other, conflict = pcall(function() return process.listen("jobs") end)
 assert(not other and conflict:kind() == "AlreadyExists")
 assert(process.send(me, "jobs", 17))
 local msg, ok = envelopes:receive()
 assert(ok and msg:topic()=="jobs")
 return msg:data()
 `)
	ctx, cancel := context.WithTimeout(frame, 5*time.Second)
	defer cancel()
	result, err := tc.scheduler.Execute(ctx, receiver, proc, "", nil)
	require.NoError(t, err)
	require.NotNil(t, result)
	require.Nil(t, result.Error, "script: %v", result.Error)
	require.Equal(t, int64(17), extractProcessInt64(result.Value.Data()))
}

func TestUncaughtListenConflictStopsCallingProcess(t *testing.T) {
	tc := setupProcessLeakTest(t, 2)
	defer tc.Close(t)
	frame, receiver := tc.frameCtxPID(t)
	proc := newProcessLeakProcess(t, `
        assert(process.listen("jobs"))
        process.listen("jobs", {message = true})
        error("continued after conflicting subscription")
    `)
	ctx, cancel := context.WithTimeout(frame, 5*time.Second)
	defer cancel()
	result, err := tc.scheduler.Execute(ctx, receiver, proc, "", nil)
	require.NoError(t, err)
	require.NotNil(t, result)
	require.NotNil(t, result.Error)
	var conflict apierror.Error
	require.ErrorAs(t, result.Error, &conflict)
	require.Equal(t, apierror.AlreadyExists, conflict.Kind())
	require.Contains(t, result.Error.Error(), "jobs")
}
