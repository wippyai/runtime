// SPDX-License-Identifier: MPL-2.0

//go:build !race

package realip

import (
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestRightmostXFFAllocations checks that the walk reads nothing left of the entry it
// stops at, so the entries a client writes there cost nothing, and that it allocates
// once for each entry it reads and once for the result.
func TestRightmostXFFAllocations(t *testing.T) {
	trusted := parseTrustedSubnets(defaultTrustedSubnets)
	short := http.Header{"X-Forwarded-For": {"6.6.6.6, 203.0.113.7", "10.2.1.99"}}
	long := http.Header{"X-Forwarded-For": {strings.Repeat("6.6.6.6, ", 2000) + "203.0.113.7", "10.2.1.99"}}

	var got string
	shortAllocs := testing.AllocsPerRun(100, func() { got = rightmostUntrustedIP(short, trusted) })
	assert.Equal(t, "203.0.113.7", got)
	longAllocs := testing.AllocsPerRun(100, func() { got = rightmostUntrustedIP(long, trusted) })
	assert.Equal(t, "203.0.113.7", got)

	assert.Equal(t, shortAllocs, longAllocs, "client entries left of the address must not be read")
	assert.LessOrEqual(t, longAllocs, float64(3), "one allocation for each entry read and one for the result")
}
