// SPDX-License-Identifier: MPL-2.0

package memory

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/wippyai/runtime/api/attrs"
	ctxapi "github.com/wippyai/runtime/api/context"
	"github.com/wippyai/runtime/api/env"
	"github.com/wippyai/runtime/api/event"
	"github.com/wippyai/runtime/api/payload"
	"github.com/wippyai/runtime/api/registry"
	envsvc "github.com/wippyai/runtime/api/service/env"
	sysenv "github.com/wippyai/runtime/system/env"
	"go.uber.org/zap"
)

type mockBus struct {
	events []event.Event
}

func (m *mockBus) Send(_ context.Context, e event.Event) {
	m.events = append(m.events, e)
}

func (m *mockBus) Subscribe(context.Context, event.System, chan<- event.Event) (event.SubscriberID, error) {
	return "", nil
}

func (m *mockBus) SubscribeP(context.Context, event.System, event.Kind, chan<- event.Event) (event.SubscriberID, error) {
	return "", nil
}

func (*mockBus) HasSubscribers(event.System, event.Kind) bool { return true }

func (m *mockBus) Unsubscribe(context.Context, event.SubscriberID) {}

type mockTranscoder struct {
	shouldFail bool
}

func (m *mockTranscoder) Unmarshal(_ payload.Payload, _ any) error {
	if m.shouldFail {
		return assert.AnError
	}
	return nil
}

func (m *mockTranscoder) Transcode(p payload.Payload, _ payload.Format) (payload.Payload, error) {
	return p, nil
}

func TestNewManager(t *testing.T) {
	bus := &mockBus{}
	dtt := &mockTranscoder{}
	log := zap.NewNop()

	mgr := NewManager(bus, dtt, log)

	assert.NotNil(t, mgr)
	assert.NotNil(t, mgr.storages)
}

func TestManager_Add(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		bus := &mockBus{}
		dtt := &mockTranscoder{}
		log := zap.NewNop()

		mgr := NewManager(bus, dtt, log)

		entry := registry.Entry{
			ID:   registry.ID{NS: "app", Name: "memory1"},
			Kind: envsvc.StorageMemory,
			Meta: attrs.NewBag(),
			Data: payload.New(nil),
		}

		err := mgr.Add(context.Background(), entry)
		require.NoError(t, err)

		require.Len(t, bus.events, 1)
		assert.Equal(t, env.StorageRegister, bus.events[0].Kind)

		storage, ok := mgr.GetStorage(entry.ID)
		assert.True(t, ok)
		assert.NotNil(t, storage)
	})

	t.Run("wrong kind", func(t *testing.T) {
		bus := &mockBus{}
		dtt := &mockTranscoder{}
		log := zap.NewNop()

		mgr := NewManager(bus, dtt, log)

		entry := registry.Entry{
			ID:   registry.ID{NS: "app", Name: "file1"},
			Kind: envsvc.StorageFile,
		}

		err := mgr.Add(context.Background(), entry)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "unsupported entry kind")
	})

	t.Run("decode error", func(t *testing.T) {
		bus := &mockBus{}
		dtt := &mockTranscoder{shouldFail: true}
		log := zap.NewNop()

		mgr := NewManager(bus, dtt, log)

		entry := registry.Entry{
			ID:   registry.ID{NS: "app", Name: "memory1"},
			Kind: envsvc.StorageMemory,
			Data: payload.New(nil),
		}

		err := mgr.Add(context.Background(), entry)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to decode configuration")
	})
}

func TestManager_Update(t *testing.T) {
	bus := &mockBus{}
	dtt := &mockTranscoder{}
	log := zap.NewNop()

	mgr := NewManager(bus, dtt, log)

	entry := registry.Entry{
		ID:   registry.ID{NS: "app", Name: "memory1"},
		Kind: envsvc.StorageMemory,
		Meta: attrs.NewBag(),
		Data: payload.New(nil),
	}

	err := mgr.Update(context.Background(), entry)
	require.NoError(t, err)
}

func TestManager_UpdatePreservesValues(t *testing.T) {
	ctx := context.Background()
	bus := &mockBus{}
	dtt := &mockTranscoder{}
	log := zap.NewNop()

	mgr := NewManager(bus, dtt, log)

	entry := registry.Entry{
		ID:   registry.ID{NS: "app", Name: "memory1"},
		Kind: envsvc.StorageMemory,
		Meta: attrs.NewBag(),
		Data: payload.New(nil),
	}

	require.NoError(t, mgr.Add(ctx, entry))

	storage, ok := mgr.GetStorage(entry.ID)
	require.True(t, ok)
	require.NoError(t, storage.Set(ctx, "TOKEN_KEY", "secret-value"))

	updated := registry.Entry{
		ID:   entry.ID,
		Kind: envsvc.StorageMemory,
		Meta: attrs.NewBagFrom(map[string]any{"updated": true}),
		Data: payload.New(nil),
	}
	require.NoError(t, mgr.Update(ctx, updated))

	after, ok := mgr.GetStorage(entry.ID)
	require.True(t, ok)
	val, err := after.Get(ctx, "TOKEN_KEY")
	require.NoError(t, err)
	assert.Equal(t, "secret-value", val)
}

