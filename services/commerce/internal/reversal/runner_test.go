package reversal

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"

	"ticketing/services/commerce/internal/store"
	"ticketing/shared/obs"
)

// The runner's DECISIONS live here, against fake ports: which rows get released with
// progress, which get abandoned, which are driven at all, and what a shutdown does. Every
// SQL predicate — eligibility, the lease, the claim fence, the backoff, parking — lives in
// the store's PostgreSQL smoke tests instead, because a fake that enforces in Go what the
// shipped SQL must enforce proves only that the fake and the runner agree.

type call struct {
	refund     store.Refund
	progressed bool
	cause      string
	refused    bool
}

type fakeStore struct {
	// rows is the DURABLE state, as the database would hold it. Release consults it rather
	// than trusting the claimant, which is the whole point of ai-review F2.
	rows      map[uuid.UUID]store.Refund
	batches   [][]store.ClaimedReversal
	claims    int
	released  []call
	finished  []uuid.UUID
	abandoned []uuid.UUID
	// abandonedLive records, per abandon, whether the context carried a deadline. The
	// shutdown path detaches with a 5s timeout; the already-driven path must use the
	// caller's. A test that only counts abandons cannot tell them apart.
	abandonedLive []bool
	claimErr      error

	voidBatches                   [][]store.ClaimedVoid
	releasedVoids                 []releasedVoid
	finishedVoids, abandonedVoids []uuid.UUID
}

type releasedVoid struct {
	id                        uuid.UUID
	voided, returned, refused bool
	cause                     string
}

func (f *fakeStore) ClaimVoids(context.Context, int, time.Duration) ([]store.ClaimedVoid, error) {
	if len(f.voidBatches) == 0 {
		return nil, nil
	}
	b := f.voidBatches[0]
	f.voidBatches = f.voidBatches[1:]
	return b, nil
}

func (f *fakeStore) ReleaseVoid(_ context.Context, _, voidID, _ uuid.UUID, voided, returned, refused bool, cause string) error {
	f.releasedVoids = append(f.releasedVoids, releasedVoid{voidID, voided, returned, refused, cause})
	return nil
}

func (f *fakeStore) FinishVoid(_ context.Context, _, voidID, _ uuid.UUID) error {
	f.finishedVoids = append(f.finishedVoids, voidID)
	return nil
}

func (f *fakeStore) AbandonVoid(ctx context.Context, _, voidID, _ uuid.UUID) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	f.abandonedVoids = append(f.abandonedVoids, voidID)
	return nil
}

func (f *fakeStore) Claim(_ context.Context, _ int, _ time.Duration) ([]store.ClaimedReversal, error) {
	if f.claimErr != nil {
		return nil, f.claimErr
	}
	f.claims++
	if len(f.batches) == 0 {
		return nil, nil
	}
	b := f.batches[0]
	f.batches = f.batches[1:]
	return b, nil
}

// Release mirrors the real signature: it is told what the claimant OBSERVED at claim time
// and decides progress itself. The fake reproduces the store's rule — progress is measured
// against the row as it stands now, not against the claimant's after-value — so a test can
// exercise the case that motivated it: someone else discharged an obligation while this
// claimant's own call failed.
func (f *fakeStore) Release(ctx context.Context, _, refundID, _ uuid.UUID, voidedAtClaim, capacityAtClaim, refused bool, cause string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	row := f.rows[refundID]
	progressed := (row.TicketsVoided && !voidedAtClaim) || (row.CapacityReturned && !capacityAtClaim)
	f.released = append(f.released, call{refund: store.Refund{ID: refundID}, progressed: progressed, refused: refused, cause: cause})
	return nil
}

func (f *fakeStore) Finish(ctx context.Context, _, refundID, _ uuid.UUID) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	f.finished = append(f.finished, refundID)
	return nil
}

// Abandon honours the context it is given. That is deliberate and load-bearing: the real
// store write fails on a cancelled context, so a fake that ignores ctx cannot tell a
// shutdown release that lands from one that silently does not — and the whole point of the
// abandon path is that it runs on a context detached from the cancelled one.
func (f *fakeStore) Abandon(ctx context.Context, _, refundID, _ uuid.UUID) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	f.abandoned = append(f.abandoned, refundID)
	_, hasDeadline := ctx.Deadline()
	f.abandonedLive = append(f.abandonedLive, !hasDeadline)
	return nil
}

