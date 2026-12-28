//go:build smoke

package store

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
)

// provisionedSeated seeds a seated pool and returns (org, slot, seatMapID).
func provisionedSeated(t *testing.T, ctx context.Context, st *Postgres, capacity int32) (uuid.UUID, uuid.UUID, uuid.UUID) {
	t.Helper()
	org, slot, seatMap := uuid.New(), uuid.New(), uuid.New()
	if err := st.ProvisionSeated(ctx, uuid.New(), slot, org, seatMap, capacity, false, nil); err != nil {
		t.Fatalf("provision seated: %v", err)
	}
	return org, slot, seatMap
}

func TestSeatHoldBasicPersistsClaimAndSeats(t *testing.T) {
	ctx, st, db := storeForTest(t, 10*time.Minute)
	org, slot, seatMap := provisionedSeated(t, ctx, st, 100)

	sh, err := st.CreateSeatHold(ctx, org, slot, uuid.New(), []string{"A/1/3", "A/1/1", "A/1/2"}, 4500, "EUR", "k1")
	if err != nil {
		t.Fatalf("create seat hold: %v", err)
	}
	if sh.Replay {
		t.Fatal("first hold must not be a replay")
	}
	if sh.Claim.Quantity != 3 || sh.Claim.Status != "held" {
		t.Fatalf("claim = %+v", sh.Claim)
	}
	if sh.SeatMapID != seatMap {
		t.Fatalf("seat map = %v want %v", sh.SeatMapID, seatMap)
	}
	// canonical order (sorted): A/1/1, A/1/2, A/1/3
	want := []string{"A/1/1", "A/1/2", "A/1/3"}
	if len(sh.Seats) != 3 || sh.Seats[0] != want[0] || sh.Seats[2] != want[2] {
		t.Fatalf("seats = %v want %v", sh.Seats, want)
	}
	var n int
	if err = db.QueryRowContext(ctx, `SELECT count(*) FROM claim_seats WHERE claim_id=$1 AND released_at IS NULL`, sh.Claim.ID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 3 {
		t.Fatalf("live claim_seats = %d want 3", n)
	}
	if err = db.QueryRowContext(ctx, `SELECT count(*) FROM claim_history WHERE claim_id=$1 AND action='create'`, sh.Claim.ID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("history create rows = %d want 1", n)
	}
}

func TestSeatHoldRejectsDoubleLiveSeat(t *testing.T) {
	ctx, st, _ := storeForTest(t, 10*time.Minute)
	org, slot, _ := provisionedSeated(t, ctx, st, 100)

	if _, err := st.CreateSeatHold(ctx, org, slot, uuid.New(), []string{"A/1/1", "A/1/2"}, 0, "EUR", "k1"); err != nil {
		t.Fatalf("first hold: %v", err)
	}
	// Overlaps on A/1/2 → rejected by the partial unique index.
	_, err := st.CreateSeatHold(ctx, org, slot, uuid.New(), []string{"A/1/2", "A/1/3"}, 0, "EUR", "k2")
	if !errors.Is(err, ErrSeatTaken) {
		t.Fatalf("overlapping hold err = %v want ErrSeatTaken", err)
	}

	// TKT-173: the error must name WHICH seats lost, not merely that one did.
	// A buyer whose selection partly collided needs to re-render the seats they
	// actually have to give up; "a seat was taken" is not enough to do that, and
	// the losing set is knowable only here, inside the transaction that arbitrated.
	//
	// Two overlaps, deliberately: the per-seat insert loop this replaces returned
	// on the FIRST unique violation, so a per-seat error would have reported one
	// seat where two were contended and looked correct while being wrong.
	if _, err = st.CreateSeatHold(ctx, org, slot, uuid.New(), []string{"A/1/9"}, 0, "EUR", "k-extra"); err != nil {
		t.Fatalf("seed A/1/9: %v", err)
	}
	_, err = st.CreateSeatHold(ctx, org, slot, uuid.New(), []string{"A/1/1", "A/1/5", "A/1/9"}, 0, "EUR", "k4")
	var taken *SeatTakenError
	if !errors.As(err, &taken) {
		t.Fatalf("err = %v (%T) want a *SeatTakenError carrying the contended identities", err, err)
	}
	if !errors.Is(err, ErrSeatTaken) {
		t.Fatalf("the typed error must still unwrap to ErrSeatTaken, got %v", err)
	}
	// Sorted, exact: A/1/1 and A/1/9 are held by other claims; A/1/5 is free and
	// must NOT be named — telling a buyer to give up a seat they could have had is
	// its own defect.
	if len(taken.Seats) != 2 || taken.Seats[0] != "A/1/1" || taken.Seats[1] != "A/1/9" {
		t.Fatalf("contended seats = %v want [A/1/1 A/1/9]", taken.Seats)
	}
	// The losing claim leaves nothing behind: no claims row, no partial seat rows.
	var orphanSeats, orphanClaims int
	if err = dbOf(t, st).QueryRowContext(ctx,
		`SELECT count(*) FROM claim_seats WHERE seat_identity='A/1/5'`).Scan(&orphanSeats); err != nil {
		t.Fatal(err)
	}
	if err = dbOf(t, st).QueryRowContext(ctx,
		`SELECT count(*) FROM claims WHERE idempotency_key='k4'`).Scan(&orphanClaims); err != nil {
		t.Fatal(err)
	}
	if orphanSeats != 0 || orphanClaims != 0 {
		t.Fatalf("a refused seat hold must roll back entirely: %d stray seat rows, %d stray claims",
			orphanSeats, orphanClaims)
	}
	// Disjoint seats succeed.
	if _, err := st.CreateSeatHold(ctx, org, slot, uuid.New(), []string{"A/1/3", "A/1/4"}, 0, "EUR", "k3"); err != nil {
		t.Fatalf("disjoint hold: %v", err)
	}
}

// dbOf reaches the store's connection for assertions about rows the API does not
// return. storeForTest already hands back the *sql.DB; this exists so the
// double-live-seat test can assert rollback without changing that helper's shape.
func dbOf(t *testing.T, st *Postgres) *sql.DB {
	t.Helper()
	return st.db
}

// TestFinalizingSeatStaysExclusive pins the finalizing hole: a seat whose claim is
// mid-checkout (finalizing) is still live and must reject a competing hold. A status
// predicate that omitted 'finalizing' would double-hold here.
func TestFinalizingSeatStaysExclusive(t *testing.T) {
	ctx, st, _ := storeForTest(t, 10*time.Minute)
	org, slot, _ := provisionedSeated(t, ctx, st, 100)

	sh, err := st.CreateSeatHold(ctx, org, slot, uuid.New(), []string{"A/1/1"}, 0, "EUR", "k1")
	if err != nil {
		t.Fatalf("hold: %v", err)
	}
	if _, err = st.Transition(ctx, org, sh.Claim.ID, "finalizing"); err != nil {
		t.Fatalf("finalize: %v", err)
	}
	if _, err = st.CreateSeatHold(ctx, org, slot, uuid.New(), []string{"A/1/1"}, 0, "EUR", "k2"); !errors.Is(err, ErrSeatTaken) {
		t.Fatalf("hold during finalizing err = %v want ErrSeatTaken", err)
	}
}

func TestConfirmedSeatStaysExclusive(t *testing.T) {
	ctx, st, db := storeForTest(t, 10*time.Minute)
	org, slot, _ := provisionedSeated(t, ctx, st, 100)

	sh, err := st.CreateSeatHold(ctx, org, slot, uuid.New(), []string{"A/1/1"}, 0, "EUR", "k1")
	if err != nil {
		t.Fatalf("hold: %v", err)
	}
	if _, err = st.Transition(ctx, org, sh.Claim.ID, "confirmed"); err != nil {
		t.Fatalf("confirm: %v", err)
	}
	if _, err = st.CreateSeatHold(ctx, org, slot, uuid.New(), []string{"A/1/1"}, 0, "EUR", "k2"); !errors.Is(err, ErrSeatTaken) {
		t.Fatalf("hold on confirmed seat err = %v want ErrSeatTaken", err)
	}
	// A confirmed seat's pin must NOT be released (still sold).
	var released int
	if err = db.QueryRowContext(ctx, `SELECT count(*) FROM claim_seats WHERE claim_id=$1 AND released_at IS NOT NULL`, sh.Claim.ID).Scan(&released); err != nil {
		t.Fatal(err)
	}
	if released != 0 {
		t.Fatalf("confirmed claim seats released = %d want 0", released)
	}
}

func TestReleaseFreesSeatsInSameTxn(t *testing.T) {
	ctx, st, db := storeForTest(t, 10*time.Minute)
	org, slot, _ := provisionedSeated(t, ctx, st, 100)

	sh, err := st.CreateSeatHold(ctx, org, slot, uuid.New(), []string{"A/1/1"}, 0, "EUR", "k1")
	if err != nil {
		t.Fatalf("hold: %v", err)
	}
	if _, err = st.Transition(ctx, org, sh.Claim.ID, "released"); err != nil {
		t.Fatalf("release: %v", err)
	}
	var live int
	if err = db.QueryRowContext(ctx, `SELECT count(*) FROM claim_seats WHERE claim_id=$1 AND released_at IS NULL`, sh.Claim.ID).Scan(&live); err != nil {
		t.Fatal(err)
	}
	if live != 0 {
		t.Fatalf("live seats after release = %d want 0", live)
	}
	// Seat is now re-holdable.
	if _, err = st.CreateSeatHold(ctx, org, slot, uuid.New(), []string{"A/1/1"}, 0, "EUR", "k2"); err != nil {
		t.Fatalf("re-hold after release: %v", err)
	}
}

// TestExpiredSeatReleasedInSameTxnAndSurfaced: a TTL-expired seat frees on the next
// pool mutation (lazy sweep), in the same txn as the expiry flip, and the swept pin is
// surfaced for the caller to unpin.
func TestExpiredSeatReleasedInSameTxnAndSurfaced(t *testing.T) {
	ctx, st, db := storeForTest(t, -time.Second) // every hold is born expired
	org, slot, seatMap := provisionedSeated(t, ctx, st, 100)

	sh, err := st.CreateSeatHold(ctx, org, slot, uuid.New(), []string{"A/1/1"}, 0, "EUR", "k1")
	if err != nil {
		t.Fatalf("hold: %v", err)
	}
	// A second hold on a different seat sweeps the pool; the first (expired) hold's seat
	// releases and its pin is surfaced.
	sh2, err := st.CreateSeatHold(ctx, org, slot, uuid.New(), []string{"B/1/1"}, 0, "EUR", "k2")
	if err != nil {
		t.Fatalf("second hold: %v", err)
	}
	if len(sh2.ExpiredPins) != 1 || sh2.ExpiredPins[0].SeatMapID != seatMap || sh2.ExpiredPins[0].PinnedBy != pinnedBy(sh.Claim.ID) {
		t.Fatalf("expired pins = %+v", sh2.ExpiredPins)
	}
	var live int
	if err = db.QueryRowContext(ctx, `SELECT count(*) FROM claim_seats WHERE claim_id=$1 AND released_at IS NULL`, sh.Claim.ID).Scan(&live); err != nil {
		t.Fatal(err)
	}
	if live != 0 {
		t.Fatalf("expired claim live seats = %d want 0", live)
	}
	// The expired seat is re-holdable.
	if _, err = st.CreateSeatHold(ctx, org, slot, uuid.New(), []string{"A/1/1"}, 0, "EUR", "k3"); err != nil {
		t.Fatalf("re-hold expired seat: %v", err)
	}
}

// TestSeatHoldIdempotencyCanonicalizesOrder: a retry that names the same seats in another
// order replays the original claim and answers with the canonical seat list.
//
// Positions 9 and 10 are deliberate. The pool carries ordering metadata, so the
// projection order (A/1/9, A/1/10) differs from the canonical lexical order
// (A/1/10, A/1/9). A named replay answers with the canonical request; a replay that
// read the seats back from the claim in projection order would answer differently.
//
// The first grant names the seats in canonical order and the retry names them in the
// other order. So the retry's own list is not the canonical answer either: a replay that
// echoed the raw retry list would also answer A/1/9, A/1/10. The first grant's own
// canonicalization is TestSeatHoldBasicPersistsClaimAndSeats.
func TestSeatHoldIdempotencyCanonicalizesOrder(t *testing.T) {
	ctx, st, _ := storeForTest(t, 10*time.Minute)
	org, slot := ruleOffRowPool(t, ctx, st, 100, 10)
	tt := uuid.New()
	want := "A/1/10,A/1/9"

	first, err := st.CreateSeatHold(ctx, org, slot, tt, []string{"A/1/10", "A/1/9"}, 100, "EUR", "same-key")
	if err != nil {
		t.Fatalf("first: %v", err)
	}
	if strings.Join(first.Seats, ",") != want {
		t.Fatalf("first seats = %v, want the canonical %s", first.Seats, want)
	}
	// Same key, seats in a non-canonical order → replay of the same claim, not a conflict.
	replay, err := st.CreateSeatHold(ctx, org, slot, tt, []string{"A/1/9", "A/1/10"}, 100, "EUR", "same-key")
	if err != nil {
		t.Fatalf("replay: %v", err)
	}
	if !replay.Replay || replay.Claim.ID != first.Claim.ID {
		t.Fatalf("expected replay of %v, got %+v", first.Claim.ID, replay)
	}
	if strings.Join(replay.Seats, ",") != want {
		t.Fatalf("replay seats = %v, want exactly the canonical %s", replay.Seats, want)
	}
	// Same key, different seat set → conflict.
	if _, err = st.CreateSeatHold(ctx, org, slot, tt, []string{"A/1/9"}, 100, "EUR", "same-key"); !errors.Is(err, ErrIdempotency) {
		t.Fatalf("different set same key err = %v want ErrIdempotency", err)
	}
}

// TestSeatHoldFingerprintIsInjectiveOverCommas: two DIFFERENT seat sets that a
// comma-join would collide (["A","B,C"] vs ["A,B","C"]) must not replay each other.
func TestSeatHoldFingerprintIsInjectiveOverCommas(t *testing.T) {
	ctx, st, _ := storeForTest(t, 10*time.Minute)
	org, slot, _ := provisionedSeated(t, ctx, st, 100)
	tt := uuid.New()

	if _, err := st.CreateSeatHold(ctx, org, slot, tt, []string{"A", "B,C"}, 0, "EUR", "same"); err != nil {
		t.Fatalf("first: %v", err)
	}
	// Same key, a genuinely different set that comma-joins identically → must conflict.
	if _, err := st.CreateSeatHold(ctx, org, slot, tt, []string{"A,B", "C"}, 0, "EUR", "same"); !errors.Is(err, ErrIdempotency) {
		t.Fatalf("comma-colliding different set, same key err = %v want ErrIdempotency", err)
	}
}

func TestSeatHoldRejectsGaPool(t *testing.T) {
	ctx, st, _ := storeForTest(t, 10*time.Minute)
	org, slot := provisioned(t, ctx, st, 100) // GA pool
	if _, err := st.CreateSeatHold(ctx, org, slot, uuid.New(), []string{"A/1/1"}, 0, "EUR", "k1"); !errors.Is(err, ErrPoolKindMismatch) {
		t.Fatalf("seat hold on GA pool err = %v want ErrPoolKindMismatch", err)
	}
}

func TestGaHoldRejectsSeatedPool(t *testing.T) {
	ctx, st, _ := storeForTest(t, 10*time.Minute)
	org, slot, _ := provisionedSeated(t, ctx, st, 100)
	if _, _, err := st.CreateHold(ctx, org, slot, uuid.New(), 1, 0, "", "", "k1"); !errors.Is(err, ErrPoolKindMismatch) {
		t.Fatalf("GA hold on seated pool err = %v want ErrPoolKindMismatch", err)
	}
}

func TestOperationalAndReservationRejectSeatedPool(t *testing.T) {
	ctx, st, _ := storeForTest(t, 10*time.Minute)
	org, slot, _ := provisionedSeated(t, ctx, st, 100)
	if _, _, err := st.PlaceOperationalHold(ctx, org, slot, 1, "house", "vip", "staff:x", "r", "op-k"); !errors.Is(err, ErrPoolKindMismatch) {
		t.Fatalf("operational hold on seated pool err = %v want ErrPoolKindMismatch", err)
	}
	if _, _, err := st.PlaceGroupReservation(ctx, org, slot, 1, "acme", time.Now().Add(time.Hour), "", "staff:x", "r", "grp-k"); !errors.Is(err, ErrPoolKindMismatch) {
		t.Fatalf("group reservation on seated pool err = %v want ErrPoolKindMismatch", err)
	}
}

// TestSeatHoldCapacityCeiling: the aggregate ceiling refuses before seat contention. The
// second request names a seat that the first hold already took, so it fails both checks.
// Only a writer that checks capacity first answers ErrUnavailable. A writer that checks
// contention first answers with the taken seat.
func TestSeatHoldCapacityCeiling(t *testing.T) {
	ctx, st, _ := storeForTest(t, 10*time.Minute)
	org, slot, _ := provisionedSeated(t, ctx, st, 2) // ceiling of 2 admissions
	if _, err := st.CreateSeatHold(ctx, org, slot, uuid.New(), []string{"A/1/1", "A/1/2"}, 0, "EUR", "k1"); err != nil {
		t.Fatalf("hold 2 seats: %v", err)
	}
	if _, err := st.CreateSeatHold(ctx, org, slot, uuid.New(), []string{"A/1/1"}, 0, "EUR", "k2"); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("hold of a taken seat past the ceiling: err = %v, want ErrUnavailable (the ceiling refuses before contention)", err)
	}
}

