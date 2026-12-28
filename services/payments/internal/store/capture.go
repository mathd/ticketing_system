package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
)

// ErrNoSettlementPlan reports a proven capture that this service cannot attribute: an older build bound
// the operation without its plan. Nothing was written (ADR-048 §3f).
var ErrNoSettlementPlan = errors.New("payments: the operation has no stored settlement plan")

// paymentFactID derives the id of a fact of a payment operation. The id is the same for each path and each
// retry, so the journal recognizes a second append as a replay.
func paymentFactID(org uuid.UUID, key, factType string) uuid.UUID {
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte("payment:"+org.String()+":"+key+":"+factType))
}

// CompleteCapture records a capture that the provider proved. In one transaction it appends
// payment.authorized and payment.captured, writes the ledger lines and resolves the operation. It is the
// only writer of a capture: the charge path and status resolution both call it (ADR-048 §3f). The caller
// must first check that the provider confirmed the requested money.
//
// The identity, the money, the time and the plan come from the locked row and not from the caller. So each
// path builds the same facts, and a second call is a replay. It returns the entry of the captured fact.
//
// It writes nothing and returns ErrOperationNotCompleted when the operation is missing, has another
// result, or holds provider evidence that a capture must not replace, and ErrNoSettlementPlan when the row
// cannot attribute the money.
func (j *Journal) CompleteCapture(ctx context.Context, org uuid.UUID, key string, prov ProviderResult) (Entry, bool, error) {
	fail := func(err error) (Entry, bool, error) { return Entry{}, false, err }
	tx, err := j.db.BeginTx(ctx, nil)
	if err != nil {
		return fail(err)
	}
	defer func() { _ = tx.Rollback() }()

	// The operation row before the journal head, the order of every other writer of both.
	var status, state, currency sql.NullString
	var factID, orderID, buyerID uuid.NullUUID
	var amount sql.NullInt64
	var occurredAt time.Time
	var storedPlan []byte
	err = tx.QueryRowContext(ctx, `SELECT status,fact_id,provider_state,order_id,buyer_id,request_amount,request_currency,occurred_at,settlement_plan
		FROM payment_operations WHERE organizer_id=$1 AND idempotency_key=$2 FOR UPDATE`, org, key).
		Scan(&status, &factID, &state, &orderID, &buyerID, &amount, &currency, &occurredAt, &storedPlan)
	if errors.Is(err, sql.ErrNoRows) {
		return fail(ErrOperationNotCompleted)
	}
	if err != nil {
		return fail(err)
	}
	capturedID := paymentFactID(org, key, "payment.captured")
	if status.Valid && factID.UUID != capturedID {
		return fail(fmt.Errorf("%w: already completed under fact %s", ErrOperationNotCompleted, factID.UUID))
	}
	// The rule of RecordProviderState: only no state, a hold or the same capture may become a capture.
	if state.Valid && state.String != "authorized" && state.String != "captured" {
		return fail(fmt.Errorf("%w: the stored provider state is %s", ErrOperationNotCompleted, state.String))
	}
	if !orderID.Valid || !buyerID.Valid || !amount.Valid || !currency.Valid {
		return fail(ErrNoSettlementPlan)
	}
	var plan []SettlementEntry
	if storedPlan != nil {
		if err := json.Unmarshal(storedPlan, &plan); err != nil {
			return fail(fmt.Errorf("read settlement plan: %w", err))
		}
	} else if journaled, err := captureJournaled(ctx, tx, capturedID); err != nil {
		return fail(err)
	} else if !journaled {
		return fail(ErrNoSettlementPlan)
	}
	// Without a plan, the captured fact and its ledger exist already: an older build stopped between the
	// journal and the operation. The appends below are then replays, which need no plan.

	fact := func(factType string) (Fact, error) {
		return prepareFact(Fact{ID: paymentFactID(org, key, factType), OrganizerID: org, Type: factType, OccurredAt: occurredAt,
			BuyerID: buyerID.UUID, Amount: amount.Int64, Currency: currency.String, Payload: map[string]string{"order_id": orderID.UUID.String()}})
	}
	authorized, err := fact("payment.authorized")
	if err != nil {
		return fail(err)
	}
	if _, _, err := j.appendTx(ctx, tx, authorized, nil); err != nil {
		return fail(err)
	}
	captured, err := fact("payment.captured")
	if err != nil {
		return fail(err)
	}
	entry, replay, err := j.appendTx(ctx, tx, captured, plan)
	if err != nil {
		return fail(err)
	}
	if !status.Valid {
		// COALESCE: an answer that names no reference or no confirmation must not erase a stored one.
		if _, err := tx.ExecContext(ctx, `UPDATE payment_operations SET status='captured',fact_id=$3,
			provider_payment_ref=COALESCE(NULLIF($4,''),provider_payment_ref),provider_charge_ref=COALESCE(NULLIF($5,''),provider_charge_ref),
			provider_state='captured',authorized_amount=request_amount,captured_amount=request_amount,
			confirmed_captured_amount=COALESCE($6,confirmed_captured_amount),confirmed_currency=COALESCE(NULLIF($7,''),confirmed_currency),
			provider_state_at=now() WHERE organizer_id=$1 AND idempotency_key=$2`,
			org, key, capturedID, prov.PaymentRef, prov.ChargeRef, prov.confirmedAmountArg(), prov.ConfirmedCurrency); err != nil {
			return fail(err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fail(err)
	}
	return entry, replay, nil
}

// captureJournaled reports whether the journal has this fact. The database has no UUIDv5 function, so the
// caller derives the id.
func captureJournaled(ctx context.Context, q rowQuerier, factID uuid.UUID) (bool, error) {
	var found bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM journal_entries WHERE fact_id=$1)`, factID).Scan(&found)
	return found, err
}

// UnjournaledCapture is an operation whose capture the provider proved and the journal does not have.
type UnjournaledCapture struct {
	OrganizerID    uuid.UUID
	IdempotencyKey string
	// OrderID is the nil UUID for an operation from before migration 0002.
	OrderID    uuid.UUID
	Amount     int64
	Currency   string
	OccurredAt time.Time
	// Repairable means that the row has its plan and the provider's confirmation of the requested money, so
	// CompleteCapture can write the record from the row alone.
	Repairable bool
}

// ListUnjournaledCaptures reports, oldest first, each operation with captured money and no captured fact.
// Two kinds of operation can stay in this state (ADR-048 §3f): one without a stored plan, and one that an
// older build resolved after a rollback. A capture that no status call and no charge retry resolved is not
// known here, so it is not in the list. The report reads no signature, so it needs no journal keys.
func ListUnjournaledCaptures(ctx context.Context, db *sql.DB) ([]UnjournaledCapture, error) {
	rows, err := db.QueryContext(ctx, `SELECT organizer_id,idempotency_key,order_id,captured_amount,COALESCE(request_currency,''),occurred_at,
		COALESCE(settlement_plan IS NOT NULL AND provider_state='captured' AND confirmed_captured_amount=request_amount AND confirmed_currency=request_currency,false)
		FROM payment_operations WHERE status IS NULL AND captured_amount>0 ORDER BY occurred_at,organizer_id,idempotency_key`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var candidates []UnjournaledCapture
	for rows.Next() {
		var c UnjournaledCapture
		var order uuid.NullUUID
		if err := rows.Scan(&c.OrganizerID, &c.IdempotencyKey, &order, &c.Amount, &c.Currency, &c.OccurredAt, &c.Repairable); err != nil {
			return nil, err
		}
		c.OrderID = order.UUID
		candidates = append(candidates, c)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var out []UnjournaledCapture
	for _, c := range candidates {
		journaled, err := captureJournaled(ctx, db, paymentFactID(c.OrganizerID, c.IdempotencyKey, "payment.captured"))
		if err != nil {
			return nil, err
		}
		if !journaled {
			out = append(out, c)
		}
	}
	return out, nil
}
