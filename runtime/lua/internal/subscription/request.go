// SPDX-License-Identifier: MPL-2.0

// Package subscription shares the request layout between the engine and its
// Lua bindings without exposing a second way for hosts to set delivery rules.
package subscription

import lua "github.com/wippyai/go-lua"

// Request is the underlying representation of engine.SubscribeRequest.
// C and H are the engine channel and handler types.
type Request[C, H any] struct {
	expected        *lua.LType
	bound           H
	Handler         H
	ExistingChannel *C
	Topic           string
	BufSize         int
	// RetainOnUpgrade marks ordinary process mailboxes, not incarnation-bound
	// producer channels. Unread deliveries are replayed through the replacement's
	// own handler; the old channel and its Lua values never cross the swap.
	RetainOnUpgrade bool
	// HandlerOnDelivery defers a side-effect-free, non-filtering formatter for
	// ordinary messages while its open channel cannot accept a value.
	// Filtering/consuming handlers must keep the default eager behavior.
	HandlerOnDelivery bool
	message           bool
	declared          bool
}

// Listener derives the handler from the same values used for compatibility.
// Keep Handler readable by native observers, but snapshot it for dispatch so
// later writes to that public field cannot change a declared delivery.
func Listener[C, H any](topic string, expected *lua.LType, message bool, build func(*lua.LType, bool) H) *Request[C, H] {
	handler := build(expected, message)
	return &Request[C, H]{
		Topic: topic, BufSize: 1, RetainOnUpgrade: true,
		Handler: handler, bound: handler, expected: expected, message: message, declared: true,
	}
}

// Delivery returns the binding captured at construction or the native handler.
func (r *Request[C, H]) Delivery() (handler H, expected *lua.LType, message, declared bool) {
	if r.declared {
		return r.bound, r.expected, r.message, true
	}
	return r.Handler, nil, false, false
}
