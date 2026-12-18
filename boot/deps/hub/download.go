// SPDX-License-Identifier: MPL-2.0

package hub

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"connectrpc.com/connect"
	downloadv1 "github.com/wippyai/runtime/api/hub/wippy/api/hub/download/v1"
	modulev1 "github.com/wippyai/runtime/api/hub/wippy/api/hub/module/v1"
	versionv1 "github.com/wippyai/runtime/api/hub/wippy/api/hub/version/v1"
	"github.com/wippyai/runtime/api/supervisor"
	"github.com/wippyai/runtime/internal/atomicfile"
	"github.com/wippyai/runtime/internal/backoff"
)

const (
	downloadMaxAttempts = 3
)

type DownloadInfo struct {
	ExpiresAt time.Time
	URL       string
	Digest    string
	Version   string
	Size      uint64
	Protected bool
}

type DownloadParams struct {
	Org       string
	Module    string
	ModuleID  string
	Version   string
	VersionID string
	Label     string
}

func (c *Client) GetDownloadURL(ctx context.Context, params *DownloadParams) (*DownloadInfo, error) {
	req := &downloadv1.GetDownloadURLRequest{
		Module: &modulev1.ModuleRef{},
	}
	if params.ModuleID != "" {
		req.Module.Value = &modulev1.ModuleRef_Id{Id: params.ModuleID}
	} else {
		req.Module.Value = &modulev1.ModuleRef_Name{
			Name: &modulev1.ModuleName{
				Org:  params.Org,
				Name: params.Module,
			},
		}
	}

	if params.VersionID != "" {
		req.Version = &versionv1.VersionRef{
			Value: &versionv1.VersionRef_Id{
				Id: params.VersionID,
			},
		}
	} else if params.Version != "" {
		req.Version = &versionv1.VersionRef{
			Value: &versionv1.VersionRef_Version{
				Version: params.Version,
			},
		}
	} else if params.Label != "" {
		req.Version = &versionv1.VersionRef{
			Value: &versionv1.VersionRef_Label{
				Label: params.Label,
			},
		}
	}

	resp, err := c.Download.GetDownloadURL(ctx, connect.NewRequest(req))
	if err != nil {
		return nil, MapConnectError(err)
	}

	info := &DownloadInfo{
		Version:   resp.Msg.Version,
		Protected: resp.Msg.Protected,
	}

	if resp.Msg.Download != nil {
		info.URL = resp.Msg.Download.Url
		info.Digest = resp.Msg.Download.Digest
		info.Size = resp.Msg.Download.SizeBytes
		if resp.Msg.Download.ExpiresAt != nil {
			info.ExpiresAt = resp.Msg.Download.ExpiresAt.AsTime()
		}
	}

	return info, nil
}

// DownloadToWriter streams url into w, retrying transient request and status
// errors before any response bytes are written.
func (c *Client) DownloadToWriter(ctx context.Context, url string, w io.Writer) error {
	return c.retryDownload(ctx, func() error {
		resp, err := c.openDownload(ctx, url)
		if err != nil {
			return err
		}
		defer resp.Body.Close()

		if _, err := io.Copy(w, resp.Body); err != nil {
			return NewArtifactIOError("write file", "", err)
		}
		return nil
	})
}

func (c *Client) DownloadToFile(ctx context.Context, url, destPath string) error {
	return c.retryDownload(ctx, func() error {
		return c.downloadToFileOnce(ctx, url, destPath)
	})
}

func (c *Client) retryDownload(ctx context.Context, attemptFn func() error) error {
	// Retry transient download failures with bounded exponential backoff.
	retry := backoff.NewCalculator(supervisor.RetryPolicy{
		MaxAttempts:   downloadMaxAttempts - 1, // intervals between attempts
		InitialDelay:  150 * time.Millisecond,
		BackoffFactor: 2.0,
		MaxDelay:      time.Second,
		Jitter:        0.2,
	})

	for attempt := 1; attempt <= downloadMaxAttempts; attempt++ {
		err := attemptFn()
		if err == nil {
			return nil
		}

		if !isRetriableDownloadError(err) || attempt == downloadMaxAttempts {
			return err
		}

		wait := retry.NextInterval()
		if wait <= 0 {
			return err
		}

		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return err
		case <-timer.C:
		}
	}

	return NewHubRequestError("download file after retries", nil)
}

func (c *Client) openDownload(ctx context.Context, url string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, NewHubRequestError("create download request", err)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, &downloadRequestError{err: err}
	}

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, maxResponseSize))
		_ = resp.Body.Close()
		return nil, &downloadStatusError{
			statusCode: resp.StatusCode,
			body:       string(body),
		}
	}

	return resp, nil
}

func (c *Client) downloadToFileOnce(ctx context.Context, url, destPath string) error {
	if err := os.MkdirAll(filepath.Dir(destPath), 0755); err != nil {
		return NewArtifactIOError("create directory", filepath.Dir(destPath), err)
	}

	resp, err := c.openDownload(ctx, url)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	err = atomicfile.Write(destPath, 0o600, func(w io.Writer) error {
		if _, copyErr := io.Copy(w, resp.Body); copyErr != nil {
			return NewArtifactIOError("write file", "", copyErr)
		}
		return nil
	})
	if fileErr := (*atomicfile.Error)(nil); errors.As(err, &fileErr) {
		return NewArtifactIOError("activate downloaded file", destPath, err)
	}
	return err
}

type downloadRequestError struct {
	err error
}

func (e *downloadRequestError) Error() string {
	return fmt.Sprintf("download failed: %v", e.err)
}

func (e *downloadRequestError) Unwrap() error {
	return e.err
}

type downloadStatusError struct {
	body       string
	statusCode int
}

func (e *downloadStatusError) Error() string {
	return fmt.Sprintf("download failed with status %d: %s", e.statusCode, e.body)
}

func isRetriableDownloadError(err error) bool {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}

	var statusErr *downloadStatusError
	if errors.As(err, &statusErr) {
		code := statusErr.statusCode
		return code == http.StatusRequestTimeout ||
			code == http.StatusTooManyRequests ||
			code >= http.StatusInternalServerError
	}

	var reqErr *downloadRequestError
	if errors.As(err, &reqErr) {
		var netErr net.Error
		if errors.As(reqErr, &netErr) {
			return true
		}
		return true
	}

	return false
}
