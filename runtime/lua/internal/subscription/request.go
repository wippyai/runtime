// SPDX-License-Identifier: MPL-2.0

// Package subscription keeps Lua listener metadata out of the public
// SubscribeRequest layout. Native callers yield only the request.
package subscription

import lua "github.com/wippyai/go-lua"

// Listener precedes its request in the same yield. Both are consumed by the
// engine before dispatch. Only the matching request can use this binding.
type Listener[R lua.LValue, H any] struct {
	Request  R
	Handler  H
	Expected *lua.LType
	Message  bool
}

func (b *Listener[R, H]) String() string       { return "<listener_binding>" }
func (b *Listener[R, H]) Type() lua.LValueType { return lua.LTUserData }

func (b *Listener[R, H]) Yield(l *lua.LState) int {
	l.Push(b)
	l.Push(b.Request)
	return -1
}
