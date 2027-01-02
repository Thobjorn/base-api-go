//go:build integration

package auditlog_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"api/internal/audit"
	"api/internal/audit/auditlog"
	"api/internal/platform/outbox"
	"api/internal/platform/postgres/pgtest"
)

func TestRecordedEventIsQueuedForTheAuditTrail(t *testing.T) {
	t.Parallel()
	db := pgtest.Schema(t)
	at := time.Date(2026, 12, 21, 22, 30, 0, 0, time.UTC)
	e := audit.Event{
		Type:       "auth.login",
		OccurredAt: at,
		ActorID:    "user-1",
		IP:         "198.51.100.7",
		RequestID:  "req-1",
		UserAgent:  "Firefox/140.0",
		Data:       map[string]string{"method": "oidc"},
	}

	if err := auditlog.NewOutbox(outbox.New(db), "billing").WithDB(db).Record(context.Background(), e); err != nil {
		t.Fatalf("Record: %v", err)
	}

	var topic string
	var payload []byte
	var occurredAt time.Time
	err := db.QueryRow(context.Background(),
		`SELECT topic, payload, occurred_at FROM outbox`).Scan(&topic, &payload, &occurredAt)
	if err != nil {
		t.Fatalf("no queued event: %v", err)
	}
	if topic != audit.Topic || !occurredAt.Equal(at) {
		t.Errorf("queued %s at %v, want %s at %v", topic, occurredAt, audit.Topic, at)
	}
	var got map[string]any
	if err := json.Unmarshal(payload, &got); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{
		"version":     1,
		"service":     "billing",
		"type":        "auth.login",
		"occurred_at": "2026-12-21T22:30:00Z",
		"actor_id":    "user-1",
		"ip":          "198.51.100.7",
		"request_id":  "req-1",
		"user_agent":  "Firefox/140.0",
		"data":        map[string]any{"method": "oidc"},
	}
	for k, v := range want {
		if b1, _ := json.Marshal(got[k]); string(b1) != mustJSON(t, v) {
			t.Errorf("payload %s = %v, want %v", k, got[k], v)
		}
	}
	if len(got) != len(want) {
		t.Errorf("payload has fields %v, want exactly %v", keys(got), keys(want))
	}
}

func TestDisabledAuditRecordsNothing(t *testing.T) {
	t.Parallel()
	db := pgtest.Schema(t)

	if err := auditlog.Discard.WithDB(db).Record(context.Background(), audit.Event{Type: "auth.login"}); err != nil {
		t.Fatalf("Record: %v", err)
	}

	var n int
	if err := db.QueryRow(context.Background(), `SELECT count(*) FROM outbox`).Scan(&n); err != nil || n != 0 {
		t.Errorf("outbox holds %d messages (err %v), want 0", n, err)
	}
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func keys(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
