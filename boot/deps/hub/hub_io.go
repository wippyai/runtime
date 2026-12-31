// SPDX-License-Identifier: MPL-2.0

package hub

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"

	"github.com/wippyai/runtime/internal/atomicfile"
)

// UploadInput is the input to PublishViaHub: the wapp on disk plus all
// the metadata the hub needs to set up the publish workflow. This is the
// one-call replacement for InitiatePublish + Upload-to-S3 + ConfirmPublish.
type UploadInput struct {
	Org          string
	Module       string
	Version      string
	Label        string
	ReleaseNotes string
	FilePath     string
	// ModuleType is the kind declared in wippy.yaml (or --module-type). Hub
	// requires it when the publish creates the module, and reclassifies an
	// existing module when it differs. Empty means "not declared".
	ModuleType string
	Protected  bool
}

// UploadOutput is the publish workflow id the caller polls on and any
// non-fatal notices returned by the hub (such as remaining storage warnings).
type UploadOutput struct {
	PublishID string   `json:"publish_id"`
	Warnings  []string `json:"warnings,omitempty"`
}

type hubErrorDetail struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func parseHubQuotaError(body []byte) (string, bool) {
	var raw struct {
		Error   json.RawMessage `json:"error"`
		Code    string          `json:"code"`
		Message string          `json:"message"`
	}
	if json.Unmarshal(body, &raw) != nil {
		return "", false
	}
	code := raw.Code
	msg := raw.Message
	if len(raw.Error) > 0 {
		var strErr string
		if json.Unmarshal(raw.Error, &strErr) == nil {
			if code == "" {
				code = strErr
			}
		} else {
			var detail hubErrorDetail
			if json.Unmarshal(raw.Error, &detail) == nil {
				if detail.Code != "" {
					code = detail.Code
				}
				if detail.Message != "" {
					msg = detail.Message
				}
			}
		}
	}
	if code != "storage_quota_exceeded" && code != "quota_exceeded" {
		return "", false
	}
	if msg == "" {
		msg = code
	}
	return msg, true
}

// PublishViaHub uploads a .wapp file to the hub-mediated upload endpoint and
// returns the publish workflow id. The retry policy is consistent with the
// hub side: jittered exponential backoff on transient network/HTTP errors.
//
// This is the preferred client path because the only hop the CLI makes is
// to the hub itself (server-stable HTTPS). The hub does the second hop to
// S3 with its own retry. Direct-to-S3 PUTs from clients on flaky networks
// — notably Windows winsock against AWS endpoints — get retried *here*,
// not silently fail.
func (c *Client) PublishViaHub(ctx context.Context, in UploadInput) (*UploadOutput, error) {
	if c.currentToken() == "" {
		return nil, ErrNotAuthenticated
	}

	// Load the body once; the hub-mediated handler caps at 100 MB so we
	// can afford to keep it in memory, and a fresh bytes.Reader per
	// retry attempt keeps the op closure idempotent.
	body, err := os.ReadFile(in.FilePath)
	if err != nil {
		return nil, NewArtifactIOError("read artifact file", filepath.Base(in.FilePath), err)
	}
	sum := sha256.Sum256(body)
	digest := hex.EncodeToString(sum[:])
	size := int64(len(body))

	uploadURL := c.baseURL + "/api/v1/publish/upload"

	var out UploadOutput
	err = retryDo(ctx, c.retryConfig(), func(_ int) error {
		token := c.currentToken()
		if token == "" {
			return ErrNotAuthenticated
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, uploadURL, bytes.NewReader(body))
		if err != nil {
			return NewHubRequestError("build upload request", err)
		}
		req.ContentLength = size
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/octet-stream")
		req.Header.Set("X-Wippy-Org", in.Org)
		req.Header.Set("X-Wippy-Module", in.Module)
		if in.Version != "" {
			req.Header.Set("X-Wippy-Version", in.Version)
		}
		if in.Label != "" {
			req.Header.Set("X-Wippy-Label", in.Label)
		}
		req.Header.Set("X-Wippy-Digest", digest)
		req.Header.Set("X-Wippy-Size", strconv.FormatInt(size, 10))
		if in.Protected {
			req.Header.Set("X-Wippy-Protected", "true")
		}
		if in.ReleaseNotes != "" {
			req.Header.Set("X-Wippy-Release-Notes", in.ReleaseNotes)
		}
		if in.ModuleType != "" {
			req.Header.Set("X-Wippy-Module-Type", in.ModuleType)
		}

		resp, err := c.httpClient.Do(req)
		if err != nil {
			return err
		}
		defer resp.Body.Close()

		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			b, _ := io.ReadAll(io.LimitReader(resp.Body, maxResponseSize))
			if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusPaymentRequired {
				if reason, ok := parseHubQuotaError(b); ok {
					return &QuotaExceededError{Reason: reason}
				}
			}
			return &hubStatusError{statusCode: resp.StatusCode, body: string(b)}
		}

		var fresh UploadOutput
		if err := json.NewDecoder(io.LimitReader(resp.Body, maxResponseSize)).Decode(&fresh); err != nil {
			return NewHubRequestError("decode upload response", err)
		}
		if fresh.PublishID == "" {
			return NewPublishError("hub returned an empty publish_id", nil)
		}
		out = fresh
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// DownloadViaHub streams a .wapp from the hub-mediated download endpoint to
// destPath. The retry covers the open (request + status check); once the
// body starts streaming, a failure mid-stream returns an error to the
// caller — HTTP doesn't support un-writing bytes, so partial files are
// cleaned up and the install fails.
func (c *Client) DownloadViaHub(ctx context.Context, digest, destPath string) error {
	if len(digest) != 64 {
		return NewArtifactContentError("invalid digest: expected 64-char hex", map[string]any{"digest_length": len(digest)})
	}

	downloadURL := c.baseURL + "/api/v1/wapp/" + digest

	if err := os.MkdirAll(filepath.Dir(destPath), 0o755); err != nil {
		return NewArtifactIOError("create directory", filepath.Dir(destPath), err)
	}

	return retryDo(ctx, c.retryConfig(), func(_ int) error {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, downloadURL, nil)
		if err != nil {
			return NewHubRequestError("build download request", err)
		}
		if token := c.currentToken(); token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}

		resp, err := c.httpClient.Do(req)
		if err != nil {
			return err
		}
		defer resp.Body.Close()

		if resp.StatusCode != http.StatusOK {
			b, _ := io.ReadAll(io.LimitReader(resp.Body, maxResponseSize))
			return &hubStatusError{statusCode: resp.StatusCode, body: string(b)}
		}

		// A mid-stream failure surfaces as the network error itself so the
		// retry classifier can decide based on its shape.
		err = atomicfile.Write(destPath, 0o600, func(w io.Writer) error {
			_, copyErr := io.Copy(w, resp.Body)
			return copyErr
		})
		if fileErr := (*atomicfile.Error)(nil); errors.As(err, &fileErr) {
			return NewArtifactIOError("write downloaded artifact", destPath, err)
		}
		return err
	})
}
