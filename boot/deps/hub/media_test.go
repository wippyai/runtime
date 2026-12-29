// SPDX-License-Identifier: MPL-2.0

package hub

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestClient_UploadAndLinkMedia(t *testing.T) {
	t.Parallel()

	var uploadedBytes []byte
	var linkedPayload map[string]map[string]string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/modules/wippy/demo/media":
			b, _ := io.ReadAll(r.Body)
			uploadedBytes = b
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(MediaAsset{
				ID:          "11111111-1111-1111-1111-111111111111",
				SHA256:      "abcdef",
				Kind:        "image",
				ContentType: "image/png",
				Extension:   "png",
				SizeBytes:   int64(len(b)),
				Visibility:  "public",
				StorageKey:  "public/ab/abcdef.png",
				URL:         "https://media.wippy.cloud/public/ab/abcdef.png",
				Immutable:   true,
			})
		case r.Method == http.MethodPut && r.URL.Path == "/api/v1/modules/wippy/demo/versions/1.0.0/media":
			_ = json.NewDecoder(r.Body).Decode(&linkedPayload)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(LinkVersionMediaOutput{Linked: 1})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	client, err := NewClient(Options{BaseURL: srv.URL, Token: "test-token"})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	tmp := t.TempDir()
	imgPath := filepath.Join(tmp, "hero.png")
	png := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 1, 2, 3}
	if err := os.WriteFile(imgPath, png, 0o600); err != nil {
		t.Fatalf("write temp image: %v", err)
	}

	asset, err := client.UploadMedia(t.Context(), "wippy", "demo", imgPath)
	if err != nil {
		t.Fatalf("UploadMedia: %v", err)
	}
	if len(uploadedBytes) != len(png) || asset.URL != "https://media.wippy.cloud/public/ab/abcdef.png" {
		t.Fatalf("unexpected upload result: %+v", asset)
	}

	linkOut, err := client.LinkVersionMedia(t.Context(), "wippy", "demo", "1.0.0", map[string]string{
		"docs/hero.png": asset.ID,
	})
	if err != nil {
		t.Fatalf("LinkVersionMedia: %v", err)
	}
	if linkOut.Linked != 1 || linkedPayload["mappings"]["docs/hero.png"] != asset.ID {
		t.Fatalf("unexpected link result: %+v payload=%+v", linkOut, linkedPayload)
	}
}
