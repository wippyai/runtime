// SPDX-License-Identifier: MPL-2.0

package realip

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCreateRealIPMiddleware(t *testing.T) {
	t.Run("extract True-Client-IP from loopback", func(t *testing.T) {
		middleware := CreateRealIPMiddleware(map[string]string{})

		handler := middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, "1.2.3.4", r.RemoteAddr)
			w.WriteHeader(http.StatusOK)
		}))

		req := httptest.NewRequestWithContext(context.Background(), "GET", "/", nil)
		req.RemoteAddr = "127.0.0.1:1234" // loopback is trusted by default
		req.Header.Set("True-Client-IP", "1.2.3.4")
		req.Header.Set("X-Real-IP", "5.6.7.8")
		req.Header.Set("X-Forwarded-For", "9.10.11.12")

		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)

		assert.Equal(t, http.StatusOK, w.Code)
	})

	t.Run("extract X-Real-IP when True-Client-IP not present", func(t *testing.T) {
		middleware := CreateRealIPMiddleware(map[string]string{})

		handler := middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, "5.6.7.8", r.RemoteAddr)
			w.WriteHeader(http.StatusOK)
		}))

		req := httptest.NewRequestWithContext(context.Background(), "GET", "/", nil)
		req.RemoteAddr = "127.0.0.1:1234" // loopback is trusted by default
		req.Header.Set("X-Real-IP", "5.6.7.8")
		req.Header.Set("X-Forwarded-For", "9.10.11.12")

		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)

		assert.Equal(t, http.StatusOK, w.Code)
	})

	t.Run("extract X-Forwarded-For when others not present", func(t *testing.T) {
		middleware := CreateRealIPMiddleware(map[string]string{})

		handler := middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, "9.10.11.12", r.RemoteAddr)
			w.WriteHeader(http.StatusOK)
		}))

		req := httptest.NewRequestWithContext(context.Background(), "GET", "/", nil)
		req.RemoteAddr = "127.0.0.1:1234" // loopback is trusted by default
		req.Header.Set("X-Forwarded-For", "9.10.11.12")

		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)

		assert.Equal(t, http.StatusOK, w.Code)
	})

	t.Run("extract first IP from X-Forwarded-For list", func(t *testing.T) {
		middleware := CreateRealIPMiddleware(map[string]string{})

		handler := middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, "9.10.11.12", r.RemoteAddr)
			w.WriteHeader(http.StatusOK)
		}))

		req := httptest.NewRequestWithContext(context.Background(), "GET", "/", nil)
		req.RemoteAddr = "127.0.0.1:1234" // loopback is trusted by default
		req.Header.Set("X-Forwarded-For", "9.10.11.12, 13.14.15.16, 17.18.19.20")

		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)

		assert.Equal(t, http.StatusOK, w.Code)
	})

	t.Run("no real IP headers - keep original", func(t *testing.T) {
		middleware := CreateRealIPMiddleware(map[string]string{})

		handler := middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, "127.0.0.1:1234", r.RemoteAddr)
			w.WriteHeader(http.StatusOK)
		}))

		req := httptest.NewRequestWithContext(context.Background(), "GET", "/", nil)
		req.RemoteAddr = "127.0.0.1:1234"

		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)

		assert.Equal(t, http.StatusOK, w.Code)
	})

	t.Run("invalid IP in header - keep original", func(t *testing.T) {
		middleware := CreateRealIPMiddleware(map[string]string{})

		handler := middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, "127.0.0.1:1234", r.RemoteAddr)
			w.WriteHeader(http.StatusOK)
		}))

		req := httptest.NewRequestWithContext(context.Background(), "GET", "/", nil)
		req.RemoteAddr = "127.0.0.1:1234"
		req.Header.Set("X-Real-IP", "not-an-ip")

		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)

		assert.Equal(t, http.StatusOK, w.Code)
	})

	t.Run("private IP source trusted by default", func(t *testing.T) {
		middleware := CreateRealIPMiddleware(map[string]string{})

		handler := middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, "1.2.3.4", r.RemoteAddr) // header IP used
			w.WriteHeader(http.StatusOK)
		}))

		req := httptest.NewRequestWithContext(context.Background(), "GET", "/", nil)
		req.RemoteAddr = "192.168.1.1:1234" // RFC 1918, trusted by default
		req.Header.Set("X-Real-IP", "1.2.3.4")

		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)

		assert.Equal(t, http.StatusOK, w.Code)
	})

	t.Run("public IP source not trusted by default", func(t *testing.T) {
		middleware := CreateRealIPMiddleware(map[string]string{})

		handler := middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, "203.0.113.1:1234", r.RemoteAddr) // unchanged, public IP not trusted
			w.WriteHeader(http.StatusOK)
		}))

		req := httptest.NewRequestWithContext(context.Background(), "GET", "/", nil)
		req.RemoteAddr = "203.0.113.1:1234" // public IP, not trusted
		req.Header.Set("X-Real-IP", "1.2.3.4")

		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)

		assert.Equal(t, http.StatusOK, w.Code)
	})

	t.Run("trust_all option trusts any source", func(t *testing.T) {
		middleware := CreateRealIPMiddleware(map[string]string{
			"real_ip.trust_all": "true",
		})

		handler := middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, "1.2.3.4", r.RemoteAddr)
			w.WriteHeader(http.StatusOK)
		}))

		req := httptest.NewRequestWithContext(context.Background(), "GET", "/", nil)
		req.RemoteAddr = "203.0.113.1:1234" // public, trusted only through trust_all
		req.Header.Set("X-Real-IP", "1.2.3.4")

		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)

		assert.Equal(t, http.StatusOK, w.Code)
	})
}

