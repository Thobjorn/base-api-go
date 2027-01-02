//go:build integration

package sessionpg_test

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"api/internal/actor"
	"api/internal/audit"
	"api/internal/audit/auditlog"
	"api/internal/auth"
	"api/internal/auth/sessionpg"
	"api/internal/platform/outbox"
	"api/internal/platform/postgres"
	"api/internal/platform/postgres/pgtest"
)

func newKey(t *testing.T) []byte {
	t.Helper()
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	return key
}

func newStore(t *testing.T, db *pgxpool.Pool, key []byte) *sessionpg.Store {
	t.Helper()
	store, err := sessionpg.New(db, key)
	if err != nil {
		t.Fatalf("sessionpg.New: %v", err)
	}
	return store
}

// session is a realistic session; the time is truncated to the microsecond,
// the precision of PostgreSQL timestamps.
func session(expiresIn time.Duration) auth.Session {
	return auth.Session{
		Actor:        actor.Actor{ID: "user-1", Email: "ada@example.com", Name: "Ada Lovelace"},
		IDToken:      "id-token-secret-value",
		AccessToken:  "access-token-secret-value",
		RefreshToken: "refresh-token-secret-value",
		ExpiresAt:    time.Now().Add(expiresIn).Truncate(time.Microsecond),
	}
}

func create(t *testing.T, store *sessionpg.Store, s auth.Session) string {
	t.Helper()
	id, err := store.Create(context.Background(), s)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	return id
}

func assertNoSession(t *testing.T, store *sessionpg.Store, id string) {
	t.Helper()
	if _, ok, _ := store.Get(context.Background(), id); ok {
		t.Error("Get returned a session, want none")
	}
}

func TestCreatedSessionCanBeReadBack(t *testing.T) {
	t.Parallel()
	store := newStore(t, pgtest.Schema(t), newKey(t))
	want := session(time.Hour)

	got, ok, err := store.Get(context.Background(), create(t, store, want))

	if err != nil || !ok {
		t.Fatalf("Get = ok %v, err %v; want the session", ok, err)
	}
	if got.Actor != want.Actor || got.IDToken != want.IDToken ||
		got.AccessToken != want.AccessToken || got.RefreshToken != want.RefreshToken ||
		!got.ExpiresAt.Equal(want.ExpiresAt) {
		t.Errorf("Get = %+v, want %+v", got, want)
	}
}

func TestEverySessionGetsItsOwnIdentifier(t *testing.T) {
	t.Parallel()
	store := newStore(t, pgtest.Schema(t), newKey(t))

	first := create(t, store, session(time.Hour))
	second := create(t, store, session(time.Hour))

	if first == second {
		t.Error("two sessions share the same identifier")
	}
}

func TestUnknownSessionIsNotFound(t *testing.T) {
	t.Parallel()
	store := newStore(t, pgtest.Schema(t), newKey(t))

	_, ok, err := store.Get(context.Background(), "does-not-exist")

	if ok || err != nil {
		t.Errorf("Get = ok %v, err %v; want not found without error", ok, err)
	}
}

func TestExpiredSessionIsNeverReturned(t *testing.T) {
	t.Parallel()
	store := newStore(t, pgtest.Schema(t), newKey(t))

	assertNoSession(t, store, create(t, store, session(-time.Second)))
}

func TestDeletedSessionIsGone(t *testing.T) {
	t.Parallel()
	store := newStore(t, pgtest.Schema(t), newKey(t))
	id := create(t, store, session(time.Hour))

	if err := store.Delete(context.Background(), id); err != nil {
		t.Fatalf("Delete: %v", err)
	}

	assertNoSession(t, store, id)
}

func TestDeletingAnUnknownSessionSucceeds(t *testing.T) {
	t.Parallel()
	store := newStore(t, pgtest.Schema(t), newKey(t))

	// Logout must work even when the session is already gone.
	if err := store.Delete(context.Background(), "does-not-exist"); err != nil {
		t.Errorf("Delete = %v, want nil", err)
	}
}

func TestDatabaseNeverHoldsTheSessionIdentifierNorTheTokens(t *testing.T) {
	t.Parallel()
	db := pgtest.Schema(t)
	store := newStore(t, db, newKey(t))
	s := session(time.Hour)
	id := create(t, store, s)

	// Everything stored, as a database dump would show it: binary columns
	// appear in hexadecimal there, so secrets are looked for in both forms.
	var dump string
	err := db.QueryRow(context.Background(),
		`SELECT string_agg(t::text, '') FROM auth_sessions t`).Scan(&dump)
	if err != nil {
		t.Fatal(err)
	}
	for name, secret := range map[string]string{
		"session identifier": id,
		"ID token":           s.IDToken,
		"access token":       s.AccessToken,
		"refresh token":      s.RefreshToken,
		"email":              s.Actor.Email,
		"name":               s.Actor.Name,
	} {
		if strings.Contains(dump, secret) || strings.Contains(dump, hex.EncodeToString([]byte(secret))) {
			t.Errorf("the database holds the %s in clear", name)
		}
	}
}

func TestTamperedSessionIsRejected(t *testing.T) {
	t.Parallel()
	db := pgtest.Schema(t)
	store := newStore(t, db, newKey(t))
	id := create(t, store, session(time.Hour))

	// Flip one bit of the last byte of the encrypted data.
	_, err := db.Exec(context.Background(),
		`UPDATE auth_sessions SET data = set_byte(data, length(data) - 1, get_byte(data, length(data) - 1) # 1)`)
	if err != nil {
		t.Fatal(err)
	}

	assertNoSession(t, store, id)
}

