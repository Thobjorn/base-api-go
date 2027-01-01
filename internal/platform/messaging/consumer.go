package messaging

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
)

const (
	// prefetch is how many messages the broker sends ahead of their
	// acknowledgement. Messages are still handled one at a time.
	prefetch = 10
	// handleTimeout bounds one attempt at handling a message.
	handleTimeout = 30 * time.Second
	// minBackoff and maxBackoff bound the wait between two attempts, at
	// connecting or at handling a message.
	minBackoff = 500 * time.Millisecond
	maxBackoff = 30 * time.Second
)

// Handler handles one message. The message is acknowledged once it returns
// nil. It may receive the same message twice: it must be idempotent.
//
// An error wrapping ErrRejected sends the message to the dead-letter queue.
// Any other error is considered temporary: the message is retried.
type Handler func(ctx context.Context, m Message) error

// Consumer reads the messages of one queue, one at a time.
type Consumer struct {
	url      string
	topology Topology
	queue    string
	logger   *slog.Logger
}

// NewConsumer builds a consumer of queue, which topology must declare. It
// does not connect yet.
func NewConsumer(url string, topology Topology, queue string, logger *slog.Logger) *Consumer {
	return &Consumer{
		url:      url,
		topology: topology,
		queue:    queue,
		logger:   logger.With(slog.String("queue", queue)),
	}
}

// Run hands the messages to handle until ctx is canceled, reconnecting after
// a lost connection. A message being handled when ctx is canceled is not
// acknowledged: the broker delivers it again to the next consumer.
func (c *Consumer) Run(ctx context.Context, handle Handler) {
	wait := minBackoff
	for ctx.Err() == nil {
		connected, err := c.consume(ctx, handle)
		if ctx.Err() != nil {
			return
		}
		if connected {
			wait = minBackoff
		}
		c.logger.WarnContext(ctx, "message consumer disconnected",
			slog.Any("error", err), slog.Duration("retry_in", wait))
		sleep(ctx, wait)
		wait = min(2*wait, maxBackoff)
	}
}

// consume connects and handles messages until the connection is lost or ctx
// is canceled. connected reports whether the queue could be read.
func (c *Consumer) consume(ctx context.Context, handle Handler) (connected bool, err error) {
	conn, ch, err := open(ctx, c.url, c.topology)
	if err != nil {
		return false, err
	}
	defer func() { _ = conn.Close() }()

	if err := ch.Qos(prefetch, 0, false); err != nil {
		return false, fmt.Errorf("messaging: set prefetch: %w", err)
	}
	// Buffered: the client blocks its shutdown while the notification is not
	// taken.
	closed := ch.NotifyClose(make(chan *amqp.Error, 1))
	deliveries, err := ch.ConsumeWithContext(ctx, c.queue, "", false, false, false, false, nil)
	if err != nil {
		return false, fmt.Errorf("messaging: consume %s: %w", c.queue, err)
	}
	c.logger.InfoContext(ctx, "message consumer connected")

	// The attempts stop with the channel: a message can no longer be
	// acknowledged then, and the broker delivers it again.
	chCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	go func() {
		select {
		case e := <-closed:
			cancel(closeReason(e))
		case <-chCtx.Done():
		}
	}()

	for {
		select {
		case <-chCtx.Done():
			return true, context.Cause(chCtx)
		case d, ok := <-deliveries:
			if !ok {
				return true, errors.New("messaging: deliveries stopped")
			}
			if err := c.settle(chCtx, d, handle); err != nil {
				return true, err
			}
		}
	}
}

// settle handles d until it is accepted or rejected, and tells the broker. A
// temporary failure is retried here instead of being sent back to the broker:
// the broker would deliver it again at once, and give up after a number of
// deliveries, sending every message of a long outage to the dead-letter queue.
func (c *Consumer) settle(ctx context.Context, d amqp.Delivery, handle Handler) error {
	m := messageOf(d)
	logger := c.logger.With(slog.String("message_id", m.ID), slog.String("topic", m.Topic))

	for wait := minBackoff; ; wait = min(2*wait, maxBackoff) {
		err := attempt(ctx, m, handle)
		switch {
		case err == nil:
			if err := d.Ack(false); err != nil {
				return fmt.Errorf("messaging: acknowledge: %w", err)
			}
			return nil
		case ctx.Err() != nil:
			return context.Cause(ctx)
		case errors.Is(err, ErrRejected):
			logger.ErrorContext(ctx, "message rejected, moved to the dead-letter queue", slog.Any("error", err))
			if err := d.Nack(false, false); err != nil {
				return fmt.Errorf("messaging: reject: %w", err)
			}
			return nil
		}
		logger.WarnContext(ctx, "message handling failed, will retry",
			slog.Any("error", err), slog.Duration("retry_in", wait))
		sleep(ctx, wait)
	}
}

func attempt(ctx context.Context, m Message, handle Handler) error {
	ctx, cancel := context.WithTimeout(ctx, handleTimeout)
	defer cancel()
	return handle(ctx, m)
}

func closeReason(e *amqp.Error) error {
	if e == nil {
		return errors.New("messaging: channel closed")
	}
	return fmt.Errorf("messaging: channel closed: %w", e)
}

// sleep waits for d, or until ctx is canceled.
func sleep(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}
