// SPDX-License-Identifier: MPL-2.0

package text

import (
	"testing"

	lua "github.com/wippyai/go-lua"
)

func checkTextResult(t *testing.T, source string) {
	t.Helper()
	l := lua.NewState()
	defer l.Close()
	module, _ := Module.Build()
	l.SetGlobal(Module.Name, module)
	if err := l.DoString(source); err != nil {
		t.Fatal(err)
	}
}

func TestFindStringPreservesEmptyMatch(t *testing.T) {
	checkTextResult(t, `
		local re = assert(text.regexp.compile("$"))
		assert(re:find_string("é") == "")
		assert(re:find_string("") == "")
		local span = re:find_string_index("é")
		assert(span[1] == 3 and span[2] == 2)
		assert(assert(text.regexp.compile("x")):find_string("é") == nil)
	`)
}

func TestMalformedPatchDoesNotReportSuccessOrApplySubset(t *testing.T) {
	checkTextResult(t, `
		local diff = assert(text.diff.new())
		local patches = assert(diff:patch_make("old", "new"))
		local result, ok = diff:patch_apply(patches, "old")
		assert(ok and result == "new")
		local same, empty_ok = diff:patch_apply({}, "old")
		assert(empty_ok and same == "old")
		for _, bad in ipairs({{text="bad"}, {text=""}, {}, false, {text=42}}) do
			local original, success = diff:patch_apply({patches[1], bad}, "old")
			assert(success == false and original == "old")
		end
		local _, ok_map = diff:patch_apply({item=patches[1]}, "old")
		assert(ok_map == false)
	`)
}
