// SPDX-License-Identifier: MPL-2.0

package queue

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	lua "github.com/wippyai/go-lua"
)

func TestPublishRejectsInvalidHeadersBeforeExport(t *testing.T) {
	for _, headers := range []string{
		`"trace"`, "false", "{[1]='lost', valid='keep'}", "{meta={version=1}}", "{fn=function() end}",
		"{attempts=0}", "{x_original_queue='q'}", "{x_dead_letter_reason='failed'}", "{x_dead_letter_time=1}",
	} {
		t.Run(headers, func(t *testing.T) {
			mgr := newMockManager()
			mgr.addQueue("test:jobs")
			l := setupStateWithManager(mgr)
			defer l.Close()
			err := l.DoString(fmt.Sprintf(`
      local data={id=1}
      local ok,err=queue.publish("test:jobs", data, %s)
      assert(ok==nil and err:kind()==errors.INVALID and not err:retryable())
      data.id=2
      assert(data.id==2)
    `, headers))
			require.Empty(t, mgr.getPublished())
			require.NoError(t, err)
		})
	}
}

func TestPublishOptionalHeadersAndScalarData(t *testing.T) {
	mgr := newMockManager()
	mgr.addQueue("test:jobs")
	l := setupStateWithManager(mgr)
	defer l.Close()
	require.NoError(t, l.DoString(`
   assert(queue.publish("test:jobs",false,nil))
   assert(queue.publish("test:jobs",0,{}))
   assert(queue.publish("test:jobs",{id=1},{retry=false,ratio=1.25,["x-team"]="ops",submission_attempts=2}))
 `))
	published := mgr.getPublished()
	require.Len(t, published, 3)
	require.Equal(t, lua.LFalse, published[0].message.Body.Data())
	for key, want := range map[string]any{"retry": false, "ratio": 1.25, "x-team": "ops", "submission_attempts": int64(2)} {
		got, ok := published[2].message.Headers.Get(key)
		require.True(t, ok, key)
		require.Equal(t, want, got, key)
	}
}

func TestPublishTableDataAfterRemovingLastField(t *testing.T) {
	mgr := newMockManager()
	mgr.addQueue("test:jobs")
	l := setupStateWithManager(mgr)
	defer l.Close()
	require.NoError(t, l.DoString(`
		for _, key in ipairs({"name", 8, false}) do
			local body = {[key] = false}
			assert(queue.publish("test:jobs", body))
			local cleared = {[key] = false}
			cleared[key] = nil
			local ok, err = queue.publish("test:jobs", cleared)
			assert(ok == nil and err:kind() == errors.INVALID)
		end
	`))
	require.Len(t, mgr.getPublished(), 3)
}

func TestPublishHeaderValidationFollowsPermissionChecks(t *testing.T) {
	for _, action := range []string{"queue.publish", "queue.publish.queue"} {
		t.Run(action, func(t *testing.T) {
			mgr := newMockManager()
			mgr.addQueue("test:jobs")
			l := setupStateWithDenyPolicy(t, mgr, action)
			require.NoError(t, l.DoString(`
    local ok,err=queue.publish("test:jobs", false, {attempts=1})
    assert(ok==nil and err:kind()==errors.PERMISSION_DENIED)
   `))
			require.Empty(t, mgr.getPublished())
		})
	}
}
