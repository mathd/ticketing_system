package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

// Post-purchase refunds, commerce half (TKT-156, ADR-037).
//
// Commerce owns the QUANTITY ceiling and the persisted unit price; payments owns the
// captured-money ceiling. Neither can enforce the other's honestly, so both do their own
// under their own row lock — see BindRefundLeg on the payments side.

var (
	// ErrOrderNotRefundable reports an order whose checkout did not end in `completed`.
	// Recovery's `refunded` is in that set: it means a FAILED checkout whose money was
	// returned, which is not a purchase anyone can refund.
	ErrOrderNotRefundable = errors.New("only a completed order can be refunded")
	// ErrReplacementNotRefundable reports the replacement order of an exchange (TKT-734). Payments has no charge under its
	// key, so only the manual procedure of the order recovery runbook can refund it.
	ErrReplacementNotRefundable = errors.New("this order is the replacement of an earlier exchange; Commerce cannot refund it, follow the manual refund procedure")
	// ErrRefundExceedsOrder reports that this refund would take the cumulative refunded
	// quantity past what was sold. PENDING refunds count — an unresolved refund may yet
	// settle, and releasing its allowance is how an order gets over-refunded. The one
	// exception is a refund with a recorded `abandoned` outcome (TKT-525 S2, ADR-087 §12).
	ErrRefundExceedsOrder = errors.New("refund would exceed the order quantity")
	// ErrRefundConflict reports the same idempotency key used with a different request.
	ErrRefundConflict = errors.New("refund idempotency key reused with a different request")
	// ErrRefundNoMoney reports an order with nothing to refund. No provider issues a
	// zero-amount refund, and pretending one happened would fabricate a money fact.
	ErrRefundNoMoney = errors.New("order has no captured money to refund")
	// ErrOrderHasAbandonedRefund refuses a FRESH cancellation bind (a new key in the reserved
	// `cancel:` namespace) on an order with any recorded `abandoned` outcome, including after
	// staff completed a replacement (TKT-525, ADR-040 §3, ADR-087). The runner cannot tell which
	// abandoned units a staff refund replaced, so a further refund of the order is a staff
	// decision.
	ErrOrderHasAbandonedRefund = errors.New("an operator abandoned a refund of this order; a further refund needs a staff decision")
)

// RefundRequest is one staff refund instruction.
type RefundRequest struct {
	OrderID, OrganizerID uuid.UUID
	Quantity             int32
	IdempotencyKey       string
	Actor, Reason        string
}

// Refund is a durable refund attempt.
type Refund struct {
	// ReversalRefused reports that the last downstream call of a drive was answered with a refusal. It
	// is the answer of one drive and is not stored.
	ReversalRefused bool
	ID              uuid.UUID
	OrderID         uuid.UUID
	OrganizerID     uuid.UUID
	Quantity        int32
	UnitAmount      int64
	Amount          int64
	Currency        string
	Status          string
	Completed       bool
	// TicketsVoided reports whether the ticket-voiding half of the reversal has been
	// discharged (TKT-157). Money and reversal are tracked separately on purpose: a
	// refund whose money moved but whose tickets are still valid is a real state, and
	// it has to be visible rather than rounded up to "done".
	TicketsVoided bool
	// ExchangeReplacement reports that the order is the replacement of an exchange, from the
	// identity of the order (isReplacementOrder), so also after an unwind of that exchange. Only
	// a refund that an older version wrote has it (TKT-734).
	// ReplacementSwitched reports that Commerce recorded the switch of every live exchange with
	// this replacement (tickets_exchanged_at). The refund service asks Access for issuance only
	// for a replacement whose switch is not recorded (D22).
	ExchangeReplacement, ReplacementSwitched bool
	// Abandoned reports a recorded `abandoned` operator outcome for this refund, in its own
	// organizer (TKT-525 S2, ADR-087). The refund stays pending and is never driven again: the
	// shared refund service refuses it before any payments call, and the bulk runner skips it.
	Abandoned bool
	// CapacityReturned reports the second obligation (TKT-161). Independent of
	// TicketsVoided in storage, but NOT in execution: the return is attempted only once
	// voiding has happened, because freeing the seat while the ticket still admits is the
	// one ordering that can oversell (ADR-038 §1).
	CapacityReturned bool
	// HoldID is the inventory claim the reservation holds — the thing capacity is
	// returned against.
	HoldID           uuid.UUID
	BuyerID          uuid.UUID
	RefundedQty      int32
	RefundedAmount   int64
	OrderRefundState string
	// PaymentSourceKey is the order's checkout idempotency key, which IS the key payments
	// bound the charge operation under: `checkout` passes the same header string to
	// `INSERT INTO orders(idempotency_key…)` and to `POST /internal/charges`. Nothing in
	// either service's types says so, so it is read here once and pinned by a test.
	PaymentSourceKey string
	// CreatedAt is the row's stable creation time. The compensating fact's occurred_at
	// comes from here, never the clock: the fact id is deterministic and the journal
	// compares the whole canonical fact on replay.
	CreatedAt time.Time
}

