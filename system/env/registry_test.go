// SPDX-License-Identifier: MPL-2.0

package env

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	ctxapi "github.com/wippyai/runtime/api/context"
	"github.com/wippyai/runtime/api/env"
	"github.com/wippyai/runtime/api/event"
	"github.com/wippyai/runtime/api/registry"
	relayapi "github.com/wippyai/runtime/api/relay"
	"github.com/wippyai/runtime/system/eventbus"
	"github.com/wippyai/runtime/system/relay"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

// mockStorage implements env.Storage for testing with thread safety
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

	result := make(map[string]string)
	for k, v := range m.data {
		result[k] = v
	}
	return result, nil
}

func setupTestRegistry() (*Registry, event.Bus, context.Context) {
	logger := zap.NewNop()
	bus := eventbus.NewBus()
	reg := NewRegistry(bus, logger)
	ctx := ctxapi.NewRootContext()
	ctx = relayapi.WithNode(ctx, relay.NewNode("test"))
	return reg, bus, ctx
}

// safeStop safely stops the registry and logs any errors
func safeStop(t *testing.T, reg *Registry) {
	if err := reg.Stop(); err != nil {
		t.Logf("failed to stop registry: %v", err)
	}
}

func TestRegistry_Get_VariableWithName(t *testing.T) {
	reg, _, ctx := setupTestRegistry()
	require.NoError(t, reg.Start(ctx))
	defer func() {
		if err := reg.Stop(); err != nil {
			t.Logf("failed to stop registry: %v", err)
		}
	}()

	// Setup storage
	storage := newMockStorage(map[string]string{
		"test_var": "test_value",
	})
	storageID := registry.ParseID("app:storage")
	reg.storages.Store(storageID, storage)

	// Register variable with Name
	variable := env.Variable{
		ID:        registry.ParseID("app:my_var"),
		Name:      "test_var", // getEnvName() will return this
		StorageID: storageID,
	}
	reg.variablesByID.Store(variable.ID, variable)
	reg.variablesByName.Store("test_var", variable.ID) // Stored under Name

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
	reg, _, ctx := setupTestRegistry()
	require.NoError(t, reg.Start(ctx))
	defer func() {
		if err := reg.Stop(); err != nil {
			t.Logf("failed to stop registry: %v", err)
		}
	}()

	// Setup storage
	storage := newMockStorage(map[string]string{
		"app:my_var": "id_value", // Storage key is full ID string
	})
	storageID := registry.ParseID("app:storage")
	reg.storages.Store(storageID, storage)

	// Register variable without Name
	variable := env.Variable{
		ID:        registry.ParseID("app:my_var"),
		Name:      "", // Empty name - getEnvName() will return ID.String()
		StorageID: storageID,
	}
	reg.variablesByID.Store(variable.ID, variable)
	reg.variablesByName.Store("app:my_var", variable.ID) // Stored under full ID string

	// Can access by full ID string
	value, err := reg.Get(ctx, "app:my_var")
	require.NoError(t, err)
	assert.Equal(t, "id_value", value)

	// Cannot access by short name (not registered)
	_, err = reg.Get(ctx, "my_var")
	require.Error(t, err)
	assert.Equal(t, env.ErrVariableNotFound, err)
}

func TestRegistry_Set_VariableWithName(t *testing.T) {
	reg, _, ctx := setupTestRegistry()
	require.NoError(t, reg.Start(ctx))
	defer func() {
		if err := reg.Stop(); err != nil {
			t.Logf("failed to stop registry: %v", err)
		}
	}()

	// Setup storage
	storage := newMockStorage(map[string]string{
		"test_var": "initial_value",
	})
	storageID := registry.ParseID("app:storage")
	reg.storages.Store(storageID, storage)

	// Register variable with Name
	variable := env.Variable{
		ID:        registry.ParseID("app:my_var"),
		Name:      "test_var",
		StorageID: storageID,
		ReadOnly:  false,
	}
	reg.variablesByID.Store(variable.ID, variable)
	reg.variablesByName.Store("test_var", variable.ID)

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
	reg, _, ctx := setupTestRegistry()
	require.NoError(t, reg.Start(ctx))
	defer safeStop(t, reg)

	// Setup storage
	storage := newMockStorage(map[string]string{
		"app:my_var": "initial_value",
	})
	storageID := registry.ParseID("app:storage")
	reg.storages.Store(storageID, storage)

	// Register variable without Name
	variable := env.Variable{
		Name:      "",
		StorageID: storageID,
		ReadOnly:  false,
	}
	reg.variablesByID.Store(variable.ID, variable)
	reg.variablesByName.Store("app:my_var", variable.ID)

	// Can set by full ID string
	err := reg.Set(ctx, "app:my_var", "new_value")
	require.NoError(t, err)

	// Verify change
	value, err := reg.Get(ctx, "app:my_var")
	require.NoError(t, err)
	assert.Equal(t, "new_value", value)
}

func TestRegistry_ReadOnlyVariable(t *testing.T) {
	reg, _, ctx := setupTestRegistry()
	require.NoError(t, reg.Start(ctx))
	defer safeStop(t, reg)

	// Setup storage
	storage := newMockStorage(map[string]string{
		"readonly_var": "readonly_value",
	})
	storageID := registry.ParseID("app:storage")
	reg.storages.Store(storageID, storage)

	// Register read-only variable
	variable := env.Variable{
		Name:      "readonly_var",
		StorageID: storageID,
		ReadOnly:  true,
	}
	reg.variablesByID.Store(variable.ID, variable)
	reg.variablesByName.Store("readonly_var", variable.ID)

	// Can read
	value, err := reg.Get(ctx, "readonly_var")
	require.NoError(t, err)
	assert.Equal(t, "readonly_value", value)

	// Cannot write
	err = reg.Set(ctx, "readonly_var", "new_value")
	require.Error(t, err)
	assert.Equal(t, env.ErrVariableReadOnly, err)
}

