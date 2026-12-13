// SPDX-License-Identifier: MPL-2.0

package engine

import (
	"container/list"
	"errors"
	"slices"
	"sync"

	lua "github.com/wippyai/go-lua"
)

// TaskUpdate represents a task state change from channel operation
type TaskUpdate struct {
	State     *lua.LState
	Error     error
	delivery  *bufferedDelivery
	resultBuf [3]lua.LValue
	resultLen int
}

func (u *TaskUpdate) GetResult() []lua.LValue {
	return u.resultBuf[:u.resultLen]
}

func (u *TaskUpdate) setResult1(v lua.LValue) {
	u.resultBuf[0] = v
	u.resultLen = 1
}

func (u *TaskUpdate) setResult2(v1, v2 lua.LValue) {
	u.resultBuf[0] = u.unwrapDelivery(v1)
	u.resultBuf[1] = v2
	u.resultLen = 2
}

func (u *TaskUpdate) setSelectResult(l *lua.LState, ch, value lua.LValue, ok bool) {
	result := l.CreateTable(0, 3)
	result.RawSetString("channel", ch)
	result.RawSetString("value", u.unwrapDelivery(value))
	result.RawSetString("ok", lua.LBool(ok))
	u.resultBuf[0] = result
	u.resultLen = 1
}

func (u *TaskUpdate) unwrapDelivery(value lua.LValue) lua.LValue {
	if delivery, ok := value.(*bufferedDelivery); ok {
		u.delivery = delivery
		return delivery.LValue
	}
	return value
}

func (u *TaskUpdate) reset() {
	u.State = nil
	u.Error = nil
	if u.delivery != nil {
		releaseBufferedDelivery(u.delivery)
		u.delivery = nil
	}
	u.resultBuf[0] = nil
	u.resultBuf[1] = nil
	u.resultBuf[2] = nil
	u.resultLen = 0
}

// ChannelResult is the outcome of a channel operation
type ChannelResult struct {
	Updates []*TaskUpdate
	Block   []*Channel
	Release []*Channel
	Yields  bool
}

func (r *ChannelResult) String() string       { return "<channel_result>" }
func (r *ChannelResult) Type() lua.LValueType { return lua.LTUserData }

func (r *ChannelResult) GetUpdates() []*TaskUpdate {
	return r.Updates
}

func (r *ChannelResult) reset() {
	clear(r.Updates)
	clear(r.Block)
	clear(r.Release)
	r.Yields = false
	r.Updates = r.Updates[:0]
	r.Block = r.Block[:0]
	r.Release = r.Release[:0]
}

// ChannelOpKind identifies send vs receive operations
type ChannelOpKind int

const (
	SendOp ChannelOpKind = iota
	ReceiveOp
)

// ChannelOp is a public channel operation for select cases
type ChannelOp struct {
	Value    lua.LValue
	Channel  *Channel
	Task     *lua.LState
	SelectOp *SelectOp
	Kind     ChannelOpKind
}

// SelectOp represents a select operation across multiple channels
type SelectOp struct {
	Task       *lua.LState
	Cases      []*ChannelOp
	HasDefault bool
}

// chanOp is an internal channel operation
type chanOp struct {
	value    lua.LValue
	channel  *Channel
	task     *lua.LState
	selectOp *SelectOp
	isSend   bool
}

// Channel represents a Go-like channel. Not thread-safe - caller owns synchronization.
type Channel struct {
	value    lua.LValue
	buffer   *list.List
	sendq    *list.List
	recvq    *list.List
	capacity int
	closed   bool
	// A copy shares the same queues, so it must preserve their ownership too.
	listenerOwned bool
}

func NewChannel(capacity int) *Channel {
	if capacity < 0 {
		capacity = 0
	}
	// Group the zero-value list headers, preserving pointer ownership and
	// native value-copy aliases. Keep Channel separate so a queue alias does
	// not extend the lifetime of its original channel value.
	queues := &struct{ buffer, sendq, recvq list.List }{}
	return &Channel{
		capacity: capacity,
		buffer:   &queues.buffer,
		sendq:    &queues.sendq,
		recvq:    &queues.recvq,
	}
}

