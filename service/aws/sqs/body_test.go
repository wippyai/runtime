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
	apierror "github.com/wippyai/runtime/api/error"
	"github.com/wippyai/runtime/api/payload"
	queueapi "github.com/wippyai/runtime/api/queue"
	"github.com/wippyai/runtime/api/registry"
)

func TestMessagePackBodyRoundTrip(t *testing.T) {
	d := setupDriver(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	q := registry.NewID("test", fmt.Sprintf("mp-%d", time.Now().UnixNano()))
	require.NoError(t, d.DeclareQueue(ctx, q, envelopeConfig(true)))
	deliveries := make(chan *queueapi.Delivery, 3)
	stop, err := d.Attach(ctx, q, &queueapi.ConsumerOptions{}, deliveries)
	require.NoError(t, err)
	defer stop()
	p := payload.NewPayload(map[string]any{"id": "A7"}, payload.Golang)
	encoded, err := d.tc.Transcode(p, payload.MsgPack)
	require.NoError(t, err)
	require.NoError(t, d.Publish(ctx, q, queueapi.NewMessage(p)))
	require.NoError(t, d.Publish(ctx, q, queueapi.NewMessage(p), queueapi.NewMessage(p)))
	for range 3 {
		select {
		case item := <-deliveries:
			require.Equal(t, payload.MsgPack, item.Message.Body.Format())
			require.Equal(t, encoded.Data(), item.Message.Body.Data())
			require.NoError(t, item.Ack(ctx))
			item.Invalidate()
			queueapi.ReleaseMessage(item.Message)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
}

func TestPublishRejectsEmptyMessagePackBeforeSendingBatch(t *testing.T) {
	d := setupDriver(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	q := registry.NewID("test", fmt.Sprintf("mp-empty-%d", time.Now().UnixNano()))
	require.NoError(t, d.DeclareQueue(ctx, q, envelopeConfig(true)))
	msgs := make([]*queueapi.Message, sqsBatchLimit+1)
	for i := range msgs {
		msgs[i] = queueapi.NewMessage(payload.NewPayload([]byte{42}, payload.MsgPack))
	}
	// A pre-encoded payload bypasses transcoding. Place it after a full wire batch.
	msgs[sqsBatchLimit].Body = payload.NewPayload([]byte{}, payload.MsgPack)
	err := d.Publish(ctx, q, msgs...)
	var invalid apierror.Error
	require.ErrorAs(t, err, &invalid)
	require.Equal(t, apierror.Invalid, invalid.Kind())
	require.Equal(t, apierror.False, invalid.Retryable())
	info, err := d.GetQueueInfo(ctx, q)
	require.NoError(t, err)
	require.Equal(t, 0, info.GetInt(queueapi.StatsMessageCount, -1))
}

func TestSQSBodyEncoding(t *testing.T) {
	raw := []byte{0x81, 0xa1, 0x61, 0}
	require.Equal(t, "wippy:msgpack:v1:gaFhAA==", encodeBody(true, raw))
	got, err := decodeBody(payload.MsgPack, encodeBody(true, raw))
	require.NoError(t, err)
	require.Equal(t, raw, got)
	for _, v := range []string{"wippy:msgpack:v1:", "wippy:msgpack:v1:!!", "wippy:msgpack:v1:\n", "wippy:msgpack:v2:Kg=="} {
		_, err = decodeBody(payload.MsgPack, v)
		require.Error(t, err)
	}
	for _, test := range []struct{ codec, body string }{
		{payload.JSON, `{"name":"Olá"}`},
		{payload.String, "wippy:msgpack:v1:AA=="},
	} {
		require.Equal(t, test.body, encodeBody(false, []byte(test.body)))
		got, err = decodeBody(test.codec, test.body)
		require.NoError(t, err)
		require.Equal(t, []byte(test.body), got)
	}
	legacy, err := decodeBody(payload.MsgPack, "*")
	require.NoError(t, err)
	require.Equal(t, []byte{42}, legacy)
}

func envelopeConfig(enabled any) *queueapi.Config {
	return &queueapi.Config{Codec: payload.MsgPack, DriverOptions: attrs.Bag{"sqs": attrs.Bag{"msgpack_envelope": enabled}}}
}

func TestMessagePackPublisherRollout(t *testing.T) {
	d := setupDriver(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	q := registry.NewID("test", fmt.Sprintf("mp-change-%d", time.Now().UnixNano()))
	legacy := &queueapi.Config{Codec: payload.MsgPack}
	require.NoError(t, d.DeclareQueue(ctx, q, legacy))
	url := aws.String(d.queues[q].url)
	checkWire := func(want string) {
		t.Helper()
		msg := queueapi.NewMessage(payload.NewPayload([]byte{42}, payload.MsgPack))
		require.NoError(t, d.Publish(ctx, q, msg))
		result, err := d.client.ReceiveMessage(ctx, &awssqs.ReceiveMessageInput{QueueUrl: url, WaitTimeSeconds: 2})
		require.NoError(t, err)
		require.Len(t, result.Messages, 1)
		require.Equal(t, want, aws.ToString(result.Messages[0].Body))
		_, err = d.client.DeleteMessage(ctx, &awssqs.DeleteMessageInput{QueueUrl: url, ReceiptHandle: result.Messages[0].ReceiptHandle})
		require.NoError(t, err)
	}
	checkWire("*")
	require.ErrorContains(t, d.Publish(ctx, q, queueapi.NewMessage(payload.NewPayload([]byte{0x81, 0xa1, 0x61, 0}, payload.MsgPack))), "msgpack_envelope")
	require.NoError(t, d.DeclareQueue(ctx, q, envelopeConfig(true)))
	checkWire("wippy:msgpack:v1:Kg==")
	require.ErrorContains(t, d.DeclareQueue(ctx, q, envelopeConfig("true")), "msgpack_envelope")
	checkWire("wippy:msgpack:v1:Kg==")
	require.NoError(t, d.DeclareQueue(ctx, q, envelopeConfig(false)))
	checkWire("*")
}
