// SPDX-License-Identifier: MPL-2.0

// Package io provides terminal IO operations for Lua scripts.
package io

import (
	"io"

	lua "github.com/wippyai/go-lua"
	luaapi "github.com/wippyai/runtime/api/runtime/lua"
	"github.com/wippyai/runtime/api/service/terminal"
)

// Module is the io module definition.
var Module = &luaapi.ModuleDef{
	Name:        "io",
	Description: "Terminal IO operations (stdin, stdout, stderr)",
	Class:       []string{luaapi.ClassIO, luaapi.ClassNondeterministic},
	Build:       buildModule,
	Types:       ModuleTypes,
}

func buildModule() (*lua.LTable, []luaapi.YieldType) {
	mod := lua.CreateTable(0, 8)

	mod.RawSetString("write", lua.LGoFunc(ioWrite))
	mod.RawSetString("print", lua.LGoFunc(ioPrint))
	mod.RawSetString("eprint", lua.LGoFunc(ioEprint))
	mod.RawSetString("read", lua.LGoFunc(ioReadYielding))
	mod.RawSetString("readline", lua.LGoFunc(ioReadlineYielding))
	mod.RawSetString("raw", lua.LGoFunc(ioRaw))
	mod.RawSetString("flush", lua.LGoFunc(ioFlush))
	mod.RawSetString("args", lua.LGoFunc(ioArgs))

	mod.Immutable = true
	return mod, yieldTypes
}

// ioWrite writes strings to stdout without newline.
// io.write(str1, str2, ...)
func ioWrite(l *lua.LState) int {
	tc := terminal.GetTerminalContext(l.Context())
	if tc == nil || tc.Stdout == nil {
		l.Push(lua.LNil)
		l.Push(lua.NewLuaError(l, "no terminal context").
			WithKind(lua.Unavailable).
			WithRetryable(false))
		return 2
	}

	n := l.GetTop()
	for i := 1; i <= n; i++ {
		s := l.ToString(i)
		err := writeOutput(tc.Stdout, s)
		if err != nil {
			return outputError(l, "write stdout", err)
		}
	}

	l.Push(lua.LTrue)
	return 1
}

// ioPrint writes strings to stdout with tabs between and newline at end.
// io.print(val1, val2, ...)
func ioPrint(l *lua.LState) int {
	tc := terminal.GetTerminalContext(l.Context())
	if tc == nil || tc.Stdout == nil {
		l.Push(lua.LNil)
		l.Push(lua.NewLuaError(l, "no terminal context").
			WithKind(lua.Unavailable).
			WithRetryable(false))
		return 2
	}

	return printLine(l, tc.Stdout, "write stdout")
}

// ioEprint writes strings to stderr with newline.
// io.eprint(val1, val2, ...)
func ioEprint(l *lua.LState) int {
	tc := terminal.GetTerminalContext(l.Context())
	if tc == nil || tc.Stderr == nil {
		l.Push(lua.LNil)
		l.Push(lua.NewLuaError(l, "no terminal context").
			WithKind(lua.Unavailable).
			WithRetryable(false))
		return 2
	}

	return printLine(l, tc.Stderr, "write stderr")
}

func printLine(l *lua.LState, out io.Writer, operation string) int {
	for i := 1; i <= l.GetTop(); i++ {
		if i > 1 {
			if err := writeOutput(out, "\t"); err != nil {
				return outputError(l, operation, err)
			}
		}
		value := l.ToStringMeta(l.Get(i)).String()
		if err := writeOutput(out, value); err != nil {
			return outputError(l, operation, err)
		}
	}
	if err := writeOutput(out, "\n"); err != nil {
		return outputError(l, operation, err)
	}
	l.Push(lua.LTrue)
	return 1
}

func writeOutput(out io.Writer, s string) error {
	n, err := out.Write([]byte(s))
	if err == nil && n != len(s) {
		return io.ErrShortWrite
	}
	return err
}

func outputError(l *lua.LState, operation string, err error) int {
	l.Push(lua.LNil)
	l.Push(lua.WrapErrorWithLua(l, err, operation).WithKind(lua.Internal))
	return 2
}

// Flush flushes stdout if it supports flushing.
// io.flush() -> bool, err
func ioFlush(l *lua.LState) int {
	tc := terminal.GetTerminalContext(l.Context())
	if tc == nil || tc.Stdout == nil {
		l.Push(lua.LNil)
		l.Push(lua.NewLuaError(l, "no terminal context").
			WithKind(lua.Unavailable).
			WithRetryable(false))
		return 2
	}

	// Flush a buffered stdout. Sync is not a flush: the process stdout is an
	// unbuffered os.File, where Sync writes a regular file to the disk and
	// fails on a terminal or a pipe.
	if flusher, ok := tc.Stdout.(interface{ Flush() error }); ok {
		if err := flusher.Flush(); err != nil {
			l.Push(lua.LNil)
			l.Push(lua.WrapErrorWithLua(l, err, "flush stdout").
				WithKind(lua.Internal))
			return 2
		}
	}

	l.Push(lua.LTrue)
	return 1
}

// ioArgs returns command line arguments as a Lua table.
// io.args() -> table
func ioArgs(l *lua.LState) int {
	tc := terminal.GetTerminalContext(l.Context())
	if tc == nil {
		l.Push(lua.CreateTable(0, 0))
		return 1
	}

	t := lua.CreateTable(len(tc.Args), 0)
	for i, arg := range tc.Args {
		t.RawSetInt(i+1, lua.LString(arg))
	}

	l.Push(t)
	return 1
}