func (f *fakeStore) Backlog(context.Context) (store.ReversalBacklog, error) {
	return store.ReversalBacklog{}, nil
}

// fakeReverser answers with whatever state the drive is said to have reached. It never
// errors, exactly like the real DriveReversal.
type fakeReverser struct {
	after map[uuid.UUID]store.Refund
	seen  []store.Refund
	voids map[uuid.UUID]store.OrderVoid
}

func (f *fakeReverser) DriveVoid(_ context.Context, in store.OrderVoid) store.OrderVoid {
	if out, ok := f.voids[in.ID]; ok {
		return out
	}
	return in
}

func (f *fakeReverser) DriveReversal(_ context.Context, in store.Refund) store.Refund {
	f.seen = append(f.seen, in)
	if out, ok := f.after[in.ID]; ok {
		return out
	}
	return in
}

func outstanding(id uuid.UUID, voided, returned bool, attempts int) store.ClaimedReversal {
	return store.ClaimedReversal{
		Refund: store.Refund{
			ID: id, OrderID: uuid.New(), OrganizerID: uuid.New(), Quantity: 2,
			Status: "completed", Completed: true, HoldID: uuid.New(),
			TicketsVoided: voided, CapacityReturned: returned,
		},
		ClaimID: uuid.New(), Attempts: attempts,
	}
}

func runner(st Store, rev Reverser) *Runner {
	return New(st, rev, time.Minute, 8, time.Minute, nil)
}

// storeWith builds a fake whose DURABLE rows already hold `rows` — the state the database
// would be in when Release consults it. Separating this from the reverser's answer is what
// lets a test say "someone else discharged this while my own call failed".
func storeWith(batch []store.ClaimedReversal, rows map[uuid.UUID]store.Refund) *fakeStore {
	if rows == nil {
		rows = map[uuid.UUID]store.Refund{}
	}
	return &fakeStore{rows: rows, batches: [][]store.ClaimedReversal{batch}}
}

// A reversal that completes is finished, not released: nothing should schedule another
// attempt at an obligation that is discharged.
func TestACompletedReversalIsFinished(t *testing.T) {
	id := uuid.New()
	claimed := outstanding(id, false, false, 1)
	done := claimed.Refund
	done.TicketsVoided, done.CapacityReturned = true, true

	st := storeWith([]store.ClaimedReversal{claimed}, nil)
	rev := &fakeReverser{after: map[uuid.UUID]store.Refund{id: done}}

	if got := runner(st, rev).RunOnce(context.Background()); got != 1 {
		t.Fatalf("resolved = %d, want 1", got)
	}
	if len(st.finished) != 1 || st.finished[0] != id {
		t.Fatalf("finished = %v, want [%v]", st.finished, id)
	}
	if len(st.released) != 0 {
		t.Fatalf("a discharged reversal was released for another attempt: %v", st.released)
	}
}

// Discharging ONE of two obligations is progress. Without this a refund whose voiding
// succeeds and whose capacity return keeps failing spends its whole budget on the half
// that already works, and parks a row that is recovering.
func TestDischargingOneObligationCountsAsProgress(t *testing.T) {
	id := uuid.New()
	claimed := outstanding(id, false, false, 3)
	half := claimed.Refund
	half.TicketsVoided = true // capacity still outstanding

	st := storeWith([]store.ClaimedReversal{claimed}, map[uuid.UUID]store.Refund{id: half})
	rev := &fakeReverser{after: map[uuid.UUID]store.Refund{id: half}}

	runner(st, rev).RunOnce(context.Background())

	if len(st.finished) != 0 {
		t.Fatalf("a half-discharged reversal was finished: %v", st.finished)
	}
	if len(st.released) != 1 {
		t.Fatalf("released = %d calls, want 1", len(st.released))
	}
	if !st.released[0].progressed {
		t.Fatal("discharging the voiding half was not reported as progress, so the attempt " +
			"budget will not reset and a recovering refund can park")
	}
}

