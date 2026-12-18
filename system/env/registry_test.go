// SPDX-License-Identifier: MPL-2.0

package env

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	ctxapi "github.com/wippyai/runtime/api/context"
	"github.com/wippyai/runtime/api/env"
	apierror "github.com/wippyai/runtime/api/error"
	"github.com/wippyai/runtime/api/registry"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

// mockStorage implements env.Storage for testing with thread safety.
type mockStorage struct {
	data  map[string]string
	mutex sync.RWMutex
}

func newMockStorage(data map[string]string) *mockStorage {
	if data == nil {
		data = make(map[string]string)
	}
	return &mockStorage{data: data}
}

func (m *mockStorage) Get(_ context.Context, name string) (string, error) {
	m.mutex.RLock()
	defer m.mutex.RUnlock()

	if value, exists := m.data[name]; exists {
		return value, nil
	}
	return "", env.ErrVariableNotFound
}

func (m *mockStorage) Set(_ context.Context, name, value string) error {
	m.mutex.Lock()
	defer m.mutex.Unlock()

	m.data[name] = value
	return nil
}

func (m *mockStorage) Delete(_ context.Context, name string) error {
	m.mutex.Lock()
	defer m.mutex.Unlock()

	delete(m.data, name)
	return nil
}

func (m *mockStorage) List(_ context.Context) (map[string]string, error) {
	m.mutex.RLock()
	defer m.mutex.RUnlock()

	result := make(map[string]string, len(m.data))
	for k, v := range m.data {
		result[k] = v
	}
	return result, nil
}

func setupTestRegistry() (*Registry, context.Context) {
	reg := NewRegistry(zap.NewNop())
	ctx := ctxapi.NewRootContext()
	return reg, ctx
}

func TestRegistry_Get_VariableWithName(t *testing.T) {
	reg, ctx := setupTestRegistry()

	storage := newMockStorage(map[string]string{
		"test_var": "test_value",
	})
	storageID := registry.ParseID("app:storage")
	reg.RegisterStorage(storageID, storage)

	variable := env.Variable{
		ID:        registry.ParseID("app:my_var"),
		Name:      "test_var", // getEnvName() will return this
		StorageID: storageID,
	}
	require.NoError(t, reg.RegisterVariable(variable))

	// Can access by Name
	value, err := reg.Get(ctx, "test_var")
	require.NoError(t, err)
	assert.Equal(t, "test_value", value)

	// Can also access by ID string (fallback behavior)
	value, err = reg.Get(ctx, "app:my_var")
	require.NoError(t, err)
	assert.Equal(t, "test_value", value)
}

func TestRegistry_Get_VariableWithoutName(t *testing.T) {
	reg, ctx := setupTestRegistry()

	storage := newMockStorage(map[string]string{
		"app:my_var": "id_value", // Storage key is full ID string
	})
	storageID := registry.ParseID("app:storage")
	reg.RegisterStorage(storageID, storage)

	variable := env.Variable{
		ID:        registry.ParseID("app:my_var"),
		Name:      "", // Empty name - getEnvName() will return ID.String()
		StorageID: storageID,
	}
	require.NoError(t, reg.RegisterVariable(variable))

	// Can access by full ID string
	value, err := reg.Get(ctx, "app:my_var")
	require.NoError(t, err)
	assert.Equal(t, "id_value", value)

	// Cannot access by short name (not registered)
	_, err = reg.Get(ctx, "my_var")
	require.ErrorIs(t, err, env.ErrVariableNotFound)
}

func TestRegistry_Set_VariableWithName(t *testing.T) {
	reg, ctx := setupTestRegistry()

	storage := newMockStorage(map[string]string{
		"test_var": "initial_value",
	})
	storageID := registry.ParseID("app:storage")
	reg.RegisterStorage(storageID, storage)

	variable := env.Variable{
		ID:        registry.ParseID("app:my_var"),
		Name:      "test_var",
		StorageID: storageID,
		ReadOnly:  false,
	}
	require.NoError(t, reg.RegisterVariable(variable))

	// Can set by Name
	err := reg.Set(ctx, "test_var", "new_value")
	require.NoError(t, err)

	// Verify change
	value, err := reg.Get(ctx, "test_var")
	require.NoError(t, err)
	assert.Equal(t, "new_value", value)

	// Can also set by ID string (fallback behavior)
	err = reg.Set(ctx, "app:my_var", "id_value")
	require.NoError(t, err)

	// Verify change
	value, err = reg.Get(ctx, "test_var")
	require.NoError(t, err)
	assert.Equal(t, "id_value", value)
}

func TestRegistry_Set_VariableWithoutName(t *testing.T) {
	reg, ctx := setupTestRegistry()

	storage := newMockStorage(map[string]string{
		"app:my_var": "initial_value",
	})
	storageID := registry.ParseID("app:storage")
	reg.RegisterStorage(storageID, storage)

	variable := env.Variable{
		ID:        registry.ParseID("app:my_var"),
		Name:      "",
		StorageID: storageID,
		ReadOnly:  false,
	}
	require.NoError(t, reg.RegisterVariable(variable))

	// Can set by full ID string
	err := reg.Set(ctx, "app:my_var", "new_value")
	require.NoError(t, err)

	// Verify change
	value, err := reg.Get(ctx, "app:my_var")
	require.NoError(t, err)
	assert.Equal(t, "new_value", value)
}

