// Package outbox stores messages for other services in the same database
// transaction as the action that produces them (transactional outbox): a
// message exists if and only if its action was committed.
//
// A relay publishes the stored messages to the message broker afterwards.
// Any module can append messages: audit events, and later for example
// billing events for a payment provider.
package outbox

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"

	"api/internal/platform/postgres"
)

// Message is a stored message, as handed to the relay.
type Message struct {
	ID         uuid.UUID
	Topic      string
	Payload    []byte // JSON
	OccurredAt time.Time
}

// Store appends messages to the outbox table.
type Store struct {
	db postgres.DB
}

// New builds the store on db (a pool, or a transaction).
func New(db postgres.DB) *Store {
	return &Store{db: db}
}

// WithDB returns the store working in db, typically the transaction of the
// action producing the messages.
func (s *Store) WithDB(db postgres.DB) *Store {
	return &Store{db: db}
}

// Append stores payload, encoded as JSON, under topic. The returned
// identifier is a UUIDv7: identifiers follow the creation order.
func (s *Store) Append(ctx context.Context, topic string, payload any, occurredAt time.Time) (uuid.UUID, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return uuid.Nil, fmt.Errorf("outbox: encode %s payload: %w", topic, err)
	}
	id, err := uuid.NewV7()
	if err != nil {
		return uuid.Nil, fmt.Errorf("outbox: new identifier: %w", err)
	}
	_, err = s.db.Exec(ctx,
		`INSERT INTO outbox (id, topic, payload, occurred_at) VALUES ($1, $2, $3, $4)`,
		id, topic, body, occurredAt)
	if err != nil {
		return uuid.Nil, fmt.Errorf("outbox: append %s: %w", topic, err)
	}
	return id, nil
}

// Claim hands out up to limit unpublished messages, oldest first, and marks
// them dispatched at now. A dispatched message is handed out again only once
// redispatchAfter has passed without it being published: the relay that took
// it crashed or failed. Rows are locked with SKIP LOCKED, so concurrent
// relays never get the same message. Times come from the application clock.
func (s *Store) Claim(ctx context.Context, limit int, now time.Time, redispatchAfter time.Duration) ([]Message, error) {
	rows, err := s.db.Query(ctx, `
		UPDATE outbox SET dispatched_at = $1
		WHERE id IN (
			SELECT id FROM outbox
			WHERE published_at IS NULL
			  AND (dispatched_at IS NULL OR dispatched_at <= $2)
			ORDER BY occurred_at, id
			LIMIT $3
			FOR UPDATE SKIP LOCKED)
		RETURNING id, topic, payload, occurred_at`,
		now, now.Add(-redispatchAfter), limit)
	if err != nil {
		return nil, fmt.Errorf("outbox: claim: %w", err)
	}
	defer rows.Close()

	var msgs []Message
	for rows.Next() {
		var m Message
		if err := rows.Scan(&m.ID, &m.Topic, &m.Payload, &m.OccurredAt); err != nil {
			return nil, fmt.Errorf("outbox: claim: %w", err)
		}
		msgs = append(msgs, m)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("outbox: claim: %w", err)
	}
	// RETURNING does not keep the order of the subquery.
	slices.SortFunc(msgs, func(a, b Message) int {
		if c := a.OccurredAt.Compare(b.OccurredAt); c != 0 {
			return c
		}
		return bytes.Compare(a.ID[:], b.ID[:])
	})
	return msgs, nil
}

// MarkPublished records that the broker confirmed these messages: they are
// never handed out again.
func (s *Store) MarkPublished(ctx context.Context, ids []uuid.UUID, at time.Time) error {
	if len(ids) == 0 {
		return nil
	}
	if _, err := s.db.Exec(ctx, `UPDATE outbox SET published_at = $1 WHERE id = ANY($2)`, at, ids); err != nil {
		return fmt.Errorf("outbox: mark published: %w", err)
	}
	return nil
}