// RefundID derives a refund's identity from its organizer and idempotency key, so a
// retry that lost its response re-derives the same id — and therefore the same
// deterministic fact ids downstream — rather than minting a second refund.
func RefundID(org uuid.UUID, idempotencyKey string) uuid.UUID {
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte("refund:"+org.String()+":"+idempotencyKey))
}

// RefundFactID derives the commerce journal fact id for one refund. Namespaced on the
// refund identity rather than on (order, type): the checkout helper's `order+type`
// derivation cannot distinguish two partial refunds of the same order, so a second one
// would silently collide.
func RefundFactID(refundID uuid.UUID) uuid.UUID {
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte(refundID.String()+":order.refunded"))
}

// BindOrderRefund inserts-or-loads the one refund for (organizer, idempotency key) under
// the order row lock, enforcing the quantity ceiling.
//
// FOR UPDATE on the order, not on the refund: the ceiling is a property of the order, and
// two refunds that individually fit can only be judged together by whoever holds it. No
// provider call happens inside this transaction.
func BindOrderRefund(ctx context.Context, db *sql.DB, in RefundRequest) (Refund, error) {
	if in.Quantity < 1 {
		return Refund{}, errors.New("refund quantity must be positive")
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return Refund{}, err
	}
	defer func() { _ = tx.Rollback() }()

	var status, chargeKey, currency string
	var buyer, hold, reservation uuid.UUID
	var soldQty int32
	var unit int64
	err = tx.QueryRowContext(ctx, `
		SELECT o.status, o.idempotency_key, r.id, r.buyer_id, r.hold_id, r.quantity, r.unit_amount, r.currency
		FROM orders o JOIN reservations r ON r.id = o.reservation_id
		WHERE o.id=$1 AND r.organizer_id=$2 FOR UPDATE OF o`, in.OrderID, in.OrganizerID).
		Scan(&status, &chargeKey, &reservation, &buyer, &hold, &soldQty, &unit, &currency)
	if err != nil {
		return Refund{}, err
	}

	// An exchange replacement whose abandonment started cannot bind or replay a refund
	// (TKT-498, ADR-039 §2). Under the order lock and BEFORE the replay, so a refund bound before
	// the reservation is not handed back to a caller that would dispatch it. The exchange is
	// found by the replacement RESERVATION, which the basis persists before settlement publishes
	// replacement_order_id, in this organizer only. The reservation transaction locks this order
	// before it writes the marker, so this read sees a reservation entirely or not at all.
	//
	// The same read gives the refund service the switch marker (D22). The schema does not make
	// the reservation unique across exchanges, so the switch counts as recorded only when every
	// such exchange recorded it. The identity of a replacement does not come from this read,
	// because an unwind removes the row and not the replacement (TKT-734).
	var abandoning, switched bool
	if err := tx.QueryRowContext(ctx, `
		SELECT coalesce(bool_or(abandonment_started_at IS NOT NULL), false),
		       coalesce(bool_and(tickets_exchanged_at IS NOT NULL), false)
		FROM order_exchanges WHERE organizer_id=$1 AND replacement_reservation_id=$2`,
		in.OrganizerID, reservation).Scan(&abandoning, &switched); err != nil {
		return Refund{}, err
	}
	if abandoning {
		return Refund{}, ErrExchangeReplacementAbandoned
	}
	replacement := isReplacementOrder(chargeKey, reservation)

	id := RefundID(in.OrganizerID, in.IdempotencyKey)
	fingerprint := refundFingerprint(in)
	// The replay resolves BEFORE eligibility is re-derived, mirroring the payments
	// compensation path: a refund that already settled must answer as itself, not be
	// re-judged against a ceiling its own progress has moved.
	existing, found, err := lookupRefund(ctx, tx, in.OrganizerID, id)
	if err != nil {
		return Refund{}, err
	}
	if found {
		if existing.fingerprint != fingerprint {
			return Refund{}, ErrRefundConflict
		}
		out := existing.refund
		out.OrganizerID, out.BuyerID, out.PaymentSourceKey, out.HoldID = in.OrganizerID, buyer, chargeKey, hold
		out.ExchangeReplacement, out.ReplacementSwitched = replacement, switched
		out.RefundedQty, out.RefundedAmount, out.OrderRefundState, err = orderProjection(ctx, tx, in.OrderID)
		if err != nil {
			return Refund{}, err
		}
		return out, tx.Commit()
	}

	if status != "completed" {
		return Refund{}, ErrOrderNotRefundable
	}
	// An order an exchange already owns cannot also be refunded — it would be reversed
	// twice (TKT-158). Both paths take the order row lock above, so this read cannot race
	// an exchange being bound; the lock is what makes the check meaningful rather than
	// advisory.
	var exchanges int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM order_exchanges WHERE source_order_id=$1`, in.OrderID).Scan(&exchanges); err != nil {
		return Refund{}, err
	}
	if exchanges > 0 {
		return Refund{}, ErrOrderNotRefundable
	}
	if unit <= 0 {
		return Refund{}, ErrRefundNoMoney
	}
	// Under the order lock, and before the ceiling, so an order with an abandoned refund and a
	// pending staff replacement answers this terminal refusal rather than a retried ceiling
	// failure. FinishAbandonment holds the same order lock, so this sees an abandonment entirely
	// or not at all. order_refunds comes first in FROM (0027's lock invariant). A staff key never
	// carries the prefix: the staff endpoint rejects it.
	if strings.HasPrefix(in.IdempotencyKey, CancellationRefundKeyPrefix) {
		var abandoned bool
		if err := tx.QueryRowContext(ctx, `
			SELECT EXISTS (
			  SELECT 1 FROM order_refunds rf
			  JOIN refund_outcomes o
			    ON o.organizer_id = rf.organizer_id AND o.subject_kind = 'order_refund'
			   AND o.subject_id = rf.id AND o.kind = 'abandoned'
			  WHERE rf.order_id=$1 AND rf.organizer_id=$2)`, in.OrderID, in.OrganizerID).Scan(&abandoned); err != nil {
			return Refund{}, err
		}
		if abandoned {
			return Refund{}, ErrOrderHasAbandonedRefund
		}
	}
	// After the replay, so a refund that an older version wrote can still end. After the two
	// refusals above, because a free order gets a void and an abandoned refund keeps its own
	// answer. Before the ceiling, which says nothing about why no quantity of this order can be
	// refunded (TKT-734).
	if replacement {
		return Refund{}, ErrReplacementNotRefundable
	}
	// Every refund of the order counts, pending ones included, EXCEPT one with a matching
	// `abandoned` operator outcome (TKT-525 S2, ADR-087): payments has proven its provider
	// refund terminally failed and released its money allowance first, and an operator recorded
	// that nobody will refund that attempt. An outside completion still counts; so does every
	// ordinary pending refund. Both reads of order_refunds take the authenticated organizer in
	// SQL: a refund row under another organizer has no say in this one's decision.
	var refundedQty sql.NullInt32
	if err := tx.QueryRowContext(ctx, `
		SELECT sum(rf.quantity) FROM order_refunds rf
		WHERE rf.order_id=$1 AND rf.organizer_id=$2
		  AND NOT EXISTS (
		    SELECT 1 FROM refund_outcomes o
		    WHERE o.organizer_id = rf.organizer_id AND o.subject_kind = 'order_refund'
		      AND o.subject_id = rf.id AND o.kind = 'abandoned')`, in.OrderID, in.OrganizerID).Scan(&refundedQty); err != nil {
		return Refund{}, err
	}
	if refundedQty.Int32+in.Quantity > soldQty {
		return Refund{}, ErrRefundExceedsOrder
	}

	// q × unit_amount, never total ÷ q: the total is a product, and dividing it back
	// introduces a rounding step on a money path that has none.
	amount := int64(in.Quantity) * unit
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO order_refunds(organizer_id,id,order_id,idempotency_key,request_fingerprint,quantity,unit_amount,amount,currency,actor,reason)
		VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)`,
		in.OrganizerID, id, in.OrderID, in.IdempotencyKey, fingerprint, in.Quantity, unit, amount, currency, in.Actor, in.Reason); err != nil {
		return Refund{}, err
	}
	bound, found, err := lookupRefund(ctx, tx, in.OrganizerID, id)
	if err != nil {
		return Refund{}, err
	}
	if !found {
		return Refund{}, errors.New("refund row missing after bind")
	}
	out := bound.refund
	out.OrganizerID, out.BuyerID, out.PaymentSourceKey, out.HoldID = in.OrganizerID, buyer, chargeKey, hold
	out.ExchangeReplacement, out.ReplacementSwitched = replacement, switched
	out.RefundedQty, out.RefundedAmount, out.OrderRefundState, err = orderProjection(ctx, tx, in.OrderID)
	if err != nil {
		return Refund{}, err
	}
	return out, tx.Commit()
}