func TestRegistry_ReadOnlyVariable(t *testing.T) {
	reg, ctx := setupTestRegistry()

	storage := newMockStorage(map[string]string{
		"readonly_var": "readonly_value",
	})
	storageID := registry.ParseID("app:storage")
	reg.RegisterStorage(storageID, storage)

	variable := env.Variable{
		ID:        registry.ParseID("app:readonly_var"),
		Name:      "readonly_var",
		StorageID: storageID,
		ReadOnly:  true,
	}
	require.NoError(t, reg.RegisterVariable(variable))

	// Can read
	value, err := reg.Get(ctx, "readonly_var")
	require.NoError(t, err)
	assert.Equal(t, "readonly_value", value)

	// Cannot write
	err = reg.Set(ctx, "readonly_var", "new_value")
	require.ErrorIs(t, err, env.ErrVariableReadOnly)
}

func TestRegistry_DefaultValue(t *testing.T) {
	reg, ctx := setupTestRegistry()

	storage := newMockStorage(map[string]string{})
	storageID := registry.ParseID("app:storage")
	reg.RegisterStorage(storageID, storage)

	variable := env.Variable{
		ID:           registry.ParseID("app:default_var"),
		Name:         "default_var",
		StorageID:    storageID,
		DefaultValue: "default_value",
	}
	require.NoError(t, reg.RegisterVariable(variable))

	// Should return default value when not in storage
	value, err := reg.Get(ctx, "default_var")
	require.NoError(t, err)
	assert.Equal(t, "default_value", value)

	// Should return storage value when present
	err = storage.Set(ctx, "default_var", "storage_value")
	require.NoError(t, err)
	value, err = reg.Get(ctx, "default_var")
	require.NoError(t, err)
	assert.Equal(t, "storage_value", value)
}

func TestRegistry_Lookup(t *testing.T) {
	reg, ctx := setupTestRegistry()

	storage := newMockStorage(map[string]string{
		"existing_var": "existing_value",
		"empty_var":    "",
	})
	storageID := registry.ParseID("app:storage")
	reg.RegisterStorage(storageID, storage)

	require.NoError(t, reg.RegisterVariable(env.Variable{
		ID:        registry.ParseID("app:existing_var"),
		Name:      "existing_var",
		StorageID: storageID,
	}))
	require.NoError(t, reg.RegisterVariable(env.Variable{
		ID:           registry.ParseID("app:empty_var"),
		Name:         "empty_var",
		StorageID:    storageID,
		DefaultValue: "should_not_use",
	}))
	require.NoError(t, reg.RegisterVariable(env.Variable{
		ID:           registry.ParseID("app:missing_var"),
		Name:         "missing_var",
		StorageID:    storageID,
		DefaultValue: "default_for_missing",
	}))

	t.Run("found with value", func(t *testing.T) {
		value, found, err := reg.Lookup(ctx, "existing_var")
		require.NoError(t, err)
		assert.True(t, found)
		assert.Equal(t, "existing_value", value)
	})

	t.Run("empty value treated as not found", func(t *testing.T) {
		value, found, err := reg.Lookup(ctx, "empty_var")
		require.NoError(t, err)
		assert.False(t, found, "empty string should be treated as not found")
		assert.Equal(t, "", value)
	})

	t.Run("not found", func(t *testing.T) {
		value, found, err := reg.Lookup(ctx, "missing_var")
		require.NoError(t, err)
		assert.False(t, found)
		assert.Equal(t, "", value) // No default returned by Lookup
	})

	t.Run("Get uses default for missing", func(t *testing.T) {
		value, err := reg.Get(ctx, "missing_var")
		require.NoError(t, err)
		assert.Equal(t, "default_for_missing", value)
	})

	t.Run("variable not registered", func(t *testing.T) {
		_, found, err := reg.Lookup(ctx, "unregistered")
		require.ErrorIs(t, err, env.ErrVariableNotFound)
		assert.False(t, found)
	})
}

func TestRegistry_ErrorCases(t *testing.T) {
	reg, ctx := setupTestRegistry()

	t.Run("VariableNotFound", func(t *testing.T) {
		_, err := reg.Get(ctx, "nonexistent")
		require.ErrorIs(t, err, env.ErrVariableNotFound)

		err = reg.Set(ctx, "nonexistent", "value")
		require.ErrorIs(t, err, env.ErrVariableNotFound)
	})

	t.Run("StorageNotFound", func(t *testing.T) {
		storageID := registry.ParseID("app:ephemeral")
		reg.RegisterStorage(storageID, newMockStorage(nil))
		require.NoError(t, reg.RegisterVariable(env.Variable{
			ID:        registry.ParseID("app:test_var"),
			Name:      "test_var",
			StorageID: storageID,
		}))
		reg.UnregisterStorage(storageID)

		_, err := reg.Get(ctx, "test_var")
		require.ErrorIs(t, err, env.ErrStorageNotFound)

		err = reg.Set(ctx, "test_var", "value")
		require.ErrorIs(t, err, env.ErrStorageNotFound)
	})
}

