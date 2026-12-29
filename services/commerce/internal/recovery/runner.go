// Package recovery re-drives checkouts that died mid-protocol.
//
// Before this, commerce had no background work of any kind: an order that reached
// `created` or `confirmation_pending` and lost its request was advanced only by a
// byte-identical checkout replay, which nothing in the system generates. The buyer's
// claim stayed `finalizing` — counted against availability and exempt from expiry — so
// the seat leaked permanently and the order never resolved.
//
// The runner implements ADR-016 §Decision 3's decision table. Its governing rule is
// §Decision 2: decide from durable evidence, never from an inference about what a
// failed transport did.
package recovery

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"

	"ticketing/services/commerce/internal/peerevidence"
	"ticketing/services/commerce/internal/store"
	"ticketing/services/commerce/internal/worklease"
)

// Payments resolves what a payment operation actually did — the recorded outcome via
// LookupOperation, and since TKT-115 the real-PSP surface behind /internal/psp/*:
// provider-neutral status, and the void/refund compensations whose amounts and journal
// facts payments owns (ADR-011 sole-writer; commerce only drives the calls).
type Payments interface {
	// Ready returns nil when Payments and its database answer. It is no evidence about an order. It
	// only decides whether a pass starts (ADR-016, amendment of 2026-12-29).
	Ready(ctx context.Context) error
	// LookupOperation returns the recorded outcome. found=false with a nil error proves
	// that no operation exists, so the charge was never submitted. Beside an error it
	// proves nothing. An operation of another order is the error peerevidence.ErrOtherOrder.
	LookupOperation(ctx context.Context, organizerID, orderID uuid.UUID, key string) (op Operation, found bool, err error)
	// Status resolves provider state (GET /internal/psp/status). Sentinels:
	// ErrReplayWindowExpired (park), ErrProviderUnresolved (retry), ErrOperationNotFound.
	Status(ctx context.Context, organizerID uuid.UUID, key string) (PSPStatus, error)
	// Void cancels an authorized, uncaptured hold (POST /internal/psp/void).
	Void(ctx context.Context, organizerID uuid.UUID, key string) (CompensationResult, error)
	// Refund returns captured money (POST /internal/psp/refund). ErrWrongCompensation
	// means the stored evidence does not support a refund: re-derive, not failure.
	Refund(ctx context.Context, organizerID uuid.UUID, key string) (CompensationResult, error)
}

type Operation struct {
	// Resolved is false when the operation was bound but carries no terminal result.
	// That is the payment_unknown case, resolved against PSP status since TKT-115.
	Resolved bool
	Status   string
	// OccurredAt is the durable bind time — the basis of the status-replay deadline.
	OccurredAt time.Time
	// StatusReplayDeadlineAt bounds status resolution when set (unresolved, ref-less
	// operation under a provider that expires idempotency keys — Stripe ~24h). Past it,
	// the runner parks: a replay would mint a NEW PaymentIntent (ADR-032 amendment).
	StatusReplayDeadlineAt *time.Time
}

// PSPStatus is payments' provider-neutral status answer: the normalized outcome plus
// the amounts the durable evidence proves. Integer minor units; never provider refs.
type PSPStatus struct {
	Outcome              string
	TerminalNoSideEffect bool
	Captured             bool
	Authorized           bool
	AuthorizedAmount     int64
	CapturedAmount       int64
	Currency             string
}

// CompensationResult is payments' answer to a driven void/refund. Replay reports that
// the compensation had already completed — same terminal state, idempotent.
type CompensationResult struct {
	Status      string `json:"status"`
	Replay      bool   `json:"replay"`
	Code        string `json:"code"`
	ProviderRef string `json:"provider_ref"`
}

// Inventory owns the claim. Both calls are idempotent for a repeated target, including
// the "committed but response lost" case that makes an ambiguous release ambiguous.
type Inventory interface {
	Confirm(ctx context.Context, organizerID, holdID uuid.UUID) error
	Release(ctx context.Context, organizerID, holdID uuid.UUID) error
	// ErrClaimGone reports a claim that can never be confirmed (released/expired).
	// Distinguishing it from a transport failure is what separates "retry later" from
	// "this money can never buy this seat".
}

// ErrClaimGone is returned by Inventory.Confirm when the claim is terminally
// unconfirmable. The order then holds captured money for a seat it cannot have.
var ErrClaimGone = errors.New("inventory claim is gone")

// Journal records order facts. Failures are retried; the fact write is idempotent.
type Journal interface {
	OrderFailed(ctx context.Context, s store.StuckOrder) error
	// OrderCreated serves the PSP-skipped zero-total completion only (TKT-285). A paid order
	// has a payment operation, and checkout sends the charge only after the journal has
	// order.created.
	OrderCreated(ctx context.Context, s store.StuckOrder) error
	// OrderCompleted is submitted for each order that recovery completes, as checkout does.
	OrderCompleted(ctx context.Context, s store.StuckOrder) error
}