// refundFingerprint is what makes a reused idempotency key with a different body a
// conflict rather than a silent replay of somebody else's refund, exactly as ClaimCheckout
// treats a reused checkout key.
func refundFingerprint(in RefundRequest) string {
	sum := sha256.Sum256([]byte(in.OrderID.String() + "\x00" + strconv.Itoa(int(in.Quantity)) + "\x00" + in.Actor + "\x00" + in.Reason))
	return hex.EncodeToString(sum[:])
}

type storedRefund struct {
	refund      Refund
	fingerprint string
}

func lookupRefund(ctx context.Context, q rowQuerier, org, id uuid.UUID) (storedRefund, bool, error) {
	var s storedRefund
	var createdAt time.Time
	var voidedAt, returnedAt sql.NullTime
	err := q.QueryRowContext(ctx, `
		SELECT id,order_id,request_fingerprint,quantity,unit_amount,amount,currency,status,created_at,tickets_voided_at,capacity_returned_at,
		       EXISTS (SELECT 1 FROM refund_outcomes o
		               WHERE o.organizer_id=$1 AND o.subject_kind='order_refund' AND o.subject_id=$2 AND o.kind='abandoned')
		FROM order_refunds WHERE organizer_id=$1 AND id=$2`, org, id).
		Scan(&s.refund.ID, &s.refund.OrderID, &s.fingerprint, &s.refund.Quantity, &s.refund.UnitAmount,
			&s.refund.Amount, &s.refund.Currency, &s.refund.Status, &createdAt, &voidedAt, &returnedAt,
			&s.refund.Abandoned)
	if errors.Is(err, sql.ErrNoRows) {
		return storedRefund{}, false, nil
	}
	if err != nil {
		return storedRefund{}, false, err
	}
	s.refund.Completed = s.refund.Status == "completed"
	s.refund.TicketsVoided = voidedAt.Valid
	s.refund.CapacityReturned = returnedAt.Valid
	s.refund.CreatedAt = createdAt.UTC().Truncate(time.Microsecond)
	return s, true, nil
}

