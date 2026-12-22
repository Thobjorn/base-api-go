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

// --- Relay side ------------------------------------------------------------

func appendN(t *testing.T, store *outbox.Store, n int) []uuid.UUID {
	t.Helper()
	ids := make([]uuid.UUID, 0, n)
	base := time.Now().Add(-time.Hour)
	for i := range n {
		id, err := store.Append(context.Background(), "test.created", i, base.Add(time.Duration(i)*time.Second))
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	return ids
}

func claim(t *testing.T, store *outbox.Store, limit int, now time.Time, redispatchAfter time.Duration) []outbox.Message {
	t.Helper()
	msgs, err := store.Claim(context.Background(), limit, now, redispatchAfter)
	if err != nil {
		t.Fatalf("Claim: %v", err)
	}
	return msgs
}

func idsOf(msgs []outbox.Message) []uuid.UUID {
	ids := make([]uuid.UUID, len(msgs))
	for i, m := range msgs {
		ids[i] = m.ID
	}
	return ids
}

func TestClaimHandsOutPendingMessagesOldestFirst(t *testing.T) {
	t.Parallel()
	store := outbox.New(pgtest.Schema(t))
	ids := appendN(t, store, 5)

	msgs := claim(t, store, 3, time.Now(), time.Minute)

	if got := idsOf(msgs); len(got) != 3 || got[0] != ids[0] || got[1] != ids[1] || got[2] != ids[2] {
		t.Errorf("claimed %v, want the 3 oldest %v", got, ids[:3])
	}
	m := msgs[0]
	if m.Topic != "test.created" || string(m.Payload) != "0" || m.OccurredAt.IsZero() {
		t.Errorf("claimed message = %+v, want its topic, payload and time", m)
	}
}

func TestClaimedMessageWaitsForTheRedispatchDelay(t *testing.T) {
	t.Parallel()
	store := outbox.New(pgtest.Schema(t))
	ids := appendN(t, store, 1)
	now := time.Now()
	claim(t, store, 10, now, time.Minute)

	// Another relay run, or a relay on another instance, must not publish
	// it again while the first one may still be publishing it.
	if got := claim(t, store, 10, now.Add(30*time.Second), time.Minute); len(got) != 0 {
		t.Errorf("claimed %v again before the delay, want nothing", idsOf(got))
	}
	// A relay that crashed or failed leaves it unpublished: it is retried.
	if got := idsOf(claim(t, store, 10, now.Add(2*time.Minute), time.Minute)); len(got) != 1 || got[0] != ids[0] {
		t.Errorf("claimed %v after the delay, want %v", got, ids)
	}
}

func TestPublishedMessagesAreNeverClaimedAgain(t *testing.T) {
	t.Parallel()
	store := outbox.New(pgtest.Schema(t))
	ids := appendN(t, store, 3)
	now := time.Now()
	msgs := claim(t, store, 10, now, time.Minute)

	if err := store.MarkPublished(context.Background(), idsOf(msgs[:2]), now); err != nil {
		t.Fatalf("MarkPublished: %v", err)
	}

	if got := idsOf(claim(t, store, 10, now.Add(time.Hour), time.Minute)); len(got) != 1 || got[0] != ids[2] {
		t.Errorf("claimed %v, want only the unpublished %v", got, ids[2])
	}
}

// A relay stuck in the middle of a run (slow broker, paused pod) holds its
// rows: the other relays must carry on with the rest instead of waiting.
func TestClaimSkipsMessagesHeldByAnotherRelay(t *testing.T) {
	t.Parallel()
	db := pgtest.Schema(t)
	store := outbox.New(db)
	ids := appendN(t, store, 3)

	held, err := db.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = held.Rollback(context.Background()) })
	if _, err := held.Exec(t.Context(), `SELECT id FROM outbox WHERE id = $1 FOR UPDATE`, ids[0]); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	msgs, err := store.Claim(ctx, 10, time.Now(), time.Minute)
	if err != nil {
		t.Fatalf("Claim while a message is held: %v, want the other messages without waiting", err)
	}
	if got := idsOf(msgs); len(got) != 2 || got[0] != ids[1] || got[1] != ids[2] {
		t.Errorf("claimed %v, want the messages nobody holds %v", got, ids[1:])
	}
}

func TestConcurrentRelaysNeverClaimTheSameMessage(t *testing.T) {
	t.Parallel()
	db := pgtest.Schema(t)
	appendN(t, outbox.New(db), 200)

	// Two instances claiming at the same time.
	results := make(chan []uuid.UUID)
	for range 2 {
		go func() {
			store := outbox.New(db)
			var claimed []uuid.UUID
			for range 20 {
				msgs, err := store.Claim(context.Background(), 10, time.Now(), time.Hour)
				if err != nil {
					t.Error(err)
					break
				}
				claimed = append(claimed, idsOf(msgs)...)
			}
			results <- claimed
		}()
	}

	seen := map[uuid.UUID]bool{}
	for range 2 {
		for _, id := range <-results {
			if seen[id] {
				t.Fatalf("message %s claimed twice", id)
			}
			seen[id] = true
		}
	}
	if len(seen) != 200 {
		t.Errorf("%d messages claimed, want all 200", len(seen))
	}
}