func TestRegistry_All(t *testing.T) {
	reg, ctx := setupTestRegistry()

	storage1 := newMockStorage(map[string]string{
		"var1": "value1",
		"var2": "value2",
	})
	storage2 := newMockStorage(map[string]string{
		"var3": "value3",
	})

	reg.RegisterStorage(registry.ParseID("app:storage1"), storage1)
	reg.RegisterStorage(registry.ParseID("app:storage2"), storage2)

	all, err := reg.All(ctx)
	require.NoError(t, err)

	expected := map[string]string{
		"var1": "value1",
		"var2": "value2",
		"var3": "value3",
	}
	assert.Equal(t, expected, all)
}

func TestRegistry_Variable_Validation(t *testing.T) {
	tests := []struct {
		name      string
		wantError string
		variable  env.Variable
	}{
		{
			name: "valid_with_name",
			variable: env.Variable{
				Name:      "valid_name",
				StorageID: registry.ParseID("app:storage"),
			},
			wantError: "",
		},
		{
			name: "valid_without_name",
			variable: env.Variable{
				Name:      "",
				StorageID: registry.ParseID("app:storage"),
			},
			wantError: "",
		},
		{
			name: "invalid_name_dash",
			variable: env.Variable{
				Name:      "invalid-name",
				StorageID: registry.ParseID("app:storage"),
			},
			wantError: "must only contain alphanumeric",
		},
		{
			name: "invalid_name_space",
			variable: env.Variable{
				Name:      "invalid name",
				StorageID: registry.ParseID("app:storage"),
			},
			wantError: "must only contain alphanumeric",
		},
		{
			name: "empty_name_allowed",
			variable: env.Variable{
				Name:      "",
				StorageID: registry.ParseID("app:storage"),
			},
			wantError: "",
		},
		{
			name: "invalid_storage_id_empty_ns",
			variable: env.Variable{
				Name:      "valid_name",
				StorageID: registry.NewID("", "storage"),
			},
			wantError: "invalid storage ID format",
		},
		{
			name: "invalid_storage_id_empty_name",
			variable: env.Variable{
				Name:      "valid_name",
				StorageID: registry.NewID("app", ""),
			},
			wantError: "invalid storage ID format",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.variable.Validate()
			if tt.wantError == "" {
				assert.NoError(t, err)
			} else {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantError)
			}
		})
	}
}

func TestRegistry_RegisterStorage(t *testing.T) {
	reg, ctx := setupTestRegistry()

	t.Run("ValidStorage", func(t *testing.T) {
		storage := newMockStorage(nil)
		storageID := registry.ParseID("app:test-storage")

		reg.RegisterStorage(storageID, storage)

		stored, exists := reg.storages.Load(storageID)
		assert.True(t, exists)
		assert.Equal(t, storage, stored)

		retrieved, err := reg.GetStorage(ctx, storageID)
		require.NoError(t, err)
		assert.Same(t, storage, retrieved)
	})
}

func TestRegistry_RegisterStorage_ReplacesExisting(t *testing.T) {
	reg, ctx := setupTestRegistry()

	storageID := registry.ParseID("app:replaceable")
	first := newMockStorage(map[string]string{"KEY": "first"})
	second := newMockStorage(map[string]string{"KEY": "second"})

	reg.RegisterStorage(storageID, first)
	require.NoError(t, reg.RegisterVariable(env.Variable{
		ID:        registry.ParseID("app:key"),
		Name:      "KEY",
		StorageID: storageID,
	}))

	got, err := reg.GetStorage(ctx, storageID)
	require.NoError(t, err)
	assert.Same(t, first, got)

	val, err := reg.Get(ctx, "KEY")
	require.NoError(t, err)
	assert.Equal(t, "first", val)

	reg.RegisterStorage(storageID, second)

	got, err = reg.GetStorage(ctx, storageID)
	require.NoError(t, err)
	assert.Same(t, second, got)

	val, err = reg.Get(ctx, "KEY")
	require.NoError(t, err)
	assert.Equal(t, "second", val)
}

func TestRegistry_RegisterVariable(t *testing.T) {
	reg, _ := setupTestRegistry()

	storage := newMockStorage(nil)
	storageID := registry.ParseID("app:storage")
	reg.RegisterStorage(storageID, storage)

	t.Run("ValidVariable", func(t *testing.T) {
		variable := env.Variable{
			ID:        registry.ParseID("app:test_var"),
			Name:      "test_var",
			StorageID: storageID,
		}

		require.NoError(t, reg.RegisterVariable(variable))

		stored, exists := reg.variablesByID.Load(variable.ID)
		assert.True(t, exists)
		assert.Equal(t, variable, stored)

		_, exists = reg.variablesByName.Load("test_var")
		assert.True(t, exists)
	})

	t.Run("InvalidVariable", func(t *testing.T) {
		variable := env.Variable{
			ID:        registry.ParseID("app:invalid"),
			Name:      "invalid-name", // Invalid name with dash
			StorageID: storageID,
		}

		err := reg.RegisterVariable(variable)
		require.Error(t, err)
		require.ErrorIs(t, err, NewInvalidVariableError(errors.New("")))
		var apiErr apierror.Error
		require.ErrorAs(t, err, &apiErr)
		assert.Equal(t, apierror.Invalid, apiErr.Kind())
		assert.Contains(t, err.Error(), "invalid variable")

		_, exists := reg.variablesByID.Load(variable.ID)
		assert.False(t, exists)
	})

	t.Run("StorageNotFound", func(t *testing.T) {
		variable := env.Variable{
			ID:        registry.ParseID("app:test_var2"),
			Name:      "test_var2",
			StorageID: registry.ParseID("app:nonexistent"),
		}

		err := reg.RegisterVariable(variable)
		require.Error(t, err)
		require.ErrorIs(t, err, NewReferencedStorageNotFoundError("app:nonexistent"))
		var apiErr apierror.Error
		require.ErrorAs(t, err, &apiErr)
		assert.Equal(t, apierror.NotFound, apiErr.Kind())
		assert.Contains(t, err.Error(), "referenced storage not found")

		_, exists := reg.variablesByID.Load(variable.ID)
		assert.False(t, exists)
	})

	t.Run("DuplicateVariableName", func(t *testing.T) {
		variable1 := env.Variable{
			ID:        registry.ParseID("app:var1"),
			Name:      "same_name",
			StorageID: storageID,
		}
		require.NoError(t, reg.RegisterVariable(variable1))

		variable2 := env.Variable{
			ID:        registry.ParseID("app:var2"),
			Name:      "same_name",
			StorageID: storageID,
		}
		require.NoError(t, reg.RegisterVariable(variable2))

		stored, exists := reg.variablesByID.Load(variable2.ID)
		assert.True(t, exists)
		assert.Equal(t, variable2, stored)

		shortcut, ok := reg.variablesByName.Load("same_name")
		require.True(t, ok)
		assert.Equal(t, variable1.ID, shortcut)
	})
}

