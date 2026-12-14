// SPDX-License-Identifier: MPL-2.0

package stream

import (
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	ctxapi "github.com/wippyai/runtime/api/context"
	"github.com/wippyai/runtime/api/runtime/resource"
	streamapi "github.com/wippyai/runtime/api/stream"
)

func TestRetiredStreamCannotReachReplacement(t *testing.T) {
	table := resource.NewTable()
	defer table.Close()
	old := Insert(table, io.NopCloser(strings.NewReader("old")))
	require.NoError(t, Close(table, old))
	live := InsertWithSize(table, io.NopCloser(strings.NewReader("live")), 4)
	_, err := Read(table, old, 4)
	require.ErrorIs(t, err, streamapi.ErrNotFound)
	require.ErrorIs(t, Close(table, old), streamapi.ErrNotFound)
	body, err := Read(table, live, 4)
	require.NoError(t, err)
	require.Equal(t, "live", string(body))
	require.NoError(t, Close(table, live))
	marker := table.Insert(0x55, "unrelated")
	require.ErrorIs(t, Close(table, live), streamapi.ErrNotFound)
	value, ok := table.Get(marker)
	require.True(t, ok)
	require.Equal(t, "unrelated", value)
}

func TestQueuedCloseUsesSubmittingTable(t *testing.T) {
	ctx, fc := ctxapi.OpenFrameContext(t.Context())
	defer ctxapi.ReleaseFrameContext(fc)
	first, second := resource.NewStore(), resource.NewStore()
	defer first.Close()
	defer second.Close()
	require.NoError(t, resource.SetStore(ctx, first))
	id := Insert(first.Table(), io.NopCloser(strings.NewReader("first")))
	other := Insert(second.Table(), io.NopCloser(strings.NewReader("other")))
	d := NewDispatcher()
	d.jobs = make(chan job, 1)
	d.ctx = t.Context()
	result := newSyncReceiver()
	d.submit(ctx, streamapi.CloseCmd{StreamID: id}, 1, result)
	require.NoError(t, resource.SetStore(ctx, second))
	d.execute(<-d.jobs)
	require.NoError(t, result.err)
	_, err := Get(first.Table(), id)
	require.ErrorIs(t, err, streamapi.ErrNotFound)
	body, err := Read(second.Table(), other, 5)
	require.NoError(t, err)
	require.Equal(t, "other", string(body))
}

func TestQueuedStreamOperationsAfterReset(t *testing.T) {
	ctx, fc := ctxapi.OpenFrameContext(t.Context())
	defer ctxapi.ReleaseFrameContext(fc)
	owner := resource.NewStore()
	defer owner.Close()
	require.NoError(t, resource.SetStore(ctx, owner))
	table := owner.Table()
	old := Insert(table, io.NopCloser(strings.NewReader("old")))
	d := NewDispatcher()
	d.ctx = t.Context()
	d.jobs = make(chan job, 2)
	read, closeResult := newSyncReceiver(), newSyncReceiver()
	d.submit(ctx, streamapi.ReadCmd{StreamID: old, Size: 4}, 1, read)
	d.submit(ctx, streamapi.CloseCmd{StreamID: old}, 2, closeResult)
	table.Reset()
	current := Insert(table, io.NopCloser(strings.NewReader("live")))
	d.execute(<-d.jobs)
	d.execute(<-d.jobs)
	require.ErrorIs(t, read.err, streamapi.ErrNotFound)
	require.ErrorIs(t, closeResult.err, streamapi.ErrNotFound)
	data, err := Read(table, current, 4)
	require.NoError(t, err)
	require.Equal(t, "live", string(data))
}

func TestCloseCannotRemoveScanner(t *testing.T) {
	table := resource.NewTable()
	defer table.Close()
	stream := Insert(table, io.NopCloser(strings.NewReader("row\n")))
	scanner, err := CreateScanner(table, stream, streamapi.SplitLines)
	require.NoError(t, err)
	require.ErrorIs(t, Close(table, scanner), streamapi.ErrNotFound)
	result, err := ScanNext(table, scanner)
	require.NoError(t, err)
	require.True(t, result.HasToken)
}
