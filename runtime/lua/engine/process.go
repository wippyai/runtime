// SPDX-License-Identifier: MPL-2.0

package engine

import (
	"container/list"
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	lua "github.com/wippyai/go-lua"
	"github.com/wippyai/runtime/api/attrs"
	ctxapi "github.com/wippyai/runtime/api/context"
	"github.com/wippyai/runtime/api/dispatcher"
	apierror "github.com/wippyai/runtime/api/error"
	"github.com/wippyai/runtime/api/payload"
	"github.com/wippyai/runtime/api/pid"
	"github.com/wippyai/runtime/api/process"
	"github.com/wippyai/runtime/api/registry"
	"github.com/wippyai/runtime/api/relay"
	"github.com/wippyai/runtime/api/runtime"
	luaapi "github.com/wippyai/runtime/api/runtime/lua"
	"github.com/wippyai/runtime/api/runtime/resource"
	"github.com/wippyai/runtime/api/topology"
	runtimelua "github.com/wippyai/runtime/runtime/lua"
	luaconv "github.com/wippyai/runtime/runtime/lua/engine/payload"
)

// processPool holds reusable Process structs with pre-allocated slices
var processPool = sync.Pool{
	New: func() any { return nil },
}

// ProcessOption configures a Process.
type ProcessOption func(*Process)

// WithScript sets the Lua script to execute (will be compiled on Start).
func WithScript(script, name string) ProcessOption {
	return func(p *Process) {
		p.script = script
		p.scriptName = name
	}
}

// WithProto sets a precompiled FunctionProto to execute (faster startup).
func WithProto(proto *lua.FunctionProto) ProcessOption {
	return func(p *Process) {
		p.proto = proto
	}
}

// ModuleBinder is a function that binds modules to a Lua state.
// Returns error if binding fails (e.g., dependency load error).
type ModuleBinder func(*lua.LState) error

// WithModuleBinder adds module binders via inline factory.
// For high-performance use cases, prefer creating a Factory directly.
func WithModuleBinder(binder ModuleBinder) ProcessOption {
	return func(p *Process) {
		if p.factory == nil {
			p.factory = &Factory{}
		}
		p.factory.moduleBinders = append(p.factory.moduleBinders, binder)
	}
}

// WithStateOptions sets custom Lua state options via inline factory.
// For high-performance use cases, prefer creating a Factory directly.
func WithStateOptions(opts lua.Options) ProcessOption {
	return func(p *Process) {
		if p.factory == nil {
			p.factory = &Factory{}
		}
		p.factory.stateOpts = &opts
	}
}

// Process implements scheduler.Process for Lua execution.
// Combines VM + CVM + Runner into a single unit.
// Module binders and state options are stored in Factory for sharing across processes.
type Process struct {
	ctx           context.Context
	linkDownError error
	execErr       error
	result        payload.Payload
	// Message queue limits apply only to messages that opt into bounded
	// retention through relay metadata. Ordinary process messages preserve
	// their historical behavior.
	messageQueueLimits     map[string]int64
	messageQueueItemLimits map[string]int
	mainTask               *Task
	upgradeRequest         *UpgradeRequest
	proto                  *lua.FunctionProto
	queue                  *TaskQueue
	factory                *Factory
	// pendingOutdated holds the single coalesced OUTDATED event awaiting
	// delivery to an upgradable process's events channel. Nil when none pending.
	pendingOutdated *topology.OutdatedEvent
	pendingYields   map[uint64]*Task
	channels        map[*Channel]int
	state           *lua.LState
	handlers        map[string]topicHandlerRegistration
	// stalledChans maps a channel to its earliest retained message sequence.
	// It also prevents a terminal from overtaking data during a flush.
	stalledChans           map[*Channel]uint64
	selectData             *selectDataBatch
	exported               map[string]*lua.LFunction
	messageQueueDiscarded  map[string]struct{}
	messageQueueOverflowed map[string]struct{}
	channelQueue           *TaskQueue
	subs                   *subscribeContext
	// messageQueueBytes accounts only messages that opt into a byte limit via
	// relay metadata. Ordinary process messages keep their historical behavior.
	messageQueueBytes     map[string]int64
	messageQueueItems     map[string]int
	script                string
	scriptName            string
	messageQueue          []queuedMessage
	upgradeMessages       []queuedMessage
	closedMailboxes       []*list.List // automatically closed mailboxes with unread buffers
	upgradeProducerTopics map[string]struct{}
	// Transient single-topic data-burst state, scoped to one Step.
	messageBatchTopic string
	yieldBuf          []*Task
	externalTasks     []*Task
	outTasks          []*Task
	threads           []*Task
	yieldSeq          uint64
	messageSeq        uint64
	scannedPrefix     int    // retained prefix checked by a general mailbox flush
	stallRevision     uint64 // subscription revision of the last mailbox scan
	// epoch is the monotonic incarnation counter. Incremented on every
	// Init / clearExecution / Close drain and on Abort. Producers stamp
	// every SubscriptionFrame with the epoch they were registered under;
	// deliverMessage compares atomically so frames from prior incarnations
	// are dropped without locking.
	epoch                 atomic.Uint64
	flushingMessages      bool
	messageBatchActive    bool
	canIndexSelect        bool
	trapLinks             bool
	upgradable            bool
	outdatedDelivered     bool
	outdatedRejected      bool
	outdatedRejectionSent bool
}

// queuedMessage stores a message waiting to be delivered
type queuedMessage struct {
	// Lease transfers the upstream EventQueue reservation into this mailbox.
	// It is released only when this queued message is delivered, discarded, or
	// the process execution is reset. A leased message is already bounded by
	// the upstream queue and therefore does not consume a second local budget.
	Lease        relay.RetentionLease
	Source       pid.PID
	Topic        string
	Payloads     []payload.Payload
	MaxItems     int
	PayloadBytes int64
	MaxBytes     int64
	sequence     uint64
}

// GetProcess retrieves the Process from LState via Owner.
// Returns nil if Owner is not set or not a Process.
func GetProcess(l *lua.LState) *Process {
	if l.G == nil || l.G.Owner == nil {
		return nil
	}
	p, _ := l.G.Owner.(*Process)
	return p
}

// Subscribe creates or returns an existing subscription for a topic.
// The subscription owns the channel - it is created internally.
// Returns the channel for the subscription.
func (p *Process) Subscribe(topic string, bufSize int) (*Channel, error) {
	if p.subs == nil {
		return nil, runtimelua.ErrProcessContextNotAvailable
	}
	sub, err := p.subs.add(topic, bufSize)
	if err != nil {
		return nil, err
	}
	return sub.channel, nil
}

// SubscribeExisting registers an externally-owned channel for a topic.
// Used by modules that manage their own channel lifecycle (events, timer,
// websocket, etc.). A full bounded buffer with no waiting receiver retains the
// message in messageQueue and redelivers it in order on a later flush, so a
// slow consumer receives every message losslessly.
// Returns an error if the topic already uses another channel or the channel
// belongs to a Lua listener on a different topic.
func (p *Process) SubscribeExisting(topic string, ch *Channel) error {
	if p.subs == nil {
		return runtimelua.ErrProcessContextNotAvailable
	}
	_, err := p.subs.addExisting(topic, ch)
	return err
}

// SubscribeRouted creates a subscription for a producer-driven topic and
// returns the owned channel, its subscription id, and a pointer to the
// subscription's atomic generation counter.
//
// External producers (clock timers/tickers) stamp every SubscriptionFrame
// with the process epoch, the returned subID, and the generation read from
// genRef at fire time. deliverMessage drops frames whose epoch/subID/gen no
// longer match the live subscription, so stale arms from a reset or a
// recycled process incarnation never reach the channel.
//
// Must be called on the step goroutine.
func (p *Process) SubscribeRouted(topic string, bufSize int) (ch *Channel, subID uint64, genRef *atomic.Uint64, err error) {
	if p.subs == nil {
		return nil, 0, nil, runtimelua.ErrProcessContextNotAvailable
	}
	sub, err := p.subs.add(topic, bufSize)
	if err != nil {
		return nil, 0, nil, err
	}
	return sub.channel, sub.id, &sub.gen, nil
}

// SetSubscriptionCleanup attaches a producer cleanup closure to a channel's
// subscription. The closure is called at most once by closeChannel/drain.
func (p *Process) SetSubscriptionCleanup(ch *Channel, fn func()) bool {
	if p.subs == nil || ch == nil {
		return false
	}
	p.subs.mu.Lock()
	topic, ok := p.subs.byChannel[ch]
	if !ok {
		p.subs.mu.Unlock()
		return false
	}
	sub := p.subs.byTopic[topic]
	if sub == nil {
		p.subs.mu.Unlock()
		return false
	}
	overflowed := false
	if _, exists := p.messageQueueOverflowed[topic]; exists {
		overflowed = true
	}
	p.subs.mu.Unlock()
	sub.setCleanup(fn)
	// If admission overflowed before the Lua subscription yield completed,
	// stop the source as soon as its cleanup hook becomes available. Do this
	// outside the subscription lock because cleanup may unsubscribe the same
	// channel.
	if overflowed {
		sub.callCleanup()
	}
	return true
}

// BumpSubscriptionGen advances the generation for a channel subscription.
func (p *Process) BumpSubscriptionGen(ch *Channel) (uint64, bool) {
	if p.subs == nil || ch == nil {
		return 0, false
	}
	p.subs.mu.RLock()
	topic, ok := p.subs.byChannel[ch]
	var sub *subscription
	if ok {
		sub = p.subs.byTopic[topic]
	}
	p.subs.mu.RUnlock()
	if sub == nil {
		return 0, false
	}
	return sub.gen.Add(1), true
}

// UnsubscribeChannel detaches a channel from the topic subscription
// map, removes the matching topic handler, and closes the channel.
// Mirrors the unlisten yield path but is callable directly from Go
// modules whose Lua API exposes a :close() method (events, websocket,
// etc.). Returns true if a subscription was found and removed.
//
// Must be called on the step goroutine.
func (p *Process) UnsubscribeChannel(ch *Channel) bool {
	return p.closeChannel(ch)
}

