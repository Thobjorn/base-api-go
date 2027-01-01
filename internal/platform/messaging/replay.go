package messaging

import (
	"context"
	"fmt"
	"log/slog"

	amqp "github.com/rabbitmq/amqp091-go"
)

// topicHeader keeps the topic of a replayed message: it goes straight to its
// queue, so its routing key is the name of the queue.
const topicHeader = "topic"

// ReplayDead moves the messages of the dead-letter queue of queue back to
// queue, once each, and returns how many were moved. Only this queue gets
// them again, not the other services bound to the same topics.
//
// It stops after the number of messages present at the start: those rejected
// again meanwhile wait for the next call. A message leaves the dead-letter
// queue once the broker has stored it in queue: an interruption in between
// can duplicate it, never lose it.
func ReplayDead(ctx context.Context, url string, topology Topology, queue string, logger *slog.Logger) (int, error) {
	p := NewPublisher(url, topology, logger)
	defer func() { _ = p.Close() }()
	if err := p.connect(ctx); err != nil {
		return 0, err
	}

	dead := DeadQueue(queue)
	state, err := p.ch.QueueDeclarePassive(dead, true, false, false, false, nil)
	if err != nil {
		return 0, fmt.Errorf("messaging: inspect %s: %w", dead, err)
	}
	for moved := range state.Messages {
		d, ok, err := p.ch.Get(dead, false)
		if err != nil {
			return moved, fmt.Errorf("messaging: read %s: %w", dead, err)
		}
		if !ok {
			return moved, nil // taken by another instance
		}
		m := messageOf(d)
		// The default exchange routes by queue name.
		if err := p.send(ctx, "", queue, m, amqp.Table{topicHeader: m.Topic}); err != nil {
			return moved, err
		}
		if err := d.Ack(false); err != nil {
			return moved, fmt.Errorf("messaging: acknowledge: %w", err)
		}
	}
	return state.Messages, nil
}

// messageOf reads a delivery, whether it comes from its publisher, from the
// dead-letter queue or from a replay.
func messageOf(d amqp.Delivery) Message {
	return Message{ID: d.MessageId, Topic: topicOf(d), Body: d.Body, OccurredAt: d.Timestamp}
}

// topicOf returns the topic the message was first published with. The broker
// records it in the x-death header when it moves a rejected message.
func topicOf(d amqp.Delivery) string {
	if topic, ok := d.Headers[topicHeader].(string); ok {
		return topic
	}
	if deaths, ok := d.Headers["x-death"].([]any); ok && len(deaths) > 0 {
		if death, ok := deaths[0].(amqp.Table); ok {
			if keys, ok := death["routing-keys"].([]any); ok && len(keys) > 0 {
				if topic, ok := keys[0].(string); ok {
					return topic
				}
			}
		}
	}
	return d.RoutingKey
}
