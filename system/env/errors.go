// SPDX-License-Identifier: MPL-2.0

package env

import (
	"strings"

	"github.com/wippyai/runtime/api/attrs"
	apierror "github.com/wippyai/runtime/api/error"
	"github.com/wippyai/runtime/api/registry"
)

func NewSubscriberError(err error) apierror.Error {
	return apierror.New(apierror.Internal, "failed to create subscriber").
		WithRetryable(apierror.True).
		WithDetails(attrs.NewBagFrom(map[string]any{"cause": err.Error()})).
		WithCause(err)
}

func NewInvalidStorageTypeError(id string) apierror.Error {
	return apierror.New(apierror.Internal, "invalid storage type").
		WithRetryable(apierror.False).
		WithDetails(attrs.NewBagFrom(map[string]any{"storage_id": id}))
}

func NewCreateStorageError(err error) apierror.Error {
	return apierror.New(apierror.Internal, "failed to create storage").
		WithRetryable(apierror.False).
		WithDetails(attrs.NewBagFrom(map[string]any{"cause": err.Error()})).
		WithCause(err)
}

func NewUnsupportedKindError(kind string) apierror.Error {
	return apierror.New(apierror.Invalid, "unsupported entry kind: "+kind).
		WithRetryable(apierror.False).
		WithDetails(attrs.NewBagFrom(map[string]any{"kind": kind}))
}

func NewVariableNotFoundError(name string) apierror.Error {
	return apierror.New(apierror.NotFound, "environment variable not found").
		WithRetryable(apierror.False).
		WithDetails(attrs.NewBagFrom(map[string]any{"variable": name}))
}

func NewStorageNotFoundError(storageID string) apierror.Error {
	return apierror.New(apierror.NotFound, "environment storage backend not found").
		WithRetryable(apierror.False).
		WithDetails(attrs.NewBagFrom(map[string]any{"storage_id": storageID}))
}

func NewReferencedStorageNotFoundError(storageID string) apierror.Error {
	return apierror.New(apierror.NotFound, "referenced storage not found").
		WithRetryable(apierror.False).
		WithDetails(attrs.NewBagFrom(map[string]any{"storage_id": storageID}))
}

func NewInvalidVariableNameError(name string, reason string) apierror.Error {
	return apierror.New(apierror.Invalid, "invalid environment variable name: "+reason).
		WithRetryable(apierror.False).
		WithDetails(attrs.NewBagFrom(map[string]any{"variable": name, "reason": reason}))
}

func NewInvalidVariableError(err error) apierror.Error {
	return apierror.New(apierror.Invalid, "invalid variable").
		WithRetryable(apierror.False).
		WithDetails(attrs.NewBagFrom(map[string]any{"cause": err.Error()})).
		WithCause(err)
}

func NewVariableNameExistsError(name string) apierror.Error {
	return apierror.New(apierror.AlreadyExists, "variable name already exists: "+name).
		WithRetryable(apierror.False).
		WithDetails(attrs.NewBagFrom(map[string]any{"variable": name}))
}

func NewDecodeConfigError(err error) apierror.Error {
	return apierror.New(apierror.Invalid, "failed to decode configuration").
		WithRetryable(apierror.False).
		WithDetails(attrs.NewBagFrom(map[string]any{"cause": err.Error()})).
		WithCause(err)
}

func NewInvalidConfigError(err error) apierror.Error {
	return apierror.New(apierror.Invalid, "invalid configuration").
		WithRetryable(apierror.False).
		WithDetails(attrs.NewBagFrom(map[string]any{"cause": err.Error()})).
		WithCause(err)
}

func NewStorageNotExistsError(storageID string) apierror.Error {
	return apierror.New(apierror.NotFound, "storage does not exist").
		WithRetryable(apierror.False).
		WithDetails(attrs.NewBagFrom(map[string]any{"storage_id": storageID}))
}

func NewDecodeVariableError(err error) apierror.Error {
	return apierror.New(apierror.Invalid, "failed to decode variable").
		WithRetryable(apierror.False).
		WithDetails(attrs.NewBagFrom(map[string]any{"cause": err.Error()})).
		WithCause(err)
}

// EntryRefreshError reports that a variable value was written to storage,
// but re-applying one or more entries that resolved it failed.
type EntryRefreshError struct {
	base     apierror.Error
	Cause    error
	Variable string
	Entries  []registry.ID
}

// Error implements error.
func (e *EntryRefreshError) Error() string {
	return e.base.Error()
}

// Kind implements apierror.Error.
func (e *EntryRefreshError) Kind() apierror.Kind {
	return e.base.Kind()
}

// Retryable implements apierror.Error.
func (e *EntryRefreshError) Retryable() apierror.Ternary {
	return e.base.Retryable()
}

// Details implements apierror.Error.
func (e *EntryRefreshError) Details() attrs.Attributes {
	return e.base.Details()
}

// Unwrap returns the underlying refresh failure.
func (e *EntryRefreshError) Unwrap() error {
	return e.Cause
}

// NewEntryRefreshError creates a typed error reporting that a variable value
// was stored but dependent entries could not be re-applied.
func NewEntryRefreshError(variable string, entries []registry.ID, cause error) *EntryRefreshError {
	entryIDs := make([]string, len(entries))
	for i, id := range entries {
		entryIDs[i] = id.String()
	}
	msg := "environment variable value stored, but failed to re-apply entries"
	if len(entryIDs) > 0 {
		msg += ": " + strings.Join(entryIDs, ", ")
	}
	details := attrs.NewBagFrom(map[string]any{
		"variable": variable,
		"entries":  entryIDs,
		"stored":   true,
	})
	builder := apierror.New(apierror.Internal, msg).
		WithRetryable(apierror.False).
		WithDetails(details)
	if cause != nil {
		details.Set("cause", cause.Error())
		builder = builder.WithCause(cause)
	}
	return &EntryRefreshError{
		base:     builder,
		Variable: variable,
		Entries:  append([]registry.ID(nil), entries...),
		Cause:    cause,
	}
}

var _ apierror.Error = (*EntryRefreshError)(nil)
