// SPDX-License-Identifier: MPL-2.0

package evalhost

import (
	"unsafe"

	lua "github.com/wippyai/go-lua"
)

// cacheBytes estimates retained storage once on insertion. The compiler
// produces a tree with one shared type manifest. Execution state, allocator
// rounding and lazily decoded types are outside this estimate.
func (p *Program) cacheBytes() uint64 {
	// Include the key, list node and bookkeeping alongside the program.
	size := uint64(256+len(p.method)+cap(p.proto.TypeInfo)) + sliceBytes(p.modules)
	for _, name := range p.modules {
		size += uint64(len(name))
	}
	return size + protoBytes(p.proto)
}

func sliceBytes[T any](s []T) uint64 {
	var v T
	return uint64(cap(s)) * uint64(unsafe.Sizeof(v))
}

func protoBytes(p *lua.FunctionProto) uint64 {
	size := uint64(unsafe.Sizeof(*p)) + sliceBytes(p.Code) + sliceBytes(p.FunctionPrototypes) +
		sliceBytes(p.DbgSourcePositions) + sliceBytes(p.DbgLocals) + sliceBytes(p.DbgCalls) + sliceBytes(p.DbgUpvalues)
	// The VM also maintains a private string slice parallel to Constants.
	size += sliceBytes(p.Constants) + uint64(cap(p.Constants))*uint64(unsafe.Sizeof(""))
	for _, v := range p.Constants {
		if s, ok := v.(lua.LString); ok {
			size += uint64(len(s)) + uint64(unsafe.Sizeof(""))
		}
	}
	for _, local := range p.DbgLocals {
		size += uint64(unsafe.Sizeof(*local)) + uint64(len(local.Name))
	}
	for _, call := range p.DbgCalls {
		size += uint64(len(call.Name))
	}
	for _, name := range p.DbgUpvalues {
		size += uint64(len(name))
	}
	for _, child := range p.FunctionPrototypes {
		size += protoBytes(child)
	}
	return size
}