// Completer finishes an order whose claim is confirmed, owing its completion event.
type Completer interface {
	Complete(ctx context.Context, s store.StuckOrder) error
}

// Store is the durable state the runner decides against and writes back to. It is a
// port rather than a *sql.DB so the decision table can be exercised against fakes: the
// question these tests must answer is "which transition did the runner choose for this
// evidence", and that is unreadable through SQL side effects alone. The transitions
// themselves are covered against real PostgreSQL by the store's smoke tests.
type Store interface {
	ClaimStuckOrders(ctx context.Context, limit int, lease time.Duration) ([]store.StuckOrder, error)
	RecordTerminalOutcome(ctx context.Context, orderID, claimID uuid.UUID, outcome string) error
	ParkForReconciliation(ctx context.Context, orderID, claimID uuid.UUID, reason string) error
	QueueForCompensation(ctx context.Context, orderID, claimID uuid.UUID, reason string) error
	MarkRefunded(ctx context.Context, s store.StuckOrder) error
	ClearRecoveryClaim(ctx context.Context, orderID, claimID uuid.UUID) error
	AbandonRecoveryClaim(ctx context.Context, orderID, claimID uuid.UUID) error
	MarkReleased(ctx context.Context, s store.StuckOrder) error
	// OrderFactRecorded reports whether commerce has the order's fact of this type. A pure
	// read of order_facts (deterministic fact id), used to tell a zero-total order that got
	// as far as its intent fact from one that did not (TKT-285).
	OrderFactRecorded(ctx context.Context, orderID uuid.UUID, factType string) (bool, error)
	// ReleaseStuckOrder reports whether this release parked the row. ErrRecoveryConflict means
	// the claim matched no row: fail() treats it as a supersession, not as a failed write (TKT-322).
	ReleaseStuckOrder(ctx context.Context, orderID, claimID uuid.UUID, cause error) (parked bool, err error)
	// Backlog reports two populations for observability only: the parked orders, and the
	// unparked orders that ClaimStuckOrders would select now (TKT-321). It is never read
	// by a recovery decision — a runner that steered on its own queue depth would be
	// deciding from an aggregate instead of from durable per-order evidence, which is
	// exactly what ADR-016 §Decision 2 forbids.
	Backlog(ctx context.Context) (store.RecoveryBacklog, error)
}

// DBStore binds Store to the commerce store package.
type DBStore struct {
	DB *sql.DB
}

func (d DBStore) ClaimStuckOrders(ctx context.Context, limit int, lease time.Duration) ([]store.StuckOrder, error) {
	return store.ClaimStuckOrders(ctx, d.DB, limit, lease)
}

func (d DBStore) Backlog(ctx context.Context) (store.RecoveryBacklog, error) {
	return store.ReadRecoveryBacklog(ctx, d.DB)
}

func (d DBStore) RecordTerminalOutcome(ctx context.Context, orderID, claimID uuid.UUID, outcome string) error {
	return store.RecordTerminalOutcome(ctx, d.DB, orderID, claimID, outcome)
}

func (d DBStore) ParkForReconciliation(ctx context.Context, orderID, claimID uuid.UUID, reason string) error {
	return store.ParkForReconciliation(ctx, d.DB, orderID, claimID, reason)
}

func (d DBStore) ClearRecoveryClaim(ctx context.Context, orderID, claimID uuid.UUID) error {
	return store.ClearRecoveryClaim(ctx, d.DB, orderID, claimID)
}

func (d DBStore) AbandonRecoveryClaim(ctx context.Context, orderID, claimID uuid.UUID) error {
	return store.AbandonRecoveryClaim(ctx, d.DB, orderID, claimID)
}

func (d DBStore) QueueForCompensation(ctx context.Context, orderID, claimID uuid.UUID, reason string) error {
	return store.QueueForCompensation(ctx, d.DB, orderID, claimID, reason)
}

func (d DBStore) MarkRefunded(ctx context.Context, s store.StuckOrder) error {
	return store.MarkRefunded(ctx, d.DB, s)
}

func (d DBStore) MarkReleased(ctx context.Context, s store.StuckOrder) error {
	return store.MarkReleased(ctx, d.DB, s)
}

func (d DBStore) OrderFactRecorded(ctx context.Context, orderID uuid.UUID, factType string) (bool, error) {
	return store.OrderFactRecorded(ctx, d.DB, orderID, factType)
}

func (d DBStore) ReleaseStuckOrder(ctx context.Context, orderID, claimID uuid.UUID, cause error) (bool, error) {
	return store.ReleaseStuckOrder(ctx, d.DB, orderID, claimID, cause)
}

