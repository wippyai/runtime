// SPDX-License-Identifier: MPL-2.0

package registry

import (
	"errors"

	"github.com/wippyai/runtime/api/attrs"
	apierror "github.com/wippyai/runtime/api/error"
	"github.com/wippyai/runtime/api/registry"
)

// Sentinel errors
var (
	ErrNoCurrentVersion             = apierror.New(apierror.NotFound, "no current version").WithRetryable(apierror.False)
	ErrDependencyResolverNotInit    = apierror.New(apierror.Internal, "dependency resolver not initialized").WithRetryable(apierror.False)
	ErrDurableResolutionUnsupported = apierror.New(apierror.Internal, "history does not support durable dependency resolutions").WithRetryable(apierror.False)
	ErrEmptyVersionPath             = apierror.New(apierror.Internal, "empty version path").WithRetryable(apierror.False)
	ErrNoCommonAncestor             = apierror.New(apierror.Internal, "no common ancestor found in version path").WithRetryable(apierror.False)
)

// NewEntryNotFoundError creates an error when an entry is not found
func NewEntryNotFoundError(path registry.ID) apierror.Error {
	return apierror.New(apierror.NotFound, "entry not found").
		WithRetryable(apierror.False).
		WithDetails(attrs.NewBagFrom(map[string]any{"path": path.String()}))
}

// NewApplyChangesError creates an error when applying changes fails
func NewApplyChangesError(err error, rollbackErr error) apierror.Error {
	if rollbackErr != nil {
		return apierror.New(apierror.Internal, "failed to apply changes").
			WithRetryable(apierror.False).
			WithDetails(attrs.NewBagFrom(map[string]any{"cause": err.Error(), "rollback_error": rollbackErr.Error()})).
			WithCause(err)
	}
	return apierror.New(apierror.Internal, "failed to apply changes").
		WithRetryable(apierror.False).
		WithDetails(attrs.NewBagFrom(map[string]any{"cause": err.Error()})).
		WithCause(err)
}

// NewApplyEnvironmentError creates an error when an environment change cannot
// be applied together with the entries that resolve it. undoErr reports that the value
// could not be restored, so the storage keeps a value its entries refused.
func NewApplyEnvironmentError(err error, undoErr error) apierror.Error {
	kind := apierror.Internal
	var cause apierror.Error
	if errors.As(err, &cause) {
		kind = cause.Kind()
	}
	details := map[string]any{"cause": err.Error()}
	message := "the environment change is not applied; it is undone"
	if undoErr != nil {
		kind = apierror.Internal
		details["undo_error"] = undoErr.Error()
		message = "the environment change is not applied and could not be undone"
	}
	return apierror.New(kind, message).
		WithRetryable(apierror.False).
		WithDetails(attrs.NewBagFrom(details)).
		WithCause(err)
}

// NewSaveVersionError creates an error when saving a new version fails
func NewSaveVersionError(err error, rollbackErr error) apierror.Error {
	if rollbackErr != nil {
		return apierror.New(apierror.Internal, "failed to save new version").
			WithRetryable(apierror.False).
			WithDetails(attrs.NewBagFrom(map[string]any{"cause": err.Error(), "rollback_error": rollbackErr.Error()})).
			WithCause(err)
	}
	var cause apierror.Error
	if errors.As(err, &cause) && cause.Kind() == apierror.Conflict {
		return apierror.E(
			apierror.Conflict,
			"failed to save new version",
			cause.Retryable(),
			attrs.NewBagFrom(map[string]any{"cause": err.Error()}),
			err,
		)
	}
	return apierror.New(apierror.Internal, "failed to save new version").
		WithRetryable(apierror.False).
		WithDetails(attrs.NewBagFrom(map[string]any{"cause": err.Error()})).
		WithCause(err)
}

// NewExpandChangesError creates an error when changeset expansion fails.
func NewExpandChangesError(err error) apierror.Error {
	var diagnostic apierror.Error
	if errors.As(err, &diagnostic) {
		return apierror.E(diagnostic.Kind(), "failed to expand changeset", diagnostic.Retryable(), diagnostic.Details(), err)
	}
	return apierror.New(apierror.Internal, "failed to expand changeset").
		WithRetryable(apierror.False).
		WithDetails(attrs.NewBagFrom(map[string]any{"cause": err.Error()})).
		WithCause(err)
}

