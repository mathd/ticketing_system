package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
)

// StuckOrder is an order parked in a non-terminal state with nothing driving it.
// Everything the recovery runner needs to decide comes from these durable columns —
// never from an inference about what a failed transport did (ADR-016 §Decision 2).
type StuckOrder struct {
	OrderID        uuid.UUID
	ReservationID  uuid.UUID
	OrganizerID    uuid.UUID
	HoldID         uuid.UUID
	BuyerID        uuid.UUID
	SlotID         uuid.UUID
	TicketTypeID   uuid.UUID
	Quantity       int32
	Amount         int64
	Currency       string
	Status         string
	IdempotencyKey string
	// TerminalOutcome is the result recorded before a release was attempted, and is
	// what makes the release restartable: 'declined', 'timeout', 'not_attempted'
	// (payments never bound a charge), 'no_side_effect' (PSP status proved the hold
	// was released without a provider decision — TKT-115), or 'invalid_instrument'
	// (payments refused the token — TKT-661). Empty when no answer was ever persisted.
	TerminalOutcome string
	ClaimID         uuid.UUID
	Attempts        int
}

// Completion projects the order onto the completion payload.
func (s StuckOrder) Completion() Completion {
	return Completion{
		ReservationID: s.ReservationID, OrderID: s.OrderID, OrganizerID: s.OrganizerID,
		BuyerID: s.BuyerID, SlotID: s.SlotID, TicketTypeID: s.TicketTypeID, Quantity: s.Quantity,
	}
}

// MaxRecoveryAttempts bounds re-drives before an order is parked for a human. Claiming
// is oldest-first, so an unbounded retry of one unrecoverable order would starve the
// rest — the same starvation the outbox guards against with dead-lettering.
const MaxRecoveryAttempts = 10

// ErrRecoveryConflict reports that an order moved on between claim and transition.
var ErrRecoveryConflict = errors.New("order changed state during recovery")

// recoveryClaimablePredicate is the set of orders that recovery may claim NOW. It is one
// constant, and two statements use it: claimStuckOrdersSQL and
// eligibleUnparkedRecoveryBacklogSQL (TKT-321). So the eligible-unparked gauge counts the rows
// that the claim selects, and the two cannot drift apart by an edit to one copy.
//
// The status set and `recovery_parked_at IS NULL` are the WHERE clause of the partial index
// orders_recovery_claimable_idx (migration 0005), which is keyed on recovery_next_attempt_at.
// The lease and grace conditions filter the rows that the index selects.
//
// The statements are built by constant concatenation. No user input goes into them.
const recoveryClaimablePredicate = `
			status IN ('created','payment_unknown','confirmation_pending','release_pending','reconciliation_required')
			  AND recovery_parked_at IS NULL
			  AND recovery_next_attempt_at<=now()
			  AND (recovery_lease_until IS NULL OR recovery_lease_until<=now())
			  -- Grace period: a checkout in flight owns its own order. Re-driving it
			  -- underneath the request would race the coordinator for no reason.
			  AND updated_at < now() - interval '2 minutes'`

// claimStuckOrdersSQL is the claim statement of ClaimStuckOrders. $1 is the batch limit, $2 the
// lease in seconds, $3 the new claim id.
const claimStuckOrdersSQL = `
		WITH claimable AS (
			SELECT id FROM orders
			WHERE ` + recoveryClaimablePredicate + `
			ORDER BY recovery_next_attempt_at
			FOR UPDATE SKIP LOCKED
			LIMIT $1
		), claimed AS (
			UPDATE orders o
			SET recovery_lease_until=now()+make_interval(secs => $2),
			    recovery_claim_id=$3
			WHERE o.id IN (SELECT id FROM claimable)
			RETURNING o.id, o.reservation_id, o.status, o.idempotency_key,
			          o.terminal_outcome, o.recovery_claim_id, o.recovery_attempts
		)
		SELECT c.id, c.reservation_id, r.organizer_id, r.hold_id, r.buyer_id, r.slot_id,
		       r.ticket_type_id, r.quantity, r.total_amount, r.currency, c.status,
		       c.idempotency_key, coalesce(c.terminal_outcome,''), c.recovery_claim_id,
		       c.recovery_attempts
		FROM claimed c JOIN reservations r ON r.id = c.reservation_id`

// eligibleUnparkedRecoveryBacklogSQL counts the rows that the claim would select now, and gives
// the age of the oldest from recovery_next_attempt_at. That age is how long the row has been due.
// It includes any time a lease or the grace period held the row back, so it is not the time since
// the row became claimable.
const eligibleUnparkedRecoveryBacklogSQL = `
		SELECT count(*) AS eligible_unparked,
		       coalesce(max(extract(epoch FROM now()-recovery_next_attempt_at))::bigint, 0)
		           AS eligible_unparked_oldest_age_seconds
		FROM orders
		WHERE ` + recoveryClaimablePredicate

