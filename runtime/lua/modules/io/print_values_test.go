// SPDX-License-Identifier: MPL-2.0

package io

import (
	"bytes"
	"io"
	"testing"

	"github.com/stretchr/testify/require"
	lua "github.com/wippyai/go-lua"
	ctxapi "github.com/wippyai/runtime/api/context"
	"github.com/wippyai/runtime/api/service/terminal"
)

func TestPrintValuesUseLuaConversion(t *testing.T) {
	l := lua.NewState()
	defer l.Close()
	bindIO(l)
	var stdout, stderr bytes.Buffer
	ctx, _ := ctxapi.OpenFrameContext(ctxapi.NewRootContext())
	require.NoError(t, terminal.WithTerminalContext(ctx, terminal.NewTerminalContext(nil, &stdout, &stderr)))
	l.SetContext(ctx)
	require.NoError(t, l.DoString(`
		local custom = setmetatable({}, {__tostring = function() return "custom" end})
		assert(io.print(true, false, nil, 42, custom, "tail"))
		assert(io.eprint(true, false, nil, 42, custom, "tail"))
	`))
	require.Equal(t, "true\tfalse\tnil\t42\tcustom\ttail\n", stdout.String())
	require.Equal(t, stdout.String(), stderr.String())
}

func TestWriteRetainsExistingConversion(t *testing.T) {
	l := lua.NewState()
	defer l.Close()
	bindIO(l)
	var stdout bytes.Buffer
	ctx, _ := ctxapi.OpenFrameContext(ctxapi.NewRootContext())
	require.NoError(t, terminal.WithTerminalContext(ctx, terminal.NewTerminalContext(nil, &stdout, nil)))
	l.SetContext(ctx)
	require.NoError(t, l.DoString(`
		local custom = setmetatable({}, {__tostring = function() error("must not run") end})
		assert(io.write("head", 42, true, nil, custom, "tail"))
	`))
	require.Equal(t, "head42tail", stdout.String())
}

type failingOutput struct {
	calls, failAt int
}

func (w *failingOutput) Write(p []byte) (int, error) {
	w.calls++
	if w.calls == w.failAt {
		return 0, io.ErrClosedPipe
	}
	return len(p), nil
}

func TestPrintStopsAtFirstWriteError(t *testing.T) {
	for _, method := range []string{"print", "eprint"} {
		t.Run(method, func(t *testing.T) {
			for at := 1; at <= 4; at++ {
				l := lua.NewState()
				bindIO(l)
				w := &failingOutput{failAt: at}
				ctx, frame := ctxapi.OpenFrameContext(ctxapi.NewRootContext())
				require.NoError(t, terminal.WithTerminalContext(ctx, terminal.NewTerminalContext(nil, w, w)))
				l.SetContext(ctx)
				require.NoError(t, l.DoString("ok, err = io."+method+"('a', 'b')"))
				require.Equal(t, lua.LNil, l.GetGlobal("ok"))
				require.IsType(t, (*lua.Error)(nil), l.GetGlobal("err"))
				require.Equal(t, lua.Internal, l.GetGlobal("err").(*lua.Error).Kind())
				require.Equal(t, at, w.calls)
				frame.Close()
				l.Close()
			}
		})
	}
}

type shortOutput struct{}

func (shortOutput) Write([]byte) (int, error) { return 0, nil }

func TestOutputReportsShortWrite(t *testing.T) {
	l := lua.NewState()
	defer l.Close()
	bindIO(l)
	ctx, frame := ctxapi.OpenFrameContext(ctxapi.NewRootContext())
	defer frame.Close()
	require.NoError(t, terminal.WithTerminalContext(ctx, terminal.NewTerminalContext(nil, shortOutput{}, shortOutput{})))
	l.SetContext(ctx)
	for _, method := range []string{"write", "print", "eprint"} {
		require.NoError(t, l.DoString("ok, err = io."+method+"('hello')"))
		require.Equal(t, lua.LNil, l.GetGlobal("ok"))
		require.ErrorIs(t, l.GetGlobal("err").(*lua.Error), io.ErrShortWrite)
	}
}