func TestRegistry_DefaultValue(t *testing.T) {
	reg, _, ctx := setupTestRegistry()
	require.NoError(t, reg.Start(ctx))
	defer safeStop(t, reg)

	// Setup storage without the variable
	storage := newMockStorage(map[string]string{})
	storageID := registry.ParseID("app:storage")
	reg.storages.Store(storageID, storage)

	// Register variable with default value
	variable := env.Variable{
		Name:         "default_var",
		StorageID:    storageID,
		DefaultValue: "default_value",
	}
	reg.variablesByID.Store(variable.ID, variable)
	reg.variablesByName.Store("default_var", variable.ID)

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
	reg, _, ctx := setupTestRegistry()
	require.NoError(t, reg.Start(ctx))
	defer safeStop(t, reg)

	storage := newMockStorage(map[string]string{
		"existing_var": "existing_value",
		"empty_var":    "",
	})
	storageID := registry.ParseID("app:storage")
	reg.storages.Store(storageID, storage)

	// Register variables with unique IDs
	existingVar := env.Variable{
		ID:        registry.ParseID("app:existing_var"),
		Name:      "existing_var",
		StorageID: storageID,
	}
	reg.variablesByID.Store(existingVar.ID, existingVar)
	reg.variablesByName.Store("existing_var", existingVar.ID)

	emptyVar := env.Variable{
		ID:           registry.ParseID("app:empty_var"),
		Name:         "empty_var",
		StorageID:    storageID,
		DefaultValue: "should_not_use",
	}
	reg.variablesByID.Store(emptyVar.ID, emptyVar)
	reg.variablesByName.Store("empty_var", emptyVar.ID)

	missingVar := env.Variable{
		ID:           registry.ParseID("app:missing_var"),
		Name:         "missing_var",
		StorageID:    storageID,
		DefaultValue: "default_for_missing",
	}
	reg.variablesByID.Store(missingVar.ID, missingVar)
	reg.variablesByName.Store("missing_var", missingVar.ID)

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
		// Get should return default when not found
		value, err := reg.Get(ctx, "missing_var")
		require.NoError(t, err)
		assert.Equal(t, "default_for_missing", value)
	})

	t.Run("variable not registered", func(t *testing.T) {
		_, found, err := reg.Lookup(ctx, "unregistered")
		require.Error(t, err)
		assert.Equal(t, env.ErrVariableNotFound, err)
		assert.False(t, found)
	})
}

func TestRegistry_ErrorCases(t *testing.T) {
	reg, _, ctx := setupTestRegistry()
	require.NoError(t, reg.Start(ctx))
	defer safeStop(t, reg)

	t.Run("VariableNotFound", func(t *testing.T) {
		_, err := reg.Get(ctx, "nonexistent")
		require.Error(t, err)
		assert.Equal(t, env.ErrVariableNotFound, err)

		err = reg.Set(ctx, "nonexistent", "value")
		require.Error(t, err)
		assert.Equal(t, env.ErrVariableNotFound, err)
	})

	t.Run("StorageNotFound", func(t *testing.T) {
		// Register variable pointing to nonexistent storage
		variable := env.Variable{
			Name:      "test_var",
			StorageID: registry.ParseID("app:nonexistent"),
		}
		reg.variablesByID.Store(variable.ID, variable)
		reg.variablesByName.Store("test_var", variable.ID)

		_, err := reg.Get(ctx, "test_var")
		require.Error(t, err)
		assert.Equal(t, env.ErrStorageNotFound, err)

		err = reg.Set(ctx, "test_var", "value")
		require.Error(t, err)
		assert.Equal(t, env.ErrStorageNotFound, err)
	})
}