// closeChannel performs the idempotent subscription cleanup cascade for a
// channel on the step goroutine.
func (p *Process) closeChannel(ch *Channel) bool {
	return p.closeSubscription(ch, false)
}

func (p *Process) closeSubscription(ch *Channel, retainUnread bool) bool {
	if ch == nil || p.subs == nil {
		return false
	}
	topic, sub, err := p.subs.removeAndReturnSubscription(ch)
	if err != nil {
		return false
	}
	delete(p.stalledChans, ch)
	p.RemoveTopicHandler(topic)
	if sub != nil {
		if retainUnread && sub.retainOnUpgrade && ch.buffer.Len() > 0 {
			p.retainClosedMailbox(ch.buffer)
		}
		sub.gen.Add(1)
		sub.callCleanup()
	}
	if p.topicHasBoundedMessages(topic) {
		if p.flushingMessages {
			if p.messageQueueDiscarded == nil {
				p.messageQueueDiscarded = make(map[string]struct{})
			}
			p.messageQueueDiscarded[topic] = struct{}{}
		} else {
			p.discardMessageTopic(topic)
		}
	}
	if !ch.IsClosed() {
		p.applyExternalChannelResult(ch.Close(nil))
	}
	return true
}

func (p *Process) drainSubscriptionChannels() {
	// Bump the incarnation counter so any in-flight producer frame stamped
	// with the prior epoch is dropped by deliverMessage on arrival. Guards
	// recycled processes (process pooling) against stale signals.
	p.epoch.Add(1)
	if p.subs == nil {
		return
	}
	for _, sub := range p.subs.snapshotAndClear() {
		if sub == nil {
			continue
		}
		p.RemoveTopicHandler(sub.topic)
		sub.gen.Add(1)
		sub.callCleanup()
		if sub.channel != nil && !sub.channel.IsClosed() {
			p.applyExternalChannelResult(sub.channel.Close(nil))
		}
	}
}

// SetTopicHandler registers a handler for a topic.
func (p *Process) SetTopicHandler(topic string, handler TopicHandler) {
	p.setTopicHandler(topic, handler, false)
}

func (p *Process) setTopicHandler(topic string, handler TopicHandler, onDelivery bool) {
	p.stallRevision = 0
	if p.handlers == nil {
		p.handlers = make(map[string]topicHandlerRegistration, 4)
	}
	p.handlers[topic] = topicHandlerRegistration{handler: handler, onDelivery: onDelivery}
}

// GetTopicHandler retrieves a handler for a topic.
func (p *Process) GetTopicHandler(topic string) (TopicHandler, bool) {
	if p.handlers == nil {
		return nil, false
	}
	h, ok := p.handlers[topic]
	return h.handler, ok
}

// RemoveTopicHandler removes a handler for a topic.
func (p *Process) RemoveTopicHandler(topic string) {
	delete(p.handlers, topic)
}

// SetTrapLinks enables or disables trapping of LINK_DOWN events.
// When false (default), process terminates when linked process fails.
// When true, process receives LINK_DOWN event and can handle it.
func (p *Process) SetTrapLinks(trap bool) {
	if p.trapLinks != trap {
		p.stallRevision = 0 // queued LINK_DOWN events must be reconsidered
	}
	p.trapLinks = trap
}

// IsTrapLinks returns whether LINK_DOWN events are trapped.
func (p *Process) IsTrapLinks() bool {
	return p.trapLinks
}

// SetUpgradable enables or disables delivery of OUTDATED events.
// When false (default), an OUTDATED event is dropped silently.
// When true, the process receives the OUTDATED event and can hot-swap via
// process.upgrade.
func (p *Process) SetUpgradable(upgradable bool) {
	p.upgradable = upgradable
}

// IsUpgradable returns whether OUTDATED events are delivered.
func (p *Process) IsUpgradable() bool {
	return p.upgradable
}

// ChannelQueue returns the channel layer task queue, creating it if needed.
func (p *Process) ChannelQueue() *TaskQueue {
	if p.channelQueue == nil {
		p.channelQueue = NewTaskQueue()
	}
	return p.channelQueue
}

// Epoch returns the process incarnation counter. Routed producers stamp
// every SubscriptionFrame with the epoch captured at subscribe time;
// deliverMessage drops frames whose epoch no longer matches, so signals
// from a prior incarnation (process pooling, Abort) never reach a recycled
// subscription.
func (p *Process) Epoch() uint64 {
	return p.epoch.Load()
}

// HasSubscriptions returns true if there are active subscriptions.
//
// Subscriptions anchored to external producers (timers, websocket, http
// stream) keep the deadlock detector idle (rather than killing the process)
// while it waits on a timer / websocket / etc.
func (p *Process) HasSubscriptions() bool {
	if p.subs != nil {
		p.subs.mu.RLock()
		hasSubs := len(p.subs.byTopic) > 0
		p.subs.mu.RUnlock()
		if hasSubs {
			return true
		}
	}
	return false
}

// LiveSubscriptionCount returns the number of topic subscriptions currently
// registered on the process. A one-shot subscription (funcs/contract async
// future, time.after) is reclaimed on terminal delivery, so a long-lived
// actor that calls many functions sequentially keeps this near the count of
// concurrently-pending calls rather than growing without bound.
func (p *Process) LiveSubscriptionCount() int {
	if p.subs == nil {
		return 0
	}
	p.subs.mu.RLock()
	n := len(p.subs.byTopic)
	p.subs.mu.RUnlock()
	return n
}

// LiveChannelSubscriptionCount returns the size of the channel-to-topic index.
// It is maintained in lockstep with byTopic; a value that diverges from
// LiveSubscriptionCount after unsubscribe is a half-removed-subscription leak.
func (p *Process) LiveChannelSubscriptionCount() int {
	if p.subs == nil {
		return 0
	}
	p.subs.mu.RLock()
	n := len(p.subs.byChannel)
	p.subs.mu.RUnlock()
	return n
}

// TopicHandlerCount returns the number of registered topic handlers. Handlers
// are installed by Go-side subscriptions (message-mode listen, events,
// websocket, async futures) and must be removed on unsubscribe / drain; a value
// that climbs across listen/unlisten cycles is an orphan-handler leak.
//
// The handlers map is owned by the step goroutine. Read it only when no step is
// in flight (e.g. after the scheduler worker pool is stopped).
func (p *Process) TopicHandlerCount() int {
	return len(p.handlers)
}

var _ process.StatsProvider = (*Process)(nil)

// Stats implements process.StatsProvider. The scheduler collects these after
// each Step when stats are enabled, exposing per-process liveness counters for
// inspection. Subscriptions count one-shot async futures still awaiting a
// result; a value that climbs without bound for an actor in a call loop is the
// subscription-leak signature.
func (p *Process) Stats() attrs.Attributes {
	bag := attrs.NewBag()
	bag.Set("subscriptions", p.LiveSubscriptionCount())
	bag.Set("threads", len(p.threads))
	bag.Set("channels", len(p.channels))
	return bag
}

// Abort cancels all external producers without touching Lua channel state.
// Safe to call from a non-step goroutine — e.g. the scheduler when a
// process context is cancelled. The actual channel/handler cleanup is
// performed by drainSubscriptionChannels on the next Init / clearExecution /
// Close, on the owning step goroutine.
func (p *Process) Abort() {
	// Invalidate every in-flight frame from this incarnation. Any
	// SubscriptionFrame stamped with the pre-Abort epoch arriving after
	// this point is dropped by deliverMessage's epoch check.
	p.epoch.Add(1)
	if p.subs == nil {
		return
	}
	// Invoke producer-stop cleanups so external producers (timers, ws read
	// loops, async futures) stop. cleanupOnce makes this idempotent with the
	// owning thread's drainSubscriptionChannels, which still owns map and
	// channel teardown.
	for _, sub := range p.subs.snapshotSubscriptions() {
		sub.callCleanup()
	}
}

// NewProcess creates a new Lua process with options.
// Uses Factory internally to ensure state is properly initialized.
// Returns error if module binding fails.
func NewProcess(opts ...ProcessOption) (*Process, error) {
	// Try to get from pool
	var p *Process
	if pooled := processPool.Get(); pooled != nil {
		p = pooled.(*Process)
		// Reset factory for new options
		p.factory = &Factory{}
	} else {
		// Create new with pre-allocated slices
		p = &Process{
			factory:       &Factory{},
			threads:       make([]*Task, 0, 4),
			queue:         NewTaskQueue(),
			yieldBuf:      make([]*Task, 0, 4),
			externalTasks: make([]*Task, 0, 8),
			outTasks:      make([]*Task, 0, 8),
		}
	}

	// Apply options
	for _, opt := range opts {
		opt(p)
	}

	// Merge options into factory
	p.factory.proto = p.proto
	p.factory.script = p.script
	p.factory.scriptName = p.scriptName

	// Initialize state via factory
	state, err := p.factory.CreateState()
	if err != nil {
		return nil, err
	}
	p.state = state

	return p, nil
}

