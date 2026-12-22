//go:build integration

package jobs_test

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"sync"
	"testing"
	"time"

	"api/internal/jobs"
	"api/internal/platform/messaging"
	"api/internal/platform/outbox"
	"api/internal/platform/postgres/pgtest"
)

// broker stands for the message broker: it records what it accepted, and
// can refuse messages to simulate an outage or an unroutable topic.
type broker struct {
	mu       sync.Mutex
	accepted []messaging.Message
	refuse   func(m messaging.Message) error
}

func (b *broker) Publish(_ context.Context, m messaging.Message) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.refuse != nil {
		if err := b.refuse(m); err != nil {
			return err
		}
	}
	b.accepted = append(b.accepted, m)
	return nil
}

func (b *broker) topics() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]string, len(b.accepted))
	for i, m := range b.accepted {
		out[i] = m.Topic
	}
	return out
}

func relay(store *outbox.Store, b *broker, batch int, redispatchAfter time.Duration) func() error {
	task := jobs.OutboxRelay(store, b, jobs.OutboxRelayConfig{
		Interval:        time.Second,
		BatchSize:       batch,
		RedispatchAfter: redispatchAfter,
	}, slog.New(slog.DiscardHandler))
	return func() error { return task.Run(context.Background()) }
}

func appendTopics(t *testing.T, store *outbox.Store, topics ...string) {
	t.Helper()
	for i, topic := range topics {
		if _, err := store.Append(context.Background(), topic, map[string]int{"n": i}, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
}

func TestRelayPublishesPendingMessagesInOrderOnce(t *testing.T) {
	t.Parallel()
	store := outbox.New(pgtest.Schema(t))
	appendTopics(t, store, "a.one", "a.two", "a.three")
	b := &broker{}
	run := relay(store, b, 100, time.Hour)

	if err := run(); err != nil {
		t.Fatalf("relay: %v", err)
	}
	if err := run(); err != nil {
		t.Fatalf("second relay run: %v", err)
	}

	if got := b.topics(); len(got) != 3 || got[0] != "a.one" || got[1] != "a.two" || got[2] != "a.three" {
		t.Errorf("published %v, want a.one, a.two, a.three exactly once", got)
	}
	m := b.accepted[0]
	var body map[string]int
	if err := json.Unmarshal(m.Body, &body); err != nil || body["n"] != 0 || len(body) != 1 {
		t.Errorf("published body = %s, want the appended JSON payload", m.Body)
	}
	if m.ID == "" || m.OccurredAt.IsZero() {
		t.Errorf("published message = %+v, want its identifier and time", m)
	}
}

func TestRelayPublishesInBatches(t *testing.T) {
	t.Parallel()
	store := outbox.New(pgtest.Schema(t))
	appendTopics(t, store, "a.1", "a.2", "a.3", "a.4", "a.5")
	b := &broker{}
	run := relay(store, b, 2, time.Hour)

	if err := run(); err != nil {
		t.Fatal(err)
	}
	if n := len(b.topics()); n != 2 {
		t.Errorf("one run published %d messages, want the batch size 2", n)
	}
}

func TestMessageRefusedByTheBrokerIsRetriedLater(t *testing.T) {
	t.Parallel()
	store := outbox.New(pgtest.Schema(t))
	appendTopics(t, store, "a.one")
	errOutage := errors.New("broker unreachable")
	b := &broker{refuse: func(messaging.Message) error { return errOutage }}
	run := relay(store, b, 100, 0) // no redispatch delay: retried on the next run

	if err := run(); !errors.Is(err, errOutage) {
		t.Fatalf("relay = %v, want the broker error reported", err)
	}
	b.refuse = nil
	if err := run(); err != nil {
		t.Fatalf("relay after the outage: %v", err)
	}

	if got := b.topics(); len(got) != 1 || got[0] != "a.one" {
		t.Errorf("published %v, want a.one once the broker is back", got)
	}
}

func TestRelayStopsAtTheFirstRefusalAndKeepsWhatWasPublished(t *testing.T) {
	t.Parallel()
	store := outbox.New(pgtest.Schema(t))
	appendTopics(t, store, "a.one", "a.two", "a.three")
	b := &broker{refuse: func(m messaging.Message) error {
		if m.Topic == "a.two" {
			return messaging.ErrUnroutable
		}
		return nil
	}}
	run := relay(store, b, 100, 0)

	if err := run(); !errors.Is(err, messaging.ErrUnroutable) {
		t.Fatalf("relay = %v, want ErrUnroutable reported", err)
	}
	b.refuse = nil
	if err := run(); err != nil {
		t.Fatal(err)
	}

	// a.one was confirmed by the broker: never published twice.
	if got := b.topics(); len(got) != 3 || got[0] != "a.one" || got[1] != "a.two" || got[2] != "a.three" {
		t.Errorf("published %v, want a.one, then a.two and a.three after the refusal", got)
	}
}