func TestRegistry_UpdateVariable(t *testing.T) {
	reg, ctx := setupTestRegistry()

	storage1 := newMockStorage(map[string]string{"test_var": "from_storage1"})
	storage2 := newMockStorage(map[string]string{"test_var": "from_storage2"})
	reg.RegisterStorage(registry.ParseID("app:storage1"), storage1)
	reg.RegisterStorage(registry.ParseID("app:storage2"), storage2)

	variable := env.Variable{
		ID:        registry.ParseID("app:test_var"),
		Name:      "test_var",
		StorageID: registry.ParseID("app:storage1"),
	}
	require.NoError(t, reg.RegisterVariable(variable))

	t.Run("ValidUpdate", func(t *testing.T) {
		updatedVariable := env.Variable{
			ID:        variable.ID,
			Name:      "test_var",
			StorageID: registry.ParseID("app:storage2"),
		}

		require.NoError(t, reg.RegisterVariable(updatedVariable))

		stored, exists := reg.variablesByID.Load(variable.ID)
		require.True(t, exists)
		assert.Equal(t, updatedVariable, stored)

		value, err := reg.Get(ctx, "test_var")
		require.NoError(t, err)
		assert.Equal(t, "from_storage2", value)
	})
}

func TestRegistry_UnregisterVariable(t *testing.T) {
	reg, ctx := setupTestRegistry()

	storageID := registry.ParseID("app:storage")
	reg.RegisterStorage(storageID, newMockStorage(map[string]string{"test_var": "value"}))

	variable := env.Variable{
		ID:        registry.ParseID("app:test_var"),
		Name:      "test_var",
		StorageID: storageID,
	}
	require.NoError(t, reg.RegisterVariable(variable))

	reg.UnregisterVariable(variable.ID)

	_, exists := reg.variablesByID.Load(variable.ID)
	assert.False(t, exists)

	_, exists = reg.variablesByName.Load("test_var")
	assert.False(t, exists)

	_, err := reg.Get(ctx, "test_var")
	assert.ErrorIs(t, err, env.ErrVariableNotFound)
}

func TestRegistry_UnregisterStorage(t *testing.T) {
	reg, ctx := setupTestRegistry()

	storage := newMockStorage(nil)
	storageID := registry.ParseID("app:test-storage")
	reg.RegisterStorage(storageID, storage)

	reg.UnregisterStorage(storageID)

	_, exists := reg.storages.Load(storageID)
	assert.False(t, exists)

	_, err := reg.GetStorage(ctx, storageID)
	assert.ErrorIs(t, err, env.ErrStorageNotFound)
}

func TestRegistry_UnregisterStorage_VariableGetReturnsStorageNotFound(t *testing.T) {
	reg, ctx := setupTestRegistry()

	storageID := registry.ParseID("app:storage")
	reg.RegisterStorage(storageID, newMockStorage(map[string]string{"MY_VAR": "value"}))
	require.NoError(t, reg.RegisterVariable(env.Variable{
		ID:        registry.ParseID("app:my_var"),
		Name:      "MY_VAR",
		StorageID: storageID,
	}))

	val, err := reg.Get(ctx, "MY_VAR")
	require.NoError(t, err)
	assert.Equal(t, "value", val)

	reg.UnregisterStorage(storageID)

	_, err = reg.GetStorage(ctx, storageID)
	require.ErrorIs(t, err, env.ErrStorageNotFound)

	_, err = reg.Get(ctx, "MY_VAR")
	require.ErrorIs(t, err, env.ErrStorageNotFound)

	_, found, err := reg.Lookup(ctx, "MY_VAR")
	require.ErrorIs(t, err, env.ErrStorageNotFound)
	assert.False(t, found)

	err = reg.Set(ctx, "MY_VAR", "updated")
	require.ErrorIs(t, err, env.ErrStorageNotFound)
}