type Runner struct {
	store     Store
	payments  Payments
	inventory Inventory
	journal   Journal
	completer Completer
	interval  time.Duration
	batch     int
	lease     time.Duration
	log       *slog.Logger
}

// MaxCallsPerOrder is the longest external-call chain one order can drive. Since
// TKT-115 that is the compensation re-derivation chain: operation lookup, PSP status,
// a compensation the evidence refuses (409), the status re-derivation, the correct
// compensation (or the inventory release), then the fact journal submission. LeaseFor
// derives from this constant, so lease and chain grow together (ADR-032 §Consequences);
// the enumerating test pins the chain itself.
const MaxCallsPerOrder = 6

// LeaseFor sizes a sequential batch from the recovery client's timeout.
func LeaseFor(batch int, callTimeout time.Duration) (time.Duration, error) {
	if batch <= 0 {
		batch = 1
	}
	if callTimeout <= 0 {
		callTimeout = 10 * time.Second
	}
	return worklease.ForBatch(batch, MaxCallsPerOrder, callTimeout, 60*time.Second)
}

func New(st Store, payments Payments, inventory Inventory, journal Journal, completer Completer,
	interval time.Duration, batch int, lease time.Duration, log *slog.Logger) (*Runner, error) {
	if interval <= 0 {
		interval = 30 * time.Second
	}
	if batch <= 0 {
		batch = 16
	}
	if lease <= 0 {
		return nil, errors.New("lease must be positive")
	}
	if log == nil {
		log = slog.Default()
	}
	return &Runner{store: st, payments: payments, inventory: inventory, journal: journal,
		completer: completer, interval: interval, batch: batch,
		lease: lease, log: log}, nil
}

// Run drives until ctx is cancelled. It runs once immediately: on restart, orders
// stranded by the process that died are the whole point, and waiting an interval to
// notice them keeps seats leaked for no reason.
func (r *Runner) Run(ctx context.Context) {
	worklease.Every(ctx, r.interval, func(ctx context.Context) { r.RunOnce(ctx) })
}

// RunOnce claims a batch and re-drives each order. Returns how many reached a terminal
// state, for tests and for callers draining to quiescence.
//
// It claims nothing while Payments is down. Each order needs Payments: for the lookup, for the
// journal, or for both. A pass would only fail each order that it drives, and ten of those passes
// park an order that has no fault. An unclaimed order stays due, so the eligible-unparked gauges
// show the outage.
func (r *Runner) RunOnce(ctx context.Context) int {
	if err := r.payments.Ready(ctx); err != nil {
		if ctx.Err() == nil {
			r.log.WarnContext(ctx, "recovery pass skipped: payments is not ready", "err", err)
		}
		return 0
	}
	orders, err := r.store.ClaimStuckOrders(ctx, r.batch, r.lease)
	if err != nil {
		if !errors.Is(err, context.Canceled) {
			r.log.ErrorContext(ctx, "claim stuck orders", "err", err)
		}
		return 0
	}
	var resolved int
	for i, s := range orders {
		if ctx.Err() != nil {
			// Shutdown. The rest of the batch is claimed but undriven, and abandoning it
			// parks those orders behind the full lease — with a big batch that is minutes
			// of doing nothing, for orders whose seats are already leaking. The lease
			// exists to survive a crash, not to be the cost of an orderly restart.
			r.releaseUndriven(orders[i:])
			return resolved
		}
		if err := r.drive(ctx, s); err != nil {
			r.fail(ctx, s, err)
			continue
		}
		resolved++
	}
	return resolved
}

// releaseUndriven hands back claims the pass never got to, so the next runner (or the
// next boot) can pick them up immediately rather than waiting out the lease.
//
// It hands the claims back through worklease.HandBackUndriven, which is the same
// mechanism the draining runners use and carries the reasoning for the detached context
// it needs to do that while the caller's is already cancelled.
//
// Recovery shares THAT and the per-row cancellation check, and deliberately not the
// drain loop: this runner claims one batch per tick and has no duplicate map, no
// freshness count and no pass bound. Routing it through the full loop would hand it
// three mechanisms that could never fire, and a dead mechanism with a green test beside
// it reads as a guarantee. Whether recovery SHOULD drain is a real question and a
// separate ticket; it is not something to adopt as a side effect of a refactor.
func (r *Runner) releaseUndriven(orders []store.StuckOrder) {
	worklease.HandBackUndriven(orders, func(ctx context.Context, s store.StuckOrder) error {
		return r.store.AbandonRecoveryClaim(ctx, s.OrderID, s.ClaimID)
	}, r.log, "recovery")
}