// ClaimStuckOrders leases orders that need re-driving, oldest first.
//
// `created` is included deliberately: it is the default row value and covers several
// materially different situations (payment never attempted; inventory finalized before
// a crash; captured before a crash; declined before a crash; released with the response
// lost). The row alone cannot distinguish them, so the runner resolves it against
// payments (ADR-016 §Decision 3) rather than guessing.
//
// `payment_unknown` is claimable since TKT-115: the runner resolves it against real PSP
// status (GET /internal/psp/status), so the decision still rests on durable provider
// evidence, never on an inference about a failed transport. `reconciliation_required`
// is claimable only while UNPARKED — an unparked row is a queued compensation the
// runner drives through /internal/psp/refund; a parked one awaits a human.
func ClaimStuckOrders(ctx context.Context, db OutboxDB, limit int, lease time.Duration) ([]StuckOrder, error) {
	claim := uuid.New()
	// The claimable set is chosen in a CTE under FOR UPDATE SKIP LOCKED, then joined to
	// reservations for the identifiers the re-drive needs. UPDATE ... FROM cannot follow
	// a WHERE ... IN (subquery), and the row lock has to sit on the selection, not the
	// join, or concurrent runners would contend on reservations too. The WHERE clause of
	// that selection is recoveryClaimablePredicate, which the eligible-unparked gauge also
	// reads (TKT-321).
	rows, err := db.QueryContext(ctx, claimStuckOrdersSQL, limit, lease.Seconds(), claim)
	if err != nil {
		return nil, fmt.Errorf("claim stuck orders: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []StuckOrder
	for rows.Next() {
		var s StuckOrder
		if err := rows.Scan(&s.OrderID, &s.ReservationID, &s.OrganizerID, &s.HoldID, &s.BuyerID,
			&s.SlotID, &s.TicketTypeID, &s.Quantity, &s.Amount, &s.Currency, &s.Status,
			&s.IdempotencyKey, &s.TerminalOutcome, &s.ClaimID, &s.Attempts); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// ReleaseStuckOrder returns an order to the claimable set after a failed re-drive,
// backing off and parking it once attempts are exhausted. Conditional on the claim id,
// so a claimant whose lease lapsed mid-drive cannot disturb its successor.
// THE ATTEMPT IS CHARGED HERE, not at claim time (TKT-300). A claim that is handed back
// undriven — a rolling restart catching a pass mid-batch — must cost nothing, and the way
// to guarantee that is for the charge to be a consequence of a DRIVE rather than something
// the claim does and an abandon has to remember to undo. The old shape charged up front and
// refunded in AbandonRecoveryClaim, which worked only as long as every hand-back path
// remembered the refund.
//
// Backoff and parking read `recovery_attempts+1`, the value this statement is writing:
// Postgres evaluates the right-hand sides against the row as it was BEFORE the UPDATE, so
// naming the bare column here would back off and park one attempt behind. This is the
// off-by-one the move creates, and it is the reason the boundary is pinned from both sides
// in the store smoke tests.
//
// The result reports whether THIS release parked the row. It is read back from the statement
// that parked it (RETURNING), so the runner logs what the database did rather than inferring
// it from a count read before the write (TKT-322). A claim that matches no row returns
// ErrRecoveryConflict: the token supplied is not the row's token, so the release changed
// nothing. That proves a mismatch and nothing more. It does not name the current owner, and it
// cannot tell a cleared claim from a replaced one.
func ReleaseStuckOrder(ctx context.Context, db OutboxDB, orderID, claimID uuid.UUID, cause error) (parked bool, err error) {
	// QueryContext, not ExecContext: RETURNING is the only way this statement can say whether
	// it parked the row, and OutboxDB offers no QueryRowContext to read it through.
	rows, err := db.QueryContext(ctx, `
		UPDATE orders
		SET recovery_lease_until=NULL,
		    recovery_claim_id=NULL,
		    recovery_last_error=$3,
		    recovery_attempts=recovery_attempts+1,
		    recovery_next_attempt_at=now() + least(make_interval(secs => power(2, least(recovery_attempts+1, 8))::double precision), interval '5 minutes'),
		    recovery_parked_at=CASE WHEN recovery_attempts+1>=$4 THEN now() ELSE NULL END
		WHERE id=$1 AND recovery_claim_id=$2
		RETURNING (recovery_parked_at IS NOT NULL)`,
		orderID, claimID, cause.Error(), MaxRecoveryAttempts)
	if err != nil {
		return false, err
	}
	defer func() { _ = rows.Close() }()
	// A failed query, scan or iteration is a database failure, not a supersession. Only a clean
	// empty result means the claim matched nothing, so the two are checked separately.
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return false, err
		}
		return false, ErrRecoveryConflict
	}
	if err := rows.Scan(&parked); err != nil {
		return false, err
	}
	// Close drains the rest of the statement's result. A failure met while draining is returned
	// by Close, and database/sql also keeps it for Err, so both are checked before a parked
	// answer is returned. Checking Err before Close cannot see a failure that the drain has not
	// yet reached (TKT-322).
	if err := rows.Close(); err != nil {
		return false, err
	}
	if err := rows.Err(); err != nil {
		return false, err
	}
	return parked, nil
}

// ParkForReconciliation moves an order to a terminal-for-now state that only a human or
// a later compensation pass can clear. Used when the money is known captured but the
// claim can never be confirmed: completing would sell a seat that is gone, and releasing
// would strand the buyer's money. Refunding needs the PSP port (TKT-56), so the order
// waits, visibly, rather than being silently resolved either way.
func ParkForReconciliation(ctx context.Context, db OutboxDB, orderID, claimID uuid.UUID, reason string) error {
	result, err := db.ExecContext(ctx, `
		UPDATE orders
		SET status='reconciliation_required',
		    recovery_lease_until=NULL,
		    recovery_claim_id=NULL,
		    recovery_parked_at=now(),
		    recovery_last_error=$3,
		    updated_at=now()
		WHERE id=$1 AND recovery_claim_id=$2 AND status IN ('created','payment_unknown','confirmation_pending','release_pending','reconciliation_required')`,
		orderID, claimID, reason)
	if err != nil {
		return err
	}
	if n, _ := result.RowsAffected(); n != 1 {
		return ErrRecoveryConflict
	}
	return nil
}

// releasableOutcome reports whether an outcome PROVES no side effect, which is the only
// basis on which a claim may be released (ADR-016 §Decision 2): `declined` and `timeout`
// are provider terminal answers, `not_attempted` means payments never bound a charge at
// all, `no_side_effect` is a PSP-status-proven release without a provider decision —
// a void, an external cancellation, or a replay proving the charge was never created
// (TKT-115, ADR-032) — and `invalid_instrument` is a token refusal that payments recorded
// as the final result of the operation (TKT-661). A transport failure is not on this list
// and never becomes one.
func releasableOutcome(o string) bool {
	return o == "declined" || o == "timeout" || o == "not_attempted" || o == "no_side_effect" || o == "invalid_instrument"
}

// TerminalStatus maps a releasable outcome to the order's terminal status. `declined` and
// `invalid_instrument` keep their own name. `timeout`, `not_attempted` and `no_side_effect`
// present to the buyer as a timed-out checkout — from their side nothing was charged in any
// of them — but the outcome column keeps the three distinguishable for anyone auditing what
// actually happened.
func TerminalStatus(outcome string) string {
	if outcome == "declined" {
		return "declined"
	}
	if outcome == "invalid_instrument" {
		return "invalid_instrument"
	}
	return "timeout"
}

// RecordTerminalOutcome persists the terminal answer BEFORE a release is attempted, so
// a later pass knows what it is completing (ADR-016 §Decision 2). Without it the release
// is un-restartable: a crash after releasing but before marking the order leaves no
// evidence the outcome was ever known.
//
// It establishes `release_pending` in the SAME statement as the outcome, fenced on the
// claim token, and requires exactly one affected row. All three matter:
//   - Writing the outcome without the status left the durable state unreachable: the
//     next pass saw `created` and re-ran the payments lookup it had already answered,
//     which is the un-restartable case this function exists to prevent. `release_pending`
//     is the state the runner reads to skip straight to the release.
//   - Without the claim fence a runner whose lease lapsed could overwrite the decision of
//     the successor that superseded it.
//   - Without the row check a no-op UPDATE reads as success, and the caller proceeds to
//     release a seat on the strength of an outcome that was never persisted.
//
// A `reconciliation_required` order can already have an outcome: a release that found a confirmed claim parks
// the order after the outcome is recorded. When an operator repairs the claim and unparks the order, recovery
// asks Payments again, and that current answer replaces the old one. Without this case each pass was a conflict
// and the order parked again (ADR-016, amendment of 2026-12-28).
func RecordTerminalOutcome(ctx context.Context, db OutboxDB, orderID, claimID uuid.UUID, outcome string) error {
	if !releasableOutcome(outcome) {
		return fmt.Errorf("terminal outcome %q does not prove absence of a side effect", outcome)
	}
	result, err := db.ExecContext(ctx, `
		UPDATE orders SET terminal_outcome=$2,status='release_pending',updated_at=now()
		WHERE id=$1 AND recovery_claim_id=$3
		  AND (status IN ('created','payment_unknown','release_pending') AND terminal_outcome IS NULL
		       OR status='reconciliation_required')`,
		orderID, outcome, claimID)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrRecoveryConflict
	}
	return nil
}

// QueueForCompensation moves an order to reconciliation_required while KEEPING the
// recovery claim and staying unparked: the same pass continues into the refund, and a
// later failure backs off through ReleaseStuckOrder rather than waiting on a human.
// This is the TKT-115 successor to parking on ErrClaimGone — the compensation exists
// now, so the row is queued work, not an operator's inbox. Fenced on the claim token.
func QueueForCompensation(ctx context.Context, db OutboxDB, orderID, claimID uuid.UUID, reason string) error {
	result, err := db.ExecContext(ctx, `
		UPDATE orders
		SET status='reconciliation_required',
		    recovery_last_error=$3,
		    updated_at=now()
		WHERE id=$1 AND recovery_claim_id=$2 AND status IN ('created','payment_unknown','confirmation_pending')`,
		orderID, claimID, reason)
	if err != nil {
		return err
	}
	if n, _ := result.RowsAffected(); n != 1 {
		return ErrRecoveryConflict
	}
	return nil
}

// MarkRefunded finishes a compensated order: captured money that could not buy its seat
// has been returned by payments (the runner calls this only after a refund 200 or
// status-proven refunded evidence — never on 409/502). The order reaches the terminal
// `refunded` status, the reservation fails, and the claim clears — atomically, fenced
// on the claim token like every recovery write.
func MarkRefunded(ctx context.Context, db *sql.DB, s StuckOrder) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	result, err := tx.ExecContext(ctx, `
		UPDATE orders SET status='refunded',recovery_lease_until=NULL,recovery_claim_id=NULL,updated_at=now()
		WHERE id=$1 AND recovery_claim_id=$2 AND status IN ('created','payment_unknown','confirmation_pending','reconciliation_required')`,
		s.OrderID, s.ClaimID)
	if err != nil {
		return err
	}
	if n, _ := result.RowsAffected(); n != 1 {
		return ErrRecoveryConflict
	}
	if _, err := tx.ExecContext(ctx, `UPDATE reservations SET status='failed' WHERE id=$1 AND status IN ('held','finalizing','unknown')`, s.ReservationID); err != nil {
		return err
	}
	return tx.Commit()
}