// Init starts execution of a method with context and input payloads.
// State must be initialized by Factory - processes are created via Factory.Create().
// Only one Execute can run at a time per process - results come from Step(StepDone).
// If method is specified, the script is run once to get module table, then the method is called.
func (p *Process) Init(ctx context.Context, method string, input payload.Payloads) error {
	if p.state == nil {
		return runtimelua.ErrStateNotInitialized
	}

	// Drain any subscription state left over from a previous execution
	// (process pooling) before clearing other maps. drainSubscriptionChannels
	// bumps the epoch so any in-flight producer frames from the prior
	// incarnation are dropped on arrival.
	p.drainSubscriptionChannels()

	// Clear state from previous execution (for pooled processes)
	p.resetTaskStorage()
	p.mainTask = nil
	p.pendingYields = nil
	p.upgradeRequest = nil
	clear(p.upgradeMessages)
	p.upgradeMessages = nil
	clear(p.closedMailboxes)
	p.closedMailboxes = nil
	p.upgradeProducerTopics = nil

	// Set context for this execution
	p.ctx = ctx
	p.state.SetContext(ctx)

	// Set Owner for fast access from modules
	p.state.G.Owner = p

	// Create and store resource.Store in FrameContext
	store := resource.NewStore()
	if err := resource.SetStore(ctx, store); err != nil {
		// Process owns LState lifecycle and always releases it in Close().
		// Do not close here to avoid duplicate pool returns on init failures.
		return runtimelua.NewStoreResourcesError(err)
	}

	// Initialize channel and subscription state
	if p.channels == nil {
		p.channels = make(map[*Channel]int, 4)
	} else {
		clear(p.channels)
	}
	if p.subs == nil {
		p.subs = &subscribeContext{
			byTopic:   make(map[string]*subscription, 4),
			byChannel: make(map[*Channel]string, 4),
		}
	} else {
		clear(p.subs.byTopic)
		clear(p.subs.byChannel)
	}
	clear(p.handlers)

	// Clear message queue and all accounting, including payload references in
	// the retained backing array. Processes are pooled, so truncating the slice
	// alone would keep the previous execution's data alive.
	p.clearMessageQueue()
	p.pendingOutdated = nil
	p.outdatedDelivered = false
	p.outdatedRejected = false
	p.outdatedRejectionSent = false

	// Seal the frame - no more modifications allowed after this
	if fc := ctxapi.FrameFromContext(ctx); fc != nil {
		fc.Seal()
	}

	// Decode all arguments before running a module initializer or scheduling
	// a task. A failed conversion must not invoke the handler with nil.
	var args []lua.LValue
	if len(input) != 0 {
		args = make([]lua.LValue, len(input))
		for i, pl := range input {
			v, err := decodeLuaValue(ctx, pl)
			if err != nil {
				return fmt.Errorf("decode Lua argument %d: %w", i+1, err)
			}
			args[i] = v
		}
	}

	// Determine which function to execute
	var fn *lua.LFunction

	// If method specified, try to use cached function or extract from module
	if method != "" {
		if p.exported != nil {
			if cached, ok := p.exported[method]; ok {
				fn = cached
			}
		}

		// No cached function - need to run script to get module and extract method
		if fn == nil {
			if err := p.extractMethod(method); err != nil {
				return err
			}
			fn = p.exported[method]
		}
	} else {
		// No method - run the script directly (legacy behavior)

		if p.proto != nil {
			fn = p.state.LoadProto(p.proto)
		} else if p.script != "" {
			var err error
			fn, err = p.state.Load(strings.NewReader(p.script), p.scriptName)
			if err != nil {
				return runtimelua.NewLoadScriptError(err)
			}
		} else {
			return luaapi.ErrNoScriptOrProto
		}
	}

	// Create main task
	p.mainTask = p.createTask(fn)
	p.mainTask.Resumed = args

	return nil
}

// extractMethod runs the script to get module table and extracts the method function.
func (p *Process) extractMethod(method string) error {
	// Load script function
	var scriptFn *lua.LFunction

	if p.proto != nil {
		scriptFn = p.state.LoadProto(p.proto)
	} else if p.script != "" {
		var err error
		scriptFn, err = p.state.Load(strings.NewReader(p.script), p.scriptName)
		if err != nil {
			return runtimelua.NewLoadScriptError(err)
		}
	} else {
		return luaapi.ErrNoScriptOrProto
	}

	// Run script synchronously to get module table
	if err := p.state.CallByParam(lua.P{
		Fn:      scriptFn,
		NRet:    1,
		Protect: true,
	}); err != nil {
		var raised *lua.Error
		if errors.As(err, &raised) {
			return toAPIError(raised)
		}
		return runtimelua.NewExecuteScriptError(err)
	}

	// Get return value
	ret := p.state.Get(-1)
	p.state.Pop(1)

	// Initialize exported map
	if p.exported == nil {
		p.exported = make(map[string]*lua.LFunction)
	}

	// Extract function from return value
	var fn *lua.LFunction
	switch v := ret.(type) {
	case *lua.LFunction:
		// Script returned function directly
		fn = v
	case *lua.LTable:
		// Script returned module table - extract method by name
		val := v.RawGetString(method)
		if val.Type() == lua.LTFunction {
			fn = val.(*lua.LFunction)
		}
	}

	if fn == nil {
		return runtimelua.NewMethodNotFoundError(method)
	}

	p.exported[method] = fn
	return nil
}

// IsOutdated reports whether this incarnation has received a code-change signal.
func (p *Process) IsOutdated() bool {
	return p.outdatedDelivered || p.outdatedRejected || p.pendingOutdated != nil
}

// Step advances the process by one iteration.
// events contains yield completions and messages from the scheduler.
// out is the scheduler-owned buffer where the process writes yields and status.
func (p *Process) Step(events []process.Event, out *process.StepOutput) (stepErr error) {
	defer func() {
		if (out.IsDone() || stepErr != nil) && p.IsOutdated() {
			out.DoneOutdated(out.Result())
		}
	}()

	// Distribute completions before admitting messages, as before. Two passes
	// preserve that ordering without an intermediate package slice per Step.
	for _, ev := range events {
		if ev.Type == process.EventYieldComplete && len(p.pendingYields) > 0 {
			p.distributeEvent(ev)
		}
	}

	// Add incoming messages to queue first (before any processing)
	for _, ev := range events {
		if ev.Type != process.EventMessage {
			continue
		}
		pkg, ok := ev.Data.(*relay.Package)
		if !ok {
			continue
		}
		for _, msg := range pkg.Messages {
			if msg == nil {
				continue
			}
			p.enqueueMessage(queuedMessage{
				Source:       pkg.Source,
				Topic:        msg.Topic,
				Payloads:     msg.Payloads,
				MaxItems:     msg.MaxItems,
				PayloadBytes: msg.PayloadBytes,
				MaxBytes:     msg.MaxBytes,
				Lease:        msg.TakeRetentionLease(),
			})
		}
		relay.ReleasePackage(pkg)
	}
	if base := p.beginMessageBatch(); base != nil {
		defer p.finishMessageBatch(base)
	} else if len(p.messageQueue) >= minSelectBatch {
		p.canIndexSelect = true
		defer p.finishSelectDataBatch()
	}

	// Process in a loop until stable (no new subscriptions trigger channel work)
	var externalTasks []*Task
	var err error

	// Clear externalTasks ONCE at start of Step (not in processChannelYields)
	// This prevents losing external yields when loop continues due to subscriptions
	p.externalTasks = p.externalTasks[:0]

	for {
		// Flush any pending messages to subscribed channels BEFORE processing
		// This ensures messages that arrived while tasks were blocked get delivered
		if p.subs != nil {
			p.flushMessageQueue(p.subs, nil)
		}

		if p.outdatedRejected && !p.outdatedRejectionSent {
			if err := p.notifyRejectedOutdated(); err != nil {
				p.clearExecution()
				out.Done(nil)
				return toAPIError(err)
			}
			p.outdatedRejectionSent = true
		}

		// Check if LINK_DOWN triggered termination (trap_links=false)
		if p.linkDownError != nil {
			p.clearExecution()
			out.Done(nil)
			return toAPIError(p.linkDownError)
		}

		// Process channel yields (inner layer)
		externalTasks, err = p.processChannelYields()
		if err != nil {
			p.clearExecution()
			out.Done(nil)
			return toAPIError(err)
		}
		if p.upgradeRequest != nil {
			break // do not resume another old-code task after the upgrade boundary
		}

		// Process subscribe yields (outer layer) - may add tasks to queue
		var hadSubscriptions bool
		externalTasks, hadSubscriptions, err = p.processSubscribeYields(externalTasks)
		if err != nil {
			p.clearExecution()
			out.Done(nil)
			return toAPIError(err)
		}

		// Sync p.externalTasks with local externalTasks after processSubscribeYields
		// This ensures that if loop continues, processChannelYields starts fresh
		// with only the unhandled tasks (subscription yields were removed)
		p.externalTasks = externalTasks

		// Continue looping if subscriptions were handled (may have added tasks)
		// or if queue has tasks to process.
		//
		// Final flush before break: processChannelYields may have parked
		// receivers whose matching messages were left in messageQueue by an
		// earlier flush. Without this retry those messages would sit until
		// the next external event resumed the process — breaking
		// rendezvous delivery on system topics like @pid/events.
		if !hadSubscriptions && p.queue.IsEmpty() {
			if p.subs != nil && (len(p.messageQueue) > 0 || p.pendingOutdated != nil) {
				p.flushMessageQueue(p.subs, nil)
				if !p.queue.IsEmpty() {
					continue
				}
			}
			break
		}
	}

	// Check for upgrade request
	if p.upgradeRequest != nil {
		req := p.upgradeRequest
		p.upgradeRequest = nil
		p.captureUpgradeMessages()
		p.clearExecution()
		out.SetUpgrade(&process.UpgradeRequest{
			Source: req.Source,
			Input:  req.Input,
		})
		return nil
	}

	// Check completion
	if len(externalTasks) == 0 && p.queue.IsEmpty() && len(p.threads) == 0 {
		result := p.result
		execErr := p.execErr
		p.clearExecution()
		out.Done(result)
		return toAPIError(execErr)
	}

	// Initialize pendingYields map if needed
	if p.pendingYields == nil {
		p.pendingYields = make(map[uint64]*Task, 4)
	}

	// Convert external yields to commands
	yieldCount := 0
	for _, task := range externalTasks {
		if len(task.Yielded) == 0 {
			p.queue.Push(task)
			continue
		}

		// Check for scheduler commands in yielded values
		cmd := p.yieldToCommand(task)
		if cmd != nil {
			p.yieldSeq++
			p.pendingYields[p.yieldSeq] = task
			out.Yield(cmd, p.yieldSeq)
			yieldCount++
		} else {
			p.queue.Push(task)
		}
	}

	// Determine status
	switch {
	case yieldCount == 0 && !p.queue.IsEmpty():
		out.Continue()
	case yieldCount == 0 && len(p.threads) > 0:
		// Check if we're waiting for external operations
		switch {
		case len(p.pendingYields) > 0:
			// Still waiting for previously dispatched yields - stay blocked.
			out.WaitForYields()
		case p.HasSubscriptions() || len(p.channels) > 0:
			out.Idle()
		default:
			p.clearExecution()
			out.Done(nil)
			return &luaapi.DeadlockError{
				ThreadCount: len(p.threads),
				Message:     "all coroutines blocked with no pending operations",
			}
		}
	case yieldCount > 0:
		out.WaitForYields()
	}

	return nil
}

