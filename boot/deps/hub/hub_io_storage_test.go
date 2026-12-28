// SPDX-License-Identifier: MPL-2.0

package hub

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPublishViaHubReturnsWarnings(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"publish_id": "pub-123",
			"warnings":   []string{"Private module storage notice: 100 MB left of 1 GB (90% used)."},
		})
	}))
	defer srv.Close()

	tmp := filepath.Join(t.TempDir(), "test.wapp")
	if err := os.WriteFile(tmp, []byte("wapp-bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	client, err := NewClient(Options{BaseURL: srv.URL, Token: "tok"})
	if err != nil {
		t.Fatal(err)
	}
	out, err := client.PublishViaHub(context.Background(), UploadInput{
		Org: "acme", Module: "mod", Version: "1.0.0", FilePath: tmp,
	})
	if err != nil {
		t.Fatalf("PublishViaHub() error = %v", err)
	}
	if out.PublishID != "pub-123" || len(out.Warnings) != 1 || !strings.Contains(out.Warnings[0], "100 MB left") {
		t.Fatalf("unexpected upload output: %+v", out)
	}
}

func TestPublishViaHubMapsStorageQuotaExceeded(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_ = json.NewEncoder(w).Encode(map[string]string{
			"error":   "storage_quota_exceeded",
			"message": "private module storage limit exceeded: using 950 MB of 1 GB",
		})
	}))
	defer srv.Close()

	tmp := filepath.Join(t.TempDir(), "test.wapp")
	if err := os.WriteFile(tmp, []byte("wapp-bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	client, err := NewClient(Options{BaseURL: srv.URL, Token: "tok"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.PublishViaHub(context.Background(), UploadInput{
		Org: "acme", Module: "mod", Version: "1.0.0", FilePath: tmp,
	})
	if !errors.Is(err, ErrQuotaExceeded) {
		t.Fatalf("expected ErrQuotaExceeded, got %v", err)
	}
	if !strings.Contains(QuotaReason(err), "950 MB") {
		t.Fatalf("unexpected quota reason: %q", QuotaReason(err))
	}
}

func TestPublishViaHubMapsNestedStorageQuotaExceeded(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"error": map[string]string{
				"code":    "storage_quota_exceeded",
				"message": "private module storage limit exceeded: using 0 B of 0 B",
			},
		})
	}))
	defer srv.Close()

	tmp := filepath.Join(t.TempDir(), "test.wapp")
	if err := os.WriteFile(tmp, []byte("wapp-bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	client, err := NewClient(Options{BaseURL: srv.URL, Token: "tok"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.PublishViaHub(context.Background(), UploadInput{
		Org: "acme", Module: "mod", Version: "1.0.0", FilePath: tmp,
	})
	if !errors.Is(err, ErrQuotaExceeded) {
		t.Fatalf("expected ErrQuotaExceeded, got %v", err)
	}
	if !strings.Contains(QuotaReason(err), "0 B of 0 B") {
		t.Fatalf("unexpected quota reason: %q", QuotaReason(err))
	}
}