// NewSortChangesError creates an error when changeset ordering fails.
func NewSortChangesError(err error) apierror.Error {
	return apierror.New(apierror.Internal, "failed to sort changeset").
		WithRetryable(apierror.False).
		WithDetails(attrs.NewBagFrom(map[string]any{"cause": err.Error()})).
		WithCause(err)
}

// NewPrepareEffectsError creates an error when preparing effects fails.
func NewPrepareEffectsError(err error) apierror.Error {
	return apierror.New(apierror.Internal, "failed to prepare effects").
		WithRetryable(apierror.False).
		WithDetails(attrs.NewBagFrom(map[string]any{"cause": err.Error()})).
		WithCause(err)
}

// NewCommitEffectsError creates an error when committing effects fails.
func NewCommitEffectsError(err error, rollbackErr error) apierror.Error {
	if rollbackErr != nil {
		return apierror.New(apierror.Internal, "failed to commit effects").
			WithRetryable(apierror.False).
			WithDetails(attrs.NewBagFrom(map[string]any{"cause": err.Error(), "rollback_error": rollbackErr.Error()})).
			WithCause(err)
	}
	return apierror.New(apierror.Internal, "failed to commit effects").
		WithRetryable(apierror.False).
		WithDetails(attrs.NewBagFrom(map[string]any{"cause": err.Error()})).
		WithCause(err)
}

// NewConcurrentApplyError creates an error when registry state changes mid-apply.
func NewConcurrentApplyError(expected, actual uint) apierror.Error {
	return apierror.New(apierror.Conflict, "registry changed during apply").
		WithRetryable(apierror.True).
		WithDetails(attrs.NewBagFrom(map[string]any{"expected_version": expected, "actual_version": actual}))
}

// NewOverlayGenerationConflictError reports an optimistic-concurrency conflict
// against one process-local overlay.
func NewOverlayGenerationConflictError(owner string, expected, actual uint64) apierror.Error {
	return apierror.New(apierror.Conflict, "registry overlay changed during apply").
		WithRetryable(apierror.True).
		WithDetails(attrs.NewBagFrom(map[string]any{
			"owner":               owner,
			"expected_generation": expected,
			"actual_generation":   actual,
		}))
}

// NewOverlayValidationError reports an invalid overlay request. Ownership is
// maintained by Reg and is never inferred from entry metadata.
func NewOverlayValidationError(message string, details map[string]any) apierror.Error {
	return apierror.New(apierror.Invalid, message).
		WithRetryable(apierror.False).
		WithDetails(attrs.NewBagFrom(details))
}

// NewOverlayConflictError reports a request that conflicts with the current
// durable or owner-scoped registry state.
func NewOverlayConflictError(message string, details map[string]any) apierror.Error {
	return apierror.New(apierror.Conflict, message).
		WithRetryable(apierror.False).
		WithDetails(attrs.NewBagFrom(details))
}

// NewGetVersionsError creates an error when getting versions fails
func NewGetVersionsError(err error) apierror.Error {
	return apierror.New(apierror.Internal, "failed to get versions from history").
		WithRetryable(apierror.True).
		WithDetails(attrs.NewBagFrom(map[string]any{"cause": err.Error()})).
		WithCause(err)
}

// NewVersionNotFoundError creates an error when a version is not found
func NewVersionNotFoundError(versionID uint) apierror.Error {
	return apierror.New(apierror.NotFound, "version not found in history").
		WithRetryable(apierror.False).
		WithDetails(attrs.NewBagFrom(map[string]any{"version_id": versionID}))
}

// NewComputePathError creates an error when computing version path fails
func NewComputePathError(fromID, toID uint, err error) apierror.Error {
	return apierror.New(apierror.Internal, "failed to compute version path").
		WithRetryable(apierror.False).
		WithDetails(attrs.NewBagFrom(map[string]any{"from_version": fromID, "to_version": toID, "cause": err.Error()})).
		WithCause(err)
}

