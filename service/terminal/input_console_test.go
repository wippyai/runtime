// SPDX-License-Identifier: MPL-2.0

package terminal

import (
	"context"
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/wippyai/tty/input"
)

// consoleRecords is a console event source that yields one batch of decoded
// records and then ends.
type consoleRecords struct {
	events []input.Event
	read   bool
}

func (c *consoleRecords) ReadEvents() ([]input.Event, error) {
	if c.read {
		return nil, io.EOF
	}
	c.read = true
	return c.events, nil
}

func (c *consoleRecords) Read([]byte) (int, error) { return 0, io.EOF }

func (c *consoleRecords) Cancel() bool { return true }

func (c *consoleRecords) Close() error { return nil }

// byteInput is a byte stream input that ends after its data.
type byteInput struct{ *strings.Reader }

func (byteInput) Cancel() bool { return true }

func (byteInput) Close() error { return nil }

func TestConsoleSizeRecordReportsResizeThroughWindowSize(t *testing.T) {
	// A console with scrollback reports its buffer height, not its window.
	source := &consoleRecords{events: []input.Event{input.WindowSizeEvent{Width: 120, Height: 9001}, input.FocusEvent{}}}
	var delivered []*TTYEvent
	resized := 0
	err := streamTerminalInput(context.Background(), source, func(event *TTYEvent) {
		delivered = append(delivered, event)
	}, nil, func() { resized++ })
	require.ErrorIs(t, err, io.EOF)
	require.Equal(t, 1, resized)
	require.Len(t, delivered, 1)
	require.Equal(t, "focus", delivered[0].Type)
}

func TestByteStreamSizeReportStaysAnEvent(t *testing.T) {
	source := byteInput{strings.NewReader("\x1b[8;40;120t")}
	var delivered []*TTYEvent
	err := streamTerminalInput(context.Background(), source, func(event *TTYEvent) {
		delivered = append(delivered, event)
	}, nil, func() { t.Fatal("a size report on a byte stream is not a console notification") })
	require.ErrorIs(t, err, io.EOF)
	require.Len(t, delivered, 1)
	require.Equal(t, &TTYEvent{Type: "resize", Width: 120, Height: 40}, delivered[0])
}
