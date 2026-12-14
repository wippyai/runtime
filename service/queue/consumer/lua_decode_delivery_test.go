// SPDX-License-Identifier: MPL-2.0

package consumer

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	lua "github.com/wippyai/go-lua"
	ctxapi "github.com/wippyai/runtime/api/context"
	"github.com/wippyai/runtime/api/event"
	functionapi "github.com/wippyai/runtime/api/function"
	"github.com/wippyai/runtime/api/payload"
	"github.com/wippyai/runtime/api/process"
	queueapi "github.com/wippyai/runtime/api/queue"
	"github.com/wippyai/runtime/api/registry"
	"github.com/wippyai/runtime/api/runtime"
	consumerapi "github.com/wippyai/runtime/api/service/queue/consumer"
	"github.com/wippyai/runtime/internal/uniqid"
	"github.com/wippyai/runtime/runtime/lua/engine"
	luapayload "github.com/wippyai/runtime/runtime/lua/engine/payload"
	"github.com/wippyai/runtime/system/eventbus"
	functionsys "github.com/wippyai/runtime/system/function"
	systempayload "github.com/wippyai/runtime/system/payload"
	"github.com/wippyai/runtime/system/scheduler/pool"
	"github.com/wippyai/runtime/system/scheduler/pool/static"
)

func TestConsumerRejectsMalformedLuaDelivery(t *testing.T) {
	ctx, cancel := context.WithTimeout(ctxapi.NewRootContext(), 5*time.Second)
	defer cancel()
	ctx = process.WithPIDGenerator(ctx, uniqid.NewPIDGenerator(uniqid.NewGenerator(), "test"))
	transcoder := systempayload.NewTranscoder()
	luapayload.RegisterJSON(transcoder)
	luapayload.RegisterMsgPack(transcoder)
	ctx = payload.WithTranscoder(ctx, transcoder)

	bus := eventbus.NewBus()
	t.Cleanup(bus.Stop)
	functions := functionsys.NewFunctionRegistry(bus, nil)
	require.NoError(t, functions.Start(ctx))
	t.Cleanup(func() { require.NoError(t, functions.Stop()) })
	funcID := registry.NewID("test", "handle")

	type call struct {
		count       int
		nilBody     bool
		hasDelivery bool
	}
	calls := make(chan call, 8)
	results := make(chan error, 1)

	factory := engine.NewFactory(engine.FactoryConfig{
		Script:     `return {handle = function(...) record_delivery(...); return true end}`,
		ScriptName: "queue_decode_fixture",
		ModuleBinders: []engine.ModuleBinder{
			engine.LoadCoreModules,
			func(l *lua.LState) error {
				l.SetGlobal("record_delivery", lua.LGoFunc(func(l *lua.LState) int {
					_, hasDelivery := queueapi.GetDelivery(l.Context())
					calls <- call{count: l.GetTop(), nilBody: l.Get(1) == lua.LNil, hasDelivery: hasDelivery}
					return 0
				}))
				return nil
			},
		},
	})
	workers, err := static.New(factory, nil, static.Config{Workers: 1}, pool.ExecutionHooks{
		OnComplete: func(_ context.Context, result *runtime.Result) { results <- result.Error },
	})
	require.NoError(t, err)
	workers.Start()
	t.Cleanup(workers.Stop)

	replies := make(chan event.Event, 1)
	sub, err := bus.SubscribeP(ctx, functionapi.System, "function.(accept|reject)", replies)
	require.NoError(t, err)
	t.Cleanup(func() { bus.Unsubscribe(context.Background(), sub) })
	bus.Send(ctx, event.Event{
		System: functionapi.System,
		Kind:   functionapi.FunctionRegister,
		Path:   funcID.String(),
		Data: &functionapi.FuncEntry{
			Handler: func(ctx context.Context, task runtime.Task) (*runtime.Result, error) {
				return workers.Call(ctx, "handle", task.Payloads)
			},
		},
	})
	select {
	case response := <-replies:
		require.Equal(t, functionapi.FunctionAccept, response.Kind)
		require.Equal(t, funcID.String(), response.Path)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}

	consumer := NewConsumer(
		registry.NewID("test", "consumer"),
		&consumerapi.Config{ConsumerOptions: queueapi.ConsumerOptions{
			Queue: registry.NewID("test", "jobs"),
			Func:  funcID,
		}},
		nil, functions, nil, nil,
	)
	for _, test := range []struct {
		body        payload.Payload
		name        string
		decodeError string
	}{
		{name: "malformed JSON", body: payload.NewPayload([]byte("{"), payload.JSON), decodeError: "failed to decode JSON"},
		{name: "JSON null", body: payload.NewPayload([]byte("null"), payload.JSON)},
		{name: "truncated MsgPack", body: payload.NewPayload([]byte{0x92, 0x01}, payload.MsgPack), decodeError: "failed to decode MsgPack"},
		{name: "MsgPack nil", body: payload.NewPayload([]byte{0xc0}, payload.MsgPack)},
		{name: "nil message body"},
	} {
		t.Run(test.name, func(t *testing.T) {
			var acked, nacked int
			delivery := &queueapi.Delivery{
				Message: queueapi.NewMessage(test.body),
				Ack:     func(context.Context) error { acked++; return nil },
				Nack:    func(context.Context) error { nacked++; return nil },
			}
			consumer.processDelivery(ctx, delivery, 0)
			require.True(t, delivery.Released())

			var resultErr error
			select {
			case resultErr = <-results:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			var invoked []call
			for len(calls) != 0 {
				invoked = append(invoked, <-calls)
			}
			if test.decodeError != "" {
				assert.ErrorContains(t, resultErr, test.decodeError)
				assert.Zero(t, acked)
				assert.Equal(t, 1, nacked)
				assert.Empty(t, invoked, "malformed delivery must never execute the Lua handler")
				return
			}

			require.NoError(t, resultErr)
			assert.Equal(t, 1, acked)
			assert.Zero(t, nacked)
			assert.Equal(t, []call{{count: 1, nilBody: true, hasDelivery: true}}, invoked)
		})
	}
}