// NewGetChangesetError creates an error when getting a changeset fails
func NewGetChangesetError(versionID uint, err error) apierror.Error {
	return apierror.New(apierror.Internal, "failed to get changeset").
		WithRetryable(apierror.True).
		WithDetails(attrs.NewBagFrom(map[string]any{"version_id": versionID, "cause": err.Error()})).
		WithCause(err)
}

// NewReverseChangesetError creates an error when reversing a changeset fails
func NewReverseChangesetError(err error) apierror.Error {
	return apierror.New(apierror.Internal, "failed to reverse changeset").
		WithRetryable(apierror.False).
		WithDetails(attrs.NewBagFrom(map[string]any{"cause": err.Error()})).
		WithCause(err)
}

// NewApplyVersionChangesError creates an error when applying version changes fails
func NewApplyVersionChangesError(err error, rollbackErr error) apierror.Error {
	if rollbackErr != nil {
		return apierror.New(apierror.Internal, "failed to apply version changes").
			WithRetryable(apierror.False).
			WithDetails(attrs.NewBagFrom(map[string]any{"cause": err.Error(), "rollback_error": rollbackErr.Error()})).
			WithCause(err)
	}
	return apierror.New(apierror.Internal, "failed to apply version changes").
		WithRetryable(apierror.False).
		WithDetails(attrs.NewBagFrom(map[string]any{"cause": err.Error()})).
		WithCause(err)
}

// NewSetHeadError creates an error when setting the head version fails
func NewSetHeadError(versionID uint, err error) apierror.Error {
	return apierror.New(apierror.Internal, "failed to set head version").
		WithRetryable(apierror.False).
		WithDetails(attrs.NewBagFrom(map[string]any{"version_id": versionID, "cause": err.Error()})).
		WithCause(err)
}

// NewLoadStateError creates an error when loading state fails
func NewLoadStateError(err error, rollbackErr error) apierror.Error {
	if rollbackErr != nil {
		return apierror.New(apierror.Internal, "failed to load state").
			WithRetryable(apierror.False).
			WithDetails(attrs.NewBagFrom(map[string]any{"cause": err.Error(), "rollback_error": rollbackErr.Error()})).
			WithCause(err)
	}
	return apierror.New(apierror.Internal, "failed to load state").
		WithRetryable(apierror.False).
		WithDetails(attrs.NewBagFrom(map[string]any{"cause": err.Error()})).
		WithCause(err)
}

// NewComputeTransitionError creates an error when computing state transition fails
func NewComputeTransitionError(err error) apierror.Error {
	return apierror.New(apierror.Internal, "failed to compute transition").
		WithRetryable(apierror.False).
		WithDetails(attrs.NewBagFrom(map[string]any{"cause": err.Error()})).
		WithCause(err)
}

// ErrPlanBaseRequired reports a plan that names no registry version.
var ErrPlanBaseRequired = apierror.New(apierror.Invalid, "plan has no base version").WithRetryable(apierror.False)

// NewPlanBaseConflictError reports a plan computed against a version that is
// no longer the head.
func NewPlanBaseConflictError(expected, actual uint) apierror.Error {
	return apierror.New(apierror.Conflict, "registry moved since the plan was computed").
		WithRetryable(apierror.True).
		WithDetails(attrs.NewBagFrom(map[string]any{"plan_version": expected, "current_version": actual}))
}

// NewPlanDriftError reports external inputs that changed since the plan was
// computed, so applying it would not do what was reviewed.
func NewPlanDriftError(expected, actual string) apierror.Error {
	return apierror.New(apierror.Conflict, "plan inputs changed since it was computed").
		WithRetryable(apierror.True).
		WithDetails(attrs.NewBagFrom(map[string]any{"plan_digest": expected, "current_digest": actual}))
}

// NewPlanDigestError reports a plan whose inputs could not be measured.
func NewPlanDigestError(cause error) apierror.Error {
	return apierror.New(apierror.Internal, "failed to measure plan").WithCause(cause)
}