func TestRegistry_All(t *testing.T) {
	reg, _, ctx := setupTestRegistry()
	require.NoError(t, reg.Start(ctx))
	defer safeStop(t, reg)

	// Setup multiple storages
	storage1 := newMockStorage(map[string]string{
		"var1": "value1",
		"var2": "value2",
	})
	storage2 := newMockStorage(map[string]string{
		"var3": "value3",
	})

	reg.storages.Store(registry.ParseID("app:storage1"), storage1)
	reg.storages.Store(registry.ParseID("app:storage2"), storage2)

	// All() returns all variables from all storages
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

func TestRegistry_EventHandling_StorageRegister(t *testing.T) {
	reg, bus, ctx := setupTestRegistry()
	require.NoError(t, reg.Start(ctx))
	defer safeStop(t, reg)

	// Setup event listener for responses
	var responses []event.Event
	var mu sync.Mutex
	var wg sync.WaitGroup

	sub, err := eventbus.NewSubscriber(ctx, bus, env.System, "(accept|reject)", func(evt event.Event) {
		if evt.Kind == env.EnvAccept || evt.Kind == env.EnvReject {
			mu.Lock()
			responses = append(responses, evt)
			mu.Unlock()
			wg.Done()
		}
	})
	require.NoError(t, err)
	defer bus.Unsubscribe(ctx, sub.ID())

	t.Run("ValidStorage", func(t *testing.T) {
		responses = nil
		wg.Add(1)

		storage := newMockStorage(nil)
		evt := event.Event{
			System: env.System,
			Kind:   env.StorageRegister,
			Path:   "app:test-storage",
			Data:   storage,
		}

		bus.Send(ctx, evt)

		// Wait for response
		done := make(chan struct{})
		go func() {
			wg.Wait()
			close(done)
		}()

		select {
		case <-done:
		case <-time.After(time.Second):
			t.Fatal("timeout waiting for response")
		}

		// Verify storage was registered
		stored, exists := reg.storages.Load(registry.ParseID("app:test-storage"))
		assert.True(t, exists)
		assert.Equal(t, storage, stored)

		// Verify accept event was sent
		mu.Lock()
		require.Len(t, responses, 1)
		assert.Equal(t, env.EnvAccept, responses[0].Kind)
		assert.Equal(t, evt.Path, responses[0].Path)
		mu.Unlock()
	})

	t.Run("InvalidStorage", func(t *testing.T) {
		responses = nil
		wg.Add(1)

		evt := event.Event{
			System: env.System,
			Kind:   env.StorageRegister,
			Path:   "app:invalid-storage",
			Data:   "invalid-storage", // Wrong type
		}

		bus.Send(ctx, evt)

		// Wait for response
		done := make(chan struct{})
		go func() {
			wg.Wait()
			close(done)
		}()

		select {
		case <-done:
		case <-time.After(time.Second):
			t.Fatal("timeout waiting for response")
		}

		// Verify storage was not registered
		_, exists := reg.storages.Load(registry.ParseID("app:invalid-storage"))
		assert.False(t, exists)

		// Verify reject event was sent
		mu.Lock()
		require.Len(t, responses, 1)
		assert.Equal(t, env.EnvReject, responses[0].Kind)
		assert.Equal(t, evt.Path, responses[0].Path)
		assert.Contains(t, responses[0].Data.(string), "invalid storage data type")
		mu.Unlock()
	})
}

func TestRegistry_EventHandling_VariableRegister(t *testing.T) {
	reg, bus, ctx := setupTestRegistry()
	require.NoError(t, reg.Start(ctx))
	defer safeStop(t, reg)

	// Setup event listener for responses
	var responses []event.Event
	var mu sync.Mutex
	var wg sync.WaitGroup

	sub, err := eventbus.NewSubscriber(ctx, bus, env.System, "(accept|reject)", func(evt event.Event) {
		if evt.Kind == env.EnvAccept || evt.Kind == env.EnvReject {
			mu.Lock()
			responses = append(responses, evt)
			mu.Unlock()
			wg.Done()
		}
	})
	require.NoError(t, err)
	defer bus.Unsubscribe(ctx, sub.ID())

	// First register storage
	storage := newMockStorage(nil)
	reg.storages.Store(registry.ParseID("app:storage"), storage)

	t.Run("ValidVariable", func(t *testing.T) {
		responses = nil
		wg.Add(1)

		variable := env.Variable{
			Name:      "test_var",
			StorageID: registry.ParseID("app:storage"),
		}
		evt := event.Event{
			System: env.System,
			Kind:   env.VariableRegister,
			Path:   "app:test_var",
			Data:   variable,
		}

		bus.Send(ctx, evt)

		// Wait for response
		done := make(chan struct{})
		go func() {
			wg.Wait()
			close(done)
		}()

		select {
		case <-done:
		case <-time.After(time.Second):
			t.Fatal("timeout waiting for response")
		}

		// Verify variable was registered by ID
		stored, exists := reg.variablesByID.Load(variable.ID)
		assert.True(t, exists)
		assert.Equal(t, variable, stored)

		// Verify variable was registered by name
		_, exists = reg.variablesByName.Load("test_var")
		assert.True(t, exists)

		// Verify accept event was sent
		mu.Lock()
		require.Len(t, responses, 1)
		assert.Equal(t, env.EnvAccept, responses[0].Kind)
		mu.Unlock()
	})

	t.Run("InvalidVariable", func(t *testing.T) {
		responses = nil
		wg.Add(1)

		variable := env.Variable{
			ID:        registry.ParseID("app:invalid"),
			Name:      "invalid-name", // Invalid name with dash
			StorageID: registry.ParseID("app:storage"),
		}
		evt := event.Event{
			System: env.System,
			Kind:   env.VariableRegister,
			Path:   "app:invalid",
			Data:   variable,
		}

		bus.Send(ctx, evt)

		// Wait for response
		done := make(chan struct{})
		go func() {
			wg.Wait()
			close(done)
		}()

		select {
		case <-done:
		case <-time.After(time.Second):
			t.Fatal("timeout waiting for response")
		}

		// Verify variable was not registered
		_, exists := reg.variablesByID.Load(variable.ID)
		assert.False(t, exists)

		// Verify reject event was sent
		mu.Lock()
		require.Len(t, responses, 1)
		assert.Equal(t, env.EnvReject, responses[0].Kind)
		assert.Contains(t, responses[0].Data.(string), "invalid variable")
		mu.Unlock()
	})

	t.Run("StorageNotFound", func(t *testing.T) {
		responses = nil
		wg.Add(1)

		variable := env.Variable{
			ID:        registry.ParseID("app:test_var2"),
			Name:      "test_var2",
			StorageID: registry.ParseID("app:nonexistent"), // Storage doesn't exist
		}
		evt := event.Event{
			System: env.System,
			Kind:   env.VariableRegister,
			Path:   "app:test_var2",
			Data:   variable,
		}

		bus.Send(ctx, evt)

		// Wait for response
		done := make(chan struct{})
		go func() {
			wg.Wait()
			close(done)
		}()

		select {
		case <-done:
		case <-time.After(time.Second):
			t.Fatal("timeout waiting for response")
		}

		// Verify variable was not registered
		_, exists := reg.variablesByID.Load(variable.ID)
		assert.False(t, exists)

		// Verify reject event was sent
		mu.Lock()
		require.Len(t, responses, 1)
		assert.Equal(t, env.EnvReject, responses[0].Kind)
		assert.Contains(t, responses[0].Data.(string), "referenced storage not found")
		mu.Unlock()
	})

	t.Run("DuplicateVariableName", func(t *testing.T) {
		responses = nil
		wg.Add(1)

		variable1 := env.Variable{
			ID:        registry.ParseID("app:var1"),
			Name:      "same_name",
			StorageID: registry.ParseID("app:storage"),
		}
		reg.variablesByID.Store(variable1.ID, variable1)
		reg.variablesByName.Store("same_name", variable1.ID)

		variable2 := env.Variable{
			ID:        registry.ParseID("app:var2"),
			Name:      "same_name",
			StorageID: registry.ParseID("app:storage"),
		}
		evt := event.Event{
			System: env.System,
			Kind:   env.VariableRegister,
			Path:   "app:var2",
			Data:   variable2,
		}

		bus.Send(ctx, evt)

		done := make(chan struct{})
		go func() {
			wg.Wait()
			close(done)
		}()

		select {
		case <-done:
		case <-time.After(time.Second):
			t.Fatal("timeout waiting for response")
		}

		stored, exists := reg.variablesByID.Load(variable2.ID)
		assert.True(t, exists)
		assert.Equal(t, variable2, stored)

		shortcut, ok := reg.variablesByName.Load("same_name")
		require.True(t, ok)
		assert.Equal(t, variable1.ID, shortcut)

		mu.Lock()
		require.Len(t, responses, 1)
		assert.Equal(t, env.EnvAccept, responses[0].Kind)
		mu.Unlock()
	})
}

func TestRegistry_EventHandling_VariableUpdate(t *testing.T) {
	reg, bus, ctx := setupTestRegistry()
	require.NoError(t, reg.Start(ctx))
	defer safeStop(t, reg)

	// Setup event listener for responses
	var responses []event.Event
	var mu sync.Mutex
	var wg sync.WaitGroup

	sub, err := eventbus.NewSubscriber(ctx, bus, env.System, "(accept|reject)", func(evt event.Event) {
		if evt.Kind == env.EnvAccept || evt.Kind == env.EnvReject {
			mu.Lock()
			responses = append(responses, evt)
			mu.Unlock()
			wg.Done()
		}
	})
	require.NoError(t, err)
	defer bus.Unsubscribe(ctx, sub.ID())

	// Register storages
	storage1 := newMockStorage(nil)
	storage2 := newMockStorage(nil)
	reg.storages.Store(registry.ParseID("app:storage1"), storage1)
	reg.storages.Store(registry.ParseID("app:storage2"), storage2)

	// Register initial variable
	variable := env.Variable{
		Name:      "test_var",
		StorageID: registry.ParseID("app:storage1"),
	}
	reg.variablesByID.Store(variable.ID, variable)
	reg.variablesByName.Store("test_var", variable.ID)

	t.Run("ValidUpdate", func(t *testing.T) {
		responses = nil
		wg.Add(1)

		// Update variable to use different storage
		updatedVariable := env.Variable{
			Name:      "test_var",
			StorageID: registry.ParseID("app:storage2"), // Different storage
		}
		evt := event.Event{
			System: env.System,
			Kind:   env.VariableUpdate,
			Path:   "app:test_var",
			Data:   updatedVariable,
		}

		bus.Send(ctx, evt)

		// Wait for response
		done := make(chan struct{})
		go func() {
			wg.Wait()
			close(done)
		}()

		select {
		case <-done:
		case <-time.After(time.Second):
			t.Fatal("timeout waiting for response")
		}

		// Verify variable was updated
		stored, exists := reg.variablesByID.Load(variable.ID)
		require.True(t, exists)
		assert.Equal(t, updatedVariable, stored)

		// Verify accept event was sent
		mu.Lock()
		require.Len(t, responses, 1)
		assert.Equal(t, env.EnvAccept, responses[0].Kind)
		mu.Unlock()
	})
}

func TestRegistry_EventHandling_VariableDelete(t *testing.T) {
	reg, bus, ctx := setupTestRegistry()
	require.NoError(t, reg.Start(ctx))
	defer safeStop(t, reg)

	// Setup event listener for responses
	var responses []event.Event
	var mu sync.Mutex
	var wg sync.WaitGroup

	sub, err := eventbus.NewSubscriber(ctx, bus, env.System, "(accept|reject)", func(evt event.Event) {
		if evt.Kind == env.EnvAccept || evt.Kind == env.EnvReject {
			mu.Lock()
			responses = append(responses, evt)
			mu.Unlock()
			wg.Done()
		}
	})
	require.NoError(t, err)
	defer bus.Unsubscribe(ctx, sub.ID())

	// Register variable
	variable := env.Variable{
		ID:        registry.ParseID("app:test_var"),
		Name:      "test_var",
		StorageID: registry.ParseID("app:storage"),
	}
	reg.variablesByID.Store(variable.ID, variable)
	reg.variablesByName.Store("test_var", variable.ID)

	responses = nil
	wg.Add(1)

	evt := event.Event{
		System: env.System,
		Kind:   env.VariableDelete,
		Path:   "app:test_var",
	}

	bus.Send(ctx, evt)

	// Wait for response
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("timeout waiting for response")
	}

	// Verify variable was deleted
	_, exists := reg.variablesByID.Load(variable.ID)
	assert.False(t, exists)

	_, exists = reg.variablesByName.Load("test_var")
	assert.False(t, exists)

	// Verify accept event was sent
	mu.Lock()
	require.Len(t, responses, 1)
	assert.Equal(t, env.EnvAccept, responses[0].Kind)
	mu.Unlock()
}

