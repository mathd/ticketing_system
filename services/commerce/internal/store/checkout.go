package store

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
)

// The durable steps of a checkout. The handler decides the order of the steps and the answers. Each write names the
// statuses that it may replace, because recovery can move the order while a checkout is in flight (ADR-016).

// ErrCheckoutConflict reports a second request, with another key or other terms, for a reservation that has an order.
var ErrCheckoutConflict = errors.New("checkout request conflicts with existing order")

// ErrRecoveryInProgress reports that the recovery runner holds this order under a live lease. Unlike
// ErrCheckoutConflict this is transient: the lease lapses, and the buyer's retry then succeeds.
var ErrRecoveryInProgress = errors.New("order is being recovered; retry shortly")

// CheckoutRequest identifies one checkout of a reservation.
type CheckoutRequest struct {
	ReservationID, OrganizerID uuid.UUID
	Amount                     int64
	Key, Fingerprint           string
	Customer                   uuid.NullUUID
}

// CheckoutClaim is the order as of the claim. Parked is read under the same row lock, because an answer from durable
// evidence depends on whether a worker can still act on it. Inserted means that THIS call created the order: a new order
// cannot have a payment operation, and a resumed one can (TKT-285).
type CheckoutClaim struct {
	OrderID          uuid.UUID
	Status           string
	Parked, Inserted bool
}

// CheckoutState decides the answer after a lost guarded write. Both values come from one statement, so an answer never
// mixes two moments.
type CheckoutState struct {
	Status string
	Parked bool
}

func ReadCheckoutState(ctx context.Context, db *sql.DB, order uuid.UUID) (CheckoutState, error) {
	var o CheckoutState
	err := db.QueryRowContext(ctx, `SELECT status, recovery_parked_at IS NOT NULL FROM orders WHERE id=$1`, order).Scan(&o.Status, &o.Parked)
	return o, err
}

// GuestReference returns the buyer's reference of a completed order.
func GuestReference(ctx context.Context, db *sql.DB, order uuid.UUID) (uuid.UUID, error) {
	var ref uuid.UUID
	err := db.QueryRowContext(ctx, `SELECT guest_order_ref FROM orders WHERE id=$1 AND status='completed'`, order).Scan(&ref)
	return ref, err
}

// SaveBuyer stores the delivery details of the buyer.
func SaveBuyer(ctx context.Context, db *sql.DB, buyer uuid.UUID, name, email string) error {
	_, err := db.ExecContext(ctx, `INSERT INTO buyer_pii(buyer_id,name,email) VALUES($1,$2,$3) ON CONFLICT(buyer_id) DO UPDATE SET name=EXCLUDED.name,email=EXCLUDED.email`, buyer, name, email)
	return err
}

// MarkReservationFinalizing records that inventory finalizes the claim.
func MarkReservationFinalizing(ctx context.Context, db *sql.DB, reservation uuid.UUID) error {
	_, err := db.ExecContext(ctx, `UPDATE reservations SET status='finalizing' WHERE id=$1 AND status IN ('held','finalizing')`, reservation)
	return err
}

