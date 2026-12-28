// Package reversal drives outstanding refund reversal obligations to completion (TKT-163,
// ADR-062).
//
// ADR-038 §7 shipped the reversal as "visible and retryable" with nothing retrying it: a
// refund whose money moved but whose tickets were not voided — access down, ACCESS_URL
// unset, or issuance not caught up (503) — stayed outstanding until a human replayed the
// idempotency key, and the caller got a 200 telling it nothing was owed. §7 recorded a
// leased runner as designed and rejected, on the grounds that nobody had stated the
// requirement, and noted that "adding one later is additive". This is that later.
//
// It copies `internal/recovery`'s lifecycle — claim under a lease, work outside the
// transaction, release what it did not finish — rather than merging into it or into
// `internal/bulkrefund`: those have different eligibility and different terminal states,
// and bulkrefund only ever sees orders enumerated into a cancellation book, so an ordinary
// staff refund with a stuck obligation is invisible to it (ADR-040 also makes obligations
// on refunds a run does not own terminal rather than repaired).
//
// It composes NO reversal of its own. Every obligation is discharged through the same
// refunds.Service.DriveReversal the staff endpoint and the bulk runner already use, which
// is idempotent, never errors, and enforces the void-before-capacity ordering that is a
// safety property rather than a preference (ADR-038 §1). One reversal path, three callers.
package reversal

import (
	"context"
	"log/slog"
	"time"

	"github.com/google/uuid"

	"ticketing/services/commerce/internal/store"
	"ticketing/services/commerce/internal/worklease"
)

// Store is the durable state the runner decides against. A port rather than a *sql.DB so
// the decision table can be exercised against fakes; the SQL predicates it stands for —
// eligibility, the lease, the claim fence, the backoff, parking — are covered against real
// PostgreSQL by the store's smoke tests, because that is the tier those mechanisms live at.
type Store interface {
	Claim(ctx context.Context, limit int, lease time.Duration) ([]store.ClaimedReversal, error)
	// Release takes the obligations as OBSERVED AT CLAIM TIME and decides progress in SQL
	// against the row as it stands. It does not take a `progressed bool`: this runner does
	// not hold a monopoly on discharging a reversal, so a verdict computed from its own
	// before/after would be wrong exactly when a concurrent replay helped.
	Release(ctx context.Context, org, refundID, claimID uuid.UUID, voidedAtClaim, capacityAtClaim, refused bool, cause string) error
	Finish(ctx context.Context, org, refundID, claimID uuid.UUID) error
	Abandon(ctx context.Context, org, refundID, claimID uuid.UUID) error
	Backlog(ctx context.Context) (store.ReversalBacklog, error)

	// The same four operations for comped-order voids, which owe the same two obligations.
	ClaimVoids(ctx context.Context, limit int, lease time.Duration) ([]store.ClaimedVoid, error)
	ReleaseVoid(ctx context.Context, org, voidID, claimID uuid.UUID, voidedAtClaim, capacityAtClaim, refused bool, cause string) error
	FinishVoid(ctx context.Context, org, voidID, claimID uuid.UUID) error
	AbandonVoid(ctx context.Context, org, voidID, claimID uuid.UUID) error
}

// Reverser is the shared reversal unit (internal/refunds). Neither method moves money: this
// runner must never be able to, and a port that cannot express a refund is a
// stronger guarantee of that than a comment saying it does not.
type Reverser interface {
	DriveReversal(ctx context.Context, refund store.Refund) store.Refund
	DriveVoid(ctx context.Context, void store.OrderVoid) store.OrderVoid
}

// MaxCallsPerRefund is the longest external-call chain one refund or void can drive: the access
// void, then the inventory capacity return. LeaseFor derives from it, so the lease and the
// chain grow together rather than drifting apart.
const MaxCallsPerRefund = 2

// LeaseFor sizes a sequential batch from the refund service client's timeout.
func LeaseFor(batch int, callTimeout time.Duration) (time.Duration, error) {
	if batch <= 0 {
		batch = 1
	}
	if callTimeout <= 0 {
		callTimeout = 30 * time.Second
	}
	return worklease.ForBatch(batch, MaxCallsPerRefund, callTimeout, 60*time.Second)
}

// Runner reconciles the outstanding reversals of refunds and comped-order voids.
type Runner struct {
	store    Store
	reverser Reverser
	interval time.Duration
	batch    int
	lease    time.Duration
	log      *slog.Logger
}

func New(st Store, rev Reverser, interval time.Duration, batch int, lease time.Duration, log *slog.Logger) *Runner {
	if interval <= 0 {
		interval = time.Minute
	}
	if batch <= 0 {
		batch = 16
	}
	if log == nil {
		log = slog.Default()
	}
	return &Runner{store: st, reverser: rev, interval: interval, batch: batch, lease: lease, log: log}
}

// Run drives until ctx is cancelled, starting with one pass immediately: on restart, the
// obligations stranded by the process that died are the whole point, and waiting an
// interval to notice them leaves refunded tickets admitting for no reason.
func (r *Runner) Run(ctx context.Context) {
	r.RunOnce(ctx)
	t := time.NewTicker(r.interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			r.RunOnce(ctx)
		}
	}
}