// TestConcurrentOverlappingSeatedHoldsNeverDoubleAllocate is the AC4 contention proof:
// many claimants race for overlapping seat sets; no seat is ever held by two live
// claims. Mirrors TestClosureSerializesAgainstConcurrentHolds (barrier + WaitGroup).
func TestConcurrentOverlappingSeatedHoldsNeverDoubleAllocate(t *testing.T) {
	ctx, st, db := storeForTest(t, 10*time.Minute)
	org, slot, _ := provisionedSeated(t, ctx, st, 1000)

	const claimants = 40
	// Each claimant targets a 2-seat window over a shared 8-seat block → heavy overlap.
	block := []string{"S/1/1", "S/1/2", "S/1/3", "S/1/4", "S/1/5", "S/1/6", "S/1/7", "S/1/8"}
	start := make(chan struct{})
	var wg sync.WaitGroup
	errs := make([]error, claimants)
	for i := 0; i < claimants; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			a := block[i%len(block)]
			b := block[(i+1)%len(block)]
			<-start
			_, errs[i] = st.CreateSeatHold(ctx, org, slot, uuid.New(), []string{a, b}, 0, "EUR", uuid.NewString())
		}(i)
	}
	close(start)
	wg.Wait()

	for i, err := range errs {
		if err != nil && !errors.Is(err, ErrSeatTaken) && !errors.Is(err, ErrUnavailable) {
			t.Fatalf("claimant %d unexpected err: %v", i, err)
		}
	}
	// The invariant: no seat identity is held by more than one live claim.
	var maxDup int
	if err := db.QueryRowContext(ctx, `SELECT COALESCE(max(c),0) FROM (
		SELECT count(*) c FROM claim_seats WHERE pool_id=$1 AND released_at IS NULL GROUP BY seat_identity) x`, slot).Scan(&maxDup); err != nil {
		t.Fatal(err)
	}
	if maxDup > 1 {
		t.Fatalf("a seat is held by %d live claims — double-allocation", maxDup)
	}
}

// TestReconcileSeatClaimStatesClassifiesAfterExpirySweep is the liveness verdict behind
// reconcile-pins (TKT-112). It asserts the exact verdict for every lifecycle a catalog
// `hold:` pin can point at, plus the two negative cases the reconciler must not confuse:
// a claim that is due but not yet swept (the verdict must MAKE it terminal, not predict it)
// and a claim id this database has never seen (unknown, never dead).
func TestReconcileSeatClaimStatesClassifiesAfterExpirySweep(t *testing.T) {
	ctx, st, db := storeForTest(t, 10*time.Minute)
	org, slot, _ := provisionedSeated(t, ctx, st, 100)

	hold := func(key string, seats ...string) uuid.UUID {
		t.Helper()
		sh, err := st.CreateSeatHold(ctx, org, slot, uuid.New(), seats, 0, "EUR", key)
		if err != nil {
			t.Fatalf("hold %s: %v", key, err)
		}
		return sh.Claim.ID
	}

	held := hold("k-held", "A/1/1")
	finalizing := hold("k-finalizing", "A/1/2")
	if _, err := st.Transition(ctx, org, finalizing, "finalizing"); err != nil {
		t.Fatalf("finalize: %v", err)
	}
	confirmed := hold("k-confirmed", "A/1/3")
	if _, err := st.Transition(ctx, org, confirmed, "confirmed"); err != nil {
		t.Fatalf("confirm: %v", err)
	}
	released := hold("k-released", "A/1/4")
	if _, err := st.Transition(ctx, org, released, "released"); err != nil {
		t.Fatalf("release: %v", err)
	}
	// Due but unswept: backdate expires_at without touching status, exactly the state a
	// pool nobody has held against since the on-sale is left in.
	due := hold("k-due", "A/1/5")
	if _, err := db.ExecContext(ctx, `UPDATE claims SET expires_at=now()-interval '1 second' WHERE id=$1`, due); err != nil {
		t.Fatal(err)
	}
	var stillHeld string
	if err := db.QueryRowContext(ctx, `SELECT status FROM claims WHERE id=$1`, due).Scan(&stillHeld); err != nil {
		t.Fatal(err)
	}
	if stillHeld != "held" {
		t.Fatalf("fixture: due claim status = %s, want an unswept 'held'", stillHeld)
	}
	unknown := uuid.New()

	got, err := st.ReconcileSeatClaimStates(ctx, []uuid.UUID{held, finalizing, confirmed, released, due, unknown})
	if err != nil {
		t.Fatalf("reconcile states: %v", err)
	}
	want := map[uuid.UUID]SeatClaimState{
		held:       SeatClaimLive,
		finalizing: SeatClaimLive,
		confirmed:  SeatClaimLive,
		released:   SeatClaimDead,
		due:        SeatClaimDead,
		unknown:    SeatClaimUnknown,
	}
	if len(got) != len(want) {
		t.Fatalf("verdicts = %v want one per requested claim %v", got, want)
	}
	for id, wantState := range want {
		if got[id] != wantState {
			t.Fatalf("claim %s verdict = %q want %q (all: %v)", id, got[id], wantState, got)
		}
	}

	// The dead verdict must be a FACT the call created, not a prediction: the due claim is
	// now terminal with its seats released, so a finalizer queued behind the pool lock sees
	// a status it must refuse rather than a time comparison it can win.
	var status string
	var releasedAt *time.Time
	if err := db.QueryRowContext(ctx, `SELECT c.status, cs.released_at FROM claims c
		JOIN claim_seats cs ON cs.claim_id=c.id WHERE c.id=$1`, due).Scan(&status, &releasedAt); err != nil {
		t.Fatal(err)
	}
	if status != "expired" || releasedAt == nil {
		t.Fatalf("due claim after verdict: status=%s released_at=%v, want expired + released", status, releasedAt)
	}
	// Every claim that survived must still hold its seats.
	for _, id := range []uuid.UUID{held, finalizing, confirmed} {
		var live int
		if err := db.QueryRowContext(ctx, `SELECT count(*) FROM claim_seats WHERE claim_id=$1 AND released_at IS NULL`, id).Scan(&live); err != nil {
			t.Fatal(err)
		}
		if live != 1 {
			t.Fatalf("live claim %s has %d live seat rows want 1", id, live)
		}
	}
}

// TestReconcileSeatClaimStatesSerializesWithFinalize is the lock-queue race (ADR-010,
// docs/learnings/2026-07-16-lock-queue-time-cutoffs.md). A finalize that BEGAN before the
// TTL elapsed sits behind the pool lock; the reconciler must not be able to declare the
// claim dead and have the finalize then succeed anyway. Whichever order the lock grants,
// the two must agree — a dead verdict implies the finalize is refused.
func TestReconcileSeatClaimStatesSerializesWithFinalize(t *testing.T) {
	ctx, st, db := storeForTest(t, 10*time.Minute)
	org, slot, _ := provisionedSeated(t, ctx, st, 100)
	sh, err := st.CreateSeatHold(ctx, org, slot, uuid.New(), []string{"A/1/1"}, 0, "EUR", "k1")
	if err != nil {
		t.Fatalf("hold: %v", err)
	}
	claim := sh.Claim.ID
	if _, err = db.ExecContext(ctx, `UPDATE claims SET expires_at=now()-interval '1 second' WHERE id=$1`, claim); err != nil {
		t.Fatal(err)
	}

	// Hold the pool lock so both contenders queue behind a third party, then release it and
	// let them race for real.
	blocker, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = blocker.ExecContext(ctx, `SELECT 1 FROM inventory_pools WHERE slot_id=$1 FOR UPDATE`, slot); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	var verdicts map[uuid.UUID]SeatClaimState
	var verdictErr, finalizeErr error
	wg.Add(2)
	go func() {
		defer wg.Done()
		verdicts, verdictErr = st.ReconcileSeatClaimStates(ctx, []uuid.UUID{claim})
	}()
	go func() {
		defer wg.Done()
		_, finalizeErr = st.Transition(ctx, org, claim, "finalizing")
	}()
	time.Sleep(150 * time.Millisecond) // let both block on the pool lock
	if err = blocker.Rollback(); err != nil {
		t.Fatal(err)
	}
	wg.Wait()

	if verdictErr != nil {
		t.Fatalf("verdict: %v", verdictErr)
	}
	var status string
	if err = db.QueryRowContext(ctx, `SELECT status FROM claims WHERE id=$1`, claim).Scan(&status); err != nil {
		t.Fatal(err)
	}
	// The two outcomes must be consistent. A dead verdict may never coexist with a claim
	// that went on to finalize — that is the combination that would strand a pinned seat.
	if verdicts[claim] == SeatClaimDead && (finalizeErr == nil || status == "finalizing") {
		t.Fatalf("dead verdict but finalize succeeded (status=%s finalizeErr=%v) — the verdict raced the lock", status, finalizeErr)
	}
	if verdicts[claim] == SeatClaimLive && status == "expired" {
		t.Fatalf("live verdict for a claim that is now expired (finalizeErr=%v)", finalizeErr)
	}
}

