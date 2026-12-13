// SPDX-License-Identifier: MPL-2.0

package queue

import (
	"fmt"

	lua "github.com/wippyai/go-lua"
	"github.com/wippyai/runtime/api/attrs"
	queueapi "github.com/wippyai/runtime/api/queue"
	"github.com/wippyai/runtime/api/registry"
	luaapi "github.com/wippyai/runtime/api/runtime/lua"
	luaconv "github.com/wippyai/runtime/runtime/lua/engine/payload"
	"github.com/wippyai/runtime/runtime/lua/engine/value"
	"github.com/wippyai/runtime/runtime/security"
)

const messageTypeName = "queue.Message"

func init() {
	value.RegisterTypeMethods(nil, messageTypeName,
		map[string]lua.LGoFunc{"__tostring": messageToString},
		messageMethods)
}

// Module is the queue module definition.
var Module = &luaapi.ModuleDef{
	Name:        "queue",
	Description: "Message queue operations",
	Class:       []string{luaapi.ClassIO, luaapi.ClassNondeterministic},
	Build:       buildModule,
	Types:       ModuleTypes,
}

func buildModule() (*lua.LTable, []luaapi.YieldType) {
	mod := lua.CreateTable(0, 3)
	mod.RawSetString("publish", lua.LGoFunc(publish))
	mod.RawSetString("message", lua.LGoFunc(message))
	mod.RawSetString("info", lua.LGoFunc(info))
	mod.Immutable = true
	return mod, nil
}

type Message struct {
	delivery *queueapi.Delivery
}

var messageMethods = map[string]lua.LGoFunc{
	"id":      messageID,
	"header":  messageHeader,
	"headers": messageHeaders,
	"ack":     messageAck,
	"nack":    messageNack,
}

func checkMessage(l *lua.LState, _ int) *Message {
	ud := l.CheckUserData(1)
	if v, ok := ud.Value.(*Message); ok {
		return v
	}
	l.ArgError(1, "queue.Message expected")
	return nil
}

// liveMessage returns the wrapper only if its Delivery is still valid.
// After processDelivery's defer calls Delivery.Invalidate, the pooled
// *Message may have been recycled; accessors must bail out here instead
// of dereferencing stale fields.
func liveMessage(l *lua.LState) (*Message, int) {
	msg := checkMessage(l, 1)
	if msg == nil {
		return nil, 0
	}
	if msg.delivery == nil || msg.delivery.Released() {
		return nil, invalidError(l, "queue.Message released")
	}
	return msg, -1
}

func permissionError(l *lua.LState, msg string) int {
	l.Push(lua.LNil)
	l.Push(lua.NewLuaError(l, msg).WithKind(lua.PermissionDenied).WithRetryable(false))
	return 2
}

func invalidError(l *lua.LState, msg string) int {
	err := lua.NewLuaError(l, msg).
		WithKind(lua.Invalid).
		WithRetryable(false)
	l.Push(lua.LNil)
	l.Push(err)
	return 2
}

func internalError(l *lua.LState, goErr error, context string) int {
	err := lua.WrapErrorWithLua(l, goErr, context).
		WithKind(lua.Internal).
		WithRetryable(false)
	l.Push(lua.LNil)
	l.Push(err)
	return 2
}

func publish(l *lua.LState) int {
	ctx := l.Context()
	if ctx == nil {
		return invalidError(l, "no context")
	}

	// General permission check
	if !security.IsAllowed(ctx, "queue.publish", "", nil) {
		return permissionError(l, "queue publishing not allowed")
	}

	queueMgr := queueapi.GetManager(ctx)
	if queueMgr == nil {
		return invalidError(l, "queue manager not found in context")
	}

	if l.GetTop() < 1 {
		return invalidError(l, "queue ID required")
	}

	queueIDStr := l.CheckString(1)
	if queueIDStr == "" {
		return invalidError(l, "queue ID required")
	}

	// Queue-specific permission check
	if !security.IsAllowed(ctx, "queue.publish.queue", queueIDStr, nil) {
		return permissionError(l, "not allowed to publish to queue: "+queueIDStr)
	}

	queueID := registry.ParseID(queueIDStr)

	if l.GetTop() < 2 {
		return invalidError(l, "message data required")
	}

	data := l.CheckAny(2)
	if tbl, ok := data.(*lua.LTable); ok && emptyMessageTable(tbl) {
		return invalidError(l, "message data cannot be empty")
	}
	// Export may freeze the caller's Lua table. Validate all metadata first.
	msg := queueapi.NewMessage(nil)
	if l.GetTop() >= 3 && l.Get(3) != lua.LNil {
		if reason := setPublishHeaders(msg, l.Get(3)); reason != "" {
			return invalidError(l, reason)
		}
	}
	msg.Body = luaconv.ExportPayload(data)

	// Publish directly via manager
	if err := queueMgr.Publish(ctx, queueID, msg); err != nil {
		return internalError(l, err, "publish failed")
	}

	l.Push(lua.LTrue)
	l.Push(lua.LNil)
	return 2
}

