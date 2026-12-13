// SPDX-License-Identifier: MPL-2.0

//go:build treesitter

package treesitter

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	lua "github.com/wippyai/go-lua"
)

func TestQueryStringCount(t *testing.T) {
	l := lua.NewState()
	defer l.Close()
	l.SetContext(context.Background())
	tbl, _ := Module.Build()
	l.SetGlobal(Module.Name, tbl)
	require.NoError(t, l.DoString(`
 local function check(pattern,expected)
   local q=assert(treesitter.query("lua",pattern))
   assert(q:string_count()==expected,pattern)
   q:disable_pattern(0)
   assert(q:string_count()==expected,pattern)
   q:close()
 end
 check('(identifier) @id',0)
 check('((identifier) @id (#eq? @id "cat"))',2)
 check('((identifier) @a (#eq? @a "cat")) ((identifier) @b (#eq? @b "cat"))',2)
 check('((identifier) @id (#any-of? @id "cat" "dog") (#not-match? @id "dog"))',4)
 check('((identifier) @id (#set! role "label") (#is? role "label") (#is-not? hidden))',6)
 check('((identifier) @id (#any-not-eq? @id @id) (#any-match? @id "cat"))',3)
 `))
}

func TestQueryPatternIndices(t *testing.T) {
	l := lua.NewState()
	defer l.Close()
	l.SetContext(context.Background())
	tbl, _ := Module.Build()
	l.SetGlobal(Module.Name, tbl)
	require.NoError(t, l.DoString(`
 local q=assert(treesitter.query("lua","(identifier) @id"))
 for _,i in ipairs({-1,0.5,1}) do
  assert(not pcall(function() q:get_text_predicates(i) end))
  assert(not pcall(function() q:disable_pattern(i) end))
 end
 assert(q:capture_quantifier(0,0)==3)
 assert(q:capture_name_for_id(0)=="id")
 for _,id in ipairs({0.5,-0.5,-1,1,math.huge,-math.huge,0/0}) do
  assert(q:capture_name_for_id(id)==nil, "unexpected capture name for "..tostring(id))
  assert(q:capture_quantifier(0,id)==nil, "unexpected quantifier for "..tostring(id))
 end
 assert(q:capture_index_for_name("unknown")==nil)
 q:close()
 assert(not pcall(function() q:string_count() end))
 `))
}
