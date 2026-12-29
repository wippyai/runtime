// SPDX-License-Identifier: MPL-2.0

package tty

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/wippyai/runtime/api/runtime"
	ttyapi "github.com/wippyai/runtime/api/tty"
)

func requireFrameSize(t *testing.T, snapshot ttyapi.Snapshot, width, height int) {
	t.Helper()
	assert.Equal(t, width, snapshot.FrameWidth, "frame width")
	assert.Equal(t, height, snapshot.FrameHeight, "frame height")
}

func requireUpdate(t *testing.T, view ttyapi.Viewport) {
	t.Helper()
	select {
	case update := <-view.Updates():
		require.Equal(t, view.Snapshot().Revision, update.Revision)
	default:
		t.Fatal("no update published")
	}
}

func requireNoUpdate(t *testing.T, view ttyapi.Viewport) {
	t.Helper()
	select {
	case update := <-view.Updates():
		t.Fatalf("unexpected update %d", update.Revision)
	default:
	}
}

func TestViewportResizeKeepsFrameSizeUntilProducerPresents(t *testing.T) {
	service := NewService()
	defer service.Close()
	ctx, frame, _ := processContext(t, service)
	defer frame.Close()
	view, err := service.Create(ctx, 40, 12)
	require.NoError(t, err)
	surface := producerSurface(t, service, view)
	requireFrameSize(t, view.Snapshot(), 0, 0)

	rows := []string{"same"}
	_, err = surface.Present(ttyapi.Frame{Rows: rows, Width: 40, Height: 12})
	require.NoError(t, err)
	requireUpdate(t, view)
	requireFrameSize(t, view.Snapshot(), 40, 12)

	require.NoError(t, view.Resize(90, 30))
	requireUpdate(t, view)
	resized := view.Snapshot()
	require.Equal(t, 90, resized.Width)
	require.Equal(t, 30, resized.Height)
	requireFrameSize(t, resized, 40, 12)

	stats, err := surface.Present(ttyapi.Frame{Rows: rows, Width: 90, Height: 30})
	require.NoError(t, err)
	require.Zero(t, stats.ChangedRows)
	requireUpdate(t, view)
	require.Greater(t, view.Snapshot().Revision, resized.Revision)
	requireFrameSize(t, view.Snapshot(), 90, 30)

	_, err = surface.Present(ttyapi.Frame{Rows: rows, Width: 90, Height: 30})
	require.NoError(t, err)
	requireNoUpdate(t, view)
}

func TestViewportFrameWithoutSizeHasNoFrameSize(t *testing.T) {
	service := NewService()
	defer service.Close()
	ctx, frame, _ := processContext(t, service)
	defer frame.Close()
	view, err := service.Create(ctx, 40, 12)
	require.NoError(t, err)
	surface := producerSurface(t, service, view)

	_, err = surface.Present(ttyapi.Frame{Rows: []string{"one"}})
	require.NoError(t, err)
	requireUpdate(t, view)
	requireFrameSize(t, view.Snapshot(), 0, 0)

	_, err = surface.Present(ttyapi.Frame{Rows: []string{"one"}, Width: 40, Height: 12})
	require.NoError(t, err)
	requireUpdate(t, view)

	_, err = surface.Present(ttyapi.Frame{Rows: []string{"one"}})
	require.NoError(t, err)
	requireUpdate(t, view)
	requireFrameSize(t, view.Snapshot(), 0, 0)
}

func TestViewportRejectsInvalidFrameSize(t *testing.T) {
	service := NewService()
	defer service.Close()
	ctx, frame, _ := processContext(t, service)
	defer frame.Close()
	view, err := service.Create(ctx, 40, 12)
	require.NoError(t, err)
	surface := producerSurface(t, service, view)

	for _, size := range [][2]int{{40, 0}, {0, 12}, {-1, 12}, {ttyapi.MaxViewportDimension + 1, 1}, {1024, 1024}} {
		_, err = surface.Present(ttyapi.Frame{Rows: []string{"one"}, Width: size[0], Height: size[1]})
		require.ErrorIs(t, err, ttyapi.ErrInvalidViewportSize, "size %v", size)
	}
	require.Empty(t, view.Snapshot().Rows)
	requireNoUpdate(t, view)
}

func TestViewportPageResizeAndCaptureKeepFrameSize(t *testing.T) {
	service := NewService()
	defer service.Close()
	ctx, frame, _ := processContext(t, service)
	defer frame.Close()
	view, err := service.Create(ctx, 4, 2)
	require.NoError(t, err)
	require.NoError(t, view.(ttyapi.PageViewport).SetPage(ctx, &ttyapi.Page{Foreground: pageForeground, Background: pageBackground}))
	surface := producerSurface(t, service, view)
	_, err = surface.Present(ttyapi.Frame{Rows: []string{"ab"}, Width: 4, Height: 2})
	require.NoError(t, err)
	require.NoError(t, view.Resize(6, 3))
	requireFrameSize(t, view.Snapshot(), 4, 2)

	capture, err := view.(ttyapi.CaptureViewport).Capture(ctx)
	require.NoError(t, err)
	defer capture.Close()
	requireFrameSize(t, capture.Snapshot(), 4, 2)
}

func TestMeshSnapshotAndCaptureCarryFrameSize(t *testing.T) {
	a, b, ta, tb := meshFixture(t)
	ta.graphics.Store(true)
	tb.graphics.Store(true)
	owner, _ := meshContext(t, a, "a", "owner")
	agent, _ := meshContext(t, b, "b", "agent")
	view, err := a.Create(owner, 40, 12)
	require.NoError(t, err)
	surface := producerSurface(t, a, view)
	_, err = surface.Present(ttyapi.Frame{Rows: []string{"same"}})
	require.NoError(t, err)
	target, _ := runtime.GetFramePID(agent)
	ref, err := view.(ttyapi.MountableViewport).Mount(owner, target, ttyapi.MountRights{Observe: true})
	require.NoError(t, err)
	remote, err := b.Attach(agent, ref)
	require.NoError(t, err)
	requireFrameSize(t, remote.Snapshot(), 0, 0)

	_, err = surface.Present(ttyapi.Frame{Rows: []string{"same"}, Width: 40, Height: 12})
	require.NoError(t, err)
	<-remote.Updates()
	requireFrameSize(t, remote.Snapshot(), 40, 12)

	require.NoError(t, view.Resize(90, 30))
	<-remote.Updates()
	require.Equal(t, 90, remote.Snapshot().Width)
	requireFrameSize(t, remote.Snapshot(), 40, 12)

	capture, err := remote.(ttyapi.CaptureViewport).Capture(agent)
	require.NoError(t, err)
	defer capture.Close()
	requireFrameSize(t, capture.Snapshot(), 40, 12)
}