func TestTrustedSubnets(t *testing.T) {
	t.Run("trust request from trusted subnet", func(t *testing.T) {
		middleware := CreateRealIPMiddleware(map[string]string{
			"trusted_subnets": "10.0.0.0/8,172.16.0.0/12",
		})

		handler := middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, "1.2.3.4", r.RemoteAddr)
			w.WriteHeader(http.StatusOK)
		}))

		req := httptest.NewRequestWithContext(context.Background(), "GET", "/", nil)
		req.RemoteAddr = "10.1.2.3:1234"
		req.Header.Set("X-Real-IP", "1.2.3.4")

		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)

		assert.Equal(t, http.StatusOK, w.Code)
	})

	t.Run("don't trust request from untrusted subnet", func(t *testing.T) {
		middleware := CreateRealIPMiddleware(map[string]string{
			"trusted_subnets": "10.0.0.0/8",
		})

		handler := middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, "192.168.1.1:1234", r.RemoteAddr)
			w.WriteHeader(http.StatusOK)
		}))

		req := httptest.NewRequestWithContext(context.Background(), "GET", "/", nil)
		req.RemoteAddr = "192.168.1.1:1234"
		req.Header.Set("X-Real-IP", "1.2.3.4")

		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)

		assert.Equal(t, http.StatusOK, w.Code)
	})

	t.Run("default trusted subnets leave out public addresses", func(t *testing.T) {
		middleware := CreateRealIPMiddleware(map[string]string{})

		handler := middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// A public source is not trusted by default
			assert.Equal(t, "203.0.113.1:1234", r.RemoteAddr)
			w.WriteHeader(http.StatusOK)
		}))

		req := httptest.NewRequestWithContext(context.Background(), "GET", "/", nil)
		req.RemoteAddr = "203.0.113.1:1234"
		req.Header.Set("X-Real-IP", "1.2.3.4")

		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)

		assert.Equal(t, http.StatusOK, w.Code)
	})

	t.Run("IPv6 trusted subnet", func(t *testing.T) {
		middleware := CreateRealIPMiddleware(map[string]string{
			"trusted_subnets": "::1/128,fc00::/7",
		})

		handler := middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, "2001:db8::1", r.RemoteAddr)
			w.WriteHeader(http.StatusOK)
		}))

		req := httptest.NewRequestWithContext(context.Background(), "GET", "/", nil)
		req.RemoteAddr = "[fc00::1]:1234"
		req.Header.Set("X-Real-IP", "2001:db8::1")

		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)

		assert.Equal(t, http.StatusOK, w.Code)
	})
}

// realIPCase is a request through real_ip and the RemoteAddr it should leave.
type realIPCase struct {
	name    string
	options map[string]string
	remote  string
	headers map[string][]string
	want    string
}