// MaxBatchesPerPass bounds one drain. It keeps the loop's per-pass `driven` map finite and
// guarantees that a continuously replenished queue cannot monopolize the runner.
//
// What is left undrained is not lost: it is claimable, and the next tick is a minute away
// at most. The number is deliberately generous — 64 batches of 16 is 1024 refunds per pass
// — because the common case is a backlog far smaller than one batch and the bound should
// only ever bite on a genuinely pathological queue.
const MaxBatchesPerPass = 64

// RunOnce drains the claimable backlog in bounded batches. Returns how many reversals it
// drove to completion, for tests and for callers draining to quiescence. Draining avoids
// waiting a full interval between batches after an outage.
//
// The lifecycle — bounded batching, one drive per refund per pass, per-row cancellation,
// and the detached hand-back of an undriven suffix — lives in `worklease.Drain`, which
// carries the reasoning for each of those. What stays here is the part that is reversal's:
// which row a claim is, and what `settle` does with it. Voids have their own queue and use the
// same steps.
func (r *Runner) RunOnce(ctx context.Context) int {
	refunds := drain(ctx, r, worklease.Adapter[store.ClaimedReversal, uuid.UUID]{
		Claim:   r.store.Claim,
		Key:     func(c store.ClaimedReversal) uuid.UUID { return c.Refund.ID },
		Process: r.drive,
		Abandon: func(ctx context.Context, c store.ClaimedReversal) error {
			return r.store.Abandon(ctx, c.Refund.OrganizerID, c.Refund.ID, c.ClaimID)
		},
		Name: "reversal",
	})
	voids := drain(ctx, r, worklease.Adapter[store.ClaimedVoid, uuid.UUID]{
		Claim:   r.store.ClaimVoids,
		Key:     func(c store.ClaimedVoid) uuid.UUID { return c.Void.ID },
		Process: r.driveVoid,
		Abandon: func(ctx context.Context, c store.ClaimedVoid) error {
			return r.store.AbandonVoid(ctx, c.Void.OrganizerID, c.Void.ID, c.ClaimID)
		},
		Name: "void",
	})
	return refunds + voids
}

// drain runs one queue with this runner's limits.
func drain[T any](ctx context.Context, r *Runner, queue worklease.Adapter[T, uuid.UUID]) int {
	queue.Batch, queue.Lease, queue.MaxBatchesPerPass, queue.Log = r.batch, r.lease, MaxBatchesPerPass, r.log
	return worklease.Drain(ctx, queue)
}

func (r *Runner) drive(ctx context.Context, c store.ClaimedReversal) bool {
	after := r.reverser.DriveReversal(ctx, c.Refund)
	return r.settle(ctx, "refund_id", c.Refund.ID, after.TicketsVoided, after.CapacityReturned,
		func(ctx context.Context) error {
			return r.store.Finish(ctx, c.Refund.OrganizerID, c.Refund.ID, c.ClaimID)
		},
		func(ctx context.Context, cause string) error {
			return r.store.Release(ctx, c.Refund.OrganizerID, c.Refund.ID, c.ClaimID,
				c.Refund.TicketsVoided, c.Refund.CapacityReturned, after.ReversalRefused, cause)
		})
}

func (r *Runner) driveVoid(ctx context.Context, c store.ClaimedVoid) bool {
	after := r.reverser.DriveVoid(ctx, c.Void)
	return r.settle(ctx, "void_id", c.Void.ID, after.TicketsVoided, after.CapacityReturned,
		func(ctx context.Context) error {
			return r.store.FinishVoid(ctx, c.Void.OrganizerID, c.Void.ID, c.ClaimID)
		},
		func(ctx context.Context, cause string) error {
			return r.store.ReleaseVoid(ctx, c.Void.OrganizerID, c.Void.ID, c.ClaimID,
				c.Void.TicketsVoided, c.Void.CapacityReturned, after.ReversalRefused, cause)
		})
}

// settle records what one drive achieved. It reports whether the reversal is now COMPLETE.
func (r *Runner) settle(ctx context.Context, idName string, id uuid.UUID, voided, returned bool,
	finish func(context.Context) error, release func(ctx context.Context, cause string) error) bool {
	ctx, cancel := worklease.WriteContext(ctx)
	defer cancel()
	if voided && returned {
		if err := finish(ctx); err != nil {
			r.log.ErrorContext(ctx, "finish reversal claim", idName, id, "err", err)
		}
		return true
	}

	// Still outstanding as far as THIS claimant can see. Whether the row actually made
	// progress is decided by the store, against the row as it stands, from the obligations
	// observed at claim time — because a concurrent staff replay or cancellation run can
	// discharge one of these obligations without this runner's knowledge, and calling that
	// "no progress" would park a recovering refund.
	//
	// Progress is what decides between backing off with the budget reset and spending it
	// down toward parking. Commerce cannot see WHY a downstream refused — inventory's
	// partial-seated refusal (TKT-164) is decided from `claim_seats` and
	// `claims.returned_quantity` in ITS database — so a permanently undischargeable
	// obligation is recognised by making no progress, never by predicting the refusal.
	cause := "ticket voiding outstanding"
	if voided {
		cause = "capacity return outstanding"
	}
	if err := release(ctx, cause); err != nil {
		r.log.ErrorContext(ctx, "release reversal claim", idName, id, "err", err)
	}
	return false
}
