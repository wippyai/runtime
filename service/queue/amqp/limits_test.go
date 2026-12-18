// SPDX-License-Identifier: MPL-2.0

package amqp

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	amqp091 "github.com/rabbitmq/amqp091-go"
	"github.com/stretchr/testify/require"
	"github.com/wippyai/runtime/api/attrs"
	apierror "github.com/wippyai/runtime/api/error"
	queueapi "github.com/wippyai/runtime/api/queue"
	"github.com/wippyai/runtime/api/registry"
	amqpapi "github.com/wippyai/runtime/api/service/queue/amqp"
	systempayload "github.com/wippyai/runtime/system/payload"
	sysjson "github.com/wippyai/runtime/system/payload/json"
	"go.uber.org/zap/zaptest"
)

func TestQueueLimitDeclaration(t *testing.T) {
	if testAMQPURL == "" {
		t.Skip("requires RabbitMQ")
	}
	tc := systempayload.NewTranscoder()
	sysjson.Register(tc)
	d := NewDriver(registry.ParseID("test:limits"), &amqpapi.Config{URL: testAMQPURL, DefaultQueueExpiry: 800 * time.Hour}, tc, zaptest.NewLogger(t))
	ctx := context.Background()
	_, err := d.Start(ctx)
	require.NoError(t, err)
	defer d.Stop(ctx)
	id := registry.NewID("test", "limits-"+uuid.NewString())
	cfg := &queueapi.Config{DriverOptions: attrs.Bag{"amqp": attrs.Bag{optionMessageTTL: "720h", optionMaxLength: int64(4294967297)}}}
	require.NoError(t, d.DeclareQueue(ctx, id, cfg))
	defer func() {
		ch, e := d.getChannel()
		if e == nil {
			defer ch.Close()
			_, _ = ch.QueueDelete(id.Name, false, false, false)
		}
	}()
	ch, err := d.getChannel()
	require.NoError(t, err)
	defer ch.Close()
	_, err = ch.QueueDeclare(id.Name, true, false, false, false, amqp091.Table{
		"x-message-ttl": int64(2592000000),
		"x-expires":     int64(2880000000),
		"x-max-length":  int64(4294967297),
	})
	require.NoError(t, err)
	for _, bad := range []attrs.Bag{
		{optionMessageTTL: "15000"},
		{optionMessageTTL: "2msec"},
		{optionQueueExpiry: "1.5ms"},
		{optionMessageTTL: -1},
		{optionMaxLength: 1.5},
		{optionMaxLength: -1},
		{optionQueueExpiry: "-2s"},
	} {
		require.Error(t, d.DeclareQueue(ctx, id, &queueapi.Config{DriverOptions: attrs.Bag{"amqp": bad}}))
		require.Same(t, cfg, d.queues[id].cfg)
	}
}

func TestQueueLimitChangeRequiresBrokerAcceptance(t *testing.T) {
	d := setupDriver(t)
	ctx := context.Background()
	id := registry.NewID("test", "limit-update-"+uuid.NewString())
	current := &queueapi.Config{DriverOptions: attrs.Bag{"amqp": attrs.Bag{optionMessageTTL: "10s"}}}
	require.NoError(t, d.DeclareQueue(ctx, id, current))
	ch, err := d.getChannel()
	require.NoError(t, err)
	defer ch.Close()
	t.Cleanup(func() {
		c, err := d.getChannel()
		if err == nil {
			defer c.Close()
			_, _ = c.QueueDelete(id.Name, false, false, false)
		}
	})
	next := &queueapi.Config{DriverOptions: attrs.Bag{"amqp": attrs.Bag{optionMessageTTL: "12s"}}}
	err = d.DeclareQueue(ctx, id, next)
	var rejected apierror.Error
	require.ErrorAs(t, err, &rejected)
	require.Equal(t, apierror.Invalid, rejected.Kind())
	require.Equal(t, apierror.False, rejected.Retryable())
	var brokerErr *amqp091.Error
	require.ErrorAs(t, err, &brokerErr)
	require.Equal(t, amqp091.PreconditionFailed, brokerErr.Code)
	require.Same(t, current, d.queues[id].cfg)
	_, err = ch.QueueDeclare(id.Name, true, false, false, false, amqp091.Table{amqp091.QueueMessageTTLArg: int32(10000)})
	require.NoError(t, err)

	// A fresh declaration can install the new limit after the old queue is gone.
	_, err = ch.QueueDelete(id.Name, false, false, false)
	require.NoError(t, err)
	require.NoError(t, d.DeclareQueue(ctx, id, next))
	_, err = ch.QueueDeclare(id.Name, true, false, false, false, amqp091.Table{amqp091.QueueMessageTTLArg: int32(12000)})
	require.NoError(t, err)
}

func TestQueueLimitDefaults(t *testing.T) {
	d := &Driver{cfg: &amqpapi.Config{DefaultQueueTTL: time.Second, DefaultQueueExpiry: 2 * time.Second}}
	limits, err := d.queueLimits(nil)
	require.NoError(t, err)
	require.Equal(t, amqp091.Table{"x-message-ttl": int32(1000), "x-expires": int32(2000)}, limits.arguments())
	limits, err = d.queueLimits(attrs.Bag{optionMessageTTL: "0s", optionQueueExpiry: "0s", optionMaxLength: 0})
	require.NoError(t, err)
	require.Nil(t, limits.arguments())
	d.cfg.DefaultQueueTTL = time.Microsecond
	_, err = d.queueLimits(nil)
	require.Error(t, err)
}

func TestQueueLimitWireWidths(t *testing.T) {
	d := &Driver{cfg: &amqpapi.Config{}}
	limits, err := d.queueLimits(attrs.Bag{optionMessageTTL: "2147483647ms", optionQueueExpiry: "2147483648ms"})
	require.NoError(t, err)
	require.Equal(t, amqp091.Table{"x-message-ttl": int32(2147483647), "x-expires": int64(2147483648)}, limits.arguments())
}