// MarkConfirmationPending leaves an order whose claim was not confirmed to recovery. It reports whether the order was
// still in a status that a checkout may replace.
func MarkConfirmationPending(ctx context.Context, db *sql.DB, order uuid.UUID) (bool, error) {
	res, err := db.ExecContext(ctx, `UPDATE orders SET status='confirmation_pending',updated_at=now() WHERE id=$1 AND status IN ('created','payment_unknown','confirmation_pending')`, order)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// ClaimCheckout creates the order of a reservation, or takes the existing one for a replay of the same request.
//
// The customer is the verified attribution, or an invalid NullUUID for a guest. It is written on the INSERT that
// creates the order row.
//
// Written HERE and nowhere else, deliberately. The attribution has to survive the
// request that established it: an order can be completed minutes later by the
// recovery runner (ADR-016), long after the assertion expired and the storefront
// session is gone. Carrying it forward from the handler would mean recovery has no
// idea who bought, and there is no second source to ask.
//
// A replay finds the existing row and does NOT update it. That is what makes
// attribution immutable under idempotency: a second request bearing a different
// (or absent) assertion cannot repoint a completed purchase at someone else, and
// cannot promote a guest order into an attributed one. The first claim decides.
func ClaimCheckout(ctx context.Context, db *sql.DB, in CheckoutRequest) (CheckoutClaim, error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return CheckoutClaim{}, err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err = tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtext($1))`, in.ReservationID.String()); err != nil {
		return CheckoutClaim{}, err
	}
	inserted := false
	var id uuid.UUID
	var storedKey, storedFingerprint, status string
	var recoveryClaim uuid.NullUUID
	var recoveryLease, recoveryParked sql.NullTime
	// FOR UPDATE, and the recovery columns are read here rather than ignored: the
	// recovery runner decides from a payments lookup that is only durable evidence while
	// no one else can charge this order. Reading the row without locking it would let
	// this replay bind a charge in the window between recovery's lookup and its release.
	err = tx.QueryRowContext(ctx, `SELECT id,idempotency_key,request_fingerprint,status,recovery_claim_id,recovery_lease_until,recovery_parked_at FROM orders WHERE reservation_id=$1 FOR UPDATE`, in.ReservationID).
		Scan(&id, &storedKey, &storedFingerprint, &status, &recoveryClaim, &recoveryLease, &recoveryParked)
	if errors.Is(err, sql.ErrNoRows) {
		id = uuid.NewSHA1(uuid.NameSpaceOID, []byte("order:"+in.OrganizerID.String()+":"+in.Key))
		// Channel and reseller attribution are COPIED FROM THE RESERVATION rather
		// than from the request (TKT-240). The reservation is where the credential's
		// scope was applied, so this survives a replay and a recovery identically --
		// and there is no request field a caller could set to attribute a sale to a
		// reseller that did not make it. Settlement (ADR-048) splits by these.
		_, err = tx.ExecContext(ctx, `INSERT INTO orders(id,reservation_id,status,idempotency_key,request_fingerprint,customer_id,channel_code,reseller_id) SELECT $1,$2,'created',$3,$4,$5,r.channel_code,r.reseller_id FROM reservations r WHERE r.id=$2`, id, in.ReservationID, in.Key, in.Fingerprint, in.Customer)
		status = "created"
		inserted = err == nil
	} else if err == nil {
		if storedKey != in.Key || storedFingerprint != in.Fingerprint {
			return CheckoutClaim{}, ErrCheckoutConflict
		}
		// A recovery pass holds this order under an unexpired lease. It may already have
		// asked payments whether a charge exists and been told no; binding one now would
		// turn that true answer into a false one, and the seat would be released out from
		// under a captured payment. Recovery's decision is bounded by its lease, so the
		// buyer can retry once it lapses.
		if recoveryClaim.Valid && recoveryLease.Valid && recoveryLease.Time.After(time.Now()) {
			return CheckoutClaim{}, ErrRecoveryInProgress
		}
		// The live case returned above, so a claim left here has an expired or NULL lease. Clear
		// it under the row lock this transaction holds, before commit, so after this the stale
		// worker's claim-fenced writes match no row and cannot park, release or abandon the order
		// through the store; external calls, such as the inventory release, are not covered whether
		// they come before or after the steal (ADR-016, TKT-319). Attempts, schedule, last error and
		// the park marker are left alone.
		if recoveryClaim.Valid {
			if _, err = tx.ExecContext(ctx, `UPDATE orders SET recovery_claim_id=NULL, recovery_lease_until=NULL WHERE id=$1`, id); err != nil {
				return CheckoutClaim{}, err
			}
		}
		// Reopening an existing order is fresh activity on it. Without this the row keeps
		// the timestamp of the checkout that died, stays past recovery's grace period,
		// and recovery can claim it while this request is live — the grace period only
		// protects orders whose updated_at actually moves.
		//
		// Scoped to the statuses that actually RESUME orchestration (TKT-116). A retry
		// landing on release_pending or reconciliation_required returns from a replay
		// branch below without touching anything downstream, so there is no in-flight work
		// to protect — while refreshing updated_at would push the order back inside
		// recovery's 2-minute grace window on every retry, leaving the release that IS
		// outstanding permanently unclaimable and the buyer looping on the same answer.
		//
		// NOT for a zero-total order (TKT-285, D21). Checkout answers a resumed zero order 202
		// without doing any work, so there is no in-flight request to protect, and refreshing the
		// timestamp would let a buyer who replays every 30 seconds keep recovery from ever
		// claiming it: the same reasoning as release_pending above.
		if _, err = tx.ExecContext(ctx, `UPDATE orders SET updated_at=now() WHERE id=$1 AND status IN ('created','payment_unknown','confirmation_pending') AND $2::bigint <> 0`, id, in.Amount); err != nil {
			return CheckoutClaim{}, err
		}
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" {
		return CheckoutClaim{}, ErrCheckoutConflict
	}
	if err != nil {
		return CheckoutClaim{}, err
	}
	return CheckoutClaim{OrderID: id, Status: status, Parked: recoveryParked.Valid, Inserted: inserted}, tx.Commit()
}

// MarkPaymentUnknown reports whether the guarded order write landed. A zero-row update means
// the order moved on underneath a slow checkout — since TKT-115 the recovery runner
// actively transitions rows to reconciliation_required/refunded, so a swallowed miss
// would answer an optimistic 202 for money that is being reconciled (ai-review A1).
func MarkPaymentUnknown(ctx context.Context, db *sql.DB, reservationID, orderID uuid.UUID) bool {
	_, _ = db.ExecContext(ctx, `UPDATE reservations SET status='unknown' WHERE id=$1 AND status IN ('held','finalizing','unknown')`, reservationID)
	res, err := db.ExecContext(ctx, `UPDATE orders SET status='payment_unknown',updated_at=now() WHERE id=$1 AND status IN ('created','payment_unknown','confirmation_pending')`, orderID)
	if err != nil {
		return false
	}
	n, _ := res.RowsAffected()
	return n == 1
}

// FailCheckout writes the terminal status of a charge that payments refused, and fails the reservation.
func FailCheckout(ctx context.Context, db *sql.DB, reservationID, orderID uuid.UUID, status string) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err = tx.ExecContext(ctx, `UPDATE reservations SET status='failed' WHERE id=$1 AND status IN ('held','finalizing','unknown')`, reservationID); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE orders SET status=$2,updated_at=now() WHERE id=$1 AND status IN ('created','payment_unknown','confirmation_pending')`, orderID, status); err != nil {
		return err
	}
	return tx.Commit()
}