// MarkReleased finishes a release-driven failure: the claim is gone, so the order and
// its reservation reach their terminal state. Conditional on the claim id.
func MarkReleased(ctx context.Context, db *sql.DB, s StuckOrder) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	result, err := tx.ExecContext(ctx, `
		UPDATE orders SET status=$2,recovery_lease_until=NULL,recovery_claim_id=NULL,updated_at=now()
		WHERE id=$1 AND recovery_claim_id=$3 AND status IN ('created','release_pending')`,
		s.OrderID, TerminalStatus(s.TerminalOutcome), s.ClaimID)
	if err != nil {
		return err
	}
	if n, _ := result.RowsAffected(); n != 1 {
		return ErrRecoveryConflict
	}
	if _, err := tx.ExecContext(ctx, `UPDATE reservations SET status='failed' WHERE id=$1 AND status IN ('held','finalizing','unknown')`, s.ReservationID); err != nil {
		return err
	}
	return tx.Commit()
}

// RecordOrderFact writes the fact and returns its identity and time, mirroring the
// checkout path's fact write in internal/api/server.go.
//
// The id is derived from the order and fact type rather than generated, so a re-drive
// of the same order recomputes the same id and the insert collapses. Recovery re-drives
// by construction — a generated id would journal a second order.failed for the same
// order on every retry.
//
// occurred_at is read back rather than assumed: on the conflict path the stored row
// keeps the FIRST attempt's timestamp, and that is the one the journal must carry.
//
// ON CONFLICT DO UPDATE, not DO NOTHING. DO NOTHING returns no row on conflict, and
// recovering the timestamp from a second SELECT — even inside the same statement via a
// CTE — can return NOTHING at all: the statement snapshot is taken before ON CONFLICT
// waits on a concurrent uncommitted insert of the same id, so the SELECT still cannot
// see the row that insert just committed. Two runners re-driving one order is precisely
// the case this function exists to survive. DO UPDATE locks the conflicting row and
// returns it, which is why the no-op SET is not pointless.
func RecordOrderFact(ctx context.Context, db OutboxDB, s StuckOrder, factType string) (uuid.UUID, time.Time, error) {
	factID := uuid.NewSHA1(uuid.NameSpaceOID, []byte(s.OrderID.String()+":"+factType))
	rows, err := db.QueryContext(ctx, `
		INSERT INTO order_facts(fact_id,order_id,organizer_id,buyer_id,fact_type,amount,currency)
		VALUES($1,$2,$3,$4,$5,$6,$7)
		ON CONFLICT (fact_id) DO UPDATE SET fact_id=order_facts.fact_id
		RETURNING occurred_at`,
		factID, s.OrderID, s.OrganizerID, s.BuyerID, factType, s.Amount, s.Currency)
	if err != nil {
		return uuid.Nil, time.Time{}, err
	}
	defer func() { _ = rows.Close() }()
	var occurred time.Time
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return uuid.Nil, time.Time{}, err
		}
		return uuid.Nil, time.Time{}, fmt.Errorf("order fact %s returned no row", factID)
	}
	if err := rows.Scan(&occurred); err != nil {
		return uuid.Nil, time.Time{}, err
	}
	if err := rows.Err(); err != nil {
		return uuid.Nil, time.Time{}, err
	}
	return factID, occurred, nil
}