// TestReconcileSeatClaimStatesKeepsLiveClaimsWithInconsistentSeatRows closes the fail-open hole
// ai-review F1 found. The first cut derived "dead" as the INVERSE of "has a live claim_seats row
// AND has a live status", so any live claim whose seat rows were missing or already released came
// out dead and had its catalog pin deleted. Nothing in the schema couples claim status to
// claim_seats.released_at, so that shape is representable — by a `hold:` pin naming a GA claim
// (no seat rows at all, and the batch-pin endpoint is manually callable), or by restore skew or an
// earlier defect. Those are exactly the degraded-data cases the unknown verdict fails closed for,
// so failing OPEN here was inconsistent with the design's own safety rule.
//
// Dead is now established positively from a terminal status. A live status is live whatever its
// child rows look like.
func TestReconcileSeatClaimStatesKeepsLiveClaimsWithInconsistentSeatRows(t *testing.T) {
	ctx, st, db := storeForTest(t, 10*time.Minute)
	org, slot, _ := provisionedSeated(t, ctx, st, 100)

	hold := func(key, seat string) uuid.UUID {
		t.Helper()
		sh, err := st.CreateSeatHold(ctx, org, slot, uuid.New(), []string{seat}, 0, "EUR", key)
		if err != nil {
			t.Fatalf("hold %s: %v", key, err)
		}
		return sh.Claim.ID
	}

	// Held, with its seat row released out from under it.
	heldReleased := hold("k-held-released", "A/2/1")
	if _, err := db.ExecContext(ctx, `UPDATE claim_seats SET released_at=now() WHERE claim_id=$1`, heldReleased); err != nil {
		t.Fatal(err)
	}
	// Finalizing, with its seat row deleted entirely.
	finalizingGone := hold("k-finalizing-gone", "A/2/2")
	if _, err := st.Transition(ctx, org, finalizingGone, "finalizing"); err != nil {
		t.Fatalf("finalize: %v", err)
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM claim_seats WHERE claim_id=$1`, finalizingGone); err != nil {
		t.Fatal(err)
	}
	// Confirmed — a SOLD seat — with its seat row released.
	confirmedReleased := hold("k-confirmed-released", "A/2/3")
	if _, err := st.Transition(ctx, org, confirmedReleased, "confirmed"); err != nil {
		t.Fatalf("confirm: %v", err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE claim_seats SET released_at=now() WHERE claim_id=$1`, confirmedReleased); err != nil {
		t.Fatal(err)
	}

	got, err := st.ReconcileSeatClaimStates(ctx, []uuid.UUID{heldReleased, finalizingGone, confirmedReleased})
	if err != nil {
		t.Fatalf("reconcile states: %v", err)
	}
	for _, c := range []struct {
		id   uuid.UUID
		what string
	}{
		{heldReleased, "held claim whose seat row was released"},
		{finalizingGone, "finalizing claim whose seat row is missing"},
		{confirmedReleased, "CONFIRMED (sold) claim whose seat row was released"},
	} {
		if got[c.id] != SeatClaimLive {
			t.Fatalf("%s: verdict = %q want %q — a live status must never be reclaimable", c.what, got[c.id], SeatClaimLive)
		}
	}
}

// ruleOffRowPool provisions a seated pool with one ordered row of `perRow` seats, named
// A/1/1..A/1/<perRow>, and the orphan rule OFF. Both seated writers can serve it: the
// named-seat path takes any free identity, and best-available selects the first run in
// position order. The orphan rule is off so that background holds anywhere in the row
// cannot refuse a request for a reason that the capacity and expiry tests do not test.
func ruleOffRowPool(t *testing.T, ctx context.Context, st *Postgres, capacity int32, perRow int) (uuid.UUID, uuid.UUID) {
	t.Helper()
	org := uuid.New()
	return org, ruleOffRowPoolFor(t, ctx, st, org, capacity, perRow)
}

// ruleOffRowPoolFor is ruleOffRowPool for an organizer that the caller names. It returns
// the new slot.
func ruleOffRowPoolFor(t *testing.T, ctx context.Context, st *Postgres, org uuid.UUID, capacity int32, perRow int) uuid.UUID {
	t.Helper()
	slot, seatMap := uuid.New(), uuid.New()
	seat := func(i int) string { return "A/1/" + strconv.Itoa(i) }
	adjacency := make([]SeatAdjacencyRow, 0, perRow)
	for i := 1; i <= perRow; i++ {
		pos, key, rank := int32(i), "A/1", int32(1)
		row := SeatAdjacencyRow{SeatIdentity: seat(i), RowKey: &key, Position: &pos, RowRank: &rank}
		if i > 1 {
			left := seat(i - 1)
			row.Left = &left
		}
		if i < perRow {
			right := seat(i + 1)
			row.Right = &right
		}
		adjacency = append(adjacency, row)
	}
	if err := st.ProvisionSeated(ctx, uuid.New(), slot, org, seatMap, capacity, false, adjacency); err != nil {
		t.Fatalf("provision seated row: %v", err)
	}
	return slot
}

// heldSeats takes named seats as setup and returns the claim, failing the test on any
// error. The tests below need background demand as a PRECONDITION.
func heldSeats(t *testing.T, ctx context.Context, st *Postgres, org, slot uuid.UUID, seats ...string) SeatHold {
	t.Helper()
	sh, err := st.CreateSeatHold(ctx, org, slot, uuid.New(), seats, 0, "EUR", uuid.NewString())
	if err != nil {
		t.Fatalf("setup hold on %v: %v", seats, err)
	}
	return sh
}

// seatedHoldModes are the two seated writers, each asked for `n` seats. On a fresh
// ruleOffRowPool both take A/1/1..A/1/n: the named-seat path because it names them, and
// best-available because that is the first run in position order. So one fixture can
// state one expectation for both writers.
var seatedHoldModes = []struct {
	name string
	hold func(ctx context.Context, st *Postgres, org, slot, tt uuid.UUID, n int, key string) (SeatHold, error)
}{
	{"named", func(ctx context.Context, st *Postgres, org, slot, tt uuid.UUID, n int, key string) (SeatHold, error) {
		seats := make([]string, n)
		for i := range seats {
			seats[i] = "A/1/" + strconv.Itoa(i+1)
		}
		return st.CreateSeatHold(ctx, org, slot, tt, seats, 0, "EUR", key)
	}},
	{"best-available", func(ctx context.Context, st *Postgres, org, slot, tt uuid.UUID, n int, key string) (SeatHold, error) {
		return st.CreateBestAvailableSeatHold(ctx, org, slot, tt, int32(n), 0, "EUR", key)
	}},
}

// expiryObservation is what the availability callback read from the database, through a
// connection other than the writer's, at the moment it was invoked.
type expiryObservation struct {
	calls         int
	slot          uuid.UUID
	status        string
	expireRows    int // every 'expire' history row for the claim
	exactExpire   int // the rows that carry exactly expire/system/ttl_elapsed, 2 -> 0, 'expired'
	liveSeats     int
	preReleasedAt time.Time
	otherStatus   string
	otherLive     int
	// The seat row that the replay releases (A/1/1), read by claim and seat identity.
	releasedMissing bool
	releasedAt      sql.NullTime
	// xmin::text of the claim row, of its expiry history row and of the released seat row.
	claimXmin, historyXmin, releasedXmin string
	err                                  error
}

// TestSeatedExpiredReplay is the expiry branch of a seated replay (ADR-010, ADR-031,
// ADR-044), in both writers.
//
// A retry under the key of a hold whose TTL has elapsed but that no sweep has yet
// touched must commit three writes together and only then invalidate: the claim becomes
// 'expired', one expiry history row is appended, and the claim's live seat rows are
// released. The caller then gets ErrSeatClaimSpent, which wraps ErrConflict, because the
// key is spent (TKT-654). A replay of a released claim gets the same sentinel; that subtest
// uses its own store and slot, so the probe of the elapsed case does not run against it.
//
// The callback reads the committed rows through a separate connection, so it observes
// what is COMMITTED when invalidation fires, not what the writer's transaction can see.
//
// Committed state alone does not show that the writes committed TOGETHER: a writer could
// commit the claim and history, release the seat in a second transaction, and invalidate
// after both. So the callback also reads the PostgreSQL xmin of the claim row, of the
// expiry history row and of the released seat row, and requires one value. xmin is the
// transaction that wrote the row version. The writes run in no savepoint, and nothing
// freezes these rows during the test. The released seat row is read by claim and seat
// identity, so a writer that deletes it instead of releasing it also fails.
//
// The fixture adds two inputs that the expiry statements must leave alone:
//   - another live claim in the same pool (claim and seat predicates scope to one claim);
//   - one seat row of the expiring claim that is already released, with an earlier
//     timestamp (the seat release touches only live rows).
func TestSeatedExpiredReplay(t *testing.T) {
	for _, mode := range seatedHoldModes {
		t.Run(mode.name, func(t *testing.T) {
			ctx, st, db := storeForTest(t, 10*time.Minute)
			org, slot := ruleOffRowPool(t, ctx, st, 100, 10)
			tt, key := uuid.New(), uuid.NewString()

			first, err := mode.hold(ctx, st, org, slot, tt, 2, key)
			if err != nil {
				t.Fatalf("grant: %v", err)
			}
			if strings.Join(first.Seats, ",") != "A/1/1,A/1/2" {
				t.Fatalf("fixture: granted %v, want A/1/1,A/1/2", first.Seats)
			}
			other := heldSeats(t, ctx, st, org, slot, "A/1/9", "A/1/10")

			var preReleasedAt time.Time
			if err = db.QueryRowContext(ctx, `UPDATE claim_seats
				SET claimed_at=now()-interval '2 hours', released_at=now()-interval '1 hour'
				WHERE claim_id=$1 AND seat_identity='A/1/2' RETURNING released_at`, first.Claim.ID).Scan(&preReleasedAt); err != nil {
				t.Fatalf("fixture: pre-release A/1/2: %v", err)
			}
			if _, err = db.ExecContext(ctx, `UPDATE claims SET expires_at=now()-interval '1 minute' WHERE id=$1`, first.Claim.ID); err != nil {
				t.Fatalf("fixture: backdate expiry: %v", err)
			}

			var obs expiryObservation
			st.RegisterAvailabilityInvalidator(func(s uuid.UUID) {
				obs.calls++
				obs.slot = s
				// The already-released A/1/2 is left out: an earlier transaction wrote it.
				releasedErr := db.QueryRowContext(ctx, `SELECT xmin::text, released_at FROM claim_seats
					WHERE claim_id=$1 AND seat_identity='A/1/1'`, first.Claim.ID).Scan(&obs.releasedXmin, &obs.releasedAt)
				if errors.Is(releasedErr, sql.ErrNoRows) {
					obs.releasedMissing, releasedErr = true, nil
				}
				obs.err = errors.Join(
					releasedErr,
					db.QueryRowContext(ctx, `SELECT status, xmin::text FROM claims WHERE id=$1`, first.Claim.ID).Scan(&obs.status, &obs.claimXmin),
					db.QueryRowContext(ctx, `SELECT count(*),
							count(*) FILTER (WHERE organizer_id=$2 AND actor='system' AND reason='ttl_elapsed'
								AND quantity=2 AND quantity_after=0 AND status_after='expired'
								AND related_claim_id IS NULL AND idempotency_key IS NULL AND request_fingerprint IS NULL),
							COALESCE(string_agg(xmin::text, ','), '')
						FROM claim_history WHERE claim_id=$1 AND action='expire'`, first.Claim.ID, org).Scan(&obs.expireRows, &obs.exactExpire, &obs.historyXmin),
					db.QueryRowContext(ctx, `SELECT count(*) FILTER (WHERE released_at IS NULL),
							max(released_at) FILTER (WHERE seat_identity='A/1/2')
						FROM claim_seats WHERE claim_id=$1`, first.Claim.ID).Scan(&obs.liveSeats, &obs.preReleasedAt),
					db.QueryRowContext(ctx, `SELECT c.status, (SELECT count(*) FROM claim_seats s WHERE s.claim_id=c.id AND s.released_at IS NULL)
						FROM claims c WHERE c.id=$1`, other.Claim.ID).Scan(&obs.otherStatus, &obs.otherLive),
				)
			})

			sh, err := mode.hold(ctx, st, org, slot, tt, 2, key)
			if !errors.Is(err, ErrSeatClaimSpent) || !errors.Is(err, ErrConflict) {
				t.Fatalf("replay of an elapsed hold: err = %v, want ErrSeatClaimSpent wrapping ErrConflict", err)
			}
			// The spent answer carries no hold: no claim, no seats and no expired pins
			// (ADR-031 decision 4 leaves the pin to reconcile-pins).
			if sh.Replay || sh.Claim != (Claim{}) || sh.Seats != nil || sh.PinnedBy != "" || sh.SeatMapID != uuid.Nil || sh.ExpiredPins != nil {
				t.Fatalf("replay of an elapsed hold: refused with a non-zero SeatHold %+v", sh)
			}
			if obs.err != nil {
				t.Fatalf("callback probe: %v", obs.err)
			}
			if obs.calls != 1 || obs.slot != slot {
				t.Fatalf("invalidation calls = %d for slot %v, want exactly 1 for %v", obs.calls, obs.slot, slot)
			}
			if obs.status != "expired" {
				t.Fatalf("committed claim status at invalidation = %q, want expired", obs.status)
			}
			if obs.expireRows != 1 || obs.exactExpire != 1 {
				t.Fatalf("committed expiry history at invalidation: %d rows, %d exact, want 1 and 1", obs.expireRows, obs.exactExpire)
			}
			if obs.liveSeats != 0 {
				t.Fatalf("committed live seats of the expired claim at invalidation = %d, want 0", obs.liveSeats)
			}
			if obs.releasedMissing {
				t.Fatal("the seat row A/1/1 of the expired claim is gone at invalidation, want it kept with released_at set")
			}
			if !obs.releasedAt.Valid {
				t.Fatal("committed seat row A/1/1 of the expired claim has released_at NULL at invalidation, want a release time")
			}
			if obs.claimXmin != obs.historyXmin || obs.claimXmin != obs.releasedXmin {
				t.Fatalf("the expiry writes committed in different transactions: xmin of claim %s, of expiry history %s, of released seat %s; want one transaction",
					obs.claimXmin, obs.historyXmin, obs.releasedXmin)
			}
			if !obs.preReleasedAt.Equal(preReleasedAt) {
				t.Fatalf("an already-released seat was released again: released_at %v, want %v", obs.preReleasedAt, preReleasedAt)
			}
			if obs.otherStatus != "held" || obs.otherLive != 2 {
				t.Fatalf("another live claim in the pool became %q with %d live seats, want held with 2", obs.otherStatus, obs.otherLive)
			}

			// The key is spent: a second retry, now on an already-expired claim, is refused,
			// writes nothing, and invalidates nothing.
			if _, err = mode.hold(ctx, st, org, slot, tt, 2, key); !errors.Is(err, ErrSeatClaimSpent) || !errors.Is(err, ErrConflict) {
				t.Fatalf("second retry: err = %v, want ErrSeatClaimSpent wrapping ErrConflict", err)
			}
			if obs.calls != 1 {
				t.Fatalf("second retry invalidated: calls = %d, want 1", obs.calls)
			}
			var expireRows int
			if err = db.QueryRowContext(ctx, `SELECT count(*) FROM claim_history WHERE claim_id=$1 AND action='expire'`, first.Claim.ID).Scan(&expireRows); err != nil {
				t.Fatal(err)
			}
			if expireRows != 1 {
				t.Fatalf("expiry history after the second retry = %d rows, want 1", expireRows)
			}
		})
		// A released claim is spent too (TKT-654). Own store and slot, and no probe.
		t.Run(mode.name+"/released", func(t *testing.T) {
			ctx, st, _ := storeForTest(t, 10*time.Minute)
			org, slot := ruleOffRowPool(t, ctx, st, 100, 10)
			tt, key := uuid.New(), uuid.NewString()
			first, err := mode.hold(ctx, st, org, slot, tt, 2, key)
			if err != nil {
				t.Fatalf("grant: %v", err)
			}
			if _, err = st.Transition(ctx, org, first.Claim.ID, "released"); err != nil {
				t.Fatalf("release: %v", err)
			}
			if _, err = mode.hold(ctx, st, org, slot, tt, 2, key); !errors.Is(err, ErrSeatClaimSpent) || !errors.Is(err, ErrConflict) {
				t.Fatalf("replay of a released hold: err = %v, want ErrSeatClaimSpent wrapping ErrConflict", err)
			}
		})
	}
}

