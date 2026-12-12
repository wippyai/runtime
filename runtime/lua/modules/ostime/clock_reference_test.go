// SPDX-License-Identifier: MPL-2.0

package ostime

import (
	"testing"
	"time"

	lua "github.com/wippyai/go-lua"
	clockapi "github.com/wippyai/runtime/api/clock"
	ctxapi "github.com/wippyai/runtime/api/context"
)

type testReference struct{ start, now time.Time }

func (r *testReference) Now() time.Time       { return r.now }
func (r *testReference) StartTime() time.Time { return r.start }

func TestClockUsesExecutionReferenceOrigin(t *testing.T) {
	l := lua.NewState()
	defer l.Close()
	ctx, frame := ctxapi.OpenFrameContext(ctxapi.NewRootContext())
	defer frame.Close()
	ref := &testReference{start: time.Unix(123, 0), now: time.Unix(125, 500000000)}
	if err := clockapi.WithTimeReference(ctx, ref); err != nil {
		t.Fatal(err)
	}
	l.SetContext(ctx)
	m, _ := Module.Build()
	l.SetGlobal("os", m)
	if err := l.DoString("assert(os.clock() == 2.5 and os.time() == 125)"); err != nil {
		t.Fatal(err)
	}
	ref.now = ref.now.Add(3 * time.Second)
	if err := l.DoString("assert(os.clock() == 5.5)"); err != nil {
		t.Fatal(err)
	}
}
