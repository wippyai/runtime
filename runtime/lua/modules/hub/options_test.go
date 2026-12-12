// SPDX-License-Identifier: MPL-2.0

package hub

import (
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	lua "github.com/wippyai/go-lua"
	luaapi "github.com/wippyai/runtime/api/runtime/lua"
	"github.com/wippyai/runtime/runtime/lua/code"
)

func TestTimeoutPreservesFractionalSeconds(t *testing.T) {
	for _, tc := range []struct {
		input lua.LValue
		want  time.Duration
	}{
		{lua.LNumber(1.2), 1200 * time.Millisecond},
		{lua.LNumber(0.25), 250 * time.Millisecond},
		{lua.LNumber(1.5), 1500 * time.Millisecond},
		{lua.LString("250ms"), 250 * time.Millisecond},
		{lua.LInteger(2), 2 * time.Second},
		{lua.LNumber(0), 0},
		{lua.LNumber(9223372035.25), 9223372035*time.Second + 250*time.Millisecond},
		{lua.LNumber(math.Nextafter(float64(1<<63)/float64(time.Second), 0)), time.Duration(9223372036854774475)},
		{lua.LNumber(9223372035), 9223372035 * time.Second},
		{lua.LNumber(-9223372035), -9223372035 * time.Second},
	} {
		got, ok := parseDuration(tc.input)
		require.True(t, ok)
		require.Equal(t, tc.want, got)
	}
	for _, input := range []lua.LValue{lua.LNumber(math.NaN()), lua.LNumber(math.Inf(1)), lua.LNumber(1e20), lua.LInteger(math.MaxInt64), lua.LNumber(1e-12), lua.LNumber(float64(1<<63) / float64(time.Second)), lua.LNumber(-float64(1<<63) / float64(time.Second))} {
		_, ok := parseDuration(input)
		require.False(t, ok)
	}
}

func TestPaginationRejectsLossyConversions(t *testing.T) {
	l := lua.NewState()
	defer l.Close()
	opts := l.NewTable()
	for _, key := range []string{"page", "page_size"} {
		for _, input := range []lua.LValue{lua.LNumber(1.5), lua.LNumber(math.Inf(1)), lua.LNumber(math.NaN()), lua.LInteger(1<<32 + 2), lua.LInteger(math.MinInt32 - 1)} {
			opts.RawSetString(key, input)
			_, _, err := tableInt32(l, opts, key)
			require.NotNil(t, err, "%s=%s", key, input)
		}
		for _, input := range []lua.LValue{lua.LNumber(2), lua.LInteger(2)} {
			opts.RawSetString(key, input)
			n, ok, err := tableInt32(l, opts, key)
			require.Nil(t, err)
			require.True(t, ok)
			require.Equal(t, int32(2), n)
		}
	}
}

func TestOpenTimeoutAcceptsDurationStrings(t *testing.T) {
	config := code.DefaultTypeCheckConfig()
	config.Enabled = true
	config.SkipUntyped = false
	checker := code.NewTypeChecker(config, []*luaapi.ModuleDef{Module})
	_, diagnostics, err := checker.Check(`
local hub = require("hub")
local pkg, err = hub.versions.open("org/name", "1.0.0", {timeout="250ms"})
if not err then pkg:close() end
`, "timeout.lua", nil)
	require.NoError(t, err)
	require.False(t, code.HasErrors(diagnostics), "%v", diagnostics)
}

func TestListFiltersRejectLossyNumbers(t *testing.T) {
	l := lua.NewState()
	defer l.Close()
	opts := l.NewTable()
	l.Push(opts)
	for _, key := range []string{"visibility", "type", "sort_order", "sort"} {
		for _, value := range []lua.LValue{lua.LNumber(1.5), lua.LInteger(1<<32 + 1), lua.LNumber(math.NaN())} {
			opts.RawSetString(key, value)
			_, _, err := parseListModulesOptions(l, 1)
			require.NotNil(t, err, "%s=%s", key, value)
		}
		opts.RawSetString(key, lua.LInteger(1))
		_, _, err := parseListModulesOptions(l, 1)
		require.Nil(t, err)
		opts.RawSetString(key, lua.LNil)
	}
}