// State returns the underlying Lua state.
func (p *Process) State() *lua.LState {
	return p.state
}

// GetTask retrieves a Task by its thread state.
func (p *Process) GetTask(thread *lua.LState) (*Task, error) {
	for _, task := range p.threads {
		if task.Thread() == thread {
			return task, nil
		}
	}
	return nil, luaapi.ErrTaskNotFound
}

// GetTasks returns all tasks.
func (p *Process) GetTasks() []*Task {
	return p.threads
}

// Queue returns the task queue.
func (p *Process) Queue() *TaskQueue {
	return p.queue
}

// processChannelYields handles channel operations internally.
func (p *Process) processChannelYields() ([]*Task, error) {
	// Fast path: no channels, run vmStep directly
	if p.channels == nil {
		return p.vmStep(p.queue.Drain()...)
	}

	channels := p.channels
	channelQueue := p.ChannelQueue()

	// Transfer tasks from process queue to channel queue
	for _, task := range p.queue.Drain() {
		channelQueue.Push(task)
	}

	// Process all queued tasks
	boot := true
	for !channelQueue.IsEmpty() || boot {
		boot = false

		// Run through VM step
		vmTasks, err := p.vmStep(channelQueue.Drain()...)
		if err != nil {
			return nil, err
		}

		// Process each yielded task
		for _, task := range vmTasks {
			if len(task.Yielded) == 0 {
				continue
			}

			// Check if yield is a channel operation
			value := task.Yielded[len(task.Yielded)-1]
			result, ok := value.(*ChannelResult)
			if !ok {
				p.externalTasks = append(p.externalTasks, task)
				continue
			}

			// Update channel references
			p.updateChannelRefs(channels, result.Block, result.Release)

			// Process updates from channel operation
			if result.Yields {
				for _, upd := range result.GetUpdates() {
					if upd.State == nil {
						continue
					}

					t, err := p.GetTask(upd.State)
					if err != nil {
						ReleaseResult(result)
						return nil, runtimelua.NewTaskNotFoundForChannelError(err)
					}

					if upd.Error != nil {
						t.ResumeWith(lua.LNil, lua.WrapError(upd.Error, "channel update"))
					} else {
						t.ResumeWith(upd.GetResult()...)
						t.takeDelivery(upd)
					}

					channelQueue.Push(t)
				}
			}

			ReleaseResult(result)
		}
	}

	return p.externalTasks, nil
}

// updateChannelRefs handles reference counting for channels.
func (p *Process) updateChannelRefs(channels map[*Channel]int, blocks, releases []*Channel) {
	for _, ch := range blocks {
		if _, exists := channels[ch]; !exists {
			channels[ch] = 0
		}
		channels[ch]++
	}

	for _, ch := range releases {
		if _, exists := channels[ch]; exists {
			channels[ch]--
			if channels[ch] == 0 {
				delete(channels, ch)
			}
		}
	}
}

// applyExternalChannelResult applies a ChannelResult produced by an external
// send or close (i.e. one issued from deliverMessage or the unsubscribe
// handler, not from a Lua-side channel op).
//
// It updates channel block/release refcounts on p.channels, wakes blocked
// tasks via p.queue, and releases the pooled result exactly once.
//
// Must be called on the step goroutine. Safe with a nil result.
func (p *Process) applyExternalChannelResult(result *ChannelResult) {
	p.applyChannelResult(result, nil)
}

func (p *Process) applyChannelResult(result *ChannelResult, message *queuedMessage) {
	if result == nil {
		return
	}
	if p.channels != nil {
		p.updateChannelRefs(p.channels, result.Block, result.Release)
	}
	for _, upd := range result.GetUpdates() {
		if upd == nil || upd.State == nil {
			continue
		}
		t, err := p.GetTask(upd.State)
		if err != nil {
			continue
		}
		if upd.Error != nil {
			t.ResumeWith(lua.LNil, lua.WrapError(upd.Error, "external channel op"))
		} else {
			t.ResumeWith(upd.GetResult()...)
			// A sole receiver must observe this delivery before it can request
			// upgrade or spawn another task. Only a sibling can upgrade first.
			if message != nil && len(p.threads) > 1 {
				t.rememberDelivery(message)
			}
			t.takeDelivery(upd)
		}
		p.queue.Push(t)
	}
	ReleaseResult(result)
}

// processSubscribeYields handles subscribe/unsubscribe yields.
// Returns tasks not handled, whether any subscriptions were processed, and error.
// Message queue is managed by Step() before calling this.
//
//nolint:unparam // error return kept for API consistency
func (p *Process) processSubscribeYields(tasks []*Task) ([]*Task, bool, error) {
	if p.subs == nil {
		return tasks, false, nil
	}

	subs := p.subs
	hadSubscriptions := false

	// Handle subscribe/unsubscribe yields from incoming tasks
	p.outTasks = p.outTasks[:0]
	for _, task := range tasks {
		if len(task.Yielded) == 0 {
			p.outTasks = append(p.outTasks, task)
			continue
		}

		lastYield := task.Yielded[len(task.Yielded)-1]

		// Handle subscribe request
		if req, ok := lastYield.(*SubscribeRequest); ok {
			hadSubscriptions = true
			handler, binding := req.delivery(task.Yielded)
			var contract *listenerContract
			if binding.declared || handler != nil {
				contract = &binding
			}
			sub, created, err := subs.register(req.Topic, req.BufSize, req.ExistingChannel, contract)
			if err != nil {
				var conflict apierror.Error
				if binding.declared && errors.As(err, &conflict) && conflict.Kind() == apierror.AlreadyExists {
					task.resumeError = lua.WrapErrorWithMetadata(conflict, "subscribe", runtimelua.ErrorMetadata)
				} else {
					task.ResumeWith(lua.LNil, lua.WrapError(err, "subscribe"))
				}
			} else {
				sub.retainOnUpgrade = sub.retainOnUpgrade || req.RetainOnUpgrade
				if handler != nil && (created || !binding.declared) {
					p.setTopicHandler(req.Topic, handler, req.HandlerOnDelivery && !binding.declared)
				}

				// Flush queued messages for this topic BEFORE returning channel
				p.flushMessageQueue(subs, nil)

				// Wrap channel as userdata if not already wrapped
				chValue := sub.channel.Value()
				if chValue == nil {
					PushChannel(task.thread, sub.channel)
					chValue = task.thread.Get(-1)
					task.thread.Pop(1)
				}
				task.ResumeWith(chValue)
			}
			p.queue.Push(task)
			continue
		}

		// Handle unsubscribe request
		if req, ok := lastYield.(*UnsubscribeRequest); ok {
			if !p.closeChannel(req.Channel) {
				task.ResumeWith(lua.LFalse, lua.WrapError(luaapi.ErrChannelNotFound, "unsubscribe"))
			} else {
				task.ResumeWith(lua.LTrue)
			}
			p.queue.Push(task)
			continue
		}

		p.outTasks = append(p.outTasks, task)
	}

	return p.outTasks, hadSubscriptions, nil
}

// prepareChannelReceive makes an admitted message available to the channel
// currently being considered by select, without registering a waiting task.
func (p *Process) prepareChannelReceive(ch *Channel) {
	// A receiver already registered on this channel takes the next message
	// during the scheduler's flush. Here the current select is the receiver.
	if ch.recvq.Len() == 0 && p.subs != nil && (len(p.messageQueue) > 0 || p.pendingOutdated != nil) && p.subs.hasChannel(ch) {
		p.flushMessageQueue(p.subs, ch)
	}
}

// flushMessageQueue delivers queued messages to subscribed channels. A
// receiving channel can accept one value for the select testing its readiness.
// Messages that can't be delivered stay in the queue, preserving order.
//
// Invariant: for any channel, a terminal must not overtake data retained on
// that same channel. A message retained for a full bounded buffer records the
// channel in stalledChans; a later channel-closing message (terminal) for it is
// then held until the backlog drains. Pure data is not held, so an
// undeliverable message does not block unrelated later sends to the channel.
func (p *Process) flushMessageQueue(subs *subscribeContext, receiving *Channel) {
	if len(p.messageQueue) > 0 && !p.flushMessageBatch(subs, receiving) {
		p.flushMixedQueue(subs, receiving)
	}

	// A coalesced OUTDATED event lives outside the queue in a single slot and is
	// delivered here so it reaches a receiver that subscribes after it arrived.
	if p.pendingOutdated != nil {
		p.tryDeliverPendingOutdated(subs, receiving)
	}
}

// A general flush already tried the retained prefix. Appending a message
// cannot make it deliverable. A receiver, buffer space, closure or routing
// change can. Check each blocked channel once instead of every payload.
func (p *Process) prefixStillBlocked(revision uint64) bool {
	if p.scannedPrefix == 0 || p.scannedPrefix > len(p.messageQueue) || p.stallRevision != revision {
		return false
	}
	for ch := range p.stalledChans {
		if ch.IsClosed() || ch.CanSend() {
			return false
		}
	}
	return true
}

