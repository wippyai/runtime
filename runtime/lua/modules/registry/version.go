// SPDX-License-Identifier: MPL-2.0

package registry

import (
	lua "github.com/wippyai/go-lua"
	"github.com/wippyai/runtime/api/registry"
	"github.com/wippyai/runtime/runtime/lua/engine/value"
)

// versionID returns the ID of a version
func versionID(l *lua.LState) int {
	ud := l.CheckUserData(1)
	version, ok := ud.Value.(registry.Version)
	if !ok {
		l.ArgError(1, "version expected")
		return 0
	}

	id := uint64(version.ID())
	if id >= 1<<53 && id <= 1<<63-1 {
		l.Push(lua.LInteger(id))
	} else {
		l.Push(lua.LNumber(id))
	}
	return 1
}

// versionPrevious returns the previous version
func versionPrevious(l *lua.LState) int {
	ud := l.CheckUserData(1)
	version, ok := ud.Value.(registry.Version)
	if !ok {
		l.ArgError(1, "version expected")
		return 0
	}

	prev := version.Previous()
	if prev == nil {
		l.Push(lua.LNil)
		return 1
	}

	value.PushTypedUserData(l, prev, typeVersion)
	return 1
}

// versionString returns a string representation of the version
func versionString(l *lua.LState) int {
	ud := l.CheckUserData(1)
	version, ok := ud.Value.(registry.Version)
	if !ok {
		l.ArgError(1, "version expected")
		return 0
	}

	l.Push(lua.LString(version.String()))
	return 1
}

// versionNext returns the next version
func versionNext(l *lua.LState) int {
	ud := l.CheckUserData(1)
	version, ok := ud.Value.(registry.Version)
	if !ok {
		l.ArgError(1, "version expected")
		return 0
	}

	next := version.Next()
	if next == nil {
		l.Push(lua.LNil)
		return 1
	}

	value.PushTypedUserData(l, next, typeVersion)
	return 1
}
