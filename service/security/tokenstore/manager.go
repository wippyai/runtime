// SPDX-License-Identifier: MPL-2.0

package tokenstore

import (
	"context"
	"sync"

	envapi "github.com/wippyai/runtime/api/env"
	"github.com/wippyai/runtime/api/event"
	"github.com/wippyai/runtime/api/payload"
	"github.com/wippyai/runtime/api/registry"
	"github.com/wippyai/runtime/api/resource"
	"github.com/wippyai/runtime/api/security"
	tokenstoreapi "github.com/wippyai/runtime/api/service/security/tokenstore"
	entryutil "github.com/wippyai/runtime/system/entry"
	systemresource "github.com/wippyai/runtime/system/resource"
	"go.uber.org/zap"
)

// Manager manages token store lifecycle and serves as resource provider
type Manager struct {
	dtt         payload.Transcoder
	bus         event.Bus
	resources   resource.Registry
	secRegistry security.Registry
	log         *zap.Logger
	entries     map[registry.ID]registry.Entry
	envs        map[registry.ID]envapi.Registry
	stores      map[registry.ID]*TokenStore
	mu          sync.RWMutex
}

// NewManager creates a new token store manager
func NewManager(
	bus event.Bus,
	dtt payload.Transcoder,
	resources resource.Registry,
	secRegistry security.Registry,
	log *zap.Logger,
) *Manager {
	if log == nil {
		log = zap.NewNop()
	}
	return &Manager{
		log:         log,
		dtt:         dtt,
		bus:         bus,
		resources:   resources,
		secRegistry: secRegistry,
		entries:     make(map[registry.ID]registry.Entry),
		envs:        make(map[registry.ID]envapi.Registry),
		stores:      make(map[registry.ID]*TokenStore),
	}
}

