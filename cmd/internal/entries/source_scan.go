// SPDX-License-Identifier: MPL-2.0

package entries

import (
	"context"
	"path/filepath"
	"sync"

	regapi "github.com/wippyai/runtime/api/registry"
)

type sourceScanKey struct{}

// sourceScan holds the application source that the dependency scan loaded at
// start, until the first entry read of the run.
type sourceScan struct {
	path    string
	entries []regapi.Entry
	mu      sync.Mutex
}

// WithSourceScan lets the dependency scan of this run pass the application
// source that it loaded to the first entry load of the same directory.
func WithSourceScan(ctx context.Context) context.Context {
	return context.WithValue(ctx, sourceScanKey{}, &sourceScan{})
}

// RememberSourceScan keeps the entries that the dependency scan loaded from
// path with no source excludes, with the same loader settings as the entry load.
func RememberSourceScan(ctx context.Context, path string, loaded []regapi.Entry) {
	scan, ok := ctx.Value(sourceScanKey{}).(*sourceScan)
	if !ok {
		return
	}
	absPath, err := filepath.Abs(path)
	if err != nil {
		return
	}
	scan.mu.Lock()
	defer scan.mu.Unlock()
	scan.path = absPath
	scan.entries = loaded
}

func takeSourceScan(ctx context.Context, path string) ([]regapi.Entry, bool) {
	scan, ok := ctx.Value(sourceScanKey{}).(*sourceScan)
	if !ok {
		return nil, false
	}
	absPath, err := filepath.Abs(path)
	if err != nil {
		return nil, false
	}
	scan.mu.Lock()
	defer scan.mu.Unlock()
	if scan.entries == nil || scan.path != absPath {
		return nil, false
	}
	loaded := scan.entries
	scan.entries = nil
	return loaded, true
}

func forgetSourceScan(ctx context.Context) {
	scan, ok := ctx.Value(sourceScanKey{}).(*sourceScan)
	if !ok {
		return
	}
	scan.mu.Lock()
	defer scan.mu.Unlock()
	scan.entries = nil
}
