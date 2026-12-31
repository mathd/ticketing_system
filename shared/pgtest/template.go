package pgtest

import (
	"context"
	"crypto/rand"
	"database/sql"
	"net/url"
	"os"
	"strings"
	"testing"
)

// FromTemplate gives each fixture a private copy of the service's fully
// migrated database. Only smoke.sh prepares templates. Standalone tests
// still work with just schema privileges (ADR-095).
func FromTemplate(t testing.TB, ctx context.Context, env string, migrate func(context.Context, *sql.DB) error) *sql.DB {
	t.Helper()
	template := os.Getenv(env + "_TEMPLATE")
	if template == "" {
		return Migrated(t, ctx, env, migrate)
	}
	switch template {
	case "inventory", "access", "catalog":
	default:
		t.Fatalf("invalid database template for %s", env)
	}
	base := os.Getenv(env)
	u, err := url.Parse(base)
	if err != nil || u.Host == "" {
		t.Fatalf("missing or invalid %s for database template", env)
	}
	admin := Open(t, base)
	name := "test_" + strings.ToLower(rand.Text())
	createCtx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	if _, err := admin.ExecContext(createCtx, "CREATE DATABASE "+name+" TEMPLATE "+template); err != nil {
		t.Fatalf("clone %s template: %v", template, err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), limit)
		defer cancel()
		// No FORCE: a pool left open must fail the test.
		if _, err := admin.ExecContext(ctx, "DROP DATABASE "+name); err != nil {
			t.Errorf("drop test database %s: %v", name, err)
		}
	})
	u.Path = "/" + name
	q := u.Query()
	q.Set("search_path", "fixture")
	u.RawQuery = q.Encode()
	return Open(t, u.String())
}

// ReconnectURL locates the same fixture for a second pool in either mode.
func ReconnectURL(t testing.TB, ctx context.Context, env string, db *sql.DB) string {
	t.Helper()
	u, err := url.Parse(os.Getenv(env))
	if err != nil {
		t.Fatalf("invalid %s", env)
	}
	var database, schema string
	if err := db.QueryRowContext(ctx, "SELECT current_database(), current_schema()").Scan(&database, &schema); err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + database
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()
	return u.String()
}
