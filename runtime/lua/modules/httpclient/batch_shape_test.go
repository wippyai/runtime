// SPDX-License-Identifier: MPL-2.0

package httpclient

import (
	"testing"

	"github.com/stretchr/testify/require"
	lua "github.com/wippyai/go-lua"
	"github.com/wippyai/runtime/api/attrs"
	ctxapi "github.com/wippyai/runtime/api/context"
	"github.com/wippyai/runtime/api/registry"
	"github.com/wippyai/runtime/api/security"
	securitysystem "github.com/wippyai/runtime/system/security"
)

type batchShapePolicy struct{}

func (batchShapePolicy) ID() registry.ID { return registry.NewID("tests", "batch-shape") }
func (batchShapePolicy) Evaluate(_ security.Actor, action, resource string, _ attrs.Bag) security.Result {
	if action == "http_client.request" && resource == "https://192.0.2.1/import" {
		return security.Allow
	}
	return security.Deny
}

func TestBatchShape(t *testing.T) {
	ctx, frame := ctxapi.OpenFrameContext(ctxapi.NewRootContext())
	defer ctxapi.ReleaseFrameContext(frame)
	require.NoError(t, security.SetActor(ctx, security.Actor{ID: "batch-shape-test"}))
	require.NoError(t, security.SetScope(ctx, securitysystem.NewScope([]security.Policy{batchShapePolicy{}})))
	l := lua.NewState()
	defer l.Close()
	l.SetContext(ctx)
	bind(l)
	l.SetGlobal("url", lua.LString("https://192.0.2.1/import"))
	// Go callers can supply a logically dense Lua array using hash slots.
	hashBatch := l.NewTable()
	for i, method := range []string{"GET", "POST"} {
		request := l.NewTable()
		request.RawSetInt(1, lua.LString(method))
		request.RawSetInt(2, l.GetGlobal("url"))
		if method == "POST" {
			options := l.NewTable()
			options.RawSetString("body", lua.LString("payload"))
			request.RawSetInt(3, options)
		}
		hashBatch.RawSetH(lua.LNumber(i+1), request)
	}
	l.SetGlobal("hash_batch", hashBatch)
	require.NoError(t, l.DoString("local ok = pcall(http_client.request_batch, {}) assert(not ok)"))
	for _, tc := range []struct{ name, input, problem string }{
		{"hash-backed ordered tuples", "hash_batch", ""},
		{"only named key", "{extra={'GET',url}}", "dense array"},
		{"only distant key", "{[1000000]={'GET',url}}", "dense array"},
		{"hole", "{[1]={'GET',url},[3]={'HEAD',url}}", "dense array"},
		{"non-array key", "{{'GET',url},extra={'GET',url}}", "dense array"},
		{"named tuple", "{{method='GET',url=url}}", "method must be a string"},
		{"streaming", "{{'GET',url},{'GET',url,{stream=true}}}", "streaming not supported"},
		{"missing method", "{{nil,url}}", "method must be a string"},
		{"missing URL", "{{'GET'}}", "URL must be a string"},
		{"non-table options", "{{'GET',url},{'POST',url,'payload'}}", "options must be a table"},
		{"ordered tuples", "{{'get',url},{'post',url,{body='payload'}}}", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fn, err := l.LoadString("return http_client.request_batch(" + tc.input + ")")
			require.NoError(t, err)
			th, cancel := l.NewThread()
			if cancel != nil {
				defer cancel()
			}
			th.SetContext(ctx)
			state, v, err := l.Resume(th, fn)
			require.NoError(t, err)
			if state == lua.ResumeYield {
				y := v[len(v)-1].(*RequestBatchYield)
				defer y.Release()
				require.Empty(t, tc.problem)
				require.Len(t, y.Requests, 2)
				require.Equal(t, "GET", y.Requests[0].Method)
				require.Equal(t, "POST", y.Requests[1].Method)
				require.Equal(t, "payload", string(y.Requests[1].Body))
				return
			}
			require.NotEmpty(t, tc.problem)
			require.Len(t, v, 2)
			require.Equal(t, lua.LNil, v[0])
			luaErr, ok := v[1].(*lua.Error)
			require.True(t, ok)
			require.Equal(t, lua.Invalid, luaErr.Kind())
			require.Equal(t, lua.TernaryFalse, luaErr.Retryable())
			require.Contains(t, luaErr.String(), tc.problem)
		})
	}
}