// requirePendingCut cuts the pool capacity to `cut` and requires the fixture premise: the
// cut clamps at `wantCapacity` and leaves `cut` as the pending target, in the returned
// adjustment and in the stored pool row.
func requirePendingCut(t *testing.T, ctx context.Context, st *Postgres, db *sql.DB, org, slot uuid.UUID, cut, wantCapacity int32) {
	t.Helper()
	adj, _, err := st.AdjustCapacity(ctx, org, slot, cut, "staff", "cut", uuid.NewString())
	if err != nil || adj.Status != "clamped" || adj.Capacity != wantCapacity || adj.TargetCapacity == nil || *adj.TargetCapacity != cut {
		t.Fatalf("fixture: cut to %d = %+v, %v; want clamped at %d with target %d", cut, adj, err, wantCapacity, cut)
	}
	var capacity int32
	var target sql.NullInt32
	if err = db.QueryRowContext(ctx, `SELECT capacity, target_capacity FROM inventory_pools WHERE slot_id=$1`, slot).Scan(&capacity, &target); err != nil {
		t.Fatalf("fixture: read pool after the cut: %v", err)
	}
	if capacity != wantCapacity || !target.Valid || target.Int32 != cut {
		t.Fatalf("fixture: stored pool after the cut = capacity %d, target %v; want %d and %d", capacity, target, wantCapacity, cut)
	}
}

// TestSeatedExpiredReplaySettlesPendingCut is the capacity half of the expiry branch of a
// seated replay (ADR-026, ADR-010 TKT-627 amendment), in both writers.
//
// A pending cut stays stored until a transaction that lowers demand settles it. The
// replay expiry lowers demand, so it must call reconcileCapacity in the same transaction
// as its other writes. Two cases are tested. In case "above", the demand after the expiry
// (2) is above the target (1): capacity follows demand down to 2 and the target stays.
// In case "at", the demand after the expiry (2) is equal to the target (2): capacity
// lands on the target and the target clears.
//
// The callback reads the committed rows through a separate connection. The xmin of the
// pool row must be equal to the xmin of the claim row: the reconcile wrote the pool row
// in the expiry transaction. The reconcile adds no history row, so the pool keeps one
// history row, the adjust_capacity row of the cut.
func TestSeatedExpiredReplaySettlesPendingCut(t *testing.T) {
	cases := []struct {
		name         string
		cut          int32
		wantCapacity int32
		wantTarget   sql.NullInt32
	}{
		{name: "above", cut: 1, wantCapacity: 2, wantTarget: sql.NullInt32{Int32: 1, Valid: true}},
		{name: "at", cut: 2, wantCapacity: 2, wantTarget: sql.NullInt32{}},
	}
	for _, mode := range seatedHoldModes {
		for _, tc := range cases {
			t.Run(mode.name+"/"+tc.name, func(t *testing.T) {
				ctx, st, db := storeForTest(t, 10*time.Minute)
				org, slot := ruleOffRowPool(t, ctx, st, 100, 10)
				tt, key := uuid.New(), uuid.NewString()

				first, err := mode.hold(ctx, st, org, slot, tt, 2, key)
				if err != nil {
					t.Fatalf("grant: %v", err)
				}
				if strings.Join(first.Seats, ",") != "A/1/1,A/1/2" {
					t.Fatalf("fixture: granted %v, want A/1/1,A/1/2", first.Seats)
				}
				other := heldSeats(t, ctx, st, org, slot, "A/1/9", "A/1/10")
				requirePendingCut(t, ctx, st, db, org, slot, tc.cut, 4)
				if _, err = db.ExecContext(ctx, `UPDATE claims SET expires_at=now()-interval '1 minute' WHERE id=$1`, first.Claim.ID); err != nil {
					t.Fatalf("fixture: backdate expiry: %v", err)
				}

				var obs struct {
					calls               int
					slot                uuid.UUID
					capacity            int32
					target              sql.NullInt32
					status              string
					expireRows          int
					poolHistory         int
					liveSet             string
					otherStatus         string
					otherLive           int
					poolXmin, claimXmin string
					err                 error
				}
				st.RegisterAvailabilityInvalidator(func(s uuid.UUID) {
					obs.calls++
					obs.slot = s
					obs.err = errors.Join(
						db.QueryRowContext(ctx, `SELECT capacity, target_capacity, xmin::text FROM inventory_pools WHERE slot_id=$1`, slot).
							Scan(&obs.capacity, &obs.target, &obs.poolXmin),
						db.QueryRowContext(ctx, `SELECT status, xmin::text FROM claims WHERE id=$1`, first.Claim.ID).Scan(&obs.status, &obs.claimXmin),
						db.QueryRowContext(ctx, `SELECT count(*) FROM claim_history WHERE claim_id=$1 AND action='expire'`, first.Claim.ID).Scan(&obs.expireRows),
						db.QueryRowContext(ctx, `SELECT count(*) FROM claim_history WHERE pool_id=$1`, slot).Scan(&obs.poolHistory),
						db.QueryRowContext(ctx, `SELECT COALESCE(string_agg(seat_identity, ',' ORDER BY seat_identity COLLATE "C"), '')
							FROM claim_seats WHERE pool_id=$1 AND released_at IS NULL`, slot).Scan(&obs.liveSet),
						db.QueryRowContext(ctx, `SELECT c.status, (SELECT count(*) FROM claim_seats s WHERE s.claim_id=c.id AND s.released_at IS NULL)
							FROM claims c WHERE c.id=$1`, other.Claim.ID).Scan(&obs.otherStatus, &obs.otherLive),
					)
				})

				_, err = mode.hold(ctx, st, org, slot, tt, 2, key)
				if !errors.Is(err, ErrSeatClaimSpent) {
					t.Errorf("replay of an elapsed hold: err = %v, want ErrSeatClaimSpent", err)
				}
				if obs.err != nil {
					t.Fatalf("callback probe: %v", obs.err)
				}
				if obs.calls != 1 || obs.slot != slot {
					t.Errorf("invalidation calls = %d for slot %v, want exactly 1 for %v", obs.calls, obs.slot, slot)
				}
				if obs.capacity != tc.wantCapacity || obs.target != tc.wantTarget {
					t.Errorf("committed pool at invalidation = capacity %d, target %v; want capacity %d, target %v",
						obs.capacity, obs.target, tc.wantCapacity, tc.wantTarget)
				}
				if obs.status != "expired" {
					t.Errorf("committed claim status at invalidation = %q, want expired", obs.status)
				}
				if obs.expireRows != 1 {
					t.Errorf("committed expiry history of the claim at invalidation = %d rows, want 1", obs.expireRows)
				}
				if obs.poolHistory != 1 {
					t.Errorf("committed pool history at invalidation = %d rows, want 1 (the adjust_capacity row only)", obs.poolHistory)
				}
				if obs.liveSet != "A/1/10,A/1/9" {
					t.Errorf("committed live seats of the pool at invalidation = %q, want \"A/1/10,A/1/9\"", obs.liveSet)
				}
				if obs.otherStatus != "held" || obs.otherLive != 2 {
					t.Errorf("another live claim in the pool became %q with %d live seats, want held with 2", obs.otherStatus, obs.otherLive)
				}
				if obs.poolXmin != obs.claimXmin {
					t.Errorf("the pool row and the expired claim row committed in different transactions: xmin of pool %s, of claim %s; want one transaction",
						obs.poolXmin, obs.claimXmin)
				}
			})
		}
	}
}