func TestRegistry_UnregisterUnknown_NoOp(t *testing.T) {
	reg, ctx := setupTestRegistry()

	// Unregistering from an empty registry is a no-op.
	reg.UnregisterStorage(registry.ParseID("app:missing_storage"))
	reg.UnregisterVariable(registry.ParseID("app:missing_var"))

	// Unregistering unknown IDs leaves registered entries intact.
	storageID := registry.ParseID("app:known_storage")
	storage := newMockStorage(map[string]string{"KNOWN": "value"})
	reg.RegisterStorage(storageID, storage)
	require.NoError(t, reg.RegisterVariable(env.Variable{
		ID:        registry.ParseID("app:known_var"),
		Name:      "KNOWN",
		StorageID: storageID,
	}))

	reg.UnregisterStorage(registry.ParseID("app:other_storage"))
	reg.UnregisterVariable(registry.ParseID("app:other_var"))

	gotStorage, err := reg.GetStorage(ctx, storageID)
	require.NoError(t, err)
	assert.Same(t, storage, gotStorage)

	val, err := reg.Get(ctx, "KNOWN")
	require.NoError(t, err)
	assert.Equal(t, "value", val)
}

func TestRegistry_GetBaseName(t *testing.T) {
	reg, _ := setupTestRegistry()

	t.Run("WithName", func(t *testing.T) {
		variable := &env.Variable{
			Name: "my_var",
		}
		envName := reg.getEnvName(variable)
		assert.Equal(t, "my_var", envName)
	})

	t.Run("WithoutName", func(t *testing.T) {
		variable := &env.Variable{
			ID:   registry.ParseID("app:test"),
			Name: "",
		}
		envName := reg.getEnvName(variable)
		assert.Equal(t, "app:test", envName)
	})
}

func TestRegistry_ConcurrentAccess(t *testing.T) {
	reg, ctx := setupTestRegistry()

	storage := newMockStorage(map[string]string{
		"concurrent_var": "initial_value",
	})
	storageID := registry.ParseID("app:storage")
	reg.RegisterStorage(storageID, storage)

	variable := env.Variable{
		ID:        registry.ParseID("app:concurrent_var"),
		Name:      "concurrent_var",
		StorageID: storageID,
		ReadOnly:  false,
	}
	require.NoError(t, reg.RegisterVariable(variable))

	const numGoroutines = 10
	var wg sync.WaitGroup
	wg.Add(numGoroutines * 2) // Both read and write operations

	for i := 0; i < numGoroutines; i++ {
		go func() {
			defer wg.Done()
			_, err := reg.Get(ctx, "concurrent_var")
			assert.NoError(t, err)
		}()

		go func(idx int) {
			defer wg.Done()
			err := reg.Set(ctx, "concurrent_var", fmt.Sprintf("value_%d", idx))
			assert.NoError(t, err)
		}(i)
	}

	wg.Wait()

	value, err := reg.Get(ctx, "concurrent_var")
	require.NoError(t, err)
	assert.NotEmpty(t, value)
}

func TestRegistry_Get_EmptyStringTreatedAsNotSet(t *testing.T) {
	reg, ctx := setupTestRegistry()

	storage := newMockStorage(map[string]string{
		"empty_var": "",
	})
	storageID := registry.ParseID("app:storage")
	reg.RegisterStorage(storageID, storage)

	variable := env.Variable{
		ID:           registry.ParseID("app:empty_var"),
		Name:         "empty_var",
		StorageID:    storageID,
		DefaultValue: "default_value",
	}
	require.NoError(t, reg.RegisterVariable(variable))

	value, err := reg.Get(ctx, "empty_var")
	require.NoError(t, err)
	assert.Equal(t, "default_value", value, "empty string should be treated as not set, returning default value")

	value, found, err := reg.Lookup(ctx, "empty_var")
	require.NoError(t, err)
	assert.False(t, found, "empty string should be treated as not found")
	assert.Empty(t, value)
}

func TestRegistry_Get_EmptyStringNoDefault(t *testing.T) {
	reg, ctx := setupTestRegistry()

	storage := newMockStorage(map[string]string{
		"empty_var": "",
	})
	storageID := registry.ParseID("app:storage")
	reg.RegisterStorage(storageID, storage)

	variable := env.Variable{
		ID:        registry.ParseID("app:empty_var"),
		Name:      "empty_var",
		StorageID: storageID,
	}
	require.NoError(t, reg.RegisterVariable(variable))

	_, err := reg.Get(ctx, "empty_var")
	assert.ErrorIs(t, err, env.ErrVariableNotFound, "empty string with no default should return not found error")
}

func TestRegistry_RegisterStorageDirect(t *testing.T) {
	reg, ctx := setupTestRegistry()

	storage := newMockStorage(map[string]string{"key": "value"})
	storageID := registry.ParseID("app:direct-storage")

	reg.RegisterStorage(storageID, storage)

	retrieved, err := reg.GetStorage(ctx, storageID)
	require.NoError(t, err)
	assert.Equal(t, storage, retrieved)
}

func TestRegistry_UpdateVariable_NameChange(t *testing.T) {
	reg, ctx := setupTestRegistry()

	storage := newMockStorage(map[string]string{
		"old_name": "value1",
		"new_name": "value2",
	})
	storageID := registry.ParseID("app:storage")
	reg.RegisterStorage(storageID, storage)

	varID := registry.ParseID("app:myvar")

	require.NoError(t, reg.RegisterVariable(env.Variable{
		ID:        varID,
		Name:      "old_name",
		StorageID: storageID,
	}))

	require.NoError(t, reg.RegisterVariable(env.Variable{
		ID:        varID,
		Name:      "new_name",
		StorageID: storageID,
	}))

	_, err := reg.Get(ctx, "old_name")
	assert.ErrorIs(t, err, env.ErrVariableNotFound)

	value, err := reg.Get(ctx, "new_name")
	require.NoError(t, err)
	assert.Equal(t, "value2", value)
}

