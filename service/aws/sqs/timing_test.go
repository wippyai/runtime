// SPDX-License-Identifier: MPL-2.0

package sqs

import (
	"math"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	awssqs "github.com/aws/aws-sdk-go-v2/service/sqs"
	"github.com/aws/aws-sdk-go-v2/service/sqs/types"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/wippyai/runtime/api/attrs"
	"github.com/wippyai/runtime/api/payload"
	queueapi "github.com/wippyai/runtime/api/queue"
	"github.com/wippyai/runtime/api/registry"
)

func TestInvalidVisibilityCannotReplaceCachedConfig(t *testing.T) {
	id := registry.NewID("app", "orders")
	old := &queueapi.Config{}
	d := &Driver{cfg: mustSQSCfg(), queues: map[registry.ID]*declaredQueue{id: {cfg: old, name: id.Name}}}
	for _, v := range []any{int64(4294967297), 43201, -1, "10", 2.5} {
		cfg := &queueapi.Config{DriverOptions: attrs.Bag{"sqs": attrs.Bag{optionQueueDefaultVisibilityTimeout: v}}}
		require.ErrorContains(t, d.DeclareQueue(t.Context(), id, cfg), optionQueueDefaultVisibilityTimeout)
		require.Same(t, old, d.queues[id].cfg)
	}
}

func TestDeclareQueueSetsVisibilityOnBroker(t *testing.T) {
	driver := setupDriver(t)
	id := registry.NewID("app", "visibility-"+uuid.NewString())
	require.NoError(t, driver.DeclareQueue(t.Context(), id, &queueapi.Config{}))
	previousURL := driver.queues[id].url
	cfg := &queueapi.Config{
		QueueName: id.Name + "-replacement",
		DriverOptions: attrs.Bag{"sqs": attrs.Bag{
			optionQueueDefaultVisibilityTimeout: 120,
			optionVisibilityTimeout:             45,
		}},
	}
	require.NoError(t, driver.DeclareQueue(t.Context(), id, cfg))

	url := aws.String(driver.queues[id].url)
	require.NotEqual(t, previousURL, *url)
	got, err := driver.client.GetQueueAttributes(t.Context(), &awssqs.GetQueueAttributesInput{
		QueueUrl:       url,
		AttributeNames: []types.QueueAttributeName{types.QueueAttributeNameVisibilityTimeout},
	})
	require.NoError(t, err)
	require.Equal(t, "120", got.Attributes[string(types.QueueAttributeNameVisibilityTimeout)])
}

func TestPublishDelayBounds(t *testing.T) {
	for _, v := range []any{-1, 901, 1.5, "5", int64(4294967297), math.NaN()} {
		var entry types.SendMessageBatchRequestEntry
		require.ErrorContains(t, applyHeaders(&entry, attrs.Bag{publishDelaySeconds: v}), publishDelaySeconds)
	}
	for _, n := range []int{0, 1, 900} {
		var entry types.SendMessageBatchRequestEntry
		require.NoError(t, applyHeaders(&entry, attrs.Bag{publishDelaySeconds: n}))
		require.Equal(t, int32(n), entry.DelaySeconds)
		require.Empty(t, entry.MessageAttributes)
	}
}

func TestReceiveTimingBounds(t *testing.T) {
	for _, tc := range []struct {
		key   string
		limit int32
	}{{optionWaitTime, 20}, {optionVisibilityTimeout, 43200}} {
		for _, v := range []any{-1, tc.limit + 1, 2.5, "5", int64(4294967297)} {
			_, _, _, err := resolveReceiveParams(&queueapi.ConsumerOptions{DriverOptions: attrs.Bag{"sqs": attrs.Bag{tc.key: v}}})
			require.ErrorContains(t, err, tc.key)
		}
	}
	for _, v := range []int32{0, 43200} {
		n, w, vis, err := resolveReceiveParams(&queueapi.ConsumerOptions{Prefetch: math.MaxInt, DriverOptions: attrs.Bag{"sqs": attrs.Bag{optionWaitTime: 0, optionVisibilityTimeout: v}}})
		require.NoError(t, err)
		require.Equal(t, int32(10), n)
		require.Equal(t, int32(20), w)
		require.Equal(t, v, vis)
	}
}

func TestFIFORejectsMessageTimer(t *testing.T) {
	d := setupDriver(t)
	id := registry.NewID("app", "timing-"+uuid.NewString()+".fifo")
	require.NoError(t, d.DeclareQueue(t.Context(), id, &queueapi.Config{}))
	msg := queueapi.NewMessage(payload.NewPayload([]byte("{}"), payload.JSON))
	msg.Headers.Set(publishMessageGroup, "orders")
	msg.Headers.Set(publishDedupID, "invoice")
	msg.Headers.Set(publishDelaySeconds, 10)
	require.ErrorContains(t, d.Publish(t.Context(), id, msg), "queue-level delay")
}
