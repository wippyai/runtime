// SPDX-License-Identifier: MPL-2.0

package cmd

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// The dependent sends an ordinary message before it sends the signal that
// allows the receiver to open its inbox. Neither process retries a send.
func TestDependentSendsToNamedServiceBeforeInboxOpens(t *testing.T) {
	index, err := os.ReadFile("testdata/named_service_inbox.yaml")
	require.NoError(t, err)
	dir := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(dir, "src"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "src", "_index.yaml"), index, 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "wippy.lock"), []byte("directories:\n  src: ./src\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "wippy.yaml"), []byte("version: \"1.0\"\nshutdown:\n  timeout: 5s\n"), 0o600))

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	child := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestRunBootReadinessOkHelper$")
	child.Dir = dir
	child.Env = append(os.Environ(), "WIPPY_BOOT_READINESS_OK_HELPER=1")
	output, err := child.CombinedOutput()
	require.NoError(t, err, "runtime output: %s", output)
	require.Contains(t, string(output), "EARLY_INBOX_DELIVERY_CONFIRMED")
}
