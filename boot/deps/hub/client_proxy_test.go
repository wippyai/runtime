// SPDX-License-Identifier: MPL-2.0

package hub

import (
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// net/http reads the proxy variables once per process, so the request runs in a
// child process.
func TestClientUsesProxyFromEnvironment(t *testing.T) {
	if os.Getenv("WIPPY_TEST_PROXY_CHILD") == "1" {
		c, err := NewClient(Options{BaseURL: "https://hub.invalid"})
		require.NoError(t, err)
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://hub.invalid/", nil)
		require.NoError(t, err)
		resp, err := c.httpClient.Do(req)
		if resp != nil {
			_ = resp.Body.Close()
		}
		require.Error(t, err)
		return
	}

	targets := make(chan string, 1)
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targets <- r.Method + " " + r.Host
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer proxy.Close()

	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestClientUsesProxyFromEnvironment$")
	cmd.Env = append(os.Environ(),
		"WIPPY_TEST_PROXY_CHILD=1",
		"HTTPS_PROXY="+proxy.URL, "https_proxy="+proxy.URL,
		"NO_PROXY=", "no_proxy=")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, string(out))

	select {
	case target := <-targets:
		assert.Equal(t, "CONNECT hub.invalid:443", target)
	default:
		t.Fatal("the client did not use the proxy")
	}
}
