//go:build smoke

package store

import (
	"context"
	"database/sql"
)

// migrateUpTo applies migrations up to and including version, and migrateDownTo rolls back
// to it. Both exist so a test can stand a database up at a PAST schema version, apply one
// migration to it, and observe what that migration did to data written under the old shape —
// which is the only way to test a migration rather than to test the schema it leaves behind.
// Inserting an old-shaped row into an already-migrated database proves nothing about the
// migration (TKT-257 ai-review).
func migrateUpTo(ctx context.Context, db *sql.DB, version int64) error {
	p, err := migrationProvider(db)
	if err != nil {
		return err
	}
	_, err = p.UpTo(ctx, version)
	return err
}

// migrateDownTo rolls back to version, running each Down in turn — including its guards.
func migrateDownTo(ctx context.Context, db *sql.DB, version int64) error {
	p, err := migrationProvider(db)
	if err != nil {
		return err
	}
	_, err = p.DownTo(ctx, version)
	return err
}