func TestRegistry_EventHandling_StorageDelete(t *testing.T) {
	reg, bus, ctx := setupTestRegistry()
	require.NoError(t, reg.Start(ctx))
	defer safeStop(t, reg)

	// Setup event listener for responses
	var responses []event.Event
	var mu sync.Mutex
	var wg sync.WaitGroup

	sub, err := eventbus.NewSubscriber(ctx, bus, env.System, "(accept|reject)", func(evt event.Event) {
		if evt.Kind == env.EnvAccept || evt.Kind == env.EnvReject {
			mu.Lock()
			responses = append(responses, evt)
			mu.Unlock()
			wg.Done()
		}
	})
	require.NoError(t, err)
	defer bus.Unsubscribe(ctx, sub.ID())

	// Register storage
	storage := newMockStorage(nil)
	storageID := registry.ParseID("app:test-storage")
	reg.storages.Store(storageID, storage)

	responses = nil
	wg.Add(1)

	evt := event.Event{
		System: env.System,
		Kind:   env.StorageDelete,
		Path:   "app:test-storage",
	}

	bus.Send(ctx, evt)

	// Wait for response
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("timeout waiting for response")
	}

	// Verify storage was deleted
	_, exists := reg.storages.Load(storageID)
	assert.False(t, exists)

	// Verify accept event was sent
	mu.Lock()
	require.Len(t, responses, 1)
	assert.Equal(t, env.EnvAccept, responses[0].Kind)
	mu.Unlock()
}