// The other half of progress, and the one a test written only around the ticket's headline
// case (access down) misses: voiding was already discharged by an earlier pass, and THIS
// pass discharged the capacity return. A `Progressed` that only looks at voiding reports no
// progress here and spends budget on a refund that is actively recovering.
func TestDischargingTheCapacityHalfAloneCountsAsProgress(t *testing.T) {
	id := uuid.New()
	claimed := outstanding(id, true, false, 3) // voided earlier, capacity still owed
	// The capacity return lands, but the row is NOT complete afterwards — voiding was
	// recorded by an earlier pass and the drive answers with only what it did. This is the
	// arrangement that reaches Release rather than Finish, so the capacity half of the
	// progress rule is actually exercised.
	durable := claimed.Refund
	durable.CapacityReturned = true
	drove := claimed.Refund
	drove.TicketsVoided = false // this claimant could not confirm voiding this pass
	drove.CapacityReturned = true

	st := storeWith([]store.ClaimedReversal{claimed}, map[uuid.UUID]store.Refund{id: durable})
	rev := &fakeReverser{after: map[uuid.UUID]store.Refund{id: drove}}

	runner(st, rev).RunOnce(context.Background())

	if len(st.released) != 1 {
		t.Fatalf("released = %d calls, want 1", len(st.released))
	}
	if !st.released[0].progressed {
		t.Fatal("discharging the capacity half was not reported as progress: a refund whose " +
			"voiding landed earlier and whose capacity lands now would spend budget while recovering")
	}
}

// ai-review F2: progress is whatever the DATABASE shows, not what this claimant managed.
// The staff refund endpoint and the cancellation runner drive the same reversal without
// taking this lease, so a replay can persist a discharge while this claimant's own call
// fails. Calling that "no progress" parks a row that just advanced — and at the budget
// boundary it parks it permanently, with the remaining obligation owed and nothing driving.
func TestProgressIsReadFromTheRowNotFromThisClaimantsResult(t *testing.T) {
	id := uuid.New()
	claimed := outstanding(id, false, false, store.MaxReversalAttempts-1)
	// Someone else voided the tickets while this claimant was mid-flight.
	durable := claimed.Refund
	durable.TicketsVoided = true

	st := storeWith([]store.ClaimedReversal{claimed}, map[uuid.UUID]store.Refund{id: durable})
	// This claimant's own drive achieved nothing: its access call failed.
	rev := &fakeReverser{}

	runner(st, rev).RunOnce(context.Background())

	if len(st.released) != 1 {
		t.Fatalf("released = %d calls, want 1", len(st.released))
	}
	if !st.released[0].progressed {
		t.Fatal("a concurrent replay discharged an obligation and this pass reported no " +
			"progress: at the budget boundary that parks a refund that is recovering, and " +
			"its remaining obligation is then owed with nothing driving it")
	}
}

// A pass that discharges nothing is not progress, and must say so — that is what spends
// the budget and eventually parks a permanently refused obligation.
func TestAPassThatDischargesNothingIsNotProgress(t *testing.T) {
	id := uuid.New()
	claimed := outstanding(id, true, false, 4) // voided already; capacity refused forever

	st := storeWith([]store.ClaimedReversal{claimed}, nil)
	rev := &fakeReverser{} // returns its input unchanged: nothing moved

	runner(st, rev).RunOnce(context.Background())

	if len(st.released) != 1 {
		t.Fatalf("released = %d calls, want 1", len(st.released))
	}
	if st.released[0].progressed {
		t.Fatal("a pass that discharged nothing reported progress, which resets the budget " +
			"and makes a permanently refused obligation retry forever")
	}
	if st.released[0].cause == "" {
		t.Fatal("a row released without progress recorded no reason, so an operator reading " +
			"the parked row cannot tell what kept failing")
	}
}