func (c *Channel) Value() lua.LValue     { return c.value }
func (c *Channel) SetValue(v lua.LValue) { c.value = v }
func (c *Channel) IsClosed() bool        { return c.closed }
func (c *Channel) Size() int             { return c.buffer.Len() + c.sendq.Len() }

func (c *Channel) Slots() int {
	return (c.capacity - c.buffer.Len()) + c.recvq.Len()
}

func (c *Channel) CanSend() bool {
	return c.recvq.Len() > 0 || (!c.closed && c.buffer.Len() < c.capacity)
}

func (c *Channel) CanReceive() bool {
	return c.buffer.Len() > 0 || c.sendq.Len() > 0 || c.closed
}

func (c *Channel) canDeliverTo(receiving *Channel) bool {
	return c.CanSend() || (c == receiving && !c.CanReceive())
}

// A native caller can already have registered other cases of this select.
func (c *Channel) Send(task *lua.LState, value lua.LValue, sel *SelectOp) *ChannelResult {
	r := c.send(task, value, sel)
	if sel != nil && len(r.Updates) > 0 && r.Updates[0].Error == nil {
		r.Release = c.releaseSiblings(sel, nil, r.Release)
	}
	return r
}

func (c *Channel) send(task *lua.LState, value lua.LValue, sel *SelectOp) *ChannelResult {
	if c.closed {
		return errorResult(task, errors.New("send on closed channel"))
	}

	// Case 1: receiver waiting - direct handoff
	if e := firstPeer(c.recvq, sel); e != nil {
		op := c.recvq.Remove(e).(*chanOp)
		return c.handoff(task, value, sel, op)
	}

	// Case 2: buffer has space
	if c.buffer.Len() < c.capacity {
		c.buffer.PushBack(value)
		return c.senderDone(task, value, sel)
	}

	// Case 3: must block
	return c.blockSender(task, value, sel)
}

// TrySend attempts a nonblocking send. It hands off to a waiting receiver if
// one is queued, otherwise pushes to the buffer if there is room, otherwise
// reports sent=false WITHOUT pushing a phantom blocked-sender into sendq.
//
// Returns (ChannelResult, sent). The result may be nil when no task updates
// are needed (e.g., a successful buffered push or an overflowed send).
// Callers must release any non-nil result via ReleaseResult.
//
// Used by external producers (deliverMessage's subscription delivery path,
// the ephemeral channel router) that must never block on a Lua channel
// because there is no real producer task that could be woken.
func (c *Channel) TrySend(value lua.LValue) (*ChannelResult, bool) {
	return c.trySend(value, nil, nil)
}

// Only buffered mailbox values need a wrapper. On direct handoff, the process
// records the envelope while applying the receiver update. Ordinary channels
// pass nil; wrappers are private and pooled.
func (c *Channel) trySend(value lua.LValue, envelope *queuedMessage, receiving *Channel) (*ChannelResult, bool) {
	if c.closed {
		return errorResult(nil, errors.New("send on closed channel")), false
	}

	// Case 1: receiver waiting - direct handoff. External producers do not
	// have a sender task to wake, so we craft a minimal result that wakes
	// the receiver and accounts for the channel's block/release bookkeeping
	// through releaseWaiter (as in handoff).
	if e := c.recvq.Front(); e != nil {
		op := c.recvq.Remove(e).(*chanOp)
		defer releaseChanOp(op)

		r := acquireResult()
		r.Yields = true
		uRecv := acquireTaskUpdate()
		uRecv.State = op.task
		if op.selectOp != nil {
			uRecv.setSelectResult(op.task, c.value, value, true)
		} else {
			uRecv.setResult2(value, lua.LTrue)
		}
		r.Updates = append(r.Updates, uRecv)
		r.Release = c.releaseWaiter(op, r.Release)
		return r, true
	}

	// Case 2: buffer has space, or the select is about to receive this
	// one value synchronously on the owning Lua goroutine.
	if c.canDeliverTo(receiving) {
		if envelope != nil {
			value = acquireBufferedDelivery(value, envelope.mailboxEnvelope())
		}
		c.buffer.PushBack(value)
		return nil, true
	}

	// Case 3: full and no waiter. Drop on the producer side rather than
	// creating a fake blocked-sender entry.
	return nil, false
}

