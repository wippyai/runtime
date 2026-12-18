// SPDX-License-Identifier: MPL-2.0

package sqs

import (
	"context"
	"flag"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	awssqs "github.com/aws/aws-sdk-go-v2/service/sqs"
	"github.com/stretchr/testify/require"
	"github.com/wippyai/runtime/api/registry"
	sqsapi "github.com/wippyai/runtime/api/service/aws/sqs"
	"github.com/wippyai/runtime/service/queue/drivertest"
	systempayload "github.com/wippyai/runtime/system/payload"
	sysjson "github.com/wippyai/runtime/system/payload/json"
	"github.com/wippyai/runtime/system/payload/msgpack"
	"go.uber.org/zap/zaptest"
)

var testEndpoint string

func TestMain(m *testing.M) {
	flag.Parse()
	if testing.Short() {
		fmt.Println("skipping SQS integration tests in short mode")
		os.Exit(m.Run())
	}
	if testEndpoint = os.Getenv("SQS_ENDPOINT"); testEndpoint != "" {
		os.Exit(m.Run())
	}
	if !drivertest.DockerAvailable() {
		fmt.Println("docker not available; running unit tests only")
		os.Exit(m.Run())
	}
	os.Exit(runWithElasticMQ(m))
}

func runWithElasticMQ(m *testing.M) int {
	ctx := context.Background()
	cmd := exec.CommandContext(ctx, "docker", "run", "-d", "-p", "127.0.0.1::9324", "softwaremill/elasticmq-native")
	cmd.Stderr = os.Stderr
	out, err := cmd.Output()
	if err != nil {
		fmt.Fprintf(os.Stderr, "failed to start ElasticMQ: %v\n", err)
		return 1
	}
	id := strings.TrimSpace(string(out))
	defer func() {
		if output, err := exec.CommandContext(ctx, "docker", "rm", "-f", id).CombinedOutput(); err != nil {
			fmt.Fprintf(os.Stderr, "failed to remove ElasticMQ container %s: %v: %s\n", id, err, output)
		}
	}()
	addr, err := exec.CommandContext(ctx, "docker", "port", id, "9324/tcp").Output()
	if err != nil {
		fmt.Fprintf(os.Stderr, "failed to find ElasticMQ port: %v\n", err)
		return 1
	}
	testEndpoint = "http://" + strings.TrimSpace(string(addr))
	readyCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := waitForElasticMQ(readyCtx, testEndpoint); err != nil {
		fmt.Fprintf(os.Stderr, "ElasticMQ did not become ready: %v\n", err)
		return 1
	}
	return m.Run()
}

func waitForElasticMQ(ctx context.Context, endpoint string) error {
	client := awssqs.New(awssqs.Options{
		Region: "elasticmq", BaseEndpoint: aws.String(endpoint),
		Credentials: credentials.NewStaticCredentialsProvider("x", "x", "x"), RetryMaxAttempts: 1,
	})
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		attempt, cancel := context.WithTimeout(ctx, time.Second)
		_, err := client.ListQueues(attempt, &awssqs.ListQueuesInput{MaxResults: aws.Int32(1)})
		cancel()
		if err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("list queues: %w (last response: %w)", ctx.Err(), err)
		case <-ticker.C:
		}
	}
}

// A listening port can return an error while the broker is initializing.
func TestWaitForElasticMQRequiresSuccessfulListQueues(t *testing.T) {
	var attempts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Amz-Target") != "AmazonSQS.ListQueues" {
			http.Error(w, "unexpected request", http.StatusBadRequest)
			return
		}
		if attempts.Add(1) == 1 {
			http.Error(w, "starting", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/x-amz-json-1.0")
		_, _ = w.Write([]byte(`{"QueueUrls":[]}`))
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	require.NoError(t, waitForElasticMQ(ctx, server.URL))
	require.EqualValues(t, 2, attempts.Load())
}

func setupDriver(t *testing.T) *Driver {
	t.Helper()
	if testEndpoint == "" {
		t.Skip("SQS endpoint not available (docker or SQS_ENDPOINT required)")
	}
	logger := zaptest.NewLogger(t)
	ctx := context.Background()

	awsCfg, err := awsconfig.LoadDefaultConfig(ctx,
		awsconfig.WithRegion("elasticmq"),
		awsconfig.WithCredentialsProvider(credentials.NewStaticCredentialsProvider("x", "x", "x")),
	)
	require.NoError(t, err)
	awsCfg.BaseEndpoint = aws.String(testEndpoint)

	sqsCfg := &sqsapi.Config{}
	sqsCfg.InitDefaults()

	tc := systempayload.NewTranscoder()
	sysjson.Register(tc)
	msgpack.Register(tc)
	driver := NewDriver(registry.ParseID("test:sqs"), sqsCfg, awsCfg, tc, logger)

	statusCh, err := driver.Start(ctx)
	require.NoError(t, err)
	require.NotNil(t, statusCh)

	t.Cleanup(func() {
		_ = driver.Stop(ctx)
	})

	return driver
}

// TestSQSDriver_Conformance runs the shared driver conformance suite.
func TestSQSDriver_Conformance(t *testing.T) {
	driver := setupDriver(t)
	drivertest.New(t, driver,
		drivertest.WithTimeout(30*time.Second),
		drivertest.WithPreservesMessageID(false),
		drivertest.WithGetQueueInfoAccurate(false),
		drivertest.WithSupportsReattach(false),
	).Run()
}