type rowQuerier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// LookupRefundByID reads one refund by its derived identity. Exported for the bulk
// cancellation runner (TKT-159), which must resolve whether a cancellation refund for an
// order ALREADY exists before it computes anything: a resumed run has to replay its own
// earlier attempt rather than bind a second refund against a ceiling the first one is
// already consuming. Same query as the internal lookup — deliberately not a second one.
//
// OrganizerID/BuyerID/HoldID/PaymentSourceKey are not populated: they live on the order
// and reservation, and the caller that needs them reads them through BindOrderRefund.
func LookupRefundByID(ctx context.Context, db *sql.DB, org, id uuid.UUID) (Refund, bool, error) {
	s, found, err := lookupRefund(ctx, db, org, id)
	if err != nil || !found {
		return Refund{}, false, err
	}
	s.refund.OrganizerID = org
	return s.refund, true, nil
}

// OrderCancellationState is what the bulk runner decides an order's outcome from: the
// quantity ceiling, the money already returned, and whether EVERY refund of the order has
// discharged both of its obligations.
type OrderCancellationState struct {
	SoldQuantity int32
	UnitAmount   int64
	// TotalAmount is what the buyer was actually CHARGED, which is not
	// quantity × UnitAmount: migration 0014 establishes `total = face + passed_on`,
	// so a zero-FACE ticket carrying a passed-on fee has UnitAmount 0 and a real
	// captured total. Carried separately because the void's eligibility turns on
	// "nothing was captured", and UnitAmount alone cannot answer that (TKT-171,
	// ai-review F1).
	TotalAmount      int64
	Currency         string
	OrderStatus      string
	RefundedQuantity int32
	RefundedAmount   int64
	RefundStatus     string
	// The two obligations are counted SEPARATELY, not collapsed into one "outstanding"
	// flag. Voiding can succeed while the capacity return fails — that is the ordinary
	// case for a seated order — and a report that says both are outstanding is telling the
	// operator to chase work that is already done (ADR-038 §6: independent obligations).
	VoidingOutstanding  int
	CapacityOutstanding int
	// OwnOutstanding counts obligations on the caller's OWN refund (the one whose id it
	// passed). Only those are repairable by retrying — replaying that refund re-drives
	// them. An obligation on someone else's refund needs that refund's idempotency key,
	// which this row does not have, so retrying it is pure waste.
	OwnOutstanding int
}