// drive re-drives one order per ADR-016 §Decision 3.
func (r *Runner) drive(ctx context.Context, s store.StuckOrder) error {
	switch s.Status {
	case "confirmation_pending":
		if s.Amount == 0 {
			// A zero total was never necessarily uncharged (TKT-285, D21): a LEGACY zero order
			// may have bound a payment operation before the PSP was skipped. So a zero order is
			// classified by the operation lookup like `created`, in ONE place (resolveCreated).
			// Not found means the PSP-skipped path and completes without any payments call
			// beyond the journal; found takes the existing evidence branches.
			return r.resolveCreated(ctx, s)
		}
		// Capture returned 200, so the money is KNOWN captured. No PSP lookup: the
		// evidence is already in hand. Retry the claim confirmation and complete.
		return r.confirmAndComplete(ctx, s)

	case "release_pending":
		// A terminal answer was already recorded before the release was attempted.
		// Retry the idempotent release and finish.
		if s.TerminalOutcome == "" {
			// Should not happen: the outcome is recorded before the state is set. If it
			// does, the row is not self-describing and a human must look.
			return fmt.Errorf("release_pending order has no recorded terminal outcome")
		}
		// The outcome alone is not enough: an older runner could take it from another order's
		// operation and stop before the release (TKT-586).
		return r.resumeRelease(ctx, s)

	case "created", "payment_unknown":
		// Ambiguous: payment never attempted, or attempted and its result lost. The row
		// cannot tell. Ask payments what actually happened rather than guess — and the
		// runner cannot re-drive the charge itself, because commerce never persists the
		// payment token and payments folds it into a one-way fingerprint.
		// payment_unknown shares the path: it differs from `created` only in that the
		// checkout learned the operation was bound; the lookup re-establishes that and
		// the PSP status resolves it (TKT-115).
		return r.resolveCreated(ctx, s)

	case "reconciliation_required":
		// A queued compensation (unparked rows only reach here — parked ones are never
		// claimed). Prove the owner of the operation, then re-derive the compensation kind from
		// current durable evidence.
		return r.resolveQueuedCompensation(ctx, s)

	default:
		return fmt.Errorf("order status %q is not recoverable here", s.Status)
	}
}

// noOperationReason parks a reconciliation_required order whose key has no payment operation.
const noOperationReason = "reconciliation_required order has no payment operation; manual reconciliation required"

// parkOtherOrder parks an order whose key names another order's payment operation (TKT-586). The
// owner of an operation never changes, so a retry cannot help, and no money or claim action on
// this evidence is safe.
func (r *Runner) parkOtherOrder(ctx context.Context, s store.StuckOrder) error {
	return r.store.ParkForReconciliation(ctx, s.OrderID, s.ClaimID,
		"payment operation belongs to another order; manual reconciliation required")
}

// resolveQueuedCompensation proves the owner of the operation before resolveReconciliation, whose
// calls act by key alone. An absent operation parks on this one read: a second read could find an
// operation that another order bound in between.
func (r *Runner) resolveQueuedCompensation(ctx context.Context, s store.StuckOrder) error {
	_, found, err := r.payments.LookupOperation(ctx, s.OrganizerID, s.OrderID, s.IdempotencyKey)
	switch {
	case errors.Is(err, peerevidence.ErrOtherOrder):
		return r.parkOtherOrder(ctx, s)
	case err != nil:
		return fmt.Errorf("lookup payment operation: %w", err)
	case !found && s.TerminalOutcome == "not_attempted":
		// The outcome was recorded on this same absence, and the release then parked the order. An
		// operator unparked it, so do the release again.
		return r.recordAndRelease(ctx, s, "not_attempted")
	case !found:
		return r.store.ParkForReconciliation(ctx, s.OrderID, s.ClaimID, noOperationReason)
	}
	return r.resolveReconciliation(ctx, s)
}

// resumeRelease finishes a release whose outcome is already recorded. An outcome that came from an
// operation proves nothing for this order until the operation is its own. An absent operation
// proves that no charge exists under the key. not_attempted was recorded on that absence.
func (r *Runner) resumeRelease(ctx context.Context, s store.StuckOrder) error {
	if s.TerminalOutcome != "not_attempted" {
		_, _, err := r.payments.LookupOperation(ctx, s.OrganizerID, s.OrderID, s.IdempotencyKey)
		if errors.Is(err, peerevidence.ErrOtherOrder) {
			return r.parkOtherOrder(ctx, s)
		}
		if err != nil {
			return fmt.Errorf("lookup payment operation: %w", err)
		}
	}
	return r.releaseAndFail(ctx, s)
}

