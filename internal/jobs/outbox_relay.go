package jobs

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"

	"api/internal/platform/messaging"
	"api/internal/platform/outbox"
	"api/internal/platform/periodic"
)

// OutboxStore is implemented by *outbox.Store.
type OutboxStore interface {
	Claim(ctx context.Context, limit int, now time.Time, redispatchAfter time.Duration) ([]outbox.Message, error)
	MarkPublished(ctx context.Context, ids []uuid.UUID, at time.Time) error
}

// MessagePublisher is implemented by *messaging.Publisher.
type MessagePublisher interface {
	Publish(ctx context.Context, m messaging.Message) error
}

// OutboxRelayConfig sets the pace of the relay.
type OutboxRelayConfig struct {
	// Interval is the time between two runs.
	Interval time.Duration
	// BatchSize is the maximum number of messages published by one run.
	BatchSize int
	// RedispatchAfter is how long a message taken by a run that did not
	// publish it waits before being taken again.
	RedispatchAfter time.Duration
}

// OutboxRelay publishes the outbox messages to the broker and marks those
// the broker confirmed. A run stops at the first refusal: the message and
// the following ones are retried later. A message published but not marked
// (crash in between) is published again: consumers are idempotent.
func OutboxRelay(store OutboxStore, publisher MessagePublisher, cfg OutboxRelayConfig, logger *slog.Logger) periodic.Task {
	return periodic.Task{
		Name:     "outbox-relay",
		Interval: cfg.Interval,
		Run: func(ctx context.Context) error {
			msgs, err := store.Claim(ctx, cfg.BatchSize, time.Now(), cfg.RedispatchAfter)
			if err != nil {
				return err
			}
			if len(msgs) == 0 {
				return nil
			}

			published := make([]uuid.UUID, 0, len(msgs))
			var publishErr error
			for _, m := range msgs {
				err := publisher.Publish(ctx, messaging.Message{
					ID:         m.ID.String(),
					Topic:      m.Topic,
					Body:       m.Payload,
					OccurredAt: m.OccurredAt,
				})
				if err != nil {
					publishErr = fmt.Errorf("publish %s (%s): %w", m.ID, m.Topic, err)
					break
				}
				published = append(published, m.ID)
			}

			// Marked even when the run was canceled meanwhile: the broker has
			// these messages, publishing them again would only duplicate them.
			markCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			if err := store.MarkPublished(markCtx, published, time.Now()); err != nil {
				return fmt.Errorf("%d messages published but not marked: %w", len(published), err)
			}
			logger.InfoContext(ctx, "outbox messages published",
				slog.Int("count", len(published)), slog.Int("claimed", len(msgs)))
			return publishErr
		},
	}
}