// Outstanding reports whether either obligation is still owed.
func (s OrderCancellationState) Outstanding() bool {
	return s.VoidingOutstanding > 0 || s.CapacityOutstanding > 0
}

// ReadOrderCancellationState reads an order's refund position for the bulk runner, scoped
// by organizer through the reservation — `orders` carries no organizer_id of its own.
func ReadOrderCancellationState(ctx context.Context, db *sql.DB, org, order, ownRefund uuid.UUID) (OrderCancellationState, error) {
	var s OrderCancellationState
	if err := db.QueryRowContext(ctx, `
		SELECT r.quantity, r.unit_amount, r.total_amount, r.currency, o.status, o.refunded_quantity, o.refunded_amount, o.refund_status
		FROM orders o JOIN reservations r ON r.id = o.reservation_id
		WHERE o.id=$1 AND r.organizer_id=$2`, order, org).
		Scan(&s.SoldQuantity, &s.UnitAmount, &s.TotalAmount, &s.Currency, &s.OrderStatus,
			&s.RefundedQuantity, &s.RefundedAmount, &s.RefundStatus); err != nil {
		return OrderCancellationState{}, err
	}
	if err := db.QueryRowContext(ctx, `
		SELECT count(*) FILTER (WHERE tickets_voided_at IS NULL),
		       count(*) FILTER (WHERE capacity_returned_at IS NULL),
		       count(*) FILTER (WHERE id=$3 AND (tickets_voided_at IS NULL OR capacity_returned_at IS NULL))
		FROM order_refunds
		WHERE organizer_id=$1 AND order_id=$2 AND status='completed'`, org, order, ownRefund).
		Scan(&s.VoidingOutstanding, &s.CapacityOutstanding, &s.OwnOutstanding); err != nil {
		return OrderCancellationState{}, err
	}
	return s, nil
}

// OrderRefundProjection reads an order's aggregate refund state. Exported for the
// handler, which needs the projection AFTER completing a refund and must not re-bind the
// refund (and re-take the order lock) just to read three columns.
func OrderRefundProjection(ctx context.Context, db *sql.DB, order uuid.UUID) (int32, int64, string, error) {
	return orderProjection(ctx, db, order)
}

func orderProjection(ctx context.Context, q rowQuerier, order uuid.UUID) (int32, int64, string, error) {
	var qty int32
	var amount int64
	var state string
	err := q.QueryRowContext(ctx, `SELECT refunded_quantity,refunded_amount,refund_status FROM orders WHERE id=$1`, order).Scan(&qty, &amount, &state)
	return qty, amount, state, err
}

