// SPDX-License-Identifier: MPL-2.0

package sqs

import (
	"context"
	"strconv"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sqs"
	"github.com/aws/smithy-go/middleware"
	"github.com/stretchr/testify/require"
	apierror "github.com/wippyai/runtime/api/error"
	"github.com/wippyai/runtime/api/payload"
	queueapi "github.com/wippyai/runtime/api/queue"
	"github.com/wippyai/runtime/api/registry"
	systempayload "github.com/wippyai/runtime/system/payload"
	"github.com/wippyai/runtime/system/payload/msgpack"
)

func TestPublishRespectsSQSByteLimit(t *testing.T) {
	ctx := t.Context()
	q := registry.NewID("test", "size")
	tc := systempayload.NewTranscoder()
	msgpack.Register(tc)
	d := &Driver{tc: tc, queues: map[registry.ID]*declaredQueue{
		q: {url: "https://sqs.us-east-1.amazonaws.com/1234/size", cfg: &queueapi.Config{Codec: payload.MsgPack}},
	}}

	// Capture SDK sends before transport. ElasticMQ 1.6 enforces a smaller batch limit.
	var batchLengths []int
	var singleDelay int32
	d.client = sqs.NewFromConfig(aws.Config{Region: "us-east-1"}, func(o *sqs.Options) {
		o.APIOptions = append(o.APIOptions, func(stack *middleware.Stack) error {
			return stack.Initialize.Add(middleware.InitializeMiddlewareFunc("countPublish", func(ctx context.Context, in middleware.InitializeInput, next middleware.InitializeHandler) (middleware.InitializeOutput, middleware.Metadata, error) {
				switch input := in.Parameters.(type) {
				case *sqs.SendMessageBatchInput:
					batchLengths = append(batchLengths, len(input.Entries))
					return middleware.InitializeOutput{Result: &sqs.SendMessageBatchOutput{}}, middleware.Metadata{}, nil
				case *sqs.SendMessageInput:
					singleDelay = input.DelaySeconds
					batchLengths = append(batchLengths, 1)
					return middleware.InitializeOutput{Result: &sqs.SendMessageOutput{}}, middleware.Metadata{}, nil
				}
				return next.HandleInitialize(ctx, in)
			}), middleware.Before)
		})
	})
	// Nine messages fit. The tenth takes the framed batch over one MiB.
	var msgs []*queueapi.Message
	for range 10 {
		msgs = append(msgs, queueapi.NewMessage(payload.NewPayload(strings.Repeat("x", 80<<10), payload.Golang)))
	}
	// Framing splits the final message into a single send. Validate its
	// delay before sending any batch and preserve it on the single send.
	last := msgs[len(msgs)-1]
	last.Headers.Set(publishDelaySeconds, 1.5)
	require.ErrorContains(t, d.Publish(ctx, q, msgs...), publishDelaySeconds)
	require.Empty(t, batchLengths)
	last.Headers.Set(publishDelaySeconds, 900)
	require.NoError(t, d.Publish(ctx, q, msgs...))
	require.Equal(t, int32(900), singleDelay)
	require.Equal(t, []int{9, 1}, batchLengths)

	batchLengths = nil
	// Attribute names, data types and binary values count toward the individual limit.
	tooLarge := queueapi.NewMessage(payload.NewPayload([]byte{42}, payload.MsgPack))
	delete(tooLarge.Headers, queueapi.HeaderTimestamp)
	binaryAttr := make([]byte, (1<<20)-len("wippy:msgpack:v1:Kg==")-len("binBinary")+1)
	tooLarge.Headers.Set("bin", binaryAttr)
	err := d.Publish(ctx, q, append(msgs, tooLarge)...)
	var invalid apierror.Error
	require.ErrorAs(t, err, &invalid)
	require.Equal(t, apierror.Invalid, invalid.Kind())
	require.Equal(t, apierror.False, invalid.Retryable())
	require.Empty(t, batchLengths)

	// The raw payload itself fits, but framing would put it over the limit.
	framedTooLarge := queueapi.NewMessage(payload.NewPayload(strings.Repeat("x", 768<<10), payload.Golang))
	err = d.Publish(ctx, q, append(msgs, framedTooLarge)...)
	require.ErrorAs(t, err, &invalid)
	require.Equal(t, apierror.Invalid, invalid.Kind())
	require.Empty(t, batchLengths)

	tooLarge.Headers.Set("bin", binaryAttr[:len(binaryAttr)-1])
	require.NoError(t, d.Publish(ctx, q, tooLarge))
	require.Equal(t, []int{1}, batchLengths)

	// The user attributes alone put these two valid messages over the batch limit.
	batchLengths = nil
	m := queueapi.NewMessage(payload.NewPayload([]byte{42}, payload.MsgPack))
	m.Headers.Set("text", strings.Repeat("é", 256<<10))
	require.NoError(t, d.Publish(ctx, q, m, m))
	require.Equal(t, []int{1, 1}, batchLengths)

	// The control field is sent separately. Ten user attributes still fit.
	batchLengths = nil
	last = queueapi.NewMessage(payload.NewPayload([]byte{42}, payload.MsgPack))
	delete(last.Headers, queueapi.HeaderTimestamp)
	last.Headers.Set(publishDelaySeconds, 10)
	for i := range 10 {
		last.Headers.Set("field"+strconv.Itoa(i), "value")
	}
	require.NoError(t, d.Publish(ctx, q, last))
	require.Equal(t, []int{1}, batchLengths)

	// Reject a bad final message before any earlier batch is delivered.
	batchLengths = nil
	last.Headers.Set("overflow", "value")
	err = d.Publish(ctx, q, append(msgs, last)...)
	require.ErrorAs(t, err, &invalid)
	require.Equal(t, apierror.Invalid, invalid.Kind())
	require.Equal(t, apierror.False, invalid.Retryable())
	require.Empty(t, batchLengths)
}