func (p *Process) flushMixedQueue(subs *subscribeContext, receiving *Channel) {
	// Queued sequence numbers survive compaction and upgrades. After a
	// scan, each destination points to its earliest retained message.
	// Only the appended suffix needs routing while the prefix is blocked.
	revision := subs.revision.Load()
	if p.selectData != nil && (receiving == nil || p.stallRevision != revision) {
		p.finishSelectDataBatch()
		if len(p.messageQueue) == 0 {
			return
		}
	}
	queued := p.messageQueue
	start := 0
	if receiving == nil && p.prefixStillBlocked(revision) {
		start = p.scannedPrefix
		if start == len(queued) {
			return
		}
	} else if receiving != nil && revision != 0 && p.stallRevision == revision &&
		(p.scannedPrefix == 0 || p.scannedPrefix == len(queued)) {
		p.scannedPrefix = 0
		first, exists := p.stalledChans[receiving]
		if !exists {
			return
		}
		if p.selectData != nil {
			p.receiveSelectData(subs, receiving)
			return
		}
		if first > queued[0].sequence {
			start = sort.Search(len(queued), func(i int) bool { return queued[i].sequence >= first })
		}
		if p.canIndexSelect && len(queued)-start >= minSelectBatch {
			p.canIndexSelect = false
			p.selectData = p.indexSelectData(subs)
			if p.selectData != nil {
				p.receiveSelectData(subs, receiving)
				return
			}
		}
		delete(p.stalledChans, receiving)
	} else {
		clear(p.stalledChans)
	}
	p.scannedPrefix = 0
	p.stallRevision = revision // callbacks below may invalidate it
	remaining := queued[:start]
	p.flushingMessages = true
	for _, qm := range queued[start:] {
		if p.deliverMessage(subs, receiving, qm) {
			remaining = append(remaining, qm) // retain in queue
		} else {
			p.releaseQueuedMessage(qm)
		}
	}
	p.flushingMessages = false
	p.messageQueue = remaining
	clear(queued[len(remaining):])
	p.finishDiscardedTopics()
	if receiving == nil && p.stallRevision == revision {
		p.scannedPrefix = len(p.messageQueue)
	}
}

// clearMessageQueue releases queued payload references before truncating the
// reusable slice. This is required on both execution reset and process-pool
// reuse; otherwise a single large message remains reachable through the
// backing array until that slice grows past its old capacity.
func (p *Process) clearMessageQueue() {
	p.scannedPrefix = 0
	p.stallRevision = 0
	for _, qm := range p.messageQueue {
		p.releaseQueuedMessage(qm)
	}
	clear(p.messageQueue)
	p.messageQueue = p.messageQueue[:0]
	clear(p.messageQueueItems)
	clear(p.messageQueueBytes)
	clear(p.messageQueueItemLimits)
	clear(p.messageQueueLimits)
	clear(p.messageQueueOverflowed)
	clear(p.messageQueueDiscarded)
	clear(p.stalledChans)
	p.flushingMessages = false
}

// enqueueMessage is the single handoff from relay delivery into the process
// mailbox. Limits are opt-in: only messages carrying MaxItems/MaxBytes are
// bounded, so unrelated process topics retain their historical behavior.
func (p *Process) enqueueMessage(qm queuedMessage) {
	if p.scannedPrefix == 0 {
		p.stallRevision = 0
	}
	p.messageSeq++
	qm.sequence = p.messageSeq
	if qm.MaxItems <= 0 {
		qm.MaxItems = p.messageQueueItemLimits[qm.Topic]
	}
	if qm.MaxBytes <= 0 {
		qm.MaxBytes = p.messageQueueLimits[qm.Topic]
	}
	if qm.MaxItems > 0 {
		if p.messageQueueItemLimits == nil {
			p.messageQueueItemLimits = make(map[string]int)
		}
		if previous := p.messageQueueItemLimits[qm.Topic]; previous > 0 && previous < qm.MaxItems {
			qm.MaxItems = previous
		}
		p.messageQueueItemLimits[qm.Topic] = qm.MaxItems
	}
	if qm.MaxBytes > 0 {
		if p.messageQueueLimits == nil {
			p.messageQueueLimits = make(map[string]int64)
		}
		if previous := p.messageQueueLimits[qm.Topic]; previous > 0 && previous < qm.MaxBytes {
			qm.MaxBytes = previous
		}
		p.messageQueueLimits[qm.Topic] = qm.MaxBytes
	}
	if _, discarded := p.messageQueueDiscarded[qm.Topic]; discarded && messageIsBounded(qm) {
		releaseMessageLease(qm)
		return
	}
	if !hasDataPayload(qm.Payloads) {
		if _, overflowed := p.messageQueueOverflowed[qm.Topic]; overflowed {
			releaseMessageLease(qm)
			return
		}
		if isOverflowTerminal(qm.Payloads) {
			if p.messageQueueOverflowed == nil {
				p.messageQueueOverflowed = make(map[string]struct{})
			}
			p.messageQueueOverflowed[qm.Topic] = struct{}{}
			if p.subs != nil {
				if sub, ok := p.subs.get(qm.Topic); ok {
					sub.callCleanup()
				}
			}
		}
		// Terminals are always admissible and never consume backlog capacity.
		p.messageQueue = append(p.messageQueue, qm)
		return
	}

	if _, overflowed := p.messageQueueOverflowed[qm.Topic]; overflowed {
		releaseMessageLease(qm)
		return
	}

	if qm.Lease == nil && (qm.MaxItems > 0 || qm.MaxBytes > 0) {
		// A bounded producer must provide a conservative size. If it does not,
		// charge the whole budget rather than retaining an unaccounted value.
		if qm.PayloadBytes <= 0 && hasDataPayload(qm.Payloads) {
			if qm.MaxBytes > 0 {
				qm.PayloadBytes = qm.MaxBytes
			}
		}
		queuedItems := p.messageQueueItems[qm.Topic]
		queuedBytes := p.messageQueueBytes[qm.Topic]
		if (qm.MaxItems > 0 && queuedItems >= qm.MaxItems) ||
			(qm.MaxBytes > 0 && (qm.PayloadBytes > qm.MaxBytes || queuedBytes > qm.MaxBytes-qm.PayloadBytes)) {
			p.overflowMessageQueue(qm)
			return
		}
		if qm.MaxItems > 0 {
			if p.messageQueueItems == nil {
				p.messageQueueItems = make(map[string]int)
			}
			p.messageQueueItems[qm.Topic] = queuedItems + 1
		}
		if qm.MaxBytes > 0 && qm.PayloadBytes > 0 {
			if p.messageQueueBytes == nil {
				p.messageQueueBytes = make(map[string]int64)
			}
			p.messageQueueBytes[qm.Topic] = queuedBytes + qm.PayloadBytes
		}
	}
	p.messageQueue = append(p.messageQueue, qm)
}

func (p *Process) overflowMessageQueue(qm queuedMessage) {
	releaseMessageLease(qm)
	if p.messageQueueOverflowed == nil {
		p.messageQueueOverflowed = make(map[string]struct{})
	}
	if _, exists := p.messageQueueOverflowed[qm.Topic]; exists {
		return
	}
	p.messageQueueOverflowed[qm.Topic] = struct{}{}

	// Stop the producer through the subscription's existing ownership hook.
	// The channel is closed by the terminal below on the process step goroutine.
	if p.subs != nil {
		if sub, ok := p.subs.get(qm.Topic); ok {
			sub.callCleanup()
		}
	}
	p.messageQueue = append(p.messageQueue, queuedMessage{
		Source:   qm.Source,
		Topic:    qm.Topic,
		Payloads: payload.Payloads{payload.NewError(process.ErrMessageQueueOverflow), payload.NewTerminal()},
		MaxItems: qm.MaxItems,
		MaxBytes: qm.MaxBytes,
		sequence: qm.sequence,
	})
}

func (p *Process) releaseQueuedMessage(qm queuedMessage) {
	releaseMessageLease(qm)
	if qm.Lease != nil {
		return
	}
	if qm.MaxItems > 0 && p.messageQueueItems != nil {
		remaining := p.messageQueueItems[qm.Topic] - 1
		if remaining > 0 {
			p.messageQueueItems[qm.Topic] = remaining
		} else {
			delete(p.messageQueueItems, qm.Topic)
		}
	}
	if qm.MaxBytes > 0 && qm.PayloadBytes > 0 && p.messageQueueBytes != nil {
		remaining := p.messageQueueBytes[qm.Topic] - qm.PayloadBytes
		if remaining > 0 {
			p.messageQueueBytes[qm.Topic] = remaining
		} else {
			delete(p.messageQueueBytes, qm.Topic)
		}
	}
}

func releaseMessageLease(qm queuedMessage) {
	if qm.Lease != nil {
		qm.Lease.Release()
	}
}

func messageIsBounded(qm queuedMessage) bool {
	return qm.Lease != nil || qm.MaxItems > 0 || qm.MaxBytes > 0
}

// topicHasBoundedMessages reports whether closing a subscription must leave a
// bounded-topic tombstone. The limit maps persist after delivery so a producer
// that is still racing with close is treated consistently; ordinary messages
// on the same topic remain eligible for their historical inbox behavior.
func (p *Process) topicHasBoundedMessages(topic string) bool {
	if _, ok := p.messageQueueOverflowed[topic]; ok {
		return true
	}
	if p.messageQueueItemLimits[topic] > 0 || p.messageQueueLimits[topic] > 0 {
		return true
	}
	for _, qm := range p.messageQueue {
		if qm.Topic == topic && messageIsBounded(qm) {
			return true
		}
	}
	return false
}

func (p *Process) discardMessageTopic(topic string) {
	p.scannedPrefix = 0
	p.stallRevision = 0
	p.finishSelectDataBatch()
	queued := p.messageQueue
	remaining := queued[:0]
	for _, qm := range queued {
		if qm.Topic == topic && messageIsBounded(qm) {
			p.releaseQueuedMessage(qm)
			continue
		}
		remaining = append(remaining, qm)
	}
	p.messageQueue = remaining
	clear(queued[len(remaining):])
	delete(p.messageQueueItems, topic)
	delete(p.messageQueueBytes, topic)
	delete(p.messageQueueItemLimits, topic)
	delete(p.messageQueueLimits, topic)
	delete(p.messageQueueOverflowed, topic)
	delete(p.messageQueueDiscarded, topic)
}

