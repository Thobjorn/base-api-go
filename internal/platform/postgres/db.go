package postgres

import (
	"context"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// DB is what both a pool and a transaction offer. Stores take it, so that
// the caller decides whether their writes share a transaction:
//
//	pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
//		// sessions.WithDB(tx), outbox.WithDB(tx)... commit or roll back together
//	})
type DB interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// Beginner starts transactions: a pool, or a transaction (savepoint).
type Beginner interface {
	Begin(ctx context.Context) (pgx.Tx, error)
}
