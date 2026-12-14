// SPDX-License-Identifier: MPL-2.0

package workflow

import (
	"fmt"
	"testing"

	"github.com/wippyai/runtime/runtime/lua/modules/json"
)

func TestLuaJSONDocumentReplay(t *testing.T) {
	replayLuaChange(t, json.Module, "json-document", `
    for _, decode in ipairs({m.decode, m.decode_with_nulls}) do
        local value, err = decode('{"ok":true} false')
        assert((err ~= nil) == corrected)
        if not corrected then assert(value.ok) end
    end
 `)
}

func TestLuaJSONNumberReplay(t *testing.T) {
	// The original out-of-range conversion is architecture dependent.
	boundary := float64(0x1p63)
	replayLuaChange(t, json.Module, "json-number", fmt.Sprintf(`
    local value = assert(m.encode({2.0^63}))
    assert(value == (corrected and "[9223372036854776000]" or "[%d]"), value)
 `, int64(boundary)))
}