func (p *Process) finishDiscardedTopics() {
	for topic := range p.messageQueueDiscarded {
		found := false
		for _, qm := range p.messageQueue {
			if qm.Topic == topic && messageIsBounded(qm) {
				found = true
				break
			}
		}
		if !found {
			delete(p.messageQueueItems, topic)
			delete(p.messageQueueBytes, topic)
			delete(p.messageQueueItemLimits, topic)
			delete(p.messageQueueLimits, topic)
			delete(p.messageQueueOverflowed, topic)
			delete(p.messageQueueDiscarded, topic)
		}
	}
}

func hasDataPayload(payloads payload.Payloads) bool {
	hasTerminal := len(payloads) > 0 && payload.IsTerminal(payloads[len(payloads)-1])
	for _, pl := range payloads {
		if pl == nil || payload.IsTerminal(pl) {
			continue
		}
		// A Go error is data unless it is part of the terminal result shape.
		// Treating every GoError as control would allow an unbounded stream of
		// non-terminal errors to bypass the producer budget.
		if hasTerminal && pl.Format() == payload.GoError {
			continue
		}
		return true
	}
	return false
}

func isOverflowTerminal(payloads payload.Payloads) bool {
	if len(payloads) == 0 || !payload.IsTerminal(payloads[len(payloads)-1]) {
		return false
	}
	for _, pl := range payloads {
		if pl == nil || pl.Format() != payload.GoError {
			continue
		}
		err, ok := pl.Data().(error)
		return ok && errors.Is(err, process.ErrMessageQueueOverflow)
	}
	return false
}

// markStalled records that a channel retained a message in the current flush
// pass, lazily creating the set.
func (p *Process) markStalled(ch *Channel, sequence uint64) {
	if p.stalledChans == nil {
		p.stalledChans = make(map[*Channel]uint64)
	}
	if _, exists := p.stalledChans[ch]; !exists {
		p.stalledChans[ch] = sequence
	}
}

func (p *Process) isStalled(ch *Channel) bool {
	if p.stalledChans == nil {
		return false
	}
	_, ok := p.stalledChans[ch]
	return ok
}

// deliverMessage attempts to deliver a queued message to its subscription.
// Returns keep=true to retain the message in the queue (no subscription yet, a
// full bounded buffer with no waiting receiver, or a channel-closing message
// held behind that channel's retained backlog); keep=false to drop it
// (delivered, terminal handled, stale frame, or routed one-shot overflow).
//
// Invariant: for any channel, a terminal must not overtake data retained on
// that same channel this pass. Only channel-closing messages are held by the
// stall; pure data retries normally and a full buffer preserves its order.
func (p *Process) deliverMessage(subs *subscribeContext, receiving *Channel, qm queuedMessage) (keep bool) {
	topic := qm.Topic
	if _, discarded := p.messageQueueDiscarded[topic]; discarded && messageIsBounded(qm) {
		return false
	}
	handlerTopic := topic
	frame, hasFrame := subscriptionFrameFromPayloads(qm.Payloads)

	// Check for LINK_DOWN events when trap_links is false
	// Per spec: without trap_links, process should fail when linked process fails
	if topic == topology.TopicEvents && !p.trapLinks {
		if isLinkDownEvent(qm.Payloads) {
			p.linkDownError = errors.New("linked process failed")
			return false // consume the message
		}
	}

	// OUTDATED events are gated by the per-instance upgradable option. An
	// upgradable process coalesces them into a single pending event (delivered
	// by flushMessageQueue). Rejected delivery notifies the execution's supervisor, when present.
	// Either way the queue entry is consumed, so repeated invalidations never
	// grow the retained queue.
	if topic == topology.TopicEvents {
		if ev, ok := outdatedEventFromPayloads(qm.Payloads); ok {
			if p.upgradable {
				p.mergePendingOutdated(ev)
			} else {
				p.outdatedRejected = true
			}
			return false
		}
	}

	// Find subscription for topic (supports glob patterns like "update.*")
	sub, exists := subs.match(topic)
	if !exists {
		if hasFrame {
			return false
		}
		// Bounded producer messages must wait for their exact subscription. The
		// inbox is a compatibility fallback for ordinary process messages, but
		// routing a bounded startup message there can consume/close the wrong
		// channel before the producer's subscription is registered.
		if messageIsBounded(qm) {
			return true
		}
		// Fallback to inbox for non-@ topics
		if !strings.HasPrefix(topic, "@") {
			sub, exists = subs.get(topology.TopicInbox)
			if exists {
				handlerTopic = topology.TopicInbox
			}
		}
		if !exists {
			return true // no subscription, keep in queue
		}
	}
	if receiving != nil && sub.channel != receiving {
		p.markStalled(sub.channel, qm.sequence)
		return true
	}

	payloads := qm.Payloads
	outerTerminal := false
	if hasFrame {
		// Stale frame (prior epoch/subID/gen): drop regardless of stall. A
		// stale frame is not live data, so dropping it does not reorder data.
		if frame == nil || frame.Epoch != p.epoch.Load() || frame.SubID != sub.id || frame.Gen != sub.gen.Load() {
			return false
		}
		payloads = frame.Payloads
		outerTerminal = len(qm.Payloads) > 1 && payload.IsTerminal(qm.Payloads[len(qm.Payloads)-1])
	}

	terminalOnly := (len(payloads) == 1 && payload.IsTerminal(payloads[0])) || (len(payloads) == 0 && outerTerminal)
	hasTerminal := outerTerminal || (len(payloads) > 1 && payload.IsTerminal(payloads[len(payloads)-1]))

	// A channel-closing message must not overtake data retained on the same
	// channel earlier this pass: hold it until the backlog drains. Pure data is
	// not gated — it retries normally and a full bounded buffer preserves order
	// on its own, so undeliverable data does not block unrelated later messages
	// (e.g. inbox-fallback rendezvous delivery).
	if (terminalOnly || hasTerminal) && p.isStalled(sub.channel) {
		return true
	}

	// Terminal-only payload: unsubscribe and close the channel.
	if terminalOnly {
		p.closeSubscription(sub.channel, true)
		return false
	}

	if len(payloads) > 0 && payload.IsTerminal(payloads[len(payloads)-1]) {
		payloads = payloads[:len(payloads)-1]
	}

	// Ordinary queued messages retry until a receiver or buffer slot is
	// available. Do not construct discarded values on blocked retries.
	// Eager handlers still run: they may consume/filter without channel delivery.
	// Routed frames keep their existing drop/terminal handling below.
	handler, hasHandler := p.handlers[handlerTopic]
	if (!hasHandler || handler.onDelivery) && !hasFrame && !sub.channel.IsClosed() && !sub.channel.canDeliverTo(receiving) {
		p.markStalled(sub.channel, qm.sequence)
		return true
	}
	var value lua.LValue
	if hasHandler {
		value = handler.handler(p.ctx, p.state, qm.Source, topic, payloads)
		if value == nil {
			// Handler processed but doesn't want to send to channel
			if hasTerminal {
				p.closeSubscription(sub.channel, true)
			}
			return false
		}
	} else {
		value = PayloadsToLua(p.ctx, p.state, payloads)
	}

	// External delivery is non-blocking: no producer task exists to park.
	// trySend hands off to a waiting receiver or stages a value for an
	// immediate select or available buffer slot.
	// When neither succeeds, the message stays in messageQueue and is
	// retried on the next step — preserving mailbox order and rendezvous
	// semantics on zero-buffer topics (@pid/events, @pid/inbox) and lossless
	// in-order delivery to a slow consumer on a full bounded buffer.
	var envelope *queuedMessage
	if sub.retainOnUpgrade && !hasFrame {
		envelope = &qm
	}
	result, sent := sub.channel.trySend(value, envelope, receiving)
	if !sent {
		if sub.channel.IsClosed() {
			p.closeChannel(sub.channel)
			p.applyExternalChannelResult(result)
			return false
		}
		if hasFrame {
			// Routed producer frame on a full bounded buffer with no
			// waiting receiver: drop the value rather than retaining the
			// message in the queue. A terminal frame still reclaims the
			// subscription so one-shot producers retire even when unread.
			if hasTerminal {
				p.closeSubscription(sub.channel, true)
			}
			return false
		}
		// Eager handlers can consume a message on a later attempt even
		// without channel capacity. Preserve their retry behavior.
		if hasHandler && !handler.onDelivery {
			p.stallRevision = 0
		}
		// Full bounded buffer, no waiting receiver, not a routed frame: retain
		// in the queue and mark the channel stalled so later messages for it
		// (including a terminal) stay behind this backlog.
		p.markStalled(sub.channel, qm.sequence)
		return true
	}
	p.applyChannelResult(result, envelope)

	// Close channel after sending if terminal was present
	if hasTerminal {
		p.closeSubscription(sub.channel, true)
	}

	return false
}

// outdatedEventFromPayloads extracts an OutdatedEvent from the first payload,
// reporting whether one is present.
func outdatedEventFromPayloads(payloads []payload.Payload) (*topology.OutdatedEvent, bool) {
	if len(payloads) == 0 {
		return nil, false
	}
	pl := payloads[0]
	if pl == nil {
		return nil, false
	}
	if ev, ok := pl.Data().(*topology.OutdatedEvent); ok {
		return ev, true
	}
	return nil, false
}

// mergePendingOutdated coalesces an OUTDATED event into the single pending slot,
// unioning its sources (deduplicated). Repeated invalidations collapse to one
// pending event, so an upgradable process that never drains events() retains
// O(1) queue entries rather than one per invalidation. The unioned Sources
// slice is O(distinct affected source ids) — bounded by the registry size and
// deduplicated, not by the number of invalidations.
func (p *Process) mergePendingOutdated(ev *topology.OutdatedEvent) {
	if p.pendingOutdated == nil {
		sources := make([]registry.ID, len(ev.Sources))
		copy(sources, ev.Sources)
		p.pendingOutdated = &topology.OutdatedEvent{Sources: sources}
		return
	}
	seen := make(map[registry.ID]struct{}, len(p.pendingOutdated.Sources))
	for _, id := range p.pendingOutdated.Sources {
		seen[id] = struct{}{}
	}
	for _, id := range ev.Sources {
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		p.pendingOutdated.Sources = append(p.pendingOutdated.Sources, id)
	}
}