func TestRegistry_UpdateVariable_InvalidVariable(t *testing.T) {
	reg, ctx := setupTestRegistry()

	storageID := registry.ParseID("app:storage")
	reg.RegisterStorage(storageID, newMockStorage(map[string]string{"test": "original"}))
	varID := registry.ParseID("app:var")
	require.NoError(t, reg.RegisterVariable(env.Variable{
		ID:        varID,
		Name:      "test",
		StorageID: storageID,
	}))

	// Attempt to update with an invalid variable (missing storage ID)
	err := reg.RegisterVariable(env.Variable{
		ID:   varID,
		Name: "test",
	})
	require.Error(t, err)
	require.ErrorIs(t, err, NewInvalidVariableError(env.ErrInvalidStorageID))
	require.ErrorIs(t, err, env.ErrInvalidStorageID)
	var apiErr apierror.Error
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, apierror.Invalid, apiErr.Kind())

	// Existing definition must remain intact
	value, err := reg.Get(ctx, "test")
	require.NoError(t, err)
	assert.Equal(t, "original", value)
}

func TestRegistry_UpdateVariable_StorageNotFound(t *testing.T) {
	reg, ctx := setupTestRegistry()

	storageID := registry.ParseID("app:storage")
	reg.RegisterStorage(storageID, newMockStorage(map[string]string{"test": "original"}))
	varID := registry.ParseID("app:var")
	require.NoError(t, reg.RegisterVariable(env.Variable{
		ID:        varID,
		Name:      "test",
		StorageID: storageID,
	}))

	// Attempt to update referencing non-existent storage
	err := reg.RegisterVariable(env.Variable{
		ID:        varID,
		Name:      "test",
		StorageID: registry.ParseID("app:nonexistent"),
	})
	require.Error(t, err)
	require.ErrorIs(t, err, NewReferencedStorageNotFoundError("app:nonexistent"))
	var apiErr apierror.Error
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, apierror.NotFound, apiErr.Kind())

	// Existing definition must remain intact
	value, err := reg.Get(ctx, "test")
	require.NoError(t, err)
	assert.Equal(t, "original", value)
}

func TestRegistry_UpdateVariable_NameConflict(t *testing.T) {
	reg, ctx := setupTestRegistry()

	storage := newMockStorage(map[string]string{
		"shared_name": "value1",
		"other_name":  "value2",
	})
	storageID := registry.ParseID("app:storage")
	reg.RegisterStorage(storageID, storage)

	require.NoError(t, reg.RegisterVariable(env.Variable{
		ID:        registry.ParseID("app:var1"),
		Name:      "shared_name",
		StorageID: storageID,
	}))

	require.NoError(t, reg.RegisterVariable(env.Variable{
		ID:        registry.ParseID("app:var2"),
		Name:      "other_name",
		StorageID: storageID,
	}))

	require.NoError(t, reg.RegisterVariable(env.Variable{
		ID:        registry.ParseID("app:var2"),
		Name:      "shared_name",
		StorageID: storageID,
	}))

	_, err := reg.Get(ctx, "other_name")
	assert.ErrorIs(t, err, env.ErrVariableNotFound)

	shortcut, ok := reg.variablesByName.Load("shared_name")
	require.True(t, ok)
	assert.Equal(t, registry.ParseID("app:var1"), shortcut)

	value, err := reg.Get(ctx, "app:var2")
	require.NoError(t, err)
	assert.Equal(t, "value1", value)
}

func TestRegistry_RegisterVariableDirect(t *testing.T) {
	reg, ctx := setupTestRegistry()

	storage := newMockStorage(map[string]string{"test_var": "test_value"})
	storageID := registry.ParseID("app:storage")
	reg.RegisterStorage(storageID, storage)

	variable := env.Variable{
		ID:        registry.ParseID("app:my_var"),
		Name:      "test_var",
		StorageID: storageID,
	}
	require.NoError(t, reg.RegisterVariable(variable))

	value, found, err := reg.Lookup(ctx, "test_var")
	require.NoError(t, err)
	assert.True(t, found)
	assert.Equal(t, "test_value", value)

	value, err = reg.Get(ctx, "app:my_var")
	require.NoError(t, err)
	assert.Equal(t, "test_value", value)
}

func TestRegistry_RegisterVariableDirect_InvalidVariable(t *testing.T) {
	reg, _ := setupTestRegistry()

	storageID := registry.ParseID("app:storage")
	reg.RegisterStorage(storageID, newMockStorage(nil))

	err := reg.RegisterVariable(env.Variable{
		ID:        registry.ParseID("app:bad"),
		Name:      "invalid-name",
		StorageID: storageID,
	})
	require.Error(t, err)
	require.ErrorIs(t, err, NewInvalidVariableError(errors.New("")))
	var apiErr apierror.Error
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, apierror.Invalid, apiErr.Kind())
	assert.Contains(t, err.Error(), "invalid variable")

	_, exists := reg.variablesByID.Load(registry.ParseID("app:bad"))
	assert.False(t, exists)
}

