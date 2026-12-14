// SPDX-License-Identifier: MPL-2.0

package workflow

import (
	"testing"

	"github.com/wippyai/runtime/runtime/lua/modules/ostime"
)

func TestLuaClockOriginReplay(t *testing.T) {
	replayLuaChange(t, ostime.Module, "clock-origin", `
    if corrected then
        assert(m.clock() == 2)
    else
        assert(m.clock() < 0)
    end
 `)
}
