package postgres

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// AdvisoryLocker implements periodic.Locker with PostgreSQL session-level
// advisory locks. The lock belongs to the connection holding it: if the
// instance crashes, the connection closes and the lock is released, so a
// task can never stay locked forever.
type AdvisoryLocker struct {
	db *pgxpool.Pool
}

// NewAdvisoryLocker builds a locker on top of the application pool.
func NewAdvisoryLocker(db *pgxpool.Pool) *AdvisoryLocker {
	return &AdvisoryLocker{db: db}
}

// TryLock takes the lock named name without waiting. The connection holding
// it is kept out of the pool until unlock is called.
func (l *AdvisoryLocker) TryLock(ctx context.Context, name string) (func(), bool, error) {
	conn, err := l.db.Acquire(ctx)
	if err != nil {
		return nil, false, fmt.Errorf("acquire connection: %w", err)
	}

	// hashtextextended turns the name into the 64-bit key advisory locks use.
	var ok bool
	err = conn.QueryRow(ctx, `SELECT pg_try_advisory_lock(hashtextextended($1, 0))`, name).Scan(&ok)
	if err != nil {
		conn.Release()
		return nil, false, fmt.Errorf("try advisory lock: %w", err)
	}
	if !ok {
		conn.Release()
		return nil, false, nil
	}

	unlock := func() {
		// Independent context: the run's context may already be cancelled.
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := conn.Exec(ctx, `SELECT pg_advisory_unlock(hashtextextended($1, 0))`, name); err != nil {
			// Never give a connection still holding the lock back to the
			// pool: closing it releases the lock, and the pool discards it.
			_ = conn.Conn().Close(ctx)
		}
		conn.Release()
	}
	return unlock, true, nil
}
