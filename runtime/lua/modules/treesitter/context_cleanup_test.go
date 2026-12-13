// SPDX-License-Identifier: MPL-2.0

//go:build treesitter

package treesitter

import (
	"testing"

	"github.com/stretchr/testify/require"
	lua "github.com/wippyai/go-lua"
)

func TestNativeObjectsWithoutContext(t *testing.T) {
	l := lua.NewState()
	defer l.Close()
	module, _ := Module.Build()
	l.SetGlobal(Module.Name, module)
	require.NoError(t, l.DoString(`
		tree = assert(treesitter.parse("lua", "return 1"))
		cursor = assert(tree:walk())
	`))
	tree := l.GetGlobal("tree").(*lua.LUserData)
	cursor := l.GetGlobal("cursor").(*lua.LUserData)
	defer tree.Value.(*TreeWrapper).Close()
	defer cursor.Value.(*CursorWrapper).Close()
	l.RemoveContext()

	for _, tc := range []struct {
		name string
		call lua.LGFunction
		args []lua.LValue
	}{
		{"parser", newParser, nil},
		{"query", newQuery, []lua.LValue{lua.LString("lua"), lua.LString("(identifier)")}},
		{"tree copy", treeCopy, []lua.LValue{tree}},
		{"tree walk", treeWalk, []lua.LValue{tree}},
		{"cursor copy", cursorCopy, []lua.LValue{cursor}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l.SetTop(0)
			for _, arg := range tc.args {
				l.Push(arg)
			}
			require.Equal(t, 2, tc.call(l))
			require.Equal(t, lua.LNil, l.Get(-2))
			err := l.Get(-1).(*lua.Error)
			require.Equal(t, lua.Internal, err.Kind())
			require.Contains(t, err.Error(), "no context found")
		})
	}

	// Query syntax errors still take precedence over the missing context.
	l.SetTop(0)
	l.Push(lua.LString("lua"))
	l.Push(lua.LString("("))
	require.Equal(t, 2, newQuery(l))
	require.Equal(t, lua.LNil, l.Get(-2))
	require.Equal(t, lua.Invalid, l.Get(-1).(*lua.Error).Kind())
}
