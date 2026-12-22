// Package outbox stores messages for other services in the same database
// transaction as the action that produces them (transactional outbox): a
// message exists if and only if its action was committed.
//
// A relay publishes the stored messages to the message broker afterwards.
// Any module can append messages: audit events, and later for example
// billing events for a payment provider.
package outbox

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/google/uuid"

	"api/internal/platform/postgres"
)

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
