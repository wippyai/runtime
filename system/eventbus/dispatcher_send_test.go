// SPDX-License-Identifier: MPL-2.0

package eventbus

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/wippyai/runtime/api/event"
)

func TestDispatcher_SendOutlivesPublisher(t *testing.T) {
	bus := NewBus()
	defer bus.Stop()

	// An unread subscriber holds the delivery goroutine, so the next
	// publication stays queued while the publisher ends.
	delivered := make(chan event.Event)
	_, err := bus.Subscribe(context.Background(), "sys", delivered)
	require.NoError(t, err)
	bus.Send(context.Background(), event.Event{System: "sys", Kind: "first", Path: "1"})

	ctx, end := context.WithCancel(context.Background())
	d := NewDispatcher(bus, &mockNode{})
	require.NoError(t, d.handleSend(ctx, event.SendCmd{System: "sys", Kind: "second", Path: "2"}, 1, &mockReceiver{}))
	end()

	require.Equal(t, "first", (<-delivered).Kind)
	select {
	case evt := <-delivered:
		require.Equal(t, "second", evt.Kind)
	case <-time.After(5 * time.Second):
		t.Fatal("accepted publication is lost when its publisher ends")
	}
}