// TestSeatedExpiredReplayKeepsCutBesideALapsedHold is the lapsed-hold guard of
// reconcileCapacity in the expiry branch of a seated replay (ADR-010 TKT-627 and TKT-674
// amendments), in both writers.
//
// Another claim of the pool (B) is still 'held' with an elapsed expires_at, and no sweep
// has marked it 'expired'. reconcileCapacity does not count B as demand, but a finalize
// that started before B's TTL elapsed can still confirm B (Transition decides expiry on
// transaction-start time, ADR-024). So the replay must keep the pending cut: capacity 4
// and target 1 stay. The other three writes of the expiry still commit. This test pins
// the state that the replay sees when it holds the pool lock;
// TestReconcileKeepsCutBesideALaggingFinalize executes the interleaving with a lagging
// finalize at the other five reconcile sites.
//
// Then a call that sweeps the pool removes the ambiguity and settles the cut.
// ReconcileSeatClaimStates is the smallest store call that does this: it takes the pool
// lock, runs sweepExpired (B becomes 'expired', its seats are released, and the cut is
// reconciled) and writes nothing else. After it, demand is 0, so capacity lands on the
// target (GREATEST(1, 0) = 1) and the target clears.
func TestSeatedExpiredReplayKeepsCutBesideALapsedHold(t *testing.T) {
	for _, mode := range seatedHoldModes {
		t.Run(mode.name, func(t *testing.T) {
			ctx, st, db := storeForTest(t, 10*time.Minute)
			org, slot := ruleOffRowPool(t, ctx, st, 100, 10)
			tt, key := uuid.New(), uuid.NewString()

			first, err := mode.hold(ctx, st, org, slot, tt, 2, key)
			if err != nil {
				t.Fatalf("grant: %v", err)
			}
			if strings.Join(first.Seats, ",") != "A/1/1,A/1/2" {
				t.Fatalf("fixture: granted %v, want A/1/1,A/1/2", first.Seats)
			}
			lapsed := heldSeats(t, ctx, st, org, slot, "A/1/9", "A/1/10")
			requirePendingCut(t, ctx, st, db, org, slot, 1, 4)
			// Both are backdated after the cut, because AdjustCapacity sweeps first.
			if _, err = db.ExecContext(ctx, `UPDATE claims SET expires_at=now()-interval '1 minute' WHERE id IN ($1,$2)`, first.Claim.ID, lapsed.Claim.ID); err != nil {
				t.Fatalf("fixture: backdate expiry: %v", err)
			}

			type claimState struct {
				status     string
				expireRows int
				liveSeats  int
			}
			readClaim := func(id uuid.UUID) (claimState, error) {
				var c claimState
				err := db.QueryRowContext(ctx, `SELECT c.status,
						(SELECT count(*) FROM claim_history h WHERE h.claim_id=c.id AND h.action='expire'),
						(SELECT count(*) FROM claim_seats s WHERE s.claim_id=c.id AND s.released_at IS NULL)
					FROM claims c WHERE c.id=$1`, id).Scan(&c.status, &c.expireRows, &c.liveSeats)
				return c, err
			}
			readPool := func() (int32, sql.NullInt32, error) {
				var capacity int32
				var target sql.NullInt32
				err := db.QueryRowContext(ctx, `SELECT capacity, target_capacity FROM inventory_pools WHERE slot_id=$1`, slot).Scan(&capacity, &target)
				return capacity, target, err
			}

			var obs struct {
				calls         int
				capacity      int32
				target        sql.NullInt32
				keyed, lapsed claimState
				err           error
			}
			// The callback records the committed state at the first call only, which is the
			// commit of the replay. Later calls (the commit of ReconcileSeatClaimStates) only
			// count.
			st.RegisterAvailabilityInvalidator(func(s uuid.UUID) {
				obs.calls++
				if obs.calls > 1 {
					return
				}
				var poolErr, keyedErr, lapsedErr error
				obs.capacity, obs.target, poolErr = readPool()
				obs.keyed, keyedErr = readClaim(first.Claim.ID)
				obs.lapsed, lapsedErr = readClaim(lapsed.Claim.ID)
				obs.err = errors.Join(poolErr, keyedErr, lapsedErr)
			})

			if _, err = mode.hold(ctx, st, org, slot, tt, 2, key); !errors.Is(err, ErrSeatClaimSpent) {
				t.Errorf("replay of an elapsed hold: err = %v, want ErrSeatClaimSpent", err)
			}
			if obs.err != nil {
				t.Fatalf("callback probe: %v", obs.err)
			}
			if obs.calls != 1 {
				t.Errorf("invalidation calls = %d, want exactly 1", obs.calls)
			}
			if obs.capacity != 4 || !obs.target.Valid || obs.target.Int32 != 1 {
				t.Errorf("committed pool at invalidation = capacity %d, target %v; want capacity 4, target 1 (the cut is kept while a lapsed held claim exists)",
					obs.capacity, obs.target)
			}
			if obs.keyed != (claimState{status: "expired", expireRows: 1, liveSeats: 0}) {
				t.Errorf("committed keyed claim at invalidation = %+v, want expired with 1 expire row and 0 live seats", obs.keyed)
			}
			if obs.lapsed != (claimState{status: "held", expireRows: 0, liveSeats: 2}) {
				t.Errorf("committed lapsed claim at invalidation = %+v, want held with 0 expire rows and 2 live seats (no sweep)", obs.lapsed)
			}

			// The verdict of the lapsed claim is not checked here: the classification tests
			// own it.
			if _, err = st.ReconcileSeatClaimStates(ctx, []uuid.UUID{lapsed.Claim.ID}); err != nil {
				t.Fatalf("sweep through ReconcileSeatClaimStates: %v", err)
			}
			lapsedAfter, err := readClaim(lapsed.Claim.ID)
			if err != nil {
				t.Fatal(err)
			}
			if lapsedAfter != (claimState{status: "expired", expireRows: 1, liveSeats: 0}) {
				t.Errorf("lapsed claim after the sweep = %+v, want expired with 1 expire row and 0 live seats", lapsedAfter)
			}
			capacity, target, err := readPool()
			if err != nil {
				t.Fatal(err)
			}
			if capacity != 1 || target.Valid {
				t.Errorf("pool after the sweep = capacity %d, target %v; want capacity 1, target NULL (demand 0 reached the target)", capacity, target)
			}
		})
	}
}

// TestSeatedExpiredReplayIgnoresALapsedHoldInAnotherPool pins the pool_id predicate of the
// lapsed-hold guard of reconcileCapacity, through a seated replay (TKT-674). A lapsed,
// unswept 'held' claim in another pool of the same organizer cannot finalize against this
// pool, so it must not stop the reconcile here. The replayed pool settles as in
// TestSeatedExpiredReplaySettlesPendingCut, case "above": capacity 2, target 1. Both
// writers call the same helper with the same claim.PoolID, so the predicate does not
// depend on the mode; the test runs both modes because they are cheap.
func TestSeatedExpiredReplayIgnoresALapsedHoldInAnotherPool(t *testing.T) {
	for _, mode := range seatedHoldModes {
		t.Run(mode.name, func(t *testing.T) {
			ctx, st, db := storeForTest(t, 10*time.Minute)
			org, slot := ruleOffRowPool(t, ctx, st, 100, 10)
			otherSlot := ruleOffRowPoolFor(t, ctx, st, org, 100, 10)
			tt, key := uuid.New(), uuid.NewString()

			first, err := mode.hold(ctx, st, org, slot, tt, 2, key)
			if err != nil {
				t.Fatalf("grant: %v", err)
			}
			if strings.Join(first.Seats, ",") != "A/1/1,A/1/2" {
				t.Fatalf("fixture: granted %v, want A/1/1,A/1/2", first.Seats)
			}
			heldSeats(t, ctx, st, org, slot, "A/1/9", "A/1/10")
			elsewhere := heldSeats(t, ctx, st, org, otherSlot, "A/1/1")
			requirePendingCut(t, ctx, st, db, org, slot, 1, 4)
			if _, err = db.ExecContext(ctx, `UPDATE claims SET expires_at=now()-interval '1 minute' WHERE id IN ($1,$2)`, first.Claim.ID, elsewhere.Claim.ID); err != nil {
				t.Fatalf("fixture: backdate expiry: %v", err)
			}

			var obs struct {
				calls           int
				capacity        int32
				target          sql.NullInt32
				elsewhereStatus string
				err             error
			}
			st.RegisterAvailabilityInvalidator(func(uuid.UUID) {
				obs.calls++
				obs.err = errors.Join(
					db.QueryRowContext(ctx, `SELECT capacity, target_capacity FROM inventory_pools WHERE slot_id=$1`, slot).Scan(&obs.capacity, &obs.target),
					db.QueryRowContext(ctx, `SELECT status FROM claims WHERE id=$1 AND expires_at <= now()`, elsewhere.Claim.ID).Scan(&obs.elsewhereStatus),
				)
			})

			if _, err = mode.hold(ctx, st, org, slot, tt, 2, key); !errors.Is(err, ErrSeatClaimSpent) {
				t.Errorf("replay of an elapsed hold: err = %v, want ErrSeatClaimSpent", err)
			}
			if obs.err != nil {
				t.Fatalf("callback probe: %v", obs.err)
			}
			if obs.calls != 1 {
				t.Errorf("invalidation calls = %d, want exactly 1", obs.calls)
			}
			if obs.elsewhereStatus != "held" {
				t.Errorf("fixture: the lapsed claim in the other pool is %q at invalidation, want held (unswept)", obs.elsewhereStatus)
			}
			if obs.capacity != 2 || !obs.target.Valid || obs.target.Int32 != 1 {
				t.Errorf("committed pool at invalidation = capacity %d, target %v; want capacity 2, target 1 (a lapsed hold in another pool must not keep the cut)",
					obs.capacity, obs.target)
			}
		})
	}
}

// TestBestAvailableFullyReturnedConfirmedClaimStaysBareConflict: a best-available replay of
// a confirmed claim whose seats were all returned by a refund is refused (partial liveness,
// TestBestAvailableReplayRefusesAFullyReturnedClaim), but the claim is not spent in the
// TKT-654 sense. It stays a bare ErrConflict, so inventory sends no `hold_spent` and the
// storefront keeps the key. The state comes from the real refund write
// (ReturnRefundedCapacity), which leaves the claim confirmed with every seat row released.
func TestBestAvailableFullyReturnedConfirmedClaimStaysBareConflict(t *testing.T) {
	ctx, st, db := storeForTest(t, 10*time.Minute)
	org, slot := ruleOffRowPool(t, ctx, st, 100, 10)
	tt, key := uuid.New(), uuid.NewString()
	first, err := st.CreateBestAvailableSeatHold(ctx, org, slot, tt, 2, 0, "EUR", key)
	if err != nil {
		t.Fatalf("grant: %v", err)
	}
	for _, target := range []string{"finalizing", "confirmed"} {
		if _, err = st.Transition(ctx, org, first.Claim.ID, target); err != nil {
			t.Fatalf("transition to %s: %v", target, err)
		}
	}
	if _, err = st.ReturnRefundedCapacity(ctx, org, first.Claim.ID, uuid.New(), 2); err != nil {
		t.Fatalf("full refund return: %v", err)
	}
	var status string
	var live int
	if err = db.QueryRowContext(ctx, `SELECT c.status, (SELECT count(*) FROM claim_seats s WHERE s.claim_id=c.id AND s.released_at IS NULL)
		FROM claims c WHERE c.id=$1`, first.Claim.ID).Scan(&status, &live); err != nil {
		t.Fatal(err)
	}
	if status != "confirmed" || live != 0 {
		t.Fatalf("fixture: claim is %q with %d live seats, want confirmed with 0", status, live)
	}
	_, err = st.CreateBestAvailableSeatHold(ctx, org, slot, tt, 2, 0, "EUR", key)
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("replay of a fully returned confirmed claim: err = %v, want ErrConflict", err)
	}
	if errors.Is(err, ErrSeatClaimSpent) {
		t.Fatalf("replay of a fully returned confirmed claim: err = %v, want a bare ErrConflict, not ErrSeatClaimSpent", err)
	}
}

// The named-seat replay guard (TKT-662). A seated claim's status and its claim_seats rows
// are not coupled by the schema (ADR-038), so a replay of a confirmed claim must read the
// rows before it answers the claim as a live hold. The guard refuses with a bare
// ErrConflict unless all three predicates hold:
//
//	P1  every row of the claim is live            live == len(rows)
//	P2  the live count equals the claim quantity  live == quantity
//	P3  the row identities equal the request set  sorted rows == canon
//
// A full return fails P1 and P2 and passes P3, so it isolates no predicate. Each fixture
// states which predicates it fails, and the P1, P2 and P3 fixtures fail exactly one. Without
// the guard a refusal turns into a success, which at the handler tier is an ADDED Catalog
// pin call, so every case asserts on the error and on the returned SeatHold, never on an
// absent row.

// confirmedNamedSeatClaim holds `seats` under the given ticket type and key, and moves the
// claim to confirmed through the real transitions.
func confirmedNamedSeatClaim(t *testing.T, ctx context.Context, st *Postgres, org, slot, tt uuid.UUID, key string, seats ...string) SeatHold {
	t.Helper()
	first, err := st.CreateSeatHold(ctx, org, slot, tt, seats, 0, "EUR", key)
	if err != nil {
		t.Fatalf("fixture: hold %v: %v", seats, err)
	}
	for _, target := range []string{"finalizing", "confirmed"} {
		if _, err = st.Transition(ctx, org, first.Claim.ID, target); err != nil {
			t.Fatalf("fixture: transition to %s: %v", target, err)
		}
	}
	return first
}

// namedSeatClaimRows is the state the guard reads: the claim's status and quantity, every
// seat row identity (sorted, comma-joined), and how many of the rows are live.
type namedSeatClaimRows struct {
	Status   string
	Quantity int32
	Rows     string
	Live     int
}

// requireNamedSeatClaimRows checks the fixture premise, so that a refusal is known to come
// from the predicates the case names and not from an unintended state.
func requireNamedSeatClaimRows(t *testing.T, ctx context.Context, db *sql.DB, claimID uuid.UUID, want namedSeatClaimRows) {
	t.Helper()
	var got namedSeatClaimRows
	if err := db.QueryRowContext(ctx, `SELECT c.status, c.quantity,
			COALESCE(string_agg(s.seat_identity, ',' ORDER BY s.seat_identity COLLATE "C"), ''),
			count(s.seat_identity) FILTER (WHERE s.released_at IS NULL)
		FROM claims c LEFT JOIN claim_seats s ON s.claim_id = c.id
		WHERE c.id = $1 GROUP BY c.status, c.quantity`, claimID).
		Scan(&got.Status, &got.Quantity, &got.Rows, &got.Live); err != nil {
		t.Fatalf("fixture: read claim rows: %v", err)
	}
	if got != want {
		t.Fatalf("fixture: claim state = %+v, want %+v", got, want)
	}
}

