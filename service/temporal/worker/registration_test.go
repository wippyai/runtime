// SPDX-License-Identifier: MPL-2.0

package worker

import (
	"testing"

	"github.com/stretchr/testify/require"
	apierror "github.com/wippyai/runtime/api/error"
	"github.com/wippyai/runtime/api/registry"
	api "github.com/wippyai/runtime/api/service/temporal"
	"github.com/wippyai/runtime/api/supervisor"
	"go.temporal.io/sdk/workflow"
)

func TestWorkflowRegistrationOptions(t *testing.T) {
	versioned := api.WorkerOptionsConfig{UseVersioning: true, DeploymentName: "orders", BuildID: "v1"}
	unknown := versioned
	unknown.DefaultVersioningBehavior = "pin"
	pinned := versioned
	pinned.DefaultVersioningBehavior = api.VersioningBehaviorPinned
	noBuild := pinned
	noBuild.BuildID = ""
	noDeployment := pinned
	noDeployment.DeploymentName = ""
	auto := versioned
	auto.DefaultVersioningBehavior = api.VersioningBehaviorAutoUpgrade
	for _, tc := range []struct {
		name    string
		invalid string
		options api.WorkerOptionsConfig
	}{
		{"unversioned", "", api.WorkerOptionsConfig{}},
		{"pinned", "", pinned},
		{"auto upgrade", "", auto},
		{"missing build", "build_id", noBuild},
		{"missing deployment", "deployment_name", noDeployment},
		{"missing behavior", "default_versioning_behavior", versioned},
		{"unknown behavior", "default_versioning_behavior", unknown},
		{"activities only", "disable_workflow_worker", api.WorkerOptionsConfig{DisableWorkflowWorker: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := mustNewWorker(t, registry.ID{Name: "worker"}, &api.WorkerConfig{WorkerOptions: tc.options})
			require.NoError(t, w.RegisterActivity(t.Context(), "sync", registry.ID{Name: "sync"}))
			err := w.RegisterWorkflow(t.Context(), "orders", func(workflow.Context) error { return nil })
			if tc.invalid == "" {
				require.NoError(t, err)
				require.Contains(t, w.workflows, "orders")
				return
			}
			require.ErrorContains(t, err, tc.invalid)
			var typed apierror.Error
			require.ErrorAs(t, err, &typed)
			require.Equal(t, apierror.Invalid, typed.Kind())
			require.Equal(t, apierror.False, typed.Retryable())
			require.Empty(t, w.workflows)
		})
	}
}

func TestWorkflowRegistrationRecheckedBeforeStart(t *testing.T) {
	cfg := &api.WorkerConfig{}
	w := mustNewWorker(t, registry.ID{Name: "worker"}, cfg)
	require.NoError(t, w.RegisterWorkflow(t.Context(), "orders", func(workflow.Context) error { return nil }))
	cfg.WorkerOptions.DisableWorkflowWorker = true
	status, err := w.Start(t.Context())
	require.ErrorContains(t, err, "disable_workflow_worker")
	require.Equal(t, supervisor.StatusFailed, <-status)
	require.Nil(t, w.runtimeState.Load())
	require.Contains(t, w.workflows, "orders")
}
