// SPDX-License-Identifier: MPL-2.0

package tokenstore

import (
	"context"
	"fmt"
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
	configs     map[registry.ID]*tokenstoreapi.Config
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
		configs:     make(map[registry.ID]*tokenstoreapi.Config),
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

	if _, exists := m.configs[entry.ID]; exists {
		return NewTokenStoreAlreadyExistsError(entry.ID.String())
	}

	// Decode and initialize configuration
	cfg, err := entryutil.DecodeEntryConfig[tokenstoreapi.Config](ctx, m.dtt, entry)
	if err != nil {
		return NewDecodeTokenStoreConfigError(err)
	}

	cfg.Store = cfg.Store.WithDefaultNS(entry.ID.NS)
	if cfg.SubjectLookup.Name != "" {
		cfg.SubjectLookup = cfg.SubjectLookup.WithDefaultNS(entry.ID.NS)
	}

	// Store the configuration (actual token store will be created during acquisition)
	m.configs[entry.ID] = cfg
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
		zap.String("store", cfg.Store.String()))

	return nil
}

// Update implements registry.EntryListener - updates token store configuration
func (m *Manager) Update(ctx context.Context, entry registry.Entry) error {
	if entry.Kind != tokenstoreapi.TokenStore {
		return NewUnsupportedEntryKindError(entry.Kind)
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	if _, exists := m.configs[entry.ID]; !exists {
		return NewTokenStoreNotFoundError(entry.ID.String())
	}

	// Decode and initialize updated configuration
	cfg, err := entryutil.DecodeEntryConfig[tokenstoreapi.Config](ctx, m.dtt, entry)
	if err != nil {
		return NewDecodeTokenStoreConfigError(err)
	}

	cfg.Store = cfg.Store.WithDefaultNS(entry.ID.NS)
	if cfg.SubjectLookup.Name != "" {
		cfg.SubjectLookup = cfg.SubjectLookup.WithDefaultNS(entry.ID.NS)
	}

	// Update configuration
	m.configs[entry.ID] = cfg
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
		zap.String("store", cfg.Store.String()))

	return nil
}

// Delete implements registry.EntryListener - removes token store configuration
func (m *Manager) Delete(ctx context.Context, entry registry.Entry) error {
	if entry.Kind != tokenstoreapi.TokenStore {
		return NewUnsupportedEntryKindError(entry.Kind)
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	if _, exists := m.configs[entry.ID]; !exists {
		return NewTokenStoreNotFoundError(entry.ID.String())
	}

	// Remove configuration and any cached store
	delete(m.configs, entry.ID)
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
	cfg, exists := m.configs[id]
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
			storeCfg, err := signingConfig(ctx, cfg, envs)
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

// signingConfig returns cfg with the signing key an environment variable supplies. The variable can gain its
// value after the entry was added, a bootloader generating the key on a first boot, so it is read when
// the store is built. A store whose key variable has no value is not built: it would sign nothing and
// accept unsigned tokens that stop validating once the key exists.
func signingConfig(ctx context.Context, cfg *tokenstoreapi.Config, envs envapi.Registry) (*tokenstoreapi.Config, error) {
	if cfg.TokenKey != "" || cfg.TokenKeyEnv == "" {
		return cfg, nil
	}
	if envs == nil {
		return nil, NewTokenKeyEnvNotWiredError(cfg.TokenKeyEnv)
	}
	value, found, err := envs.Lookup(ctx, cfg.TokenKeyEnv)
	if err != nil {
		return nil, fmt.Errorf("read token signing key variable %s: %w", cfg.TokenKeyEnv, err)
	}
	if !found || value == "" {
		return nil, NewTokenKeyUnavailableError(cfg.TokenKeyEnv)
	}
	keyed := *cfg
	keyed.TokenKey = value
	return &keyed, nil
}