// OrderFactRecorded reports whether the order's fact of this type exists in order_facts.
//
// A read by the deterministic fact id RecordOrderFact derives, so it needs no new index and no
// migration, and it writes nothing — asking must never create the evidence it looks for.
// TKT-285 uses it for the order.created fact: checkout writes buyer_pii BEFORE that fact, so
// its presence proves the delivery details exist.
func OrderFactRecorded(ctx context.Context, db OutboxDB, orderID uuid.UUID, factType string) (bool, error) {
	factID := uuid.NewSHA1(uuid.NameSpaceOID, []byte(orderID.String()+":"+factType))
	rows, err := db.QueryContext(ctx, `SELECT 1 FROM order_facts WHERE fact_id=$1 AND order_id=$2`, factID, orderID)
	if err != nil {
		return false, err
	}
	defer func() { _ = rows.Close() }()
	found := rows.Next()
	return found, rows.Err()
}

// AbandonRecoveryClaim hands back a claim whose order was never driven — a shutdown
// caught the pass mid-batch.
//
// IT NO LONGER REFUNDS AN ATTEMPT, and must not (TKT-300). It used to, because
// ClaimStuckOrders charged up front and an order abandoned by a rolling restart had paid
// for a re-drive it never received; left uncounted, a few restarts would park a perfectly
// healthy order without a single real attempt. The charge now happens in
// ReleaseStuckOrder, i.e. only after a drive, so there is nothing to give back — and a
// decrement here would take the count BELOW the number of attempts actually made,
// handing a persistently failing order extra budget every time a deploy interrupted it.
//
// It is still distinct from ClearRecoveryClaim, which drops the lease after a SUCCESSFUL
// re-drive. The two say different things about what happened, even though the SQL is now
// the same, and a reader arriving at one should not have to work out which.
//
// A token that matches no row returns ErrRecoveryConflict rather than nil (TKT-322). The caller
// believed it held the claim, and the row says it does not. As with ReleaseStuckOrder, that
// proves only that the token matched nothing. It does not name the current owner.
func AbandonRecoveryClaim(ctx context.Context, db OutboxDB, orderID, claimID uuid.UUID) error {
	result, err := db.ExecContext(ctx, `
		UPDATE orders SET recovery_lease_until=NULL,recovery_claim_id=NULL
		WHERE id=$1 AND recovery_claim_id=$2`, orderID, claimID)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrRecoveryConflict
	}
	return nil
}

