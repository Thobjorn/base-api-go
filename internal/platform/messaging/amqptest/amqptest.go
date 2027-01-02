//go:build integration

// Package amqptest gives integration tests a real RabbitMQ broker.
//
// Tests read the broker URL from TEST_AMQP_URL. An integration run without
// broker fails instead of skipping: a green run must mean the tests ran.
package amqptest

import (
	"crypto/rand"
	"encoding/hex"
	"os"
	"testing"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"

	"api/internal/platform/messaging"
)

// EnvURL is the environment variable holding the test broker URL.
const EnvURL = "TEST_AMQP_URL"

// URL returns the test broker URL.
func URL(t testing.TB) string {
	t.Helper()
	url := os.Getenv(EnvURL)
	if url == "" {
		t.Fatalf("%s is not set: integration tests need a RabbitMQ broker", EnvURL)
	}
	return url
}

// Name returns a name unique to this test run, so that tests sharing a
// broker never see each other's exchanges and queues.
func Name(t testing.TB, prefix string) string {
	t.Helper()
	b := make([]byte, 6)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return prefix + "." + hex.EncodeToString(b)
}

// Channel opens a channel of its own on the test broker, closed at the end
// of the test, to inspect what the code under test did.
func Channel(t testing.TB) *amqp.Channel {
	t.Helper()
	conn, err := amqp.Dial(URL(t))
	if err != nil {
		t.Fatalf("connect to the test broker: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	ch, err := conn.Channel()
	if err != nil {
		t.Fatal(err)
	}
	return ch
}

// Get waits up to five seconds for a message in queue, acknowledges it and
// returns it.
func Get(t testing.TB, ch *amqp.Channel, queue string) amqp.Delivery {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		d, ok, err := ch.Get(queue, true)
		if err != nil {
			t.Fatalf("get from %s: %v", queue, err)
		}
		if ok {
			return d
		}
		if time.Now().After(deadline) {
			t.Fatalf("no message in %s", queue)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// Count returns how many messages of queue are ready for delivery.
func Count(t testing.TB, ch *amqp.Channel, queue string) int {
	t.Helper()
	q, err := ch.QueueDeclarePassive(queue, true, false, false, false, nil)
	if err != nil {
		t.Fatalf("inspect %s: %v", queue, err)
	}
	return q.Messages
}

// Delete removes the exchange, the queues and their dead-letter queues at the
// end of the test.
func Delete(t testing.TB, exchange string, queues ...string) {
	t.Helper()
	t.Cleanup(func() {
		ch := Channel(t)
		for _, q := range queues {
			_, _ = ch.QueueDelete(q, false, false, false)
			_, _ = ch.QueueDelete(messaging.DeadQueue(q), false, false, false)
		}
		_ = ch.ExchangeDelete(exchange, false, false)
	})
}