// Shutdown mid-batch: the rest of the claim is handed back undriven, so it costs nothing.
// A row must not reach its first real failure with budget already spent on work that never
// happened.
//
// Nothing is refunded, because nothing was charged: this runner has always charged on
// release rather than at claim. (The comment here used to say the attempt "charged at claim
// time comes back with it", which described the OTHER two runners' old accounting and was
// never true of this one. TKT-300 moved those two onto this rule and corrected this line.)
func TestShutdownAbandonsUndrivenClaims(t *testing.T) {
	first, second := uuid.New(), uuid.New()
	st := &fakeStore{batches: [][]store.ClaimedReversal{{
		outstanding(first, false, false, 0),
		outstanding(second, false, false, 0),
	}}}
	done := store.Refund{ID: first, TicketsVoided: true, CapacityReturned: true}
	rev := &fakeReverser{after: map[uuid.UUID]store.Refund{first: done}}

	ctx, cancel := context.WithCancel(context.Background())
	// Cancel as soon as the first row has been driven, so the second is claimed-but-undriven.
	r := New(st, reverserFunc(func(c context.Context, in store.Refund) store.Refund {
		out := rev.DriveReversal(c, in)
		cancel()
		return out
	}), time.Minute, 8, time.Minute, nil)

	r.RunOnce(ctx)

	if len(st.abandoned) != 1 || st.abandoned[0] != second {
		t.Fatalf("abandoned = %v, want [%v]: an undriven claim must be handed back, not left "+
			"leased for the whole lease while its obligation stays outstanding", st.abandoned, second)
	}
	if len(rev.seen) != 1 {
		t.Fatalf("drove %d refunds after cancellation, want 1", len(rev.seen))
	}
}

// The abandon path runs on a context detached from the cancelled one — reusing the
// caller's would fail every one of these writes and defeat the point.
func TestAbandonSurvivesACancelledContext(t *testing.T) {
	id := uuid.New()
	st := &fakeStore{batches: [][]store.ClaimedReversal{{outstanding(id, false, false, 0)}}}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	New(st, &fakeReverser{}, time.Minute, 8, time.Minute, nil).RunOnce(ctx)

	if len(st.abandoned) != 1 {
		t.Fatalf("abandoned = %v, want one row: a shutdown release that rides the cancelled "+
			"context never lands", st.abandoned)
	}
}

// A lease must cover every sequential call in its batch. The claim token fences the
// database write, but it cannot stop a second claimant from repeating an outbound call.
func TestTheLeaseOutlastsTheBatchItProtects(t *testing.T) {
	for _, batch := range []int{1, 8, 16, 64} {
		worstCase := time.Duration(batch) * MaxCallsPerRefund * obs.ClientTimeout
		got, err := LeaseFor(batch, obs.ClientTimeout)
		if err != nil {
			t.Fatal(err)
		}
		if got <= worstCase {
			t.Fatalf("batch %d: lease %s does not outlast its own worst case %s — a second "+
				"replica can reclaim rows this pass is still driving", batch, got, worstCase)
		}
	}
}

// ai-review pass 2: one drive per refund per pass, even when the queue keeps offering it.
//
// A released row becomes due again after its floor or its backoff, and both can be shorter
// than a slow batch takes, so a drain that only re-claimed would drive the same refund
// repeatedly inside one pass — at the extreme spending its whole budget and parking it
// there. The fake here models exactly that hostile queue: every batch is FULL and offers the
// same refund again.
//
// Asserting on the drive count is what makes this catch the defect; the previous version
// asserted only that next_attempt_at was in the future, which the old code satisfied while
// still re-driving.
func TestARefundIsDrivenAtMostOncePerPass(t *testing.T) {
	id := uuid.New()
	row := outstanding(id, false, false, 0)
	st := &fakeStore{
		rows: map[uuid.UUID]store.Refund{},
		// Three full batches (batch size 1), all offering the same refund — the shape a
		// re-claim inside one pass produces.
		batches: [][]store.ClaimedReversal{{row}, {row}, {row}},
	}
	rev := &fakeReverser{} // never discharges anything: the row stays outstanding

	New(st, rev, time.Minute, 1, time.Minute, nil).RunOnce(context.Background())

	if len(rev.seen) != 1 {
		t.Fatalf("drove the same refund %d times in one pass, want 1: a row can spend its "+
			"whole attempt budget and park inside a single drain", len(rev.seen))
	}
	if len(st.released) != 1 {
		t.Fatalf("released %d times, want 1: each re-drive charges another attempt", len(st.released))
	}
	// The re-offered claims must be handed back UNDRIVEN rather than silently dropped, or
	// they sit leased until the lease lapses while their obligation is overdue.
	if len(st.abandoned) == 0 {
		t.Fatal("a claim re-offered within the same pass was neither driven nor abandoned, " +
			"so it stays leased for no reason")
	}
	// And handed back on the CALLER's context. abandonUndriven detaches from the caller
	// because a shutdown's context is already cancelled; borrowing that here would mislabel
	// normal operation as a shutdown and swallow a real failure behind an unrelated 5s
	// timeout. The fake records which context each abandon arrived on, so the two paths are
	// distinguishable rather than merely both "an abandon happened".
	for _, live := range st.abandonedLive {
		if !live {
			t.Fatal("a claim skipped as already-driven was handed back on a DETACHED context: " +
				"that path exists for shutdown, and using it here hides failures and logs " +
				"normal operation as a shutdown")
		}
	}
}

