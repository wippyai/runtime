// SPDX-License-Identifier: MPL-2.0

package websocket

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/wippyai/go-lua/types/io"
	"github.com/wippyai/runtime/runtime/lua/code"
)

func TestClientMethodContracts(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		invalid    bool
	}{
		{"unchecked connection", "local c = ws.connect(\"ws://example.invalid/\") c:ping()", true},
		{"unchecked subscription", "local ch = client:channel() ch:receive()", true},
		{"checked acquisition", "local c, err = ws.connect(\"ws://example.invalid/\") if err then return end local ch, sub_err = c:channel() if sub_err then c:close() return end local msg, ok = ch:receive() c:close()", false},
		{"receive returns a channel", "local ch, err = client:receive() if ch then local msg, ok = ch:receive() end", false},
		{"channel returns a channel", "local ch, err = client:channel() if ch then local msg, ok = ch:receive() end", false},
		{"receive is not a message", "local ch = client:receive() if ch then local msg: ws.Message = ch end", true},
		{"close has no success boolean", "local ok: boolean = client:close()", true},
		{"close error slot", "local _, err = client:close() if err then return end", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checker := code.NewTypeChecker(code.TypeCheckConfig{Enabled: true, Strict: true}, nil)
			_, diags, err := checker.Check("local ws = require(\"websocket\")\nlocal function consume(client: ws.Client)\n"+tc.body+"\nend", "client.lua", map[string]*io.Manifest{"websocket": ModuleTypes()})
			require.NoError(t, err)
			require.Equal(t, tc.invalid, code.HasErrors(diags), "diagnostics: %v", diags)
		})
	}
}
