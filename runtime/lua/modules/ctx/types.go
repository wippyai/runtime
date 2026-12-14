// SPDX-License-Identifier: MPL-2.0

package ctx

import (
	"github.com/wippyai/go-lua/types/io"
	"github.com/wippyai/go-lua/types/typ"
)

// ModuleTypes returns the type manifest for the ctx module.
func ModuleTypes() *io.Manifest {
	m := io.NewManifest("ctx")

	key := typ.NewUnion(typ.String, typ.Number, typ.LuaError)
	// A running Lua entry has an execution context even when it has no values.
	// Keep direct map reads valid while describing errors for detached states.
	values := typ.NewMap(typ.String, typ.Any)
	moduleType := typ.NewInterface("ctx", []typ.Method{
		{Name: "get", Type: typ.Func().Param("key", key).Returns(typ.Any, typ.NewOptional(typ.LuaError)).Build()},
		{Name: "all", Type: typ.Func().Returns(values, typ.NewOptional(typ.LuaError)).Build()},
	})

	m.SetExport(moduleType)
	return m
}
