// SPDX-License-Identifier: MPL-2.0

package sqs

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awssqs "github.com/aws/aws-sdk-go-v2/service/sqs"
	"github.com/stretchr/testify/require"
	"github.com/wippyai/runtime/api/attrs"
	"github.com/wippyai/runtime/api/payload"
	queueapi "github.com/wippyai/runtime/api/queue"
	"github.com/wippyai/runtime/api/registry"
)

func TestReceiveMixedMessagePackBodies(t *testing.T) {
	d := setupDriver(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	q := registry.NewID("test", fmt.Sprintf("mp-read-%d", time.Now().UnixNano()))
	require.NoError(t, d.DeclareQueue(ctx, q, &queueapi.Config{Codec: payload.MsgPack}))
	url := aws.String(d.queues[q].url)

	// Put bytes on the wire independently of the driver's current publisher.
	for _, body := range []string{"wippy:msgpack:v1:!!", "*", "wippy:msgpack:v1:gaFhAA=="} {
		_, err := d.client.SendMessage(ctx, &awssqs.SendMessageInput{QueueUrl: url, MessageBody: aws.String(body)})
		require.NoError(t, err)
	}
	deliveries := make(chan *queueapi.Delivery)
	options := &queueapi.ConsumerOptions{DriverOptions: attrs.NewBagFrom(map[string]any{
		"sqs": attrs.NewBagFrom(map[string]any{"visibility_timeout": 1}),
	})}
	stop, err := d.Attach(ctx, q, options, deliveries)
	require.NoError(t, err)
	defer stop()
	var bodies [][]byte
	for range 2 {
		select {
		case item := <-deliveries:
			require.Equal(t, payload.MsgPack, item.Message.Body.Format())
			bodies = append(bodies, item.Message.Body.Data().([]byte))
			require.NoError(t, item.Ack(ctx))
			item.Invalidate()
			queueapi.ReleaseMessage(item.Message)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	require.ElementsMatch(t, [][]byte{{42}, {0x81, 0xa1, 'a', 0}}, bodies)
	stop()
	// Read the malformed message directly after its visibility timeout.
	remaining, err := d.client.ReceiveMessage(ctx, &awssqs.ReceiveMessageInput{QueueUrl: url, WaitTimeSeconds: 5})
	require.NoError(t, err)
	require.Len(t, remaining.Messages, 1)
	require.Equal(t, "wippy:msgpack:v1:!!", aws.ToString(remaining.Messages[0].Body))
}

func TestDecodeSQSBody(t *testing.T) {
	for _, body := range []string{"wippy:msgpack:v2:Kg==", "wippy:msgpack:v1:", "wippy:msgpack:v1:!!",
		"wippy:msgpack:v1:K\ng==", "wippy:msgpack:v1:Kh=="} {
		_, err := decodeBody(payload.MsgPack, body)
		require.Error(t, err, "%q", body)
	}
	for _, codec := range []string{payload.JSON, payload.String} {
		const text = "wippy:msgpack:v1:Kg=="
		got, err := decodeBody(codec, text)
		require.NoError(t, err)
		require.Equal(t, []byte(text), got)
	}
}
