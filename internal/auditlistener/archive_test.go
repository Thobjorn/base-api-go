package auditlistener_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"testing"

	"github.com/google/uuid"

	"api/internal/audit"
	"api/internal/auditlistener"
	"api/internal/platform/messaging"
)

// trail stands for the bucket: it keeps the first object written under a key.
type trail struct {
	objects map[string]string
	err     error
}

func (s *trail) Create(_ context.Context, key string, body []byte) error {
	if s.err != nil {
		return s.err
	}
	if _, exists := s.objects[key]; !exists {
		s.objects[key] = string(body)
	}
	return nil
}

// confirmations stands for the broker.
type confirmations struct {
	sent []messaging.Message
	err  error
}

func (c *confirmations) Publish(_ context.Context, m messaging.Message) error {
	if c.err != nil {
		return c.err
	}
	c.sent = append(c.sent, m)
	return nil
}

const (
	// UUIDv7 created on 2026-12-24 at 23:30:00 UTC, already the 25th in Paris.
	loginID    = "01a2aa63-d8c0-7000-8000-000000000001"
	loginEvent = `{"version":1,"service":"billing","type":"auth.login","occurred_at":"2026-12-24T23:30:00Z","actor_id":"user-1"}`
	// The same event as archived.
	loginObject = `{"actor_id":"user-1","id":"` + loginID + `","occurred_at":"2026-12-24T23:30:00Z","service":"billing","type":"auth.login","version":1}`
)

var discard = slog.New(slog.DiscardHandler)

func login() messaging.Message {
	return messaging.Message{ID: loginID, Topic: audit.Topic, Body: []byte(loginEvent)}
}

func TestEventIsStoredThenConfirmed(t *testing.T) {
	t.Parallel()
	store, broker := &trail{objects: map[string]string{}}, &confirmations{}

	if err := auditlistener.Archive(store, broker, discard)(context.Background(), login()); err != nil {
		t.Fatalf("Archive: %v", err)
	}

	key := auditlistener.ObjectKey(uuid.MustParse(loginID))
	if len(store.objects) != 1 || store.objects[key] != loginObject {
		t.Errorf("trail = %v, want the event with its identifier under %s", store.objects, key)
	}
	if len(broker.sent) != 1 || broker.sent[0].Topic != audit.DeliveredTopic("billing") {
		t.Fatalf("confirmations = %+v, want one, for the service of the event", broker.sent)
	}
	var d audit.Delivered
	if err := json.Unmarshal(broker.sent[0].Body, &d); err != nil || d.ID.String() != loginID {
		t.Errorf("confirmation = %s, want the identifier of the event", broker.sent[0].Body)
	}
}

// The API can be deployed with a newer event format before the listener: an
// archived event cannot be completed later.
func TestFieldsOfANewerVersionAreKept(t *testing.T) {
	t.Parallel()
	store := &trail{objects: map[string]string{}}
	m := login()
	m.Body = []byte(`{"version":2,"service":"billing","type":"auth.login","occurred_at":"2026-12-24T23:30:00Z","device":{"os":"linux"}}`)

	if err := auditlistener.Archive(store, &confirmations{}, discard)(context.Background(), m); err != nil {
		t.Fatalf("Archive: %v", err)
	}

	want := `{"device":{"os":"linux"},"id":"` + loginID + `","occurred_at":"2026-12-24T23:30:00Z","service":"billing","type":"auth.login","version":2}`
	if got := store.objects[auditlistener.ObjectKey(uuid.MustParse(loginID))]; got != want {
		t.Errorf("object = %s, want %s", got, want)
	}
}

func TestEventNotStoredIsNeverConfirmed(t *testing.T) {
	t.Parallel()
	errBucket := errors.New("bucket unavailable")
	broker := &confirmations{}

	err := auditlistener.Archive(&trail{err: errBucket}, broker, discard)(context.Background(), login())

	if !errors.Is(err, errBucket) || errors.Is(err, messaging.ErrRejected) {
		t.Errorf("Archive = %v, want the bucket error, to be retried", err)
	}
	if len(broker.sent) != 0 {
		t.Errorf("confirmed %+v, want nothing: the event is not in the trail", broker.sent)
	}
}

func TestEventStoredButNotConfirmedIsConfirmedOnTheNextAttempt(t *testing.T) {
	t.Parallel()
	store, broker := &trail{objects: map[string]string{}}, &confirmations{err: errors.New("broker unavailable")}
	archive := auditlistener.Archive(store, broker, discard)
	if err := archive(context.Background(), login()); err == nil {
		t.Fatal("Archive succeeded without a confirmation")
	}

	broker.err = nil
	if err := archive(context.Background(), login()); err != nil {
		t.Fatalf("second attempt: %v", err)
	}

	if len(store.objects) != 1 || len(broker.sent) != 1 {
		t.Errorf("%d objects and %d confirmations, want one of each", len(store.objects), len(broker.sent))
	}
}

// Retrying would block the events of every other service behind this one.
func TestServiceWithoutConfirmationQueueDoesNotBlockTheOthers(t *testing.T) {
	t.Parallel()
	store := &trail{objects: map[string]string{}}
	broker := &confirmations{err: fmt.Errorf("publish: %w", messaging.ErrUnroutable)}

	if err := auditlistener.Archive(store, broker, discard)(context.Background(), login()); err != nil {
		t.Errorf("Archive = %v, want the event accepted", err)
	}
	if len(store.objects) != 1 {
		t.Errorf("%d objects, want the event archived", len(store.objects))
	}
}

func TestWhatIsNotAnEventNeverEntersTheTrail(t *testing.T) {
	t.Parallel()
	for name, m := range map[string]messaging.Message{
		"not JSON":      {ID: loginID, Body: []byte("hello")},
		"no type":       {ID: loginID, Body: []byte(`{"version":1,"service":"billing","occurred_at":"2026-12-24T23:30:00Z"}`)},
		"no date":       {ID: loginID, Body: []byte(`{"version":1,"service":"billing","type":"auth.login"}`)},
		"no version":    {ID: loginID, Body: []byte(`{"service":"billing","type":"auth.login","occurred_at":"2026-12-24T23:30:00Z"}`)},
		"no service":    {ID: loginID, Body: []byte(`{"version":1,"type":"auth.login","occurred_at":"2026-12-24T23:30:00Z"}`)},
		"null":          {ID: loginID, Body: []byte("null")},
		"no identifier": {Body: []byte(loginEvent)},
		"random UUID":   {ID: "7d444840-9dc0-41d1-b245-5ffdce74fad2", Body: []byte(loginEvent)},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			store, broker := &trail{objects: map[string]string{}}, &confirmations{}

			err := auditlistener.Archive(store, broker, discard)(context.Background(), m)

			if !errors.Is(err, messaging.ErrRejected) {
				t.Errorf("Archive = %v, want ErrRejected", err)
			}
			if len(store.objects) != 0 || len(broker.sent) != 0 {
				t.Error("the message was stored or confirmed")
			}
		})
	}
}

func TestObjectKeyIsFoundFromTheIdentifierAlone(t *testing.T) {
	t.Parallel()

	got := auditlistener.ObjectKey(uuid.MustParse(loginID))

	if want := "events/2026-12-24/" + loginID + ".json"; got != want {
		t.Errorf("ObjectKey = %s, want %s (day in UTC)", got, want)
	}
}