func TestManager_Delete(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		bus := &mockBus{}
		dtt := &mockTranscoder{}
		log := zap.NewNop()

		mgr := NewManager(bus, dtt, log)

		entry := registry.Entry{
			ID:   registry.ID{NS: "app", Name: "memory1"},
			Kind: envsvc.StorageMemory,
			Meta: attrs.NewBag(),
			Data: payload.New(nil),
		}

		err := mgr.Add(context.Background(), entry)
		require.NoError(t, err)

		bus.events = nil

		err = mgr.Delete(context.Background(), entry)
		require.NoError(t, err)

		require.Len(t, bus.events, 1)
		assert.Equal(t, env.StorageDelete, bus.events[0].Kind)

		_, ok := mgr.GetStorage(entry.ID)
		assert.False(t, ok)
	})

	t.Run("wrong kind", func(t *testing.T) {
		bus := &mockBus{}
		dtt := &mockTranscoder{}
		log := zap.NewNop()

		mgr := NewManager(bus, dtt, log)

		entry := registry.Entry{
			ID:   registry.ID{NS: "app", Name: "file1"},
			Kind: envsvc.StorageFile,
		}

		err := mgr.Delete(context.Background(), entry)
		require.Error(t, err)
	})

	t.Run("not found", func(t *testing.T) {
		bus := &mockBus{}
		dtt := &mockTranscoder{}
		log := zap.NewNop()

		mgr := NewManager(bus, dtt, log)

		entry := registry.Entry{
			ID:   registry.ID{NS: "app", Name: "nonexistent"},
			Kind: envsvc.StorageMemory,
		}

		err := mgr.Delete(context.Background(), entry)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "storage does not exist")
	})
}

func TestManager_GetStorage(t *testing.T) {
	bus := &mockBus{}
	dtt := &mockTranscoder{}
	log := zap.NewNop()

	mgr := NewManager(bus, dtt, log)

	entry := registry.Entry{
		ID:   registry.ID{NS: "app", Name: "memory1"},
		Kind: envsvc.StorageMemory,
		Meta: attrs.NewBag(),
		Data: payload.New(nil),
	}

	err := mgr.Add(context.Background(), entry)
	require.NoError(t, err)

	storage, ok := mgr.GetStorage(entry.ID)
	assert.True(t, ok)
	assert.NotNil(t, storage)

	_, ok = mgr.GetStorage(registry.ID{NS: "app", Name: "nonexistent"})
	assert.False(t, ok)
}

// recordingRegistry records the storage last registered under each id; the
// embedded interface leaves the other methods unimplemented.
type recordingRegistry struct {
	env.Registry
	storages map[registry.ID]env.Storage
}

func (r *recordingRegistry) RegisterStorage(id registry.ID, storage env.Storage) {
	r.storages[id] = storage
}

func TestManager_UpdateRegistersTheSameStorage(t *testing.T) {
	reg := &recordingRegistry{storages: map[registry.ID]env.Storage{}}
	ctx := env.WithRegistry(ctxapi.NewRootContext(), reg)
	mgr := NewManager(&mockBus{}, &mockTranscoder{}, zap.NewNop())
	entry := registry.Entry{
		ID:   registry.NewID("app", "memory"),
		Kind: envsvc.StorageMemory,
		Meta: attrs.NewBag(),
		Data: payload.New(nil),
	}

	require.NoError(t, mgr.Add(ctx, entry))
	before := reg.storages[entry.ID]
	require.NotNil(t, before)
	require.NoError(t, before.Set(ctx, "TOKEN_KEY", "secret-value"))

	require.NoError(t, mgr.Update(ctx, entry))
	after := reg.storages[entry.ID]
	require.Same(t, before, after, "the registry keeps serving the storage that holds the values")
	value, err := after.Get(ctx, "TOKEN_KEY")
	require.NoError(t, err)
	assert.Equal(t, "secret-value", value)
}

func TestManager_DeleteUnregistersStorageBeforeReturning(t *testing.T) {
	reg := sysenv.NewRegistry(zap.NewNop())
	ctx := env.WithRegistry(ctxapi.NewRootContext(), reg)

	mgr := NewManager(&mockBus{}, &mockTranscoder{}, zap.NewNop())
	entry := registry.Entry{
		ID:   registry.NewID("app", "memory"),
		Kind: envsvc.StorageMemory,
		Meta: attrs.NewBag(),
		Data: payload.New(nil),
	}

	require.NoError(t, mgr.Add(ctx, entry))
	_, err := reg.GetStorage(ctx, entry.ID)
	require.NoError(t, err)

	require.NoError(t, mgr.Delete(ctx, entry))
	_, err = reg.GetStorage(ctx, entry.ID)
	require.ErrorIs(t, err, env.ErrStorageNotFound)
}