// runRealIPCases sends each case through real_ip and checks the RemoteAddr it leaves.
func runRealIPCases(t *testing.T, cases []realIPCase) {
	t.Helper()

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var got string
			next := http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				got = r.RemoteAddr
			})

			req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/", nil)
			req.RemoteAddr = tc.remote
			for name, values := range tc.headers {
				for _, value := range values {
					req.Header.Add(name, value)
				}
			}

			CreateRealIPMiddleware(tc.options)(next).ServeHTTP(httptest.NewRecorder(), req)

			assert.Equal(t, tc.want, got)
		})
	}
}

func TestRightmostXFF(t *testing.T) {
	rightmost := map[string]string{"real_ip.xff.rightmost": "true"}

	runRealIPCases(t, []realIPCase{
		{
			name:    "address appended by the load balancer",
			options: rightmost,
			remote:  "10.2.1.23:54321",
			headers: map[string][]string{"X-Forwarded-For": {"203.0.113.7"}},
			want:    "203.0.113.7",
		},
		{
			name:    "entries the client wrote are ignored",
			options: rightmost,
			remote:  "10.2.1.23:54321",
			headers: map[string][]string{"X-Forwarded-For": {"1.2.3.4, 203.0.113.7"}},
			want:    "203.0.113.7",
		},
		{
			name:    "True-Client-IP and X-Real-IP are ignored",
			options: rightmost,
			remote:  "10.2.1.23:54321",
			headers: map[string][]string{
				"True-Client-IP":  {"10.2.0.5"},
				"X-Real-IP":       {"1.2.3.4"},
				"X-Forwarded-For": {"203.0.113.7"},
			},
			want: "203.0.113.7",
		},
		{
			name:    "without X-Forwarded-For the peer address is kept",
			options: rightmost,
			remote:  "10.2.1.23:54321",
			headers: map[string][]string{"X-Real-IP": {"1.2.3.4"}},
			want:    "10.2.1.23:54321",
		},
		{
			name:    "True-Client-IP alone is not read",
			options: rightmost,
			remote:  "10.2.1.23:54321",
			headers: map[string][]string{"True-Client-IP": {"6.6.6.6"}},
			want:    "10.2.1.23:54321",
		},
		{
			name:    "trusted proxies on the right are skipped",
			options: rightmost,
			remote:  "127.0.0.1:41000",
			headers: map[string][]string{"X-Forwarded-For": {"1.2.3.4, 203.0.113.7, 10.2.1.23"}},
			want:    "203.0.113.7",
		},
		{
			name:    "client behind its own proxy resolves to that proxy",
			options: rightmost,
			remote:  "10.2.1.23:54321",
			headers: map[string][]string{"X-Forwarded-For": {"192.168.1.10, 198.51.100.20"}},
			want:    "198.51.100.20",
		},
		{
			name:    "every line of X-Forwarded-For is read",
			options: rightmost,
			remote:  "10.2.1.23:54321",
			headers: map[string][]string{"X-Forwarded-For": {"203.0.113.7", "10.2.1.99"}},
			want:    "203.0.113.7",
		},
		{
			name:    "lines are read last first, each from the right",
			options: rightmost,
			remote:  "127.0.0.1:41000",
			headers: map[string][]string{"X-Forwarded-For": {"6.6.6.6", "203.0.113.7", "10.2.1.99"}},
			want:    "203.0.113.7",
		},
		{
			name:    "an invalid entry in an earlier line ends the walk",
			options: rightmost,
			remote:  "10.2.1.23:54321",
			headers: map[string][]string{"X-Forwarded-For": {"6.6.6.6, not-an-ip", "10.2.1.99"}},
			want:    "10.2.1.99",
		},
		{
			name:    "empty entries are skipped",
			options: rightmost,
			remote:  "10.2.1.23:54321",
			headers: map[string][]string{"X-Forwarded-For": {"203.0.113.7,, "}},
			want:    "203.0.113.7",
		},
		{
			name:    "an invalid entry left of the client is not read",
			options: rightmost,
			remote:  "10.2.1.23:54321",
			headers: map[string][]string{"X-Forwarded-For": {"not-an-ip, 203.0.113.7"}},
			want:    "203.0.113.7",
		},
		{
			name:    "an invalid entry ends the walk",
			options: rightmost,
			remote:  "10.2.1.23:54321",
			headers: map[string][]string{"X-Forwarded-For": {"203.0.113.7, not-an-ip"}},
			want:    "10.2.1.23:54321",
		},
		{
			name:    "the last valid entry before an invalid one is used",
			options: rightmost,
			remote:  "10.2.1.23:54321",
			headers: map[string][]string{"X-Forwarded-For": {"not-an-ip, 10.2.0.9"}},
			want:    "10.2.0.9",
		},
		{
			name:    "every entry trusted gives the leftmost",
			options: rightmost,
			remote:  "10.2.1.23:54321",
			headers: map[string][]string{"X-Forwarded-For": {"10.2.5.5, 10.2.1.99"}},
			want:    "10.2.5.5",
		},
		{
			name:    "IPv6 client",
			options: rightmost,
			remote:  "[fd00::1]:41000",
			headers: map[string][]string{"X-Forwarded-For": {"2001:db8::1, 2001:db8::7"}},
			want:    "2001:db8::7",
		},
		{
			name:    "untrusted peer is not rewritten",
			options: rightmost,
			remote:  "203.0.113.50:4444",
			headers: map[string][]string{"X-Forwarded-For": {"203.0.113.7"}},
			want:    "203.0.113.50:4444",
		},
		{
			name:    "default subnets count a private client as a proxy",
			options: rightmost,
			remote:  "10.2.1.23:54321",
			headers: map[string][]string{"X-Forwarded-For": {"1.2.3.4, 192.168.7.7"}},
			want:    "1.2.3.4",
		},
		{
			name: "configured subnets decide which entries are proxies",
			options: map[string]string{
				"real_ip.xff.rightmost":   "true",
				"real_ip.trusted.subnets": "10.2.0.0/16",
			},
			remote:  "10.2.1.23:54321",
			headers: map[string][]string{"X-Forwarded-For": {"1.2.3.4, 192.168.7.7"}},
			want:    "192.168.7.7",
		},
		{
			name: "trust_all skips no entry",
			options: map[string]string{
				"real_ip.xff.rightmost": "true",
				"real_ip.trust_all":     "true",
			},
			remote:  "198.51.100.1:5555",
			headers: map[string][]string{"X-Forwarded-For": {"1.2.3.4, 10.2.1.23"}},
			want:    "10.2.1.23",
		},
	})
}