// endlessStore always answers with a FULL batch of brand-new refunds — a queue arriving at
// or above processing rate, which the scripted-batch fake above cannot represent because it
// runs out of batches. This is the shape that made an unbounded drain a memory defect
// (ai-review pass 3): a loop with no bound never returns, so its per-pass dedup set grows for
// the life of the process and the ticker never fires again.
type endlessStore struct {
	Store
	claims int
}

func (e *endlessStore) ClaimVoids(context.Context, int, time.Duration) ([]store.ClaimedVoid, error) {
	return nil, nil
}

func (e *endlessStore) Claim(_ context.Context, limit int, _ time.Duration) ([]store.ClaimedReversal, error) {
	e.claims++
	batch := make([]store.ClaimedReversal, limit)
	for i := range batch {
		batch[i] = outstanding(uuid.New(), false, false, 0)
	}
	return batch, nil
}

func (e *endlessStore) Release(context.Context, uuid.UUID, uuid.UUID, uuid.UUID, bool, bool, bool, string) error {
	return nil
}
func (e *endlessStore) Finish(context.Context, uuid.UUID, uuid.UUID, uuid.UUID) error  { return nil }
func (e *endlessStore) Abandon(context.Context, uuid.UUID, uuid.UUID, uuid.UUID) error { return nil }
func (e *endlessStore) Backlog(context.Context) (store.ReversalBacklog, error) {
	return store.ReversalBacklog{}, nil
}

// ai-review pass 3: a pass ENDS, even against a queue that never runs dry.
//
// Without the bound this test does not fail — it hangs, which is the honest shape of the
// defect: the drain never returns, so the runner's ticker never fires again and the dedup set
// grows until the process dies. The assertion on the claim count is what pins the bound
// itself; `go test`'s timeout is what catches its absence.
func TestAPassIsBoundedAgainstAQueueThatNeverEmpties(t *testing.T) {
	st := &endlessStore{}
	New(st, &fakeReverser{}, time.Minute, 4, time.Minute, nil).RunOnce(context.Background())

	if st.claims != MaxBatchesPerPass {
		t.Fatalf("claimed %d batches, want exactly %d: an unbounded drain never returns, so "+
			"the ticker stops firing and the per-pass dedup set grows without limit",
			st.claims, MaxBatchesPerPass)
	}
}

// cancellingStore cancels the caller the instant a duplicate hand-back is attempted, which
// is the race the ctx.Err() check above the call cannot close: the check and the write are
// not atomic, so a shutdown can land between them.
type cancellingStore struct {
	fakeStore
	cancel  func()
	armed   bool
	attempt int
}

func (c *cancellingStore) Abandon(ctx context.Context, org, refundID, claimID uuid.UUID) error {
	c.attempt++
	if c.armed && c.attempt == 1 {
		// Fire the shutdown, then answer as the real store would on a dead context.
		c.cancel()
		return context.Canceled
	}
	return c.fakeStore.Abandon(ctx, org, refundID, claimID)
}