func TestRegistry_GetBaseName(t *testing.T) {
	reg, _, _ := setupTestRegistry()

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
	reg, _, ctx := setupTestRegistry()
	require.NoError(t, reg.Start(ctx))
	defer safeStop(t, reg)

	// Setup storage with thread-safe implementation
	storage := newMockStorage(map[string]string{
		"concurrent_var": "initial_value",
	})
	storageID := registry.ParseID("app:storage")
	reg.storages.Store(storageID, storage)

	// Register variable
	variable := env.Variable{
		Name:      "concurrent_var",
		StorageID: storageID,
		ReadOnly:  false,
	}
	reg.variablesByID.Store(variable.ID, variable)
	reg.variablesByName.Store("concurrent_var", variable.ID)

	const numGoroutines = 10
	var wg sync.WaitGroup
	wg.Add(numGoroutines * 2) // Both read and write operations

	// Concurrent reads and writes
	for i := 0; i < numGoroutines; i++ {
		go func(_ int) {
			defer wg.Done()
			// Read operation
			_, err := reg.Get(ctx, "concurrent_var")
			assert.NoError(t, err)
		}(i)

		go func(idx int) {
			defer wg.Done()
			// Write operation
			err := reg.Set(ctx, "concurrent_var", fmt.Sprintf("value_%d", idx))
			assert.NoError(t, err)
		}(i)
	}

	wg.Wait()

	// Verify final state is consistent
	value, err := reg.Get(ctx, "concurrent_var")
	require.NoError(t, err)
	assert.NotEmpty(t, value)
}

func TestRegistry_Get_EmptyStringTreatedAsNotSet(t *testing.T) {
	reg, _, ctx := setupTestRegistry()
	require.NoError(t, reg.Start(ctx))
	defer safeStop(t, reg)

	// Setup storage with empty string value
	storage := newMockStorage(map[string]string{
		"empty_var": "",
	})
	storageID := registry.ParseID("app:storage")
	reg.storages.Store(storageID, storage)

	// Register variable with default value
	variable := env.Variable{
		ID:           registry.ParseID("app:empty_var"),
		Name:         "empty_var",
		StorageID:    storageID,
		DefaultValue: "default_value",
	}
	reg.variablesByID.Store(variable.ID, variable)
	reg.variablesByName.Store("empty_var", variable.ID)

	// Empty string should be treated as not set, so default value should be returned
	value, err := reg.Get(ctx, "empty_var")
	require.NoError(t, err)
	assert.Equal(t, "default_value", value, "empty string should be treated as not set, returning default value")

	// Lookup should also report not found
	value, found, err := reg.Lookup(ctx, "empty_var")
	require.NoError(t, err)
	assert.False(t, found, "empty string should be treated as not found")
	assert.Empty(t, value)
}

func TestRegistry_Get_EmptyStringNoDefault(t *testing.T) {
	reg, _, ctx := setupTestRegistry()
	require.NoError(t, reg.Start(ctx))
	defer safeStop(t, reg)

	// Setup storage with empty string value
	storage := newMockStorage(map[string]string{
		"empty_var": "",
	})
	storageID := registry.ParseID("app:storage")
	reg.storages.Store(storageID, storage)

	// Register variable without default value
	variable := env.Variable{
		ID:        registry.ParseID("app:empty_var"),
		Name:      "empty_var",
		StorageID: storageID,
	}
	reg.variablesByID.Store(variable.ID, variable)
	reg.variablesByName.Store("empty_var", variable.ID)

	// Empty string with no default should return ErrVariableNotFound
	_, err := reg.Get(ctx, "empty_var")
	assert.ErrorIs(t, err, env.ErrVariableNotFound, "empty string with no default should return not found error")
}