func TestRightmostXFFEntryForms(t *testing.T) {
	rightmost := map[string]string{"real_ip.xff.rightmost": "true"}

	runRealIPCases(t, []realIPCase{
		{
			name:    "IPv4 address with a port",
			options: rightmost,
			remote:  "10.2.1.23:54321",
			headers: map[string][]string{"X-Forwarded-For": {"6.6.6.6, 203.0.113.7:51234"}},
			want:    "203.0.113.7",
		},
		{
			name:    "IPv6 address in brackets with a port",
			options: rightmost,
			remote:  "10.2.1.23:54321",
			headers: map[string][]string{"X-Forwarded-For": {"6.6.6.6, [2001:db8::7]:443"}},
			want:    "2001:db8::7",
		},
		{
			name:    "IPv6 address in brackets without a port",
			options: rightmost,
			remote:  "10.2.1.23:54321",
			headers: map[string][]string{"X-Forwarded-For": {"6.6.6.6, [2001:db8::7]"}},
			want:    "2001:db8::7",
		},
		{
			name:    "client entry with a port behind nginx",
			options: rightmost,
			remote:  "127.0.0.1:41000",
			headers: map[string][]string{"X-Forwarded-For": {"6.6.6.6, 203.0.113.7:51234, 10.2.1.23"}},
			want:    "203.0.113.7",
		},
		{
			name:    "a port that is not a number makes the entry invalid",
			options: rightmost,
			remote:  "10.2.1.23:54321",
			headers: map[string][]string{"X-Forwarded-For": {"6.6.6.6, 203.0.113.7:http"}},
			want:    "10.2.1.23:54321",
		},
		{
			name:    "a port above 65535 makes the entry invalid",
			options: rightmost,
			remote:  "10.2.1.23:54321",
			headers: map[string][]string{"X-Forwarded-For": {"6.6.6.6, 203.0.113.7:65536"}},
			want:    "10.2.1.23:54321",
		},
		{
			name:    "IPv4 address in brackets with a port",
			options: rightmost,
			remote:  "10.2.1.23:54321",
			headers: map[string][]string{"X-Forwarded-For": {"6.6.6.6, [203.0.113.7]:80"}},
			want:    "203.0.113.7",
		},
		{
			name:    "an address with a zone is invalid",
			options: rightmost,
			remote:  "10.2.1.23:54321",
			headers: map[string][]string{"X-Forwarded-For": {"6.6.6.6, [fe80::1%eth0]:80"}},
			want:    "10.2.1.23:54321",
		},
		{
			name:    "IPv4-mapped proxy address is trusted",
			options: rightmost,
			remote:  "127.0.0.1:41000",
			headers: map[string][]string{"X-Forwarded-For": {"6.6.6.6, 203.0.113.7, ::ffff:10.2.1.23"}},
			want:    "203.0.113.7",
		},
		{
			name:    "IPv4-mapped client address is written as IPv4",
			options: rightmost,
			remote:  "10.2.1.23:54321",
			headers: map[string][]string{"X-Forwarded-For": {"::ffff:203.0.113.7"}},
			want:    "203.0.113.7",
		},
		{
			name:    "IPv6 client address is written in canonical form",
			options: rightmost,
			remote:  "10.2.1.23:54321",
			headers: map[string][]string{"X-Forwarded-For": {"2001:DB8:0:0::7"}},
			want:    "2001:db8::7",
		},
	})
}

