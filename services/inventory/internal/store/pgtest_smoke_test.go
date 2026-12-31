//go:build smoke

package store

import (
	"context"
	"database/sql"
	"os"
	"slices"
	"testing"
	"time"

	"ticketing/shared/pgtest"
)

const testDatabase = "INVENTORY_MIGRATION_TEST_DATABASE_URL"

// ADR-092: the contract of ticketing/shared/pgtest against PostgreSQL. It is here
// because the shared module has no database driver.
func TestTestSchemasAreIsolatedAndDropped(t *testing.T) {
	admin := pgtest.Open(t, pgtest.Schema(t, testDatabase))
	var schemas [2]string
	t.Run("two open schemas", func(t *testing.T) {
		var dbs [2]*sql.DB
		for i := range dbs {
			dbs[i] = pgtest.Migrated(t, t.Context(), testDatabase, func(ctx context.Context, db *sql.DB) error {
				_, err := db.ExecContext(ctx, `CREATE TABLE marks(test int)`)
				return err
			})
			if _, err := dbs[i].ExecContext(t.Context(), `INSERT INTO marks VALUES($1)`, i); err != nil {
				t.Fatal(err)
			}
		}
		for i, db := range dbs {
			var rows, own int
			if err := db.QueryRowContext(t.Context(), `SELECT current_schema(), count(*), count(*) FILTER (WHERE test=$1) FROM marks`, i).
				Scan(&schemas[i], &rows, &own); err != nil {
				t.Fatal(err)
			}
			if rows != 1 || own != 1 {
				t.Errorf("schema %d has %d rows, %d of them its own; want only its own row", i, rows, own)
			}
		}
	})
	for _, schema := range schemas {
		var left bool
		if err := admin.QueryRowContext(t.Context(), `SELECT EXISTS(SELECT 1 FROM pg_namespace WHERE nspname=$1)`, schema).Scan(&left); err != nil {
			t.Fatal(err)
		}
		if schema == "" || schema == "public" || left {
			t.Errorf("schema %q: still there = %v, want a dropped schema of its own", schema, left)
		}
	}
}

// dropRecorder runs the cleanups when the test asks, and keeps the errors.
type dropRecorder struct {
	testing.TB
	cleanups []func()
	errors   int
}

func (r *dropRecorder) Cleanup(f func())      { r.cleanups = append(r.cleanups, f) }
func (r *dropRecorder) Errorf(string, ...any) { r.errors++ }

func TestATestSchemaThatCannotBeDroppedIsReported(t *testing.T) {
	r := &dropRecorder{TB: t}
	db := pgtest.Open(t, pgtest.Schema(r, testDatabase))
	if _, err := db.ExecContext(t.Context(), `DO $$ BEGIN EXECUTE 'DROP SCHEMA ' || current_schema(); END $$`); err != nil {
		t.Fatal(err)
	}
	for _, cleanup := range slices.Backward(r.cleanups) {
		cleanup()
	}
	if r.errors != 1 {
		t.Fatalf("reported errors = %d, want 1 for the failed drop", r.errors)
	}
}

// ADR-095: a cloned database must start migrated, have no rows or DDL from
// another fixture, and disappear after its last pool closes.
func TestClonedDatabaseIsolation(t *testing.T) {
	if os.Getenv(testDatabase+"_TEMPLATE") == "" {
		t.Skip("standalone schema run without a database template")
	}
	admin := pgtest.Open(t, os.Getenv(testDatabase))
	var names [2]string
	t.Run("live copies", func(t *testing.T) {
		for i := range names {
			db := pgtest.FromTemplate(t, t.Context(), testDatabase, Migrate)
			var rows int
			if err := db.QueryRowContext(t.Context(), "SELECT current_database(), count(*) FROM inventory_pools").Scan(&names[i], &rows); err != nil {
				t.Fatal(err)
			}
			if rows != 0 {
				t.Fatalf("copy %d already has %d pools", i, rows)
			}
			if _, err := db.ExecContext(t.Context(), "CREATE TABLE marks(id int)"); err != nil {
				t.Fatal(err)
			}
			provisioned(t, t.Context(), New(db, time.Minute), 2)
			other := pgtest.Open(t, pgtest.ReconnectURL(t, t.Context(), testDatabase, db))
			if err := other.QueryRowContext(t.Context(), "SELECT count(*) FROM inventory_pools").Scan(&rows); err != nil || rows != 1 {
				t.Fatalf("second connection sees %d pools, want one: %v", rows, err)
			}
		}
	})
	if names[0] == names[1] {
		t.Fatalf("fixtures shared database %q", names[0])
	}
	for _, name := range names {
		var left bool
		if err := admin.QueryRowContext(t.Context(), "SELECT EXISTS (SELECT FROM pg_database WHERE datname=$1)", name).Scan(&left); err != nil || left {
			t.Errorf("database %q remains after cleanup: %v, error %v", name, left, err)
		}
	}
}
