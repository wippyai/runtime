// SPDX-License-Identifier: MPL-2.0

//go:build treesitter

package treesitter

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	lua "github.com/wippyai/go-lua"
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
 cur:reset(b:root_node_with_offset(6,{row=2,column=0}))
 local copy=cur:copy()
 assert(copy:current_node():text()==second)
 copy:close()
 cur:close()
 other:close()
 `,
		"query": `
 local q=assert(treesitter.query("lua","(identifier) @id"))
 local cap=q:captures(a:root_node(),first)[1]
 local match=q:matches(a:root_node(),first)[1].captures[1]
 assert(q:captures(b:root_node(),second)[1].text=="beta")
 assert(cap.text=="alfa" and cap.node:text()=="alfa")
 assert(match.node:text()=="alfa")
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