func TestRightmostXFFOptionValues(t *testing.T) {
	headers := map[string][]string{"X-Forwarded-For": {"1.2.3.4, 203.0.113.7"}}

	runRealIPCases(t, []realIPCase{
		{
			name:    `value "True"`,
			options: map[string]string{"real_ip.xff.rightmost": "True"},
			remote:  "10.2.1.23:54321",
			headers: headers,
			want:    "203.0.113.7",
		},
		{
			name:    `value "1"`,
			options: map[string]string{"real_ip.xff.rightmost": "1"},
			remote:  "10.2.1.23:54321",
			headers: headers,
			want:    "203.0.113.7",
		},
		{
			name:    "value with spaces around it",
			options: map[string]string{"real_ip.xff.rightmost": " true "},
			remote:  "10.2.1.23:54321",
			headers: headers,
			want:    "203.0.113.7",
		},
		{
			name:    "false keeps the default order",
			options: map[string]string{"real_ip.xff.rightmost": "false"},
			remote:  "10.2.1.23:54321",
			headers: headers,
			want:    "1.2.3.4",
		},
		{
			name: `trust_all needs exactly "true"`,
			options: map[string]string{
				"real_ip.xff.rightmost": "true",
				"real_ip.trust_all":     "True",
			},
			remote:  "198.51.100.1:5555",
			headers: headers,
			want:    "198.51.100.1:5555",
		},
		{
			name: "legacy trusted_subnets key",
			options: map[string]string{
				"real_ip.xff.rightmost": "true",
				"trusted_subnets":       "10.2.0.0/16",
			},
			remote:  "10.2.1.23:54321",
			headers: map[string][]string{"X-Forwarded-For": {"1.2.3.4, 192.168.7.7"}},
			want:    "192.168.7.7",
		},
	})
}

func TestRightmostXFFBehindNginx(t *testing.T) {
	headers := map[string][]string{
		"X-Forwarded-For": {"6.6.6.6, 203.0.113.7, 10.2.1.23"},
		"X-Real-IP":       {"10.2.1.23"},
	}

	runRealIPCases(t, []realIPCase{
		{
			name: "nginx on IPv6 loopback",
			options: map[string]string{
				"real_ip.xff.rightmost":   "true",
				"real_ip.trusted.subnets": "127.0.0.0/8,::1/128,10.2.1.0/24,10.2.2.0/24,10.2.3.0/24",
			},
			remote:  "[::1]:41000",
			headers: headers,
			want:    "203.0.113.7",
		},
		{
			name: "loopback and the ALB subnets",
			options: map[string]string{
				"real_ip.xff.rightmost":   "true",
				"real_ip.trusted.subnets": "127.0.0.0/8,10.2.1.0/24,10.2.2.0/24,10.2.3.0/24",
			},
			remote:  "127.0.0.1:41000",
			headers: headers,
			want:    "203.0.113.7",
		},
		{
			name: "without loopback the peer is not trusted",
			options: map[string]string{
				"real_ip.xff.rightmost":   "true",
				"real_ip.trusted.subnets": "10.2.1.0/24,10.2.2.0/24,10.2.3.0/24",
			},
			remote:  "127.0.0.1:41000",
			headers: headers,
			want:    "127.0.0.1:41000",
		},
		{
			name: "without the ALB subnets the ALB address is used",
			options: map[string]string{
				"real_ip.xff.rightmost":   "true",
				"real_ip.trusted.subnets": "127.0.0.0/8",
			},
			remote:  "127.0.0.1:41000",
			headers: headers,
			want:    "10.2.1.23",
		},
	})
}

