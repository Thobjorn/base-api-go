//go:build integration

package messaging_test

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"api/internal/platform/messaging"
	"api/internal/platform/messaging/amqptest"
)

// reject is a consumer with a bug: it refuses every message.
func reject(rejected chan<- messaging.Message) messaging.Handler {
	return func(_ context.Context, m messaging.Message) error {
		rejected <- m
		return messaging.ErrRejected
	}
}

func replay(t *testing.T, topo messaging.Topology, queue string) int {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	n, err := messaging.ReplayDead(ctx, amqptest.URL(t), topo, queue, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("ReplayDead: %v", err)
	}
	return n
}

// waitForDead waits until the dead-letter queue holds want messages.
func waitForDead(t *testing.T, queue string, want int) {
	t.Helper()
	ch := amqptest.Channel(t)
	deadline := time.Now().Add(5 * time.Second)
	for {
		n := amqptest.Count(t, ch, messaging.DeadQueue(queue))
		if n == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("dead-letter queue holds %d messages, want %d", n, want)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestReplayedMessageIsHandledOnceTheBugIsFixed(t *testing.T) {
	t.Parallel()
	topo, queue := topology(t)
	url := amqptest.URL(t)
	sent := message("0192f1e2-0000-7000-8000-000000000021")
	if err := publish(t, newPublisher(t, url, topo), sent); err != nil {
		t.Fatal(err)
	}
	// Rejected by two versions in a row, replayed in between.
	rejected := make(chan messaging.Message, 10)
	stop := consume(t, url, topo, queue, reject(rejected))
	receive(t, rejected)
	waitForDead(t, queue, 1)
	replay(t, topo, queue)
	receive(t, rejected)
	waitForDead(t, queue, 1)
	stop()

	handled := make(chan messaging.Message, 10)
	consume(t, url, topo, queue, func(_ context.Context, m messaging.Message) error {
		handled <- m
		return nil
	})
	if n := replay(t, topo, queue); n != 1 {
		t.Errorf("replayed %d messages, want 1", n)
	}

	got := receive(t, handled)
	if got.ID != sent.ID || got.Topic != sent.Topic || string(got.Body) != string(sent.Body) || !got.OccurredAt.Equal(sent.OccurredAt) {
		t.Errorf("handled %+v, want the message as first published %+v", got, sent)
	}
	waitForDead(t, queue, 0)
}

func TestReplayTriesEachMessageOnlyOnce(t *testing.T) {
	t.Parallel()
	topo, queue := topology(t)
	url := amqptest.URL(t)
	p := newPublisher(t, url, topo)
	for _, id := range []string{"0192f1e2-0000-7000-8000-000000000022", "0192f1e2-0000-7000-8000-000000000023"} {
		if err := publish(t, p, message(id)); err != nil {
			t.Fatal(err)
		}
	}
	rejected := make(chan messaging.Message, 100)
	consume(t, url, topo, queue, reject(rejected))
	waitForDead(t, queue, 2)

	// The bug is still there: the messages come back while being replayed.
	if n := replay(t, topo, queue); n != 2 {
		t.Errorf("replayed %d messages, want 2", n)
	}

	waitForDead(t, queue, 2)
	if n := len(rejected); n != 4 {
		t.Errorf("messages handled %d times, want 4: once at first, once replayed", n)
	}
}

func TestReplayWithNothingToReplay(t *testing.T) {
	t.Parallel()
	topo, queue := topology(t)

	if n := replay(t, topo, queue); n != 0 {
		t.Errorf("replayed %d messages, want 0", n)
	}
}
