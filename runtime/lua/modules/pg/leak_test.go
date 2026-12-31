// SPDX-License-Identifier: MPL-2.0

package pg

import (
	"fmt"
	"reflect"
	"testing"

	"github.com/stretchr/testify/require"
	lua "github.com/wippyai/go-lua"
	ctxapi "github.com/wippyai/runtime/api/context"
	rtresource "github.com/wippyai/runtime/api/runtime/resource"
	pgapi "github.com/wippyai/runtime/api/service/pg"
	"github.com/wippyai/runtime/runtime/lua/engine"
)

func resourceCleanupCount(store *rtresource.Store) int {
	return int(reflect.ValueOf(store).Elem().FieldByName("count").Int())
}

func TestSubscriptionCloseReleasesResources(t *testing.T) {
	for _, kind := range []string{"events", "monitor"} {
		t.Run(kind, func(t *testing.T) {
			ctx, fc := ctxapi.OpenFrameContext(ctxapi.NewRootContext())
			defer ctxapi.ReleaseFrameContext(fc)
			store := rtresource.NewStore()
			require.NoError(t, rtresource.SetStore(ctx, store))
			defer func() { require.NoError(t, store.Close()) }()

			proc, err := engine.NewProcess(engine.WithScript("return 1", "test.lua"))
			require.NoError(t, err)
			require.NoError(t, proc.Init(ctx, "", nil))
			defer proc.Close()
			l := proc.State()

			const cycles = 100
			unsubscribes := 0
			for i := 0; i < cycles; i++ {
				ch := engine.NewChannel(1)
				var vals []lua.LValue
				if kind == "events" {
					y := &EventsYield{Channel: ch, Topic: fmt.Sprintf("pg.events@%d", i)}
					vals = y.HandleResult(l, pgapi.EventsResult{Unsubscribe: func() { unsubscribes++ }}, nil)
				} else {
					y := &MonitorYield{Channel: ch, Group: "workers", Topic: fmt.Sprintf("pg.monitor@%d", i)}
					vals = y.HandleResult(l, pgapi.MonitorResult{Unsubscribe: func() { unsubscribes++ }}, nil)
				}
				require.Len(t, vals, 3)
				require.Equal(t, lua.LNil, vals[2])
				l.SetGlobal("sub", vals[0])
				require.NoError(t, l.DoString("assert(sub:close())"))
			}

			require.Equal(t, cycles, unsubscribes)
			require.Zero(t, resourceCleanupCount(store))
			require.Zero(t, proc.LiveSubscriptionCount())
			require.Zero(t, proc.LiveChannelSubscriptionCount())
		})
	}
}
