// SPDX-License-Identifier: MPL-2.0

package sqs

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/stretchr/testify/require"
	apierror "github.com/wippyai/runtime/api/error"
	"github.com/wippyai/runtime/api/payload"
	queueapi "github.com/wippyai/runtime/api/queue"
	"github.com/wippyai/runtime/api/registry"
	systempayload "github.com/wippyai/runtime/system/payload"
	sysjson "github.com/wippyai/runtime/system/payload/json"
)

func TestPublishDelaysOnWire(t *testing.T) {
	for _, test := range []struct {
		want    *int32
		last    any
		name    string
		count   int
		fifo    bool
		invalid bool
	}{
		{name: "omitted single", count: 1},
		{name: "zero single", count: 1, last: 0},
		{name: "positive single", count: 1, last: 1, want: aws.Int32(1)},
		{name: "zero batch", count: 2, last: 0},
		{name: "positive batch", count: 2, last: 900, want: aws.Int32(900)},
		{name: "positive after first batch", count: 11, last: 1, want: aws.Int32(1)},
		{name: "zero FIFO single", count: 1, last: 0, fifo: true},
		{name: "zero FIFO batch", count: 2, last: 0, fifo: true},
		{name: "fractional rejected before first batch", count: 11, last: 1.5, invalid: true},
		{name: "positive FIFO rejected before first batch", count: 11, last: 1, fifo: true, invalid: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			type wireMessage struct {
				DelaySeconds *int32
			}
			var received []wireMessage
			var requests atomic.Int32
			var mu sync.Mutex
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				var request struct {
					wireMessage
					Entries []wireMessage
				}
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
				mu.Lock()
				defer mu.Unlock()
				w.Header().Set("Content-Type", "application/x-amz-json-1.0")
				switch r.Header.Get("X-Amz-Target") {
				case "AmazonSQS.SendMessage":
					received = append(received, request.wireMessage)
					_, _ = w.Write([]byte(`{"MessageId":"id"}`))
				case "AmazonSQS.SendMessageBatch":
					received = append(received, request.Entries...)
					_, _ = w.Write([]byte(`{"Successful":[],"Failed":[]}`))
				default:
					http.Error(w, "unexpected SQS operation", http.StatusBadRequest)
				}
			}))
			t.Cleanup(server.Close)

			cfg := mustSQSCfg()
			cfg.DisableMessageChecksumValidation = true
			tc := systempayload.NewTranscoder()
			sysjson.Register(tc)
			id := registry.NewID("app", "orders")
			if test.fifo {
				id.Name += ".fifo"
			}
			driver := NewDriver(id, cfg, aws.Config{
				BaseEndpoint: aws.String(server.URL),
				Credentials:  credentials.NewStaticCredentialsProvider("test", "test", ""),
				HTTPClient:   server.Client(),
				Region:       "us-east-1",
			}, tc, nil)
			driver.queues[id] = &declaredQueue{name: id.Name, url: server.URL + "/orders"}
			messages := make([]*queueapi.Message, test.count)
			for i := range messages {
				messages[i] = queueapi.NewMessage(payload.New("order"))
				if test.fifo {
					messages[i].Headers.Set(publishMessageGroup, "orders")
				}
			}
			if test.last != nil {
				messages[len(messages)-1].Headers.Set(publishDelaySeconds, test.last)
			}
			err := driver.Publish(t.Context(), id, messages...)
			mu.Lock()
			defer mu.Unlock()
			if test.invalid {
				var invalid apierror.Error
				require.ErrorAs(t, err, &invalid)
				require.Equal(t, apierror.Invalid, invalid.Kind())
				require.Equal(t, apierror.False, invalid.Retryable())
				require.Zero(t, requests.Load())
				return
			}

			require.NoError(t, err)
			require.Len(t, received, test.count)
			require.EqualValues(t, (test.count+sqsBatchLimit-1)/sqsBatchLimit, requests.Load())
			for _, message := range received[:len(received)-1] {
				require.Nil(t, message.DelaySeconds)
			}
			require.Equal(t, test.want, received[len(received)-1].DelaySeconds)
		})
	}
}
