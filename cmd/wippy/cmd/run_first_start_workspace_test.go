// SPDX-License-Identifier: MPL-2.0

package cmd

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
	commonv1 "github.com/wippyai/runtime/api/hub/wippy/api/hub/common/v1"
	"github.com/wippyai/runtime/api/hub/wippy/api/hub/download/v1/downloadv1connect"
	manifestv1 "github.com/wippyai/runtime/api/hub/wippy/api/hub/manifest/v1"
	"github.com/wippyai/runtime/api/hub/wippy/api/hub/manifest/v1/manifestv1connect"
	regapi "github.com/wippyai/runtime/api/registry"
	"github.com/wippyai/runtime/boot/deps/auth"
	"github.com/wippyai/wapp"
)

// The first start from a Hub reference and a later start from the lock it
// wrote load the same workspace configuration: a workspace replacement
// supplies local source for the module the reference names.
func TestRunHubReferenceFirstStartHonoursWorkspaceReplacement(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(dir, "cache"))
	t.Setenv("WIPPY_CACHE_DIR", filepath.Join(dir, "wippy-cache"))

	var blob bytes.Buffer
	require.NoError(t, wapp.NewWriter().PackEntries(
		wapp.Metadata{"namespace": "acme.app", "name": "app", "version": "1.0.0"},
		[]wapp.Entry{{ID: wapp.NewID("acme.app", "definition"), Kind: regapi.NamespaceDefinition}},
		&blob,
	))
	artifact := blob.Bytes()

	mux := http.NewServeMux()
	server := httptest.NewServer(mux)
	defer server.Close()
	path, downloadHandler := downloadv1connect.NewDownloadServiceHandler(&recordedRunHub{t: t, blobs: map[string][]byte{"app": artifact}, url: server.URL})
	mux.Handle(path, downloadHandler)
	mux.Handle(manifestv1connect.ManifestServiceGetManifestProcedure, connect.NewUnaryHandler(manifestv1connect.ManifestServiceGetManifestProcedure, func(_ context.Context, _ *connect.Request[manifestv1.GetManifestRequest]) (*connect.Response[manifestv1.GetManifestResponse], error) {
		return connect.NewResponse(&manifestv1.GetManifestResponse{Manifest: &manifestv1.ModuleManifest{
			Org: "acme", Name: "app", Version: "1.0.0", VersionId: "1.0.0",
			Digest:    fmt.Sprintf("sha256:%x", sha256.Sum256(artifact)),
			SizeBytes: uint64(len(artifact)),
			Download:  &commonv1.DownloadInfo{Url: server.URL + "/artifact/app"},
		}}), nil
	}))
	mux.HandleFunc("/artifact/app", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(artifact)
	})

	local := filepath.Join(dir, "local-app")
	require.NoError(t, os.MkdirAll(local, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(local, "wippy.yaml"), []byte("organization: acme\nmodule: app\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(local, "_index.yaml"), []byte(`version: "1.0"
namespace: app
entries:
  - name: terminal
    kind: terminal.host
    lifecycle:
      auto_start: true
  - name: runner
    kind: process.lua
    meta:
      command:
        name: runner
        use_case: test
    method: main
    source: |
      return {main = function() end}
`), 0o600))
	configPath := filepath.Join(dir, ".wippy.yaml")
	require.NoError(t, os.WriteFile(configPath, []byte(`version: "1.0"
workspace:
  include_host_dependencies: true
  replacements:
    acme/app: ./local-app
`), 0o600))
	setTestConfigFiles(t, configPath)
	t.Setenv(auth.EnvToken, "first-start-test-token")
	t.Setenv(auth.EnvRegistry, server.URL)
	oldSilent := silentLogs
	t.Cleanup(func() { silentLogs = oldSilent })

	command := &cobra.Command{}
	command.Flags().String("exec", "", "")
	command.Flags().String("host", "", "")
	command.Flags().String("registry", server.URL, "")
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	command.SetContext(ctx)

	require.NoError(t, runWithUseCase(command, []string{"acme/app"}, "test"), "first start loads the workspace replacement")
	require.FileExists(t, "wippy.lock")
	require.NoError(t, runWithUseCase(command, []string{"acme/app"}, "test"), "later start loads the same replacement")
}
