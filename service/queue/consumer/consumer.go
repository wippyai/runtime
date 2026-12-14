// SPDX-License-Identifier: MPL-2.0

package consumer

import (
	"context"
	"errors"
	"sync"
	"time"

	ctxapi "github.com/wippyai/runtime/api/context"
	"github.com/wippyai/runtime/api/function"
	"github.com/wippyai/runtime/api/metrics"
	"github.com/wippyai/runtime/api/payload"
	queueapi "github.com/wippyai/runtime/api/queue"
	"github.com/wippyai/runtime/api/registry"
	"github.com/wippyai/runtime/api/runtime"
	consumerapi "github.com/wippyai/runtime/api/service/queue/consumer"
	"go.uber.org/zap"
)

// Consumer is a queue consumer service that processes messages by invoking functions
type Consumer struct {
	run     *consumerRun
	driver  queueapi.Driver
	funcReg function.Registry
	config  *consumerapi.Config
	logger  *zap.Logger
	tel     *telemetry
	id      registry.ID
	funcID  registry.ID
	queueID registry.ID
	mu      sync.Mutex
}

// Status closes on shutdown timeout too. Only done proves all workers exited.
type consumerRun struct {
	cancel     context.CancelFunc
	status     chan any
	done       chan struct{}
	statusOnce sync.Once
}

func (r *consumerRun) closeStatus() { r.statusOnce.Do(func() { close(r.status) }) }

// Publish completion atomically with respect to Start and Stop.
func (c *Consumer) finish(run *consumerRun) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.run = nil
	run.closeStatus()
	close(run.done)
}

// NewConsumer creates a new consumer instance
func NewConsumer(
	id registry.ID,
	config *consumerapi.Config,
	driver queueapi.Driver,
	funcReg function.Registry,
	logger *zap.Logger,
	coll metrics.Collector,
) *Consumer {
	if logger == nil {
		logger = zap.NewNop()
	}
	return &Consumer{
		id:      id,
		queueID: config.Queue,
		funcID:  config.Func,
		config:  config,
		driver:  driver,
		funcReg: funcReg,
		logger:  logger,
		tel:     newTelemetry(coll),
	}
}

// Start starts the consumer and begins processing messages
func (c *Consumer) Start(ctx context.Context) (<-chan any, error) {
	c.mu.Lock()
	if c.run != nil {
		c.mu.Unlock()
		return nil, errors.New("queue consumer already running or stopping")
	}
	runCtx, cancel := context.WithCancel(ctx)
	run := &consumerRun{cancel: cancel, status: make(chan any, 1), done: make(chan struct{})}
	c.run = run
	c.mu.Unlock()

	deliveries := make(chan *queueapi.Delivery, c.config.Prefetch)
	if fc := ctxapi.FrameFromContext(runCtx); fc != nil {
		fc.Seal()
	}
	opts := c.config.ConsumerOptions
	detach, err := c.driver.Attach(runCtx, c.queueID, &opts, deliveries)
	if err != nil {
		cancel()
		c.finish(run)
		return run.status, err
	}
	// A handler may ignore cancellation. Release the attachment independently
	// and wait for the detach callback to return before allowing another run.
	detached := make(chan struct{})
	context.AfterFunc(runCtx, func() {
		if detach != nil {
			detach()
		}
		close(detached)
	})
	var workers sync.WaitGroup
	for i := 0; i < c.config.Concurrency; i++ {
		workers.Go(func() { c.worker(runCtx, i, deliveries) })
	}
	go func() {
		workers.Wait()
		cancel()
		<-detached
		c.logger.Info("consumer stopped", zap.String("id", c.id.String()))
		c.finish(run)
	}()

	c.logger.Info("consumer started",
		zap.String("id", c.id.String()),
		zap.String("queue", c.queueID.String()),
		zap.String("func", c.funcID.String()),
		zap.Int("concurrency", c.config.Concurrency))

	return run.status, nil
}

// Stop cancels intake and workers together. Concurrent callers share worker
// completion but each bounds its own wait, including after an earlier timeout.
func (c *Consumer) Stop(ctx context.Context) error {
	c.mu.Lock()
	run := c.run
	c.mu.Unlock()
	if run == nil {
		return nil
	}
	run.cancel()
	select {
	case <-run.done:
		return nil
	default:
	}
	select {
	case <-run.done:
		return nil
	case <-ctx.Done():
		run.closeStatus()
		c.logger.Warn("consumer stop timed out", zap.String("id", c.id.String()))
		return ctx.Err()
	}
}

