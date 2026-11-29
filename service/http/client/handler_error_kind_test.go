// SPDX-License-Identifier: MPL-2.0

package client

import (
	"context"
	"io"
	"log"
	"net"
	http "net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	apierror "github.com/wippyai/runtime/api/error"
	httpapi "github.com/wippyai/runtime/api/service/http"
)

func closedListenerURL(t *testing.T) string {
	t.Helper()
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	address := listener.Addr().String()
	require.NoError(t, listener.Close())
	return "http://" + address + "/"
}

func TestTransportFailureKinds(t *testing.T) {
	hold := make(chan struct{})
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		<-hold
	}))
	defer slow.Close()
	defer close(hold)

	reset := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		conn, _, err := w.(http.Hijacker).Hijack()
		require.NoError(t, err)
		_ = conn.(*net.TCPConn).SetLinger(0)
		_ = conn.Close()
	}))
	defer reset.Close()

	untrusted := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	untrusted.Config.ErrorLog = log.New(io.Discard, "", 0)
	untrusted.StartTLS()
	defer untrusted.Close()

	cases := []struct {
		name string
		req  *httpapi.RequestCmd
		kind apierror.Kind
	}{
		{"connection refused", &httpapi.RequestCmd{Method: http.MethodGet, URL: closedListenerURL(t)}, apierror.Unavailable},
		{"dns failure", &httpapi.RequestCmd{Method: http.MethodGet, URL: "http://host.invalid/"}, apierror.Unavailable},
		{"connection reset", &httpapi.RequestCmd{Method: http.MethodGet, URL: reset.URL}, apierror.Unavailable},
		{"tls handshake", &httpapi.RequestCmd{Method: http.MethodGet, URL: untrusted.URL}, apierror.Unavailable},
		{"timeout", &httpapi.RequestCmd{Method: http.MethodGet, URL: slow.URL, Timeout: 50 * time.Millisecond}, apierror.Timeout},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			response := executeRequest(context.Background(), NewClientPool(), nil, tc.req, false)
			requireErrorOnly(t, response)
			require.Equal(t, tc.kind, response.Kind)
		})
	}
}

func TestRequestShapeFailureIsUnclassified(t *testing.T) {
	response := executeRequest(context.Background(), NewClientPool(), nil, &httpapi.RequestCmd{
		Method: http.MethodGet,
		URL:    "ftp://local.invalid/",
	}, false)

	requireErrorOnly(t, response)
	require.Empty(t, response.Kind)
}
