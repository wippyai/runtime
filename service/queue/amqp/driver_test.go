// SPDX-License-Identifier: MPL-2.0

package amqp

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	amqp091 "github.com/rabbitmq/amqp091-go"
	"github.com/stretchr/testify/require"
	"github.com/wippyai/runtime/api/registry"
	amqpapi "github.com/wippyai/runtime/api/service/queue/amqp"
	"github.com/wippyai/runtime/service/queue/drivertest"
	systempayload "github.com/wippyai/runtime/system/payload"
	sysjson "github.com/wippyai/runtime/system/payload/json"
	"go.uber.org/zap/zaptest"
)

var (
	testContainer string
	testAMQPURL   string
)

func TestMain(m *testing.M) {
	flag.Parse()
	if testing.Short() {
		fmt.Println("skipping AMQP integration tests in short mode")
		os.Exit(m.Run())
	}

	if os.Getenv("AMQP_URL") != "" {
		testAMQPURL = os.Getenv("AMQP_URL")
		os.Exit(m.Run())
	}

	if !drivertest.DockerAvailable() {
		fmt.Println("docker not available; running unit tests only")
		os.Exit(m.Run())
	}

	os.Exit(runWithRabbitMQ(m))
}

func runWithRabbitMQ(m *testing.M) int {
	ctx := context.Background()
	// Concurrent test runs must not share queues or close each other's connections.
	cmd := exec.CommandContext(ctx, "docker", "run", "-d", "-p", "127.0.0.1::5672", "rabbitmq:3-management")
	cmd.Stderr = os.Stderr
	id, err := cmd.Output()
	if err != nil {
		fmt.Fprintf(os.Stderr, "failed to start rabbitmq: %v\n", err)
		return 1
	}
	testContainer = strings.TrimSpace(string(id))
	defer func() {
		if out, err := exec.CommandContext(ctx, "docker", "rm", "-f", testContainer).CombinedOutput(); err != nil {
			fmt.Fprintf(os.Stderr, "failed to remove rabbitmq: %v %s\n", err, out)
		}
	}()
	addr, err := exec.CommandContext(ctx, "docker", "port", testContainer, "5672/tcp").Output()
	if err != nil {
		fmt.Fprintf(os.Stderr, "failed to resolve rabbitmq port: %v\n", err)
		return 1
	}
	testAMQPURL = fmt.Sprintf("amqp://guest:guest@%s/", strings.TrimSpace(string(addr)))
	if !waitForAMQP(testAMQPURL, 60*time.Second) {
		fmt.Println("rabbitmq did not become ready in time")
		return 1
	}
	return m.Run()
}

func waitForAMQP(url string, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		conn, err := amqp091.Dial(url)
		if err == nil {
			conn.Close()
			return true
		}
		time.Sleep(time.Second)
	}
	return false
}

func setupDriver(t *testing.T) *Driver {
	t.Helper()
	if testAMQPURL == "" {
		t.Skip("AMQP URL not available (docker or AMQP_URL required)")
	}
	logger := zaptest.NewLogger(t)
	cfg := &amqpapi.Config{URL: testAMQPURL}
	tc := systempayload.NewTranscoder()
	sysjson.Register(tc)
	driver := NewDriver(registry.ParseID("test:amqp"), cfg, tc, logger)

	ctx := context.Background()
	statusCh, err := driver.Start(ctx)
	require.NoError(t, err)
	require.NotNil(t, statusCh)

	t.Cleanup(func() {
		_ = driver.Stop(ctx)
	})

	return driver
}

// TestAMQPDriver_Conformance runs the shared driver conformance suite.
func TestAMQPDriver_Conformance(t *testing.T) {
	driver := setupDriver(t)
	drivertest.New(t, driver,
		drivertest.WithTimeout(5*time.Second),
		drivertest.WithDeclareLeakProbe("amqp", map[string]any{
			"durable":      true,
			"auto_delete":  false,
			"max_length":   100,
			"message_ttl":  "15s",
			"queue_expiry": "10m",
		}),
	).Run()
}
