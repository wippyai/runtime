// SPDX-License-Identifier: MPL-2.0

package workflow

import (
	"testing"

	"github.com/wippyai/runtime/runtime/lua/modules/text"
)

func TestLuaSplitBatchReplay(t *testing.T) {
	replayLuaChange(t, text.Module, "split-batch", `
    local split = assert(m.splitter.recursive())
    local rows, err = split:split_batch({{content="one"}, false, {content="three"}})
    if corrected then
        assert(rows == nil and err ~= nil)
    else
        assert(err == nil and #rows == 2)
    end
 `)
}
