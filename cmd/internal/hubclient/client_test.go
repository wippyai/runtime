// SPDX-License-Identifier: MPL-2.0

package hubclient

import (
	"bytes"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestReportRetryKeepsResponseDetailsOutOfProgress(t *testing.T) {
	var output bytes.Buffer
	ReportRetry(&output)(2, 8, 1210*time.Millisecond, errors.New("hub responded Bad Gateway: <html>\nproxy details"))
	require.Equal(t, "Hub request failed (attempt 2 of 8). Retrying in 1.2s...\n", output.String())
}
