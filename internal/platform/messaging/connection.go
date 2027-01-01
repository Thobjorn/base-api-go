package messaging

import (
	"context"
	"fmt"
	"net"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
)

// dialTimeout bounds a connection attempt: an unreachable broker must not
// hold the relay until its run times out.
const dialTimeout = 5 * time.Second

// deadDeliveryLimit is out of reach: replays are at least minutes apart.
const deadDeliveryLimit = 1_000_000

// open connects to the broker, opens a channel and declares the topology.
// The connection attempt honors ctx and dialTimeout.
func open(ctx context.Context, url string, t Topology) (*amqp.Connection, *amqp.Channel, error) {
	conn, err := amqp.DialConfig(url, amqp.Config{
		Dial: func(network, addr string) (net.Conn, error) {
			d := net.Dialer{Timeout: dialTimeout}
			return d.DialContext(ctx, network, addr)
		},
	})
	if err != nil {
		return nil, nil, fmt.Errorf("messaging: connect: %w", err)
	}
	ch, err := conn.Channel()
	if err != nil {
		_ = conn.Close()
		return nil, nil, fmt.Errorf("messaging: open channel: %w", err)
	}
	if err := declare(ch, t); err != nil {
		_ = conn.Close()
		return nil, nil, err
	}
	return conn, ch, nil
}

// declare creates the exchange and the queues if they do not exist. Every
// instance and every service declares the same topology: declaring is
// idempotent.
func declare(ch *amqp.Channel, t Topology) error {
	if err := ch.ExchangeDeclare(t.Exchange, amqp.ExchangeTopic, true, false, false, false, nil); err != nil {
		return fmt.Errorf("messaging: declare exchange %s: %w", t.Exchange, err)
	}
	for _, q := range t.Queues {
		if err := declareQueue(ch, t.Exchange, q); err != nil {
			return err
		}
	}
	return nil
}

// declareQueue creates q, its dead-letter queue and its bindings. Both are
// quorum queues, replicated and durable: the queue type RabbitMQ recommends
// for data that must not be lost.
func declareQueue(ch *amqp.Channel, exchange string, q Queue) error {
	dead := DeadQueue(q.Name)
	if _, err := ch.QueueDeclare(dead, true, false, false, false, amqp.Table{
		amqp.QueueTypeArg: amqp.QueueTypeQuorum,
		// Nothing catches what this queue drops: never reach the limit
		// (20 by default) after which a returned message is deleted.
		"x-delivery-limit": deadDeliveryLimit,
	}); err != nil {
		return fmt.Errorf("messaging: declare queue %s: %w", dead, err)
	}
	if _, err := ch.QueueDeclare(q.Name, true, false, false, false, amqp.Table{
		amqp.QueueTypeArg: amqp.QueueTypeQuorum,
		// The default exchange routes by queue name.
		"x-dead-letter-exchange":    "",
		"x-dead-letter-routing-key": dead,
		// A rejected message leaves the queue only once the dead-letter
		// queue has it. RabbitMQ requires reject-publish for that.
		"x-dead-letter-strategy": "at-least-once",
		"x-overflow":             "reject-publish",
	}); err != nil {
		return fmt.Errorf("messaging: declare queue %s: %w", q.Name, err)
	}
	for _, topic := range q.Bindings {
		if err := ch.QueueBind(q.Name, topic, exchange, false, nil); err != nil {
			return fmt.Errorf("messaging: bind %s to %s: %w", q.Name, topic, err)
		}
	}
	return nil
}
