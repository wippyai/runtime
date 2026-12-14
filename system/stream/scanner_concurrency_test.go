// SPDX-License-Identifier: MPL-2.0

package stream

import (
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	ctxapi "github.com/wippyai/runtime/api/context"
	"github.com/wippyai/runtime/api/runtime/resource"
	streamapi "github.com/wippyai/runtime/api/stream"
)

type blockedScanReader struct {
	*io.PipeReader
	started chan struct{}
	once    sync.Once
}

func (r *blockedScanReader) Read(p []byte) (int, error) {
	r.once.Do(func() { close(r.started) })
	return r.PipeReader.Read(p)
}

func TestOverlappingScanLeavesWorkerAvailableForClose(t *testing.T) {
	ctx, frame := ctxapi.OpenFrameContext(t.Context())
	defer ctxapi.ReleaseFrameContext(frame)
	store := resource.NewStore()
	defer store.Close()
	require.NoError(t, resource.SetStore(ctx, store))
	d := NewDispatcher(WithWorkers(2))
	require.NoError(t, d.Start(ctx))
	defer d.Stop(ctx)
	r, w := io.Pipe()
	defer w.Close()
	defer r.Close()
	input := &blockedScanReader{PipeReader: r, started: make(chan struct{})}
	id := Insert(store.Table(), input)
	scanner, err := CreateScanner(store.Table(), id, streamapi.SplitLines)
	require.NoError(t, err)
	cmd := streamapi.ScannerScanCmd{ScannerID: scanner}
	first, second, closed := newSyncReceiver(), newSyncReceiver(), newSyncReceiver()
	d.submit(ctx, cmd, 1, first)
	select {
	case <-input.started:
	case <-time.After(2 * time.Second):
		t.Fatal("first scan never reached the reader")
	}
	d.submit(ctx, cmd, 2, second)
	second.wait(t)
	require.ErrorContains(t, second.err, "scan already in progress")

	// An unrelated scanner can advance even while the first one is blocked.
	other := Insert(store.Table(), io.NopCloser(strings.NewReader("ready\n")))
	independent, err := CreateScanner(store.Table(), other, streamapi.SplitLines)
	require.NoError(t, err)
	next := newSyncReceiver()
	d.submit(ctx, streamapi.ScannerScanCmd{ScannerID: independent}, 3, next)
	next.wait(t)
	require.NoError(t, next.err)
	require.Equal(t, streamapi.ScanResult{HasToken: true, Text: "ready"}, next.data)

	d.submit(ctx, streamapi.CloseCmd{StreamID: id}, 4, closed)
	closed.wait(t)
	require.NoError(t, closed.err)
	first.wait(t)
	require.NoError(t, first.err)
	require.Equal(t, streamapi.ScanResult{Error: io.ErrClosedPipe.Error()}, first.data)
	again, err := ScanNext(store.Table(), scanner)
	require.NoError(t, err)
	require.Equal(t, first.data, again)
}
