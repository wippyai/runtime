// SPDX-License-Identifier: MPL-2.0

package engine

import (
	"context"
	"sync"
	"sync/atomic"

	lua "github.com/wippyai/go-lua"
	"github.com/wippyai/runtime/api/payload"
	"github.com/wippyai/runtime/api/pid"
	luaapi "github.com/wippyai/runtime/api/runtime/lua"
	runtimelua "github.com/wippyai/runtime/runtime/lua"
	subscriptionreq "github.com/wippyai/runtime/runtime/lua/internal/subscription"
)

// TopicHandler processes incoming messages for a topic before channel delivery.
// Return value is what gets sent to the channel. Return nil to skip channel send.
type TopicHandler func(ctx context.Context, l *lua.LState, source pid.PID, topic string, payloads []payload.Payload) lua.LValue

type topicHandlerRegistration struct {
	handler    TopicHandler
	onDelivery bool
}

// subscribeContext manages topic-to-channel mappings.
// The subscription owns the channel - channels are created here, not by callers.
type subscribeContext struct {
	byTopic   map[string]*subscription
	byChannel map[*Channel]string
	nextID    uint64
	revision  atomic.Uint64 // changes whenever a topic can route to a different channel
	mu        sync.RWMutex
}

// A listener's validator includes its annotations and the local type bindings
// of its compiled module. The same shape alone does not guarantee that two
// validators accept the same payloads.
type listenerContract struct {
	expected *lua.LType
	message  bool
	declared bool
}

func (c listenerContract) matches(other listenerContract) bool {
	return c.declared == other.declared && c.message == other.message && c.expected.SameValidation(other.expected)
}

// add creates or returns an existing subscription for a topic.
// If the topic is already subscribed, returns the existing subscription.
// The bufSize parameter is only used when creating a new subscription.
// Subscription owns the channel - callers should not create channels.
func (m *subscribeContext) add(topic string, bufSize int) (*subscription, error) {
	sub, _, err := m.register(topic, bufSize, nil, nil)
	return sub, err
}

// addExisting attaches an externally owned channel without changing its handler.
func (m *subscribeContext) addExisting(topic string, ch *Channel) (*subscription, error) {
	if ch == nil {
		return nil, luaapi.ErrChannelNotFound
	}
	sub, _, err := m.register(topic, 0, ch, nil)
	return sub, err
}

// register checks channel identity and delivery semantics under the same lock.
// A nil contract retrieves a subscription without replacing its handler.
func (m *subscribeContext) register(topic string, bufSize int, ch *Channel, contract *listenerContract) (*subscription, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if existing, exists := m.byTopic[topic]; exists {
		if (ch != nil && existing.channel != ch) || (contract != nil && !existing.contract.matches(*contract)) {
			return nil, false, runtimelua.NewTopicAlreadySubscribedError(topic)
		}
		return existing, false, nil
	}

	if ch == nil {
		ch = NewChannel(bufSize)
		ch.listenerOwned = contract != nil && contract.declared
	} else if ch.listenerOwned || (contract != nil && contract.declared) {
		// A declared listener needs fresh queues. Native producers may
		// share their own channels, but cannot alias a listener's queues.
		return nil, false, runtimelua.NewTopicAlreadySubscribedError(topic)
	}
	sub := m.newSubscriptionLocked(topic, ch)
	if contract != nil {
		sub.contract = *contract
	}
	m.byTopic[topic] = sub
	m.byChannel[ch] = topic
	return sub, true, nil
}

func (m *subscribeContext) newSubscriptionLocked(topic string, ch *Channel) *subscription {
	m.revision.Add(1)
	m.nextID++
	return &subscription{topic: topic, channel: ch, id: m.nextID}
}

func (m *subscribeContext) remove(ch *Channel) error {
	_, err := m.removeAndReturnTopic(ch)
	return err
}

// removeAndReturnTopic removes a channel's subscription and returns the topic
// that was registered for it. Callers use the returned topic to clean up the
// matching handler entry via Process.RemoveTopicHandler.
func (m *subscribeContext) removeAndReturnTopic(ch *Channel) (string, error) {
	topic, _, err := m.removeAndReturnSubscription(ch)
	return topic, err
}

func (m *subscribeContext) removeAndReturnSubscription(ch *Channel) (string, *subscription, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	topic, exists := m.byChannel[ch]
	if !exists {
		return "", nil, luaapi.ErrChannelNotFound
	}
	sub := m.byTopic[topic]
	m.revision.Add(1)
	delete(m.byTopic, topic)
	delete(m.byChannel, ch)
	return topic, sub, nil
}

func (m *subscribeContext) get(topic string) (*subscription, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	sub, exists := m.byTopic[topic]
	return sub, exists
}

func (m *subscribeContext) hasChannel(ch *Channel) bool {
	m.mu.RLock()
	_, exists := m.byChannel[ch]
	m.mu.RUnlock()
	return exists
}

