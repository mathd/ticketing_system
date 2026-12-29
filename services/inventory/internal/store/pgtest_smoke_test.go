//go:build smoke

package store

import (
	"context"
	"database/sql"
	"slices"
	"testing"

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
