// SPDX-License-Identifier: MPL-2.0

package engine

import (
	"testing"

	"github.com/stretchr/testify/require"
	lua "github.com/wippyai/go-lua"
)

func TestSelectWaitRegistration(t *testing.T) {
	for name, script := range map[string]string{
		"send first": `
  local ch = channel.new()
  coroutine.spawn(function() ch:send("peer") end)
  local r = channel.select{ch:case_send("self"), ch:case_receive()}
  assert(r.channel == ch and r.ok and r.value == "peer")
  return true
 `,
		"closed before select": `
  local ch = channel.new()
  ch:close()
  local r = channel.select{ch:case_send(1)}
  assert(r.channel == ch and not r.ok and r.value == nil)
  return true
 `,
		"closed while waiting": `
  local ch, done = channel.new(), channel.new()
  coroutine.spawn(function()
   local r = channel.select{ch:case_send(1)}
   done:send(r ~= nil and r.channel == ch and not r.ok and r.value == nil)
  end)
  coroutine.yield()
  ch:close()
  local success = done:receive()
  assert(success)
  return true
 `,
	} {
		t.Run(name, func(t *testing.T) {
			p := startChannelProcess(t, script)
			defer p.Close()
			require.NoError(t, runUntilDone(t, p, 20))
		})
	}
}

func TestSelectOppositeCasesAwaitPeer(t *testing.T) {
	for _, first := range []ChannelOpKind{SendOp, ReceiveOp} {
		l := lua.NewState()
		ch := NewChannel(0)
		PushChannel(l, ch)
		l.Pop(1)
		cases := l.NewTable()
		for i, kind := range []ChannelOpKind{first, 1 - first} {
			ud := l.NewUserData()
			ud.Value = &SelectCase{Channel: ch, Kind: kind, Value: lua.LString("local")}
			cases.RawSetInt(i+1, ud)
		}
		l.Push(cases)
		require.Equal(t, -1, channelSelectFunc(l))
		blocked := l.Get(-1).(*ChannelResult)
		require.Len(t, blocked.Block, 2)
		require.Empty(t, blocked.Release)
		require.Equal(t, 1, ch.recvq.Len())
		require.Equal(t, 1, ch.sendq.Len())
		ReleaseResult(blocked)
		wake, ok := ch.TrySend(lua.LString("peer"))
		require.True(t, ok)
		require.Len(t, wake.Release, 2)
		require.Len(t, wake.Updates, 1)
		require.Equal(t, lua.LString("peer"), wake.Updates[0].GetResult()[0].(*lua.LTable).RawGetString("value"))
		require.Zero(t, ch.sendq.Len())
		require.Zero(t, ch.recvq.Len())
		ReleaseResult(wake)
		l.Close()
	}
}

func TestSelectReleaseOnlyRegisteredWaiters(t *testing.T) {
	l := lua.NewState()
	defer l.Close()
	ch := NewChannel(0)
	PushChannel(l, ch)
	l.Pop(1)
	sel := &SelectOp{Cases: []*ChannelOp{{Channel: ch, Kind: ReceiveOp}}}
	ReleaseResult(ch.Receive(l, sel))
	ReleaseResult(ch.Receive(l, nil))
	wake, ok := ch.TrySend(lua.LTrue)
	require.True(t, ok)
	defer ReleaseResult(wake)
	require.Len(t, wake.Release, 1)
	require.Equal(t, 1, ch.recvq.Len())
}

func TestReadySelectDoesNotReleaseUnregisteredCases(t *testing.T) {
	l := lua.NewState()
	defer l.Close()
	ready, other := NewChannel(1), NewChannel(0)
	sel := &SelectOp{Cases: []*ChannelOp{{Channel: ready, Kind: SendOp}, {Channel: other, Kind: ReceiveOp}}}
	PushChannel(l, ready)
	l.Pop(1)
	res := ready.Send(l, lua.LTrue, sel)
	defer ReleaseResult(res)
	require.Empty(t, res.Release)
	require.Empty(t, res.Block)
}

func TestSelectClosedSendBeatsDefault(t *testing.T) {
	p := startChannelProcess(t, `
  local ch=channel.new(1)
  ch:send("accepted")
  ch:close()
  local rejected=channel.select{ch:case_send("late"),default=true}
  assert(rejected.channel==ch and rejected.ok==false and not rejected.default)
  local value,ok=ch:receive()
  assert(ok and value=="accepted")
  local _,more=ch:receive()
  assert(not more)
  return true
 `)
	defer p.Close()
	require.NoError(t, runUntilDone(t, p, 20))
}

func TestNativeSelectReleasesOnlyAcquiredReferences(t *testing.T) {
	l := lua.NewState()
	defer l.Close()
	waiting, untouched := NewChannel(0), NewChannel(0)
	sel := &SelectOp{Cases: []*ChannelOp{{Channel: waiting, Kind: ReceiveOp}, {Channel: untouched, Kind: ReceiveOp}}}
	// A native caller can register a single wait before registering its other cases.
	ReleaseResult(untouched.Receive(l, nil))
	ReleaseResult(waiting.Receive(l, sel))
	wake, sent := waiting.TrySend(lua.LTrue)
	require.True(t, sent)
	defer ReleaseResult(wake)
	require.Len(t, wake.Release, 1)
	require.Same(t, waiting, wake.Release[0])
	require.Equal(t, 1, untouched.recvq.Len())
}