// ClearRecoveryClaim drops the lease after a successful re-drive, so the row stops
// being re-claimed once it has reached a terminal state by other means.
func ClearRecoveryClaim(ctx context.Context, db OutboxDB, orderID, claimID uuid.UUID) error {
	_, err := db.ExecContext(ctx, `
		UPDATE orders SET recovery_lease_until=NULL,recovery_claim_id=NULL,recovery_last_error=NULL
		WHERE id=$1 AND recovery_claim_id=$2`, orderID, claimID)
	return err
}

// --- The operator path out of a parked order (TKT-146) ---------------------------
//
// ReleaseStuckOrder parks a row once its attempts are exhausted and ClaimStuckOrders
// excludes parked rows, so nothing in this service revisited one: ADR-016 §Decision 1
// says as much ("nothing revisits a parked order") and its §Consequences names the
// population that hurts most — `confirmation_pending` whose confirm is terminally
// impossible parks as `reconciliation_required` holding CAPTURED money. This makes an
// operator the thing that revisits it. Deliberately an operator and not a scheduler:
// ADR-016 refuses to re-drive on a timer something that already failed its budget.

// ErrRecoveryOrderNotFound, ErrRecoveryOrderNotParked and ErrRecoveryOrderStatusNotClaimable
// are the three preconditions of UnparkOrder, kept DISTINCT rather than collapsed into one
// "cannot unpark". An operator acting during an incident needs to know which of "I typed the
// wrong id", "someone already did this" and "this row is in a state the runner cannot drive"
// they are looking at; the three call for three different next actions.
var (
	ErrRecoveryOrderNotFound           = errors.New("order not found")
	ErrRecoveryOrderNotParked          = errors.New("order is not parked")
	ErrRecoveryOrderStatusNotClaimable = errors.New("order status is not one the recovery runner can claim")
)

