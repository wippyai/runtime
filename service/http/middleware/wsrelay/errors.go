// SPDX-License-Identifier: MPL-2.0

package wsrelay

import (
	"fmt"

	apierror "github.com/wippyai/runtime/api/error"
)

var (
	ErrHostRequired             = apierror.New(apierror.Invalid, "host is required").WithRetryable(apierror.False)
	ErrNodeRequired             = apierror.New(apierror.Invalid, "node is required").WithRetryable(apierror.False)
	ErrTopologyRequired         = apierror.New(apierror.Invalid, "topology is required").WithRetryable(apierror.False)
	ErrTranscoderRequired       = apierror.New(apierror.Invalid, "transcoder is required").WithRetryable(apierror.False)
	ErrPIDGeneratorRequired     = apierror.New(apierror.Invalid, "pid generator is required").WithRetryable(apierror.False)
	ErrFrameContextNotFound     = apierror.New(apierror.Internal, "FrameContext not found").WithRetryable(apierror.False)
	ErrServerHostNotFound       = apierror.New(apierror.Internal, "HTTP server host not found in context").WithRetryable(apierror.False)
	ErrServerIDNotFound         = apierror.New(apierror.Internal, "Server ID not found in context").WithRetryable(apierror.False)
	ErrInvalidServerID          = apierror.New(apierror.Invalid, "invalid server ID in context").WithRetryable(apierror.False)
	ErrHostNotAttachable        = apierror.New(apierror.Invalid, "server host does not implement AttachableHost").WithRetryable(apierror.False)
	ErrExpectedBytesPayload     = apierror.New(apierror.Invalid, "expected bytes payload but got different type").WithRetryable(apierror.False)
	ErrInvalidHeartbeatInterval = apierror.New(apierror.Invalid, "invalid heartbeat_interval duration").WithRetryable(apierror.False)
	ErrInvalidIdleTimeout       = apierror.New(apierror.Invalid, "invalid idle_timeout duration").WithRetryable(apierror.False)
	ErrInvalidHardTimeout       = apierror.New(apierror.Invalid, "invalid hard_timeout duration").WithRetryable(apierror.False)
)

func newParseDurationError(sentinel apierror.Builder, value string, err error) apierror.Error {
	return sentinel.WithCause(fmt.Errorf("%q: %w", value, err))
}

func newNegativeDurationError(sentinel apierror.Builder, value string) apierror.Error {
	return sentinel.WithCause(fmt.Errorf("duration must be non-negative: %q", value))
}

func NewAttachToRelayError(err error) apierror.Error {
	return apierror.New(apierror.Internal, "failed to attach to relay").
		WithRetryable(apierror.False).
		WithCause(err)
}

func NewTranscodeError(err error) apierror.Error {
	return apierror.New(apierror.Internal, "failed to transcode payload to JSON").
		WithRetryable(apierror.False).
		WithCause(err)
}

func NewMarshalError(what string, err error) apierror.Error {
	return apierror.New(apierror.Internal, "error marshaling "+what).
		WithRetryable(apierror.False).
		WithCause(err)
}

func NewWebSocketWriteError(err error) apierror.Error {
	return apierror.New(apierror.Internal, "error writing to WebSocket").
		WithRetryable(apierror.False).
		WithCause(err)
}

func NewMarshalJoinInfoError(err error) apierror.Error {
	return apierror.New(apierror.Internal, "failed to marshal join info").
		WithRetryable(apierror.False).
		WithCause(err)
}

func NewMarshalLeaveInfoError(err error) apierror.Error {
	return apierror.New(apierror.Internal, "failed to marshal leave info").
		WithRetryable(apierror.False).
		WithCause(err)
}
