// SPDX-License-Identifier: MPL-2.0

package workflow

import (
	"testing"

	"github.com/wippyai/runtime/runtime/lua/modules/text"
)

func TestLuaPatchInputReplay(t *testing.T) {
	replayLuaChange(t, text.Module, "patch-input", `
    local diff = assert(m.diff.new())
    local patches = assert(diff:patch_make("old", "new"))
    patches[2] = false
    local result, ok = diff:patch_apply(patches, "old")
    assert(ok ~= corrected and result == (corrected and "old" or "new"))
 `)
}
