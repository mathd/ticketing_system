//go:build smoke

package store

import (
	"context"
	"database/sql"
	"strings"
	"testing"

	"github.com/google/uuid"
)

// TKT-702, migration 0008: the provider key that each new payment operation stores. The database is
// the one of the 0006 test: migrationDB resets it, and no test of this package runs in parallel.

const migration0008Env = "PAYMENTS_MIGRATION_TEST_DATABASE_URL"

// bindBefore0008 inserts an operation with the column list of BindOperation in a build from before 0008.
func bindBefore0008(t *testing.T, db *sql.DB, ctx context.Context, org uuid.UUID, key string) {
	t.Helper()
	if _, err := db.ExecContext(ctx, `INSERT INTO payment_operations(organizer_id,idempotency_key,request_fingerprint,order_id,buyer_id,request_amount,request_currency,payment_method_ref,settlement_digest)
		VALUES($1,$2,'fingerprint',$3,$4,5600,'EUR','tok','digest')`, org, key, uuid.New(), uuid.New()); err != nil {
		t.Fatalf("bind %s: %v", key, err)
	}
}

func storedProviderKey(t *testing.T, db *sql.DB, ctx context.Context, org uuid.UUID, key string) sql.NullString {
	t.Helper()
	var stored sql.NullString
	if err := db.QueryRowContext(ctx, `SELECT provider_idempotency_key FROM payment_operations WHERE organizer_id=$1 AND idempotency_key=$2`, org, key).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	return stored
}

// NULL is the only sign that Stripe got the raw key. So the Up gives no value to an operation that
// exists, and none to one that an older build binds later.
func TestMigration0008LeavesOldOperationsWithoutAStoredKey(t *testing.T) {
	db, ctx := migrationDB(t, migration0008Env)
	if err := migrateUpTo(ctx, db, 7); err != nil {
		t.Fatalf("migrate to 0007: %v", err)
	}
	org := uuid.New()
	bindBefore0008(t, db, ctx, org, "bound-before-0008")
	if err := Migrate(ctx, db); err != nil {
		t.Fatalf("0008 must apply over existing operations: %v", err)
	}
	if got := storedProviderKey(t, db, ctx, org, "bound-before-0008"); got.Valid {
		t.Errorf("0008 gave the existing operation the key %q, want NULL", got.String)
	}

	var nullable string
	var columnDefault sql.NullString
	if err := db.QueryRowContext(ctx, `SELECT is_nullable,column_default FROM information_schema.columns
		WHERE table_schema=current_schema() AND table_name='payment_operations' AND column_name='provider_idempotency_key'`).Scan(&nullable, &columnDefault); err != nil {
		t.Fatal(err)
	}
	if nullable != "YES" || columnDefault.Valid {
		t.Errorf("column nullable = %s with default %q (set: %t), want YES with no default", nullable, columnDefault.String, columnDefault.Valid)
	}
	bindBefore0008(t, db, ctx, org, "bound-by-an-older-build")
	if got := storedProviderKey(t, db, ctx, org, "bound-by-an-older-build"); got.Valid {
		t.Errorf("an operation of an older build has the key %q, want NULL", got.String)
	}
}

// The stored key is the only record of what Stripe got. The Down refuses while one exists, for a
// resolved and for an unresolved operation, also when it commits while the Down waits.
func TestMigration0008DownRefusesOverAStoredKey(t *testing.T) {
	const stored = "psp-charge-v0:test-only-stored-key"
	for _, tc := range []struct {
		name       string
		status     sql.NullString
		concurrent bool
	}{
		{"resolved row", sql.NullString{String: "declined", Valid: true}, false},
		{"unresolved row", sql.NullString{}, false},
		// At 0008 and not at the newest schema: a newer Down takes the same lock first, and the test would see that one.
		{"resolved row, concurrent", sql.NullString{String: "declined", Valid: true}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, ctx := migrationDB(t, migration0008Env)
			var err error
			if tc.concurrent {
				err = migrateUpTo(ctx, db, 8)
			} else {
				err = Migrate(ctx, db)
			}
			if err != nil {
				t.Fatalf("migrate: %v", err)
			}
			org := uuid.New()
			writer, err := db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = writer.Rollback() }()
			if _, err := writer.ExecContext(ctx, `INSERT INTO payment_operations(organizer_id,idempotency_key,request_fingerprint,status,provider_idempotency_key)
				VALUES($1,'down-0008','fingerprint',$2,$3)`, org, tc.status, stored); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			down := func() { done <- migrateDownTo(ctx, db, 7) }
			if tc.concurrent {
				go down()
				waitForDownLock(t, ctx, db, done, "LOCK TABLE payment_operations IN ACCESS EXCLUSIVE MODE")
			}
			if err := writer.Commit(); err != nil {
				t.Fatal(err)
			}
			if !tc.concurrent {
				down()
			}
			if err := <-done; err == nil || !strings.Contains(err.Error(), "cannot roll back 0008") {
				t.Fatalf("0008 rolled back over a stored key (err=%v)", err)
			}
			if v := payments0007Version(t, ctx, db); v != 8 {
				t.Errorf("a refused Down left the schema at %d, want 8", v)
			}
			if got := storedProviderKey(t, db, ctx, org, "down-0008"); got.String != stored {
				t.Errorf("a refused Down left the key %q, want %q", got.String, stored)
			}

			if _, err := db.ExecContext(ctx, `UPDATE payment_operations SET provider_idempotency_key=NULL`); err != nil {
				t.Fatal(err)
			}
			if err := migrateDownTo(ctx, db, 7); err != nil {
				t.Fatalf("0008 down with no stored key: %v", err)
			}
			var exists bool
			if err := db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM information_schema.columns
				WHERE table_schema=current_schema() AND table_name='payment_operations' AND column_name='provider_idempotency_key')`).Scan(&exists); err != nil || exists {
				t.Fatalf("the Down left the column: exists=%t err=%v", exists, err)
			}
		})
	}
}