// assertNamedSeatReplayRefused replays the original request with the original key and
// requires a bare ErrConflict, a zero SeatHold, and no availability invalidation (the
// refusal returns before commitAvailability, so the transaction rolls back).
func assertNamedSeatReplayRefused(t *testing.T, ctx context.Context, st *Postgres, org, slot, tt uuid.UUID, key string, seats ...string) {
	t.Helper()
	calls := 0
	st.RegisterAvailabilityInvalidator(func(uuid.UUID) { calls++ })
	got, err := st.CreateSeatHold(ctx, org, slot, tt, seats, 0, "EUR", key)
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("replay: err = %v (replay %v, seats %v), want ErrConflict", err, got.Replay, got.Seats)
	}
	if errors.Is(err, ErrSeatClaimSpent) {
		t.Fatalf("replay: err = %v, want a bare ErrConflict, not ErrSeatClaimSpent", err)
	}
	if got.Replay || got.Claim != (Claim{}) || got.Seats != nil || got.PinnedBy != "" || got.SeatMapID != uuid.Nil || got.ExpiredPins != nil {
		t.Fatalf("replay: refused with a non-zero SeatHold %+v", got)
	}
	if calls != 0 {
		t.Fatalf("replay: a refused replay invalidated availability %d times, want 0", calls)
	}
}

// TestNamedSeatFullyReturnedConfirmedClaimStaysBareConflict is the named-seat twin of
// TestBestAvailableFullyReturnedConfirmedClaimStaysBareConflict. The state comes from the
// real refund write, which leaves the claim confirmed with every seat row released. It fails
// P1 (0 of 2 rows live) and P2 (0 live, quantity 2), and passes P3.
func TestNamedSeatFullyReturnedConfirmedClaimStaysBareConflict(t *testing.T) {
	ctx, st, db := storeForTest(t, 10*time.Minute)
	org, slot := ruleOffRowPool(t, ctx, st, 100, 10)
	tt, key := uuid.New(), uuid.NewString()
	first := confirmedNamedSeatClaim(t, ctx, st, org, slot, tt, key, "A/1/1", "A/1/2")
	if _, err := st.ReturnRefundedCapacity(ctx, org, first.Claim.ID, uuid.New(), 2); err != nil {
		t.Fatalf("fixture: full refund return: %v", err)
	}
	requireNamedSeatClaimRows(t, ctx, db, first.Claim.ID, namedSeatClaimRows{Status: "confirmed", Quantity: 2, Rows: "A/1/1,A/1/2", Live: 0})
	assertNamedSeatReplayRefused(t, ctx, st, org, slot, tt, key, "A/1/1", "A/1/2")
}

// TestNamedSeatReplayRefusesPartiallyReleasedRowWithMatchingQuantity isolates P1. One of the
// two rows is released and the quantity is 1, so P2 passes (1 live, quantity 1) and P3
// passes (the rows are the request's two seats). Only P1 refuses: 1 of 2 rows is live.
func TestNamedSeatReplayRefusesPartiallyReleasedRowWithMatchingQuantity(t *testing.T) {
	ctx, st, db := storeForTest(t, 10*time.Minute)
	org, slot := ruleOffRowPool(t, ctx, st, 100, 10)
	tt, key := uuid.New(), uuid.NewString()
	first := confirmedNamedSeatClaim(t, ctx, st, org, slot, tt, key, "A/1/1", "A/1/2")
	// released_at >= claimed_at, as the schema requires.
	if _, err := db.ExecContext(ctx, `UPDATE claim_seats SET claimed_at = now() - interval '2 hours', released_at = now() - interval '1 hour'
		WHERE claim_id = $1 AND seat_identity = 'A/1/2'`, first.Claim.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE claims SET quantity = 1 WHERE id = $1`, first.Claim.ID); err != nil {
		t.Fatal(err)
	}
	requireNamedSeatClaimRows(t, ctx, db, first.Claim.ID, namedSeatClaimRows{Status: "confirmed", Quantity: 1, Rows: "A/1/1,A/1/2", Live: 1})
	assertNamedSeatReplayRefused(t, ctx, st, org, slot, tt, key, "A/1/1", "A/1/2")
}

// TestNamedSeatReplayRefusesQuantitySkewWithAllRowsLive isolates P2. Both rows stay live and
// the quantity is 3, so P1 passes (2 of 2 live) and P3 passes. Only P2 refuses: 2 live
// seats, quantity 3.
func TestNamedSeatReplayRefusesQuantitySkewWithAllRowsLive(t *testing.T) {
	ctx, st, db := storeForTest(t, 10*time.Minute)
	org, slot := ruleOffRowPool(t, ctx, st, 100, 10)
	tt, key := uuid.New(), uuid.NewString()
	first := confirmedNamedSeatClaim(t, ctx, st, org, slot, tt, key, "A/1/1", "A/1/2")
	if _, err := db.ExecContext(ctx, `UPDATE claims SET quantity = 3 WHERE id = $1`, first.Claim.ID); err != nil {
		t.Fatal(err)
	}
	requireNamedSeatClaimRows(t, ctx, db, first.Claim.ID, namedSeatClaimRows{Status: "confirmed", Quantity: 3, Rows: "A/1/1,A/1/2", Live: 2})
	assertNamedSeatReplayRefused(t, ctx, st, org, slot, tt, key, "A/1/1", "A/1/2")
}

// TestNamedSeatReplayRefusesSubstitutedSeatIdentity isolates P3 on an equal-length set. One
// live row moves to the free seat A/1/3, so P1 passes (2 of 2 live) and P2 passes (2 live,
// quantity 2). Only P3 refuses: the rows hold A/1/3, the request names A/1/2. The replay
// answers with the request's seats, not the rows, so without P3 it would pin A/1/2 for a
// claim that holds A/1/3.
func TestNamedSeatReplayRefusesSubstitutedSeatIdentity(t *testing.T) {
	ctx, st, db := storeForTest(t, 10*time.Minute)
	org, slot := ruleOffRowPool(t, ctx, st, 100, 10)
	tt, key := uuid.New(), uuid.NewString()
	first := confirmedNamedSeatClaim(t, ctx, st, org, slot, tt, key, "A/1/1", "A/1/2")
	if _, err := db.ExecContext(ctx, `UPDATE claim_seats SET seat_identity = 'A/1/3'
		WHERE claim_id = $1 AND seat_identity = 'A/1/2'`, first.Claim.ID); err != nil {
		t.Fatal(err)
	}
	requireNamedSeatClaimRows(t, ctx, db, first.Claim.ID, namedSeatClaimRows{Status: "confirmed", Quantity: 2, Rows: "A/1/1,A/1/3", Live: 2})
	assertNamedSeatReplayRefused(t, ctx, st, org, slot, tt, key, "A/1/1", "A/1/2")
}

// TestNamedSeatReplayRefusesASurplusReleasedRow is the literal surplus-row input class: the
// claim keeps its two live rows and gains a released row on the free seat A/1/3. It fails P1
// (2 of 3 rows live) and P3 (three identities), and passes P2. It isolates no single
// predicate; removing P1 and P3 together turns it red.
func TestNamedSeatReplayRefusesASurplusReleasedRow(t *testing.T) {
	ctx, st, db := storeForTest(t, 10*time.Minute)
	org, slot := ruleOffRowPool(t, ctx, st, 100, 10)
	tt, key := uuid.New(), uuid.NewString()
	first := confirmedNamedSeatClaim(t, ctx, st, org, slot, tt, key, "A/1/1", "A/1/2")
	if _, err := db.ExecContext(ctx, `INSERT INTO claim_seats(claim_id, pool_id, seat_identity, claimed_at, released_at)
		VALUES ($1, $2, 'A/1/3', now() - interval '2 hours', now() - interval '1 hour')`, first.Claim.ID, slot); err != nil {
		t.Fatal(err)
	}
	requireNamedSeatClaimRows(t, ctx, db, first.Claim.ID, namedSeatClaimRows{Status: "confirmed", Quantity: 2, Rows: "A/1/1,A/1/2,A/1/3", Live: 2})
	assertNamedSeatReplayRefused(t, ctx, st, org, slot, tt, key, "A/1/1", "A/1/2")
}

// TestNamedSeatReplayRefusesAMissingRow is the literal missing-row input class with the
// quantity adjusted: the A/1/2 row is gone and the quantity is 1. P1 passes (1 of 1 live)
// and P2 passes (1 live, quantity 1). Only the length part of P3 refuses: the rows are
// [A/1/1], the request is [A/1/1 A/1/2]. A comparison that walks only the rows sees a match.
func TestNamedSeatReplayRefusesAMissingRow(t *testing.T) {
	ctx, st, db := storeForTest(t, 10*time.Minute)
	org, slot := ruleOffRowPool(t, ctx, st, 100, 10)
	tt, key := uuid.New(), uuid.NewString()
	first := confirmedNamedSeatClaim(t, ctx, st, org, slot, tt, key, "A/1/1", "A/1/2")
	if _, err := db.ExecContext(ctx, `DELETE FROM claim_seats WHERE claim_id = $1 AND seat_identity = 'A/1/2'`, first.Claim.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE claims SET quantity = 1 WHERE id = $1`, first.Claim.ID); err != nil {
		t.Fatal(err)
	}
	requireNamedSeatClaimRows(t, ctx, db, first.Claim.ID, namedSeatClaimRows{Status: "confirmed", Quantity: 1, Rows: "A/1/1", Live: 1})
	assertNamedSeatReplayRefused(t, ctx, st, org, slot, tt, key, "A/1/1", "A/1/2")
}

// TestNamedSeatReplayAllowsConfirmedClaimWithAllRowsLive is the live control: a confirmed
// claim whose rows are all live still replays, and answers with the request's canonical
// seats. The seats A/1/2 and A/1/10 come back from claimedSeats in projected order
// [A/1/2 A/1/10], while the canonical request set is lexical [A/1/10 A/1/2], so a P3 that
// compares the rows without sorting them refuses this valid replay.
func TestNamedSeatReplayAllowsConfirmedClaimWithAllRowsLive(t *testing.T) {
	ctx, st, db := storeForTest(t, 10*time.Minute)
	org, slot := ruleOffRowPool(t, ctx, st, 100, 10)
	tt, key := uuid.New(), uuid.NewString()
	first := confirmedNamedSeatClaim(t, ctx, st, org, slot, tt, key, "A/1/2", "A/1/10")
	requireNamedSeatClaimRows(t, ctx, db, first.Claim.ID, namedSeatClaimRows{Status: "confirmed", Quantity: 2, Rows: "A/1/10,A/1/2", Live: 2})

	// Fixture premise: the projected order differs from the canonical order.
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	projected, _, err := claimedSeats(ctx, tx, slot, first.Claim.ID)
	_ = tx.Rollback()
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(projected, []string{"A/1/2", "A/1/10"}) {
		t.Fatalf("fixture: projected order = %v, want [A/1/2 A/1/10] so that it differs from the canonical order", projected)
	}

	calls := 0
	st.RegisterAvailabilityInvalidator(func(uuid.UUID) { calls++ })
	got, err := st.CreateSeatHold(ctx, org, slot, tt, []string{"A/1/2", "A/1/10"}, 0, "EUR", key)
	if err != nil {
		t.Fatalf("replay of a confirmed claim with every row live: %v, want success", err)
	}
	if !got.Replay || got.Claim.ID != first.Claim.ID || got.Claim.Status != "confirmed" || got.PinnedBy != "hold:"+first.Claim.ID.String() {
		t.Fatalf("replay = %+v, want a replay of claim %s, confirmed, pinned by hold:%s", got, first.Claim.ID, first.Claim.ID)
	}
	if !slices.Equal(got.Seats, []string{"A/1/10", "A/1/2"}) {
		t.Fatalf("replay seats = %v, want the canonical request set [A/1/10 A/1/2]", got.Seats)
	}
	if calls != 1 {
		t.Fatalf("a successful replay invalidated availability %d times, want 1 (it commits)", calls)
	}
}

// expiryGateState is the state that a refused expireSeatedReplay must leave unchanged: the
// subject claim's status and its 'expire' history rows, the pool's live seat set (every
// live seat identity, sorted, comma-joined), and the pool's stored capacity and target.
type expiryGateState struct {
	Status     string
	ExpireRows int
	LiveSet    string
	Capacity   int32
	Target     sql.NullInt32
}

// readExpiryGateState reads expiryGateState through q, a *sql.DB or a *sql.Tx.
func readExpiryGateState(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, claimID, slot uuid.UUID) (expiryGateState, error) {
	var s expiryGateState
	err := q.QueryRowContext(ctx, `SELECT c.status,
			(SELECT count(*) FROM claim_history h WHERE h.claim_id=c.id AND h.action='expire'),
			(SELECT COALESCE(string_agg(s.seat_identity, ',' ORDER BY s.seat_identity COLLATE "C"), '')
				FROM claim_seats s WHERE s.pool_id=$2 AND s.released_at IS NULL),
			p.capacity, p.target_capacity
		FROM claims c JOIN inventory_pools p ON p.slot_id=$2 WHERE c.id=$1`, claimID, slot).
		Scan(&s.Status, &s.ExpireRows, &s.LiveSet, &s.Capacity, &s.Target)
	return s, err
}

