// SPDX-License-Identifier: MPL-2.0

package workflow

import (
	"testing"

	"github.com/wippyai/runtime/runtime/lua/modules/compress"
)

func TestLuaCompressOptionsReplay(t *testing.T) {
	replayLuaChange(t, compress.Module, "compress-options", `
    local raw = "hello"
    local bytes = assert(m.deflate.encode(raw))
    assert(m.deflate.decode(bytes, {max_size=5}) == raw)
    for _, limit in ipairs({2147483648, 5.5, 0, false}) do
        local value, err = m.deflate.decode(bytes, {max_size=limit})
        if corrected then
            assert(value == nil and err ~= nil)
        else
            assert(value == raw and err == nil)
        end
    end
    local encoded, err = m.gzip.encode(raw, {level=3.5})
    assert((encoded == nil and err ~= nil) == corrected)
 `)
}
