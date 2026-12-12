// SPDX-License-Identifier: MPL-2.0

// Package archive exposes zip/tar archive reading and writing to Lua with
// bounded memory: archives are never loaded into RAM nor extracted to disk.
package archive

import (
	"io"
	"math"
	"os"

	lua "github.com/wippyai/go-lua"
	archiveapi "github.com/wippyai/runtime/api/archive"
	luaapi "github.com/wippyai/runtime/api/runtime/lua"
	sysarchive "github.com/wippyai/runtime/system/archive"

	"github.com/wippyai/runtime/runtime/lua/engine/value"
	fsmod "github.com/wippyai/runtime/runtime/lua/modules/fs"
	"github.com/wippyai/runtime/runtime/security"
)

const (
	readerTypeName = "archive.Reader"
	walkerTypeName = "archive.Walker"
	writerTypeName = "archive.Writer"
)

var (
	readerMetatable *lua.LTable
	walkerMetatable *lua.LTable
	writerMetatable *lua.LTable
)

func init() {
	readerMetatable = value.RegisterTypeMethods(nil, readerTypeName,
		map[string]lua.LGoFunc{"__tostring": readerToString}, readerMethods)
	walkerMetatable = value.RegisterTypeMethods(nil, walkerTypeName,
		map[string]lua.LGoFunc{"__tostring": walkerToString}, walkerMethods)
	writerMetatable = value.RegisterTypeMethods(nil, writerTypeName,
		map[string]lua.LGoFunc{"__tostring": writerToString}, writerMethods)
}

// Module is the archive module definition.
var Module = &luaapi.ModuleDef{
	Name:        "archive",
	Description: "Read and write zip/tar archives with bounded memory",
	Class:       []string{luaapi.ClassEncoding, luaapi.ClassIO, luaapi.ClassNondeterministic},
	Build: func() (*lua.LTable, []luaapi.YieldType) {
		mod := lua.CreateTable(0, 4)
		mod.RawSetString("open", lua.LGoFunc(archiveOpen))
		mod.RawSetString("scan", lua.LGoFunc(archiveScan))
		mod.RawSetString("create", lua.LGoFunc(archiveCreate))
		mod.RawSetString("formats", lua.LGoFunc(archiveFormats))
		mod.Immutable = true
		return mod, nil
	},
	Types: ModuleTypes,
}

func invalidError(l *lua.LState, msg string) int {
	l.Push(lua.LNil)
	l.Push(lua.NewLuaError(l, msg).WithKind(lua.Invalid).WithRetryable(false))
	return 2
}

func unavailableError(l *lua.LState, msg string) int {
	l.Push(lua.LNil)
	l.Push(lua.NewLuaError(l, msg).WithKind(lua.Unavailable).WithRetryable(false))
	return 2
}

func permissionError(l *lua.LState, msg string) int {
	l.Push(lua.LNil)
	l.Push(lua.NewLuaError(l, msg).WithKind(lua.PermissionDenied).WithRetryable(false))
	return 2
}

func notFoundError(l *lua.LState, msg string) int {
	l.Push(lua.LNil)
	l.Push(lua.NewLuaError(l, msg).WithKind(lua.NotFound).WithRetryable(false))
	return 2
}

func internalError(l *lua.LState, err error, ctx string) int {
	l.Push(lua.LNil)
	l.Push(lua.WrapErrorWithLua(l, err, ctx).WithKind(lua.Internal).WithRetryable(false))
	return 2
}

func archiveFormats(l *lua.LState) int {
	names := archiveapi.List()
	t := l.CreateTable(len(names), 0)
	for i, n := range names {
		t.RawSetInt(i+1, lua.LString(n))
	}
	l.Push(t)
	return 1
}

// Check constructor options before acquiring a source or truncating a file.
// The filesystem overload takes a path before the options table.
func parseOptions(l *lua.LState, idx int) (archiveapi.Options, int) {
	var o archiveapi.Options
	if idx > l.GetTop() || l.Get(idx) == lua.LNil {
		return o, 0
	}
	t, ok := l.Get(idx).(*lua.LTable)
	if !ok {
		return o, invalidError(l, "archive options must be a table")
	}
	for k, v := t.Next(lua.LNil); k != lua.LNil; k, v = t.Next(k) {
		key, ok := k.(lua.LString)
		if !ok {
			return o, invalidError(l, "archive option names must be strings")
		}
		if key == "format" {
			format, ok := v.(lua.LString)
			if !ok {
				return o, invalidError(l, "format must be a string")
			}
			o.Format = string(format)
			continue
		}
		n, ok := nonnegativeLimit(v)
		if !ok {
			return o, invalidError(l, string(key)+" must be a nonnegative integer in range")
		}
		switch key {
		case "max_entries", "buffer_bytes":
			if n > math.MaxInt {
				return o, invalidError(l, string(key)+" out of range")
			}
			if key == "max_entries" {
				o.MaxEntries = int(n)
			} else {
				o.BufferBytes = int(n)
			}
		case "max_total_bytes":
			o.MaxTotalBytes = n
		case "max_file_bytes":
			o.MaxFileBytes = n
		case "max_inline_bytes":
			// read probes one byte past the limit.
			if n == math.MaxInt64 {
				return o, invalidError(l, "max_inline_bytes out of range")
			}
			o.MaxInlineBytes = n
		default:
			return o, invalidError(l, "unknown archive option "+string(key))
		}
	}
	return o, 0
}

