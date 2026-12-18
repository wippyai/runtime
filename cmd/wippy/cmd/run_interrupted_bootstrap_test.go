// SPDX-License-Identifier: MPL-2.0

package cmd

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"connectrpc.com/connect"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
	commonv1 "github.com/wippyai/runtime/api/hub/wippy/api/hub/common/v1"
	"github.com/wippyai/runtime/api/hub/wippy/api/hub/download/v1/downloadv1connect"
	manifestv1 "github.com/wippyai/runtime/api/hub/wippy/api/hub/manifest/v1"
	"github.com/wippyai/runtime/api/hub/wippy/api/hub/manifest/v1/manifestv1connect"
	regapi "github.com/wippyai/runtime/api/registry"
	"github.com/wippyai/runtime/boot/deps/auth"
	"github.com/wippyai/runtime/boot/deps/lock"
	"github.com/wippyai/wapp"
)

// A bootstrap interrupted while downloading leaves no deployment behind: the
// next start in the same folder bootstraps again and completes.
func TestRunHubReferenceBootstrapInterruptedDownloadResumes(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(dir, "cache"))
	t.Setenv("WIPPY_CACHE_DIR", filepath.Join(dir, "wippy-cache"))
	setTestConfigFiles(t)

	artifacts := map[string][]byte{}
	for _, name := range []string{"app", "feature"} {
		var blob bytes.Buffer
		entries := []wapp.Entry{{ID: wapp.NewID("acme."+name, "definition"), Kind: regapi.NamespaceDefinition}}
		if name == "app" {
			entries = append(entries, wapp.Entry{ID: wapp.NewID("acme.app", "feature"), Kind: regapi.NamespaceDependency, Data: map[string]any{"component": "acme/feature", "version": "1.0.0"}})
		}
		require.NoError(t, wapp.NewWriter().PackEntries(wapp.Metadata{"namespace": "acme." + name, "name": name, "version": "1.0.0"}, entries, &blob))
		artifacts[name] = blob.Bytes()
	}

	var firstServed atomic.Value
	firstServed.Store("")
	var interrupt atomic.Bool
	interrupt.Store(true)
	mux := http.NewServeMux()
	server := httptest.NewServer(mux)
	defer server.Close()
	path, downloadHandler := downloadv1connect.NewDownloadServiceHandler(&recordedRunHub{t: t, blobs: artifacts, url: server.URL})
	mux.Handle(path, downloadHandler)
	mux.Handle(manifestv1connect.ManifestServiceGetManifestProcedure, connect.NewUnaryHandler(manifestv1connect.ManifestServiceGetManifestProcedure, func(_ context.Context, req *connect.Request[manifestv1.GetManifestRequest]) (*connect.Response[manifestv1.GetManifestResponse], error) {
		name := req.Msg.GetModule().GetName().GetName()
		data := artifacts[name]
		manifest := &manifestv1.ModuleManifest{Org: "acme", Name: name, Version: "1.0.0", VersionId: "1.0.0", Digest: fmt.Sprintf("sha256:%x", sha256.Sum256(data)), SizeBytes: uint64(len(data)), Download: &commonv1.DownloadInfo{Url: server.URL + "/artifact/" + name}}
		if name == "app" {
			manifest.Dependencies = []*manifestv1.ResolvedDependency{{Org: "acme", Name: "feature", Version: "1.0.0", Constraint: "1.0.0"}}
		}
		return connect.NewResponse(&manifestv1.GetManifestResponse{Manifest: manifest}), nil
	}))
	mux.HandleFunc("/artifact/", func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimPrefix(r.URL.Path, "/artifact/")
		// The second distinct artifact of the interrupted start never arrives.
		first := firstServed.CompareAndSwap("", name) || firstServed.Load() == name
		if !first && interrupt.Load() {
			http.Error(w, "connection lost", http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write(artifacts[name])
	})

	t.Setenv(auth.EnvToken, "interrupted-test-token")
	t.Setenv(auth.EnvRegistry, server.URL)
	command := &cobra.Command{}
	command.Flags().String("registry", server.URL, "")
	command.SetContext(context.Background())

	require.Error(t, runWithUseCase(command, []string{"acme/app"}, "test"), "the interrupted start fails")

	interrupt.Store(false)
	err := runWithUseCase(command, []string{"acme/app"}, "test")
	require.ErrorContains(t, err, "no test entrypoint found", "the next start reaches entrypoint selection")
	locked, err := lock.New("wippy.lock")
	require.NoError(t, err)
	for _, name := range []string{"acme/app", "acme/feature"} {
		_, ok := locked.GetModule(name)
		require.True(t, ok, name)
	}
	require.FileExists(t, filepath.Join(".wippy", "vendor", "acme", "feature-1.0.0.wapp"))
}
