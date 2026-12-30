// SPDX-License-Identifier: MPL-2.0

package terminal

import (
	"context"
	"time"

	ctxapi "github.com/wippyai/runtime/api/context"
	"github.com/wippyai/runtime/api/event"
)

// acknowledged replies to every request with an accept.
type acknowledged struct{}

func (acknowledged) Prepare(context.Context, event.System, event.Kind, event.Path, time.Duration) (event.AwaitWaiter, error) {
	return acknowledged{}, nil
}

func (acknowledged) Await(context.Context, event.System, event.Kind, event.Path, time.Duration) event.AwaitResult {
	return event.AwaitResult{Accepted: true}
}

func (acknowledged) Wait() event.AwaitResult { return event.AwaitResult{Accepted: true} }

func (acknowledged) Close() {}

func (acknowledged) Start(context.Context) error { return nil }

func (acknowledged) Stop() error { return nil }

func managerCtx() context.Context {
	return event.WithAwaitService(ctxapi.WithAppContext(context.Background(), ctxapi.NewAppContext()), acknowledged{})
}
