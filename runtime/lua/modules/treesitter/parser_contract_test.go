// SPDX-License-Identifier: MPL-2.0

//go:build treesitter

package treesitter

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	lua "github.com/wippyai/go-lua"
	"github.com/wippyai/go-lua/types/io"
	"github.com/wippyai/go-lua/types/typ"
	"github.com/wippyai/runtime/runtime/lua/code"
)

func TestParserContracts(t *testing.T) {
	for name, src := range map[string]string{
		"language": `
 local n,e=p:get_language()
 assert(n==nil and e:kind()=="Invalid")
 local ok,err=p:set_language("py")
 assert(ok and not err and p:get_language()=="python")
 ok,err=p:set_language("unknown")
 assert(not ok and err:kind()=="Invalid" and p:get_language()=="python")
 `,
		"roundtrip": `
 assert(p:set_language("lua"))
 assert(p:set_ranges({r}))
 local tree=assert(p:parse(src))
 local ranges=tree:included_ranges()
 assert(#ranges==1 and ranges[1].start_point.row==1)
 assert(p:set_ranges(ranges))
 p:reset()
 local next_tree=assert(p:parse(src))
 assert(next_tree:root_node():text()=="local x = 1")
 assert(p:set_ranges({}))
 local whole=assert(p:parse("return 1"))
 assert(whole:root_node():start_byte()==0)
 whole:close()
 next_tree:close()
 tree:close()
 `,
		"shape": `
 assert(p:set_language("lua"))
 assert(p:set_ranges({r}))
 for _,bad in ipairs({{false},{[2]=r},{named=r},{r,false},{r,r},{ {} }}) do
  local ok,e=p:set_ranges(bad)
  assert(ok==false and e:kind()=="Invalid" and not e:retryable())
 end
 local tree=assert(p:parse(src))
 assert(tree:root_node():start_byte()==4)
 tree:close()
 `,
		"coordinates": `
 for _,v in ipairs({-1,0.5,4294967296,"4"}) do
   r.start_byte=v
   local ok,e=p:set_ranges({r})
   assert(ok==false and e:kind()=="Invalid")
 end
 r.start_byte=4
 r.end_row=0
 assert(p:set_ranges({r})==false)
 r.end_row=1
 r.start_point={row=0,column=0}
 assert(p:set_ranges({r})==false)
 `,
	} {
		t.Run(name, func(t *testing.T) {
			l := lua.NewState()
			defer l.Close()
			l.SetContext(context.Background())
			tbl, _ := Module.Build()
			l.SetGlobal(Module.Name, tbl)
			require.NoError(t, l.DoString(`
 local p=assert(treesitter.parser())
 local src="###\nlocal x = 1\n###"
 local r={start_byte=4,end_byte=15,start_row=1,start_col=0,end_row=1,end_col=11}
 `+src+`
 p:close()
 `))
		})
	}
}

func TestParserMethodResultTypes(t *testing.T) {
	want := map[string]typ.Type{"set_language": typ.Boolean, "get_language": typ.NewOptional(typ.String), "set_ranges": typ.Boolean}
	for _, m := range parserType.(*typ.Interface).Methods {
		if first, ok := want[m.Name]; ok {
			require.Len(t, m.Type.Returns, 2, m.Name)
			require.True(t, typ.TypeEquals(first, m.Type.Returns[0]), m.Name)
			require.Equal(t, typ.NewOptional(typ.LuaError), m.Type.Returns[1])
			delete(want, m.Name)
		}
	}
	require.Empty(t, want)
}

func TestParserRequiresContext(t *testing.T) {
	l := lua.NewState()
	l.RemoveContext()
	defer l.Close()
	require.Equal(t, 2, newParser(l))
	require.Equal(t, lua.LNil, l.Get(-2))
	err, ok := l.Get(-1).(*lua.Error)
	require.True(t, ok)
	require.Equal(t, lua.Internal, err.Kind())
}

func TestParserResultErrorGuards(t *testing.T) {
	config := code.DefaultTypeCheckConfig()
	config.Enabled = true
	config.SkipUntyped = false
	checker := code.NewTypeChecker(config, nil)
	const setup = `local ts = require("treesitter")
local p, err = ts.parser()
`
	for _, tc := range []struct {
		name           string
		source         string
		wantDiagnostic bool
	}{
		{"unchecked parser", "return p:get_language()", true},
		{"unchecked language", `if err then return nil, err end
local name = p:get_language()
local checked: string = name
return checked`, true},
		{"guarded results", `if err then return nil, err end
local name, language_err = p:get_language()
if language_err then return nil, language_err end
local checked: string = name
return checked`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, diagnostics, err := checker.Check(setup+tc.source, "parser.lua", map[string]*io.Manifest{"treesitter": ModuleTypes()})
			require.NoError(t, err)
			require.Equal(t, tc.wantDiagnostic, code.HasErrors(diagnostics), "%v", diagnostics)
		})
	}
}