// CompleteOrderRefund records the payments fact and advances the order's refund
// projection, in ONE transaction under the order row lock. Only the first completion
// writes (the status guard), so a replayed completion cannot double the projection.
func CompleteOrderRefund(ctx context.Context, db *sql.DB, org, refundID, paymentFactID uuid.UUID) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	var order uuid.UUID
	var quantity int32
	var amount int64
	var status string
	if err := tx.QueryRowContext(ctx, `SELECT order_id,quantity,amount,status FROM order_refunds WHERE organizer_id=$1 AND id=$2 FOR UPDATE`, org, refundID).
		Scan(&order, &quantity, &amount, &status); err != nil {
		return err
	}
	if status == "completed" {
		return tx.Commit()
	}
	// Lock the order before touching the projection: CompleteOrderRefund and
	// BindOrderRefund both read the refund set, and taking the order lock second here
	// would let two completions interleave their read-modify-write of the aggregate.
	var sold int32
	if err := tx.QueryRowContext(ctx, `
		SELECT r.quantity FROM orders o JOIN reservations r ON r.id=o.reservation_id
		WHERE o.id=$1 FOR UPDATE OF o`, order).Scan(&sold); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE order_refunds SET status='completed',payment_fact_id=$3,completed_at=now()
		WHERE organizer_id=$1 AND id=$2 AND status='pending'`, org, refundID, paymentFactID); err != nil {
		return err
	}
	if err := advanceOrderRefundProjection(ctx, tx, org, order, quantity, amount, sold); err != nil {
		return err
	}
	return tx.Commit()
}

// advanceOrderRefundProjection adds one completed refund to its order's projection. It is the
// ONE projection arithmetic, shared by CompleteOrderRefund and the operator's outside
// completion (TKT-525), so the two completion sources cannot drift. The caller holds the order
// row lock.
//
// The UPDATE is scoped to the organizer through the order's source reservation IN SQL (R4-3),
// and it must change exactly one row: a scope miss is an error, so the caller's transaction
// rolls back and the completion does not commit.
func advanceOrderRefundProjection(ctx context.Context, tx *sql.Tx, org, order uuid.UUID, quantity int32, amount int64, sold int32) error {
	res, err := tx.ExecContext(ctx, `
		UPDATE orders o
		SET refunded_quantity = o.refunded_quantity + $2,
		    refunded_amount   = o.refunded_amount + $3,
		    refund_status     = CASE WHEN o.refunded_quantity + $2 >= $4 THEN 'full' ELSE 'partial' END,
		    updated_at        = now()
		FROM reservations r
		WHERE o.id=$1 AND r.id=o.reservation_id AND r.organizer_id=$5`, order, quantity, amount, sold, org)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return fmt.Errorf("advance order refund projection: order %s is not in organizer scope (%d rows)", order, n)
	}
	return nil
}

// MarkRefundTicketsVoided records that a refund's tickets have been voided. Guarded on
// the column still being NULL so a replay keeps the original instant — the timestamp is
// evidence of when the obligation was discharged, and a retry must not rewrite it.
func MarkRefundTicketsVoided(ctx context.Context, db *sql.DB, org, refundID uuid.UUID) error {
	_, err := db.ExecContext(ctx, `
		UPDATE order_refunds SET tickets_voided_at=now()
		WHERE organizer_id=$1 AND id=$2 AND tickets_voided_at IS NULL`, org, refundID)
	return err
}

// MarkRefundCapacityReturned records that a refund's capacity has gone back to the pool.
// Guarded on the column still being NULL for the same reason as MarkRefundTicketsVoided:
// the timestamp is evidence of when the obligation was discharged, and a retry must not
// rewrite it.
//
// Also guarded on `tickets_voided_at IS NOT NULL` since TKT-163. 0009 deliberately left
// that ordering to application code — "Commerce enforces that ordering — it will not
// attempt the return until tickets_voided_at is set" — which was a sufficient guarantee
// while DriveReversal was the ONE caller. TKT-163 adds a second (the reconciler runner),
// and one-caller-enforces-it stops being a guarantee once callers multiply. Freeing the
// seat while the ticket still admits is the one ordering that can OVERSELL (ADR-038 §1),
// so it is now the database's rule as well — here and in a CHECK constraint (0021),
// matching what `order_exchanges` has carried since 0011.
func MarkRefundCapacityReturned(ctx context.Context, db *sql.DB, org, refundID uuid.UUID) error {
	_, err := db.ExecContext(ctx, `
		UPDATE order_refunds SET capacity_returned_at=now()
		WHERE organizer_id=$1 AND id=$2 AND capacity_returned_at IS NULL
		  AND tickets_voided_at IS NOT NULL`, org, refundID)
	return err
}