func (r *Runner) resolveCreated(ctx context.Context, s store.StuckOrder) error {
	op, found, err := r.payments.LookupOperation(ctx, s.OrganizerID, s.OrderID, s.IdempotencyKey)
	if errors.Is(err, peerevidence.ErrOtherOrder) {
		return r.parkOtherOrder(ctx, s)
	}
	if err != nil {
		return fmt.Errorf("lookup payment operation: %w", err)
	}
	if found && s.Amount == 0 && s.Status == "confirmation_pending" {
		// D22 (TKT-285): a zero-total confirmation_pending order with a payment operation has no
		// producer. The old charge path could not answer 200 for zero (a zero confirmed amount is
		// refused), and checkout writes this status for a zero order only when it inserted the
		// order, which has no operation. The evidence branches below cannot finish such a row
		// either: RecordTerminalOutcome excludes confirmation_pending, so a found declined or
		// timeout would conflict on every attempt. Park it at once; a human reconciles.
		return r.store.ParkForReconciliation(ctx, s.OrderID, s.ClaimID,
			"zero-total confirmation_pending order with a payment operation, which no producer creates; manual reconciliation required")
	}
	if !found && s.Amount == 0 {
		// A zero-total checkout skips the PSP (TKT-285), so "no operation" is what a
		// COMPLETED-to-be comp looks like here, not proof that payment was never attempted.
		// Releasing it would silently cancel a sale the buyer was promised. Only `created` and
		// `confirmation_pending` can be PSP-skipped orders; `payment_unknown` keeps the
		// existing path below.
		switch s.Status {
		case "created":
			return r.resolveZeroCreated(ctx, s)
		case "confirmation_pending":
			return r.completeZero(ctx, s)
		}
	}
	if !found {
		// No operation exists for this key, so payments never bound a charge: the PSP
		// was never asked, and no side effect can exist. This is durable evidence of no
		// side effect, not an inference from a failed transport — the distinction
		// ADR-016 §Decision 2 turns on.
		//
		// Recorded as `not_attempted` rather than `timeout`: nothing timed out, and
		// overloading a PSP answer to mean "we never called it" would make the column
		// lie to whoever reads it next.
		if err := r.store.RecordTerminalOutcome(ctx, s.OrderID, s.ClaimID, "not_attempted"); err != nil {
			return fmt.Errorf("record terminal outcome: %w", err)
		}
		// Mirror the transition the store just committed: the row is release_pending now,
		// and MarkReleased's predicate is written against that.
		s.TerminalOutcome, s.Status = "not_attempted", "release_pending"
		return r.releaseAndFail(ctx, s)
	}
	if !op.Resolved {
		// Bound but no terminal result: this is payment_unknown, resolved against real
		// PSP status since TKT-115 — behind the deadline gate below.
		return r.resolveWithProviderStatus(ctx, s, op)
	}
	switch op.Status {
	case "captured":
		// Payments captured, commerce crashed before recording it. Money is known
		// captured — same position as confirmation_pending.
		return r.confirmAndComplete(ctx, s)
	case "declined", "timeout", "invalid_instrument":
		// A terminal answer proving no side effect. Record it, then release.
		if err := r.store.RecordTerminalOutcome(ctx, s.OrderID, s.ClaimID, op.Status); err != nil {
			return fmt.Errorf("record terminal outcome: %w", err)
		}
		s.TerminalOutcome, s.Status = op.Status, "release_pending"
		return r.releaseAndFail(ctx, s)
	default:
		// The text is fixed: fail() stores it in recovery_last_error, so a peer value stays out.
		return errors.New("unrecognized payment status")
	}
}

// resolveZeroCreated decides a zero-total `created` order whose operation lookup found nothing.
//
// The lookup already ran: found would have taken the existing branches (a legacy order that
// bound an operation is resolved by operation evidence like any other), and an error never gets
// here. What is left is the PSP-skipped path, and the one question the amount cannot answer is
// how far checkout got. The order.created fact is the evidence — checkout writes buyer_pii
// BEFORE it — so its presence means the delivery details exist and the order completes, while
// its absence means checkout never promised anything and the order is released exactly as a
// paid order with no operation is (not_attempted).
func (r *Runner) resolveZeroCreated(ctx context.Context, s store.StuckOrder) error {
	intent, err := r.store.OrderFactRecorded(ctx, s.OrderID, "order.created")
	if err != nil {
		return fmt.Errorf("read order.created fact: %w", err)
	}
	if !intent {
		if err := r.store.RecordTerminalOutcome(ctx, s.OrderID, s.ClaimID, "not_attempted"); err != nil {
			return fmt.Errorf("record terminal outcome: %w", err)
		}
		s.TerminalOutcome, s.Status = "not_attempted", "release_pending"
		return r.releaseAndFail(ctx, s)
	}
	return r.completeZero(ctx, s)
}

