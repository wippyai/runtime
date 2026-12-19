// SPDX-License-Identifier: MPL-2.0

package static

import (
	"context"
	"sync"

	"github.com/wippyai/runtime/api/env"
	"github.com/wippyai/runtime/api/event"
	"github.com/wippyai/runtime/api/payload"
	"github.com/wippyai/runtime/api/registry"
	envsvc "github.com/wippyai/runtime/api/service/env"
	envos "github.com/wippyai/runtime/service/env/os"
	entryutil "github.com/wippyai/runtime/system/entry"
	sysenv "github.com/wippyai/runtime/system/env"
	"go.uber.org/zap"
)

// Manager handles static storage lifecycle and registry integration.
type Manager struct {
	dtt      payload.Transcoder
	bus      event.Bus
	log      *zap.Logger
	storages map[registry.ID]env.Storage
	mu       sync.RWMutex
}

// NewManager creates a new static storage manager.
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
		storages: make(map[registry.ID]env.Storage),
	}
}

// Add registers a new static storage from registry entry.
func (m *Manager) Add(ctx context.Context, entry registry.Entry) error {
	if entry.Kind != envsvc.StorageStatic {
		return sysenv.NewUnsupportedKindError(entry.Kind)
	}

	cfg, err := entryutil.DecodeEntryConfig[envsvc.StaticStorageConfig](ctx, m.dtt, entry)
	if err != nil {
		return sysenv.NewDecodeConfigError(err)
	}

	if err := cfg.Validate(); err != nil {
		return sysenv.NewInvalidConfigError(err)
	}

	storage := envos.NewStaticStorage(cfg.Values)

	m.mu.Lock()
	m.storages[entry.ID] = storage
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

	m.log.Info("registered static environment storage",
		zap.String("id", entry.ID.String()),
		zap.Int("value_count", len(cfg.Values)))

	return nil
}

// Update updates an existing static storage (recreates it).
func (m *Manager) Update(ctx context.Context, entry registry.Entry) error {
	return m.Add(ctx, entry)
}

// Delete removes a static storage.
func (m *Manager) Delete(ctx context.Context, entry registry.Entry) error {
	if entry.Kind != envsvc.StorageStatic {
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

	m.log.Info("deleted static environment storage",
		zap.String("id", entry.ID.String()))

	return nil
}

// GetStorage retrieves a storage by ID.
func (m *Manager) GetStorage(id registry.ID) (env.Storage, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	storage, exists := m.storages[id]
	return storage, exists
}
