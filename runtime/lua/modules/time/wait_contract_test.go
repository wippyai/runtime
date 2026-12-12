// SPDX-License-Identifier: MPL-2.0

package time_test

import "testing"

func TestWaitLuaResults(t *testing.T) {
	sched := newTestScheduler()
	sched.Start()
	defer sched.Stop()
	ctx, _ := openTimeFrameCtx(t)
	proc := newMatrixProcess(t, `
  local value,err=time.sleep("bad")
  assert(value==nil and err~=nil)
  local ch,te=time.after(0)
  assert(ch==nil and te~=nil)
  time.sleep(0)
  local deadline=time.after("1ms")
  assert(deadline)
  local stamp,open=deadline:receive()
  assert(open and stamp:location():string()=="UTC")
  local _,more=deadline:receive()
  assert(more==false)
  return "ok"
 `)
	result, err := sched.Execute(ctx, testPID(), proc, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if result == nil || result.Error != nil {
		t.Fatalf("wait contract failed: %v", resultErr(result))
	}
	waitTimerCleanup(t, sched)
}
