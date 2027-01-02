//go:build integration

package messaging_test

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"testing"
	"time"

	"api/internal/platform/messaging"
	"api/internal/platform/messaging/amqptest"
)

// consume runs a consumer of queue in the background. stop ends it and waits
// for it; it is also called at the end of the test.
func consume(t *testing.T, url string, topo messaging.Topology, queue string, h messaging.Handler) (stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		messaging.NewConsumer(url, topo, queue, slog.New(slog.DiscardHandler)).Run(ctx, h)
	}()
	stop = func() { cancel(); <-done }
	t.Cleanup(stop)
	return stop
}

// receive waits for the next message handled by the consumer under test.
func receive(t *testing.T, handled <-chan messaging.Message) messaging.Message {
	t.Helper()
	select {
	case m := <-handled:
		return m
	case <-time.After(10 * time.Second):
		t.Fatal("no message handled")
		return messaging.Message{}
	}
}

func TestConsumedMessageIsTheOnePublishedAndLeavesTheQueue(t *testing.T) {
	t.Parallel()
	topo, queue := topology(t)
	url := amqptest.URL(t)
	sent := message("0192f1e2-0000-7000-8000-000000000011")
	if err := publish(t, newPublisher(t, url, topo), sent); err != nil {
		t.Fatal(err)
	}

	handled := make(chan messaging.Message, 10)
	stop := consume(t, url, topo, queue, func(_ context.Context, m messaging.Message) error {
		handled <- m
		return nil
	})
	got := receive(t, handled)
	time.Sleep(200 * time.Millisecond) // let the acknowledgement reach the broker
	stop()

	if got.ID != sent.ID || got.Topic != sent.Topic || string(got.Body) != string(sent.Body) || !got.OccurredAt.Equal(sent.OccurredAt) {
		t.Errorf("handled %+v, want %+v", got, sent)
	}
	if amqptest.Count(t, amqptest.Channel(t), queue) != 0 {
		t.Error("the message is still in the queue after being handled")
	}
}

func TestTemporaryFailureIsRetriedUntilItSucceeds(t *testing.T) {
	t.Parallel()
	topo, queue := topology(t)
	url := amqptest.URL(t)
	if err := publish(t, newPublisher(t, url, topo), message("0192f1e2-0000-7000-8000-000000000012")); err != nil {
		t.Fatal(err)
	}

	attempts := 0
	handled := make(chan messaging.Message, 10)
	consume(t, url, topo, queue, func(_ context.Context, m messaging.Message) error {
		if attempts++; attempts < 3 {
			return errors.New("bucket unavailable")
		}
		handled <- m
		return nil
	})

	receive(t, handled)
	if amqptest.Count(t, amqptest.Channel(t), messaging.DeadQueue(queue)) != 0 {
		t.Error("a temporary failure sent the message to the dead-letter queue")
	}
}

func TestRejectedMessageIsSetAsideWithoutBlockingTheNextOnes(t *testing.T) {
	t.Parallel()
	topo, queue := topology(t)
	url := amqptest.URL(t)
	p := newPublisher(t, url, topo)
	bad, good := message("0192f1e2-0000-7000-8000-000000000013"), message("0192f1e2-0000-7000-8000-000000000014")
	for _, m := range []messaging.Message{bad, good} {
		if err := publish(t, p, m); err != nil {
			t.Fatal(err)
		}
	}

	handled := make(chan messaging.Message, 10)
	consume(t, url, topo, queue, func(_ context.Context, m messaging.Message) error {
		if m.ID == bad.ID {
			return fmt.Errorf("%w: unreadable", messaging.ErrRejected)
		}
		handled <- m
		return nil
	})

	if m := receive(t, handled); m.ID != good.ID {
		t.Errorf("handled %s, want %s", m.ID, good.ID)
	}
	if d := amqptest.Get(t, amqptest.Channel(t), messaging.DeadQueue(queue)); d.MessageId != bad.ID || string(d.Body) != string(bad.Body) {
		t.Errorf("dead-letter queue holds %s (%s), want the rejected message", d.MessageId, d.Body)
	}
}

func TestMessageBeingHandledAtShutdownIsDeliveredAgain(t *testing.T) {
	t.Parallel()
	topo, queue := topology(t)
	url := amqptest.URL(t)
	sent := message("0192f1e2-0000-7000-8000-000000000015")
	if err := publish(t, newPublisher(t, url, topo), sent); err != nil {
		t.Fatal(err)
	}

	started := make(chan messaging.Message, 1)
	stop := consume(t, url, topo, queue, func(ctx context.Context, m messaging.Message) error {
		started <- m
		<-ctx.Done()
		return ctx.Err()
	})
	receive(t, started)
	stop()

	handled := make(chan messaging.Message, 1)
	consume(t, url, topo, queue, func(_ context.Context, m messaging.Message) error {
		handled <- m
		return nil
	})
	if m := receive(t, handled); m.ID != sent.ID {
		t.Errorf("handled %s after the restart, want %s", m.ID, sent.ID)
	}
}

func TestConsumerReconnectsAfterTheConnectionIsLost(t *testing.T) {
	t.Parallel()
	topo, queue := topology(t)
	proxy := newProxy(t, amqptest.URL(t))
	p := newPublisher(t, amqptest.URL(t), topo)
	if err := publish(t, p, message("0192f1e2-0000-7000-8000-000000000016")); err != nil {
		t.Fatal(err)
	}
	handled := make(chan messaging.Message, 10)
	consume(t, proxy.url, topo, queue, func(_ context.Context, m messaging.Message) error {
		handled <- m
		return nil
	})
	receive(t, handled)
	time.Sleep(200 * time.Millisecond) // let the acknowledgement reach the broker

	proxy.dropConnections()
	next := message("0192f1e2-0000-7000-8000-000000000017")
	if err := publish(t, p, next); err != nil {
		t.Fatal(err)
	}

	if m := receive(t, handled); m.ID != next.ID {
		t.Errorf("handled %s after reconnecting, want %s", m.ID, next.ID)
	}
}
