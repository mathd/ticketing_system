// Package pgtest gives a test its own PostgreSQL schema (ADR-092).
//
// Only tests import it. The test binary must import the pgx driver
// (github.com/jackc/pgx/v5/stdlib); this module does not depend on it.
package pgtest

import (
	"context"
	"crypto/rand"
	"database/sql"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"
)

// A schema that cannot be created or dropped in this time is blocked by a lock.
const limit = 30 * time.Second

// Schema creates an empty schema in the database that the environment variable env
// names. It returns the URL of that database with the schema as the search path. The
// schema is dropped when the test ends. The test is skipped when env is not set.
func Schema(t testing.TB, env string) string {
	t.Helper()
	base := os.Getenv(env)
	if base == "" {
		t.Skipf("%s is not set", env)
	}
	scoped, err := url.Parse(base)
	if err != nil {
		t.Fatalf("%s is not a URL", env) // the error text holds the password
	}
	schema := "test_" + strings.ToLower(rand.Text())
	query := scoped.Query()
	query.Set("search_path", schema)
	scoped.RawQuery = query.Encode()

	admin, err := sql.Open("pgx", base)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = admin.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	if _, err := admin.ExecContext(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatalf("create the test schema: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), limit)
		defer cancel()
		if _, err := admin.ExecContext(ctx, "DROP SCHEMA "+schema+" CASCADE"); err != nil {
			t.Errorf("drop the test schema %s (is a transaction still open?): %v", schema, err)
		}
	})
	return scoped.String()
}

// Open returns a pool on a URL from Schema. The pool is closed when the test ends,
// before the schema is dropped.
func Open(t testing.TB, url string) *sql.DB {
	t.Helper()
	db, err := sql.Open("pgx", url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// Migrated returns a pool on a new schema, after migrate ran on it.
func Migrated(t testing.TB, ctx context.Context, env string, migrate func(context.Context, *sql.DB) error) *sql.DB {
	t.Helper()
	db := Open(t, Schema(t, env))
	if err := migrate(ctx, db); err != nil {
		t.Fatalf("migrate the test schema: %v", err)
	}
	return db
}
