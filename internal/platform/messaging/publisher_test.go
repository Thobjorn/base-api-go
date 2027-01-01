//go:build integration

package messaging_test

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/url"
	"sync"
	"testing"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"

	"api/internal/platform/messaging"
	"api/internal/platform/messaging/amqptest"
)

// topology is a topology unique to the test: an exchange and one queue
// bound to "test.created".
func topology(t *testing.T) (messaging.Topology, string) {
	t.Helper()
	exchange := amqptest.Name(t, "test.events")
	queue := amqptest.Name(t, "test.queue")
	amqptest.Delete(t, exchange, queue)
	return messaging.Topology{
		Exchange: exchange,
		Queues:   []messaging.Queue{{Name: queue, Bindings: []string{"test.created"}}},
	}, queue
}

func newPublisher(t *testing.T, url string, topo messaging.Topology) *messaging.Publisher {
	t.Helper()
	p := messaging.NewPublisher(url, topo, slog.New(slog.DiscardHandler))
	t.Cleanup(func() { _ = p.Close() })
	return p
}

func message(id string) messaging.Message {
	return messaging.Message{
		ID:         id,
		Topic:      "test.created",
		Body:       []byte(`{"name":"ada"}`),
		OccurredAt: time.Date(2026, 12, 22, 21, 0, 0, 0, time.UTC),
	}
}

func publish(t *testing.T, p *messaging.Publisher, m messaging.Message) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return p.Publish(ctx, m)
}

func TestConfirmedMessageReachesTheBoundQueue(t *testing.T) {
	t.Parallel()
	topo, queue := topology(t)
	p := newPublisher(t, amqptest.URL(t), topo)

	if err := publish(t, p, message("0192f1e2-0000-7000-8000-000000000001")); err != nil {
		t.Fatalf("Publish: %v", err)
	}

	d := amqptest.Get(t, amqptest.Channel(t), queue)
	if string(d.Body) != `{"name":"ada"}` || d.ContentType != "application/json" {
		t.Errorf("body = %s (%s), want the JSON payload", d.Body, d.ContentType)
	}
	if d.MessageId != "0192f1e2-0000-7000-8000-000000000001" || d.RoutingKey != "test.created" {
		t.Errorf("message %q routed as %q, want its ID and topic", d.MessageId, d.RoutingKey)
	}
	if !d.Timestamp.Equal(time.Date(2026, 12, 22, 21, 0, 0, 0, time.UTC)) {
		t.Errorf("timestamp = %v, want the time the message occurred", d.Timestamp)
	}
	if d.DeliveryMode != amqp.Persistent {
		t.Error("message is not persistent: a broker restart would lose it")
	}
}

func TestUnroutableMessageIsReportedInsteadOfLost(t *testing.T) {
	t.Parallel()
	topo, _ := topology(t)
	p := newPublisher(t, amqptest.URL(t), topo)

	m := message("0192f1e2-0000-7000-8000-000000000002")
	m.Topic = "nobody.listens"
	err := publish(t, p, m)

	// RabbitMQ drops a message no queue is bound to: the publisher must say
	// so, so that the message stays in the outbox.
	if !errors.Is(err, messaging.ErrUnroutable) {
		t.Errorf("Publish = %v, want ErrUnroutable", err)
	}
}

func TestEveryInstanceCanDeclareTheTopology(t *testing.T) {
	t.Parallel()
	topo, _ := topology(t)
	url := amqptest.URL(t)

	for i, id := range []string{"0192f1e2-0000-7000-8000-000000000003", "0192f1e2-0000-7000-8000-000000000004"} {
		if err := publish(t, newPublisher(t, url, topo), message(id)); err != nil {
			t.Fatalf("instance %d: %v", i+1, err)
		}
	}
}