// RecordInvalidInstrument makes the refused token the durable outcome of the order, before its hold
// is released (ADR-016). It reports whether exactly one row changed. A parked row is not changed:
// unpark-order refuses a terminal order, so a finished order must not keep the marker. A
// confirmation_pending order follows a capture, so a refusal is no proof for it.
func RecordInvalidInstrument(ctx context.Context, db *sql.DB, order uuid.UUID) (bool, error) {
	res, err := db.ExecContext(ctx, `UPDATE orders SET status='release_pending',terminal_outcome='invalid_instrument',updated_at=now()
		WHERE id=$1 AND status IN ('created','payment_unknown') AND recovery_parked_at IS NULL`, order)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// FinishInvalidInstrument writes the terminal status of a refused token and fails the reservation.
// It reports whether both changed, and changes nothing otherwise: recovery then finishes the order.
// It updates the order first, as recovery does, so the two cannot deadlock. It clears a claim that
// recovery took in the meantime, so the writes of that pass match no row.
func FinishInvalidInstrument(ctx context.Context, db *sql.DB, reservationID, order uuid.UUID) (bool, error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.ExecContext(ctx, `UPDATE orders SET status='invalid_instrument',recovery_claim_id=NULL,recovery_lease_until=NULL,updated_at=now()
		WHERE id=$1 AND status='release_pending' AND recovery_parked_at IS NULL`, order)
	if err != nil {
		return false, err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return false, nil
	}
	res, err = tx.ExecContext(ctx, `UPDATE reservations SET status='failed' WHERE id=$1 AND status IN ('finalizing','unknown')`, reservationID)
	if err != nil {
		return false, err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return false, nil
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}
