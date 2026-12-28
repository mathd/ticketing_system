//go:build smoke

package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	_ "github.com/jackc/pgx/v5/stdlib"
)

// These tests assert ADR-016 §Decisions 1-3. Every one of them fails on the pre-slice-3
// code, where nothing re-drove a stuck order at all.

// seedStuck parks an order in a recoverable state, old enough to clear the in-flight
// grace period.
func seedStuck(t *testing.T, status string) StuckOrder {
	t.Helper()
	db, ctx := outboxDB(t)
	c, _ := seedCompletable(t, db, ctx, "recovery-"+uuid.New().String())
	if _, err := db.ExecContext(ctx, `UPDATE reservations SET status='finalizing' WHERE id=$1`, c.ReservationID); err != nil {
		t.Fatal(err)
	}
	// updated_at back-dated past the grace period: a fresh order belongs to its own
	// in-flight request, not to recovery.
	if _, err := db.ExecContext(ctx, `UPDATE orders SET status=$2,updated_at=now()-interval '10 minutes' WHERE id=$1`, c.OrderID, status); err != nil {
		t.Fatal(err)
	}
	var holdID uuid.UUID
	if err := db.QueryRowContext(ctx, `SELECT hold_id FROM reservations WHERE id=$1`, c.ReservationID).Scan(&holdID); err != nil {
		t.Fatal(err)
	}
	return StuckOrder{
		OrderID: c.OrderID, ReservationID: c.ReservationID, OrganizerID: c.OrganizerID,
		HoldID: holdID, BuyerID: c.BuyerID, SlotID: c.SlotID, TicketTypeID: c.TicketTypeID,
		Quantity: c.Quantity, Status: status,
	}
}

// The core slice-3 invariant: a parked order is visible to the runner. Before this,
// nothing ever looked.
func TestStuckOrdersAreClaimable(t *testing.T) {
	db, ctx := outboxDB(t)
	for _, status := range []string{"created", "confirmation_pending"} {
		s := seedStuck(t, status)
		claimed, err := ClaimStuckOrders(ctx, db, 50, time.Minute)
		if err != nil {
			t.Fatalf("claim stuck orders: %v", err)
		}
		var found bool
		for _, c := range claimed {
			if c.OrderID == s.OrderID {
				found = true
				if c.Status != status {
					t.Fatalf("claimed status = %q, want %q", c.Status, status)
				}
				if c.OrganizerID != s.OrganizerID || c.HoldID != s.HoldID {
					t.Fatal("claimed order must carry the reservation identifiers the re-drive needs")
				}
				if c.IdempotencyKey == "" {
					t.Fatal("claimed order must carry its idempotency key: it is the payments lookup key")
				}
				if c.ClaimID == uuid.Nil {
					t.Fatal("claimed order must carry a claim id")
				}
			}
		}
		if !found {
			t.Fatalf("a stuck %s order must be claimable", status)
		}
	}
}