func message(l *lua.LState) int {
	ctx := l.Context()
	if ctx == nil {
		return invalidError(l, "no context")
	}

	delivery, ok := queueapi.GetDelivery(ctx)
	if !ok {
		return invalidError(l, "no delivery found in context")
	}

	value.PushTypedUserData(l, &Message{delivery: delivery}, messageTypeName)
	l.Push(lua.LNil)
	return 2
}

func messageID(l *lua.LState) int {
	msg, ret := liveMessage(l)
	if msg == nil {
		return ret
	}
	l.Push(lua.LString(msg.delivery.Message.ID))
	l.Push(lua.LNil)
	return 2
}

func messageHeader(l *lua.LState) int {
	msg, ret := liveMessage(l)
	if msg == nil {
		return ret
	}

	key := l.CheckString(2)
	headers := msg.delivery.Message.Headers
	if headers == nil {
		l.Push(lua.LNil)
		l.Push(lua.LNil)
		return 2
	}

	val, ok := headers.Get(key)
	if !ok {
		l.Push(lua.LNil)
		l.Push(lua.LNil)
		return 2
	}

	l.Push(normalizeHeaderValue(val))
	l.Push(lua.LNil)
	return 2
}

func messageHeaders(l *lua.LState) int {
	msg, ret := liveMessage(l)
	if msg == nil {
		return ret
	}

	headers := msg.delivery.Message.Headers
	tbl := lua.CreateTable(0, len(headers))
	for key, val := range headers {
		tbl.RawSetString(key, normalizeHeaderValue(val))
	}
	l.Push(tbl)
	l.Push(lua.LNil)
	return 2
}

func messageAck(l *lua.LState) int {
	msg, ret := liveMessage(l)
	if msg == nil {
		return ret
	}
	ctx := l.Context()
	if ctx == nil {
		return invalidError(l, "no context")
	}
	// MarkSettled claims the single-shot settle slot. A losing claim
	// means the delivery was already acked/nacked (by a prior manual
	// call or by the consumer's post-handler auto-settle); the caller
	// sees a structured INVALID error instead of a second broker call.
	if !msg.delivery.MarkSettled() {
		return invalidError(l, "queue.Message already settled")
	}
	if msg.delivery.Ack == nil {
		l.Push(lua.LTrue)
		l.Push(lua.LNil)
		return 2
	}
	if err := msg.delivery.Ack(ctx); err != nil {
		return internalError(l, err, "ack failed")
	}
	l.Push(lua.LTrue)
	l.Push(lua.LNil)
	return 2
}

func messageNack(l *lua.LState) int {
	msg, ret := liveMessage(l)
	if msg == nil {
		return ret
	}
	ctx := l.Context()
	if ctx == nil {
		return invalidError(l, "no context")
	}
	if !msg.delivery.MarkSettled() {
		return invalidError(l, "queue.Message already settled")
	}
	if msg.delivery.Nack == nil {
		l.Push(lua.LTrue)
		l.Push(lua.LNil)
		return 2
	}
	if err := msg.delivery.Nack(ctx); err != nil {
		return internalError(l, err, "nack failed")
	}
	l.Push(lua.LTrue)
	l.Push(lua.LNil)
	return 2
}

func messageToString(l *lua.LState) int {
	msg := checkMessage(l, 1)
	if msg == nil {
		return 0
	}
	if msg.delivery == nil || msg.delivery.Released() {
		l.Push(lua.LString("queue.Message{released}"))
		return 1
	}
	l.Push(lua.LString(fmt.Sprintf("queue.Message{id=%s}", msg.delivery.Message.ID)))
	return 1
}