// tryDeliverPendingOutdated surfaces the pending OUTDATED event to the events
// channel of an upgradable process, clearing the slot once delivered. With no
// live events() subscription (or no waiting receiver on a zero-buffer channel)
// the slot is retained and retried on the next flush. The event reaches Lua as
// { kind = process.event.OUTDATED, sources = { "ns:name", ... } }.
func (p *Process) tryDeliverPendingOutdated(subs *subscribeContext, receiving *Channel) {
	sub, exists := subs.get(topology.TopicEvents)
	if !exists || (receiving != nil && sub.channel != receiving) {
		return
	}

	value := p.outdatedEventToLua(p.pendingOutdated)
	result, sent := sub.channel.trySend(value, nil, receiving)
	if !sent {
		if sub.channel.IsClosed() {
			p.closeChannel(sub.channel)
			p.applyExternalChannelResult(result)
			p.pendingOutdated = nil // channel gone; drop
			p.outdatedRejected = true
		}
		return // no waiting receiver / full buffer: keep pending, retry
	}
	p.applyExternalChannelResult(result)
	p.pendingOutdated = nil
	p.outdatedDelivered = true
}

// notifyRejectedOutdated lets the execution's supervisor apply its lifecycle
// policy when this incarnation cannot accept a native upgrade.
func (p *Process) notifyRejectedOutdated() error {
	frame := ctxapi.FrameFromContext(p.ctx)
	if frame == nil {
		return nil
	}
	parentValue, exists := frame.Get(process.OutdatedSupervisorKey)
	if !exists {
		return nil
	}
	parent, ok := parentValue.(pid.PID)
	if !ok || parent.UniqID == "" {
		return errors.New("outdated rejection: supervisor PID unavailable")
	}
	self, ok := runtime.GetFramePID(p.ctx)
	if !ok {
		return errors.New("outdated rejection: process PID unavailable")
	}
	node := relay.GetNode(p.ctx)
	if node == nil {
		return errors.New("outdated rejection: relay node unavailable")
	}
	return node.Send(relay.NewPackage(self, parent, topology.TopicEvents,
		payload.New(&topology.ExitEvent{From: self, Kind: topology.OutdatedRejected})))
}

// outdatedEventToLua builds the Lua table surfaced for an OUTDATED event.
func (p *Process) outdatedEventToLua(ev *topology.OutdatedEvent) lua.LValue {
	tbl := p.state.CreateTable(0, 2)
	tbl.RawSetString("kind", lua.LString(topology.Outdated))
	sources := p.state.CreateTable(len(ev.Sources), 0)
	for i, id := range ev.Sources {
		sources.RawSetInt(i+1, lua.LString(id.String()))
	}
	tbl.RawSetString("sources", sources)
	return tbl
}

// isLinkDownEvent checks if the payload contains a LINK_DOWN event.
func isLinkDownEvent(payloads []payload.Payload) bool {
	if len(payloads) == 0 {
		return false
	}

	// Try to extract the event from the first payload
	pl := payloads[0]
	if pl == nil {
		return false
	}

	// Check if payload data is an ExitEvent with LINK_DOWN kind
	data := pl.Data()
	if data == nil {
		return false
	}

	// Type assertion for ExitEvent
	if event, ok := data.(*topology.ExitEvent); ok {
		return event.Kind == topology.LinkDown
	}

	// Also check if it's a map (json decoded)
	if m, ok := data.(map[string]any); ok {
		if kind, ok := m["kind"].(string); ok {
			return kind == topology.LinkDown
		}
	}

	return false
}

// LinkDownError returns the link down error if set.
func (p *Process) LinkDownError() error {
	return p.linkDownError
}

// PayloadsToLua converts a slice of payloads to Lua value.
func PayloadsToLua(ctx context.Context, l *lua.LState, payloads []payload.Payload) lua.LValue {
	if len(payloads) == 0 {
		return lua.LNil
	}

	if len(payloads) == 1 {
		return transcodeToLua(ctx, payloads[0])
	}

	tbl := l.CreateTable(len(payloads), 0)
	for i, pl := range payloads {
		tbl.RawSetInt(i+1, transcodeToLua(ctx, pl))
	}
	return tbl
}

// vmStep executes VM step on tasks, returns yielded tasks.
func (p *Process) vmStep(tasks ...*Task) ([]*Task, error) {
	for _, t := range tasks {
		p.queue.Push(t)
	}

	// Reuse yield buffer
	p.yieldBuf = p.yieldBuf[:0]

	for !p.queue.IsEmpty() {
		task := p.queue.Pop()
		if task == nil {
			continue
		}

		if task.State != lua.ResumeYield {
			continue
		}

		thread := task.Thread()
		previousReturns := task.retBuf
		// The receive is observed when its arguments enter the VM, not when
		// another coroutine merely wakes this task during a message flush.
		task.releaseDelivery()
		state, values, err := task.resume(p.state)
		// ResumeInto copied the arguments into the VM. The task must not keep
		// the consumed payload alive while its next operation is blocked.
		clear(task.resumeBuf)
		// Clear only the formerly occupied tail, not the whole high-water
		// capacity on every resume. Arguments may alias it, so clear afterwards.
		if len(values) < len(previousReturns) {
			clear(previousReturns[len(values):])
		}
		if err != nil {
			// Wrap error BEFORE removing task - removeTask closes the thread
			// which returns it to pool, causing race if another goroutine reuses it
			wrapped := p.wrapError(thread, err)
			p.removeTask(task)
			return nil, wrapped
		}

		task.State = state
		task.Yielded = values
		task.retBuf = values
		task.Resumed = nil

		switch state {
		case lua.ResumeYield:
			// Check for SpawnRequest
			if p.handleSpawnRequest(task, values) {
				continue
			}
			// Check for UpgradeRequest
			if p.handleUpgradeRequest(task, values) {
				return nil, nil
			}
			p.yieldBuf = append(p.yieldBuf, task)
		case lua.ResumeOK:
			// Capture mainTask's return value before removing
			if task == p.mainTask {
				if len(values) > 0 {
					// Check for error in second return value (Go's value, error pattern)
					if len(values) >= 2 {
						if err := extractReturnError(values[1]); err != nil {
							p.result = nil
							p.execErr = err
							p.removeTask(task)
							p.killAllThreads()
							return nil, nil
						}
					}
					p.result = luaconv.ExportPayload(values[0])
				}
				p.removeTask(task)
				p.killAllThreads()
				return nil, nil
			}
			p.removeTask(task)
		case lua.ResumeError:
			p.removeTask(task)
		}
	}

	return p.yieldBuf, nil
}

// createTask creates a new coroutine task.
func (p *Process) createTask(fn *lua.LFunction) *Task {
	thread := p.state.NewThreadWithContext(p.ctx)
	task := NewTask(thread, fn)
	p.threads = append(p.threads, task)
	p.queue.Push(task)

	return task
}

// removeTask removes a task from tracking.
func (p *Process) removeTask(task *Task) {
	n := len(p.threads)
	if n == 0 {
		return
	}
	for i := 0; i < n; i++ {
		if p.threads[i] == task {
			task.Close()
			// Remove by swap-with-last (O(1), order doesn't matter)
			last := n - 1
			if i != last && last >= 0 {
				p.threads[i] = p.threads[last]
			}
			p.threads = p.threads[:last]
			return
		}
	}
}

// killAllThreads closes all remaining threads when main completes.
func (p *Process) killAllThreads() {
	for _, task := range p.threads {
		task.Close()
	}
	p.threads = p.threads[:0]
	p.queue.Drain()
}

// handleSpawnRequest checks if yielded values contain a SpawnRequest and handles it.
func (p *Process) handleSpawnRequest(task *Task, values []lua.LValue) bool {
	if len(values) == 0 {
		return false
	}

	// SpawnRequest is yielded directly
	req, ok := values[len(values)-1].(*lua.SpawnRequest)
	if !ok {
		return false
	}

	// Create new task and queue it
	newTask := p.createTask(req.Fn)
	lua.ReleaseSpawnRequest(req)

	// Resume original task with the new thread
	task.ResumeWith(newTask.Thread())
	task.Yielded = nil
	p.queue.Push(task)

	return true
}

// handleUpgradeRequest checks if yielded values contain an UpgradeRequest and stores it.
// Returns true if an upgrade was requested, causing vmStep to return early.
func (p *Process) handleUpgradeRequest(_ *Task, values []lua.LValue) bool {
	if len(values) == 0 {
		return false
	}

	req, ok := values[len(values)-1].(*UpgradeRequest)
	if !ok {
		return false
	}

	p.upgradeRequest = req
	return true
}

// yieldToCommand converts yielded Lua values to scheduler commands.
func (p *Process) yieldToCommand(task *Task) dispatcher.Command {
	if len(task.Yielded) == 0 {
		return nil
	}

	// Check last yielded value for convertible types
	lastValue := task.Yielded[len(task.Yielded)-1]
	var cmd dispatcher.Command
	if converter, ok := lastValue.(luaapi.YieldConverter); ok {
		cmd = converter.ToCommand()
	}

	// NOTE: Do NOT release the yield object here - the cmd shares the same
	// underlying data (e.g., CallYield.CallCmd). The yield object should be
	// released after the handler has processed the command (in handleYieldResults).
	// TODO: Rethink

	return cmd
}

