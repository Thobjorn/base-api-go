package auth

import (
	"context"
	"net/http"
	"time"

	"api/internal/audit"
	"api/internal/platform/requestinfo"
)

// Audit event types recorded by the authenticator. Failed logins are not
// audited: they never reach a session, and anyone could fill an immutable
// audit trail with them. They are logged instead.
const (
	EventLogin  = "auth.login"
	EventLogout = "auth.logout"
)

// AuditLog records audit events. Declared here, on the consumer side.
type AuditLog interface {
	Record(ctx context.Context, e audit.Event) error
}

// Transaction runs fn with a session store and an audit log bound to one
// database transaction: what fn writes is committed together, or nothing is.
// A login never exists without its session nor without its audit event.
type Transaction func(ctx context.Context, fn func(sessions SessionStore, log AuditLog) error) error

func newEvent(r *http.Request, typ, actorID string) audit.Event {
	ctx := r.Context()
	e := audit.Event{
		Type:       typ,
		OccurredAt: time.Now().UTC(),
		ActorID:    actorID,
		RequestID:  requestinfo.RequestID(ctx),
	}
	if ip := requestinfo.ClientIP(ctx); ip.IsValid() {
		e.IP = ip.String()
	}
	return e
}
