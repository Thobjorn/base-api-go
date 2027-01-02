// Package auditlog records what happened, who did it and from where, for an
// immutable audit trail with legal value.
//
// Every module records its events in the transaction of the action it
// traces: auth.login, auth.logout, and in an application for example
// billing.payment_succeeded. Events go through the outbox to the audit
// trail. They hold identifiers and facts only, never secrets nor more
// personal data than needed (GDPR).
package auditlog

import (
	"context"

	"api/internal/audit"
	"api/internal/platform/outbox"
	"api/internal/platform/postgres"
)

// Log records events.
type Log interface {
	Record(ctx context.Context, e audit.Event) error
	// WithDB returns the log writing in db, the transaction of the action.
	WithDB(db postgres.DB) Log
}

// NewOutbox records the events of service in the outbox, for the audit
// trail.
func NewOutbox(o *outbox.Store, service string) Log {
	return outboxLog{outbox: o, service: service}
}

type outboxLog struct {
	outbox  *outbox.Store
	service string
}

func (l outboxLog) Record(ctx context.Context, e audit.Event) error {
	_, err := l.outbox.Append(ctx, audit.Topic, audit.Message{Version: audit.Version, Service: l.service, Event: e}, e.OccurredAt)
	return err
}

func (l outboxLog) WithDB(db postgres.DB) Log {
	return outboxLog{outbox: l.outbox.WithDB(db), service: l.service}
}

// Discard is the log used when the audit is disabled (AUDIT_ENABLED=false):
// it records nothing.
var Discard Log = discard{}

type discard struct{}

func (discard) Record(context.Context, audit.Event) error { return nil }
func (d discard) WithDB(postgres.DB) Log                  { return d }