func TestSessionMovedToAnotherRowIsRejected(t *testing.T) {
	t.Parallel()
	db := pgtest.Schema(t)
	store := newStore(t, db, newKey(t))
	victim := session(time.Hour)
	victim.Actor = actor.Actor{ID: "admin-1", Email: "admin@example.com", Name: "Admin"}
	create(t, store, victim)
	attackerID := create(t, store, session(time.Hour))

	// Someone with write access to the table copies the victim's encrypted
	// session into the attacker's row.
	_, err := db.Exec(context.Background(),
		`UPDATE auth_sessions SET data = (SELECT data FROM auth_sessions WHERE subject = 'admin-1')
		 WHERE subject = 'user-1'`)
	if err != nil {
		t.Fatal(err)
	}

	assertNoSession(t, store, attackerID)
}

func TestSessionsSurviveARestartWithTheSameKey(t *testing.T) {
	t.Parallel()
	db := pgtest.Schema(t)
	key := newKey(t)
	id := create(t, newStore(t, db, key), session(time.Hour))

	// A new instance (restart, other replica) with the same key.
	_, ok, err := newStore(t, db, key).Get(context.Background(), id)

	if err != nil || !ok {
		t.Errorf("Get after restart = ok %v, err %v; want the session", ok, err)
	}
}

func TestSessionsAreUnreadableWithAnotherKey(t *testing.T) {
	t.Parallel()
	db := pgtest.Schema(t)
	id := create(t, newStore(t, db, newKey(t)), session(time.Hour))

	assertNoSession(t, newStore(t, db, newKey(t)), id)
}

func TestDeleteExpiredRemovesOnlyExpiredSessions(t *testing.T) {
	t.Parallel()
	store := newStore(t, pgtest.Schema(t), newKey(t))
	create(t, store, session(-time.Minute))
	create(t, store, session(-time.Second))
	active := create(t, store, session(time.Hour))

	removed, err := store.DeleteExpired(context.Background())

	if err != nil {
		t.Fatalf("DeleteExpired: %v", err)
	}
	if removed != 2 {
		t.Errorf("removed %d sessions, want 2", removed)
	}
	if _, ok, err := store.Get(context.Background(), active); !ok || err != nil {
		t.Errorf("active session lost: ok %v, err %v", ok, err)
	}
}

func TestStoreRequiresAnAES256Key(t *testing.T) {
	t.Parallel()
	db := pgtest.Schema(t)

	for _, size := range []int{0, 16, 24, 31, 33, 64} {
		if _, err := sessionpg.New(db, make([]byte, size)); err == nil {
			t.Errorf("New accepted a %d-byte key, want only 32 bytes", size)
		}
	}
}

// --- Transactions --------------------------------------------------------

// failingLog stands for an audit log that cannot record.
type failingLog struct{}

var errAuditDown = errors.New("audit log unreachable")

func (failingLog) Record(context.Context, audit.Event) error { return errAuditDown }
func (f failingLog) WithDB(postgres.DB) auditlog.Log         { return f }

func countRows(t *testing.T, db *pgxpool.Pool, table string) int {
	t.Helper()
	var n int
	if err := db.QueryRow(context.Background(), `SELECT count(*) FROM `+table).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestSessionAndAuditEventAreCommittedTogether(t *testing.T) {
	t.Parallel()
	db := pgtest.Schema(t)
	store := newStore(t, db, newKey(t))
	transaction := store.Transaction(db, auditlog.NewOutbox(outbox.New(db), "api"))

	var id string
	err := transaction(context.Background(), func(sessions auth.SessionStore, log auth.AuditLog) error {
		var err error
		if id, err = sessions.Create(context.Background(), session(time.Hour)); err != nil {
			return err
		}
		return log.Record(context.Background(), audit.Event{Type: "auth.login", OccurredAt: time.Now(), ActorID: "user-1"})
	})

	if err != nil {
		t.Fatalf("transaction: %v", err)
	}
	if _, ok, err := store.Get(context.Background(), id); !ok || err != nil {
		t.Errorf("session not committed: ok %v, err %v", ok, err)
	}
	if n := countRows(t, db, "outbox"); n != 1 {
		t.Errorf("outbox holds %d events, want 1", n)
	}
}

func TestSessionIsNotCreatedWhenItsAuditEventCannotBeRecorded(t *testing.T) {
	t.Parallel()
	db := pgtest.Schema(t)
	store := newStore(t, db, newKey(t))
	transaction := store.Transaction(db, failingLog{})

	err := transaction(context.Background(), func(sessions auth.SessionStore, log auth.AuditLog) error {
		if _, err := sessions.Create(context.Background(), session(time.Hour)); err != nil {
			return err
		}
		return log.Record(context.Background(), audit.Event{Type: "auth.login"})
	})

	if !errors.Is(err, errAuditDown) {
		t.Fatalf("transaction error = %v, want the audit failure", err)
	}
	if n := countRows(t, db, "auth_sessions"); n != 0 {
		t.Errorf("auth_sessions holds %d sessions, want 0: a login cannot exist without its audit event", n)
	}
}

func TestSessionIsNotDeletedWhenItsAuditEventCannotBeRecorded(t *testing.T) {
	t.Parallel()
	db := pgtest.Schema(t)
	store := newStore(t, db, newKey(t))
	id := create(t, store, session(time.Hour))

	err := store.Transaction(db, failingLog{})(context.Background(), func(sessions auth.SessionStore, log auth.AuditLog) error {
		if err := sessions.Delete(context.Background(), id); err != nil {
			return err
		}
		return log.Record(context.Background(), audit.Event{Type: "auth.logout"})
	})

	if !errors.Is(err, errAuditDown) {
		t.Fatalf("transaction error = %v, want the audit failure", err)
	}
	if _, ok, err := store.Get(context.Background(), id); !ok || err != nil {
		t.Errorf("session deleted although its logout was not audited: ok %v, err %v", ok, err)
	}
}
