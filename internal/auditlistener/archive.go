package auditlistener

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"

	"api/internal/audit"
	"api/internal/platform/messaging"
)

// Trail is the immutable storage of the events, implemented by
// *objectstore.Bucket. Creating an object that already exists succeeds and
// keeps the first one.
type Trail interface {
	Create(ctx context.Context, key string, body []byte) error
}

// Confirmer publishes delivery confirmations, implemented by
// *messaging.Publisher.
type Confirmer interface {
	Publish(ctx context.Context, m messaging.Message) error
}

// Archive returns the handler writing events to the trail. The order
// matters: the event is written, then its delivery is confirmed, and only
// then is the message acknowledged. A failure in between has the message
// handled again, without a second object.
//
// An event whose service has no confirmation queue is archived all the same:
// one service missing must not hold up the events of the others.
func Archive(trail Trail, confirmer Confirmer, logger *slog.Logger) messaging.Handler {
	return func(ctx context.Context, m messaging.Message) error {
		id, err := eventID(m.ID)
		if err != nil {
			return err
		}
		object, service, err := objectOf(id, m.Body)
		if err != nil {
			return err
		}
		if err := trail.Create(ctx, ObjectKey(id), object); err != nil {
			return fmt.Errorf("audit: archive event %s: %w", id, err)
		}
		body, err := json.Marshal(audit.Delivered{ID: id})
		if err != nil {
			return fmt.Errorf("audit: encode the confirmation of %s: %w", id, err)
		}
		err = confirmer.Publish(ctx, messaging.Message{
			ID:         id.String(),
			Topic:      audit.DeliveredTopic(service),
			Body:       body,
			OccurredAt: time.Now(),
		})
		if errors.Is(err, messaging.ErrUnroutable) {
			logger.WarnContext(ctx, "audit event archived, but its service has no confirmation queue",
				slog.String("event_id", id.String()), slog.String("event_service", service))
			return nil
		}
		if err != nil {
			return fmt.Errorf("audit: confirm event %s: %w", id, err)
		}
		return nil
	}
}

// ObjectKey returns where an event is stored, from its identifier alone:
// events/2026-12-25/<id>.json. The day (UTC) is the creation time held by
// the UUIDv7, so a day, a month (events/2026-12-) or a year (events/2026-)
// can be listed by prefix, without reading every object.
func ObjectKey(id uuid.UUID) string {
	sec, nsec := id.Time().UnixTime()
	return fmt.Sprintf("events/%s/%s.json", time.Unix(sec, nsec).UTC().Format(time.DateOnly), id)
}

// eventID reads the identifier of an event. Messages without a UUIDv7 do not
// come from the outbox.
func eventID(s string) (uuid.UUID, error) {
	id, err := uuid.Parse(s)
	if err != nil || id.Version() != 7 {
		return uuid.Nil, fmt.Errorf("%w: audit event identifier %q is not a UUIDv7", messaging.ErrRejected, s)
	}
	return id, nil
}

// objectOf returns the object archived for an event, and the service it comes
// from. The object is the event as received, whatever its version, with its
// identifier, so that it stays traceable once exported out of the bucket.
//
// It refuses what is not an event: an object of the trail can never be
// corrected afterwards. The error does not quote the body, which holds
// personal data.
func objectOf(id uuid.UUID, body []byte) (object []byte, service string, err error) {
	var p audit.Message
	if err := json.Unmarshal(body, &p); err != nil || p.Version < 1 || p.Service == "" || p.Type == "" || p.OccurredAt.IsZero() {
		return nil, "", fmt.Errorf("%w: not an audit event", messaging.ErrRejected)
	}
	// Not encoded back from p: the fields it does not know would be lost.
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		return nil, "", fmt.Errorf("%w: not an audit event", messaging.ErrRejected)
	}
	fields["id"] = json.RawMessage(`"` + id.String() + `"`)
	object, err = json.Marshal(fields)
	if err != nil {
		return nil, "", fmt.Errorf("audit: encode event %s: %w", id, err)
	}
	return object, p.Service, nil
}
