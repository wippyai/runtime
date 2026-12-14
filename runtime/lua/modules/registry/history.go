// SPDX-License-Identifier: MPL-2.0

package registry

import (
	"errors"
	"math"

	lua "github.com/wippyai/go-lua"
	apierror "github.com/wippyai/runtime/api/error"
	regapi "github.com/wippyai/runtime/api/registry"
	"github.com/wippyai/runtime/runtime/lua/engine/value"
	"github.com/wippyai/runtime/system/registry/topology"
	"go.uber.org/zap"
)

// History represents access to the registry version history
type History struct {
	reg  regapi.Registry
	hist regapi.History
	log  *zap.Logger
}

// historyVersions returns all available versions in the registry history
func historyVersions(l *lua.LState) int {
	history := checkHistory(l)
	if history == nil {
		return 0
	}

	versions, versErr := history.hist.Versions()
	if versErr != nil {
		err := lua.WrapErrorWithLua(l, versErr, "get versions").
			WithKind(lua.Internal).
			WithRetryable(false)
		l.Push(lua.LNil)
		l.Push(err)
		return 2
	}

	versionsTable := l.CreateTable(len(versions), 0)
	for i, ver := range versions {
		value.PushTypedUserData(l, ver, typeVersion)
		versionsTable.RawSetInt(i+1, l.Get(-1))
		l.Pop(1)
	}

	l.Push(versionsTable)
	l.Push(lua.LNil)
	return 2
}

// historyGetVersion retrieves a specific version by ID
func historyGetVersion(l *lua.LState) int {
	history := checkHistory(l)
	if history == nil {
		return 0
	}

	vID, valid := lookupVersionID(l, 2)
	if !valid {
		err := lua.NewLuaError(l, "invalid version ID").
			WithKind(lua.Invalid).
			WithRetryable(false)
		l.Push(lua.LNil)
		l.Push(err)
		return 2
	}

	foundVersion, lookupErr := findHistoryVersion(history.hist, vID)
	if lookupErr != nil {
		err := lua.WrapErrorWithLua(l, lookupErr, "get version").
			WithKind(lua.Internal).
			WithRetryable(false)
		l.Push(lua.LNil)
		l.Push(err)
		return 2
	}

	if foundVersion == nil {
		err := lua.NewLuaError(l, "version not found").
			WithKind(lua.NotFound).
			WithRetryable(false)
		l.Push(lua.LNil)
		l.Push(err)
		return 2
	}

	value.PushTypedUserData(l, foundVersion, typeVersion)
	l.Push(lua.LNil)
	return 2
}

// Keep Lua integers out of CheckNumber, which rounds large IDs through float64.
// Fractional or ambiguous floating-point IDs must never select a nearby version.
func lookupVersionID(l *lua.LState, index int) (uint, bool) {
	if n, ok := l.Get(index).(lua.LInteger); ok {
		if n < 0 || uint64(n) > math.MaxUint {
			return 0, false
		}
		return uint(n), true
	}
	n := float64(l.CheckNumber(index))
	if n < 0 || n >= 1<<53 || n > math.MaxUint || math.Trunc(n) != n {
		return 0, false
	}
	return uint(n), true
}

func findHistoryVersion(history regapi.History, id uint) (regapi.Version, error) {
	if lookup, ok := history.(regapi.VersionLookup); ok {
		v, err := lookup.GetVersion(id)
		// Match the enumeration path when a lookup backend reports a missing ID.
		var typed apierror.Error
		if errors.As(err, &typed) && typed.Kind() == apierror.NotFound {
			return nil, nil
		}
		return v, err
	}
	versions, err := history.Versions()
	if err != nil {
		return nil, err
	}
	for _, stored := range versions {
		if stored.ID() == id {
			return stored, nil
		}
	}
	return nil, nil
}

// historySnapshotAt returns a snapshot of the registry at a specific version
func historySnapshotAt(l *lua.LState) int {
	history := checkHistory(l)
	if history == nil {
		return 0
	}

	ud := l.CheckUserData(2)
	version, ok := ud.Value.(regapi.Version)
	if !ok {
		err := lua.NewLuaError(l, "expected version object").
			WithKind(lua.Invalid).
			WithRetryable(false)
		l.Push(lua.LNil)
		l.Push(err)
		return 2
	}

	resolver := regapi.GetResolver(l.Context())
	stateBuilder := topology.NewStateBuilder(history.log, resolver)

	state, buildErr := stateBuilder.BuildState(history.hist, version)
	if buildErr != nil {
		err := lua.WrapErrorWithLua(l, buildErr, "build snapshot state").
			WithKind(lua.Internal).
			WithRetryable(false)
		l.Push(lua.LNil)
		l.Push(err)
		return 2
	}
	metadata, resolutionErr := historicalMetadata(history.hist, version)
	if resolutionErr != nil {
		history.log.Warn("historical snapshot resolution unavailable", zap.Error(resolutionErr))
	}

	snap := &Snapshot{
		reg:     history.reg,
		state:   metadata,
		version: version,
		entries: state,
		log:     history.log,
	}

	value.PushTypedUserData(l, snap, typeSnapshot)
	l.Push(lua.LNil)
	return 2
}

// historicalMetadata reads the graph recorded for this version, never the
// live graph or a newly solved selection. Legacy histories can lack a graph;
// storage failures must not be treated as legacy absence.
func historicalMetadata(history regapi.History, version regapi.Version) (regapi.StateMetadata, error) {
	store, ok := history.(regapi.ResolutionHistory)
	if !ok {
		return regapi.StateMetadata{}, nil
	}
	resolution, err := store.GetDependencyResolution(version)
	if errors.Is(err, regapi.ErrDependencyResolutionNotFound) {
		return regapi.StateMetadata{}, nil
	}
	if err != nil {
		return regapi.StateMetadata{}, err
	}
	return regapi.StateMetadata{Resolution: resolution.Canonical()}, nil
}

// checkHistory checks if the first argument is a History userdata
func checkHistory(l *lua.LState) *History {
	ud := l.CheckUserData(1)
	if history, ok := ud.Value.(*History); ok {
		return history
	}
	l.ArgError(1, "history expected")
	return nil
}