func (c *Channel) Receive(task *lua.LState, sel *SelectOp) *ChannelResult {
	r := c.receive(task, sel)
	if sel != nil && len(r.Updates) > 0 {
		r.Release = c.releaseSiblings(sel, nil, r.Release)
	}
	return r
}

func (c *Channel) receive(task *lua.LState, sel *SelectOp) *ChannelResult {
	// Case 1: buffer has value
	if c.buffer.Len() > 0 {
		value := c.buffer.Remove(c.buffer.Front()).(lua.LValue)

		// If blocked sender waiting, their value fills the freed slot
		if e := firstPeer(c.sendq, sel); e != nil {
			op := c.sendq.Remove(e).(*chanOp)
			c.buffer.PushBack(op.value)
			return c.recvWithSenderWake(task, value, sel, op)
		}
		return c.receiverDone(task, value, sel)
	}

	// Case 2: blocked sender waiting - direct handoff
	if e := firstPeer(c.sendq, sel); e != nil {
		op := c.sendq.Remove(e).(*chanOp)
		return c.recvHandoff(task, sel, op)
	}

	// Case 3: closed channel
	if c.closed {
		return c.receiverClosed(task, sel)
	}

	// Case 4: must block
	return c.blockReceiver(task, sel)
}

// Drain discards all buffered values from the channel without closing it.
// Returns the number of items discarded. Not thread-safe.
func (c *Channel) Drain() int {
	n := c.buffer.Len()
	c.buffer.Init()
	return n
}

func (c *Channel) Close(caller *lua.LState) *ChannelResult {
	if c.closed {
		return errorResult(caller, errors.New("close of closed channel"))
	}
	c.closed = true

	r := acquireResult()

	// Error all blocked senders.
	for c.sendq.Len() > 0 {
		op := c.sendq.Remove(c.sendq.Front()).(*chanOp)
		u := acquireTaskUpdate()
		u.State = op.task
		u.Error = errors.New("send on closed channel")
		r.Updates = append(r.Updates, u)
		r.Release = c.releaseWaiter(op, r.Release)
		releaseChanOp(op)
	}

	// Wake all blocked receivers with nil
	for c.recvq.Len() > 0 {
		op := c.recvq.Remove(c.recvq.Front()).(*chanOp)
		u := acquireTaskUpdate()
		u.State = op.task
		if op.selectOp != nil {
			u.setSelectResult(op.task, c.value, lua.LNil, false)
		} else {
			u.setResult2(lua.LNil, lua.LFalse)
		}
		r.Updates = append(r.Updates, u)
		r.Release = c.releaseWaiter(op, r.Release)
		releaseChanOp(op)
	}

	if len(r.Updates) == 0 {
		ReleaseResult(r)
		return nil
	}

	if caller != nil {
		u := acquireTaskUpdate()
		u.State = caller
		r.Updates = append(r.Updates, u)
	}
	r.Yields = true
	return r
}

// handoff completes a send when receiver is waiting - both wake
func (c *Channel) handoff(sender *lua.LState, value lua.LValue, senderSel *SelectOp, recvOp *chanOp) *ChannelResult {
	defer releaseChanOp(recvOp)

	r := acquireResult()
	r.Yields = true

	// Sender result
	uSender := acquireTaskUpdate()
	uSender.State = sender
	if senderSel != nil {
		uSender.setSelectResult(sender, c.value, value, true)
	} else {
		uSender.setResult1(lua.LTrue)
	}

	// Receiver result
	uRecv := acquireTaskUpdate()
	uRecv.State = recvOp.task
	if recvOp.selectOp != nil {
		uRecv.setSelectResult(recvOp.task, c.value, value, true)
	} else {
		uRecv.setResult2(value, lua.LTrue)
	}

	// Sender first (caller of Send), so select can use updates[0]
	r.Updates = append(r.Updates, uSender)
	r.Updates = append(r.Updates, uRecv)
	r.Release = c.releaseWaiter(recvOp, r.Release)
	return r
}

