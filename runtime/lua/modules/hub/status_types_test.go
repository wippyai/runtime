// SPDX-License-Identifier: MPL-2.0

package hub

import (
	"testing"

	"github.com/stretchr/testify/require"
	luaapi "github.com/wippyai/runtime/api/runtime/lua"
	"github.com/wippyai/runtime/runtime/lua/code"
)

func TestHubStatusFields(t *testing.T) {
	config := code.DefaultTypeCheckConfig()
	config.Enabled = true
	config.SkipUntyped = false
	checker := code.NewTypeChecker(config, []*luaapi.ModuleDef{Module})
	_, diags, err := checker.Check(`
local hub = require("hub")
local status, err = hub.auth.status()
if not err and status.authenticated then
    local user: string = status.username or "signed in"
    local id: string = status.user_id or ""
    local scope: string = status.scope or ""
    local expires: string = status.expires_at or ""
    local expired: boolean = status.expired or false
    for _, org in ipairs(status.orgs) do
        local label: string = org.display_name
        local role: string = org.role
    end
end
`, "hub_status.lua", nil)
	require.NoError(t, err)
	require.False(t, code.HasErrors(diags), "%v", diags)
	_, diags, err = checker.Check(`
local hub = require("hub")
local status = hub.auth.status()
local user: string = status.username
`, "missing_identity.lua", nil)
	require.NoError(t, err)
	require.True(t, code.HasErrors(diags), "username must remain optional")
}
