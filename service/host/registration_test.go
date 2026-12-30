// SPDX-License-Identifier: MPL-2.0

package host

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/wippyai/runtime/api/event"
	"github.com/wippyai/runtime/api/registry"
	"github.com/wippyai/runtime/api/relay"
	"github.com/wippyai/runtime/api/supervisor"
	"github.com/wippyai/runtime/internal/uniqid"
	"github.com/wippyai/runtime/system/eventbus"
	payloadSystem "github.com/wippyai/runtime/system/payload"
	"github.com/wippyai/runtime/system/payload/json"
	"go.uber.org/zap"
)

type registrationHarness struct {
	ctx      context.Context
	bus      event.Bus
	mgr      *Manager
	relay    chan event.Event
	services chan event.Event
}

func newRegistrationHarness(t *testing.T) *registrationHarness {
	t.Helper()
	bus := eventbus.NewBus()
	await := eventbus.NewAwaitService(bus)
	ctx := event.WithAwaitService(ctxWithAppContext(), await)
	require.NoError(t, await.Start(ctx))
	t.Cleanup(func() { require.NoError(t, await.Stop()) })

	h := &registrationHarness{
		ctx:      ctx,
		bus:      bus,
		relay:    make(chan event.Event, 8),
		services: make(chan event.Event, 8),
	}
	_, err := bus.SubscribeP(ctx, relay.System, "host.(register|delete)", h.relay)
	require.NoError(t, err)
	_, err = bus.SubscribeP(ctx, supervisor.System, supervisor.ServiceRegister, h.services)
	require.NoError(t, err)

	dtt := payloadSystem.GlobalTranscoder()
	json.Register(dtt)
	h.mgr = NewManager(bus, dtt, &mockCommandRegistry{}, &mockFactory{proc: &mockProcess{}},
		uniqid.NewPIDGenerator(uniqid.NewGenerator(), "test-node"), zap.NewNop())
	return h
}

func (h *registrationHarness) next(t *testing.T, events <-chan event.Event) event.Event {
	t.Helper()
	select {
	case evt := <-events:
		return evt
	case <-time.After(5 * time.Second):
		t.Fatal("expected event did not arrive")
		return event.Event{}
	}
}

func TestManager_AddOffersHostToSupervisorOnceItIsRegistered(t *testing.T) {
	h := newRegistrationHarness(t)
	entry := makeHostEntry(registry.NewID("test", "workers"))

	added := make(chan error, 1)
	go func() { added <- h.mgr.Add(h.ctx, entry) }()

	assert.Equal(t, relay.HostRegister, h.next(t, h.relay).Kind)
	select {
	case <-h.services:
		t.Fatal("the supervisor can start a host that is not registered yet")
	case <-added:
		t.Fatal("the entry is applied before its host is registered")
	case <-time.After(100 * time.Millisecond):
	}

	h.bus.Send(h.ctx, event.Event{System: relay.System, Kind: relay.HostAccept, Path: entry.ID.String()})
	require.NoError(t, <-added)
	assert.Equal(t, entry.ID.String(), h.next(t, h.services).Path)
}

func TestManager_AddReportsRejectedRegistration(t *testing.T) {
	h := newRegistrationHarness(t)
	entry := makeHostEntry(registry.NewID("test", "workers"))

	added := make(chan error, 1)
	go func() { added <- h.mgr.Add(h.ctx, entry) }()

	h.next(t, h.relay)
	h.bus.Send(h.ctx, event.Event{
		System: relay.System, Kind: relay.HostReject, Path: entry.ID.String(), Data: "host already registered",
	})
	require.ErrorContains(t, <-added, "host already registered")
	_, found := h.mgr.GetHost(entry.ID.String())
	assert.False(t, found)
	select {
	case <-h.services:
		t.Fatal("the supervisor is offered a rejected host")
	case <-time.After(100 * time.Millisecond):
	}
}
