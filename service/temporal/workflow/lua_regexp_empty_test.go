// SPDX-License-Identifier: MPL-2.0

package workflow

import (
	"testing"

	"github.com/wippyai/runtime/runtime/lua/modules/text"
)

func TestLuaRegexpEmptyReplay(t *testing.T) {
	replayLuaChange(t, text.Module, "regexp-empty", `
    local re = assert(m.regexp.compile("$"))
    assert((re:find_string("abc") == "") == corrected)
 `)
}