// payment_unknown is claimable since TKT-115: the runner resolves it against real PSP
// status (GET /internal/psp/status), so claiming it no longer invites the unfounded
// inference ADR-016 §Decision 2 forbids — the resolution IS durable provider evidence.
func TestPaymentUnknownIsClaimable(t *testing.T) {
	db, ctx := outboxDB(t)
	s := seedStuck(t, "payment_unknown")
	claimed, err := ClaimStuckOrders(ctx, db, 50, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range claimed {
		if c.OrderID == s.OrderID {
			return
		}
	}
	t.Fatal("payment_unknown must be claimable: TKT-115 resolves it via PSP status")
}

// reconciliation_required splits in two since TKT-115: an UNPARKED row is queued for
// compensation and claimable; a PARKED one still awaits a human and never is.
func TestReconciliationRequiredClaimabilityFollowsParking(t *testing.T) {
	db, ctx := outboxDB(t)
	actionable := seedStuck(t, "reconciliation_required")
	parked := seedStuck(t, "reconciliation_required")
	if _, err := db.ExecContext(ctx, `UPDATE orders SET recovery_parked_at=now() WHERE id=$1`, parked.OrderID); err != nil {
		t.Fatal(err)
	}
	claimed, err := ClaimStuckOrders(ctx, db, 50, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	var sawActionable bool
	for _, c := range claimed {
		if c.OrderID == parked.OrderID {
			t.Fatal("a parked reconciliation_required order must never be claimed")
		}
		if c.OrderID == actionable.OrderID {
			sawActionable = true
		}
	}
	if !sawActionable {
		t.Fatal("an unparked reconciliation_required order must be claimable: TKT-115 refunds it via the PSP port")
	}
}

// An order still being driven by its own request must not be re-driven underneath it.
func TestInFlightOrderIsNotClaimed(t *testing.T) {
	db, ctx := outboxDB(t)
	c, _ := seedCompletable(t, db, ctx, "recovery-inflight-"+uuid.New().String())
	// Fresh updated_at: this order belongs to a live checkout.
	if _, err := db.ExecContext(ctx, `UPDATE orders SET status='created',updated_at=now() WHERE id=$1`, c.OrderID); err != nil {
		t.Fatal(err)
	}
	claimed, err := ClaimStuckOrders(ctx, db, 50, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	for _, x := range claimed {
		if x.OrderID == c.OrderID {
			t.Fatal("an order updated seconds ago is in flight; recovery must not race its own coordinator")
		}
	}
}

// The claim token protects the same way it does in the outbox: a claimant whose lease
// lapsed mid-drive must not disturb its successor.
func TestStaleRecoveryClaimantCannotDisturbSuccessor(t *testing.T) {
	db, ctx := outboxDB(t)
	s := seedStuck(t, "confirmation_pending")

	d1 := claimStuckOne(t, s.OrderID)
	if _, err := db.ExecContext(ctx, `UPDATE orders SET recovery_lease_until=now()-interval '1 second' WHERE id=$1`, s.OrderID); err != nil {
		t.Fatal(err)
	}
	d2 := claimStuckOne(t, s.OrderID)
	if d1.ClaimID == d2.ClaimID {
		t.Fatal("re-claim must carry a distinct claim id")
	}

	// The stale claimant's release must not clear the live claim, and must say it matched nothing.
	if parked, err := ReleaseStuckOrder(ctx, db, s.OrderID, d1.ClaimID, errors.New("stale")); parked || !errors.Is(err, ErrRecoveryConflict) {
		t.Fatalf("stale claimant's release: parked=%t err=%v, want false and ErrRecoveryConflict", parked, err)
	}
	var claim uuid.NullUUID
	if err := db.QueryRowContext(ctx, `SELECT recovery_claim_id FROM orders WHERE id=$1`, s.OrderID).Scan(&claim); err != nil {
		t.Fatal(err)
	}
	if !claim.Valid || claim.UUID != d2.ClaimID {
		t.Fatalf("stale claimant cleared the live claim: got %v want %s", claim, d2.ClaimID)
	}
	// Nor may it park the order.
	if err := ParkForReconciliation(ctx, db, s.OrderID, d1.ClaimID, "stale"); !errors.Is(err, ErrRecoveryConflict) {
		t.Fatalf("stale claimant parked a row it no longer holds: err=%v", err)
	}
}

// recoveryState reads every column the claim fence and the parking decision touch, as text, so
// two reads compare exactly, microseconds included. A release or abandon that reached the
// successor's row would change at least one of them.
func recoveryState(t *testing.T, db *sql.DB, ctx context.Context, orderID uuid.UUID) string {
	t.Helper()
	var state string
	if err := db.QueryRowContext(ctx, `
		SELECT concat_ws('|',
		       coalesce(recovery_claim_id::text,'-'), coalesce(recovery_lease_until::text,'-'),
		       recovery_attempts::text, recovery_next_attempt_at::text,
		       coalesce(recovery_parked_at::text,'-'), coalesce(recovery_last_error,'-'),
		       status, updated_at::text)
		FROM orders WHERE id=$1`, orderID).Scan(&state); err != nil {
		t.Fatal(err)
	}
	return state
}

// setRecoveryAttempts places a row at an attempt count directly, so a test starts at the
// parking boundary instead of driving there.
func setRecoveryAttempts(t *testing.T, db *sql.DB, ctx context.Context, orderID uuid.UUID, n int) {
	t.Helper()
	if _, err := db.ExecContext(ctx, `UPDATE orders SET recovery_attempts=$2 WHERE id=$1`, orderID, n); err != nil {
		t.Fatal(err)
	}
}

// expireLease lapses the current claim's lease, as a claimant that stalls mid-drive would. The
// next ClaimStuckOrders then hands the row to a successor.
func expireLease(t *testing.T, db *sql.DB, ctx context.Context, orderID uuid.UUID) {
	t.Helper()
	if _, err := db.ExecContext(ctx, `UPDATE orders SET recovery_lease_until=now()-interval '1 second' WHERE id=$1`, orderID); err != nil {
		t.Fatal(err)
	}
}

// TKT-322. A stale claimant's release lands on the parking boundary, where a release that ignored
// the claim would charge the successor's row and park it. The release must refuse, and the
// successor's row must stay exactly as the successor left it.
func TestStaleReleaseAtTheBoundaryLeavesTheSuccessorUntouched(t *testing.T) {
	db, ctx := outboxDB(t)
	s := seedStuck(t, "confirmation_pending")
	setRecoveryAttempts(t, db, ctx, s.OrderID, MaxRecoveryAttempts-1)

	stale := claimStuckOne(t, s.OrderID)
	expireLease(t, db, ctx, s.OrderID)
	live := claimStuckOne(t, s.OrderID)
	if stale.ClaimID == live.ClaimID {
		t.Fatal("re-claim must carry a distinct claim id")
	}
	before := recoveryState(t, db, ctx, s.OrderID)

	parked, err := ReleaseStuckOrder(ctx, db, s.OrderID, stale.ClaimID, errors.New("stale"))
	if parked || !errors.Is(err, ErrRecoveryConflict) {
		t.Fatalf("stale release: parked=%t err=%v, want false and ErrRecoveryConflict", parked, err)
	}
	if after := recoveryState(t, db, ctx, s.OrderID); after != before {
		t.Fatalf("stale release changed the successor's row:\n before %s\n after  %s", before, after)
	}
}

// TKT-322. An abandon has no attempt to charge, so the claim predicate is its only protection, and
// the successor's row is where a missing predicate would show. A stale abandon must report that it
// matched nothing. The live claimant's abandon still succeeds and releases the row.
func TestStaleAbandonReportsConflictAndLeavesTheSuccessorClaimed(t *testing.T) {
	db, ctx := outboxDB(t)
	s := seedStuck(t, "created")

	stale := claimStuckOne(t, s.OrderID)
	expireLease(t, db, ctx, s.OrderID)
	live := claimStuckOne(t, s.OrderID)
	if stale.ClaimID == live.ClaimID {
		t.Fatal("re-claim must carry a distinct claim id")
	}
	before := recoveryState(t, db, ctx, s.OrderID)

	if err := AbandonRecoveryClaim(ctx, db, s.OrderID, stale.ClaimID); !errors.Is(err, ErrRecoveryConflict) {
		t.Fatalf("stale abandon: err=%v, want ErrRecoveryConflict", err)
	}
	if after := recoveryState(t, db, ctx, s.OrderID); after != before {
		t.Fatalf("stale abandon changed the successor's row:\n before %s\n after  %s", before, after)
	}
	if err := AbandonRecoveryClaim(ctx, db, s.OrderID, live.ClaimID); err != nil {
		t.Fatalf("live abandon: %v", err)
	}
	var claim sql.NullString
	if err := db.QueryRowContext(ctx, `SELECT recovery_claim_id::text FROM orders WHERE id=$1`, s.OrderID).Scan(&claim); err != nil {
		t.Fatal(err)
	}
	if claim.Valid {
		t.Fatalf("live abandon left claim %s on the row", claim.String)
	}
}

// TKT-322. A failed write is not a supersession. database/sql refuses a call whose context is
// already cancelled before it reaches the server, so the release must return that failure.
// Reporting it as ErrRecoveryConflict would tell an operator the row belongs to a successor.
func TestReleaseFailureIsNotReportedAsSupersession(t *testing.T) {
	db, ctx := outboxDB(t)
	s := claimStuckOne(t, seedStuck(t, "created").OrderID)
	before := recoveryState(t, db, ctx, s.OrderID)

	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	parked, err := ReleaseStuckOrder(cancelled, db, s.OrderID, s.ClaimID, errors.New("downstream down"))
	if err == nil || errors.Is(err, ErrRecoveryConflict) || parked {
		t.Fatalf("release with a cancelled context: parked=%t err=%v, want a failure that is not a conflict", parked, err)
	}
	if after := recoveryState(t, db, ctx, s.OrderID); after != before {
		t.Fatalf("a failed release changed the row:\n before %s\n after  %s", before, after)
	}
}

// An unrecoverable order must not starve the rest: claiming is oldest-first.
func TestExhaustedRecoveryParksAndStopsBlocking(t *testing.T) {
	db, ctx := outboxDB(t)
	poison := seedStuck(t, "confirmation_pending")

	var failures int
	for range MaxRecoveryAttempts + 1 {
		claimed, err := ClaimStuckOrders(ctx, db, 50, time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range claimed {
			if c.OrderID != poison.OrderID {
				continue
			}
			failures++
			reported, err := ReleaseStuckOrder(ctx, db, c.OrderID, c.ClaimID, errors.New("inventory down"))
			if err != nil {
				t.Fatal(err)
			}
			// Only the failure that reaches the budget may report parking.
			if want := failures >= MaxRecoveryAttempts; reported != want {
				t.Fatalf("failure %d: release reported parked=%t, want %t", failures, reported, want)
			}
		}
		if _, err := db.ExecContext(ctx, `UPDATE orders SET recovery_next_attempt_at=now() WHERE id=$1 AND recovery_parked_at IS NULL`, poison.OrderID); err != nil {
			t.Fatal(err)
		}
	}

	var parked *time.Time
	if err := db.QueryRowContext(ctx, `SELECT recovery_parked_at FROM orders WHERE id=$1`, poison.OrderID).Scan(&parked); err != nil {
		t.Fatal(err)
	}
	if parked == nil {
		t.Fatalf("an order failing %d times must be parked, not retried forever", MaxRecoveryAttempts)
	}

	fresh := seedStuck(t, "confirmation_pending")
	claimed, err := ClaimStuckOrders(ctx, db, 50, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	var sawFresh, sawPoison bool
	for _, c := range claimed {
		if c.OrderID == fresh.OrderID {
			sawFresh = true
		}
		if c.OrderID == poison.OrderID {
			sawPoison = true
		}
	}
	if !sawFresh {
		t.Fatal("a newer stuck order must be claimable while an older parked one exists")
	}
	if sawPoison {
		t.Fatal("a parked order must never be claimed again")
	}
}

// The releasable-outcome guard is the teeth of ADR-016 §Decision 2: a transport failure
// never becomes evidence of no side effect.
//
// Asserted at the Go layer specifically, not just "the write fails": the DB CHECK also
// rejects these values, so a test that only checked err != nil would pass with the Go
// guard deleted. (It did — caught by mutation.) The two layers are deliberate defence in
// depth, but this test names which one it is testing: the store must refuse before it
// reaches PostgreSQL, so callers get "does not prove absence of a side effect" rather
// than a constraint violation, and so `""` is rejected rather than written as NULL.
func TestOnlyProvenOutcomesAreRecordable(t *testing.T) {
	db, ctx := outboxDB(t)
	s := claimStuckOne(t, seedStuck(t, "created").OrderID)
	for _, bad := range []string{"unknown", "captured", "network_error", ""} {
		err := RecordTerminalOutcome(ctx, db, s.OrderID, s.ClaimID, bad)
		if err == nil {
			t.Fatalf("outcome %q does not prove absence of a side effect and must be rejected", bad)
		}
		// The Go guard's message, not PostgreSQL's constraint error.
		if !strings.Contains(err.Error(), "does not prove absence of a side effect") {
			t.Fatalf("outcome %q must be refused by the store guard before reaching the database; got %v", bad, err)
		}
	}
	for _, good := range []string{"declined", "timeout", "not_attempted", "no_side_effect", "invalid_instrument"} {
		s2 := claimStuckOne(t, seedStuck(t, "created").OrderID)
		if err := RecordTerminalOutcome(ctx, db, s2.OrderID, s2.ClaimID, good); err != nil {
			t.Fatalf("outcome %q must be recordable: %v", good, err)
		}
		var got string
		if err := db.QueryRowContext(ctx, `SELECT terminal_outcome FROM orders WHERE id=$1`, s2.OrderID).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != good {
			t.Fatalf("recorded outcome = %q, want %q", got, good)
		}
	}
}

// A runner whose lease lapsed must not overwrite the decision of the successor that
// superseded it. Without the claim fence the stale runner's outcome — computed from a
// lookup that is now minutes old — silently lands on a row someone else owns.
func TestStaleClaimantCannotRecordAnOutcome(t *testing.T) {
	db, ctx := outboxDB(t)
	seeded := seedStuck(t, "created")
	stale := claimStuckOne(t, seeded.OrderID)

	// The lease lapses and a successor claims the row.
	if _, err := db.ExecContext(ctx, `UPDATE orders SET recovery_lease_until=now()-interval '1 minute',updated_at=now()-interval '10 minutes' WHERE id=$1`, seeded.OrderID); err != nil {
		t.Fatal(err)
	}
	successor := claimStuckOne(t, seeded.OrderID)
	if successor.ClaimID == stale.ClaimID {
		t.Fatal("successor must hold a different claim token")
	}

	if err := RecordTerminalOutcome(ctx, db, stale.OrderID, stale.ClaimID, "declined"); !errors.Is(err, ErrRecoveryConflict) {
		t.Fatalf("stale claimant recorded an outcome: err = %v, want ErrRecoveryConflict", err)
	}
	var outcome sql.NullString
	var status string
	if err := db.QueryRowContext(ctx, `SELECT terminal_outcome,status FROM orders WHERE id=$1`, seeded.OrderID).Scan(&outcome, &status); err != nil {
		t.Fatal(err)
	}
	if outcome.Valid {
		t.Errorf("stale claimant wrote outcome %q", outcome.String)
	}
	if status != "created" {
		t.Errorf("stale claimant moved status to %q; want it untouched at created", status)
	}
}

// A no-op UPDATE must not read as success. If the row moved on — completed by a replay,
// already carrying an outcome — the caller must NOT go on to release the seat believing
// its outcome is durable.
func TestOutcomeWriteThatChangesNothingIsAConflict(t *testing.T) {
	db, ctx := outboxDB(t)
	s := claimStuckOne(t, seedStuck(t, "created").OrderID)

	if err := RecordTerminalOutcome(ctx, db, s.OrderID, s.ClaimID, "declined"); err != nil {
		t.Fatal(err)
	}
	// Second write: terminal_outcome is no longer NULL, so the predicate matches nothing.
	if err := RecordTerminalOutcome(ctx, db, s.OrderID, s.ClaimID, "timeout"); !errors.Is(err, ErrRecoveryConflict) {
		t.Fatalf("re-recording over an existing outcome: err = %v, want ErrRecoveryConflict", err)
	}
	var got string
	if err := db.QueryRowContext(ctx, `SELECT terminal_outcome FROM orders WHERE id=$1`, s.OrderID).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if got != "declined" {
		t.Errorf("outcome = %q; the first proven answer must stand", got)
	}
}

// TKT-300: the claim is not an attempt. This replaces TestAbandonRefundsTheClaimAttempt,
// which asserted the opposite — that a claim charges up front and an abandon gives it back.
// Both properties cannot hold, and this is the one the ticket requires: a crash or a
// rolling restart between claiming and driving must leave the retry budget untouched.
func TestClaimingChargesNoAttemptAndAbandoningRefundsNothing(t *testing.T) {
	db, ctx := outboxDB(t)
	seeded := seedStuck(t, "created")

	claimed := claimStuckOne(t, seeded.OrderID)
	var afterClaim int
	if err := db.QueryRowContext(ctx, `SELECT recovery_attempts FROM orders WHERE id=$1`, seeded.OrderID).Scan(&afterClaim); err != nil {
		t.Fatal(err)
	}
	if afterClaim != 0 {
		t.Fatalf("claiming charged %d attempts, want 0: a claim is not an attempt", afterClaim)
	}

	if err := AbandonRecoveryClaim(ctx, db, claimed.OrderID, claimed.ClaimID); err != nil {
		t.Fatal(err)
	}
	var afterAbandon int
	var lease sql.NullTime
	if err := db.QueryRowContext(ctx, `SELECT recovery_attempts,recovery_lease_until FROM orders WHERE id=$1`, seeded.OrderID).Scan(&afterAbandon, &lease); err != nil {
		t.Fatal(err)
	}
	// Not merely "still 0": the old shape's GREATEST(attempts-1,0) would also read 0 here,
	// so this direction alone cannot tell the two designs apart. The claim assertion above
	// is what does. What this adds is that the abandon does not go NEGATIVE-by-clamping on
	// a row that has already made real attempts, which is the case the next test covers.
	if afterAbandon != 0 {
		t.Errorf("recovery_attempts = %d after abandoning an undriven claim, want 0", afterAbandon)
	}
	if lease.Valid {
		t.Error("abandoning must drop the lease so the next pass can claim immediately")
	}
}

// The undriven hand-back must not give back an attempt that a DRIVEN pass paid for. Under
// the old claim-time accounting this was a refund, and refunding here after a real failure
// would hand a persistently failing order extra budget on every interrupted deploy.
func TestAbandoningAfterARealFailureDoesNotGiveBackTheFailedAttempt(t *testing.T) {
	db, ctx := outboxDB(t)
	seeded := seedStuck(t, "created")

	// One real driven failure.
	first := claimStuckOne(t, seeded.OrderID)
	if parked, err := ReleaseStuckOrder(ctx, db, first.OrderID, first.ClaimID, errors.New("downstream down")); err != nil || parked {
		t.Fatalf("first driven failure: parked=%t err=%v, want not parked and no error", parked, err)
	}
	var charged int
	if err := db.QueryRowContext(ctx, `SELECT recovery_attempts FROM orders WHERE id=$1`, seeded.OrderID).Scan(&charged); err != nil {
		t.Fatal(err)
	}
	if charged != 1 {
		t.Fatalf("a driven failure charged %d attempts, want 1", charged)
	}

	// Now a pass claims it and is interrupted before driving.
	if _, err := db.ExecContext(ctx, `UPDATE orders SET recovery_next_attempt_at=now()-interval '1 minute' WHERE id=$1`, seeded.OrderID); err != nil {
		t.Fatal(err)
	}
	second := claimStuckOne(t, seeded.OrderID)
	if err := AbandonRecoveryClaim(ctx, db, second.OrderID, second.ClaimID); err != nil {
		t.Fatal(err)
	}
	var afterAbandon int
	if err := db.QueryRowContext(ctx, `SELECT recovery_attempts FROM orders WHERE id=$1`, seeded.OrderID).Scan(&afterAbandon); err != nil {
		t.Fatal(err)
	}
	if afterAbandon != 1 {
		t.Errorf("recovery_attempts = %d after an undriven abandon following one real failure, want 1: "+
			"the undriven hand-back must not refund an attempt that was actually made", afterAbandon)
	}
}

// The parking boundary, pinned FROM BOTH SIDES. Moving the charge from claim to release
// changes when the counter advances, so "unchanged in terms of real driven failures" is a
// claim about an exact boundary and is asserted as one. N comes from the constant, never
// from observing what the code did.
func TestParkingBoundaryIsExactlyMaxRecoveryAttemptsDrivenFailures(t *testing.T) {
	db, ctx := outboxDB(t)
	seeded := seedStuck(t, "created")

	// fail drives one failure and returns what the release reported about parking.
	fail := func() bool {
		if _, err := db.ExecContext(ctx, `UPDATE orders SET recovery_next_attempt_at=now()-interval '1 minute' WHERE id=$1`, seeded.OrderID); err != nil {
			t.Fatal(err)
		}
		c := claimStuckOne(t, seeded.OrderID)
		reported, err := ReleaseStuckOrder(ctx, db, c.OrderID, c.ClaimID, errors.New("downstream down"))
		if err != nil {
			t.Fatal(err)
		}
		return reported
	}
	parked := func() bool {
		var at sql.NullTime
		if err := db.QueryRowContext(ctx, `SELECT recovery_parked_at FROM orders WHERE id=$1`, seeded.OrderID).Scan(&at); err != nil {
			t.Fatal(err)
		}
		return at.Valid
	}

	for i := 1; i < MaxRecoveryAttempts; i++ {
		if fail() {
			t.Fatalf("release reported parked after %d driven failures, want park only at %d", i, MaxRecoveryAttempts)
		}
		if parked() {
			t.Fatalf("parked after %d driven failures, want park only at %d", i, MaxRecoveryAttempts)
		}
	}
	if !fail() {
		t.Fatalf("release reported not parked after %d driven failures, want parked", MaxRecoveryAttempts)
	}
	if !parked() {
		t.Fatalf("not parked after %d driven failures, want parked", MaxRecoveryAttempts)
	}
}

// Releasing must be restartable: the outcome is recorded BEFORE the release, so a crash
// in between leaves the next pass able to finish rather than guess.
func TestRecordedOutcomeSurvivesForTheNextPass(t *testing.T) {
	db, ctx := outboxDB(t)
	seeded := seedStuck(t, "created")
	// Claim it: the outcome write is fenced on the claim token, exactly as the runner
	// does it. Hand-filling a StuckOrder here would skip the fence under test.
	s := claimStuckOne(t, seeded.OrderID)
	if err := RecordTerminalOutcome(ctx, db, s.OrderID, s.ClaimID, "declined"); err != nil {
		t.Fatal(err)
	}
	// The transition must be the CODE's, not the test's. This assertion is the whole
	// point: an earlier version wrote only terminal_outcome and left the row `created`,
	// and this test passed anyway because it set release_pending itself — proving the
	// state existed rather than that anything produced it.
	var status string
	if err := db.QueryRowContext(ctx, `SELECT status FROM orders WHERE id=$1`, s.OrderID).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != "release_pending" {
		t.Fatalf("RecordTerminalOutcome left status %q; want release_pending — the durable "+
			"release state must be established by the outcome write itself", status)
	}
	// RecordTerminalOutcome bumps updated_at, so the row re-enters the in-flight grace
	// period. Age it again: in production the next pass simply arrives later. The lease
	// is cleared too, since the original claimant is gone in this scenario.
	if _, err := db.ExecContext(ctx, `UPDATE orders SET updated_at=now()-interval '10 minutes',recovery_lease_until=NULL,recovery_claim_id=NULL WHERE id=$1`, s.OrderID); err != nil {
		t.Fatal(err)
	}
	// A later pass claims it and knows exactly what it is completing.
	got := claimStuckOne(t, s.OrderID)
	if got.TerminalOutcome != "declined" {
		t.Fatalf("re-claimed release_pending carries outcome %q; want declined", got.TerminalOutcome)
	}

	got.TerminalOutcome = "declined"
	if err := MarkReleased(ctx, db, got); err != nil {
		t.Fatalf("mark released: %v", err)
	}
	var orderStatus, resStatus string
	if err := db.QueryRowContext(ctx, `SELECT o.status,r.status FROM orders o JOIN reservations r ON r.id=o.reservation_id WHERE o.id=$1`, s.OrderID).
		Scan(&orderStatus, &resStatus); err != nil {
		t.Fatal(err)
	}
	if orderStatus != "declined" || resStatus != "failed" {
		t.Fatalf("released order = %q/%q; want declined/failed", orderStatus, resStatus)
	}
}

// not_attempted presents to the buyer as a timeout but stays distinguishable in the
// audit column: nothing was charged either way, but only one of them called the PSP.
func TestNotAttemptedPresentsAsTimeoutButStaysDistinguishable(t *testing.T) {
	db, ctx := outboxDB(t)
	s := claimStuckOne(t, seedStuck(t, "created").OrderID)
	if err := RecordTerminalOutcome(ctx, db, s.OrderID, s.ClaimID, "not_attempted"); err != nil {
		t.Fatal(err)
	}
	// Age past the grace period the outcome write just reset, and drop the lease so the
	// next pass can claim it — the original claimant is gone in this scenario.
	if _, err := db.ExecContext(ctx, `UPDATE orders SET updated_at=now()-interval '10 minutes',recovery_lease_until=NULL,recovery_claim_id=NULL WHERE id=$1`, s.OrderID); err != nil {
		t.Fatal(err)
	}
	got := claimStuckOne(t, s.OrderID)
	got.TerminalOutcome = "not_attempted"
	if err := MarkReleased(ctx, db, got); err != nil {
		t.Fatal(err)
	}
	var status, outcome string
	if err := db.QueryRowContext(ctx, `SELECT status,terminal_outcome FROM orders WHERE id=$1`, s.OrderID).Scan(&status, &outcome); err != nil {
		t.Fatal(err)
	}
	if status != "timeout" {
		t.Fatalf("not_attempted must present as timeout to the buyer, got %q", status)
	}
	if outcome != "not_attempted" {
		t.Fatalf("the audit column must keep not_attempted distinct, got %q", outcome)
	}
}

// Captured money whose claim is gone must not be silently resolved either way.
func TestParkForReconciliationHoldsCapturedMoneyVisibly(t *testing.T) {
	db, ctx := outboxDB(t)
	s := seedStuck(t, "confirmation_pending")
	c := claimStuckOne(t, s.OrderID)

	if err := ParkForReconciliation(ctx, db, s.OrderID, c.ClaimID, "captured payment whose claim is gone"); err != nil {
		t.Fatal(err)
	}
	var status, reason string
	if err := db.QueryRowContext(ctx, `SELECT status,recovery_last_error FROM orders WHERE id=$1`, s.OrderID).Scan(&status, &reason); err != nil {
		t.Fatal(err)
	}
	if status != "reconciliation_required" {
		t.Fatalf("status = %q; want reconciliation_required", status)
	}
	if reason == "" {
		t.Fatal("a parked order must record why: it is the only signal a human gets")
	}
	// Never re-claimed: it awaits a capability that does not exist yet.
	claimed, err := ClaimStuckOrders(ctx, db, 50, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	for _, x := range claimed {
		if x.OrderID == s.OrderID {
			t.Fatal("a reconciliation_required order must never be re-claimed")
		}
	}
}

func TestTerminalRefundParkPersistsReasonWithoutAttemptCharge(t *testing.T) {
	db, ctx := outboxDB(t)
	seeded := seedStuck(t, "reconciliation_required")
	park := func() {
		claimed := claimStuckOne(t, seeded.OrderID)
		if err := ParkForReconciliation(ctx, db, claimed.OrderID, claimed.ClaimID,
			"provider_refund_failed: provider refused the refund (re_terminal); manual reconciliation required"); err != nil {
			t.Fatal(err)
		}
	}
	read := func() (string, bool, int) {
		var reason string
		var parked bool
		var attempts int
		if err := db.QueryRowContext(ctx, `SELECT recovery_last_error,recovery_parked_at IS NOT NULL,recovery_attempts FROM orders WHERE id=$1`, seeded.OrderID).
			Scan(&reason, &parked, &attempts); err != nil {
			t.Fatal(err)
		}
		return reason, parked, attempts
	}

	park()
	reason, parked, attempts := read()
	if !parked || !strings.HasPrefix(reason, "provider_refund_failed") || attempts != 0 {
		t.Fatalf("first park: reason=%q parked=%t attempts=%d", reason, parked, attempts)
	}
	if err := UnparkOrder(ctx, db, seeded.OrderID, "operator reviewed provider refund"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE orders SET updated_at=now()-interval '10 minutes' WHERE id=$1`, seeded.OrderID); err != nil {
		t.Fatal(err)
	}
	park()
	reason, parked, attempts = read()
	if !parked || reason != "provider_refund_failed: provider refused the refund (re_terminal); manual reconciliation required" || attempts != 0 {
		t.Fatalf("re-park: reason=%q parked=%t attempts=%d", reason, parked, attempts)
	}
}

// The status vocabulary is now closed. An unknown status would silently fall out of
// every claim query — which is how release_pending came to be told to buyers while
// being written nowhere.
func TestOrderStatusVocabularyIsEnforced(t *testing.T) {
	db, ctx := outboxDB(t)
	s := seedStuck(t, "created")
	if _, err := db.ExecContext(ctx, `UPDATE orders SET status='not_a_real_status' WHERE id=$1`, s.OrderID); err == nil {
		t.Fatal("orders.status must reject an unknown value")
	}
}

// no_side_effect mirrors not_attempted's presentation: the buyer sees a timed-out
// checkout (nothing was charged from their side), while the audit column keeps the
// PSP-status-proven resolution distinct from a genuine timeout (TKT-115, ADR-032).
// invalid_instrument has a status of its own (TKT-661), so it never reads as a timeout.
func TestNoSideEffectPresentsAsTimeoutButStaysDistinguishable(t *testing.T) {
	for outcome, want := range map[string]string{"no_side_effect": "timeout", "invalid_instrument": "invalid_instrument"} {
		t.Run(outcome, func(t *testing.T) {
			db, ctx := outboxDB(t)
			s := claimStuckOne(t, seedStuck(t, "payment_unknown").OrderID)
			if err := RecordTerminalOutcome(ctx, db, s.OrderID, s.ClaimID, outcome); err != nil {
				t.Fatalf("%s must be recordable from payment_unknown: %v", outcome, err)
			}
			if _, err := db.ExecContext(ctx, `UPDATE orders SET updated_at=now()-interval '10 minutes',recovery_lease_until=NULL,recovery_claim_id=NULL WHERE id=$1`, s.OrderID); err != nil {
				t.Fatal(err)
			}
			got := claimStuckOne(t, s.OrderID)
			got.TerminalOutcome = outcome
			if err := MarkReleased(ctx, db, got); err != nil {
				t.Fatal(err)
			}
			var status, stored string
			if err := db.QueryRowContext(ctx, `SELECT status,terminal_outcome FROM orders WHERE id=$1`, s.OrderID).Scan(&status, &stored); err != nil {
				t.Fatal(err)
			}
			if status != want || stored != outcome {
				t.Fatalf("order = %s, terminal_outcome = %s, want %s and %s", status, stored, want, outcome)
			}
		})
	}
}

// A terminal answer arriving via PSP status on a reconciliation_required order (e.g. an
// externally-voided authorization discovered during compensation re-derivation) must be
// recordable from that status too — the predicate that once knew only created/
// release_pending would otherwise refuse the write and wedge the row in a conflict loop.
func TestTerminalOutcomeIsRecordableFromReconciliationRequired(t *testing.T) {
	db, ctx := outboxDB(t)
	s := claimStuckOne(t, seedStuck(t, "reconciliation_required").OrderID)
	if err := RecordTerminalOutcome(ctx, db, s.OrderID, s.ClaimID, "no_side_effect"); err != nil {
		t.Fatalf("no_side_effect must be recordable from reconciliation_required: %v", err)
	}
	var status string
	if err := db.QueryRowContext(ctx, `SELECT status FROM orders WHERE id=$1`, s.OrderID).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != "release_pending" {
		t.Fatalf("recording the outcome must establish release_pending, got %q", status)
	}
}

// QueueForCompensation is the ErrClaimGone successor to parking: the order becomes
// reconciliation_required but KEEPS the claim (the same pass drives the refund) and
// stays unparked, so a 502 later in the pass leaves it claimable rather than waiting
// on a human (TKT-115).
func TestQueueForCompensationKeepsClaimAndStaysActionable(t *testing.T) {
	db, ctx := outboxDB(t)
	s := claimStuckOne(t, seedStuck(t, "confirmation_pending").OrderID)
	if err := QueueForCompensation(ctx, db, s.OrderID, s.ClaimID, "captured payment whose claim is gone; refunding via PSP port"); err != nil {
		t.Fatal(err)
	}
	var status, reason string
	var claim uuid.NullUUID
	var parked *time.Time
	if err := db.QueryRowContext(ctx, `SELECT status,recovery_last_error,recovery_claim_id,recovery_parked_at FROM orders WHERE id=$1`, s.OrderID).Scan(&status, &reason, &claim, &parked); err != nil {
		t.Fatal(err)
	}
	if status != "reconciliation_required" {
		t.Fatalf("status = %q; want reconciliation_required", status)
	}
	if !claim.Valid || claim.UUID != s.ClaimID {
		t.Fatal("queueing for compensation must keep the claim: the same pass drives the refund")
	}
	if parked != nil {
		t.Fatal("a queued compensation is actionable, not parked")
	}
	if reason == "" {
		t.Fatal("the queue reason is the operator's only signal mid-compensation")
	}
	// Fenced like every recovery write.
	if err := QueueForCompensation(ctx, db, s.OrderID, uuid.New(), "stale"); !errors.Is(err, ErrRecoveryConflict) {
		t.Fatalf("stale claimant queued a row it does not hold: err=%v", err)
	}
}

// MarkRefunded is the terminal transition for compensated money: only reachable after
// payments answered 200 on the refund (the runner enforces the ordering; this pins the
// SQL's fencing and atomicity — order refunded + reservation failed + claim cleared).
func TestMarkRefundedIsFencedAndAtomic(t *testing.T) {
	db, ctx := outboxDB(t)
	s := claimStuckOne(t, seedStuck(t, "reconciliation_required").OrderID)

	// A stale claimant cannot mark the order refunded.
	stale := s
	stale.ClaimID = uuid.New()
	if err := MarkRefunded(ctx, db, stale); !errors.Is(err, ErrRecoveryConflict) {
		t.Fatalf("stale claimant refunded a row it does not hold: err=%v", err)
	}

	if err := MarkRefunded(ctx, db, s); err != nil {
		t.Fatal(err)
	}
	var status string
	var claim uuid.NullUUID
	if err := db.QueryRowContext(ctx, `SELECT status,recovery_claim_id FROM orders WHERE id=$1`, s.OrderID).Scan(&status, &claim); err != nil {
		t.Fatal(err)
	}
	if status != "refunded" {
		t.Fatalf("status = %q; want refunded", status)
	}
	if claim.Valid {
		t.Fatal("a refunded order must not keep a recovery claim")
	}
	var resStatus string
	if err := db.QueryRowContext(ctx, `SELECT status FROM reservations WHERE id=$1`, s.ReservationID).Scan(&resStatus); err != nil {
		t.Fatal(err)
	}
	if resStatus != "failed" {
		t.Fatalf("reservation status = %q; want failed (the seat obligation is discharged)", resStatus)
	}
	// Refunded is terminal: never re-claimed.
	claimed, err := ClaimStuckOrders(ctx, db, 50, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range claimed {
		if c.OrderID == s.OrderID {
			t.Fatal("a refunded order is terminal and must never be re-claimed")
		}
	}
}

// Recovery re-drives by construction: the same order is journalled again on every
// retry. The fact id is derived from the order and type precisely so those collapse
// into one row — a generated id would emit a duplicate order.failed per attempt.
func TestRecordOrderFactIsIdempotentAcrossRedrives(t *testing.T) {
	db, ctx := outboxDB(t)
	s := seedStuck(t, "created")

	first, firstAt, err := RecordOrderFact(ctx, db, s, "order.failed")
	if err != nil {
		t.Fatalf("record order fact: %v", err)
	}
	if first == uuid.Nil {
		t.Fatal("fact id must not be nil")
	}

	second, secondAt, err := RecordOrderFact(ctx, db, s, "order.failed")
	if err != nil {
		t.Fatalf("re-record order fact: %v", err)
	}
	if second != first {
		t.Errorf("fact id %s != %s: a re-drive must recompute the same id", second, first)
	}
	// The stored row keeps the FIRST attempt's time. Returning "now" on the conflict
	// path would journal a fact whose timestamp disagrees with the row it describes.
	if !secondAt.Equal(firstAt) {
		t.Errorf("occurred_at moved from %s to %s on re-drive", firstAt, secondAt)
	}

	var rows int
	if err := db.QueryRowContext(ctx,
		`SELECT count(*) FROM order_facts WHERE order_id=$1 AND fact_type='order.failed'`,
		s.OrderID).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 1 {
		t.Errorf("order_facts has %d order.failed rows for one order, want 1", rows)
	}
}

// Two runners re-driving one order concurrently is the case RecordOrderFact exists to
// survive, and it is the one a sequential test cannot reach: with ON CONFLICT DO
// NOTHING the loser's statement returns no row at all (its snapshot predates the
// winner's commit), so the fact "vanishes" and the re-drive fails for no real reason.
func TestRecordOrderFactUnderConcurrentRedrive(t *testing.T) {
	db, ctx := outboxDB(t)
	s := seedStuck(t, "created")

	const racers = 4
	start := make(chan struct{})
	type result struct {
		id       uuid.UUID
		occurred time.Time
		err      error
	}
	out := make(chan result, racers)
	for i := 0; i < racers; i++ {
		go func() {
			<-start // release them together, into the same conflict
			id, occurred, err := RecordOrderFact(ctx, db, s, "order.failed")
			out <- result{id, occurred, err}
		}()
	}
	close(start)

	var first result
	for i := 0; i < racers; i++ {
		r := <-out
		if r.err != nil {
			t.Fatalf("concurrent re-drive %d: %v", i, r.err)
		}
		if i == 0 {
			first = r
			continue
		}
		if r.id != first.id {
			t.Errorf("racer %d got fact id %s, want %s", i, r.id, first.id)
		}
		// Every racer must see the winner's timestamp: the journal payload is derived
		// from it, so racers disagreeing would submit conflicting facts for one order.
		if !r.occurred.Equal(first.occurred) {
			t.Errorf("racer %d got occurred_at %s, want %s", i, r.occurred, first.occurred)
		}
	}

	var rows int
	if err := db.QueryRowContext(ctx,
		`SELECT count(*) FROM order_facts WHERE order_id=$1 AND fact_type='order.failed'`,
		s.OrderID).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 1 {
		t.Errorf("order_facts has %d rows after %d concurrent re-drives, want 1", rows, racers)
	}
}

// The id is per (order, type): two fact types on the same order must not collide.
func TestRecordOrderFactSeparatesFactTypes(t *testing.T) {
	db, ctx := outboxDB(t)
	s := seedStuck(t, "created")

	failed, _, err := RecordOrderFact(ctx, db, s, "order.failed")
	if err != nil {
		t.Fatalf("record order.failed: %v", err)
	}
	completed, _, err := RecordOrderFact(ctx, db, s, "order.completed")
	if err != nil {
		t.Fatalf("record order.completed: %v", err)
	}
	if failed == completed {
		t.Fatal("distinct fact types on one order must not share a fact id")
	}
}

// The fact carries the money as the order recorded it. A fact that disagrees with its
// order is worse than no fact: the journal is the audit record.
// The journal is the audit record, so the fact must carry the money the RESERVATION
// durably holds — not merely whatever was in the caller's struct. Claiming through
// ClaimStuckOrders rather than hand-filling StuckOrder is the point: it proves the
// whole path (durable row → claim → fact) agrees, which asserting a value against the
// same in-memory value it came from cannot.
func TestRecordOrderFactPersistsTheOrdersMoney(t *testing.T) {
	db, ctx := outboxDB(t)
	seeded := seedStuck(t, "created")

	var wantAmount int64
	var wantCurrency string
	if err := db.QueryRowContext(ctx,
		`SELECT total_amount,currency FROM reservations WHERE id=$1`,
		seeded.ReservationID).Scan(&wantAmount, &wantCurrency); err != nil {
		t.Fatal(err)
	}
	if wantAmount == 0 {
		t.Fatal("seed has zero money: this test would pass by comparing 0 to 0")
	}

	s := claimStuckOne(t, seeded.OrderID)
	factID, _, err := RecordOrderFact(ctx, db, s, "order.failed")
	if err != nil {
		t.Fatalf("record order fact: %v", err)
	}

	var amount int64
	var currency string
	var buyer, organizer, order uuid.UUID
	if err := db.QueryRowContext(ctx,
		`SELECT amount,currency,buyer_id,organizer_id,order_id FROM order_facts WHERE fact_id=$1`,
		factID).Scan(&amount, &currency, &buyer, &organizer, &order); err != nil {
		t.Fatal(err)
	}
	if amount != wantAmount || currency != wantCurrency {
		t.Errorf("fact money = %d %s, want the reservation's %d %s",
			amount, currency, wantAmount, wantCurrency)
	}
	if order != seeded.OrderID {
		t.Errorf("fact order_id = %s, want %s", order, seeded.OrderID)
	}
	if buyer != seeded.BuyerID || organizer != seeded.OrganizerID {
		t.Errorf("fact parties = buyer %s organizer %s, want buyer %s organizer %s",
			buyer, organizer, seeded.BuyerID, seeded.OrganizerID)
	}
}

func claimStuckOne(t *testing.T, order uuid.UUID) StuckOrder {
	t.Helper()
	db, ctx := outboxDB(t)
	claimed, err := ClaimStuckOrders(ctx, db, 50, time.Minute)
	if err != nil {
		t.Fatalf("claim stuck orders: %v", err)
	}
	for _, c := range claimed {
		if c.OrderID == order {
			return c
		}
	}
	t.Fatalf("order %s not claimable", order)
	return StuckOrder{}
}

// seedZeroStuck is seedStuck for a ZERO-TOTAL order (TKT-285): the reservation row itself
// carries a zero gross total, which is what ClaimStuckOrders reads into StuckOrder.Amount.
//
// The returned StuckOrder is deliberately NOT given an Amount here. seedStuck leaves it unset,
// and a test that read the fixture's own field instead of the claim's would be comparing the
// fixture with itself: it would stay green with the claim's SQL total replaced by a constant.
// Tests that care read the order back through the real claim (claimedZero).
func seedZeroStuck(t *testing.T, status string) StuckOrder {
	t.Helper()
	s := seedStuck(t, status)
	db, ctx := outboxDB(t)
	if _, err := db.ExecContext(ctx,
		`UPDATE reservations SET unit_amount=0,total_amount=0,face_value_amount=0 WHERE id=$1`, s.ReservationID); err != nil {
		t.Fatalf("zero the seeded reservation: %v", err)
	}
	t.Cleanup(func() { _, _ = db.Exec(`DELETE FROM order_facts WHERE order_id=$1`, s.OrderID) })
	return s
}

// claimedZero loads the seeded order through the REAL claim SQL, so Amount and Currency are
// what production would read from reservations.total_amount.
func claimedZero(t *testing.T, s StuckOrder) StuckOrder {
	t.Helper()
	db, ctx := outboxDB(t)
	claimed, err := ClaimStuckOrders(ctx, db, 10000, time.Minute)
	if err != nil {
		t.Fatalf("claim stuck orders: %v", err)
	}
	for _, c := range claimed {
		if c.OrderID == s.OrderID {
			return c
		}
	}
	t.Fatalf("the seeded zero-total order %s was not claimable", s.OrderID)
	return StuckOrder{}
}

// TKT-285 (D16). The order facts a zero-total completion journals must carry the order's real
// gross total — zero — and the same identity and first timestamp on every replay, because the
// recovery runner re-submits them on retries. Seeded and re-read as a coherent ZERO reservation,
// NOT seedStuck's 2500 row: that row has an unpopulated Amount, so asserting "amount 0" on it
// would pass with the claim's SQL total replaced by any constant that the fixture then ignores.
func TestZeroTotalOrderFactsReplayWithTheirIdentityTimeAndAmount(t *testing.T) {
	db, ctx := outboxDB(t)
	seeded := seedZeroStuck(t, "created")
	order := claimedZero(t, seeded)
	if order.Amount != 0 || order.Currency != "EUR" {
		t.Fatalf("the claim read %d %s for a zero-total reservation, want 0 EUR", order.Amount, order.Currency)
	}

	for _, factType := range []string{"order.created", "order.completed"} {
		first, firstAt, err := RecordOrderFact(ctx, db, order, factType)
		if err != nil {
			t.Fatalf("%s: record: %v", factType, err)
		}
		second, secondAt, err := RecordOrderFact(ctx, db, order, factType)
		if err != nil {
			t.Fatalf("%s: re-record: %v", factType, err)
		}
		wantID := uuid.NewSHA1(uuid.NameSpaceOID, []byte(order.OrderID.String()+":"+factType))
		if first != wantID || second != wantID {
			t.Errorf("%s: ids %s / %s, want the derived %s on every replay", factType, first, second, wantID)
		}
		if !secondAt.Equal(firstAt) {
			t.Errorf("%s: occurred_at moved from %s to %s on replay", factType, firstAt, secondAt)
		}

		var rows int
		var amount int64
		var currency string
		var stored time.Time
		if err := db.QueryRowContext(ctx, `
			SELECT count(*), coalesce(max(amount),-1), coalesce(max(currency),''), max(occurred_at)
			FROM order_facts WHERE order_id=$1 AND fact_type=$2`, order.OrderID, factType).
			Scan(&rows, &amount, &currency, &stored); err != nil {
			t.Fatal(err)
		}
		if rows != 1 || amount != 0 || currency != "EUR" || !stored.Equal(firstAt) {
			t.Errorf("%s: stored rows=%d amount=%d currency=%q at=%s, want 1 row of 0 EUR at %s",
				factType, rows, amount, currency, stored, firstAt)
		}
	}
}

// OrderFactRecorded is the evidence read the zero-total branch decides on, so its two answers
// each get a case — and the read must create nothing, or asking for the intent fact would
// manufacture it.
func TestOrderFactRecordedAnswersFromTheDeterministicFactAndWritesNothing(t *testing.T) {
	db, ctx := outboxDB(t)
	order := claimedZero(t, seedZeroStuck(t, "created"))
	other := claimedZero(t, seedZeroStuck(t, "created"))

	recorded := func(o StuckOrder, factType string) bool {
		t.Helper()
		ok, err := OrderFactRecorded(ctx, db, o.OrderID, factType)
		if err != nil {
			t.Fatalf("OrderFactRecorded(%s): %v", factType, err)
		}
		return ok
	}
	countFacts := func() int {
		var n int
		if err := db.QueryRowContext(ctx, `SELECT count(*) FROM order_facts WHERE order_id IN ($1,$2)`,
			order.OrderID, other.OrderID).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	if recorded(order, "order.created") {
		t.Fatal("a fact that was never written reads as recorded")
	}
	if n := countFacts(); n != 0 {
		t.Fatalf("the read created %d row(s)", n)
	}
	if _, _, err := RecordOrderFact(ctx, db, order, "order.created"); err != nil {
		t.Fatal(err)
	}
	if !recorded(order, "order.created") {
		t.Fatal("a recorded fact reads as absent")
	}
	// Scoped to the type and to the order: a different type, and a different order's fact,
	// must not satisfy the question.
	if recorded(order, "order.completed") {
		t.Error("order.created satisfied a question about order.completed")
	}
	if recorded(other, "order.created") {
		t.Error("another order's order.created satisfied this order's question")
	}
	if n := countFacts(); n != 1 {
		t.Fatalf("order_facts holds %d row(s) after one write and several reads, want 1", n)
	}
}

// Recovery recorded a decline, found the claim confirmed and parked the order. An operator repairs the claim and
// unparks it. Recovery asks Payments again, and its current answer must be recordable, or the order parks for ever.
func TestAnUnparkedOrderWithAnOutcomeCanFinish(t *testing.T) {
	db, ctx := outboxDB(t)
	s := claimStuckOne(t, seedStuck(t, "created").OrderID)
	if err := RecordTerminalOutcome(ctx, db, s.OrderID, s.ClaimID, "declined"); err != nil {
		t.Fatal(err)
	}
	if err := ParkForReconciliation(ctx, db, s.OrderID, s.ClaimID, "claim is confirmed but payment did not capture"); err != nil {
		t.Fatal(err)
	}
	if err := UnparkOrder(ctx, db, s.OrderID, "the claim is repaired"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE orders SET updated_at=now()-interval '10 minutes' WHERE id=$1`, s.OrderID); err != nil {
		t.Fatal(err)
	}
	next := claimStuckOne(t, s.OrderID)
	if err := RecordTerminalOutcome(ctx, db, next.OrderID, uuid.New(), "timeout"); !errors.Is(err, ErrRecoveryConflict) {
		t.Errorf("a stale claim: err = %v, want ErrRecoveryConflict", err)
	}
	if err := RecordTerminalOutcome(ctx, db, next.OrderID, next.ClaimID, "timeout"); err != nil {
		t.Fatalf("record the current answer: %v", err)
	}
	next.TerminalOutcome = "timeout"
	if err := MarkReleased(ctx, db, next); err != nil {
		t.Fatal(err)
	}
	var status, outcome string
	if err := db.QueryRowContext(ctx, `SELECT status,terminal_outcome FROM orders WHERE id=$1`, s.OrderID).Scan(&status, &outcome); err != nil {
		t.Fatal(err)
	}
	if status != "timeout" || outcome != "timeout" {
		t.Errorf("order = %s with outcome %s, want the current answer in both", status, outcome)
	}
}