// claimableRecoveryStatuses is the status set ClaimStuckOrders selects on. Unparking a row
// outside it would clear the marker and achieve nothing, because the runner would still not
// select the row — a silent no-op wearing a success message.
//
// It duplicates the literal list in ClaimStuckOrders' SQL, which is a real cost. The
// alternative — building that query's IN clause from this slice — was rejected: the claim
// query is the hot path of the recovery runner and its SQL is meant to be read as one piece.
// TestUnparkedOrderIsClaimedAgainByTheRunner is what keeps the two honest, because it drives
// a real unpark through the real claim query.
var claimableRecoveryStatuses = map[string]bool{
	"created":                 true,
	"payment_unknown":         true,
	"confirmation_pending":    true,
	"release_pending":         true,
	"reconciliation_required": true,
}

// ParkedOrder is one row of the operator listing: everything needed to decide whether an
// order should be unparked, and nothing that would make the listing a buyer-facing read.
type ParkedOrder struct {
	OrderID   uuid.UUID
	Status    string
	Attempts  int
	ParkedAt  time.Time
	LastError sql.NullString
	// TerminalOutcome is the answer recorded before a release was attempted, empty when
	// none ever was. It is reported because it is the single most useful thing for
	// deciding what a parked order needs — never as an input to a decision this command
	// makes (ADR-016 §Decision 2 keeps that reasoning in the runner).
	TerminalOutcome sql.NullString
}