func TestRegistry_RegisterVariableDirect_StorageNotFound(t *testing.T) {
	reg, _ := setupTestRegistry()

	err := reg.RegisterVariable(env.Variable{
		ID:        registry.ParseID("app:my_var"),
		Name:      "test_var",
		StorageID: registry.ParseID("app:nonexistent"),
	})
	require.Error(t, err)
	require.ErrorIs(t, err, NewReferencedStorageNotFoundError("app:nonexistent"))
	var apiErr apierror.Error
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, apierror.NotFound, apiErr.Kind())
	assert.Contains(t, err.Error(), "referenced storage not found")
}

func TestRegistry_RegisterVariableDirect_NameConflictKeepsOwner(t *testing.T) {
	reg, ctx := setupTestRegistry()

	storage := newMockStorage(map[string]string{"shared_name": "owner_value"})
	storageID := registry.ParseID("app:storage")
	reg.RegisterStorage(storageID, storage)

	owner := env.Variable{
		ID:        registry.ParseID("app:owner"),
		Name:      "shared_name",
		StorageID: storageID,
	}
	require.NoError(t, reg.RegisterVariable(owner))

	// A different ID claiming the same name registers by ID but must not steal
	// the name shortcut from the owner.
	intruder := env.Variable{
		ID:        registry.ParseID("app:intruder"),
		Name:      "shared_name",
		StorageID: storageID,
	}
	require.NoError(t, reg.RegisterVariable(intruder))

	shortcut, ok := reg.variablesByName.Load("shared_name")
	require.True(t, ok)
	assert.Equal(t, owner.ID, shortcut)

	value, err := reg.Get(ctx, "shared_name")
	require.NoError(t, err)
	assert.Equal(t, "owner_value", value)

	_, exists := reg.variablesByID.Load(intruder.ID)
	assert.True(t, exists)
}

func TestRegistry_DuplicateVariableNameDiagnostic(t *testing.T) {
	const baseName = "SHARED_KEY"
	ownerID := registry.NewID("owner", "key")
	otherID := registry.NewID("other", "key")
	storageID := registry.NewID("app", "storage")

	for _, tc := range []struct {
		name          string
		otherNames    []string
		wantDuplicate bool
	}{
		{name: "SingleDeclaration"},
		{name: "RegisterDuplicate", otherNames: []string{baseName}, wantDuplicate: true},
		{name: "RenameIntoOwnedName", otherNames: []string{"ORIGINAL_KEY", baseName}, wantDuplicate: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			core, logs := observer.New(zap.WarnLevel)
			reg := NewRegistry(zap.New(core))
			reg.RegisterStorage(storageID, newMockStorage(nil))
			require.NoError(t, reg.RegisterVariable(env.Variable{ID: ownerID, Name: baseName, StorageID: storageID}))

			for _, name := range tc.otherNames {
				variable := env.Variable{ID: otherID, Name: name, StorageID: storageID}
				require.NoError(t, reg.RegisterVariable(variable))
				// Updating the same variable without changing its name repeats the existing claim.
				variable.DefaultValue = "updated"
				require.NoError(t, reg.RegisterVariable(variable))
			}

			entries := logs.All()
			if !tc.wantDuplicate {
				require.Empty(t, entries)
				return
			}

			require.NotEmpty(t, entries)
			assert.Len(t, entries, 1, "a same-name update must not report the same claim again")
			entry := entries[0]
			require.Equal(t, zap.ErrorLevel.String(), entry.Level.String())
			assert.Contains(t, entry.Message, "duplicate env variable names are invalid")
			assert.Contains(t, entry.Message, "Removing the owner will break plain-name lookups for the other declaration")
			assert.Contains(t, entry.Message, "will be rejected once strict registration exists")
			fields := entry.ContextMap()
			assert.Equal(t, baseName, fields["base_name"])
			assert.Equal(t, ownerID.String(), fields["owner_id"])
			assert.Equal(t, otherID.String(), fields["offending_id"])
		})
	}
}

func TestRegistry_RegisterVariableDirect_UpdateRenameCleansOldName(t *testing.T) {
	reg, ctx := setupTestRegistry()

	storage := newMockStorage(map[string]string{
		"old_name": "value1",
		"new_name": "value2",
	})
	storageID := registry.ParseID("app:storage")
	reg.RegisterStorage(storageID, storage)

	varID := registry.ParseID("app:myvar")
	require.NoError(t, reg.RegisterVariable(env.Variable{
		ID:        varID,
		Name:      "old_name",
		StorageID: storageID,
	}))

	require.NoError(t, reg.RegisterVariable(env.Variable{
		ID:        varID,
		Name:      "new_name",
		StorageID: storageID,
	}))

	_, err := reg.Get(ctx, "old_name")
	assert.ErrorIs(t, err, env.ErrVariableNotFound)

	value, err := reg.Get(ctx, "new_name")
	require.NoError(t, err)
	assert.Equal(t, "value2", value)
}

