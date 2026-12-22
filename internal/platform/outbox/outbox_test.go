//go:build integration

package outbox_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"api/internal/platform/outbox"
	"api/internal/platform/postgres/pgtest"
)

type row struct {
	topic        string
	payload      []byte
	occurredAt   time.Time
	dispatchedAt *time.Time
	publishedAt  *time.Time
}

func readRow(t *testing.T, db *pgxpool.Pool, id uuid.UUID) (row, bool) {
	t.Helper()
	var r row
	err := db.QueryRow(context.Background(),
		`SELECT topic, payload, occurred_at, dispatched_at, published_at FROM outbox WHERE id = $1`, id).
		Scan(&r.topic, &r.payload, &r.occurredAt, &r.dispatchedAt, &r.publishedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return r, false
	}
	if err != nil {
		t.Fatal(err)
	}
	return r, true
}

func TestAppendedMessageWaitsToBePublished(t *testing.T) {
	t.Parallel()
	db := pgtest.Schema(t)
	at := time.Now().Truncate(time.Microsecond)

	id, err := outbox.New(db).Append(context.Background(), "test.created", map[string]string{"name": "ada"}, at)
	if err != nil {
		t.Fatalf("Append: %v", err)
	}

	r, found := readRow(t, db, id)
	if !found {
		t.Fatal("the message was not stored")
	}
	if r.topic != "test.created" || !r.occurredAt.Equal(at) {
		t.Errorf("stored %s at %v, want test.created at %v", r.topic, r.occurredAt, at)
	}
	var payload map[string]string
	if err := json.Unmarshal(r.payload, &payload); err != nil || payload["name"] != "ada" {
		t.Errorf("payload = %s, want the appended value as JSON", r.payload)
	}
	if r.dispatchedAt != nil || r.publishedAt != nil {
		t.Error("a new message is already marked as dispatched or published")
	}
}

func TestMessagesOfARolledBackTransactionAreDiscarded(t *testing.T) {
	t.Parallel()
	db := pgtest.Schema(t)
	store := outbox.New(db)
	var id uuid.UUID

	errAction := errors.New("the action failed")
	err := pgx.BeginFunc(context.Background(), db, func(tx pgx.Tx) error {
		var err error
		if id, err = store.WithDB(tx).Append(context.Background(), "test.created", "x", time.Now()); err != nil {
			return err
		}
		return errAction
	})

	if !errors.Is(err, errAction) {
		t.Fatalf("transaction error = %v, want the action error", err)
	}
	if _, found := readRow(t, db, id); found {
		t.Error("a message survived the rollback of its transaction")
	}
}

func TestMessageIdentifiersFollowTheirCreationOrder(t *testing.T) {
	t.Parallel()
	store := outbox.New(pgtest.Schema(t))

	var ids []uuid.UUID
	for range 50 {
		id, err := store.Append(context.Background(), "test.created", "x", time.Now())
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}

	// Ordered identifiers keep messages, and object names in storage, in
	// creation order.
	for i := 1; i < len(ids); i++ {
		if ids[i].String() <= ids[i-1].String() {
			t.Fatalf("identifier %d (%s) does not follow %s", i, ids[i], ids[i-1])
		}
	}
}

func TestPayloadMustBeSerializable(t *testing.T) {
	t.Parallel()
	store := outbox.New(pgtest.Schema(t))

	if _, err := store.Append(context.Background(), "test.created", make(chan int), time.Now()); err == nil {
		t.Error("Append accepted a payload that cannot be encoded as JSON")
	}
}