// TestExpireSeatedReplayLeavesANonHeldClaimAlone is the row-count gate of
// expireSeatedReplay (ADR-010 TKT-627 amendment). In both writers, Claim.expired and the
// pool lock make sure that the claim is held when expireSeatedReplay runs. That comes
// from the pool-lock policy of every in-repo claim writer, not from the structure of the
// code. So no caller-level fixture can give the function a claim in another state, and
// this test calls it directly, in a transaction with no pool lock that it rolls back.
//
// Each class gives a subject claim that is not held: finalizing, confirmed, or already
// expired. The claim UPDATE matches no row, because of its status predicate. The gate then
// must refuse with a bare ErrConflict (not ErrSeatClaimSpent, so no hold_spent) before any
// other write: no false 'expire' history row, no seat release, and no reconcile.
//
// The reconcile must run only after the gate. To make a reconcile visible, each pool has a
// pending cut and a hold (L) that stops being demand after the cut, with no reconcile. The
// fixture sets L's status to 'expired' with direct SQL after the cut, because
// AdjustCapacity sweeps and reconciles first. This models "demand fell, and no reconcile
// ran yet". L must not be a lapsed 'held' claim: reconcileCapacity leaves the pool row
// unchanged while the pool has one (TKT-674), so a lapsed L would hide a reconcile that
// runs before the gate. L's seat rows stay live, so the live seat set keeps its values;
// reconcileCapacity counts claims, not seat rows. A reconcile in the transaction would then
// drop the stored capacity and clear the target. Each class checks the status, the
// 'expire' rows, the pool live seat set, the capacity and the target inside the
// transaction, and the count of the organizer's history rows.
func TestExpireSeatedReplayLeavesANonHeldClaimAlone(t *testing.T) {
	targetOne := sql.NullInt32{Int32: 1, Valid: true}
	cases := []struct {
		name string
		// setup moves the subject claim X to its class and applies the cut to 1, with the
		// clamp that the class expects. It fails the test itself. L is set to 'expired'
		// after it returns.
		setup func(t *testing.T, ctx context.Context, st *Postgres, db *sql.DB, org, slot uuid.UUID, x SeatHold)
		want  expiryGateState
	}{
		{
			name: "finalizing",
			setup: func(t *testing.T, ctx context.Context, st *Postgres, db *sql.DB, org, slot uuid.UUID, x SeatHold) {
				if _, err := st.Transition(ctx, org, x.Claim.ID, "finalizing"); err != nil {
					t.Fatalf("fixture: finalize: %v", err)
				}
				requirePendingCut(t, ctx, st, db, org, slot, 1, 3)
			},
			want: expiryGateState{Status: "finalizing", ExpireRows: 0, LiveSet: "A/1/1,A/1/5,A/1/6", Capacity: 3, Target: targetOne},
		},
		{
			name: "confirmed",
			setup: func(t *testing.T, ctx context.Context, st *Postgres, db *sql.DB, org, slot uuid.UUID, x SeatHold) {
				for _, target := range []string{"finalizing", "confirmed"} {
					if _, err := st.Transition(ctx, org, x.Claim.ID, target); err != nil {
						t.Fatalf("fixture: transition to %s: %v", target, err)
					}
				}
				requirePendingCut(t, ctx, st, db, org, slot, 1, 3)
			},
			want: expiryGateState{Status: "confirmed", ExpireRows: 0, LiveSet: "A/1/1,A/1/5,A/1/6", Capacity: 3, Target: targetOne},
		},
		{
			// The sweep of AdjustCapacity expires X (one 'expire' row, A/1/1 released), and
			// the cut then clamps at the demand of L.
			name: "expired",
			setup: func(t *testing.T, ctx context.Context, st *Postgres, db *sql.DB, org, slot uuid.UUID, x SeatHold) {
				if _, err := db.ExecContext(ctx, `UPDATE claims SET expires_at=now()-interval '1 minute' WHERE id=$1`, x.Claim.ID); err != nil {
					t.Fatalf("fixture: backdate X: %v", err)
				}
				requirePendingCut(t, ctx, st, db, org, slot, 1, 2)
			},
			want: expiryGateState{Status: "expired", ExpireRows: 1, LiveSet: "A/1/5,A/1/6", Capacity: 2, Target: targetOne},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, st, db := storeForTest(t, 10*time.Minute)
			org, slot := ruleOffRowPool(t, ctx, st, 100, 10)
			x := heldSeats(t, ctx, st, org, slot, "A/1/1")
			l := heldSeats(t, ctx, st, org, slot, "A/1/5", "A/1/6")
			tc.setup(t, ctx, st, db, org, slot, x)
			res, err := db.ExecContext(ctx, `UPDATE claims SET status='expired',updated_at=now() WHERE id=$1 AND status='held'`, l.Claim.ID)
			if err != nil {
				t.Fatalf("fixture: expire L: %v", err)
			}
			if n, err := res.RowsAffected(); err != nil || n != 1 {
				t.Fatalf("fixture: expire L changed %d rows (%v), want 1", n, err)
			}
			before, err := readExpiryGateState(ctx, db, x.Claim.ID, slot)
			if err != nil {
				t.Fatalf("fixture: read state: %v", err)
			}
			if before != tc.want {
				t.Fatalf("fixture: state = %+v, want %+v", before, tc.want)
			}
			var orgHistory int
			if err = db.QueryRowContext(ctx, `SELECT count(*) FROM claim_history WHERE organizer_id=$1`, org).Scan(&orgHistory); err != nil {
				t.Fatalf("fixture: count history: %v", err)
			}

			tx, err := db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback() }()
			err = expireSeatedReplay(ctx, tx, org, x.Claim)
			if !errors.Is(err, ErrConflict) || errors.Is(err, ErrSeatClaimSpent) {
				t.Errorf("expireSeatedReplay on a claim in status %s: err = %v, want a bare ErrConflict (not ErrSeatClaimSpent)", tc.name, err)
			}
			got, err := readExpiryGateState(ctx, tx, x.Claim.ID, slot)
			if err != nil {
				t.Fatalf("read state in the transaction: %v", err)
			}
			if got.Status != tc.want.Status {
				t.Errorf("claim status in the transaction = %q, want %q: the expiry UPDATE must match only a held claim", got.Status, tc.want.Status)
			}
			if got.ExpireRows != tc.want.ExpireRows {
				t.Errorf("'expire' history rows of the claim in the transaction = %d, want %d", got.ExpireRows, tc.want.ExpireRows)
			}
			if got.LiveSet != tc.want.LiveSet {
				t.Errorf("live seats of the pool in the transaction = %q, want %q", got.LiveSet, tc.want.LiveSet)
			}
			if got.Capacity != tc.want.Capacity || got.Target != tc.want.Target {
				t.Errorf("pool in the transaction = capacity %d, target %v; want capacity %d, target %v",
					got.Capacity, got.Target, tc.want.Capacity, tc.want.Target)
			}
			var orgHistoryAfter int
			if err = tx.QueryRowContext(ctx, `SELECT count(*) FROM claim_history WHERE organizer_id=$1`, org).Scan(&orgHistoryAfter); err != nil {
				t.Fatalf("count history in the transaction: %v", err)
			}
			if orgHistoryAfter != orgHistory {
				t.Errorf("history rows of the organizer in the transaction = %d, want %d (unchanged)", orgHistoryAfter, orgHistory)
			}
		})
	}
}

// refusedExpiryConstraint names the test-only deferred trigger below.
const refusedExpiryConstraint = "refuse_held_to_expired"

// refuseExpiryAtCommit installs, in the test schema only, a deferred constraint trigger
// that fails COMMIT for any transaction that moved a claim from 'held' to 'expired'. The
// expiry statements still succeed when they run, so the failure arrives from the commit
// itself. The trigger raises with a named constraint so that the test can identify this
// refusal exactly, not by SQLSTATE alone.
func refuseExpiryAtCommit(t *testing.T, ctx context.Context, db *sql.DB) {
	t.Helper()
	if _, err := db.ExecContext(ctx, `CREATE FUNCTION refuse_held_to_expired() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			RAISE EXCEPTION 'test fixture refuses held -> expired at commit'
				USING ERRCODE = 'check_violation', CONSTRAINT = 'refuse_held_to_expired';
		END $$`); err != nil {
		t.Fatalf("fixture: trigger function: %v", err)
	}
	if _, err := db.ExecContext(ctx, `CREATE CONSTRAINT TRIGGER refuse_held_to_expired
		AFTER UPDATE ON claims DEFERRABLE INITIALLY DEFERRED FOR EACH ROW
		WHEN (OLD.status='held' AND NEW.status='expired')
		EXECUTE FUNCTION refuse_held_to_expired()`); err != nil {
		t.Fatalf("fixture: constraint trigger: %v", err)
	}
}

// TestSeatedExpiredReplayRollsBackOnCommitFailure is the failure half of the expiry
// branch, in both writers. When the commit fails, all four writes roll back together,
// nothing is invalidated, and the caller receives the commit error itself, not the
// ErrConflict that a successful expiry returns. Only this case can tell a writer that
// checks its commit error from one that ignores it and returns the conflict anyway.
//
// The pool has a pending cut (capacity 4, target 1), so the fourth write, the reconcile,
// changes the pool row. After the failed commit the pool must keep capacity 4 and target
// 1. Every state check uses Errorf, so that a run without the trigger shows the full
// committed shape, the capacity included.
func TestSeatedExpiredReplayRollsBackOnCommitFailure(t *testing.T) {
	for _, mode := range seatedHoldModes {
		t.Run(mode.name, func(t *testing.T) {
			ctx, st, db := storeForTest(t, 10*time.Minute)
			org, slot := ruleOffRowPool(t, ctx, st, 100, 10)
			tt, key := uuid.New(), uuid.NewString()

			first, err := mode.hold(ctx, st, org, slot, tt, 2, key)
			if err != nil {
				t.Fatalf("grant: %v", err)
			}
			heldSeats(t, ctx, st, org, slot, "A/1/9", "A/1/10")
			requirePendingCut(t, ctx, st, db, org, slot, 1, 4)
			if _, err = db.ExecContext(ctx, `UPDATE claims SET expires_at=now()-interval '1 minute' WHERE id=$1`, first.Claim.ID); err != nil {
				t.Fatalf("fixture: backdate expiry: %v", err)
			}
			refuseExpiryAtCommit(t, ctx, db)
			calls := 0
			st.RegisterAvailabilityInvalidator(func(uuid.UUID) { calls++ })

			_, err = mode.hold(ctx, st, org, slot, tt, 2, key)
			var pgErr *pgconn.PgError
			if !errors.As(err, &pgErr) || pgErr.Code != "23514" || pgErr.ConstraintName != refusedExpiryConstraint {
				t.Errorf("replay with a failing commit: err = %v, want the commit's 23514 on %s", err, refusedExpiryConstraint)
			}
			if calls != 0 {
				t.Errorf("a failed commit invalidated %d times, want 0", calls)
			}
			var status string
			var expireRows, liveSeats int
			if err = db.QueryRowContext(ctx, `SELECT status,
					(SELECT count(*) FROM claim_history h WHERE h.claim_id=c.id AND h.action='expire'),
					(SELECT count(*) FROM claim_seats s WHERE s.claim_id=c.id AND s.released_at IS NULL)
				FROM claims c WHERE c.id=$1`, first.Claim.ID).Scan(&status, &expireRows, &liveSeats); err != nil {
				t.Fatal(err)
			}
			if status != "held" || expireRows != 0 || liveSeats != 2 {
				t.Errorf("after a failed commit: status %q, %d expiry rows, %d live seats; want held, 0, 2", status, expireRows, liveSeats)
			}
			var capacity int32
			var target sql.NullInt32
			if err = db.QueryRowContext(ctx, `SELECT capacity, target_capacity FROM inventory_pools WHERE slot_id=$1`, slot).Scan(&capacity, &target); err != nil {
				t.Fatal(err)
			}
			if capacity != 4 || !target.Valid || target.Int32 != 1 {
				t.Errorf("after a failed commit: pool capacity %d, target %v; want 4 and 1 (the reconcile rolled back)", capacity, target)
			}
		})
	}
}