// Add implements registry.EntryListener - registers token store configuration
func (m *Manager) Add(ctx context.Context, entry registry.Entry) error {
	if entry.Kind != tokenstoreapi.TokenStore {
		return NewUnsupportedEntryKindError(entry.Kind)
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	if _, exists := m.entries[entry.ID]; exists {
		return NewTokenStoreAlreadyExistsError(entry.ID.String())
	}

	// The entry is validated as it will be decoded and kept as loaded; values the environment has not
	// supplied yet are not an error here, they resolve when the store is built.
	cfg, _, err := entryutil.DecodeEntryConfigReporting[tokenstoreapi.Config](ctx, m.dtt, entry)
	if err != nil {
		return NewDecodeTokenStoreConfigError(err)
	}

	m.entries[entry.ID] = entry
	m.envs[entry.ID] = envapi.GetRegistry(ctx)

	// Register as resource provider (this manager is the provider)
	m.bus.Send(ctx, event.Event{
		System: resource.System,
		Kind:   resource.Register,
		Path:   entry.ID.String(),
		Data: resource.Entry{
			ID:       entry.ID,
			Provider: m,
			Meta:     entry.Meta,
		},
	})

	m.log.Info("registered token store configuration",
		zap.String("id", entry.ID.String()),
		zap.String("store", cfg.Store.Name))

	return nil
}

// Update implements registry.EntryListener - updates token store configuration
func (m *Manager) Update(ctx context.Context, entry registry.Entry) error {
	if entry.Kind != tokenstoreapi.TokenStore {
		return NewUnsupportedEntryKindError(entry.Kind)
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	if _, exists := m.entries[entry.ID]; !exists {
		return NewTokenStoreNotFoundError(entry.ID.String())
	}

	cfg, _, err := entryutil.DecodeEntryConfigReporting[tokenstoreapi.Config](ctx, m.dtt, entry)
	if err != nil {
		return NewDecodeTokenStoreConfigError(err)
	}

	m.entries[entry.ID] = entry
	m.envs[entry.ID] = envapi.GetRegistry(ctx)

	// If we've already created a store for this ID, remove it so it gets recreated
	// with the new configuration on next acquisition
	delete(m.stores, entry.ID)

	// Update resource registration
	m.bus.Send(ctx, event.Event{
		System: resource.System,
		Kind:   resource.Update,
		Path:   entry.ID.String(),
		Data: resource.Entry{
			ID:       entry.ID,
			Provider: m,
			Meta:     entry.Meta,
		},
	})

	m.log.Info("updated token store configuration",
		zap.String("id", entry.ID.String()),
		zap.String("store", cfg.Store.Name))

	return nil
}

// Delete implements registry.EntryListener - removes token store configuration
func (m *Manager) Delete(ctx context.Context, entry registry.Entry) error {
	if entry.Kind != tokenstoreapi.TokenStore {
		return NewUnsupportedEntryKindError(entry.Kind)
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	if _, exists := m.entries[entry.ID]; !exists {
		return NewTokenStoreNotFoundError(entry.ID.String())
	}

	// Remove the entry and any cached store
	delete(m.entries, entry.ID)
	delete(m.envs, entry.ID)
	delete(m.stores, entry.ID)

	// Unregister resource provider
	m.bus.Send(ctx, event.Event{
		System: resource.System,
		Kind:   resource.Delete,
		Path:   entry.ID.String(),
		Data:   entry.ID,
	})

	m.log.Info("deleted token store configuration",
		zap.String("id", entry.ID.String()))

	return nil
}

// Acquire implements resource.Provider - creates and returns a token store
func (m *Manager) Acquire(ctx context.Context, id registry.ID, mode resource.AccessMode) (resource.Resource[any], error) {
	m.mu.RLock()
	entry, exists := m.entries[id]
	envs := m.envs[id]

	// Check if we already have a cached store
	store, storeExists := m.stores[id]
	m.mu.RUnlock()

	if !exists {
		return nil, NewTokenStoreNotFoundError(id.String())
	}

	// Only support normal mode
	if mode != resource.ModeNormal {
		return nil, systemresource.ErrLocked
	}

	// Create the store if it doesn't exist yet
	if !storeExists {
		m.mu.Lock()
		// Check again in case another goroutine created it while we were waiting
		store, storeExists = m.stores[id]
		if !storeExists {
			storeCfg, err := m.buildConfig(ctx, entry, envs)
			if err != nil {
				m.mu.Unlock()
				return nil, err
			}
			store, err = NewStoreTokenStore(storeCfg, m.dtt, m.resources, m.secRegistry)
			if err != nil {
				m.mu.Unlock()
				return nil, NewCreateTokenStoreError(err)
			}
			m.stores[id] = store
		}
		m.mu.Unlock()
	}

	// Create and return token store resource
	return &tokenStoreResource{
		store: store,
	}, nil
}

// tokenStoreResource is a resource that provides access to a token store
type tokenStoreResource struct {
	store  *TokenStore
	mu     sync.Mutex
	closed bool
}

// Get implements resource.Resource
func (r *tokenStoreResource) Get() (any, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.closed {
		return nil, resource.ErrReleased
	}

	return r.store, nil
}

// Release implements resource.Resource
func (r *tokenStoreResource) Release() {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.closed {
		return
	}

	r.closed = true
}

// buildConfig decodes the entry with its environment values as they are now. A value declared from the
// environment that has none yet, a bootloader may still be generating it, leaves the store unbuilt: it would
// otherwise be built with that value empty and stay so.
func (m *Manager) buildConfig(ctx context.Context, entry registry.Entry, envs envapi.Registry) (*tokenstoreapi.Config, error) {
	if envs != nil {
		ctx = envapi.WithRegistry(ctx, envs)
	}
	cfg, report, err := entryutil.DecodeEntryConfigReporting[tokenstoreapi.Config](ctx, m.dtt, entry)
	if err != nil {
		return nil, NewDecodeTokenStoreConfigError(err)
	}
	if len(report.Empty) > 0 {
		return nil, NewEnvValueUnavailableError(report.Empty)
	}

	cfg.Store = cfg.Store.WithDefaultNS(entry.ID.NS)
	if cfg.SubjectLookup.Name != "" {
		cfg.SubjectLookup = cfg.SubjectLookup.WithDefaultNS(entry.ID.NS)
	}
	return cfg, nil
}
