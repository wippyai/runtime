// SPDX-License-Identifier: MPL-2.0

package client

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	httpapi "github.com/wippyai/runtime/api/service/http"
)

func TestConfiguredPoolTimeout(t *testing.T) {
	const configured = 7 * time.Second
	pool := NewClientPoolWithConfig(PoolConfig{Timeout: configured})
	defer pool.Close()
	svc := &countingService{id: "test"}
	for _, tc := range []struct {
		name            string
		requested, want time.Duration
	}{
		{"omitted", 0, configured},
		{"nonpositive", -time.Second, configured},
		{"explicit built-in default", 30 * time.Second, 30 * time.Second},
		{"explicit override", 2 * time.Second, 2 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, pool.GetClient(tc.requested, "").Timeout, "ordinary client")
			assert.Equal(t, tc.want, pool.GetClient(tc.requested, "test.sock").Timeout, "socket client")
			assert.Equal(t, tc.want, pool.GetClientWithDialer(tc.requested, "network:test", svc).Timeout, "custom dialer")
			c, err := pool.GetClientWithTLS(tc.requested, "", &httpapi.TLSConfig{})
			require.NoError(t, err)
			assert.Equal(t, tc.want, c.Timeout, "TLS client")
		})
	}
	assert.Same(t, pool.GetClient(0, ""), pool.GetClient(configured, ""))
}