func TestRightmostXFFConfig(t *testing.T) {
	tests := []struct {
		options map[string]string
		name    string
		loads   bool
	}{
		{name: `value "yes"`, options: map[string]string{"real_ip.xff.rightmost": "yes"}},
		{name: `value "on"`, options: map[string]string{"real_ip.xff.rightmost": "on"}},
		{name: `value "enabled"`, options: map[string]string{"real_ip.xff.rightmost": "enabled"}},
		{
			name: "a subnet that is not a CIDR block",
			options: map[string]string{
				"real_ip.xff.rightmost":   "true",
				"real_ip.trusted.subnets": "127.0.0.0/8,10.2.3.0./24",
			},
		},
		{
			name: "an address without a mask",
			options: map[string]string{
				"real_ip.xff.rightmost":   "true",
				"real_ip.trusted.subnets": "127.0.0.1,10.2.1.0/24",
			},
		},
		{
			name: "a list with no block",
			options: map[string]string{
				"real_ip.xff.rightmost":   "true",
				"real_ip.trusted.subnets": " , ",
			},
		},
		{
			name: "an invalid subnet under the legacy key",
			options: map[string]string{
				"real_ip.xff.rightmost": "true",
				"trusted_subnets":       "10.2.0.0/16;127.0.0.0/8",
			},
		},
		{
			name:    "an empty value leaves the mode off",
			options: map[string]string{"real_ip.xff.rightmost": ""},
			loads:   true,
		},
		{
			name: "an invalid subnet with the mode off",
			options: map[string]string{
				"real_ip.xff.rightmost":   "false",
				"real_ip.trusted.subnets": "garbage",
			},
			loads: true,
		},
		{
			name:    "an invalid subnet without the option",
			options: map[string]string{"real_ip.trusted.subnets": "garbage"},
			loads:   true,
		},
		{
			name: "subnets are not read with trust_all",
			options: map[string]string{
				"real_ip.xff.rightmost":   "true",
				"real_ip.trust_all":       "true",
				"real_ip.trusted.subnets": "garbage",
			},
			loads: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			middleware := CreateRealIPMiddleware(tc.options)
			if tc.loads {
				assert.NotNil(t, middleware)
			} else {
				assert.Nil(t, middleware)
			}
		})
	}
}

func TestDefaultOrderEntryForms(t *testing.T) {
	runRealIPCases(t, []realIPCase{
		{
			name:    "the address is set as written",
			options: map[string]string{},
			remote:  "10.2.1.23:54321",
			headers: map[string][]string{"X-Forwarded-For": {"2001:DB8::7"}},
			want:    "2001:DB8::7",
		},
		{
			name:    "an entry with a port is not an address",
			options: map[string]string{},
			remote:  "10.2.1.23:54321",
			headers: map[string][]string{"X-Forwarded-For": {"203.0.113.7:51234"}},
			want:    "10.2.1.23:54321",
		},
	})
}

func BenchmarkRightmostXFF(b *testing.B) {
	benchmarks := []struct {
		name    string
		options map[string]string
		remote  string
		xff     string
		want    string
	}{
		{
			name:    "16KB of client entries behind a load balancer",
			options: map[string]string{"real_ip.xff.rightmost": "true"},
			remote:  "10.2.1.23:54321",
			xff:     strings.Repeat("6.6.6.6, ", 1800) + "203.0.113.7",
			want:    "203.0.113.7",
		},
		{
			name:    "1MB of empty entries from a trusted peer",
			options: map[string]string{"real_ip.xff.rightmost": "true", "real_ip.trust_all": "true"},
			remote:  "198.51.100.9:5555",
			xff:     "203.0.113.7" + strings.Repeat(",", 1<<20),
			want:    "203.0.113.7",
		},
		{
			name:    "16KB of trusted entries from a trusted peer",
			options: map[string]string{"real_ip.xff.rightmost": "true"},
			remote:  "10.2.1.23:54321",
			xff:     strings.Repeat("10.0.0.1, ", 1600) + "10.0.0.2",
			want:    "10.0.0.1",
		},
	}

	for _, bm := range benchmarks {
		b.Run(bm.name, func(b *testing.B) {
			next := http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})
			handler := CreateRealIPMiddleware(bm.options)(next)

			req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/", nil)
			req.Header.Set("X-Forwarded-For", bm.xff)
			w := httptest.NewRecorder()

			b.ReportAllocs()
			for b.Loop() {
				req.RemoteAddr = bm.remote
				handler.ServeHTTP(w, req)
			}

			if req.RemoteAddr != bm.want {
				b.Fatalf("RemoteAddr = %q, want %q", req.RemoteAddr, bm.want)
			}
		})
	}
}

