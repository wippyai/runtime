// SPDX-License-Identifier: MPL-2.0

package workflowversion

import (
	"testing"

	"github.com/stretchr/testify/require"
	ctxapi "github.com/wippyai/runtime/api/context"
)

func TestDecisionIsLocalToExecution(t *testing.T) {
	root := ctxapi.NewRootContext()
	ctx, frame := ctxapi.OpenFrameContext(root)
	defer frame.Close()
	require.False(t, Legacy(root, "example"))
	require.False(t, Legacy(ctx, "example"))
	require.NoError(t, frame.SetMultiple(Bind(func(id string) bool { return id == "example" })))
	require.True(t, Legacy(ctx, "example"))
	require.False(t, Legacy(ctx, "other"))
	require.False(t, Legacy(root, "example"))
}