// completeZero completes a PSP-skipped zero-total order: replay the order.created fact, secure
// the seat, journal order.completed, run the completion transaction, drop the lease.
//
// It is deliberately NOT confirmAndComplete. That function's gone-claim arm assumes captured
// money and drives provider status and a refund; here nothing was captured, so a gone claim is
// PARKED for a human instead and payments is never asked about a charge that was never made.
// The completion transaction is the shared one (store.CompleteOrder through the Completer), so
// the outbox row that owes the issuance event is written exactly as checkout writes it.
//
// The order.created replay is idempotent — same derived id, first stored timestamp — and costs
// one call; it exists because a crash can land before payments ever saw the fact checkout
// recorded locally. An order confirmed from `held` (crash after the intent fact, before the
// finalize) is accepted: inventory confirms a held claim, and only the `finalizing` history
// entry is skipped (ADR-011 amendment).
func (r *Runner) completeZero(ctx context.Context, s store.StuckOrder) error {
	if err := r.journal.OrderCreated(ctx, s); err != nil {
		return fmt.Errorf("journal order.created: %w", err)
	}
	err := r.inventory.Confirm(ctx, s.OrganizerID, s.HoldID)
	if errors.Is(err, ErrClaimGone) {
		r.log.WarnContext(ctx, "zero-total order cannot be confirmed; parked for reconciliation",
			"order_id", s.OrderID)
		return r.store.ParkForReconciliation(ctx, s.OrderID, s.ClaimID,
			"zero-total order whose claim is gone; nothing was charged; manual reconciliation required")
	}
	if err != nil {
		return fmt.Errorf("confirm claim: %w", err)
	}
	return r.complete(ctx, s)
}

// complete finishes an order whose claim is confirmed, in the order of checkout: the journal has
// order.completed before the status is durable. A failure between the two repeats the same fact,
// with the same id and the first stored time.
func (r *Runner) complete(ctx context.Context, s store.StuckOrder) error {
	if err := r.journal.OrderCompleted(ctx, s); err != nil {
		return fmt.Errorf("journal order.completed: %w", err)
	}
	if err := r.completer.Complete(ctx, s); err != nil {
		return fmt.Errorf("complete order: %w", err)
	}
	return r.store.ClearRecoveryClaim(ctx, s.OrderID, s.ClaimID)
}

func (r *Runner) confirmAndComplete(ctx context.Context, s store.StuckOrder) error {
	err := r.inventory.Confirm(ctx, s.OrganizerID, s.HoldID)
	if errors.Is(err, ErrClaimGone) {
		// The money is captured and the seat can never be delivered. Completing would
		// sell a claim that is gone; releasing without compensation would strand the
		// buyer's money. The honest resolution is a refund (TKT-115): queue the order —
		// KEEPING the claim, staying unparked — and drive the compensation in this same
		// pass. A later failure backs off through the normal retry path.
		r.log.WarnContext(ctx, "captured order cannot be confirmed; queued for refund",
			"order_id", s.OrderID, "amount", s.Amount, "currency", s.Currency)
		if err := r.store.QueueForCompensation(ctx, s.OrderID, s.ClaimID,
			"captured payment whose claim is gone; refunding via PSP port"); err != nil {
			return fmt.Errorf("queue for compensation: %w", err)
		}
		s.Status = "reconciliation_required"
		return r.resolveReconciliation(ctx, s)
	}
	if err != nil {
		return fmt.Errorf("confirm claim: %w", err)
	}
	return r.complete(ctx, s)
}

// resolveWithProviderStatus resolves a bound-but-unresolved operation against real PSP
// status. The status-replay deadline gates the call, not the resolution: past it, the
// same-key replay the status endpoint would perform can mint a NEW PaymentIntent — so
// the runner parks BEFORE asking (ADR-032 §Status/replay amendment), and a payments-side
// 409 (defense in depth: another caller may race the same window) parks identically.
func (r *Runner) resolveWithProviderStatus(ctx context.Context, s store.StuckOrder, op Operation) error {
	// The deadline was computed by payments' clock; this pre-check reads commerce's.
	// Skew is conservative in both directions: a fast commerce clock parks an order
	// payments would still resolve (a human un-parks), a slow one makes a status call
	// payments answers 409 (one wasted hop, same one-pass park below). Accepted bound.
	if d := op.StatusReplayDeadlineAt; d != nil && time.Now().After(*d) {
		return r.store.ParkForReconciliation(ctx, s.OrderID, s.ClaimID,
			"status replay window expired; manual reconciliation required")
	}
	st, err := r.payments.Status(ctx, s.OrganizerID, s.IdempotencyKey)
	switch {
	case errors.Is(err, ErrReplayWindowExpired):
		return r.store.ParkForReconciliation(ctx, s.OrderID, s.ClaimID,
			"status replay window expired; manual reconciliation required")
	case errors.Is(err, ErrOperationNotFound):
		// The lookup just proved the operation exists; status says it does not. The
		// durable state is inconsistent and no automated decision is safe.
		return r.store.ParkForReconciliation(ctx, s.OrderID, s.ClaimID,
			"operation vanished between lookup and status; manual reconciliation required")
	case err != nil:
		// Still ambiguous (502, transport): the operation stays exactly as recoverable
		// as before. Never terminal.
		return fmt.Errorf("psp status: %w", err)
	}
	return r.actOnProviderStatus(ctx, s, st)
}

