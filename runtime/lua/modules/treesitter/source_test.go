// SPDX-License-Identifier: MPL-2.0

//go:build treesitter

package treesitter

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	lua "github.com/wippyai/go-lua"
	"github.com/wippyai/go-lua/types/io"
	"github.com/wippyai/runtime/runtime/lua/code"
)

func TestNodeSourceIdentity(t *testing.T) {
	for name, src := range map[string]string{
		"offset": `
 local root=a:root_node_with_offset(6,{row=2,column=0})
 assert(root:start_byte()==6 and root:end_byte()==6+#first)
 assert(root:text()==first)
 assert(root:text("aa\nbb\n"..first)==first)
 assert(root:named_child(0):text()==first)
 assert(root:child(0):child(0):text()=="local")
 local short,e=root:text(first)
 assert(short==nil and e:kind()=="Invalid")
 `,
		"cursor": `
 local cur=a:walk()
 cur:reset(b:root_node())
 assert(cur:current_node():text()==second)
 local other=a:walk()
 cur:reset_to(other)
 assert(cur:current_node():text()==first)
 other:close()
 local ok,err=pcall(function() cur:reset_to(other) end)
 assert(not ok and tostring(err):find("TreeCursor is closed",1,true))
 assert(cur:current_node():text()==first)
 cur:reset(b:root_node_with_offset(6,{row=2,column=0}))
 local copy=cur:copy()
 assert(copy:current_node():text()==second)
 copy:close()
 cur:close()
 `,
		"query": `
 local q=assert(treesitter.query("lua","(identifier) @id"))
 local cap=q:captures(a:root_node(),first)[1]
 local match=q:matches(a:root_node(),first)[1].captures[1]
 assert(q:captures(b:root_node(),second)[1].text=="beta")
 assert(cap.text=="alfa" and cap.node:text()=="alfa")
 assert(match.node:text()=="alfa")
 local filtered = assert(treesitter.query("lua", '((identifier) @id (#eq? @id "alfa"))'))
 assert(#filtered:matches(a:root_node(),first)==1 and #filtered:captures(a:root_node(),first)==1)
 assert(#filtered:matches(b:root_node(),second)==0 and #filtered:captures(b:root_node(),second)==0)
 filtered:close()
 q:close()
 `,
	} {
		t.Run(name, func(t *testing.T) {
			l := lua.NewState()
			defer l.Close()
			l.SetContext(context.Background())
			tbl, _ := Module.Build()
			l.SetGlobal(Module.Name, tbl)
			require.NoError(t, l.DoString(`
 local first,second="local alfa = 1","local beta = 2"
 local a=assert(treesitter.parse("lua",first))
 local b=assert(treesitter.parse("lua",second))
 `+src+`
 a:close()
 b:close()
 `))
		})
	}
}

func TestClosedHandlesReleaseSource(t *testing.T) {
	for _, storeClose := range []bool{false, true} {
		ctx, cleanup := setupLeakCtx(t)
		l := lua.NewState()
		l.SetContext(ctx)
		tbl, _ := Module.Build()
		l.SetGlobal(Module.Name, tbl)
		require.NoError(t, l.DoString(`
			tree = assert(treesitter.parse("lua", "local a=1"))
			cursor = tree:walk()
		`))
		tree := l.GetGlobal("tree").(*lua.LUserData).Value.(*TreeWrapper)
		cursor := l.GetGlobal("cursor").(*lua.LUserData).Value.(*CursorWrapper)
		if storeClose {
			cleanup()
		} else {
			cursor.Close()
			tree.Close()
		}
		assert.Empty(t, tree.source)
		assert.Nil(t, cursor.source.text)
		if !storeClose {
			cleanup()
		}
		l.Close()
	}
}

func TestNodeTextErrorGuard(t *testing.T) {
	config := code.DefaultTypeCheckConfig()
	config.Enabled = true
	config.SkipUntyped = false
	checker := code.NewTypeChecker(config, nil)
	const setup = `local ts = require("treesitter")
local tree = assert(ts.parse("lua", "return 1"))
local text, err = tree:root_node():text("")
`
	for _, tc := range []struct {
		name           string
		guard          string
		wantDiagnostic bool
	}{
		{"unchecked", "", true},
		{"guarded", "if err then return nil, err end", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := setup + tc.guard + "\nlocal result: string = text\nreturn result"
			_, diagnostics, err := checker.Check(source, "node.lua", map[string]*io.Manifest{"treesitter": ModuleTypes()})
			require.NoError(t, err)
			require.Equal(t, tc.wantDiagnostic, code.HasErrors(diagnostics), "%v", diagnostics)
		})
	}
}
