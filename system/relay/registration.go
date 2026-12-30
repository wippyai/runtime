// SPDX-License-Identifier: MPL-2.0

package relay

import (
	"context"

	"github.com/wippyai/runtime/api/event"
	"github.com/wippyai/runtime/api/pid"
	api "github.com/wippyai/runtime/api/relay"
)

const hostReplyPattern = "host.(accept|reject)"

// RegisterHost asks the node manager to register a host and returns once the
// node resolves it, so a service that depends on the host can start.
func RegisterHost(ctx context.Context, bus event.Bus, hostID pid.HostID, host api.Receiver) error {
	return requestHost(ctx, bus, event.Event{
		System: api.System,
		Kind:   api.HostRegister,
		Path:   hostID,
		Data:   host,
	})
}

// UnregisterHost asks the node manager to remove a host and returns once the
// node no longer resolves it. A later registration of the same host then
// receives its own reply.
func UnregisterHost(ctx context.Context, bus event.Bus, hostID pid.HostID) error {
	return requestHost(ctx, bus, event.Event{
		System: api.System,
		Kind:   api.HostDelete,
		Path:   hostID,
	})
}

func requestHost(ctx context.Context, bus event.Bus, request event.Event) error {
	await := event.GetAwaitService(ctx)
	if await == nil {
		return NewHostRequestError(request.Path, request.Kind, ErrAwaitServiceNotAvailable)
	}
	waiter, err := await.Prepare(ctx, api.System, hostReplyPattern, request.Path, 0)
	if err != nil {
		return NewHostRequestError(request.Path, request.Kind, err)
	}
	bus.Send(ctx, request)

	result := waiter.Wait()
	if result.Error != nil {
		return NewHostRequestError(request.Path, request.Kind, result.Error)
	}
	if !result.Accepted {
		return NewHostRejectedError(request.Path, request.Kind, result.Event.Data)
	}
	return nil
}