// match finds a subscription that matches the given topic.
// Only exact match - no glob patterns.
func (m *subscribeContext) match(topic string) (*subscription, bool) {
	m.mu.RLock()
	sub, exists := m.byTopic[topic]
	m.mu.RUnlock()
	return sub, exists
}

func (m *subscribeContext) snapshotAndClear() []*subscription {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.byTopic) == 0 {
		return nil
	}
	out := make([]*subscription, 0, len(m.byTopic))
	for _, sub := range m.byTopic {
		out = append(out, sub)
	}
	m.revision.Add(1)
	clear(m.byTopic)
	clear(m.byChannel)
	return out
}

// snapshotSubscriptions returns the live subscriptions without clearing the
// maps. Channel and handler removal stay with the owning step goroutine; this
// is used by Abort to invoke producer-stop cleanups from a non-step goroutine.
func (m *subscribeContext) snapshotSubscriptions() []*subscription {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if len(m.byTopic) == 0 {
		return nil
	}
	out := make([]*subscription, 0, len(m.byTopic))
	for _, sub := range m.byTopic {
		out = append(out, sub)
	}
	return out
}

// subscription links a topic to a channel.
type subscription struct {
	contract listenerContract
	channel  *Channel
	// Cleanup can be requested before the producer has finished registering
	// its hook (for example when a bounded relay overflows during startup).
	// Keep that request pending until the hook is installed instead of
	// consuming a one-shot guard while cleanup is nil.
	cleanup          func()
	topic            string
	id               uint64
	gen              atomic.Uint64
	cleanupMu        sync.Mutex
	cleanupRequested bool
	cleanupDone      bool
	retainOnUpgrade  bool
}

func (s *subscription) callCleanup() {
	if s == nil {
		return
	}
	s.cleanupMu.Lock()
	if s.cleanupDone {
		s.cleanupMu.Unlock()
		return
	}
	s.cleanupRequested = true
	cleanup := s.cleanup
	if cleanup != nil {
		s.cleanup = nil
		s.cleanupDone = true
	}
	s.cleanupMu.Unlock()

	if cleanup != nil {
		cleanup()
	}
}

// setCleanup installs a producer cleanup hook. A cleanup request that arrived
// before registration is fulfilled exactly once after the hook is visible.
// The callback always runs outside cleanupMu so it may safely tear down the
// subscription or call back into the process.
func (s *subscription) setCleanup(cleanup func()) {
	if s == nil || cleanup == nil {
		return
	}
	s.cleanupMu.Lock()
	if s.cleanupDone {
		s.cleanupMu.Unlock()
		return
	}
	s.cleanup = cleanup
	if s.cleanupRequested {
		s.cleanup = nil
		s.cleanupDone = true
		s.cleanupMu.Unlock()
		cleanup()
		return
	}
	s.cleanupMu.Unlock()
}

// SubscriptionFrame carries process-epoch, subscription-id, and generation
// guards for producer frames delivered through the normal subscription path.
type SubscriptionFrame struct {
	Payloads payload.Payloads
	Epoch    uint64
	SubID    uint64
	Gen      uint64
}

func NewSubscriptionFramePayload(f *SubscriptionFrame) payload.Payload {
	return payload.NewPayload(f, payload.Golang)
}

func subscriptionFrameFromPayloads(payloads payload.Payloads) (*SubscriptionFrame, bool) {
	if len(payloads) == 0 || payloads[0] == nil {
		return nil, false
	}
	frame, ok := payloads[0].Data().(*SubscriptionFrame)
	return frame, ok
}

// SubscribeRequest is yielded to request a topic subscription.
// If ExistingChannel is nil, subscription creates the channel.
// If ExistingChannel is set, it is used instead (for externally-owned channels).
// Native requests use Topic, BufSize, ExistingChannel and Handler. RetainOnUpgrade
// preserves unread messages across upgrades. HandlerOnDelivery is only for
// non-filtering formatters without side effects.
type SubscribeRequest struct {
	Handler         TopicHandler
	ExistingChannel *Channel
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
}

func (r *SubscribeRequest) delivery(values []lua.LValue) (TopicHandler, listenerContract) {
	if len(values) >= 2 {
		b, ok := values[len(values)-2].(*subscriptionreq.Listener[*SubscribeRequest, TopicHandler])
		if ok && b.Request == r {
			return b.Handler, listenerContract{expected: b.Expected, message: b.Message, declared: true}
		}
	}
	return r.Handler, listenerContract{}
}

func (r *SubscribeRequest) String() string       { return "<subscribe_request>" }
func (r *SubscribeRequest) Type() lua.LValueType { return lua.LTUserData }

// UnsubscribeRequest is yielded to unsubscribe a channel.
type UnsubscribeRequest struct {
	Channel *Channel
}

func (r *UnsubscribeRequest) String() string       { return "<unsubscribe_request>" }
func (r *UnsubscribeRequest) Type() lua.LValueType { return lua.LTUserData }