// ai-review pass 4: a shutdown racing a duplicate hand-back must not strand the row.
//
// Losing this race leaves an already-driven but still-outstanding refund LEASED for the full
// lease — about 17 minutes at the defaults — with its tickets possibly still admitting. The
// fallback to the detached path is what closes it, and it is the case that path exists for.
func TestACancellationDuringDuplicateHandBackStillReleasesTheClaim(t *testing.T) {
	id := uuid.New()
	row := outstanding(id, false, false, 0)
	ctx, cancel := context.WithCancel(context.Background())

	st := &cancellingStore{
		fakeStore: fakeStore{
			rows:    map[uuid.UUID]store.Refund{},
			batches: [][]store.ClaimedReversal{{row}, {row}},
		},
		cancel: cancel,
		armed:  true,
	}
	New(st, &fakeReverser{}, time.Minute, 1, time.Minute, nil).RunOnce(ctx)

	if len(st.abandoned) == 0 {
		t.Fatal("a duplicate hand-back that lost the shutdown race left the refund leased: " +
			"its obligation stays outstanding for the whole lease, with nothing driving it")
	}
	// The recovery must go through the DETACHED path — the caller's context is dead, so a
	// retry on it would fail identically and prove nothing.
	var detached bool
	for _, live := range st.abandonedLive {
		if !live {
			detached = true
		}
	}
	if !detached {
		t.Fatal("the fallback did not use the detached context, so it cannot have succeeded " +
			"against a cancelled caller")
	}
}

// A claim error ends the pass rather than spinning.
func TestAClaimFailureEndsThePass(t *testing.T) {
	st := &fakeStore{claimErr: errors.New("database is down")}
	if got := runner(st, &fakeReverser{}).RunOnce(context.Background()); got != 0 {
		t.Fatalf("resolved = %d, want 0", got)
	}
}

// The runner drains: a FULL batch is followed by another claim, so a backlog deeper than
// one batch is not left waiting a whole interval per batch — which after a long outage is
// exactly when the backlog is deepest.
//
// The batch here is size 1 so that a one-row claim IS a full batch. With the runner's
// default batch of 8 a single row is a short batch, which correctly ends the drain, and the
// test would be asserting the opposite of what it names.
func TestAFullBatchIsFollowedByAnotherClaim(t *testing.T) {
	a, b := uuid.New(), uuid.New()
	st := &fakeStore{batches: [][]store.ClaimedReversal{
		{outstanding(a, false, false, 0)},
		{outstanding(b, false, false, 0)},
	}}
	New(st, &fakeReverser{}, time.Minute, 1, time.Minute, nil).RunOnce(context.Background())
	if st.claims < 3 {
		t.Fatalf("claimed %d times, want at least 3 (two full batches plus the empty one that "+
			"ends the drain): a backlog deeper than one batch waits a whole interval", st.claims)
	}
}

// The mirror of the test above, and the reason the drain terminates: a SHORT batch means
// the queue is drained, so the pass stops rather than issuing a claim that can only come
// back empty. Without this the runner does one wasted round-trip per pass, forever.
func TestAShortBatchEndsThePass(t *testing.T) {
	st := &fakeStore{batches: [][]store.ClaimedReversal{
		{outstanding(uuid.New(), false, false, 0)},
	}}
	New(st, &fakeReverser{}, time.Minute, 8, time.Minute, nil).RunOnce(context.Background())
	if st.claims != 1 {
		t.Fatalf("claimed %d times, want exactly 1: a batch shorter than the limit already "+
			"proves the queue is empty", st.claims)
	}
}

type reverserFunc func(context.Context, store.Refund) store.Refund

func (f reverserFunc) DriveReversal(ctx context.Context, in store.Refund) store.Refund {
	return f(ctx, in)
}

func (f reverserFunc) DriveVoid(_ context.Context, in store.OrderVoid) store.OrderVoid { return in }

