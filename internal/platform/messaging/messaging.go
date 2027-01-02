// Package messaging connects the API to the message broker (RabbitMQ).
//
// Messages are published to a single topic exchange, their topic being the
// routing key (e.g. audit.event). Each consuming service owns a durable
// queue bound to the topics it handles. Delivery is at least once:
// consumers must be idempotent.
package messaging

import (
	"errors"
	"time"
)

// Message is what is published to the broker.
type Message struct {
	// ID identifies the message (the outbox identifier), for idempotent
	// consumers.
	ID string
	// Topic is the routing key, e.g. audit.event.
	Topic string
	// Body is the JSON payload.
	Body       []byte
	OccurredAt time.Time
}

// Topology is the exchange and the queues the broker must have.
type Topology struct {
	// Exchange is the topic exchange messages are published to.
	Exchange string
	Queues   []Queue
}

// Queue is a durable queue of a consuming service. The messages its consumer
// rejects are kept in a second queue, DeadQueue(Name).
type Queue struct {
	Name string
	// Bindings are the topics routed to the queue.
	Bindings []string
}

// DeadQueue is the queue holding the messages rejected from queue, until
// ReplayDead gives them another chance.
func DeadQueue(queue string) string { return queue + ".dead" }

var (
	// ErrRejected is returned by a Handler for a message that will never be
	// accepted, e.g. one it cannot read: retrying would not help.
	ErrRejected = errors.New("messaging: message rejected")
	// ErrUnroutable means no queue is bound to the message topic: the
	// broker dropped it. The message must stay in the outbox.
	ErrUnroutable = errors.New("messaging: no queue bound to the topic")
	// ErrNacked means the broker refused to take the message.
	ErrNacked = errors.New("messaging: message refused by the broker")
)
