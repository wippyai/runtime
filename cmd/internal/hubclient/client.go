// SPDX-License-Identifier: MPL-2.0

// Package hubclient provides utilities for creating authenticated hub clients.
package hubclient

import (
	"fmt"
	"io"
	"os"
	"time"

	"github.com/wippyai/runtime/boot/deps/auth"
	"github.com/wippyai/runtime/boot/deps/hub"
)

// ReportRetry returns a hub.Options.OnRetry callback that writes one line to w
// for each retry, so a slow or absent network does not look like a hang.
func ReportRetry(w io.Writer) func(attempt, maxAttempts int, wait time.Duration, err error) {
	// The error may contain a full HTTP response body. Leave the details
	// to the final error if the request exhausts its retries.
	return func(attempt, maxAttempts int, wait time.Duration, _ error) {
		_, _ = fmt.Fprintf(w, "Hub request failed (attempt %d of %d). Retrying in %s...\n",
			attempt, maxAttempts, wait.Round(100*time.Millisecond))
	}
}

// Options configures hub client creation.
type Options struct {
	// RegistryURL overrides the default registry URL from auth config.
	// If empty, uses the default registry from stored credentials.
	RegistryURL string
	// ProjectDir is the directory to use for finding auth config.
	// If empty, uses the current working directory.
	ProjectDir string
}

// New creates a new hub client using stored credentials.
// Returns a client configured with the appropriate token for the registry.
func New(opts Options) (*hub.Client, error) {
	projectDir := opts.ProjectDir
	if projectDir == "" {
		projectDir, _ = os.Getwd()
	}

	authCfg := auth.NewConfig(projectDir)
	store := auth.NewStore(authCfg)

	registryURL := opts.RegistryURL
	if registryURL == "" {
		registryURL = store.DefaultRegistry()
	}

	cred, _ := store.Get(registryURL)
	var token string
	if cred != nil {
		token = cred.Token
	}

	client, err := hub.NewClient(hub.Options{
		BaseURL: registryURL,
		Token:   token,
	})
	if err != nil {
		return nil, fmt.Errorf("registry %s: %w", registryURL, err)
	}
	return client, nil
}

// NewDefault creates a hub client with default options.
// Uses current working directory and default registry URL.
func NewDefault() (*hub.Client, error) {
	return New(Options{})
}
