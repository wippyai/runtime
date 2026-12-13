// SPDX-License-Identifier: MPL-2.0

package worker

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	apierror "github.com/wippyai/runtime/api/error"
	"github.com/wippyai/runtime/api/registry"
	"github.com/wippyai/runtime/api/resource"
	api "github.com/wippyai/runtime/api/service/temporal"
	"github.com/wippyai/runtime/api/supervisor"
	"go.temporal.io/sdk/client"
)

func TestManagerRejectsSingleWorkflowSlot(t *testing.T) {
	m, bus := newTestManager(t)
	m.factory = &mockFactory{}
	id := registry.NewID("test", "worker")
	invalid := &api.WorkerConfig{Client: registry.NewID("test", "client"), TaskQueue: "orders"}
	invalid.WorkerOptions.MaxConcurrentWorkflowTaskExecutionSize = 1
	require.ErrorIs(t, m.AddWorker(t.Context(), id, invalid), api.ErrMaxConcurrentWorkflowInvalid)
	require.False(t, m.Has(id))
	require.Empty(t, bus.events)

	valid := *invalid
	valid.WorkerOptions.MaxConcurrentWorkflowTaskExecutionSize = 2
	require.NoError(t, m.AddWorker(t.Context(), id, &valid))
	sent := len(bus.events)
	require.ErrorIs(t, m.UpdateWorker(t.Context(), id, invalid), api.ErrMaxConcurrentWorkflowInvalid)
	stored, ok := m.GetConfig(id)
	require.True(t, ok)
	require.Equal(t, 2, stored.WorkerOptions.MaxConcurrentWorkflowTaskExecutionSize)
	require.Len(t, bus.events, sent)
}

type startupResources struct {
	mockResourceRegistry
	value    api.ClientResource
	acquired int
	released int
}

func (r *startupResources) Acquire(context.Context, registry.ID, resource.AccessMode) (resource.Resource[any], error) {
	r.acquired++
	return r, nil
}

func (r *startupResources) Get() (any, error) { return r.value, nil }
func (r *startupResources) Release()          { r.released++ }

func TestWorkerRejectsInvalidSDKOptions(t *testing.T) {
	c, err := client.NewLazyClient(client.Options{})
	require.NoError(t, err)
	defer c.Close()
	for _, tc := range []struct {
		name, queue, prefix string
		want                error
		options             api.WorkerOptionsConfig
	}{
		{"one workflow slot", "orders", "", api.ErrMaxConcurrentWorkflowInvalid, api.WorkerOptionsConfig{MaxConcurrentWorkflowTaskExecutionSize: 1}},
		{"one workflow poller", "orders", "", api.ErrMaxConcurrentWorkflowTaskPollersInvalid, api.WorkerOptionsConfig{MaxConcurrentWorkflowTaskPollers: 1}},
		{"reserved queue", "__temporal_orders", "", nil, api.WorkerOptionsConfig{}},
		{"reserved prefix", "orders", "__temporal_", nil, api.WorkerOptionsConfig{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := &startupResources{value: api.ClientResource{Client: c, TQPrefix: tc.prefix}}
			cfg := &api.WorkerConfig{Client: registry.NewID("test", "client"), TaskQueue: tc.queue, WorkerOptions: tc.options}
			w, err := NewWorkerBuilder().WithConfig(cfg).WithResourceRegistry(res).WithTranscoder(newWorkerTestTranscoder()).Build()
			require.NoError(t, err)
			status, err := w.Start(t.Context())
			var typed apierror.Error
			require.ErrorAs(t, err, &typed)
			require.Equal(t, apierror.Invalid, typed.Kind())
			require.Equal(t, apierror.False, typed.Retryable())
			require.Len(t, status, 1)
			require.Equal(t, supervisor.StatusFailed, <-status)
			require.Nil(t, w.runtimeState.Load())
			if tc.want != nil {
				require.ErrorIs(t, err, tc.want)
				require.Zero(t, res.acquired)
			} else {
				require.ErrorContains(t, err, "__temporal_")
				require.Equal(t, 1, res.acquired)
			}
			require.Equal(t, res.acquired, res.released)
		})
	}
}
