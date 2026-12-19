// SPDX-License-Identifier: MPL-2.0

package memory

import (
	"context"
	"sync"

	"github.com/wippyai/runtime/api/env"
	"github.com/wippyai/runtime/api/event"
	"github.com/wippyai/runtime/api/payload"
	"github.com/wippyai/runtime/api/registry"
	envsvc "github.com/wippyai/runtime/api/service/env"
	entryutil "github.com/wippyai/runtime/system/entry"
	sysenv "github.com/wippyai/runtime/system/env"
	"go.uber.org/zap"
)

// Manager handles memory storage lifecycle and registry integration.
type Manager struct {
	dtt      payload.Transcoder
	bus      event.Bus
	log      *zap.Logger
	storages map[registry.ID]*Storage
	mu       sync.RWMutex
}

// NewManager creates a new memory storage manager.
func NewManager(
	bus event.Bus,
	dtt payload.Transcoder,
	log *zap.Logger,
) *Manager {
	if log == nil {
		log = zap.NewNop()
	}
	return &Manager{
		log:      log,
		dtt:      dtt,
		bus:      bus,
		storages: make(map[registry.ID]*Storage),
	}
}

// Add registers a new memory storage from registry entry.
func (m *Manager) Add(ctx context.Context, entry registry.Entry) error {
	return m.upsert(ctx, entry, false)
}

// Update updates an existing memory storage while preserving its stored values.
func (m *Manager) Update(ctx context.Context, entry registry.Entry) error {
	return m.upsert(ctx, entry, true)
}

func (m *Manager) upsert(ctx context.Context, entry registry.Entry, preserveExisting bool) error {
	if entry.Kind != envsvc.StorageMemory {
		return sysenv.NewUnsupportedKindError(entry.Kind)
	}

	cfg, err := entryutil.DecodeEntryConfig[envsvc.MemoryStorageConfig](ctx, m.dtt, entry)
	if err != nil {
		return sysenv.NewDecodeConfigError(err)
	}

	if err := cfg.Validate(); err != nil {
		return sysenv.NewInvalidConfigError(err)
	}

	m.mu.Lock()
	var storage *Storage
	if preserveExisting {
		storage = m.storages[entry.ID]
	}
	if storage == nil {
		storage = NewStorage(nil)
		m.storages[entry.ID] = storage
	}
	m.mu.Unlock()

	// The registry has the storage before Add returns; the event is a notification.
	if reg := env.GetRegistry(ctx); reg != nil {
		reg.RegisterStorage(entry.ID, storage)
	}

	m.bus.Send(ctx, event.Event{
		System: env.System,
		Kind:   env.StorageRegister,
		Path:   entry.ID.String(),
		Data:   storage,
	})

	m.log.Info("registered memory environment storage",
		zap.String("id", entry.ID.String()))

	return nil
}

// Delete removes a memory storage.
func (m *Manager) Delete(ctx context.Context, entry registry.Entry) error {
	if entry.Kind != envsvc.StorageMemory {
		return sysenv.NewUnsupportedKindError(entry.Kind)
	}

	m.mu.Lock()
	_, exists := m.storages[entry.ID]
	if !exists {
		m.mu.Unlock()
		return sysenv.NewStorageNotExistsError(entry.ID.String())
	}
	delete(m.storages, entry.ID)
	m.mu.Unlock()

	// The registry drops the storage before Delete returns; the event is a notification.
	if reg := env.GetRegistry(ctx); reg != nil {
		reg.UnregisterStorage(entry.ID)
	}

	m.bus.Send(ctx, event.Event{
		System: env.System,
		Kind:   env.StorageDelete,
		Path:   entry.ID.String(),
	})

	m.log.Info("deleted memory environment storage",
		zap.String("id", entry.ID.String()))

	return nil
}

// GetStorage retrieves a storage by ID.
func (m *Manager) GetStorage(id registry.ID) (env.Storage, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	storage, exists := m.storages[id]
	if !exists {
		return nil, false
	}
	return storage, true
}
