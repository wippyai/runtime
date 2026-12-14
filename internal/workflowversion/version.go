// SPDX-License-Identifier: MPL-2.0

// Package workflowversion connects synchronous runtime operations to the
// owning workflow's recorded decisions without importing a workflow SDK.
package workflowversion

import (
	"context"

	ctxapi "github.com/wippyai/runtime/api/context"
)

var key = &ctxapi.Key{Name: "workflow.runtimeVersion"}

// Bind installs the decision function on a single workflow execution frame.
func Bind(legacy func(string) bool) ctxapi.Pair {
	return ctxapi.Pair{Key: key, Value: legacy}
}

// Legacy reports whether history requires the behavior before a correction.
// Call only on the workflow execution path, never from an asynchronous callback.
// Ordinary callers and hosts without recorded history get the corrected behavior.
func Legacy(ctx context.Context, change string) bool {
	if ctx == nil {
		return false
	}
	frame := ctxapi.FrameFromContext(ctx)
	if frame == nil {
		return false
	}
	fn, _ := frame.Get(key)
	legacy, _ := fn.(func(string) bool)
	return legacy != nil && legacy(change)
}
