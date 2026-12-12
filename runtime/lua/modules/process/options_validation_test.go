// SPDX-License-Identifier: MPL-2.0

package process

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSpawnerRequiresStringSelectors(t *testing.T) {
	l, _ := newLuaWithPID(t)
	require.NoError(t, l.DoString(`base = process.with_options({custom_flag = true})`))
	for _, receiver := range []string{"process.with_options", "base:with_options"} {
		for _, option := range []string{"network", "terminal"} {
			for _, input := range []string{"true", "12", "{}", "function() end"} {
				call := receiver + "({" + option + "=" + input + "})"
				require.ErrorContains(t, l.DoString(call), option+" must be a string", call)
			}
		}
	}
	require.NoError(t, l.DoString(`branch = base:with_options({network="app:egress",terminal="test-grant"})`))
}
