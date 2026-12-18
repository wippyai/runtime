// SPDX-License-Identifier: MPL-2.0

package workflow

import (
	"testing"

	"github.com/wippyai/runtime/runtime/lua/modules/ostime"
)

func TestLuaCalendarReplay(t *testing.T) {
	replayLuaChange(t, ostime.Module, "calendar", `
    local date = m.date("!%U %W %G-%V %%V", 1609459200)
    assert(date == (corrected and "00 00 2020-53 %V" or "53 53 %G-%V %V"), date)
 `)
}