// Close releases all process resources and returns Process to pool.
// Called by scheduler when process completes or pool shuts down.
// Note: Per-execution resources (Store, ProcessContext) are automatically
// released when FrameContext is released - they implement ctxapi.Closer.
func (p *Process) Close() {
	// Stop external producers and close their channels before tearing the
	// Lua state down. Cancels in-flight clock timers, ws read loops, etc.
	p.drainSubscriptionChannels()

	// Close all threads
	for _, task := range p.threads {
		task.Close()
	}

	// Close main state (returns LState to its pool)
	if p.state != nil {
		p.state.Close()
		p.state = nil
	}

	// Reset slices but keep capacity
	p.resetTaskStorage()
	p.clearMessageQueue()
	clear(p.upgradeMessages)
	p.upgradeMessages = nil
	clear(p.closedMailboxes)
	p.closedMailboxes = nil
	p.upgradeProducerTopics = nil

	// Clear all references
	p.ctx = nil
	p.script = ""
	p.scriptName = ""
	p.proto = nil
	p.mainTask = nil
	p.result = nil
	p.execErr = nil
	p.factory = nil
	p.pendingYields = nil
	p.exported = nil
	p.upgradeRequest = nil
	p.channelQueue = nil
	p.channels = nil
	p.subs = nil
	p.handlers = nil
	p.messageQueue = nil
	p.messageQueueItems = nil
	p.messageQueueBytes = nil
	p.messageQueueItemLimits = nil
	p.messageQueueLimits = nil
	p.messageQueueOverflowed = nil
	p.messageQueueDiscarded = nil
	p.flushingMessages = false
	p.messageBatchTopic = ""
	p.messageBatchActive = false
	p.scannedPrefix = 0
	p.stallRevision = 0
	p.stalledChans = nil
	p.trapLinks = false
	p.upgradable = false
	p.outdatedDelivered = false
	p.outdatedRejected = false
	p.outdatedRejectionSent = false
	p.messageSeq = 0
	p.pendingOutdated = nil
	p.linkDownError = nil

	// Return to pool
	processPool.Put(p)
}

// SyncExecute runs the script directly without coroutines or scheduler.
// This is a fast path for simple synchronous calls that don't need yields.
// The Lua state must be initialized via Start first.
func (p *Process) SyncExecute(ctx context.Context, args ...lua.LValue) (lua.LValue, error) {
	if p.state == nil {
		return lua.LNil, runtimelua.ErrProcessNotInitialized
	}

	p.state.SetContext(ctx)

	// Load function from proto
	fn := p.state.LoadProto(p.proto)

	// Call function directly
	if err := p.state.CallByParam(lua.P{
		Fn:      fn,
		NRet:    1,
		Protect: true,
	}, args...); err != nil {
		return lua.LNil, toAPIError(err)
	}

	// Get result
	result := p.state.Get(-1)
	p.state.Pop(1)

	return result, nil
}

// distributeEvent routes a yield completion event to the correct pending task.
// Uses tag-based correlation for O(1) direct lookup.
func (p *Process) distributeEvent(ev process.Event) {
	if len(p.pendingYields) == 0 {
		return
	}

	if ev.Tag == 0 {
		return
	}

	task, exists := p.pendingYields[ev.Tag]
	if !exists || task == nil {
		return
	}

	p.resumeTaskWithResult(task, ev.Data, ev.Error)

	// Remove completed task from pending map
	delete(p.pendingYields, ev.Tag)
}

// resumeTaskWithResult converts handler result to Lua values and queues task.
func (p *Process) resumeTaskWithResult(task *Task, data any, err error) {
	if len(task.Yielded) > 0 {
		lastYield := task.Yielded[len(task.Yielded)-1]
		if hy, ok := lastYield.(luaapi.HandledYield); ok {
			task.Resumed = hy.HandleResult(p.state, data, err)
			if releasable, ok := lastYield.(luaapi.Releasable); ok {
				releasable.Release()
			}
		} else if luaVals, ok := data.([]lua.LValue); ok {
			task.Resumed = luaVals
		}
	} else if luaVals, ok := data.([]lua.LValue); ok {
		task.Resumed = luaVals
	}
	if task.State == lua.ResumeYield {
		p.queue.Push(task)
	}
}

// resetTaskStorage drops borrowed task pointers at execution boundaries.
// Shorter steps can leave pointers beyond the current slice lengths, and
// the subscription pass may reuse the same array for external and out tasks.
func (p *Process) resetTaskStorage() {
	p.threads = resetTasks(p.threads)
	p.yieldBuf = resetTasks(p.yieldBuf)
	p.externalTasks = resetTasks(p.externalTasks)
	p.outTasks = resetTasks(p.outTasks)
	p.queue.reset()
	if p.channelQueue != nil {
		p.channelQueue.reset()
	}
}

// clearExecution clears coroutine tracking after execution completes.
// Called automatically by Step when returning StepDone.
// The Lua state is preserved for reuse.
// Note: Does NOT clear p.ctx - that is done by Reset() which is called
// by the scheduler after removing the process from the active map.
func (p *Process) clearExecution() {
	// Stop external producers and close their channels before clearing
	// channel refcount / subscription maps. Bumps the epoch so any
	// in-flight producer frame is dropped on arrival.
	p.drainSubscriptionChannels()
	clear(p.closedMailboxes)
	p.closedMailboxes = nil

	// Return spawned threads to the task pool.
	for _, task := range p.threads {
		task.Close()
	}
	p.resetTaskStorage()

	// Clear main task reference and result
	p.mainTask = nil
	p.pendingYields = nil
	p.result = nil
	p.execErr = nil

	// Clear channel state. Subscription maps were already emptied under the
	// subs mutex by drainSubscriptionChannels above; clearing them here again
	// would be an unlocked write to a mutex-guarded map that races a
	// concurrent Stats() / HasSubscriptions reader.
	clear(p.channels)
	clear(p.handlers)
	// Keep undelivered ordinary messages observable until the scheduler retires
	// or reinitializes this execution. Init and Close clear the backing storage,
	// including bounded retention leases, before a pooled process can be reused.

	// Clear context from LState to release all references
	if p.state != nil {
		p.state.RemoveContext()
	}

	// Note: p.ctx is cleared by Reset(), not here
}

// transcodeToLua retains the nil fallback of the message and event APIs.
func transcodeToLua(ctx context.Context, pl payload.Payload) lua.LValue {
	v, err := decodeLuaValue(ctx, pl)
	if err != nil {
		return lua.LNil
	}
	return v
}

func decodeLuaValue(ctx context.Context, pl payload.Payload) (lua.LValue, error) {
	if pl == nil {
		return lua.LNil, nil
	}
	if pl.Format() != payload.Lua {
		tc := payload.GetTranscoder(ctx)
		if tc == nil {
			return nil, runtimelua.NewRuntimeError("payload transcoder unavailable")
		}
		converted, err := tc.Transcode(pl, payload.Lua)
		if err != nil {
			return nil, err
		}
		if converted == nil || converted.Format() != payload.Lua {
			return nil, runtimelua.NewInvalidFormatError("expected a Lua payload")
		}
		pl = converted
	}
	v, ok := pl.Data().(lua.LValue)
	if !ok {
		return nil, runtimelua.NewInvalidTypeError("expected a Lua value")
	}
	return v, nil
}

// extractReturnError checks if a Lua value represents an error in the
// second return position (following Go's value, error pattern).
// Returns the error if val is a string or a LuaError userdata, nil otherwise.
func extractReturnError(val lua.LValue) error {
	if val == nil || val == lua.LNil {
		return nil
	}

	// String error
	if s, ok := val.(lua.LString); ok {
		return runtimelua.NewScriptReturnError(string(s))
	}

	// LuaError userdata
	if e, ok := lua.AsError(val); ok {
		return e
	}

	return nil
}

// wrapError wraps an error with Lua stack trace and metadata.
// If the error is already a lua.Error, extracts and returns it.
// Otherwise creates a new lua.Error with the current Lua stack; an error that
// declares no kind is an internal, non-retryable failure.
func (p *Process) wrapError(thread *lua.LState, err error) error {
	if err == nil {
		return nil
	}

	// Check if already a lua.Error anywhere in the error chain
	var luaErr *lua.Error
	if errors.As(err, &luaErr) {
		return luaErr
	}

	// Wrap with stack trace from the provided thread (or main state)
	l := thread
	if l == nil {
		l = p.state
	}

	wrapped := lua.WrapErrorWithLua(l, err, "")
	if wrapped.Kind() == lua.Unknown {
		return wrapped.WithKind(lua.Internal).WithRetryable(false)
	}
	return wrapped
}

// toAPIError converts a lua.Error to apierror.Error for crossing the runtime boundary.
// This ensures errors returned from Step() implement the standard error interface.
// A wrapped lua.Error cause converts the same way, so the chain keeps each
// error's metadata.
func toAPIError(err error) error {
	if err == nil {
		return nil
	}

	var luaErr *lua.Error
	if !errors.As(err, &luaErr) {
		return err
	}

	// Convert lua.Ternary to apierror.Ternary
	var retryable apierror.Ternary
	switch luaErr.Retryable() {
	case lua.TernaryTrue:
		retryable = apierror.True
	case lua.TernaryFalse:
		retryable = apierror.False
	case lua.TernaryUnknown:
		retryable = apierror.Unspecified
	default:
		retryable = apierror.Unspecified
	}

	// Convert lua.Kind to apierror.Kind
	kind := apierror.Kind(luaErr.Kind())
	if kind == "" {
		kind = apierror.Internal
	}

	// A wrapping lua.Error repeats its cause's text in Message and adds only
	// Context, so a wrapped lua.Error cause becomes the apierror cause and
	// Context the message.
	var inner *lua.Error
	wraps := luaErr.Context != "" && errors.As(luaErr.Unwrap(), &inner)
	msg := luaErr.Message
	if wraps {
		msg = luaErr.Context
	} else if msg == "" {
		msg = luaErr.Error()
	}

	builder := apierror.New(kind, msg).WithRetryable(retryable)
	if details := luaErr.Details(); len(details) > 0 {
		builder = builder.WithDetails(attrs.NewBagFrom(details))
	}
	if wraps {
		return builder.WithCause(toAPIError(inner))
	}
	return builder
}
