// SPDX-License-Identifier: MPL-2.0

package events

import (
	"context"
	"errors"
	"strconv"
	"sync/atomic"

	"github.com/wippyai/runtime/api/env"
	"github.com/wippyai/runtime/api/event"
	"github.com/wippyai/runtime/api/registry"
	"github.com/wippyai/runtime/internal/wildcard"
	"github.com/wippyai/runtime/system/eventbus"
)

// ErrSkipOperation is a special error type that indicates the operation should be skipped
// without triggering a reject event
var ErrSkipOperation = errors.New("skip operation")

var transactionParticipantSeq atomic.Uint64

// NewRegistryHandler adapts a registry listener with pattern matching to event router
func NewRegistryHandler(kinds registry.Kind, listener registry.EntryListener) eventbus.EventHandler {
	w := wildcard.NewWildcard(kinds)
	txParticipantID := ""
	if _, ok := listener.(registry.TransactionListener); ok {
		txParticipantID = nextTransactionParticipantID()
	}

	inner := eventbus.NewBaseHandler(
		eventbus.Pattern{System: registry.System, Kind: registry.AllEvents},
		func(ctx context.Context, evt event.Event) error {
			bus := event.GetBus(ctx)
			entry, ok := evt.Data.(registry.Entry)
			if !ok {
				// Handle transaction events
				switch evt.Kind {
				case registry.TxBegin:
					if tx, ok := listener.(registry.TransactionListener); ok {
						transactionReply(ctx, bus, evt.Path, txParticipantID, tx.Begin(ctx))
					}
					return nil
				case registry.TxCommit:
					if tx, ok := listener.(registry.TransactionListener); ok {
						transactionReply(ctx, bus, evt.Path, txParticipantID, tx.Commit(ctx))
					}
					return nil
				case registry.TxDiscard:
					if tx, ok := listener.(registry.TransactionListener); ok {
						transactionReply(ctx, bus, evt.Path, txParticipantID, tx.Discard(ctx))
					}
					return nil
				}

				// Skip if not a registry entry event
				return nil
			}

			// Pattern match on entry.Kind
			if !w.Match(entry.Kind) {
				return nil
			}

			// Validate data for non-delete operations
			if evt.Kind != registry.EntryDelete && entry.Data == nil {
				reject(ctx, bus, entry.ID, NewConfigDataRequiredError())
				return nil
			}

			err := DispatchEntry(ctx, evt.Kind, entry, listener)
			if err != nil {
				if errors.Is(err, ErrSkipOperation) {
					return nil
				}
				reject(ctx, bus, entry.ID, err)
				return nil
			}

			accept(ctx, bus, entry.ID)
			return nil
		},
	)
	return &transactionAwareHandler{inner: inner, replyKinds: w, transactionParticipantID: txParticipantID}
}

// DispatchEntry invokes listener for one registry entry event inside an env
// resolution scope. On a successful Add or Update it commits every resolution
// opened during the call; on failure it discards them; on a successful Delete
// it forgets the entry's records from the env tracker.
func DispatchEntry(ctx context.Context, kind event.Kind, entry registry.Entry, listener registry.EntryListener) error {
	switch kind {
	case registry.EntryCreate:
		scope := env.NewScope()
		if err := listener.Add(env.WithScope(ctx, scope), entry); err != nil {
			scope.Discard()
			return err
		}
		scope.Commit()
		return nil
	case registry.EntryUpdate:
		scope := env.NewScope()
		if err := listener.Update(env.WithScope(ctx, scope), entry); err != nil {
			scope.Discard()
			return err
		}
		scope.Commit()
		return nil
	case registry.EntryDelete:
		if err := listener.Delete(ctx, entry); err != nil {
			return err
		}
		if reg := env.GetRegistry(ctx); reg != nil {
			if tracker, ok := reg.(env.Tracker); ok {
				tracker.Forget(entry.ID)
			}
		}
		return nil
	default:
		return NewUnknownEventKindError(kind)
	}
}

func accept(ctx context.Context, bus event.Bus, id registry.ID) {
	bus.Send(ctx, event.Event{
		System: registry.System,
		Kind:   registry.EntryAccept,
		Path:   id.String(),
	})
}

func reject(ctx context.Context, bus event.Bus, id registry.ID, err error) {
	bus.Send(ctx, event.Event{
		System: registry.System,
		Kind:   registry.EntryReject,
		Path:   id.String(),
		Data:   err,
	})
}

func transactionReply(ctx context.Context, bus event.Bus, path event.Path, participantID string, err error) {
	if bus == nil || participantID == "" {
		return
	}
	kind := registry.TxAccept
	var data any
	if err != nil {
		kind = registry.TxReject
		data = err
	}
	bus.Send(ctx, event.Event{
		System: registry.System,
		Kind:   kind,
		Path:   participantReplyPath(path, participantID),
		Data:   data,
	})
}

// NewTransactionHandler creates an event handler that only processes transaction events
func NewTransactionHandler(listener registry.TransactionListener) eventbus.EventHandler {
	txParticipantID := nextTransactionParticipantID()
	inner := eventbus.NewBaseHandler(
		eventbus.Pattern{System: registry.System, Kind: registry.AllEvents},
		func(ctx context.Context, evt event.Event) error {
			bus := event.GetBus(ctx)
			switch evt.Kind {
			case registry.TxBegin:
				transactionReply(ctx, bus, evt.Path, txParticipantID, listener.Begin(ctx))
				return nil
			case registry.TxCommit:
				transactionReply(ctx, bus, evt.Path, txParticipantID, listener.Commit(ctx))
				return nil
			case registry.TxDiscard:
				transactionReply(ctx, bus, evt.Path, txParticipantID, listener.Discard(ctx))
				return nil
			default:
				return nil
			}
		},
	)
	return &transactionAwareHandler{inner: inner, transactionParticipantID: txParticipantID}
}

type transactionAwareHandler struct {
	inner eventbus.EventHandler
	// replyKinds matches the entry kinds this handler answers. A
	// transaction-only handler leaves it nil: it never replies to an entry
	// operation.
	replyKinds               *wildcard.Wildcard
	transactionParticipantID string
}

// HandlesKind implements registry.KindHandler.
func (h *transactionAwareHandler) HandlesKind(kind registry.Kind) bool {
	return h.replyKinds != nil && h.replyKinds.Match(kind)
}

func (h *transactionAwareHandler) Pattern() eventbus.Pattern {
	return h.inner.Pattern()
}

func (h *transactionAwareHandler) Handle(ctx context.Context, evt event.Event) error {
	return h.inner.Handle(ctx, evt)
}

func (h *transactionAwareHandler) RegistryTransactionParticipantID() string {
	return h.transactionParticipantID
}

func nextTransactionParticipantID() string {
	return "registry.tx." + strconv.FormatUint(transactionParticipantSeq.Add(1), 10)
}

func participantReplyPath(path event.Path, participantID string) event.Path {
	return path + "/" + participantID
}
