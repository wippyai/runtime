// SPDX-License-Identifier: MPL-2.0

package engine

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	lua "github.com/wippyai/go-lua"
	ctxapi "github.com/wippyai/runtime/api/context"
	"github.com/wippyai/runtime/api/payload"
	"github.com/wippyai/runtime/api/process"
	luapayload "github.com/wippyai/runtime/runtime/lua/engine/payload"
	systempayload "github.com/wippyai/runtime/system/payload"
)

func TestProcessInputConversion(t *testing.T) {
	tc := systempayload.NewTranscoder()
	luapayload.Register(tc)
	luapayload.RegisterMsgPack(tc)
	root := payload.WithTranscoder(ctxapi.NewRootContext(), tc)
	for name, bad := range map[string]payload.Payload{
		"json":                       payload.NewPayload([]byte("{"), payload.JSON),
		"msgpack":                    payload.NewPayload([]byte{0xd9}, payload.MsgPack),
		"invalid Lua representation": payload.NewPayload("raw", payload.Lua),
	} {
		t.Run(name, func(t *testing.T) {
			p := mustNewProcess(t, WithScript(`
				initialized = true
				return {main = function(...) return select("#", ...) end}
			`, "input.lua"))
			defer p.Close()
			ctx, frame := ctxapi.OpenFrameContext(root)
			err := p.Init(ctx, "main", payload.Payloads{payload.NewString("ok"), bad})
			require.NoError(t, frame.Close())
			require.ErrorContains(t, err, "argument 2")
			require.Nil(t, p.mainTask)
			require.Empty(t, p.threads)
			require.Equal(t, lua.LNil, p.state.GetGlobal("initialized"))

			ctx, frame = ctxapi.OpenFrameContext(root)
			defer frame.Close()
			good := payload.Payloads{
				nil,
				payload.NewPayload(lua.LNil, payload.Lua),
				payload.NewPayload([]byte("null"), payload.JSON),
				payload.NewPayload([]byte{0xc0}, payload.MsgPack),
			}
			require.NoError(t, p.Init(ctx, "main", good))
			require.Equal(t, []lua.LValue{lua.LNil, lua.LNil, lua.LNil, lua.LNil}, p.mainTask.Resumed)
			var out process.StepOutput
			require.NoError(t, p.Step(nil, &out))
			require.Equal(t, process.StepDone, out.Status())
			require.Equal(t, "4", out.Result().Data().(lua.LValue).String())
		})
	}
}

type inputTranscoder struct {
	payload.Transcoder
	result payload.Payload
	err    error
}

func (tc inputTranscoder) Transcode(payload.Payload, payload.Format) (payload.Payload, error) {
	return tc.result, tc.err
}

func TestProcessInputTranscoderFailures(t *testing.T) {
	for name, tc := range map[string]payload.Transcoder{
		"missing":      nil,
		"wrong format": inputTranscoder{result: payload.NewString("bad")},
		"no result":    inputTranscoder{},
		"canceled":     inputTranscoder{err: context.Canceled},
	} {
		t.Run(name, func(t *testing.T) {
			p := mustNewProcess(t, WithScript("return ...", "input.lua"))
			defer p.Close()
			root := ctxapi.NewRootContext()
			if tc != nil {
				root = payload.WithTranscoder(root, tc)
			}
			ctx, frame := ctxapi.OpenFrameContext(root)
			defer frame.Close()
			input := payload.NewString("value")
			err := p.Init(ctx, "", payload.Payloads{input})
			require.ErrorContains(t, err, "argument 1")
			if name == "canceled" {
				require.ErrorIs(t, err, context.Canceled)
			}
			require.Nil(t, p.mainTask)
			require.Equal(t, lua.LNil, PayloadsToLua(ctx, p.state, payload.Payloads{input}))
		})
	}
}
