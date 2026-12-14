// SPDX-License-Identifier: MPL-2.0

package workflow

import (
	"testing"

	"github.com/wippyai/runtime/runtime/lua/modules/uuid"
)

func TestLuaUUIDInputReplay(t *testing.T) {
	replayLuaChange(t, uuid.Module, "uuid-input", `
    local id = "550e8400-e29b-41d4-a716-446655440000"
    local wrapped = "[" .. id .. "]"
    assert(m.validate(id))
    assert(m.validate(wrapped) ~= corrected)
    assert((m.parse(wrapped) == nil) == corrected)
    assert((m.format(id, false) == nil) == corrected)
 `)
}
