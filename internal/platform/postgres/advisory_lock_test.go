//go:build integration

package postgres_test

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"testing"
	"time"

	"api/internal/platform/postgres"
	"api/internal/platform/postgres/pgtest"
)

// lockName is unique per test: advisory locks are shared by the whole
// database, including parallel test runs.
func lockName(t *testing.T) string {
	t.Helper()
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return t.Name() + "-" + hex.EncodeToString(b)
}

// instance stands for one replica of the API, with its own pool.
func instance(t *testing.T) *postgres.AdvisoryLocker {
	t.Helper()
	return postgres.NewAdvisoryLocker(pgtest.Pool(t))
}

func tryLock(t *testing.T, l *postgres.AdvisoryLocker, name string) (func(), bool) {
	t.Helper()
	unlock, ok, err := l.TryLock(context.Background(), name)
	if err != nil {
		t.Fatalf("TryLock(%q): %v", name, err)
	}
	return unlock, ok
}

func TestOnlyOneInstanceHoldsALockAtATime(t *testing.T) {
	t.Parallel()
	a, b := instance(t), instance(t)
	name := lockName(t)

	unlock, ok := tryLock(t, a, name)
	if !ok {
		t.Fatal("first instance did not get a free lock")
	}
	if _, ok := tryLock(t, b, name); ok {
		t.Fatal("second instance got a lock already held")
	}

	unlock()

	unlockB, ok := tryLock(t, b, name)
	if !ok {
		t.Fatal("second instance did not get the lock once released")
	}
	unlockB()
}

func TestTheHolderCannotTakeItsLockTwice(t *testing.T) {
	t.Parallel()
	a := instance(t)
	name := lockName(t)

	unlock, ok := tryLock(t, a, name)
	if !ok {
		t.Fatal("did not get a free lock")
	}
	defer unlock()

	// A new run of the same task on the same instance must be skipped too.
	if _, ok := tryLock(t, a, name); ok {
		t.Error("the same instance got a lock it already holds")
	}
}

func TestLocksWithDifferentNamesAreIndependent(t *testing.T) {
	t.Parallel()
	a, b := instance(t), instance(t)

	unlockA, okA := tryLock(t, a, lockName(t))
	unlockB, okB := tryLock(t, b, lockName(t))

	if !okA || !okB {
		t.Errorf("got locks %v and %v, want both", okA, okB)
	}
	if okA {
		unlockA()
	}
	if okB {
		unlockB()
	}
}

func TestLockIsReleasedWhenItsHolderDies(t *testing.T) {
	t.Parallel()
	a, b := instance(t), instance(t)
	name := lockName(t)
	unlockA, ok := tryLock(t, a, name)
	if !ok {
		t.Fatal("first instance did not get a free lock")
	}
	// The dead connection must still go back to the pool, or closing the
	// pool would wait for it forever.
	defer unlockA()

	// The holder disappears without unlocking (crash, network loss): its
	// database connection is terminated.
	admin := pgtest.Pool(t)
	var terminated bool
	err := admin.QueryRow(context.Background(),
		`SELECT pg_terminate_backend(pid) FROM pg_locks
		 WHERE locktype = 'advisory' AND granted
		   AND ((classid::bigint << 32) | objid::bigint) = hashtextextended($1, 0)`,
		name).Scan(&terminated)
	if err != nil || !terminated {
		t.Fatalf("terminate the holder: terminated %v, err %v", terminated, err)
	}

	// The server releases the lock once the backend has exited.
	deadline := time.Now().Add(5 * time.Second)
	for {
		unlock, ok := tryLock(t, b, name)
		if ok {
			unlock()
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the lock of a dead holder was never released")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestUnlockWorksAfterTheRunContextIsCanceled(t *testing.T) {
	t.Parallel()
	a, b := instance(t), instance(t)
	name := lockName(t)

	ctx, cancel := context.WithCancel(context.Background())
	unlock, ok, err := a.TryLock(ctx, name)
	if err != nil || !ok {
		t.Fatalf("TryLock = ok %v, err %v", ok, err)
	}
	cancel() // the run timed out or the API is shutting down

	unlock()

	unlockB, ok := tryLock(t, b, name)
	if !ok {
		t.Fatal("the lock was not released after a canceled run")
	}
	unlockB()
}
