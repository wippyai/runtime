// SPDX-License-Identifier: MPL-2.0

package runner

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	ctxapi "github.com/wippyai/runtime/api/context"
	"github.com/wippyai/runtime/api/event"
	"github.com/wippyai/runtime/api/registry"
	"github.com/wippyai/runtime/system/eventbus"
	"go.uber.org/zap"
)

type dispatchedEntry struct {
	kind event.Kind
	id   registry.ID
	data string
}

type dispatchRecorder struct {
	entries []dispatchedEntry
	mu      sync.Mutex
}

func (r *dispatchRecorder) handle(evt event.Event) {
	if evt.System != registry.System {
		return
	}
	if evt.Kind != registry.EntryCreate && evt.Kind != registry.EntryUpdate && evt.Kind != registry.EntryDelete {
		return
	}
	entry, ok := evt.Data.(registry.Entry)
	if !ok {
		return
	}
	data, _ := entry.Data.Data().(string)
	r.mu.Lock()
	r.entries = append(r.entries, dispatchedEntry{kind: evt.Kind, id: entry.ID, data: data})
	r.mu.Unlock()
}

func (r *dispatchRecorder) snapshot() []dispatchedEntry {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]dispatchedEntry(nil), r.entries...)
}

func indexOf(entries []dispatchedEntry, from int, want dispatchedEntry) int {
	for i := from; i < len(entries); i++ {
		if entries[i] == want {
			return i
		}
	}
	return -1
}

// An update that leaves an entry's data unchanged still has its listener build
// the entry again, against whatever the rest of the transaction changed. When
// the transaction fails, the listener has to build it again against the
// restored state, after the entries it reads are restored.
func TestBusRunner_RollbackResendsAcceptedUnchangedEntries(t *testing.T) {
	ctx, bus, busRunner, component, cleanup := setupTestEnvironment(t)
	defer cleanup()

	recorder := &dispatchRecorder{}
	sub, err := eventbus.NewSubscriber(ctx, bus, registry.System, "", recorder.handle)
	require.NoError(t, err)
	defer sub.Close()

	variable := createEntry(registry.ParseID("component/listener/variable"), "listener", "v1")
	consumer := createEntry(registry.ParseID("component/listener/consumer"), "listener", "reads-variable")

	_, err = busRunner.Transition(ctx, nil, registry.ChangeSet{
		{Kind: registry.EntryCreate, Entry: variable},
		{Kind: registry.EntryCreate, Entry: consumer},
	}, nil)
	require.NoError(t, err)
	initial := registry.State{variable, consumer}

	changed := createEntry(variable.ID, "listener", "v2")
	failing := createEntry(registry.ParseID("component/listener/failing"), "listener", "reject_this")
	start := len(recorder.snapshot())

	finalState, err := busRunner.Transition(ctx, initial, registry.ChangeSet{
		{Kind: registry.EntryUpdate, Entry: changed},
		{Kind: registry.EntryUpdate, Entry: consumer},
		{Kind: registry.EntryCreate, Entry: failing},
	}, nil)
	require.Error(t, err)
	assert.ElementsMatch(t, initial, finalState)

	consumerUpdate := dispatchedEntry{kind: registry.EntryUpdate, id: consumer.ID, data: "reads-variable"}
	restore := dispatchedEntry{kind: registry.EntryUpdate, id: variable.ID, data: "v1"}
	var entries []dispatchedEntry
	var forward, restored, resent int
	assert.Eventually(t, func() bool {
		entries = recorder.snapshot()
		forward = indexOf(entries, start, consumerUpdate)
		restored = indexOf(entries, start, restore)
		resent = -1
		if forward >= 0 {
			resent = indexOf(entries, forward+1, consumerUpdate)
		}
		return forward >= 0 && restored >= 0 && resent >= 0
	}, time.Second, 10*time.Millisecond, "the transaction dispatches the consumer, and rollback restores the variable and dispatches the consumer again")
	assert.Greater(t, resent, restored, "the consumer is built again after the variable is restored")

	value, ok := component.getConfig(variable.ID)
	require.True(t, ok)
	assert.Equal(t, "v1", value)
}

func TestBusRunner_RollbackAfterRefusedCommitResendsUnchangedEntries(t *testing.T) {
	ctx, cancel := context.WithCancel(ctxapi.NewRootContext())
	defer cancel()
	bus := eventbus.NewBus()
	awaitSvc := eventbus.NewAwaitService(bus)
	require.NoError(t, awaitSvc.Start(ctx))
	defer func() { _ = awaitSvc.Stop() }()
	ctx = event.WithAwaitService(ctx, awaitSvc)

	busRunner := NewBusRunner(bus, zap.NewNop(), newTestBuilder(nil),
		WithDispatchPolicy(internalDispatchPolicy()),
		WithTransactionParticipants(func() []string { return []string{"participant"} }),
		WithEventWaitTimeout(time.Second))
	component := newTestComponent(bus)
	defer attachComponent(ctx, t, bus, component)()
	recorder := &dispatchRecorder{}
	recording, err := eventbus.NewSubscriber(ctx, bus, registry.System, "", recorder.handle)
	require.NoError(t, err)
	defer recording.Close()

	var refuseCommit atomic.Bool
	participant, err := eventbus.NewSubscriber(ctx, bus, registry.System, "registry.(begin|commit|discard)", func(evt event.Event) {
		reply := event.Event{System: registry.System, Kind: registry.TxAccept, Path: evt.Path + "/participant"}
		if evt.Kind == registry.TxCommit && refuseCommit.Load() {
			reply.Kind = registry.TxReject
			reply.Data = errors.New("commit refused")
		}
		bus.Send(ctx, reply)
	})
	require.NoError(t, err)
	defer participant.Close()

	variable := createEntry(registry.ParseID("component/listener/variable"), "listener", "v1")
	consumer := createEntry(registry.ParseID("component/listener/consumer"), "listener", "reads-variable")
	_, err = busRunner.Transition(ctx, nil, registry.ChangeSet{
		{Kind: registry.EntryCreate, Entry: variable},
		{Kind: registry.EntryCreate, Entry: consumer},
	}, nil)
	require.NoError(t, err)
	start := len(recorder.snapshot())

	refuseCommit.Store(true)
	_, err = busRunner.Transition(ctx, registry.State{variable, consumer}, registry.ChangeSet{
		{Kind: registry.EntryUpdate, Entry: createEntry(variable.ID, "listener", "v2")},
		{Kind: registry.EntryUpdate, Entry: consumer},
	}, nil)
	require.Error(t, err)

	consumerUpdate := dispatchedEntry{kind: registry.EntryUpdate, id: consumer.ID, data: "reads-variable"}
	restore := dispatchedEntry{kind: registry.EntryUpdate, id: variable.ID, data: "v1"}
	var restored, resent int
	assert.Eventually(t, func() bool {
		entries := recorder.snapshot()
		forward := indexOf(entries, start, consumerUpdate)
		restored = indexOf(entries, start, restore)
		resent = -1
		if forward >= 0 {
			resent = indexOf(entries, forward+1, consumerUpdate)
		}
		return restored >= 0 && resent >= 0
	}, time.Second, 10*time.Millisecond, "rollback restores the variable and dispatches the consumer again")
	assert.Greater(t, resent, restored)
}