// senderDone returns result when send completes without blocking (buffered)
func (c *Channel) senderDone(task *lua.LState, value lua.LValue, sel *SelectOp) *ChannelResult {
	r := acquireResult()
	u := acquireTaskUpdate()
	u.State = task
	if sel != nil {
		u.setSelectResult(task, c.value, value, true)
	} else {
		u.setResult1(lua.LTrue)
	}
	r.Updates = append(r.Updates, u)
	return r
}

// blockSender blocks the sender and adds to sendq
func (c *Channel) blockSender(task *lua.LState, value lua.LValue, sel *SelectOp) *ChannelResult {
	op := acquireChanOp()
	op.isSend = true
	op.channel = c
	op.value = value
	op.task = task
	op.selectOp = sel
	c.sendq.PushBack(op)

	r := acquireResult()
	r.Yields = true
	r.Block = append(r.Block, c)
	return r
}

// receiverDone returns result when receive completes from buffer
func (c *Channel) receiverDone(task *lua.LState, value lua.LValue, sel *SelectOp) *ChannelResult {
	r := acquireResult()
	u := acquireTaskUpdate()
	u.State = task
	if sel != nil {
		u.setSelectResult(task, c.value, value, true)
	} else {
		u.setResult2(value, lua.LTrue)
	}
	r.Updates = append(r.Updates, u)
	return r
}

// recvWithSenderWake returns result when receive from buffer also wakes blocked sender
func (c *Channel) recvWithSenderWake(task *lua.LState, value lua.LValue, recvSel *SelectOp, sendOp *chanOp) *ChannelResult {
	defer releaseChanOp(sendOp)

	r := acquireResult()
	r.Yields = true

	// Receiver gets buffered value
	u1 := acquireTaskUpdate()
	u1.State = task
	if recvSel != nil {
		u1.setSelectResult(task, c.value, value, true)
	} else {
		u1.setResult2(value, lua.LTrue)
	}
	r.Updates = append(r.Updates, u1)

	// Blocked sender wakes (their value is now in buffer)
	u2 := acquireTaskUpdate()
	u2.State = sendOp.task
	if sendOp.selectOp != nil {
		u2.setSelectResult(sendOp.task, c.value, sendOp.value, true)
	} else {
		u2.setResult1(lua.LTrue)
	}
	r.Updates = append(r.Updates, u2)
	r.Release = c.releaseWaiter(sendOp, r.Release)
	return r
}

// recvHandoff completes receive from blocked sender - direct handoff
func (c *Channel) recvHandoff(task *lua.LState, recvSel *SelectOp, sendOp *chanOp) *ChannelResult {
	defer releaseChanOp(sendOp)

	r := acquireResult()
	r.Yields = true

	// Receiver gets value (first, so select can use updates[0])
	u1 := acquireTaskUpdate()
	u1.State = task
	if recvSel != nil {
		u1.setSelectResult(task, c.value, sendOp.value, true)
	} else {
		u1.setResult2(sendOp.value, lua.LTrue)
	}
	r.Updates = append(r.Updates, u1)

	// Sender wakes
	u2 := acquireTaskUpdate()
	u2.State = sendOp.task
	if sendOp.selectOp != nil {
		u2.setSelectResult(sendOp.task, c.value, sendOp.value, true)
	} else {
		u2.setResult1(lua.LTrue)
	}
	r.Updates = append(r.Updates, u2)
	r.Release = c.releaseWaiter(sendOp, r.Release)
	return r
}