func info(l *lua.LState) int {
	ctx := l.Context()
	if ctx == nil {
		return invalidError(l, "no context")
	}

	queueMgr := queueapi.GetManager(ctx)
	if queueMgr == nil {
		return invalidError(l, "queue manager not found in context")
	}

	if l.GetTop() < 1 {
		return invalidError(l, "queue ID required")
	}

	queueIDStr := l.CheckString(1)
	if queueIDStr == "" {
		return invalidError(l, "queue ID required")
	}

	queueID := registry.ParseID(queueIDStr)

	q, ok := queueMgr.GetQueue(queueID)
	if !ok {
		return internalError(l, queueapi.ErrQueueNotFound, "queue not found")
	}

	driver, ok := queueMgr.GetDriver(q.DriverID)
	if !ok {
		return internalError(l, queueapi.ErrDriverNotFound, "driver not found")
	}

	stats, err := driver.GetQueueInfo(ctx, queueID)
	if err != nil {
		return internalError(l, err, "get queue info failed")
	}

	if stats == nil {
		return internalError(l, fmt.Errorf("driver returned no statistics"), "get queue info failed")
	}

	bag, ok := stats.(attrs.Bag)
	if !ok {
		// Fallback for non-Bag Attributes implementations: surface the
		// canonical key set by direct lookup.
		bag = attrs.NewBag()
		for _, key := range []string{queueapi.StatsMessageCount, queueapi.StatsConsumerCount, queueapi.StatsReady, queueapi.StatsInFlight} {
			if val, present := stats.Get(key); present {
				bag.Set(key, val)
			}
		}
	}

	tbl := lua.CreateTable(0, len(bag))
	for k, v := range bag {
		lv, convErr := luaconv.GoToLua(v)
		if convErr != nil {
			return internalError(l, convErr, "convert queue info")
		}
		tbl.RawSetString(k, lv)
	}
	l.Push(tbl)
	l.Push(lua.LNil)
	return 2
}

func emptyMessageTable(tbl *lua.LTable) bool {
	for _, v := range tbl.Strdict {
		if v != lua.LNil {
			return false
		}
	}
	for _, v := range tbl.Dict {
		if v != lua.LNil {
			return false
		}
	}
	for _, v := range tbl.Array {
		if v != lua.LNil {
			return false
		}
	}
	return true
}

func setPublishHeaders(msg *queueapi.Message, raw lua.LValue) string {
	tbl, ok := raw.(*lua.LTable)
	if !ok {
		return "headers must be a table"
	}
	var reason string
	tbl.ForEach(func(key, val lua.LValue) {
		if reason != "" {
			return
		}
		name, ok := key.(lua.LString)
		if !ok {
			reason = "header names must be strings"
			return
		}
		switch string(name) {
		case queueapi.HeaderAttempts, queueapi.HeaderOriginalQueue, queueapi.HeaderDeadLetterReason, queueapi.HeaderDeadLetterTime:
			reason = "reserved queue header: " + string(name)
			return
		}
		v := toGoValue(val)
		if v == nil {
			reason = "header values must be strings, numbers or booleans"
			return
		}
		msg.Headers.Set(string(name), v)
	})
	return reason
}

func toGoValue(v lua.LValue) any {
	switch v := v.(type) {
	case lua.LBool:
		return bool(v)
	case lua.LNumber:
		return float64(v)
	case lua.LInteger:
		return int64(v)
	case lua.LString:
		return string(v)
	case *lua.LNilType:
		return nil
	default:
		return nil
	}
}

// normalizeHeaderValue gives Lua consumers one stable header contract across
// drivers. The internal attrs.Bag remains typed because drivers need numbers,
// booleans, and binary values while publishing, but consumed metadata is
// exposed as a string just like other header-oriented runtime APIs.
//
// A nil value is treated as absent. Raw bytes become a Lua string without the
// "[1 2 3]" formatting that fmt.Sprint would otherwise produce.
func normalizeHeaderValue(val any) lua.LValue {
	switch v := val.(type) {
	case string:
		return lua.LString(v)
	case []byte:
		return lua.LString(string(v))
	case nil:
		return lua.LNil
	default:
		return lua.LString(fmt.Sprintf("%v", v))
	}
}