// worker processes messages from the delivery channel
func (c *Consumer) worker(ctx context.Context, workerID int, deliveries <-chan *queueapi.Delivery) {
	c.logger.Debug("worker started",
		zap.String("consumer", c.id.String()),
		zap.Int("worker_id", workerID))

	for {
		select {
		case <-ctx.Done():
			c.logger.Debug("worker stopped (context canceled)",
				zap.String("consumer", c.id.String()),
				zap.Int("worker_id", workerID))
			return

		case delivery, ok := <-deliveries:
			if !ok {
				c.logger.Debug("worker stopped (channel closed)",
					zap.String("consumer", c.id.String()),
					zap.Int("worker_id", workerID))
				return
			}

			c.processDelivery(ctx, delivery, workerID)
		}
	}
}

// processDelivery processes a single message delivery
func (c *Consumer) processDelivery(ctx context.Context, delivery *queueapi.Delivery, workerID int) {
	msg := delivery.Message
	defer func() {
		// Signal wrappers that outlived the handler (e.g. Lua userdata
		// retained in a closure or coroutine) to stop dereferencing the
		// pooled *Message before it goes back to sync.Pool.
		delivery.Invalidate()
		queueapi.ReleaseMessage(msg)
	}()

	queueID := c.queueID.String()
	c.tel.inFlightInc(queueID)
	defer c.tel.inFlightDec(queueID)
	start := time.Now()

	c.logger.Debug("processing message",
		zap.String("consumer", c.id.String()),
		zap.String("queue", queueID),
		zap.String("func", c.funcID.String()),
		zap.Int("worker_id", workerID),
		zap.String("message_id", msg.ID))

	// Create task for function invocation with delivery context
	task := runtime.Task{
		ID:       c.funcID,
		Payloads: payload.Payloads{msg.Body},
		Context: []ctxapi.Pair{
			queueapi.DeliveryPair(delivery),
		},
	}

	// Distinguish broker settlement before dispatch from a manual handler decision.
	settledOnArrival := delivery.Settled()

	// Call function
	result, err := c.funcReg.Call(ctx, task)
	if err == nil && result != nil && result.Error != nil {
		err = result.Error
	}

	outcome := "ack"

	// Ack or Nack based on result. MarkSettled gates the broker call: if
	// the handler already called msg:ack()/msg:nack() via the Lua
	// wrapper, the settle slot is claimed and the consumer must skip its
	// own settle to avoid double-ack (AMQP PRECONDITION_FAILED) or
	// double-nack/visibility-timeout races.
	if err != nil {
		outcome = "nack"
		c.logger.Error("message processing failed",
			zap.String("consumer", c.id.String()),
			zap.String("queue", queueID),
			zap.String("func", c.funcID.String()),
			zap.Int("worker_id", workerID),
			zap.String("message_id", msg.ID),
			zap.Error(err))

		if delivery.MarkSettled() {
			if nackErr := delivery.Nack(ctx); nackErr != nil {
				outcome = "nack_error"
				c.logger.Error("failed to nack message",
					zap.String("consumer", c.id.String()),
					zap.String("message_id", msg.ID),
					zap.Error(nackErr))
			}
		} else if settledOnArrival {
			outcome = "auto_ack_handler_error"
		} else {
			outcome = "manual"
		}
	} else {
		c.logger.Debug("message processed successfully",
			zap.String("consumer", c.id.String()),
			zap.Int("worker_id", workerID),
			zap.String("message_id", msg.ID))

		if delivery.MarkSettled() {
			if ackErr := delivery.Ack(ctx); ackErr != nil {
				outcome = "ack_error"
				c.logger.Error("failed to ack message",
					zap.String("consumer", c.id.String()),
					zap.String("message_id", msg.ID),
					zap.Error(ackErr))
			}
		} else if settledOnArrival {
			outcome = "auto_ack"
		} else {
			outcome = "manual"
		}
	}

	c.tel.recordProcessed(queueID, outcome, time.Since(start))
}
