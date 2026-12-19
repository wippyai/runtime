// SPDX-License-Identifier: MPL-2.0

package composite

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

type Manager struct {
	dtt      payload.Transcoder
	bus      event.Bus
	log      *zap.Logger
	storages map[registry.ID]*Storage
	mu       sync.RWMutex
}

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

func (m *Manager) Add(ctx context.Context, entry registry.Entry) error {
	if entry.Kind != envsvc.StorageRouter {
		return sysenv.NewUnsupportedKindError(entry.Kind)
	}

	cfg, err := entryutil.DecodeEntryConfig[envsvc.RouterStorageConfig](ctx, m.dtt, entry)
	if err != nil {
		return sysenv.NewDecodeConfigError(err)
	}

	if err := cfg.Validate(); err != nil {
		return sysenv.NewInvalidConfigError(err)
	}

	selectedStorages := make([]env.Storage, 0, len(cfg.Storages))
	for _, storageName := range cfg.Storages {
		storageID := registry.ParseID(storageName)
		storage, err := m.findStorage(ctx, storageID)
		if err != nil {
			return sysenv.NewStorageNotFoundError(storageName)
		}
		selectedStorages = append(selectedStorages, storage)
	}

	storage, err := NewStorage(selectedStorages)
	if err != nil {
		return sysenv.NewCreateStorageError(err)
	}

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

	m.log.Info("registered composite environment storage",
		zap.String("id", entry.ID.String()),
		zap.Int("storage_count", len(selectedStorages)))

	return nil
}

func (m *Manager) findStorage(ctx context.Context, id registry.ID) (env.Storage, error) {
	m.mu.RLock()
	if storage, exists := m.storages[id]; exists {
		m.mu.RUnlock()
		return storage, nil
	}
	m.mu.RUnlock()

	reg := env.GetRegistry(ctx)
	if reg == nil {
		return nil, env.ErrStorageNotFound
	}

	return reg.GetStorage(ctx, id)
}

func (m *Manager) Update(ctx context.Context, entry registry.Entry) error {
	return m.Add(ctx, entry)
}

func (m *Manager) Delete(ctx context.Context, entry registry.Entry) error {
	if entry.Kind != envsvc.StorageRouter {
		return sysenv.NewUnsupportedKindError(entry.Kind)
	}

	m.mu.Lock()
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

	m.log.Info("deleted composite environment storage",
		zap.String("id", entry.ID.String()))

	return nil
}

func (m *Manager) GetStorage(id registry.ID) (env.Storage, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	storage, exists := m.storages[id]
	if !exists {
		return nil, false
	}
	return storage, true
}