// A void owes the same two obligations as a refund and gets the same three answers. The refund queue must not see
// any of them.
func TestVoidsAreFinishedOrReleasedByWhatTheDriveAchieved(t *testing.T) {
	claimed := func(voided bool) store.ClaimedVoid {
		return store.ClaimedVoid{ClaimID: uuid.New(), Void: store.OrderVoid{ID: uuid.New(), OrganizerID: uuid.New(), TicketsVoided: voided}}
	}
	complete, half, none := claimed(false), claimed(false), claimed(false)
	done, partly := complete.Void, half.Void
	done.TicketsVoided, done.CapacityReturned = true, true
	partly.TicketsVoided = true
	partly.ReversalRefused = true
	st := storeWith(nil, nil)
	st.voidBatches = [][]store.ClaimedVoid{{complete, half, none}}
	rev := &fakeReverser{voids: map[uuid.UUID]store.OrderVoid{done.ID: done, partly.ID: partly}}

	if got := runner(st, rev).RunOnce(context.Background()); got != 1 {
		t.Errorf("resolved = %d, want 1", got)
	}
	if len(st.finishedVoids) != 1 || st.finishedVoids[0] != done.ID {
		t.Errorf("finished voids = %v, want only %v", st.finishedVoids, done.ID)
	}
	// The flags are the ones seen AT CLAIM TIME: the store compares them with the row to find progress.
	want := []releasedVoid{{half.Void.ID, false, false, true, "capacity return outstanding"}, {none.Void.ID, false, false, false, "ticket voiding outstanding"}}
	if !slices.Equal(st.releasedVoids, want) {
		t.Errorf("released voids = %+v, want %+v", st.releasedVoids, want)
	}
	if len(st.finished)+len(st.released)+len(st.abandoned) != 0 {
		t.Errorf("a void changed the refund queue: finished %v, released %v, abandoned %v", st.finished, st.released, st.abandoned)
	}
}

func TestAShutdownHandsAnUndrivenVoidBack(t *testing.T) {
	c := store.ClaimedVoid{ClaimID: uuid.New(), Void: store.OrderVoid{ID: uuid.New(), OrganizerID: uuid.New()}}
	st := storeWith(nil, nil)
	st.voidBatches = [][]store.ClaimedVoid{{c}}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	runner(st, &fakeReverser{}).RunOnce(ctx)
	if len(st.abandonedVoids) != 1 || st.abandonedVoids[0] != c.Void.ID {
		t.Errorf("abandoned voids = %v, want %v", st.abandonedVoids, c.Void.ID)
	}
}

// A shutdown that lands during a drive cancels the context of the write that ends it. The lease must still go, or
// the row waits for the full lease, which is about 17 minutes at the defaults.
func TestAShutdownDuringADriveStillEndsTheClaim(t *testing.T) {
	for name, complete := range map[string]bool{"finished": true, "released": false} {
		t.Run(name, func(t *testing.T) {
			id := uuid.New()
			st := storeWith([]store.ClaimedReversal{outstanding(id, false, false, 0)}, nil)
			ctx, cancel := context.WithCancel(context.Background())
			New(st, reverserFunc(func(_ context.Context, in store.Refund) store.Refund {
				cancel()
				in.TicketsVoided, in.CapacityReturned = complete, complete
				return in
			}), time.Minute, 8, time.Minute, nil).RunOnce(ctx)
			if finished, released := len(st.finished) == 1, len(st.released) == 1; finished != complete || released == complete {
				t.Errorf("finished = %v, released = %v", st.finished, st.released)
			}
		})
	}
}

// Only the store parks a row, and only for a refusal, so the runner must pass on what the drive heard.
func TestTheRunnerReportsARefusal(t *testing.T) {
	for _, refused := range []bool{true, false} {
		c := outstanding(uuid.New(), false, false, 0)
		after := c.Refund
		after.ReversalRefused = refused
		st := storeWith([]store.ClaimedReversal{c}, nil)
		runner(st, &fakeReverser{after: map[uuid.UUID]store.Refund{c.Refund.ID: after}}).RunOnce(context.Background())
		if len(st.released) != 1 || st.released[0].refused != refused {
			t.Errorf("refused = %t: released %+v", refused, st.released)
		}
	}
}
