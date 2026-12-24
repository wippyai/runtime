// SPDX-License-Identifier: MPL-2.0

package cmd

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	ctxapi "github.com/wippyai/runtime/api/context"
	"github.com/wippyai/runtime/api/event"
	"github.com/wippyai/runtime/api/payload"
	"github.com/wippyai/runtime/api/registry"
	hostapi "github.com/wippyai/runtime/api/service/host"
	terminalapi "github.com/wippyai/runtime/api/service/terminal"
	supervisorapi "github.com/wippyai/runtime/api/supervisor"
	"github.com/wippyai/runtime/system/eventbus"
	transcoder "github.com/wippyai/runtime/system/payload"
	"github.com/wippyai/runtime/system/payload/json"
	"github.com/wippyai/runtime/system/supervisor"
	"go.uber.org/zap"
)

type autoStartHostsRegistry struct {
	registry.Registry
	entries []registry.Entry
}

func (r *autoStartHostsRegistry) GetEntry(id registry.ID) (registry.Entry, error) {
	for _, entry := range r.entries {
		if entry.ID == id {
			return entry, nil
		}
	}
	return registry.Entry{}, errors.New("entry not found")
}

func (r *autoStartHostsRegistry) GetAllEntries() ([]registry.Entry, error) {
	return r.entries, nil
}

type gatedHost struct {
	release chan struct{}
}

func (h *gatedHost) Start(context.Context) (<-chan any, error) {
	if h.release != nil {
		<-h.release
	}
	return nil, nil //nolint:nilnil // a host has no status stream
}

func (h *gatedHost) Stop(context.Context) error {
	return nil
}

func hostEntry(id registry.ID, kind registry.Kind, autoStart bool) registry.Entry {
	return registry.Entry{
		ID:   id,
		Kind: kind,
		Data: payload.New(map[string]any{"lifecycle": map[string]any{"auto_start": autoStart}}),
	}
}

func TestLaunchExecProcess_WaitsForAutoStartProcessHosts(t *testing.T) {
	terminalID := registry.NewID("app", "terminal")
	workersID := registry.NewID("app", "workers")
	idleID := registry.NewID("app", "idle")
	ctx := ctxapi.WithAppContext(ctxapi.NewRootContext(), ctxapi.NewAppContext())
	dtt := transcoder.GlobalTranscoder()
	json.Register(dtt)
	ctx = payload.WithTranscoder(ctx, dtt)
	ctx = registry.WithRegistry(ctx, &autoStartHostsRegistry{entries: []registry.Entry{
		{ID: registry.NewID("app", "runner"), Kind: "function.lua", Meta: map[string]any{
			"command": map[string]any{"name": "runner"},
		}},
		hostEntry(terminalID, terminalapi.Host, true),
		hostEntry(workersID, hostapi.Host, true),
		hostEntry(idleID, hostapi.Host, false),
	}})
	bus := eventbus.NewBus()
	defer bus.Stop()
	sup := supervisor.NewSupervisor(bus, zap.NewNop())
	defer sup.Stop()
	ctx = supervisorapi.WithSupervisor(ctx, sup)
	require.NoError(t, sup.Start(ctx))

	workers := &gatedHost{release: make(chan struct{})}
	register := func(id registry.ID, service supervisorapi.Service) {
		bus.Send(ctx, event.Event{System: supervisorapi.System, Kind: supervisorapi.ServiceRegister, Path: id.String(),
			Data: &supervisorapi.Entry{Service: service, Config: supervisorapi.LifecycleConfig{AutoStart: true}}})
	}
	bus.Send(ctx, event.Event{System: registry.System, Kind: registry.TxBegin})
	register(terminalID, &gatedHost{})
	register(workersID, workers)
	bus.Send(ctx, event.Event{System: registry.System, Kind: registry.TxCommit})

	done := make(chan error, 1)
	go func() { done <- launchExecProcess(ctx, zap.NewNop(), "app:runner", terminalID.String(), nil) }()

	select {
	case err := <-done:
		t.Fatalf("the command started before the auto_start host %s ran: %v", workersID, err)
	case <-time.After(300 * time.Millisecond):
	}

	close(workers.release)
	select {
	case err := <-done:
		require.ErrorContains(t, err, "process dispatcher not available")
	case <-time.After(5 * time.Second):
		t.Fatal("the command did not start after the auto_start hosts ran")
	}
}
