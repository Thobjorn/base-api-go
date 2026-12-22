package messaging

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"sync"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
)

// dialTimeout bounds a connection attempt: an unreachable broker must not
// hold the relay until its run times out.
const dialTimeout = 5 * time.Second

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
	confirm, err := p.ch.PublishWithDeferredConfirmWithContext(ctx, p.topology.Exchange, m.Topic,
		true,  // mandatory: an unroutable message comes back instead of being dropped
		false, // immediate (unsupported by RabbitMQ)
		amqp.Publishing{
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

	conn, err := amqp.DialConfig(p.url, amqp.Config{
		Dial: func(network, addr string) (net.Conn, error) {
			d := net.Dialer{Timeout: dialTimeout}
			return d.DialContext(ctx, network, addr)
		},
	})
	if err != nil {
		return fmt.Errorf("messaging: connect: %w", err)
	}
	ch, err := conn.Channel()
	if err != nil {
		_ = conn.Close()
		return fmt.Errorf("messaging: open channel: %w", err)
	}
	if err := ch.Confirm(false); err != nil {
		_ = conn.Close()
		return fmt.Errorf("messaging: enable confirmations: %w", err)
	}
	if err := declare(ch, p.topology); err != nil {
		_ = conn.Close()
		return err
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

// declare creates the exchange and the queues if they do not exist. Every
// instance declares the same topology: declaring is idempotent.
func declare(ch *amqp.Channel, t Topology) error {
	if err := ch.ExchangeDeclare(t.Exchange, amqp.ExchangeTopic, true, false, false, false, nil); err != nil {
		return fmt.Errorf("messaging: declare exchange %s: %w", t.Exchange, err)
	}
	for _, q := range t.Queues {
		// Quorum queues are replicated and durable: the queue type RabbitMQ
		// recommends for data that must not be lost.
		args := amqp.Table{amqp.QueueTypeArg: amqp.QueueTypeQuorum}
		if _, err := ch.QueueDeclare(q.Name, true, false, false, false, args); err != nil {
			return fmt.Errorf("messaging: declare queue %s: %w", q.Name, err)
		}
		for _, topic := range q.Bindings {
			if err := ch.QueueBind(q.Name, topic, t.Exchange, false, nil); err != nil {
				return fmt.Errorf("messaging: bind %s to %s: %w", q.Name, topic, err)
			}
		}
	}
	return nil
}