func TestRegistry_RegisterStorageDirect(t *testing.T) {
	reg, _, ctx := setupTestRegistry()
	require.NoError(t, reg.Start(ctx))
	defer safeStop(t, reg)

	storage := newMockStorage(map[string]string{"key": "value"})
	storageID := registry.ParseID("app:direct-storage")

	// Direct registration without events
	reg.RegisterStorage(storageID, storage)

	// Verify storage is accessible
	retrieved, err := reg.GetStorage(ctx, storageID)
	require.NoError(t, err)
	assert.Equal(t, storage, retrieved)
}

func TestRegistry_UpdateVariable_NameChange(t *testing.T) {
	reg, bus, ctx := setupTestRegistry()
	require.NoError(t, reg.Start(ctx))
	defer safeStop(t, reg)

	storage := newMockStorage(map[string]string{
		"old_name": "value1",
		"new_name": "value2",
	})
	storageID := registry.ParseID("app:storage")
	reg.storages.Store(storageID, storage)

	varID := registry.ParseID("app:myvar")

	// Register variable with old name
	bus.Send(ctx, event.Event{
		System: env.System,
		Kind:   env.VariableRegister,
		Path:   varID.String(),
		Data: env.Variable{
			ID:        varID,
			Name:      "old_name",
			StorageID: storageID,
		},
	})
	time.Sleep(10 * time.Millisecond)

	// Update variable with new name
	bus.Send(ctx, event.Event{
		System: env.System,
		Kind:   env.VariableUpdate,
		Path:   varID.String(),
		Data: env.Variable{
			ID:        varID,
			Name:      "new_name",
			StorageID: storageID,
		},
	})
	time.Sleep(10 * time.Millisecond)

	// Old name should not work
	_, err := reg.Get(ctx, "old_name")
	assert.ErrorIs(t, err, env.ErrVariableNotFound)

	// New name should work
	value, err := reg.Get(ctx, "new_name")
	require.NoError(t, err)
	assert.Equal(t, "value2", value)
}

func TestRegistry_UpdateVariable_InvalidPayload(t *testing.T) {
	reg, bus, ctx := setupTestRegistry()
	require.NoError(t, reg.Start(ctx))
	defer safeStop(t, reg)

	// Send update with invalid payload
	bus.Send(ctx, event.Event{
		System: env.System,
		Kind:   env.VariableUpdate,
		Path:   "app:var",
		Data:   "invalid",
	})
	time.Sleep(10 * time.Millisecond)
	// Should not panic, just log error
}

func TestRegistry_UpdateVariable_InvalidVariable(t *testing.T) {
	reg, bus, ctx := setupTestRegistry()
	require.NoError(t, reg.Start(ctx))
	defer safeStop(t, reg)

	// Send update with invalid variable (missing storage ID)
	bus.Send(ctx, event.Event{
		System: env.System,
		Kind:   env.VariableUpdate,
		Path:   "app:var",
		Data: env.Variable{
			ID:   registry.ParseID("app:var"),
			Name: "test",
		},
	})
	time.Sleep(10 * time.Millisecond)
	// Should not panic, just log error
}

func TestRegistry_UpdateVariable_StorageNotFound(t *testing.T) {
	reg, bus, ctx := setupTestRegistry()
	require.NoError(t, reg.Start(ctx))
	defer safeStop(t, reg)

	// Send update referencing non-existent storage
	bus.Send(ctx, event.Event{
		System: env.System,
		Kind:   env.VariableUpdate,
		Path:   "app:var",
		Data: env.Variable{
			ID:        registry.ParseID("app:var"),
			Name:      "test",
			StorageID: registry.ParseID("app:nonexistent"),
		},
	})
	time.Sleep(10 * time.Millisecond)
	// Should not panic, just log error
}

func TestRegistry_UpdateVariable_NameConflict(t *testing.T) {
	reg, bus, ctx := setupTestRegistry()
	require.NoError(t, reg.Start(ctx))
	defer safeStop(t, reg)

	storage := newMockStorage(map[string]string{
		"shared_name": "value1",
		"other_name":  "value2",
	})
	storageID := registry.ParseID("app:storage")
	reg.storages.Store(storageID, storage)

	// Register first variable
	bus.Send(ctx, event.Event{
		System: env.System,
		Kind:   env.VariableRegister,
		Path:   "app:var1",
		Data: env.Variable{
			ID:        registry.ParseID("app:var1"),
			Name:      "shared_name",
			StorageID: storageID,
		},
	})
	time.Sleep(10 * time.Millisecond)

	// Register second variable with different name
	bus.Send(ctx, event.Event{
		System: env.System,
		Kind:   env.VariableRegister,
		Path:   "app:var2",
		Data: env.Variable{
			ID:        registry.ParseID("app:var2"),
			Name:      "other_name",
			StorageID: storageID,
		},
	})
	time.Sleep(10 * time.Millisecond)

	bus.Send(ctx, event.Event{
		System: env.System,
		Kind:   env.VariableUpdate,
		Path:   "app:var2",
		Data: env.Variable{
			ID:        registry.ParseID("app:var2"),
			Name:      "shared_name",
			StorageID: storageID,
		},
	})
	time.Sleep(10 * time.Millisecond)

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
	reg, _, ctx := setupTestRegistry()
	require.NoError(t, reg.Start(ctx))
	defer safeStop(t, reg)

	storage := newMockStorage(map[string]string{"test_var": "test_value"})
	storageID := registry.ParseID("app:storage")
	reg.RegisterStorage(storageID, storage)

	variable := env.Variable{
		ID:        registry.ParseID("app:my_var"),
		Name:      "test_var",
		StorageID: storageID,
	}
	require.NoError(t, reg.RegisterVariable(variable))

	// Resolvable immediately without any bus round-trip.
	value, found, err := reg.Lookup(ctx, "test_var")
	require.NoError(t, err)
	assert.True(t, found)
	assert.Equal(t, "test_value", value)

	value, err = reg.Get(ctx, "app:my_var")
	require.NoError(t, err)
	assert.Equal(t, "test_value", value)
}