// ListParkedOrders reports every order excluded from recovery by a park marker.
//
// Takes OutboxDB rather than *sql.DB: it is a read and needs nothing wider. Unbounded and
// unpaged on purpose — the parked population is bounded by attempt exhaustion, so a listing
// long enough to need paging is itself the finding, and truncating it would hide exactly
// that. Ordered oldest-first because the oldest park is the one that has been waiting.
func ListParkedOrders(ctx context.Context, db OutboxDB) ([]ParkedOrder, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT id, status, recovery_attempts, recovery_parked_at, recovery_last_error, terminal_outcome
		FROM orders
		WHERE recovery_parked_at IS NOT NULL
		ORDER BY recovery_parked_at, id`)
	if err != nil {
		return nil, fmt.Errorf("list parked orders: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []ParkedOrder
	for rows.Next() {
		var p ParkedOrder
		if err := rows.Scan(&p.OrderID, &p.Status, &p.Attempts, &p.ParkedAt,
			&p.LastError, &p.TerminalOutcome); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// UnparkOrder returns one parked order to the claimable set and records why.
//
// It takes *sql.DB, not the OutboxDB every neighbour here takes, because it needs a
// transaction: the reset and its evidence row must land together or not at all. Widening
// OutboxDB to carry BeginTx was the alternative and was rejected — that interface is narrow
// so the outbox drainer can be exercised without a live PostgreSQL, and handing it a
// transaction surface for one caller's benefit gives that up. Do not "tidy" this signature
// back to match its neighbours.
//
// What it does NOT do is the load-bearing half — stated precisely, because the loose version
// of this sentence is wrong. It does not touch `status`, does not read or write
// `terminal_outcome`, does not call the PSP, and writes no money column. The decision about
// captured funds stays where ADR-016 §Decision 2 and ADR-032 put it: in the runner, on durable
// provider evidence.
//
// But it is NOT true that an unpark "decides nothing about money" (ai-review F2). A parked
// `reconciliation_required` order can hold captured funds, and clearing its marker is exactly
// what re-admits it to `resolveQueuedCompensation`. That step first requires that the payment
// operation belongs to the order; an operation of another order parks it again (TKT-586). Then a
// `captured` PSP status carrying positive durable captured-amount evidence is submitted for
// refund, and only AFTERWARDS does
// `inventory.Release` discover whether the claim was already confirmed — re-parking as "refunded
// money against a confirmed claim" when it was. (A `captured` status with no such evidence
// re-parks in one pass instead, without refunding. An operation from before payments migration
// 0002 has no owner either, so the order retries and parks after ten attempts. A paid
// `confirmation_pending` order and a `release_pending` order with `not_attempted` have no owner
// check.) That
// ordering is the runner's, is reachable on `main` for any UNPARKED `reconciliation_required`
// row (migration 0005's backfill created a population of them), and is not this function's to
// change. What is this function's is to not pretend otherwise: an unpark is a decision to let
// the runner decide again, and an operator who has not established what the order actually
// needs should not make it. `list-parked` prints `recovery_last_error` first for that reason.
//
// It also leaves `updated_at` alone, which is not an omission. ClaimStuckOrders requires
// `updated_at < now() - interval '2 minutes'` to keep recovery off orders belonging to a live
// checkout; refreshing it here would exclude the order for two minutes for a reason unrelated
// to parking — the trap RecordTerminalOutcome already sprang.
//
// Adversary (ADR-021): the evidence row is about an HONEST operator. Anyone with commerce's
// database credentials can write, alter or delete these rows and nothing here would notice.
func UnparkOrder(ctx context.Context, db *sql.DB, orderID uuid.UUID, reason string) error {
	// Refused before the transaction opens: the reason is the only thing an unpark records
	// that could not be derived from the row itself, and a blank one leaves evidence that
	// looks complete and says nothing.
	reason = strings.TrimSpace(reason)
	if reason == "" {
		return errors.New("a reason is required: it is the only part of the record a later reader cannot reconstruct")
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("unpark order: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	// FOR UPDATE, so a second operator racing this one blocks here and then observes the
	// cleared marker rather than writing a second evidence row for one intervention.
	var (
		status   string
		parkedAt sql.NullTime
		attempts int
		lastErr  sql.NullString
	)
	err = tx.QueryRowContext(ctx, `
		SELECT status, recovery_parked_at, recovery_attempts, recovery_last_error
		FROM orders WHERE id=$1 FOR UPDATE`, orderID).
		Scan(&status, &parkedAt, &attempts, &lastErr)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w: %s", ErrRecoveryOrderNotFound, orderID)
	}
	if err != nil {
		return fmt.Errorf("read order %s: %w", orderID, err)
	}
	// The three predicates, in this order and each reported separately. Order matters:
	// checking status first would report "not claimable" for an order that is simply not
	// parked, which sends an operator looking for a state problem that does not exist.
	if !parkedAt.Valid {
		return fmt.Errorf("%w: %s", ErrRecoveryOrderNotParked, orderID)
	}
	if !claimableRecoveryStatuses[status] {
		// No code path in this service produces a parked row with a status outside the
		// claimable set — ReleaseStuckOrder parks without touching status, and
		// ParkForReconciliation sets one that is in the set. This is a fail-closed guard
		// against a row someone wrote by hand, and clearing its marker would look like a
		// resolution while leaving the order just as unreachable.
		return fmt.Errorf("%w: %s is %q", ErrRecoveryOrderStatusNotClaimable, orderID, status)
	}

	// The reset mirrors migration 0005_psp_recovery.sql, which re-opened a bulk population
	// the same way and wrote down why: recovery_last_error is RETAINED as operator context,
	// and attempts reset so a newly-actionable row gets a full retry budget. That reset is
	// not cosmetic — ReleaseStuckOrder re-parks on `recovery_attempts>=MaxRecoveryAttempts`,
	// so clearing the marker alone buys exactly one re-drive before the row parks again.
	result, err := tx.ExecContext(ctx, `
		UPDATE orders
		SET recovery_parked_at=NULL,
		    recovery_attempts=0,
		    recovery_next_attempt_at=now(),
		    recovery_claim_id=NULL,
		    recovery_lease_until=NULL
		WHERE id=$1 AND recovery_parked_at IS NOT NULL`, orderID)
	if err != nil {
		return fmt.Errorf("unpark order %s: %w", orderID, err)
	}
	// Belt and braces behind the row lock: a zero-row update after a locked read that saw a
	// marker would mean the row changed under a lock that should have prevented it, and
	// committing the evidence row anyway would record an intervention that did not happen.
	if n, _ := result.RowsAffected(); n != 1 {
		return ErrRecoveryConflict
	}

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO order_recovery_unparks
		  (id, order_id, reason, pre_recovery_attempts, pre_recovery_parked_at, pre_recovery_last_error)
		VALUES ($1,$2,$3,$4,$5,$6)`,
		uuid.New(), orderID, reason, attempts, parkedAt.Time, lastErr); err != nil {
		return fmt.Errorf("record unpark of %s: %w", orderID, err)
	}
	return tx.Commit()
}

// RecoveryBacklog is the parked population, as an operator needs to read it: how many
// orders are waiting for a human, how many of those need the harder kind of attention,
// and how long the oldest has been waiting. Since TKT-321 it also carries a second,
// separate population in EligibleUnparked: the unparked rows that the claim would select
// now. The four parked fields do not include those rows.
//
// The parked fields count only PARKED rows, and that predicate is the whole point rather than a
// detail. `QueueForCompensation` moves an order to `reconciliation_required` while
// deliberately leaving it unparked — migration 0005 states it directly: "an UNPARKED
// reconciliation_required row is a queued compensation, not a human's inbox." Counting by
// status alone would report the runner's in-flight work as an operator backlog.
type RecoveryBacklog struct {
	// Parked counts parked orders OUTSIDE reconciliation_required — the ones that
	// exhausted MaxRecoveryAttempts and are no longer retried (ADR-016 §Decision 1,
	// deliberately). Nothing revisits them, so this number is the last notice anyone
	// gets that they exist.
	Parked int64
	// ReconciliationRequired counts parked reconciliation_required orders. Separate
	// because the resolution differs in kind, not degree: these may hold captured money
	// (ADR-016 §Consequences), and what a re-drive would do to one depends on provider
	// evidence (ADR-032). A count that merged them could not tell an operator which
	// kind of problem they have.
	ReconciliationRequired int64
	// Total counts every parked order. Carried so the two splits can be asserted to sum
	// to it — a total that disagrees is a defect neither split alone can show.
	Total int64
	// OldestAgeSeconds is the age of the oldest park, measured from recovery_parked_at.
	// A count cannot distinguish a small, old backlog from a large, fresh one, and those
	// are different incidents: the first is something stuck, the second something down.
	OldestAgeSeconds int64
	// EligibleUnparked is the population that ClaimStuckOrders would select now. Those rows
	// are unparked by definition (TKT-321). A runner that stops claiming does not park its
	// rows, so the parked fields cannot show it. This field can.
	EligibleUnparked EligibleUnparkedRecoveryBacklog
}

