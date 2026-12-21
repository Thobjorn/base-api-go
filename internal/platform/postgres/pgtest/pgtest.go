//go:build integration

// Package pgtest gives integration tests a real PostgreSQL database, with
// the schema built by the real migrations.
//
// Tests read the database URL from TEST_DATABASE_URL. An integration run
// without database fails instead of skipping: a green run must mean the
// tests ran.
package pgtest

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// EnvURL is the environment variable holding the test database URL.
const EnvURL = "TEST_DATABASE_URL"

// URL returns the test database URL.
func URL(t testing.TB) string {
	t.Helper()
	url := os.Getenv(EnvURL)
	if url == "" {
		t.Fatalf("%s is not set: integration tests need a PostgreSQL database", EnvURL)
	}
	return url
}

// Pool returns a pool on the test database, closed at the end of the test.
func Pool(t testing.TB) *pgxpool.Pool {
	t.Helper()
	cfg, err := pgxpool.ParseConfig(URL(t))
	if err != nil {
		t.Fatalf("parse %s: %v", EnvURL, err)
	}
	return open(t, cfg)
}

// Schema returns a pool working in a new schema where every migration has
// been applied. The schema is dropped at the end of the test: tests using it
// are isolated from each other and can run in parallel.
func Schema(t testing.TB) *pgxpool.Pool {
	t.Helper()
	admin := Pool(t)
	ctx := context.Background()

	name := "test_" + randomHex(t)
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+name); err != nil {
		t.Fatalf("create schema: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if _, err := admin.Exec(ctx, "DROP SCHEMA "+name+" CASCADE"); err != nil {
			t.Errorf("drop schema %s: %v", name, err)
		}
	})

	cfg, err := pgxpool.ParseConfig(URL(t))
	if err != nil {
		t.Fatalf("parse %s: %v", EnvURL, err)
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = name
	pool := open(t, cfg)
	migrate(t, pool)
	return pool
}

func open(t testing.TB, cfg *pgxpool.Config) *pgxpool.Pool {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("connect to the test database: %v", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		t.Fatalf("connect to the test database: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool
}

// migrate applies the up migrations of db/migrations in version order, each
// in its own transaction, like golang-migrate does.
func migrate(t testing.TB, pool *pgxpool.Pool) {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(repoRoot(t), "db", "migrations", "*.up.sql"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no migration found in db/migrations (err: %v)", err)
	}
	sort.Strings(files) // versions are timestamps: lexical order is version order

	ctx := context.Background()
	for _, file := range files {
		sql, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		err = pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, string(sql))
			return err
		})
		if err != nil {
			t.Fatalf("apply %s: %v", filepath.Base(file), err)
		}
	}
}

// repoRoot is the directory holding go.mod, found from this source file.
func repoRoot(t testing.TB) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("cannot locate pgtest source file")
	}
	for dir := filepath.Dir(file); ; dir = filepath.Dir(dir) {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		if parent := filepath.Dir(dir); parent == dir {
			t.Fatal("go.mod not found above pgtest")
		}
	}
}

func randomHex(t testing.TB) string {
	t.Helper()
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(b)
}