// Queues are quorum queues: replicated across the cluster nodes, they survive
// the loss of a node. Redeclaring a queue with another type is refused by the
// broker, so a quorum declaration only succeeds if the queue is one.
func TestQueuesSurviveTheLossOfABrokerNode(t *testing.T) {
	t.Parallel()
	topo, queue := topology(t)
	if err := publish(t, newPublisher(t, amqptest.URL(t), topo), message("0192f1e2-0000-7000-8000-000000000005")); err != nil {
		t.Fatal(err)
	}

	ch := amqptest.Channel(t)
	_, err := ch.QueueDeclare(messaging.DeadQueue(queue), true, false, false, false, amqp.Table{
		amqp.QueueTypeArg:  amqp.QueueTypeQuorum,
		"x-delivery-limit": 1_000_000,
	})
	if err != nil {
		t.Errorf("queue %s is not a quorum queue: %v", messaging.DeadQueue(queue), err)
	}
	// Same check on the queue itself, with the rest of its declaration.
	_, err = ch.QueueDeclare(queue, true, false, false, false, amqp.Table{
		amqp.QueueTypeArg:           amqp.QueueTypeQuorum,
		"x-dead-letter-exchange":    "",
		"x-dead-letter-routing-key": messaging.DeadQueue(queue),
		"x-dead-letter-strategy":    "at-least-once",
		"x-overflow":                "reject-publish",
	})
	if err != nil {
		t.Errorf("queue %s is not a quorum queue: %v", queue, err)
	}
}

func TestPublishFailsFastWhenTheBrokerIsUnreachable(t *testing.T) {
	t.Parallel()
	topo, _ := topology(t)
	p := newPublisher(t, "amqp://guest:guest@127.0.0.1:1/", topo)

	start := time.Now()
	err := publish(t, p, message("0192f1e2-0000-7000-8000-000000000005"))

	if err == nil {
		t.Fatal("Publish succeeded without a broker")
	}
	if time.Since(start) > 5*time.Second {
		t.Errorf("Publish took %v to fail, want a quick failure", time.Since(start))
	}
}

func TestPublisherReconnectsAfterTheConnectionIsLost(t *testing.T) {
	t.Parallel()
	topo, queue := topology(t)
	proxy := newProxy(t, amqptest.URL(t))
	p := newPublisher(t, proxy.url, topo)
	if err := publish(t, p, message("0192f1e2-0000-7000-8000-000000000006")); err != nil {
		t.Fatalf("first Publish: %v", err)
	}

	// Network loss, broker restart, load balancer timeout...
	proxy.dropConnections()

	var err error
	for range 3 { // the first attempt may still use the dead connection
		if err = publish(t, p, message("0192f1e2-0000-7000-8000-000000000007")); err == nil {
			break
		}
	}
	if err != nil {
		t.Fatalf("Publish after a lost connection: %v", err)
	}
	ch := amqptest.Channel(t)
	amqptest.Get(t, ch, queue)
	if d := amqptest.Get(t, ch, queue); d.MessageId != "0192f1e2-0000-7000-8000-000000000007" {
		t.Errorf("got message %q, want the one published after reconnecting", d.MessageId)
	}
}

// proxy forwards TCP connections to the broker, and can drop them all to
// simulate a lost connection.
type proxy struct {
	url   string
	mu    sync.Mutex
	conns []net.Conn
}

func newProxy(t *testing.T, brokerURL string) *proxy {
	t.Helper()
	u, err := url.Parse(brokerURL)
	if err != nil {
		t.Fatal(err)
	}
	target := u.Host
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	u.Host = ln.Addr().String()
	p := &proxy{url: u.String()}

	go func() {
		for {
			client, err := ln.Accept()
			if err != nil {
				return
			}
			server, err := net.Dial("tcp", target)
			if err != nil {
				_ = client.Close()
				continue
			}
			p.mu.Lock()
			p.conns = append(p.conns, client, server)
			p.mu.Unlock()
			go func() { _, _ = io.Copy(server, client); _ = server.Close() }()
			go func() { _, _ = io.Copy(client, server); _ = client.Close() }()
		}
	}()
	t.Cleanup(p.dropConnections)
	return p
}

func (p *proxy) dropConnections() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, c := range p.conns {
		_ = c.Close()
	}
	p.conns = nil
}