// parkedRecoveryBacklogSQL is the parked aggregate. Its predicates and its age expression are the
// ones this read had before TKT-321.
//
// IS DISTINCT FROM rather than <>: `status` is NOT NULL today, so the two agree, but
// a predicate whose unknown case silently drops the row from BOTH counts is a guard
// that fails open one schema change later.
const parkedRecoveryBacklogSQL = `
		SELECT count(*) FILTER (WHERE status IS DISTINCT FROM 'reconciliation_required') AS parked,
		       count(*) FILTER (WHERE status = 'reconciliation_required') AS reconciliation_required,
		       count(*) AS total,
		       coalesce(max(extract(epoch FROM now()-recovery_parked_at))::bigint, 0) AS oldest_age_seconds
		FROM orders
		WHERE recovery_parked_at IS NOT NULL`

// recoveryBacklogSQL reads the parked aggregate and the eligible-unparked aggregate in ONE
// statement. Each aggregate returns exactly one row, so the CROSS JOIN returns exactly one row.
// One statement means one snapshot and one now() for all six values.
const recoveryBacklogSQL = `
		SELECT p.parked, p.reconciliation_required, p.total, p.oldest_age_seconds,
		       e.eligible_unparked, e.eligible_unparked_oldest_age_seconds
		FROM (` + parkedRecoveryBacklogSQL + `) p
		CROSS JOIN (` + eligibleUnparkedRecoveryBacklogSQL + `) e`

// ReadRecoveryBacklog reports the parked population and the eligible-unparked population for
// observability. It is not a gate: nothing here can make commerce unready.
//
// Takes *sql.DB like its two siblings ReadReversalBacklog and ReadExchangeReversalBacklog,
// not the OutboxDB that ListParkedOrders takes. That narrowing exists so the outbox drainer
// can be exercised without a live PostgreSQL; a metrics read has no such need, and
// OutboxDB does not carry QueryRowContext anyway.
//
// Unindexed on purpose, inheriting TKT-146's reasoning for `list-parked`: the parked
// population is bounded by attempt exhaustion, so a scan long enough to matter is itself
// the finding. An index here would mean a migration. That argument covers the parked
// aggregate only. The eligible-unparked population is not bounded by attempt exhaustion; its
// aggregate uses the partial index orders_recovery_claimable_idx (TKT-321).
func ReadRecoveryBacklog(ctx context.Context, db *sql.DB) (RecoveryBacklog, error) {
	var b RecoveryBacklog
	err := db.QueryRowContext(ctx, recoveryBacklogSQL).
		Scan(&b.Parked, &b.ReconciliationRequired, &b.Total, &b.OldestAgeSeconds,
			&b.EligibleUnparked.Count, &b.EligibleUnparked.OldestAgeSeconds)
	if err != nil {
		return RecoveryBacklog{}, fmt.Errorf("read recovery backlog: %w", err)
	}
	return b, nil
}

// EligibleUnparkedRecoveryBacklog is the unparked population the claim would select right now:
// how many such orders there are, and the age of the oldest, measured from recovery_next_attempt_at.
type EligibleUnparkedRecoveryBacklog struct {
	Count            int64
	OldestAgeSeconds int64
}

// ReadEligibleUnparkedRecoveryBacklog reports the eligible-unparked population alone. The gauge
// does not call it: the gauge reads ReadRecoveryBacklog, which runs the same aggregate constant
// inside its one statement. This read exists so the population can be read by itself.
func ReadEligibleUnparkedRecoveryBacklog(ctx context.Context, db *sql.DB) (EligibleUnparkedRecoveryBacklog, error) {
	var e EligibleUnparkedRecoveryBacklog
	if err := db.QueryRowContext(ctx, eligibleUnparkedRecoveryBacklogSQL).Scan(&e.Count, &e.OldestAgeSeconds); err != nil {
		return EligibleUnparkedRecoveryBacklog{}, fmt.Errorf("read eligible unparked recovery backlog: %w", err)
	}
	return e, nil
}
