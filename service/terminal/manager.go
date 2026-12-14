// SPDX-License-Identifier: MPL-2.0

package terminal

import (
	"context"
	"sync"

	dispatcherapi "github.com/wippyai/runtime/api/dispatcher"
	"github.com/wippyai/runtime/api/event"
	"github.com/wippyai/runtime/api/payload"
	"github.com/wippyai/runtime/api/pid"
	"github.com/wippyai/runtime/api/process"
	"github.com/wippyai/runtime/api/registry"
	"github.com/wippyai/runtime/api/relay"
	"github.com/wippyai/runtime/api/runtime"
	terminalapi "github.com/wippyai/runtime/api/service/terminal"
	"github.com/wippyai/runtime/api/supervisor"
	"github.com/wippyai/runtime/api/topology"
	entryutil "github.com/wippyai/runtime/system/entry"
	"github.com/wippyai/runtime/system/logs"
	"github.com/wippyai/runtime/system/scheduler/actor"
	"go.uber.org/zap"
)

// Manager manages terminal host instances.
type Manager struct {
	bus             event.Bus
	dtt             payload.Transcoder
	commandRegistry dispatcherapi.Registry
	factory         process.Factory
	stdin           *streamInput
	log             *zap.Logger
	hosts           map[registry.ID]*Host
	mu              sync.RWMutex
}

// NewManager creates a new terminal manager.
func NewManager(
	bus event.Bus,
	dtt payload.Transcoder,
	cmdRegistry dispatcherapi.Registry,
	factory process.Factory,
	logger *zap.Logger,
) *Manager {
	if logger == nil {
		logger = zap.NewNop()
	}
	return &Manager{
		log:             logger,
		bus:             bus,
		dtt:             dtt,
		commandRegistry: cmdRegistry,
		factory:         factory,
		hosts:           make(map[registry.ID]*Host),
	}
}

// Add implements registry.EntryListener.
func (m *Manager) Add(ctx context.Context, entry registry.Entry) error {
	return m.add(ctx, entry, nil)
}

func (m *Manager) add(ctx context.Context, entry registry.Entry, previous *streamInput) error {
	cfg, err := entryutil.DecodeEntryConfig[terminalapi.HostConfig](ctx, m.dtt, entry)
	if err != nil {
		return NewDecodeConfigError(err)
	}

	logCtrl := logs.NewConfigurator(m.bus, m.log)

	h := NewHost(entry.ID, cfg, nil, m.factory, logCtrl, m.log)

	// Create composite lifecycle: global handlers first, then host-specific
	lifecycle := &compositeLifecycle{
		global: process.GetLifecycleRegistry(ctx),
		host:   h,
	}

	scheduler := actor.NewScheduler(m.commandRegistry,
		actor.WithWorkers(1),
		actor.WithLifecycle(lifecycle),
		actor.WithTopology(topology.GetTopology(ctx)),
	)
	h.scheduler = scheduler

	m.mu.Lock()
	if stream, ok := h.stdin.(*streamInput); ok {
		if previous != nil && previous.source == stream.source {
			stream = previous
		}
		h.stdin = m.shareInput(stream)
	} else {
		m.stdin = nil
	}
	m.hosts[entry.ID] = h
	m.mu.Unlock()

	// Register with relay system
	m.bus.Send(ctx, event.Event{
		System: relay.System,
		Kind:   relay.HostRegister,
		Path:   entry.ID.String(),
		Data:   relay.Receiver(h),
	})

	// Register with supervisor
	m.bus.Send(ctx, event.Event{
		System: supervisor.System,
		Kind:   supervisor.ServiceRegister,
		Path:   entry.ID.String(),
		Data: &supervisor.Entry{
			Service: h,
			Config:  cfg.Lifecycle,
		},
	})

	m.log.Info("terminal host added", zap.String("id", entry.ID.String()))
	return nil
}

// shareInput is called under m.mu. Hosts attached to the same file must use
// the same cursor even if a different stdin was used for an intervening host.
func (m *Manager) shareInput(input *streamInput) *streamInput {
	if m.stdin != nil && m.stdin.source == input.source {
		return m.stdin
	}
	for _, host := range m.hosts {
		if stream, ok := host.stdin.(*streamInput); ok && stream.source == input.source {
			input = stream
			break
		}
	}
	m.stdin = input
	return input
}

// Update implements registry.EntryListener.
func (m *Manager) Update(ctx context.Context, entry registry.Entry) error {
	previous := m.remove(ctx, entry)
	return m.add(ctx, entry, previous)
}

// Delete implements registry.EntryListener.
func (m *Manager) Delete(ctx context.Context, entry registry.Entry) error {
	m.remove(ctx, entry)
	return nil
}

// remove returns the retired input cursor so an update can carry unread input
// across the remove/add event sequence.
func (m *Manager) remove(ctx context.Context, entry registry.Entry) *streamInput {
	m.mu.Lock()
	host, ok := m.hosts[entry.ID]
	if !ok {
		m.mu.Unlock()
		return nil
	}
	delete(m.hosts, entry.ID)
	m.mu.Unlock()

	// Unregister from supervisor
	m.bus.Send(ctx, event.Event{
		System: supervisor.System,
		Kind:   supervisor.ServiceRemove,
		Path:   entry.ID.String(),
	})

	// Unregister from relay
	m.bus.Send(ctx, event.Event{
		System: relay.System,
		Kind:   relay.HostDelete,
		Path:   entry.ID.String(),
	})

	// The supervisor owns the host lifecycle: ServiceRemove above stops it on
	// commit, and an update that re-registers a replacement in the same
	// transaction retires it there.

	m.log.Info("terminal host deleted", zap.String("id", entry.ID.String()))
	stream, _ := host.stdin.(*streamInput)
	return stream
}

// GetHost returns a host by ID.
func (m *Manager) GetHost(hostID string) (process.Host, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	for id, h := range m.hosts {
		if id.String() == hostID {
			return h, true
		}
	}
	return nil, false
}

// compositeLifecycle wraps global lifecycle with host-specific handlers.
type compositeLifecycle struct {
	global process.Lifecycle
	host   process.Lifecycle
}

func (c *compositeLifecycle) OnStart(ctx context.Context, processID pid.PID, proc process.Process) error {
	globalStarted := false
	if c.global != nil {
		if err := c.global.OnStart(ctx, processID, proc); err != nil {
			return err
		}
		globalStarted = true
	}
	if c.host != nil {
		if err := c.host.OnStart(ctx, processID, proc); err != nil {
			if globalStarted {
				c.global.OnComplete(ctx, processID, &runtime.Result{Error: err})
			}
			return err
		}
	}
	return nil
}

func (c *compositeLifecycle) OnComplete(ctx context.Context, processID pid.PID, result *runtime.Result) {
	if c.global != nil {
		c.global.OnComplete(ctx, processID, result)
	}
	if c.host != nil {
		c.host.OnComplete(ctx, processID, result)
	}
}