func TestParseTrustedSubnets(t *testing.T) {
	t.Run("parse valid CIDR blocks", func(t *testing.T) {
		subnets := parseTrustedSubnets("10.0.0.0/8,172.16.0.0/12,192.168.0.0/16")
		require.Len(t, subnets, 3)
	})

	t.Run("parse with spaces", func(t *testing.T) {
		subnets := parseTrustedSubnets("10.0.0.0/8 , 172.16.0.0/12 , 192.168.0.0/16")
		require.Len(t, subnets, 3)
	})

	t.Run("skip invalid CIDR blocks", func(t *testing.T) {
		subnets := parseTrustedSubnets("10.0.0.0/8,invalid,172.16.0.0/12")
		require.Len(t, subnets, 2)
	})

	t.Run("empty string returns nil", func(t *testing.T) {
		subnets := parseTrustedSubnets("")
		assert.Nil(t, subnets)
	})
}

func TestShouldTrust(t *testing.T) {
	_, subnet1, _ := net.ParseCIDR("10.0.0.0/8")
	_, subnet2, _ := net.ParseCIDR("172.16.0.0/12")
	subnets := []*net.IPNet{subnet1, subnet2}

	t.Run("trust IP in subnet", func(t *testing.T) {
		assert.True(t, shouldTrust("10.1.2.3:1234", subnets))
	})

	t.Run("don't trust IP outside subnet", func(t *testing.T) {
		assert.False(t, shouldTrust("192.168.1.1:1234", subnets))
	})

	t.Run("trust all when no subnets", func(t *testing.T) {
		assert.True(t, shouldTrust("192.168.1.1:1234", nil))
	})

	t.Run("handle IP without port", func(t *testing.T) {
		assert.True(t, shouldTrust("10.1.2.3", subnets))
	})

	t.Run("reject invalid IP", func(t *testing.T) {
		assert.False(t, shouldTrust("not-an-ip", subnets))
	})
}

func TestExtractRealIP(t *testing.T) {
	t.Run("extract from True-Client-IP", func(t *testing.T) {
		req := httptest.NewRequestWithContext(context.Background(), "GET", "/", nil)
		req.Header.Set("True-Client-IP", "1.2.3.4")
		assert.Equal(t, "1.2.3.4", extractRealIP(req))
	})

	t.Run("extract from X-Real-IP", func(t *testing.T) {
		req := httptest.NewRequestWithContext(context.Background(), "GET", "/", nil)
		req.Header.Set("X-Real-IP", "5.6.7.8")
		assert.Equal(t, "5.6.7.8", extractRealIP(req))
	})

	t.Run("extract from X-Forwarded-For", func(t *testing.T) {
		req := httptest.NewRequestWithContext(context.Background(), "GET", "/", nil)
		req.Header.Set("X-Forwarded-For", "9.10.11.12")
		assert.Equal(t, "9.10.11.12", extractRealIP(req))
	})

	t.Run("extract first from X-Forwarded-For list", func(t *testing.T) {
		req := httptest.NewRequestWithContext(context.Background(), "GET", "/", nil)
		req.Header.Set("X-Forwarded-For", "9.10.11.12, 13.14.15.16")
		assert.Equal(t, "9.10.11.12", extractRealIP(req))
	})

	t.Run("return empty for no headers", func(t *testing.T) {
		req := httptest.NewRequestWithContext(context.Background(), "GET", "/", nil)
		assert.Equal(t, "", extractRealIP(req))
	})

	t.Run("return empty for invalid IP", func(t *testing.T) {
		req := httptest.NewRequestWithContext(context.Background(), "GET", "/", nil)
		req.Header.Set("X-Real-IP", "not-an-ip")
		assert.Equal(t, "", extractRealIP(req))
	})
}
