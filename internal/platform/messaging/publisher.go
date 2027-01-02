package messaging

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"

	amqp "github.com/rabbitmq/amqp091-go"
)

// Publisher publishes messages and waits for the broker confirmation. It
// connects on first use and reconnects after a lost connection, declaring
// the topology each time: the API starts even when the broker is down, and
// the outbox keeps the messages meanwhile.
//
// Publishing is serialized: one message in flight at a time.
type Publisher struct {
	url      string
	topology Topology
	logger   *slog.Logger

	mu      sync.Mutex
	conn    *amqp.Connection
	ch      *amqp.Channel
	returns chan amqp.Return
}

// NewPublisher builds a publisher. It does not connect yet.
func NewPublisher(url string, topology Topology, logger *slog.Logger) *Publisher {
	return &Publisher{url: url, topology: topology, logger: logger}
}

// Publish sends m to the exchange and returns once the broker has stored it.
// A message no queue is bound to returns ErrUnroutable.
func (p *Publisher) Publish(ctx context.Context, m Message) error {
	p.mu.Lock()
	defer p.mu.Unlock()

	if err := p.connect(ctx); err != nil {
		return err
	}
	return p.send(ctx, p.topology.Exchange, m.Topic, m, nil)
}

// send publishes m on the open channel and waits for its confirmation.
func (p *Publisher) send(ctx context.Context, exchange, key string, m Message, headers amqp.Table) error {
	confirm, err := p.ch.PublishWithDeferredConfirmWithContext(ctx, exchange, key,
		true,  // mandatory: an unroutable message comes back instead of being dropped
		false, // immediate (unsupported by RabbitMQ)
		amqp.Publishing{
			Headers:      headers,
			MessageId:    m.ID,
			Timestamp:    m.OccurredAt,
			ContentType:  "application/json",
			DeliveryMode: amqp.Persistent,
			Body:         m.Body,
		})
	// A lost connection or channel is reopened by connect on the next call.
	if err != nil {
		return fmt.Errorf("messaging: publish %s: %w", m.Topic, err)
	}
	acked, err := confirm.WaitContext(ctx)
	if err != nil {
		// Unconfirmed: the relay publishes the message again later. A late
		// return of this message is skipped as stale by the next calls.
		return fmt.Errorf("messaging: confirm %s: %w", m.Topic, err)
	}
	if !acked {
		return fmt.Errorf("%w: %s", ErrNacked, m.Topic)
	}
	// The broker sends the return of an unroutable message before its
	// confirmation, and the client hands it over before the confirmation:
	// it is already here.
	for {
		select {
		case r := <-p.returns:
			if r.MessageId == m.ID {
				return fmt.Errorf("%w: %s", ErrUnroutable, m.Topic)
			}
			continue // stale return of an earlier message
		default:
			return nil
		}
	}
}

// Close closes the connection. The publisher must not be used afterwards.
func (p *Publisher) Close() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.conn == nil {
		return nil
	}
	err := p.conn.Close()
	p.conn, p.ch = nil, nil
	if errors.Is(err, amqp.ErrClosed) {
		return nil
	}
	return err
}

// connect opens the connection and the channel if needed, and declares the
// topology. The connection attempt honors ctx and dialTimeout.
func (p *Publisher) connect(ctx context.Context) error {
	if p.conn != nil && !p.conn.IsClosed() && p.ch != nil && !p.ch.IsClosed() {
		return nil
	}
	p.reset()

	conn, ch, err := open(ctx, p.url, p.topology)
	if err != nil {
		return err
	}
	if err := ch.Confirm(false); err != nil {
		_ = conn.Close()
		return fmt.Errorf("messaging: enable confirmations: %w", err)
	}
	// Buffered: the client blocks its reader while a return is not taken.
	returns := ch.NotifyReturn(make(chan amqp.Return, 16))

	p.conn, p.ch, p.returns = conn, ch, returns
	p.logger.Info("connected to the message broker", slog.String("exchange", p.topology.Exchange))
	return nil
}

func (p *Publisher) reset() {
	if p.conn != nil {
		_ = p.conn.Close()
	}
	p.conn, p.ch, p.returns = nil, nil, nil
}
