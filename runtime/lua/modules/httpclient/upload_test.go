// SPDX-License-Identifier: MPL-2.0

package httpclient

import (
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	lua "github.com/wippyai/go-lua"
	"github.com/wippyai/runtime/api/attrs"
	ctxapi "github.com/wippyai/runtime/api/context"
	"github.com/wippyai/runtime/api/registry"
	"github.com/wippyai/runtime/api/security"
	securitysystem "github.com/wippyai/runtime/system/security"
)

type uploadPolicy struct{}

func (uploadPolicy) ID() registry.ID { return registry.NewID("tests", "upload") }
func (uploadPolicy) Evaluate(_ security.Actor, action, resource string, _ attrs.Bag) security.Result {
	if action == "http_client.request" && resource == "https://192.0.2.1/import" {
		return security.Allow
	}
	return security.Deny
}

type interruptedUpload struct{}

func (interruptedUpload) Read(p []byte) (int, error) { return copy(p, "prefix"), io.ErrUnexpectedEOF }

// Stop at the coroutine boundary. No dispatcher or network is involved.
func TestUploadDispatch(t *testing.T) {
	for _, tc := range []struct {
		name, call, source string
		reader             any
		want, problem      string
	}{
		{"partial read", "http_client.post(url,opts)", "reader=src", interruptedUpload{}, "", "unexpected EOF"},
		{"string reader", "http_client.post(url,opts)", "reader='oops'", nil, "", "reader"},
		{"batch string reader", "http_client.request_batch({{'POST',url,opts}})", "reader='oops'", nil, "", "reader"},
		{"invalid reader", "http_client.request('post',url,opts)", "reader=src", struct{}{}, "", "reader"},
		{"empty userdata", "http_client.post(url,opts)", "reader=src", nil, "", "reader"},
		{"batch reader", "http_client.request_batch({{'GET',url},{'POST',url,opts}})", "reader=src", strings.NewReader("contents"), "", "reader"},
		{"empty content", "http_client.post(url,opts)", "content=''", nil, "", ""},
		{"reader success", "http_client.request('post',url,opts)", "reader=src", strings.NewReader("contents"), "contents", ""},
		{"batch empty content", "http_client.request_batch({{'POST',url,opts}})", "content=''", nil, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, frame := ctxapi.OpenFrameContext(ctxapi.NewRootContext())
			defer ctxapi.ReleaseFrameContext(frame)
			require.NoError(t, security.SetActor(ctx, security.Actor{ID: "upload-test"}))
			require.NoError(t, security.SetScope(ctx, securitysystem.NewScope([]security.Policy{uploadPolicy{}})))
			l := lua.NewState()
			defer l.Close()
			l.SetContext(ctx)
			bind(l)
			src := l.NewUserData()
			src.Value = tc.reader
			l.SetGlobal("src", src)
			fn, err := l.LoadString("local url='https://192.0.2.1/import' local opts={files={{name='doc',filename='data.txt'," + tc.source + "}}} return " + tc.call)
			require.NoError(t, err)
			th, cancel := l.NewThread()
			if cancel != nil {
				defer cancel()
			}
			th.SetContext(ctx)
			state, v, err := l.Resume(th, fn)
			require.NoError(t, err)
			if state == lua.ResumeYield {
				switch y := v[len(v)-1].(type) {
				case *RequestYield:
					defer y.Release()
					require.Empty(t, tc.problem)
					require.Len(t, y.Files, 1)
					require.Equal(t, tc.want, string(y.Files[0].Data))
				case *RequestBatchYield:
					defer y.Release()
					require.Empty(t, tc.problem)
					require.Len(t, y.Requests, 1)
					require.Len(t, y.Requests[0].Files, 1)
					require.Equal(t, tc.want, string(y.Requests[0].Files[0].Data))
				default:
					t.Fatalf("unexpected yield %T", y)
				}
				return
			}
			require.NotEmpty(t, tc.problem)
			require.Len(t, v, 2)
			require.Equal(t, lua.LNil, v[0])
			require.Contains(t, v[1].String(), tc.problem)
		})
	}
}
