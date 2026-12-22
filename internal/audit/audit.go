// Package audit records what happened, who did it and from where, for an
// immutable audit trail with legal value.
//
// Every module records its events in the transaction of the action it
// traces: auth.login, auth.logout, and in an application for example
// billing.payment_succeeded. Events go through the outbox to the audit
// trail. They hold identifiers and facts only, never secrets nor more
// personal data than needed (GDPR).
package audit

import (
	"context"
	"time"

	"api/internal/platform/outbox"
	"api/internal/platform/postgres"
)

const (
	// Topic is the outbox topic (routing key) of audit events.
	Topic = "audit.event"
	// Queue is the broker queue the audit consumer reads.
	Queue = "audit.events"
)

// Event is one audited fact.
type Event struct {
	// Type is <domain>.<fact>, e.g. auth.login.
	Type       string    `json:"type"`
	OccurredAt time.Time `json:"occurred_at"`
	// ActorID identifies who acted (subject of the identity provider).
	ActorID string `json:"actor_id,omitempty"`
	// IP is the client address, kept for connection logs (LCEN).
	IP string `json:"ip,omitempty"`
	// RequestID correlates the event with the logs of the request.
	RequestID string `json:"request_id,omitempty"`
	// Data holds the facts specific to the event type: identifiers,
	// amounts, statuses. Never secrets.
	Data map[string]string `json:"data,omitempty"`
}

// Log records events.
type Log interface {
	Record(ctx context.Context, e Event) error
	// WithDB returns the log writing in db, the transaction of the action.
	WithDB(db postgres.DB) Log
}

// NewOutboxLog records events in the outbox, for the audit trail.
func NewOutboxLog(o *outbox.Store) Log {
	return outboxLog{outbox: o}
}

type outboxLog struct {
	outbox *outbox.Store
}

func (l outboxLog) Record(ctx context.Context, e Event) error {
	_, err := l.outbox.Append(ctx, Topic, e, e.OccurredAt)
	return err
}

func (l outboxLog) WithDB(db postgres.DB) Log {
	return outboxLog{outbox: l.outbox.WithDB(db)}
}

// Discard is the log used when the audit is disabled (AUDIT_ENABLED=false):
// it records nothing.
var Discard Log = discard{}

type discard struct{}

func (discard) Record(context.Context, Event) error { return nil }
func (d discard) WithDB(postgres.DB) Log            { return d }