func nonnegativeLimit(v lua.LValue) (int64, bool) {
	switch n := v.(type) {
	case lua.LInteger:
		return int64(n), n >= 0
	case lua.LNumber:
		if n >= 0 && n < 1<<63 && math.Trunc(float64(n)) == float64(n) {
			return int64(n), true
		}
	}
	return 0, false
}

func constructorArgs(l *lua.LState) (string, archiveapi.Options, int) {
	if ud, ok := l.Get(1).(*lua.LUserData); ok {
		if _, ok := ud.Value.(*fsmod.FS); ok {
			name := l.CheckString(2)
			o, code := parseOptions(l, 3)
			return name, o, code
		}
	}
	o, code := parseOptions(l, 2)
	return "", o, code
}

func bufferSize(o archiveapi.Options) int {
	if o.BufferBytes > 0 {
		return o.BufferBytes
	}
	return sysarchive.DefaultBufferBytes
}

func maxTotalBytes(o archiveapi.Options) int64 {
	if o.MaxTotalBytes > 0 {
		return o.MaxTotalBytes
	}
	return sysarchive.DefaultMaxTotalBytes
}

type externalReaderAt interface {
	io.ReaderAt
	Size() int64
}

// seekableSource resolves arg1..argN into a random-access source for open().
// Returns the ReaderAt, total size, a name for sniffing, and a closer.
func seekableSource(l *lua.LState, path string) (ra io.ReaderAt, size int64, name string, closer io.Closer, errCode int) {
	switch v := l.Get(1).(type) {
	case lua.LString:
		data := []byte(string(v))
		return newBytesReaderAt(data), int64(len(data)), "", nil, 0
	case *lua.LUserData:
		switch h := v.Value.(type) {
		case *fsmod.FS:
			resolved, err := h.Resolve(path)
			if err != nil {
				return nil, 0, "", nil, internalError(l, err, "resolve path")
			}
			f, err := h.Backend().OpenFile(resolved, os.O_RDONLY, 0)
			if err != nil {
				return nil, 0, "", nil, internalError(l, err, "open source")
			}
			ra, ok := any(f).(io.ReaderAt)
			if !ok {
				_ = f.Close()
				return nil, 0, "", nil, unavailableError(l, "source filesystem is not seekable")
			}
			info, err := f.Stat()
			if err != nil {
				_ = f.Close()
				return nil, 0, "", nil, internalError(l, err, "stat source")
			}
			return ra, info.Size(), path, f, 0
		case *fsmod.File:
			f := h.Backend()
			ra, ok := any(f).(io.ReaderAt)
			if !ok {
				return nil, 0, "", nil, unavailableError(l, "source file is not seekable")
			}
			info, err := f.Stat()
			if err != nil {
				return nil, 0, "", nil, internalError(l, err, "stat source")
			}
			return ra, info.Size(), "", nil, 0
		default:
			if ext, ok := h.(externalReaderAt); ok {
				name := ""
				if named, nok := h.(interface{ Name() string }); nok {
					name = named.Name()
				}
				return ext, ext.Size(), name, nil, 0
			}
		}
	}
	return nil, 0, "", nil, invalidError(l, "source must be an fs handle, an fs file, bytes, or a random-access reader")
}

func resolveCodec(l *lua.LState, ra io.ReaderAt, name string, o archiveapi.Options) (archiveapi.Codec, int) {
	header := make([]byte, 512)
	n, _ := ra.ReadAt(header, 0)
	c, ok := archiveapi.Resolve(o.Format, name, header[:n])
	if !ok {
		return nil, invalidError(l, "unknown archive format (set opts.format)")
	}
	return c, 0
}

func archiveOpen(l *lua.LState) int {
	ctx := l.Context()
	if !security.IsAllowed(ctx, "archive.read", "", nil) {
		return permissionError(l, "not allowed to read archives")
	}

	path, o, code := constructorArgs(l)
	if code != 0 {
		return code
	}
	ra, size, name, closer, code := seekableSource(l, path)
	if code != 0 {
		return code
	}

	c, code := resolveCodec(l, ra, name, o)
	if code != 0 {
		if closer != nil {
			_ = closer.Close()
		}
		return code
	}
	rc, ok := c.(archiveapi.RandomReadable)
	if !ok {
		if closer != nil {
			_ = closer.Close()
		}
		return unavailableError(l, "format "+c.Name()+" has no random access; use archive.scan")
	}

	reader, err := rc.OpenRandom(ra, size, o)
	if err != nil {
		if closer != nil {
			_ = closer.Close()
		}
		return internalError(l, err, "open archive")
	}

	pushReader(l, newLuaReader(ctx, reader, closer, o))
	l.Push(lua.LNil)
	return 2
}

func sysarchiveInline() int64 { return sysarchive.DefaultMaxInlineBytes }

func sysarchiveSanitize(name string) (string, bool) { return sysarchive.SanitizeEntryName(name) }
