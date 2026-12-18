// SPDX-License-Identifier: MPL-2.0

package runner

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/wippyai/runtime/api/attrs"
	"github.com/wippyai/runtime/api/event"
	"github.com/wippyai/runtime/api/payload"
	"github.com/wippyai/runtime/api/registry"
	"github.com/wippyai/runtime/system/registry/events"
	"github.com/wippyai/runtime/system/registry/topology"
	"go.uber.org/zap"
)

type fakeStaleSource struct {
	batches []registry.StaleBatch
	calls   int
	mu      sync.Mutex
}

func (s *fakeStaleSource) push(batch registry.StaleBatch) {
	s.mu.Lock()
	s.batches = append(s.batches, batch)
	s.mu.Unlock()
}

func (s *fakeStaleSource) DrainStale(_ context.Context, _ registry.StaleDrainScope) (registry.StaleBatch, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	if len(s.batches) == 0 {
		return registry.StaleBatch{}, nil
	}
	batch := s.batches[0]
	s.batches = s.batches[1:]
	return batch, nil
}

type settleTestListener struct {
	onAdd        func(ctx context.Context, entry registry.Entry) error
	onUpdate     func(ctx context.Context, entry registry.Entry) error
	onDelete     func(ctx context.Context, entry registry.Entry) error
	events       []string
	commitCount  int
	discardCount int
	mu           sync.Mutex
}

func (l *settleTestListener) Add(ctx context.Context, entry registry.Entry) error {
	l.mu.Lock()
	l.events = append(l.events, "add:"+entry.ID.String())
	fn := l.onAdd
	l.mu.Unlock()
	if fn != nil {
		return fn(ctx, entry)
	}
	return nil
}

func (l *settleTestListener) Update(ctx context.Context, entry registry.Entry) error {
	l.mu.Lock()
	l.events = append(l.events, "update:"+entry.ID.String())
	fn := l.onUpdate
	l.mu.Unlock()
	if fn != nil {
		return fn(ctx, entry)
	}
	return nil
}

func (l *settleTestListener) Delete(ctx context.Context, entry registry.Entry) error {
	l.mu.Lock()
	l.events = append(l.events, "delete:"+entry.ID.String())
	fn := l.onDelete
	l.mu.Unlock()
	if fn != nil {
		return fn(ctx, entry)
	}
	return nil
}

func (l *settleTestListener) Begin(_ context.Context) error {
	l.mu.Lock()
	l.events = append(l.events, "begin")
	l.mu.Unlock()
	return nil
}

func (l *settleTestListener) Commit(_ context.Context) error {
	l.mu.Lock()
	l.events = append(l.events, "commit")
	l.commitCount++
	l.mu.Unlock()
	return nil
}

func (l *settleTestListener) Discard(_ context.Context) error {
	l.mu.Lock()
	l.events = append(l.events, "discard")
	l.discardCount++
	l.mu.Unlock()
	return nil
}

func (l *settleTestListener) snapshot() (evts []string, commits, discards int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.events...), l.commitCount, l.discardCount
}

func TestBusRunner_SettlesStaleConsumerBeforeSingleCommit(t *testing.T) {
	bus := newObservedBus()
	defer bus.Stop()
	ctx, cleanup := listenerTestContext(t, bus)
	defer cleanup()
	ctx = event.WithBus(ctx, bus)

	source := &fakeStaleSource{}
	consumerID := registry.NewID("app", "consumer")
	writerID := registry.NewID("app", "writer")

	listener := &settleTestListener{}
	listener.onAdd = func(_ context.Context, entry registry.Entry) error {
		if entry.ID.Equal(writerID) {
			// Simulate a listener changing a variable during the transition.
			source.push(registry.StaleBatch{
				Entries:   []registry.ID{consumerID},
				Variables: []string{"SECRET"},
			})
		}
		return nil
	}

	handler := events.NewRegistryHandler("test.*", listener)
	sub, err := bus.Subscribe(ctx, registry.System, make(chan event.Event, 32))
	require.NoError(t, err)
	bus.Unsubscribe(ctx, sub)

	ch := make(chan event.Event, 64)
	subID, err := bus.Subscribe(ctx, registry.System, ch)
	require.NoError(t, err)
	defer bus.Unsubscribe(ctx, subID)
	go func() {
		for evt := range ch {
			_ = handler.Handle(ctx, evt)
		}
	}()

	participantID := handler.(registry.TransactionParticipant).RegistryTransactionParticipantID()
	resolver := topology.NewResolver()
	builder := topology.NewStateBuilder(zap.NewNop(), resolver)
	br := NewBusRunner(bus, zap.NewNop(), builder,
		WithTransactionParticipants(func() []string { return []string{participantID} }),
		WithStaleEntrySource(source),
	)

	cs := registry.ChangeSet{
		{Kind: registry.EntryCreate, Entry: registry.Entry{ID: consumerID, Kind: "test.svc", Data: payload.NewString("c")}},
		{Kind: registry.EntryCreate, Entry: registry.Entry{ID: writerID, Kind: "test.svc", Data: payload.NewString("w")}},
	}

	_, err = br.Transition(ctx, nil, cs, nil)
	require.NoError(t, err)

	evts, commits, discards := listener.snapshot()
	assert.Equal(t, 1, commits, "listeners must observe exactly one TxCommit")
	assert.Equal(t, 0, discards)
	assert.Equal(t, []string{
		"begin",
		"add:app:consumer",
		"add:app:writer",
		"update:app:consumer",
		"commit",
	}, evts)
}