// receiverClosed returns the result of receiving from a closed channel.
func (c *Channel) receiverClosed(task *lua.LState, sel *SelectOp) *ChannelResult {
	r := acquireResult()
	u := acquireTaskUpdate()
	u.State = task
	if sel != nil {
		u.setSelectResult(task, c.value, lua.LNil, false)
	} else {
		u.setResult2(lua.LNil, lua.LFalse)
	}
	r.Updates = append(r.Updates, u)
	return r
}

// blockReceiver blocks the receiver and adds to recvq
func (c *Channel) blockReceiver(task *lua.LState, sel *SelectOp) *ChannelResult {
	op := acquireChanOp()
	op.isSend = false
	op.channel = c
	op.task = task
	op.selectOp = sel
	c.recvq.PushBack(op)

	r := acquireResult()
	r.Yields = true
	r.Block = append(r.Block, c)
	return r
}

// A select may register both directions on one channel. Only another
// operation can supply the peer for a handoff.
func firstPeer(queue *list.List, sel *SelectOp) *list.Element {
	e := queue.Front()
	for sel != nil && e != nil && e.Value.(*chanOp).selectOp == sel {
		e = e.Next()
	}
	return e
}

// The winner was removed by the caller. Retire each sibling only if its
// waiter is actually queued, including for partially registered native selects.
func (c *Channel) releaseWaiter(winner *chanOp, releases []*Channel) []*Channel {
	releases = append(releases, c)
	if winner.selectOp == nil {
		return releases
	}
	return c.releaseSiblings(winner.selectOp, winner, releases)
}

func (c *Channel) releaseSiblings(sel *SelectOp, winner *chanOp, releases []*Channel) []*Channel {
	for i, desc := range sel.Cases {
		if desc == nil || desc.Channel == nil {
			continue
		}
		send := desc.Kind == SendOp
		if winner != nil && desc.Channel == c && send == winner.isSend {
			winner = nil
			continue
		}
		if desc.Channel.removeSelectWaiter(sel, send) {
			if len(releases) == cap(releases) {
				releases = slices.Grow(releases, len(sel.Cases)-i)
			}
			releases = append(releases, desc.Channel)
		}
	}
	return releases
}

func (c *Channel) removeSelectWaiter(sel *SelectOp, send bool) bool {
	queue := c.recvq
	if send {
		queue = c.sendq
	}
	for e := queue.Front(); e != nil; e = e.Next() {
		op := e.Value.(*chanOp)
		if op.selectOp == sel {
			queue.Remove(e)
			releaseChanOp(op)
			return true
		}
	}
	return false
}

func errorResult(task *lua.LState, err error) *ChannelResult {
	r := acquireResult()
	u := acquireTaskUpdate()
	u.State = task
	u.Error = err
	r.Updates = append(r.Updates, u)
	return r
}

// Object pools
var (
	chanOpPool     = sync.Pool{New: func() any { return &chanOp{} }}
	taskUpdatePool = sync.Pool{New: func() any { return &TaskUpdate{} }}
	resultPool     = sync.Pool{
		New: func() any {
			return &ChannelResult{
				Updates: make([]*TaskUpdate, 0, 4),
				Block:   make([]*Channel, 0, 2),
				Release: make([]*Channel, 0, 4),
			}
		},
	}
)

func acquireChanOp() *chanOp {
	return chanOpPool.Get().(*chanOp)
}

func releaseChanOp(op *chanOp) {
	op.isSend = false
	op.channel = nil
	op.value = nil
	op.task = nil
	op.selectOp = nil
	chanOpPool.Put(op)
}

func acquireTaskUpdate() *TaskUpdate {
	return taskUpdatePool.Get().(*TaskUpdate)
}

func releaseTaskUpdate(u *TaskUpdate) {
	u.reset()
	taskUpdatePool.Put(u)
}

func acquireResult() *ChannelResult {
	r := resultPool.Get().(*ChannelResult)
	r.reset()
	return r
}

func ReleaseResult(r *ChannelResult) {
	if r == nil {
		return
	}
	for _, u := range r.Updates {
		if u != nil {
			releaseTaskUpdate(u)
		}
	}
	r.reset()
	resultPool.Put(r)
}