// TestSeatedHoldCapacity is the aggregate ceiling of a fresh seated hold, in both
// writers: confirmed + live held + requested must not exceed the limit, which is the
// pending capacity target when one exists and physical capacity otherwise (ADR-010,
// ADR-026). Each case isolates one term of that rule.
func TestSeatedHoldCapacity(t *testing.T) {
	cases := []struct {
		name     string
		capacity int32
		// setup creates background demand and returns nothing; it fails the test itself.
		setup   func(t *testing.T, ctx context.Context, st *Postgres, db *sql.DB, org, slot uuid.UUID)
		request int
		wantErr error // nil means the request is granted
	}{
		{
			// A cut to 1 while two seats are held clamps physical capacity at 2 and leaves
			// target 1 pending. One hold then lapses. The request fits the physical value
			// that the pool lock read (0 + 1 + 1 = 2) and exceeds the target (2 > 1).
			name: "pending target", capacity: 4, request: 1, wantErr: ErrUnavailable,
			setup: func(t *testing.T, ctx context.Context, st *Postgres, db *sql.DB, org, slot uuid.UUID) {
				lapsed := heldSeats(t, ctx, st, org, slot, "A/1/9")
				heldSeats(t, ctx, st, org, slot, "A/1/10")
				adj, _, err := st.AdjustCapacity(ctx, org, slot, 1, "staff:test", "cut", uuid.NewString())
				if err != nil || adj.Status != "clamped" || adj.Capacity != 2 || adj.TargetCapacity == nil || *adj.TargetCapacity != 1 {
					t.Fatalf("fixture: cut = %+v, %v; want clamped at 2 with target 1", adj, err)
				}
				if _, err = db.ExecContext(ctx, `UPDATE claims SET expires_at=now()-interval '1 minute' WHERE id=$1`, lapsed.Claim.ID); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			// 1 confirmed + 1 held + 1 requested = 3 = capacity: an exact fill is granted.
			name: "exact fill with confirmed demand", capacity: 3, request: 1,
			setup: func(t *testing.T, ctx context.Context, st *Postgres, db *sql.DB, org, slot uuid.UUID) {
				sold := heldSeats(t, ctx, st, org, slot, "A/1/10")
				if _, err := st.Transition(ctx, org, sold.Claim.ID, "confirmed"); err != nil {
					t.Fatal(err)
				}
				heldSeats(t, ctx, st, org, slot, "A/1/9")
			},
		},
		{
			// 1 confirmed + 1 held + 2 requested = 4 > 3.
			name: "over the ceiling with confirmed demand", capacity: 3, request: 2, wantErr: ErrUnavailable,
			setup: func(t *testing.T, ctx context.Context, st *Postgres, db *sql.DB, org, slot uuid.UUID) {
				sold := heldSeats(t, ctx, st, org, slot, "A/1/10")
				if _, err := st.Transition(ctx, org, sold.Claim.ID, "confirmed"); err != nil {
					t.Fatal(err)
				}
				heldSeats(t, ctx, st, org, slot, "A/1/9")
			},
		},
		{
			// A finalizing claim is live demand: 1 finalizing + 2 requested = 3 > 2.
			name: "finalizing demand", capacity: 2, request: 2, wantErr: ErrUnavailable,
			setup: func(t *testing.T, ctx context.Context, st *Postgres, db *sql.DB, org, slot uuid.UUID) {
				checkout := heldSeats(t, ctx, st, org, slot, "A/1/10")
				if _, err := st.Transition(ctx, org, checkout.Claim.ID, "finalizing"); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			// Demand in ANOTHER pool does not count: this pool is empty, so 0 + 0 + 2 = 2
			// fits. The other pool belongs to the SAME organizer and is full, so a tally
			// without the pool scope refuses, and so does a tally scoped to the organizer.
			// The other pool's demand is written directly, so that no writer runs during
			// setup: the request below is then the first grant either writer makes, on an
			// empty pool.
			name: "other pool demand", capacity: 2, request: 2,
			setup: func(t *testing.T, ctx context.Context, st *Postgres, db *sql.DB, org, slot uuid.UUID) {
				otherSlot := ruleOffRowPoolFor(t, ctx, st, org, 2, 10)
				seedTakenSeats(t, ctx, st, org, otherSlot, []string{"A/1/9", "A/1/10"})
			},
		},
	}
	for _, mode := range seatedHoldModes {
		for _, tc := range cases {
			t.Run(mode.name+"/"+tc.name, func(t *testing.T) {
				ctx, st, db := storeForTest(t, 10*time.Minute)
				org, slot := ruleOffRowPool(t, ctx, st, tc.capacity, 10)
				tc.setup(t, ctx, st, db, org, slot)

				got, err := mode.hold(ctx, st, org, slot, uuid.New(), tc.request, uuid.NewString())
				if tc.wantErr != nil {
					if !errors.Is(err, tc.wantErr) {
						t.Fatalf("err = %v, want %v", err, tc.wantErr)
					}
					return
				}
				if err != nil {
					t.Fatalf("err = %v, want a grant", err)
				}
				if int(got.Claim.Quantity) != tc.request || len(got.Seats) != tc.request {
					t.Fatalf("granted quantity %d with %d seats, want %d", got.Claim.Quantity, len(got.Seats), tc.request)
				}
			})
		}
	}
}

// TestSeatedHoldCapacityUnderContention: the two seated writers share one aggregate
// ceiling under the pool lock. On a capacity-one pool, one request of each mode asks for
// one seat, and the seats are disjoint, so the per-seat unique index cannot refuse either
// one. Only the ceiling, read under the lock after the first commit, can refuse the second.
//
// The queue order is observed, not hoped for. A blocker holds the pool row FOR KEY SHARE,
// which conflicts only with FOR UPDATE: a writer that takes a weaker lock passes it and is
// never observed waiting. The first writer is observed blocked by the blocker, then the
// second is observed blocked by the first, and only then is the blocker released. The
// order is reversed on a fresh pool, so a stale tally in either writer has a case where
// it is the second one.
func TestSeatedHoldCapacityUnderContention(t *testing.T) {
	named := func(ctx context.Context, st *Postgres, org, slot uuid.UUID) (SeatHold, error) {
		// A/1/4 is outside the run that best-available selects first (A/1/1).
		return st.CreateSeatHold(ctx, org, slot, uuid.New(), []string{"A/1/4"}, 0, "EUR", uuid.NewString())
	}
	best := func(ctx context.Context, st *Postgres, org, slot uuid.UUID) (SeatHold, error) {
		return st.CreateBestAvailableSeatHold(ctx, org, slot, uuid.New(), 1, 0, "EUR", uuid.NewString())
	}
	type writer struct {
		name string
		call func(ctx context.Context, st *Postgres, org, slot uuid.UUID) (SeatHold, error)
		seat string
	}
	orders := [][2]writer{
		{{"named", named, "A/1/4"}, {"best-available", best, "A/1/1"}},
		{{"best-available", best, "A/1/1"}, {"named", named, "A/1/4"}},
	}
	for _, order := range orders {
		t.Run(order[0].name+"-first", func(t *testing.T) {
			ctx, st, db := storeForTest(t, 10*time.Minute)
			org, slot := ruleOffRowPool(t, ctx, st, 1, 4)

			blocker, err := db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = blocker.Rollback() })
			var blockerPID int
			if err = blocker.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&blockerPID); err != nil {
				t.Fatal(err)
			}
			if _, err = blocker.ExecContext(ctx, `SELECT 1 FROM inventory_pools WHERE slot_id=$1 FOR KEY SHARE`, slot); err != nil {
				t.Fatal(err)
			}

			var wg sync.WaitGroup
			results := make([]SeatHold, 2)
			errs := make([]error, 2)
			start := func(i int) {
				wg.Add(1)
				go func() {
					defer wg.Done()
					results[i], errs[i] = order[i].call(ctx, st, org, slot)
				}()
			}
			// awaitBlockedBy returns the one backend that `holder` blocks.
			awaitBlockedBy := func(holder int, what string) int {
				deadline := time.Now().Add(10 * time.Second)
				for {
					var pid, n int
					if err := db.QueryRowContext(ctx, `SELECT COALESCE(min(pid),0), count(*) FROM pg_stat_activity
						WHERE datname=current_database() AND $1=ANY(pg_blocking_pids(pid))`, holder).Scan(&pid, &n); err != nil {
						t.Fatal(err)
					}
					if n == 1 {
						return pid
					}
					if n > 1 || time.Now().After(deadline) {
						_ = blocker.Rollback()
						wg.Wait()
						t.Fatalf("%s: %d backends blocked by pid %d, want exactly 1", what, n, holder)
					}
					time.Sleep(10 * time.Millisecond)
				}
			}

			start(0)
			firstPID := awaitBlockedBy(blockerPID, order[0].name+" waiting on the blocker")
			start(1)
			awaitBlockedBy(firstPID, order[1].name+" waiting on "+order[0].name)
			if err = blocker.Rollback(); err != nil {
				t.Fatal(err)
			}
			wg.Wait()

			if errs[0] != nil || len(results[0].Seats) != 1 || results[0].Seats[0] != order[0].seat {
				t.Fatalf("first writer (%s): seats %v, err %v; want a grant of %s", order[0].name, results[0].Seats, errs[0], order[0].seat)
			}
			if !errors.Is(errs[1], ErrUnavailable) {
				t.Fatalf("second writer (%s): seats %v, err %v; want ErrUnavailable", order[1].name, results[1].Seats, errs[1])
			}
			var claims, quantity, live int
			if err = db.QueryRowContext(ctx, `SELECT count(*), COALESCE(sum(quantity),0),
					(SELECT count(*) FROM claim_seats WHERE pool_id=$1 AND released_at IS NULL)
				FROM claims WHERE pool_id=$1`, slot).Scan(&claims, &quantity, &live); err != nil {
				t.Fatal(err)
			}
			if claims != 1 || quantity != 1 || live != 1 {
				t.Fatalf("persisted admissions: %d claims, quantity %d, %d live seats; want 1, 1, 1", claims, quantity, live)
			}
		})
	}
}

// Two requests with one key for two performances take different pool locks, so only the unique index stops the
// second one. It must say that the key is used, which the API answers with 409, and not fail as an unknown error.
// The first request holds its row uncommitted until the second one waits for it.
func TestASeatHoldThatLosesAKeyRaceIsAnIdempotencyConflict(t *testing.T) {
	holds := map[string]func(ctx context.Context, st *Postgres, org, slot uuid.UUID, seat, key string) (SeatHold, error){
		"named seats": func(ctx context.Context, st *Postgres, org, slot uuid.UUID, seat, key string) (SeatHold, error) {
			return st.CreateSeatHold(ctx, org, slot, uuid.New(), []string{seat}, 0, "EUR", key)
		},
		"best available": func(ctx context.Context, st *Postgres, org, slot uuid.UUID, _, key string) (SeatHold, error) {
			return st.CreateBestAvailableSeatHold(ctx, org, slot, uuid.New(), 1, 0, "EUR", key)
		},
	}
	for name, hold := range holds {
		t.Run(name, func(t *testing.T) {
			ctx, st, db := storeForTest(t, 10*time.Minute)
			org, slot, seat := seededBestAvailablePool(t, ctx, st, 1, 4)
			other := uuid.New()
			if err := st.ProvisionSeated(ctx, uuid.New(), other, org, uuid.New(), 4, false, nil); err != nil {
				t.Fatal(err)
			}
			first, err := db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = first.Rollback() }()
			var pid int
			if err := first.QueryRowContext(ctx, `INSERT INTO claims(id,organizer_id,pool_id,ticket_type_id,quantity,unit_amount,currency,status,expires_at,idempotency_key,request_fingerprint,claim_kind)
				VALUES($1,$2,$3,$4,1,0,'EUR','held',now()+interval '10 minutes','one-key','first','buyer') RETURNING pg_backend_pid()`,
				uuid.New(), org, other, uuid.New()).Scan(&pid); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() {
				_, err := hold(ctx, st, org, slot, seat(1, 1), "one-key")
				done <- err
			}()
			for waiting := false; !waiting; time.Sleep(10 * time.Millisecond) {
				if err := db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE $1 = ANY(pg_blocking_pids(pid)))`, pid).Scan(&waiting); err != nil {
					t.Fatal(err)
				}
			}
			if err := first.Commit(); err != nil {
				t.Fatal(err)
			}
			if err := <-done; !errors.Is(err, ErrIdempotency) {
				t.Errorf("err = %v, want ErrIdempotency", err)
			}
		})
	}
}

// A database failure is not the answer "this claim has no seats". With that answer the caller leaves the seat pins
// in Catalog and nothing says so.
func TestSeatPinRefReportsADatabaseFailure(t *testing.T) {
	ctx, st, db := storeForTest(t, 10*time.Minute)
	org, slot, _ := provisionedSeated(t, ctx, st, 4)
	hold, err := st.CreateSeatHold(ctx, org, slot, uuid.New(), []string{"A/1/1"}, 0, "EUR", "k1")
	if err != nil {
		t.Fatal(err)
	}
	if ref, ok, err := st.SeatPinRef(ctx, org, hold.Claim.ID); err != nil || !ok || len(ref.Seats) != 1 {
		t.Fatalf("pin reference = %+v, %t, %v, want one seat", ref, ok, err)
	}
	if _, ok, err := st.SeatPinRef(ctx, org, uuid.New()); err != nil || ok {
		t.Errorf("unknown claim: found = %t, err = %v, want neither", ok, err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.SeatPinRef(ctx, org, hold.Claim.ID); err == nil {
		t.Error("a closed database gave no error")
	}
}