func TestRegistry_RegisterVariableDirect_InvalidVariable(t *testing.T) {
	reg, _, ctx := setupTestRegistry()
	require.NoError(t, reg.Start(ctx))
	defer safeStop(t, reg)

	storageID := registry.ParseID("app:storage")
	reg.RegisterStorage(storageID, newMockStorage(nil))

	err := reg.RegisterVariable(env.Variable{
		ID:        registry.ParseID("app:bad"),
		Name:      "invalid-name",
		StorageID: storageID,
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid variable")

	_, exists := reg.variablesByID.Load(registry.ParseID("app:bad"))
	assert.False(t, exists)
}

func TestRegistry_RegisterVariableDirect_StorageNotFound(t *testing.T) {
	reg, _, ctx := setupTestRegistry()
	require.NoError(t, reg.Start(ctx))
	defer safeStop(t, reg)

	err := reg.RegisterVariable(env.Variable{
		ID:        registry.ParseID("app:my_var"),
		Name:      "test_var",
		StorageID: registry.ParseID("app:nonexistent"),
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "referenced storage not found")
}

func TestRegistry_RegisterVariableDirect_BusIdempotent(t *testing.T) {
	reg, bus, ctx := setupTestRegistry()
	require.NoError(t, reg.Start(ctx))
	defer safeStop(t, reg)

	storage := newMockStorage(map[string]string{"test_var": "test_value"})
	storageID := registry.ParseID("app:storage")
	reg.RegisterStorage(storageID, storage)

	variable := env.Variable{
		ID:        registry.ParseID("app:my_var"),
		Name:      "test_var",
		StorageID: storageID,
	}

	// Synchronous registration followed by the bus event for the same variable
	// must not error or corrupt the index.
	require.NoError(t, reg.RegisterVariable(variable))

	bus.Send(ctx, event.Event{
		System: env.System,
		Kind:   env.VariableRegister,
		Path:   variable.ID.String(),
		Data:   variable,
	})
	time.Sleep(10 * time.Millisecond)

	stored, exists := reg.variablesByID.Load(variable.ID)
	require.True(t, exists)
	assert.Equal(t, variable, stored)

	shortcut, ok := reg.variablesByName.Load("test_var")
	require.True(t, ok)
	assert.Equal(t, variable.ID, shortcut)

	value, err := reg.Get(ctx, "test_var")
	require.NoError(t, err)
	assert.Equal(t, "test_value", value)
}

func TestRegistry_RegisterVariableDirect_NameConflictKeepsOwner(t *testing.T) {
	reg, _, ctx := setupTestRegistry()
	require.NoError(t, reg.Start(ctx))
	defer safeStop(t, reg)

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
			bus := eventbus.NewBus()
			t.Cleanup(bus.Stop)
			reg := NewRegistry(bus, zap.New(core))
			require.NoError(t, reg.Start(t.Context()))
			t.Cleanup(func() { safeStop(t, reg) })
			reg.RegisterStorage(storageID, newMockStorage(nil))
			require.NoError(t, reg.RegisterVariable(env.Variable{ID: ownerID, Name: baseName, StorageID: storageID}))

			kind := env.VariableRegister
			for _, name := range tc.otherNames {
				variable := env.Variable{ID: otherID, Name: name, StorageID: storageID}
				require.NoError(t, reg.RegisterVariable(variable))
				// The variable manager follows direct registration with a bus event.
				reg.handleEvent(event.Event{System: env.System, Kind: kind, Path: otherID.String(), Data: variable})
				kind = env.VariableUpdate
			}

			entries := logs.All()
			if !tc.wantDuplicate {
				require.Empty(t, entries)
				return
			}

			require.NotEmpty(t, entries)
			assert.Len(t, entries, 1, "the bus replay must not report the same claim again")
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
	reg, _, ctx := setupTestRegistry()
	require.NoError(t, reg.Start(ctx))
	defer safeStop(t, reg)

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
	reg, _, ctx := setupTestRegistry()
	require.NoError(t, reg.Start(ctx))
	defer safeStop(t, reg)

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
	reg, _, ctx := setupTestRegistry()
	require.NoError(t, reg.Start(ctx))
	defer safeStop(t, reg)

	// Store invalid type in storages map
	storageID := registry.ParseID("app:invalid")
	reg.storages.Store(storageID, "not a storage")

	_, err := reg.GetStorage(ctx, storageID)
	assert.Error(t, err)
}

func TestRegistry_FindVariable_ByFullID(t *testing.T) {
	reg, _, ctx := setupTestRegistry()
	require.NoError(t, reg.Start(ctx))
	defer safeStop(t, reg)

	storage := newMockStorage(map[string]string{"myvar": "value"})
	storageID := registry.ParseID("testns:storage")
	reg.storages.Store(storageID, storage)

	// Register variable with namespace
	variable := env.Variable{
		ID:        registry.ParseID("testns:myvar"),
		Name:      "myvar",
		StorageID: storageID,
	}
	reg.variablesByID.Store(variable.ID, variable)
	reg.variablesByName.Store("myvar", variable.ID)

	// Test finding by full ID string
	value, err := reg.Get(ctx, "testns:myvar")
	require.NoError(t, err)
	assert.Equal(t, "value", value)
}

func TestRegistry_CrossNamespaceSameName_CoexistByID(t *testing.T) {
	reg, bus, ctx := setupTestRegistry()
	require.NoError(t, reg.Start(ctx))
	defer safeStop(t, reg)

	storageA := newMockStorage(map[string]string{"DB_USER": "alice"})
	storageB := newMockStorage(map[string]string{"DB_USER": "bob"})
	reg.storages.Store(registry.ParseID("a:storage"), storageA)
	reg.storages.Store(registry.ParseID("b:storage"), storageB)

	bus.Send(ctx, event.Event{
		System: env.System,
		Kind:   env.VariableRegister,
		Path:   "a:db_user",
		Data: env.Variable{
			ID:        registry.ParseID("a:db_user"),
			Name:      "DB_USER",
			StorageID: registry.ParseID("a:storage"),
		},
	})
	time.Sleep(10 * time.Millisecond)

	bus.Send(ctx, event.Event{
		System: env.System,
		Kind:   env.VariableRegister,
		Path:   "b:db_user",
		Data: env.Variable{
			ID:        registry.ParseID("b:db_user"),
			Name:      "DB_USER",
			StorageID: registry.ParseID("b:storage"),
		},
	})
	time.Sleep(10 * time.Millisecond)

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
	reg, bus, ctx := setupTestRegistry()
	require.NoError(t, reg.Start(ctx))
	defer safeStop(t, reg)

	storageA := newMockStorage(map[string]string{"DB_USER": "alice"})
	storageB := newMockStorage(map[string]string{"DB_USER": "bob"})
	reg.storages.Store(registry.ParseID("a:storage"), storageA)
	reg.storages.Store(registry.ParseID("b:storage"), storageB)

	bus.Send(ctx, event.Event{
		System: env.System,
		Kind:   env.VariableRegister,
		Path:   "a:db_user",
		Data: env.Variable{
			ID:        registry.ParseID("a:db_user"),
			Name:      "DB_USER",
			StorageID: registry.ParseID("a:storage"),
		},
	})
	time.Sleep(10 * time.Millisecond)

	bus.Send(ctx, event.Event{
		System: env.System,
		Kind:   env.VariableRegister,
		Path:   "b:db_user",
		Data: env.Variable{
			ID:        registry.ParseID("b:db_user"),
			Name:      "DB_USER",
			StorageID: registry.ParseID("b:storage"),
		},
	})
	time.Sleep(10 * time.Millisecond)

	bus.Send(ctx, event.Event{
		System: env.System,
		Kind:   env.VariableDelete,
		Path:   "b:db_user",
	})
	time.Sleep(10 * time.Millisecond)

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
	reg, _, _ := setupTestRegistry()

	// Test nil context directly via findVariable which calls nsFromCtx
	//lint:ignore SA1012 deliberately testing nil context handling
	_, err := reg.findVariable(nil, "test")
	assert.Error(t, err)
}

func TestRegistry_All_WithStorageError(t *testing.T) {
	reg, _, ctx := setupTestRegistry()
	require.NoError(t, reg.Start(ctx))
	defer safeStop(t, reg)

	// Store a valid storage
	storage := newMockStorage(map[string]string{"key": "value"})
	storageID := registry.ParseID("app:storage")
	reg.storages.Store(storageID, storage)

	// Store invalid type that will fail type assertion
	reg.storages.Store(registry.ParseID("app:invalid"), "not a storage")

	// All should still return results from valid storages
	result, err := reg.All(ctx)
	require.NoError(t, err)
	assert.Contains(t, result, "key")
}

func TestRegisterVariable_RepeatedDefinitionClaimsFreedNameAndRefreshesConsumer(t *testing.T) {
	const name = "SHARED_NAME"
	ownerID := registry.NewID("owner", "key")
	otherID := registry.NewID("other", "key")
	storageID := registry.NewID("app", "storage")

	bus := eventbus.NewBus()
	t.Cleanup(bus.Stop)
	reg := NewRegistry(bus, zap.NewNop())
	require.NoError(t, reg.Start(t.Context()))
	t.Cleanup(func() { require.NoError(t, reg.Stop()) })

	reg.RegisterStorage(storageID, newMockStorage(map[string]string{name: "stored"}))
	owner := env.Variable{ID: ownerID, Name: name, StorageID: storageID}
	other := env.Variable{ID: otherID, Name: name, StorageID: storageID, DefaultValue: "other-default"}
	require.NoError(t, reg.RegisterVariable(owner))
	require.NoError(t, reg.RegisterVariable(other))

	reg.UnregisterVariable(ownerID)
	_, err := reg.Get(t.Context(), name)
	require.ErrorIs(t, err, env.ErrVariableNotFound, "the name is free once its owner is gone")

	consumer := env.Consumer{Entry: registry.NewID("app", "consumer"), Config: "test.Config"}
	resolution := reg.Resolve(consumer)
	_, err = resolution.Get(t.Context(), name)
	require.ErrorIs(t, err, env.ErrVariableNotFound)
	resolution.Commit()
	_, err = reg.DrainStale(t.Context(), registry.StaleDrainAll)
	require.NoError(t, err)

	require.NoError(t, reg.RegisterVariable(other), "the same definition registers again")
	value, err := reg.Get(t.Context(), name)
	require.NoError(t, err, "a repeated registration claims the free name")
	require.Equal(t, "stored", value)

	batch, err := reg.DrainStale(t.Context(), registry.StaleDrainInTransaction)
	require.NoError(t, err)
	require.Equal(t, []registry.ID{consumer.Entry}, batch.Entries, "the consumer of the name is stale")
}