// actOnProviderStatus is the ADR-032 decision table over the normalized outcome.
func (r *Runner) actOnProviderStatus(ctx context.Context, s store.StuckOrder, st PSPStatus) error {
	switch st.Outcome {
	case "captured":
		// Money is proven captured: same position as confirmation_pending. If the claim
		// turns out gone, confirmAndComplete queues the refund.
		return r.confirmAndComplete(ctx, s)

	case "authorized":
		// An authorization is NOT terminal-no-side-effect — funds are held. Void first
		// (payments validates the evidence and appends payment.voided), and only then
		// record the release-enabling outcome.
		if _, err := r.payments.Void(ctx, s.OrganizerID, s.IdempotencyKey); err != nil {
			// 409 means the evidence moved under us (a prior pass's void completed, a
			// capture landed): retry — the next pass re-derives from fresh status.
			return fmt.Errorf("void authorized hold: %w", err)
		}
		return r.recordAndRelease(ctx, s, "no_side_effect")

	case "declined", "timeout", "invalid_instrument":
		// A terminal answer records ITSELF — never blurred into no_side_effect, or the audit
		// column stops distinguishing a decline from a timeout (ADR-032 amendment, TKT-115 G1).
		// invalid_instrument is Payments' own record of a refused token. It arrives here when
		// Payments wrote it after this pass's lookup, or for a reconciliation_required order.
		return r.recordAndRelease(ctx, s, st.Outcome)

	case "voided":
		// The hold is already released — by a prior pass's void, or externally (P2-3:
		// an externally-canceled authorization journals order.failed + no_side_effect;
		// commerce never fabricates a payment.voided it did not drive).
		return r.recordAndRelease(ctx, s, "no_side_effect")

	case "refunded":
		// The compensation already completed (evidence supersedes stale status). Money
		// moved and came back — NOT a no-side-effect release; the order is refunded.
		return r.finishRefunded(ctx, s)

	default:
		// unknown, or a future outcome: proves nothing. Retry later; never release,
		// never record, never park (ADR-016 §Decision 3). The text is fixed: fail() stores it in
		// recovery_last_error, so a peer value stays out.
		return errors.New("provider status proves nothing; retrying")
	}
}

// resolveReconciliation drives a queued compensation: status first — the kind is derived
// from CURRENT durable evidence, never from the order's history (three populations wear
// reconciliation_required; only proven-captured money is refunded). Its calls act by key alone, so
// a caller must have proven first that the operation belongs to this order.
func (r *Runner) resolveReconciliation(ctx context.Context, s store.StuckOrder) error {
	st, err := r.payments.Status(ctx, s.OrganizerID, s.IdempotencyKey)
	switch {
	case errors.Is(err, ErrReplayWindowExpired):
		return r.store.ParkForReconciliation(ctx, s.OrderID, s.ClaimID,
			"status replay window expired; manual reconciliation required")
	case errors.Is(err, ErrOperationNotFound):
		return r.store.ParkForReconciliation(ctx, s.OrderID, s.ClaimID, noOperationReason)
	case err != nil:
		return fmt.Errorf("psp status: %w", err)
	}
	if st.Outcome == "captured" {
		if st.CapturedAmount <= 0 {
			// A capture without durable amount evidence: a refund would be refused forever,
			// and rightly, because its basis is 0. A row from before payments migration 0002
			// has no owner either, so the lookup refuses it before this point.
			// Park in ONE pass instead of burning the retry budget (plan-final F1).
			return r.store.ParkForReconciliation(ctx, s.OrderID, s.ClaimID,
				"operation predates durable provider evidence; manual reconciliation required")
		}
		if _, err := r.payments.Refund(ctx, s.OrganizerID, s.IdempotencyKey); err != nil {
			var failed *ProviderRefundFailedError
			if errors.As(err, &failed) && usableRefundRef(failed.ProviderRef) {
				return r.store.ParkForReconciliation(ctx, s.OrderID, s.ClaimID,
					fmt.Sprintf("provider_refund_failed: provider refused the refund (%s); manual reconciliation required", failed.ProviderRef))
			}
			// ErrWrongCompensation: evidence moved between status and refund — the next
			// pass re-derives. ErrProviderUnresolved: the compensation stays BOUND in
			// payments; retry later. Both are retry, neither is terminal.
			return fmt.Errorf("refund captured money: %w", err)
		}
		return r.finishRefunded(ctx, s)
	}
	// Anything else re-enters the shared decision table: authorized voids, voided and
	// terminal answers release, refunded finishes, unknown retries.
	return r.actOnProviderStatus(ctx, s, st)
}

