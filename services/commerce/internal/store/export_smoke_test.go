//go:build smoke

package store

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/google/uuid"
)

// Export the smoke helpers to external-package tests that need the real store without
// creating an import cycle through recovery.
var OutboxDBForTest = outboxDB
var SeedStuckForTest = seedStuck
var SeedCompletableForTest = seedCompletable
var SeedCompletedForTest = seedCompleted

// SeedZeroStuckForTest is seedZeroStuck for external-package tests (TKT-285).
var SeedZeroStuckForTest = seedZeroStuck

// SeedSwitchedExchangeForTest is a settled exchange whose tickets are switched and whose capacity is owed.
func SeedSwitchedExchangeForTest(t *testing.T, db *sql.DB, ctx context.Context) (org, id uuid.UUID) {
	t.Helper()
	now := time.Now()
	x := settledExchange(t, db, ctx, uuid.NewString(), func(s *exchangeSeed) { s.SwitchedAt = &now })
	return x.OrganizerID, x.ID
}
