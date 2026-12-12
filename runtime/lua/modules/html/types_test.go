// SPDX-License-Identifier: MPL-2.0

package html

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/wippyai/go-lua/types/io"
	"github.com/wippyai/runtime/runtime/lua/code"
)

func TestAttrBuilderContract(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		invalid    bool
	}{
		{"scoped policy", `local p: html.Policy = policy:allow_attrs("title"):on_elements("p")
return p:sanitize("hello")`, false},
		{"global policy", `return policy:allow_attrs("title"):globally():allow_elements("p"):sanitize("hello")`, false},
		{"checked pattern", `local b, err = policy:allow_attrs("class"):matching("^note$")
if err then return nil, err end
return b:on_elements("p"):sanitize("hello")`, false},
		{"finalized builder", `return policy:allow_attrs("title"):globally():matching("^note$")`, true},
		{"unchecked pattern", `local b = policy:allow_attrs("class"):matching("^note$")
return b:on_elements("p")`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checker := code.NewTypeChecker(code.TypeCheckConfig{Enabled: true, Strict: true}, nil)
			_, d, e := checker.Check("local html = require(\"html\")\nlocal policy = html.sanitize.new_policy()\n"+tc.body, "fragment.lua", map[string]*io.Manifest{"html": ModuleTypes()})
			require.NoError(t, e)
			require.Equal(t, tc.invalid, code.HasErrors(d), "diagnostics: %v", d)
		})
	}
}
