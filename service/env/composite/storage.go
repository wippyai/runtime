// SPDX-License-Identifier: MPL-2.0

package composite

import (
	"context"
	"errors"

	"github.com/wippyai/runtime/api/env"
)

// Storage combines multiple storages with fallback.
// Get operations search storages in order until a value is found.
// Set/Delete operations apply only to the first (primary) storage.
type Storage struct {
	storages []env.Storage
}

// Verify Storage implements env.Storage and env.StorageChain
var (
	_ env.Storage      = (*Storage)(nil)
	_ env.StorageChain = (*Storage)(nil)
)

// NewStorage creates a composite storage from multiple underlying storages.
// At least one storage must be provided.
func NewStorage(storages []env.Storage) (*Storage, error) {
	if len(storages) == 0 {
		return nil, env.ErrNoStorages
	}

	copied := make([]env.Storage, len(storages))
	copy(copied, storages)

	return &Storage{
		storages: copied,
	}, nil
}

// Storages returns the storages it reads from, in order; writes go to the first.
func (s *Storage) Storages() []env.Storage {
	return append([]env.Storage(nil), s.storages...)
}

// Get retrieves a value by searching storages in order.
// The first storage that has the key (returns nil error) is used.
// Empty string is a valid value.
func (s *Storage) Get(ctx context.Context, name string) (string, error) {
	for _, storage := range s.storages {
		value, err := storage.Get(ctx, name)
		if err == nil {
			return value, nil
		}
		// Only continue to next storage if key was not found
		// Other errors (permission, IO) should stop the search
		if !errors.Is(err, env.ErrVariableNotFound) {
			return "", err
		}
	}

	return "", env.ErrVariableNotFound
}

// Set stores a value in the primary (first) storage.
func (s *Storage) Set(ctx context.Context, name, value string) error {
	return s.storages[0].Set(ctx, name, value)
}

// Delete removes a value from the primary (first) storage.
func (s *Storage) Delete(ctx context.Context, name string) error {
	return s.storages[0].Delete(ctx, name)
}

// List returns all variables from all storages.
// Variables from earlier storages take precedence over later ones.
func (s *Storage) List(ctx context.Context) (map[string]string, error) {
	result := make(map[string]string)

	for _, storage := range s.storages {
		storageVars, err := storage.List(ctx)
		if err != nil {
			continue
		}

		for k, v := range storageVars {
			if _, exists := result[k]; !exists {
				result[k] = v
			}
		}
	}

	return result, nil
}
