// SPDX-License-Identifier: MPL-2.0

package workflow_test

import (
	"testing"

	"github.com/stretchr/testify/require"
	ctxapi "github.com/wippyai/runtime/api/context"
	"github.com/wippyai/runtime/api/function"
	"github.com/wippyai/runtime/api/registry"
	api "github.com/wippyai/runtime/api/service/temporal"
	"github.com/wippyai/runtime/service/temporal/worker"
	"github.com/wippyai/runtime/system/eventbus"
	sysfunc "github.com/wippyai/runtime/system/function"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/workflow"
	"go.uber.org/zap"
)

func TestLiveWorkerRegistration_Integration(t *testing.T) {
	if testing.Short() {
		t.Skip("requires Temporal dev server")
	}
	ctx := ctxapi.NewRootContext()
	ctx = function.WithRegistry(ctx, sysfunc.NewFunctionRegistry(eventbus.NewBus(), zap.NewNop()))
	server, err := testsuite.StartDevServer(ctx, testsuite.DevServerOptions{LogLevel: "error"})
	require.NoError(t, err)
	defer func() { require.NoError(t, server.Stop()) }()
	defer server.Client().Close()
	clientID := registry.NewID("test", "client")
	resources := newTestResourceRegistry()
	resources.resources[clientID] = api.ClientResource{Client: server.Client()}

	for _, tc := range []struct {
		name      string
		behavior  api.VersioningBehavior
		wantError string
		disabled  bool
	}{
		{"activities", "", "disable_workflow_worker", true},
		{"unspecified", "", "default_versioning_behavior", false},
		{"pinned", api.VersioningBehaviorPinned, "", false},
		{"auto", api.VersioningBehaviorAutoUpgrade, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &api.WorkerConfig{Client: clientID, TaskQueue: tc.name, WorkerOptions: api.WorkerOptionsConfig{
				UseVersioning: true, DeploymentName: "registration", BuildID: tc.name,
				DefaultVersioningBehavior: tc.behavior, DisableWorkflowWorker: tc.disabled,
			}}
			w, err := worker.NewWorkerBuilder().WithID(registry.NewID("test", tc.name)).WithConfig(cfg).
				WithResourceRegistry(resources).WithTranscoder(newTestTranscoder()).Build()
			require.NoError(t, err)
			_, err = w.Start(ctx)
			require.NoError(t, err)
			defer func() { require.NoError(t, w.Stop(ctx)) }()

			// Mutating the input config cannot change the live SDK worker.
			cfg.WorkerOptions = api.WorkerOptionsConfig{DisableWorkflowWorker: tc.wantError == ""}
			err = w.RegisterWorkflow(ctx, "orders", func(workflow.Context) error { return nil })
			if tc.wantError == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.wantError)
			}
		})
	}
}
