// SPDX-License-Identifier: MPL-2.0

package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
)

// MediaAsset describes a media file hosted by the registry CDN.
type MediaAsset struct {
	ID          string `json:"id"`
	SHA256      string `json:"sha256"`
	Kind        string `json:"kind"`
	ContentType string `json:"content_type"`
	Extension   string `json:"extension"`
	Visibility  string `json:"visibility"`
	StorageKey  string `json:"storage_key"`
	URL         string `json:"url"`
	SignedURL   string `json:"signed_url,omitempty"`
	SizeBytes   int64  `json:"size_bytes"`
	Immutable   bool   `json:"immutable"`
}

// LinkVersionMediaOutput reports how many relative media mappings were linked to a version.
type LinkVersionMediaOutput struct {
	Linked int `json:"linked"`
}

// UploadMedia uploads an image or video attachment for a module and returns its CDN metadata.
func (c *Client) UploadMedia(ctx context.Context, org, module, filePath string) (*MediaAsset, error) {
	if c.currentToken() == "" {
		return nil, ErrNotAuthenticated
	}

	body, err := os.ReadFile(filePath)
	if err != nil {
		return nil, NewArtifactIOError("read media file", filepath.Base(filePath), err)
	}
	size := int64(len(body))
	endpoint := c.baseURL + "/api/v1/modules/" + url.PathEscape(org) + "/" + url.PathEscape(module) + "/media"

	var out MediaAsset
	err = retryDo(ctx, c.retryConfig(), func(_ int) error {
		token := c.currentToken()
		if token == "" {
			return ErrNotAuthenticated
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
		if err != nil {
			return NewHubRequestError("build media upload request", err)
		}
		req.ContentLength = size
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/octet-stream")

		resp, err := c.httpClient.Do(req)
		if err != nil {
			return err
		}
		defer resp.Body.Close()

		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			b, _ := io.ReadAll(io.LimitReader(resp.Body, maxResponseSize))
			return &hubStatusError{statusCode: resp.StatusCode, body: string(b)}
		}

		var fresh MediaAsset
		if err := json.NewDecoder(io.LimitReader(resp.Body, maxResponseSize)).Decode(&fresh); err != nil {
			return NewHubRequestError("decode media upload response", err)
		}
		out = fresh
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// LinkVersionMedia attaches relative README/wiki media paths to a published module version.
func (c *Client) LinkVersionMedia(ctx context.Context, org, module, version string, mappings map[string]string) (*LinkVersionMediaOutput, error) {
	if c.currentToken() == "" {
		return nil, ErrNotAuthenticated
	}
	payload, err := json.Marshal(struct {
		Mappings map[string]string `json:"mappings"`
	}{Mappings: mappings})
	if err != nil {
		return nil, NewHubRequestError("marshal media mappings", err)
	}

	endpoint := c.baseURL + "/api/v1/modules/" + url.PathEscape(org) + "/" + url.PathEscape(module) +
		"/versions/" + url.PathEscape(version) + "/media"

	var out LinkVersionMediaOutput
	err = retryDo(ctx, c.retryConfig(), func(_ int) error {
		token := c.currentToken()
		if token == "" {
			return ErrNotAuthenticated
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPut, endpoint, bytes.NewReader(payload))
		if err != nil {
			return NewHubRequestError("build link version media request", err)
		}
		req.ContentLength = int64(len(payload))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")

		resp, err := c.httpClient.Do(req)
		if err != nil {
			return err
		}
		defer resp.Body.Close()

		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			b, _ := io.ReadAll(io.LimitReader(resp.Body, maxResponseSize))
			return &hubStatusError{statusCode: resp.StatusCode, body: string(b)}
		}

		var fresh LinkVersionMediaOutput
		if err := json.NewDecoder(io.LimitReader(resp.Body, maxResponseSize)).Decode(&fresh); err != nil {
			return NewHubRequestError("decode link version media response", err)
		}
		out = fresh
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}