func TestRegistry_UnregisterVariableDirect(t *testing.T) {
	reg, ctx := setupTestRegistry()

	storage := newMockStorage(map[string]string{"test_var": "test_value"})
	storageID := registry.ParseID("app:storage")
	reg.RegisterStorage(storageID, storage)

	varID := registry.ParseID("app:my_var")
	require.NoError(t, reg.RegisterVariable(env.Variable{
		ID:        varID,
		Name:      "test_var",
		StorageID: storageID,
	}))

	reg.UnregisterVariable(varID)

	_, exists := reg.variablesByID.Load(varID)
	assert.False(t, exists)
	_, exists = reg.variablesByName.Load("test_var")
	assert.False(t, exists)
	_, err := reg.Get(ctx, "test_var")
	assert.ErrorIs(t, err, env.ErrVariableNotFound)
}

func TestRegistry_GetStorage_InvalidType(t *testing.T) {
	reg, ctx := setupTestRegistry()

	storageID := registry.ParseID("app:invalid")
	reg.storages.Store(storageID, "not a storage")

	_, err := reg.GetStorage(ctx, storageID)
	require.Error(t, err)
	require.ErrorIs(t, err, NewInvalidStorageTypeError("app:invalid"))
	var apiErr apierror.Error
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, apierror.Internal, apiErr.Kind())
}

func TestRegistry_FindVariable_ByFullID(t *testing.T) {
	reg, ctx := setupTestRegistry()

	storage := newMockStorage(map[string]string{"myvar": "value"})
	storageID := registry.ParseID("testns:storage")
	reg.RegisterStorage(storageID, storage)

	variable := env.Variable{
		ID:        registry.ParseID("testns:myvar"),
		Name:      "myvar",
		StorageID: storageID,
	}
	require.NoError(t, reg.RegisterVariable(variable))

	value, err := reg.Get(ctx, "testns:myvar")
	require.NoError(t, err)
	assert.Equal(t, "value", value)
}

func TestRegistry_CrossNamespaceSameName_CoexistByID(t *testing.T) {
	reg, ctx := setupTestRegistry()

	storageA := newMockStorage(map[string]string{"DB_USER": "alice"})
	storageB := newMockStorage(map[string]string{"DB_USER": "bob"})
	reg.RegisterStorage(registry.ParseID("a:storage"), storageA)
	reg.RegisterStorage(registry.ParseID("b:storage"), storageB)

	require.NoError(t, reg.RegisterVariable(env.Variable{
		ID:        registry.ParseID("a:db_user"),
		Name:      "DB_USER",
		StorageID: registry.ParseID("a:storage"),
	}))

	require.NoError(t, reg.RegisterVariable(env.Variable{
		ID:        registry.ParseID("b:db_user"),
		Name:      "DB_USER",
		StorageID: registry.ParseID("b:storage"),
	}))

	valueA, err := reg.Get(ctx, "a:db_user")
	require.NoError(t, err)
	assert.Equal(t, "alice", valueA)

	valueB, err := reg.Get(ctx, "b:db_user")
	require.NoError(t, err)
	assert.Equal(t, "bob", valueB)

	shortcut, ok := reg.variablesByName.Load("DB_USER")
	require.True(t, ok)
	assert.Equal(t, registry.ParseID("a:db_user"), shortcut)
}

func TestRegistry_DeleteNonOwner_KeepsOwnerShortcut(t *testing.T) {
	reg, ctx := setupTestRegistry()

	storageA := newMockStorage(map[string]string{"DB_USER": "alice"})
	storageB := newMockStorage(map[string]string{"DB_USER": "bob"})
	reg.RegisterStorage(registry.ParseID("a:storage"), storageA)
	reg.RegisterStorage(registry.ParseID("b:storage"), storageB)

	require.NoError(t, reg.RegisterVariable(env.Variable{
		ID:        registry.ParseID("a:db_user"),
		Name:      "DB_USER",
		StorageID: registry.ParseID("a:storage"),
	}))

	require.NoError(t, reg.RegisterVariable(env.Variable{
		ID:        registry.ParseID("b:db_user"),
		Name:      "DB_USER",
		StorageID: registry.ParseID("b:storage"),
	}))

	reg.UnregisterVariable(registry.ParseID("b:db_user"))

	shortcut, ok := reg.variablesByName.Load("DB_USER")
	require.True(t, ok)
	assert.Equal(t, registry.ParseID("a:db_user"), shortcut)

	valueA, err := reg.Get(ctx, "a:db_user")
	require.NoError(t, err)
	assert.Equal(t, "alice", valueA)

	_, err = reg.Get(ctx, "b:db_user")
	assert.ErrorIs(t, err, env.ErrVariableNotFound)
}

func TestRegistry_NsFromCtx_NilContext(t *testing.T) {
	reg, _ := setupTestRegistry()

	// Deliberately testing nil context handling.
	_, err := reg.findVariable(nil, "test")
	assert.ErrorIs(t, err, env.ErrVariableNotFound)
}

func TestRegistry_All_WithStorageError(t *testing.T) {
	reg, ctx := setupTestRegistry()

	storage := newMockStorage(map[string]string{"key": "value"})
	storageID := registry.ParseID("app:storage")
	reg.RegisterStorage(storageID, storage)

	// Store invalid type that will fail type assertion
	reg.storages.Store(registry.ParseID("app:invalid"), "not a storage")

	result, err := reg.All(ctx)
	require.NoError(t, err)
	assert.Contains(t, result, "key")
}

// The registry does not subscribe to the event bus; definitions change only
// through direct registration calls. Publishing env events on the bus must not
// alter or remove definitions set directly.
