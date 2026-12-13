// SPDX-License-Identifier: MPL-2.0

package sqs

import (
	"context"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awssqs "github.com/aws/aws-sdk-go-v2/service/sqs"
	"github.com/aws/smithy-go/middleware"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/wippyai/runtime/api/payload"
	queueapi "github.com/wippyai/runtime/api/queue"
	"github.com/wippyai/runtime/api/registry"
	sqsapi "github.com/wippyai/runtime/api/service/aws/sqs"
	"go.uber.org/zap"
)

// Redeclaring a queue that already exists in the driver map must swap in
// the latest cfg pointer rather than dropping the update. The contract
// mirrors the memory and AMQP drivers: DeclareQueue is idempotent on
// identity but re-applies the latest Config so later Publish/GetQueueInfo
// see the new codec / delivery / driver-options.
func TestDeclareQueue_RedeclarationUpdatesConfig(t *testing.T) {
	driver := &Driver{
		id:     registry.NewID("test", "sqs"),
		logger: zap.NewNop(),
		cfg:    &sqsapi.Config{},
		queues: map[registry.ID]*declaredQueue{},
	}

	queueID := registry.NewID("app", "orders")

	initial := &queueapi.Config{Codec: "json"}
	driver.queues[queueID] = &declaredQueue{
		name: queueID.Name,
		url:  "http://local/queues/app-orders",
		cfg:  initial,
	}

	updated := &queueapi.Config{Codec: "msgpack"}
	require.NoError(t, driver.DeclareQueue(context.Background(), queueID, updated))

	assert.Same(t, updated, driver.queues[queueID].cfg,
		"redeclare must swap in the latest cfg pointer")
	assert.Equal(t, "http://local/queues/app-orders", driver.queues[queueID].url,
		"redeclare must preserve the existing SQS URL; no re-resolution")
}

func TestCanceledDeclarationPreservesBinding(t *testing.T) {
	id := registry.NewID("app", "orders")
	for _, tc := range []struct {
		name string
		dest string
	}{
		{"cached", "orders"},
		{"resolved", "new-orders"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			original := &queueapi.Config{Codec: "json"}
			q := &declaredQueue{cfg: original, name: id.Name, url: "old-url"}
			d := &Driver{queues: map[registry.ID]*declaredQueue{id: q}, logger: zap.NewNop()}
			if tc.dest == id.Name {
				cancel()
			} else {
				// Complete the SDK lookup successfully as the caller cancels.
				lookup := middleware.InitializeMiddlewareFunc("resolvedQueue", func(
					context.Context, middleware.InitializeInput, middleware.InitializeHandler,
				) (middleware.InitializeOutput, middleware.Metadata, error) {
					cancel()
					out := &awssqs.GetQueueUrlOutput{QueueUrl: aws.String("new-url")}
					return middleware.InitializeOutput{Result: out}, middleware.Metadata{}, nil
				})
				addLookup := func(stack *middleware.Stack) error {
					return stack.Initialize.Add(lookup, middleware.Before)
				}
				d.client = awssqs.New(awssqs.Options{APIOptions: []func(*middleware.Stack) error{addLookup}})
			}
			err := d.DeclareQueue(ctx, id, &queueapi.Config{QueueName: tc.dest, Codec: "msgpack"})
			assert.ErrorIs(t, err, context.Canceled)
			assert.Same(t, original, d.queues[id].cfg)
			assert.Equal(t, "old-url", d.queues[id].url)
			assert.Equal(t, id.Name, d.queues[id].name)
		})
	}
}

func TestRedeclareRoutesToNewQueue(t *testing.T) {
	d := setupDriver(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	id := registry.NewID("test", "source-"+uuid.NewString())
	dest := registry.NewID("test", "dest-"+uuid.NewString())

	require.NoError(t, d.DeclareQueue(ctx, id, &queueapi.Config{}))
	require.NoError(t, d.DeclareQueue(ctx, dest, &queueapi.Config{}))
	originalURL := d.queues[id].url
	publish := func(body string) {
		t.Helper()
		require.NoError(t, d.Publish(ctx, id, queueapi.NewMessage(payload.NewPayload(body, payload.JSON))))
	}
	publish(`"before"`)
	deliveries := make(chan *queueapi.Delivery)
	stop, err := d.Attach(ctx, id, nil, deliveries)
	require.NoError(t, err)
	defer stop()
	var pending *queueapi.Delivery
	select {
	case pending = <-deliveries:
		defer queueapi.ReleaseMessage(pending.Message)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	stop()

	require.NoError(t, d.DeclareQueue(ctx, id, &queueapi.Config{QueueName: dest.Name}))
	publish(`"after"`)
	require.NoError(t, pending.Ack(ctx))
	old, err := d.client.ReceiveMessage(ctx, &awssqs.ReceiveMessageInput{QueueUrl: aws.String(originalURL)})
	require.NoError(t, err)
	require.Empty(t, old.Messages, "the old queue should receive no further publishes")
	queued, err := d.client.ReceiveMessage(ctx, &awssqs.ReceiveMessageInput{
		QueueUrl: aws.String(d.queues[dest].url), WaitTimeSeconds: 1,
	})
	require.NoError(t, err)
	require.Len(t, queued.Messages, 1, "the next publish must reach the newly selected physical queue")
	require.Equal(t, `"after"`, aws.ToString(queued.Messages[0].Body))
}

func TestFailedRetargetPreservesResolvedQueue(t *testing.T) {
	d := setupDriver(t)
	id := registry.NewID("test", "source-"+uuid.NewString())
	require.NoError(t, d.DeclareQueue(t.Context(), id, &queueapi.Config{}))
	originalURL := d.queues[id].url
	originalConfig := d.queues[id].cfg
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	require.Error(t, d.DeclareQueue(canceled, id, &queueapi.Config{QueueName: "unresolved"}))
	require.Equal(t, originalURL, d.queues[id].url)
	require.Same(t, originalConfig, d.queues[id].cfg)
}