func TestBusRunner_SettleFailureRollsBackAndDiscardsTransaction(t *testing.T) {
	bus := newObservedBus()
	defer bus.Stop()
	ctx, cleanup := listenerTestContext(t, bus)
	defer cleanup()
	ctx = event.WithBus(ctx, bus)

	source := &fakeStaleSource{}
	consumerID := registry.NewID("app", "consumer")
	writerID := registry.NewID("app", "writer")

	listener := &settleTestListener{}
	listener.onAdd = func(_ context.Context, entry registry.Entry) error {
		if entry.ID.Equal(writerID) {
			source.push(registry.StaleBatch{
				Entries:   []registry.ID{consumerID},
				Variables: []string{"SECRET"},
			})
		}
		return nil
	}
	listener.onUpdate = func(_ context.Context, entry registry.Entry) error {
		if entry.ID.Equal(consumerID) {
			return errors.New("rejected refreshed value")
		}
		return nil
	}

	handler := events.NewRegistryHandler("test.*", listener)
	ch := make(chan event.Event, 64)
	subID, err := bus.Subscribe(ctx, registry.System, ch)
	require.NoError(t, err)
	defer bus.Unsubscribe(ctx, subID)
	go func() {
		for evt := range ch {
			_ = handler.Handle(ctx, evt)
		}
	}()

	participantID := handler.(registry.TransactionParticipant).RegistryTransactionParticipantID()
	resolver := topology.NewResolver()
	builder := topology.NewStateBuilder(zap.NewNop(), resolver)
	br := NewBusRunner(bus, zap.NewNop(), builder,
		WithTransactionParticipants(func() []string { return []string{participantID} }),
		WithStaleEntrySource(source),
	)

	aborted := false
	cs := registry.ChangeSet{
		{Kind: registry.EntryCreate, Entry: registry.Entry{ID: consumerID, Kind: "test.svc", Data: payload.NewString("c")}},
		{Kind: registry.EntryCreate, Entry: registry.Entry{ID: writerID, Kind: "test.svc", Data: payload.NewString("w")}},
	}

	rolledState, err := br.Transition(ctx, nil, cs, func(context.Context) { aborted = true })
	require.Error(t, err)
	assert.Contains(t, err.Error(), "rejected refreshed value")
	assert.True(t, aborted, "abort hook must run before rollback")
	assert.Empty(t, rolledState, "state must roll back to empty initial state")

	evts, commits, discards := listener.snapshot()
	assert.Equal(t, 0, commits, "failed settle must not commit")
	assert.Equal(t, 1, discards, "failed settle must discard transaction")
	assert.Contains(t, evts, "delete:app:consumer")
	assert.Contains(t, evts, "delete:app:writer")
}

func TestBusRunner_SettleSortsRoundByDependenciesAndStopsOnCycle(t *testing.T) {
	bus := newObservedBus()
	defer bus.Stop()
	ctx, cleanup := listenerTestContext(t, bus)
	defer cleanup()
	ctx = event.WithBus(ctx, bus)

	source := &fakeStaleSource{}
	baseID := registry.NewID("app", "base")
	depID := registry.NewID("app", "dep")

	listener := &settleTestListener{}
	listener.onUpdate = func(_ context.Context, entry registry.Entry) error {
		// Every update keeps marking dep stale to force a cycle error.
		if entry.ID.Equal(depID) {
			source.push(registry.StaleBatch{
				Entries:   []registry.ID{depID},
				Variables: []string{"LOOP_VAR"},
			})
		}
		return nil
	}

	handler := events.NewRegistryHandler("test.*", listener)
	ch := make(chan event.Event, 64)
	subID, err := bus.Subscribe(ctx, registry.System, ch)
	require.NoError(t, err)
	defer bus.Unsubscribe(ctx, subID)
	go func() {
		for evt := range ch {
			_ = handler.Handle(ctx, evt)
		}
	}()

	participantID := handler.(registry.TransactionParticipant).RegistryTransactionParticipantID()
	resolver := topology.NewResolver()
	require.NoError(t, resolver.RegisterPattern(registry.DependencyPattern{Path: "meta.depends_on"}))
	builder := topology.NewStateBuilder(zap.NewNop(), resolver)
	br := NewBusRunner(bus, zap.NewNop(), builder,
		WithTransactionParticipants(func() []string { return []string{participantID} }),
		WithStaleEntrySource(source),
	)

	initial := registry.State{
		{ID: baseID, Kind: "test.svc", Data: payload.NewString("b")},
		{ID: depID, Kind: "test.svc", Meta: attrs.NewBagFrom(map[string]any{"depends_on": baseID.String()}), Data: payload.NewString("d")},
	}
	// Seed round 1 in reverse order [dep, base] so sort must put base before dep.
	source.push(registry.StaleBatch{
		Entries:   []registry.ID{depID, baseID},
		Variables: []string{"LOOP_VAR"},
	})

	_, err = br.Transition(ctx, initial, nil, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "did not converge")
	assert.Contains(t, err.Error(), depID.String())
	assert.Contains(t, err.Error(), "LOOP_VAR")

	evts, commits, discards := listener.snapshot()
	assert.Equal(t, 0, commits)
	assert.Equal(t, 1, discards)
	// First round must apply base before dep.
	baseIdx, depIdx := -1, -1
	for i, e := range evts {
		if e == "update:app:base" && baseIdx < 0 {
			baseIdx = i
		}
		if e == "update:app:dep" && depIdx < 0 {
			depIdx = i
		}
	}
	require.GreaterOrEqual(t, baseIdx, 0)
	require.GreaterOrEqual(t, depIdx, 0)
	assert.Less(t, baseIdx, depIdx, "dependency base must refresh before dependant dep")
}
