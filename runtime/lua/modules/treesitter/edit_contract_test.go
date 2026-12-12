// SPDX-License-Identifier: MPL-2.0

//go:build treesitter

package treesitter

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	lua "github.com/wippyai/go-lua"
	"github.com/wippyai/go-lua/types/typ"
)

func TestEditCoordinateContract(t *testing.T) {
	l := lua.NewState()
	defer l.Close()
	l.SetContext(context.Background())
	tbl, _ := Module.Build()
	l.SetGlobal(Module.Name, tbl)
	require.NoError(t, l.DoString(`
 local tree=assert(treesitter.parse("lua","return 1"))
 local edit={start_byte=7, old_end_byte=8, new_end_byte=9,
 start_row=0,start_column=7,old_end_row=0,old_end_column=8,new_end_row=0,new_end_column=9}
 local function reject(key,value)
   local orig=edit[key]
   edit[key]=value
   local ok,e=tree:edit(edit)
   assert(ok==false and e:kind()=="Invalid" and not e:retryable(),key)
   assert(tree:root_node():end_byte()==8)
   edit[key]=orig
 end
 reject("new_end_byte",6)
 reject("new_end_column",6)
 reject("old_end_column",8.5)
 reject("start_byte",7.5)
 reject("new_end_byte",4294967296)
 edit.old_end_row=1
 reject("old_end_column",-1)
 edit.old_end_row=0
 assert(tree:edit(edit))
 assert(tree:root_node():end_byte()==9)
 tree:close()
 `))
}

// Compare both directions of a multiline UTF-8 replacement to fresh parses.
func TestIncrementalEditMatchesFreshParse(t *testing.T) {
	l := lua.NewState()
	defer l.Close()
	l.SetContext(context.Background())
	tbl, _ := Module.Build()
	l.SetGlobal(Module.Name, tbl)
	require.NoError(t, l.DoString(`
		local parser = assert(treesitter.parser())
		assert(parser:set_language("lua"))
		local original = "return 1"
		local updated = 'return "é"\n'
		local tree = assert(parser:parse(original))

		local function replace(source, old_byte, old_row, old_col, new_byte, new_row, new_col)
			assert(tree:edit({
				start_byte = 7, start_row = 0, start_column = 7,
				old_end_byte = old_byte, old_end_row = old_row, old_end_column = old_col,
				new_end_byte = new_byte, new_end_row = new_row, new_end_column = new_col,
			}))
			local next_tree = assert(parser:parse(source, tree))
			local fresh = assert(treesitter.parse("lua", source))
			local root = next_tree:root_node()
			assert(root:to_sexp() == fresh:root_node():to_sexp())
			assert(root:text() == source)
			tree:close()
			fresh:close()
			tree = next_tree
		end

		replace(updated, #original, 0, #original, #updated, 1, 0)
		replace(original, #updated, 1, 0, #original, 0, #original)
		tree:close()
		parser:close()
	`))
}

func TestTreeAndCursorResults(t *testing.T) {
	for _, tc := range []struct {
		owner   typ.Type
		name    string
		returns []typ.Type
	}{
		{treeType, "edit", []typ.Type{typ.Boolean, typ.NewOptional(typ.LuaError)}},
		{cursorType, "goto_first_child_for_point", []typ.Type{typ.NewOptional(typ.Number)}},
		{cursorType, "goto_first_child_for_byte", []typ.Type{typ.NewOptional(typ.Number)}},
		{cursorType, "current_field_name", []typ.Type{typ.NewOptional(typ.String)}},
		{nodeType, "field_name_for_child", []typ.Type{typ.NewOptional(typ.String)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, method := range tc.owner.(*typ.Interface).Methods {
				if method.Name == tc.name {
					require.Equal(t, tc.returns, method.Type.Returns)
					return
				}
			}
			t.Fatalf("missing %s", tc.name)
		})
	}
}