// recordAndRelease persists the terminal outcome, then releases — ADR-016 ordering:
// the outcome must be durable before the release, or a crash between them leaves an
// unrestartable release.
func (r *Runner) recordAndRelease(ctx context.Context, s store.StuckOrder, outcome string) error {
	if err := r.store.RecordTerminalOutcome(ctx, s.OrderID, s.ClaimID, outcome); err != nil {
		return fmt.Errorf("record terminal outcome: %w", err)
	}
	s.TerminalOutcome, s.Status = outcome, "release_pending"
	return r.releaseAndFail(ctx, s)
}

// finishRefunded closes an order whose captured money has been returned: discharge any
// remaining inventory obligation, journal order.failed (commerce's own workflow fact —
// payments already appended payment.refunded), then the terminal transition. Ordering
// is load-bearing: MarkRefunded runs last, only after the refund evidence and the fact
// are durable, and never appears on a 409/502 path (plan-final F4).
func (r *Runner) finishRefunded(ctx context.Context, s store.StuckOrder) error {
	err := r.inventory.Release(ctx, s.OrganizerID, s.HoldID)
	if errors.Is(err, ErrClaimNotReleasable) {
		// The claim is CONFIRMED — inventory sold the seat — while the money came back.
		// A refunded order holding a sold seat is not resolvable by either transition;
		// a human must reconcile.
		return r.store.ParkForReconciliation(ctx, s.OrderID, s.ClaimID,
			"refunded money against a confirmed claim; manual reconciliation required")
	}
	if err != nil {
		return fmt.Errorf("release claim: %w", err)
	}
	if err := r.journal.OrderFailed(ctx, s); err != nil {
		return fmt.Errorf("journal order.failed: %w", err)
	}
	if err := r.store.MarkRefunded(ctx, s); err != nil {
		return fmt.Errorf("mark refunded: %w", err)
	}
	return nil
}

func (r *Runner) releaseAndFail(ctx context.Context, s store.StuckOrder) error {
	// Idempotent for a repeated target, including the case that made this ambiguous:
	// inventory committed the release and lost the response.
	err := r.inventory.Release(ctx, s.OrganizerID, s.HoldID)
	if errors.Is(err, ErrClaimNotReleasable) {
		// The claim is confirmed: inventory counts the seat as sold, while this order's
		// payment did not capture. Journalling order.failed here would leave a sold seat
		// attached to a failed order and silently remove it from availability forever.
		// Retrying cannot help — confirmed is terminal. A human must reconcile.
		r.log.ErrorContext(ctx, "failed order holds a confirmed claim; parked for reconciliation",
			"order_id", s.OrderID, "hold_id", s.HoldID, "outcome", s.TerminalOutcome)
		return r.store.ParkForReconciliation(ctx, s.OrderID, s.ClaimID,
			"claim is confirmed but payment did not capture; needs manual reconciliation")
	}
	if err != nil {
		return fmt.Errorf("release claim: %w", err)
	}
	if err := r.journal.OrderFailed(ctx, s); err != nil {
		return fmt.Errorf("journal order.failed: %w", err)
	}
	return r.store.MarkReleased(ctx, s)
}

func (r *Runner) fail(ctx context.Context, s store.StuckOrder, cause error) {
	// Shutdown can be what failed the drive (ai-review B5).
	ctx, cancel := worklease.WriteContext(ctx)
	defer cancel()
	parked, err := r.store.ReleaseStuckOrder(ctx, s.OrderID, s.ClaimID, cause)
	switch {
	case errors.Is(err, store.ErrRecoveryConflict):
		// The claim was superseded, so the row belongs to a successor that now owns the next
		// decision. That is not a failure of this order, and no parking or retry happened here.
		r.log.InfoContext(ctx, "recovery claim superseded",
			"order_id", s.OrderID, "status", s.Status, "err", cause)
		return
	case err != nil:
		// The release write failed, so neither a park nor a retry is true. The failure is the
		// one notice this order gets for this pass.
		r.log.ErrorContext(ctx, "release stuck order", "order_id", s.OrderID, "err", err)
		return
	}
	// s.Attempts is the count as OBSERVED AT CLAIM. Since TKT-300 the claim does not charge, so
	// the release is what charges this attempt, and the count after it is s.Attempts+1. That sum
	// is only an attribute of the log line. It never decides the message: parked comes from the
	// same statement that parked the row, so the log and the marker cannot disagree.
	attempts := s.Attempts + 1
	if parked {
		// Parked: never claimed again, so this is the last notice anyone gets that a
		// real order is stuck.
		r.log.ErrorContext(ctx, "stuck order parked after exhausting recovery attempts",
			"order_id", s.OrderID, "status", s.Status, "attempts", attempts, "err", cause)
		return
	}
	r.log.WarnContext(ctx, "re-drive stuck order",
		"order_id", s.OrderID, "status", s.Status, "attempts", attempts, "err", cause)
}
