// SPDX-License-Identifier: MPL-2.0

package engine

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	lua "github.com/wippyai/go-lua"
	"github.com/wippyai/runtime/api/payload"
)

type scanProbe struct {
	payload.Payload
	reads int
}

func (s *scanProbe) Data() any {
	s.reads++
	return s.Payload.Data()
}

func appendBlocked(t testing.TB, n int) (*Process, int) {
	t.Helper()
	p := &Process{subs: newTestSubscribeCtx()}
	_, err := p.subs.add("work", 0)
	require.NoError(t, err)
	probe := &scanProbe{Payload: payload.NewString("item")}
	for range n {
		p.enqueueMessage(queuedMessage{Topic: "work", Payloads: payload.Payloads{probe}})
		base := p.beginMessageBatch()
		p.flushMessageQueue(p.subs, nil)
		if base != nil {
			p.finishMessageBatch(base)
		}
	}
	return p, probe.reads
}

func TestBlockedMailboxScansOnlyNewArrivals(t *testing.T) {
	const n = 10000
	p, reads := appendBlocked(t, n)
	require.Len(t, p.messageQueue, n)
	require.LessOrEqual(t, reads, 6*n)
}

func BenchmarkStalledMailboxArrivals(b *testing.B) {
	for _, n := range []int{1000, 10000} {
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			for b.Loop() {
				_, reads := appendBlocked(b, n)
				b.ReportMetric(float64(reads), "reads/op")
			}
		})
	}
}

func TestBlockedMailboxRechecksReadyAndNewSubscriptions(t *testing.T) {
	l := lua.NewState()
	defer l.Close()
	p := &Process{ctx: t.Context(), state: l, subs: newTestSubscribeCtx()}
	sub, err := p.subs.add("slow", 1)
	require.NoError(t, err)
	for _, topic := range []string{"slow", "slow", "late"} {
		p.enqueueMessage(queuedMessage{Topic: topic, Payloads: payload.Payloads{payload.NewString(topic)}})
		p.flushMessageQueue(p.subs, nil)
	}
	require.Len(t, p.messageQueue, 2)
	sub.channel.Receive(l, nil)
	p.flushMessageQueue(p.subs, nil)
	require.True(t, sub.channel.CanReceive())
	require.Len(t, p.messageQueue, 1)
	late, err := p.subs.add("late", 1)
	require.NoError(t, err)
	p.flushMessageQueue(p.subs, nil)
	require.True(t, late.channel.CanReceive())
	require.Empty(t, p.messageQueue)
}

func TestMixedMailboxSkipsUnchangedPrefix(t *testing.T) {
	p := &Process{subs: newTestSubscribeCtx()}
	_, err := p.subs.add("work", 0)
	require.NoError(t, err)
	probe := &scanProbe{Payload: payload.NewString("body")}
	for i := range 1000 {
		topic := "work"
		if i%2 == 1 {
			topic = "other"
		}
		p.enqueueMessage(queuedMessage{Topic: topic, Payloads: payload.Payloads{probe}})
		p.flushMessageQueue(p.subs, nil)
		p.flushMessageQueue(p.subs, nil)
	}
	require.Len(t, p.messageQueue, 1000)
	require.LessOrEqual(t, probe.reads, 6000)
}

func TestSelectFindsNewDestinationAfterStall(t *testing.T) {
	l := lua.NewState()
	defer l.Close()
	p := &Process{ctx: t.Context(), state: l, subs: newTestSubscribeCtx()}
	slow, err := p.subs.add("slow", 0)
	require.NoError(t, err)
	control, err := p.subs.add("control", 0)
	require.NoError(t, err)
	p.enqueueMessage(queuedMessage{Topic: "slow", Payloads: payload.Payloads{payload.NewString("first")}})
	p.flushMessageQueue(p.subs, nil)
	p.enqueueMessage(queuedMessage{Topic: "control", Payloads: payload.Payloads{payload.NewString("ready")}})
	p.prepareChannelReceive(control.channel)
	require.True(t, control.channel.CanReceive())
	require.Len(t, p.messageQueue, 1)
	p.prepareChannelReceive(slow.channel)
	require.True(t, slow.channel.CanReceive())
	require.Empty(t, p.messageQueue)
}
