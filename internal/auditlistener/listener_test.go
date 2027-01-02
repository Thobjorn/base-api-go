//go:build integration

package auditlistener_test

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"api/internal/audit"
	"api/internal/auditlistener"
	"api/internal/config"
	"api/internal/platform/messaging"
	"api/internal/platform/messaging/amqptest"
	"api/internal/platform/objectstore"
	"api/internal/platform/objectstore/s3test"
)

func listenerConfig(t *testing.T, env string, lock s3test.Lock) (config.AuditListener, objectstore.Config) {
	t.Helper()
	bucket := s3test.Bucket(t, lock)
	return config.AuditListener{
		Env:       env,
		Messaging: config.Messaging{URL: amqptest.URL(t), Exchange: amqptest.Name(t, "test.events")},
		Bucket: config.Bucket{
			Endpoint:        bucket.Endpoint,
			Region:          bucket.Region,
			Name:            bucket.Name,
			PathStyle:       bucket.PathStyle,
			AccessKeyID:     bucket.AccessKeyID,
			SecretAccessKey: bucket.SecretAccessKey,
		},
	}, bucket
}

const event = `{"version":1,"service":"api","type":"auth.login","occurred_at":"2026-12-24T23:30:00Z","actor_id":"user-1"}`

// archived is the object expected for the event published by the tests.
func archived(id uuid.UUID, service string) string {
	return `{"actor_id":"user-1","id":"` + id.String() + `","occurred_at":"2026-12-24T23:30:00Z","service":"` + service + `","type":"auth.login","version":1}`
}

// record publishes an event as a service does, with the queues it declares.
func record(t *testing.T, cfg config.AuditListener, service string) uuid.UUID {
	t.Helper()
	p := messaging.NewPublisher(cfg.Messaging.URL,
		messaging.Topology{Exchange: cfg.Messaging.Exchange, Queues: audit.ServiceQueues(service)}, slog.New(slog.DiscardHandler))
	defer func() { _ = p.Close() }()
	id := uuid.Must(uuid.NewV7())
	if err := p.Publish(context.Background(), messaging.Message{
		ID:         id.String(),
		Topic:      audit.Topic,
		Body:       []byte(strings.Replace(event, `"api"`, `"`+service+`"`, 1)),
		OccurredAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	return id
}

// The whole path, with the real broker and bucket: the events of every
// service end up in the bucket, and each service is told about its own.
func TestEventsOfEveryServiceEndUpInTheBucketAndAreConfirmed(t *testing.T) {
	cfg, bucket := listenerConfig(t, "production", s3test.Compliance)
	amqptest.Delete(t, cfg.Messaging.Exchange, audit.Queue, audit.DeliveredQueue("api"), audit.DeliveredQueue("billing"))
	// Recorded before the listener has ever run.
	events := map[string]uuid.UUID{"api": record(t, cfg, "api"), "billing": record(t, cfg, "billing")}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- auditlistener.New(cfg, slog.New(slog.DiscardHandler)).Run(ctx) }()

	for service, id := range events {
		confirmation := amqptest.Get(t, amqptest.Channel(t), audit.DeliveredQueue(service))
		var d audit.Delivered
		if err := json.Unmarshal(confirmation.Body, &d); err != nil || d.ID != id {
			t.Errorf("confirmation for %s = %s, want event %s", service, confirmation.Body, id)
		}
		if got := s3test.Read(t, bucket, auditlistener.ObjectKey(id)); got != archived(id, service) {
			t.Errorf("object = %s, want %s", got, archived(id, service))
		}
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("Run = %v, want a clean stop", err)
		}
	case <-time.After(10 * time.Second):
		t.Error("the listener did not stop")
	}
}

// An event set aside, by a bug fixed since or a long outage of the bucket, is
// archived without anyone moving it by hand.
func TestEventSetAsideIsArchivedAfterARestart(t *testing.T) {
	cfg, bucket := listenerConfig(t, "production", s3test.Compliance)
	amqptest.Delete(t, cfg.Messaging.Exchange, audit.Queue, audit.DeliveredQueue("api"))
	id := record(t, cfg, "api")
	// A previous version of the listener rejected it.
	d, ok, err := amqptest.Channel(t).Get(audit.Queue, false)
	if err != nil || !ok {
		t.Fatalf("no event to reject (err %v)", err)
	}
	if err := d.Nack(false, false); err != nil {
		t.Fatal(err)
	}
	ch := amqptest.Channel(t)
	for amqptest.Count(t, ch, messaging.DeadQueue(audit.Queue)) == 0 {
		time.Sleep(20 * time.Millisecond)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- auditlistener.New(cfg, slog.New(slog.DiscardHandler)).Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("Run = %v, want a clean stop", err)
		}
	})

	amqptest.Get(t, amqptest.Channel(t), audit.DeliveredQueue("api"))
	if got := s3test.Read(t, bucket, auditlistener.ObjectKey(id)); got != archived(id, "api") {
		t.Errorf("object = %s, want %s", got, archived(id, "api"))
	}
}

func TestListenerRefusesABucketThatCanBeAltered(t *testing.T) {
	for _, lock := range []s3test.Lock{s3test.Unlocked, s3test.Governance} {
		t.Run(string(lock), func(t *testing.T) {
			cfg, _ := listenerConfig(t, "production", lock)

			err := auditlistener.New(cfg, slog.New(slog.DiscardHandler)).Run(context.Background())

			if !errors.Is(err, objectstore.ErrNotImmutable) {
				t.Errorf("Run = %v, want ErrNotImmutable", err)
			}
		})
	}
}
