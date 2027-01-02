//go:build smoke

package store

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"github.com/google/uuid"
)

// The replacement order of an exchange cannot be exchanged or refunded again (TKT-734, ADR-039 §2). Rows that an older
// version wrote keep their replay.

// settledReplacementOf runs the store steps of a settled exchange and returns its replacement order.
func settledReplacementOf(t *testing.T, db *sql.DB, ctx context.Context, unit int64) Completion {
	t.Helper()
	a, _ := seedCompleted(t, db, ctx, "src-"+uuid.NewString(), 2, 1000)
	ex, err := BindOrderExchange(ctx, db, exchangeRequest(a, "first-exchange", uuid.New()))
	if err != nil {
		t.Fatal(err)
	}
	ex = settleInStore(t, db, ctx, ex, unit)
	b := Completion{OrderID: ex.ReplacementOrderID, ReservationID: ex.ReplacementReservationID, OrganizerID: a.OrganizerID,
		BuyerID: a.BuyerID, SlotID: ex.TargetSlotID, TicketTypeID: ex.TargetTicketTypeID, Quantity: 2}
	return b
}

// basisInStore records a basis for two tickets at unit, as the exchange service does.
func basisInStore(t *testing.T, db *sql.DB, ctx context.Context, ex Exchange, unit int64) Exchange {
	t.Helper()
	b, _, err := RecordExchangeBasis(ctx, db, ex.OrganizerID, ex.ID, ExchangeBasis{
		TargetHoldID: uuid.New(), ReplacementReservationID: ReplacementReservationID(ex.ID), TargetSlotID: uuid.New(),
		TargetTotal: 2 * unit, DeltaAmount: ExchangeDelta(ex.SourceTotal, 2*unit), TargetUnitAmount: unit,
		PriceSnapshot: []byte(`{"resolver_version":1,"winner":null,"candidates":[],"fallback_reason":"no_eligible_rule"}`)})
	if err != nil {
		t.Fatal(err)
	}
	ex.TargetHoldID, ex.ReplacementReservationID, ex.TargetSlotID = b.TargetHoldID, b.ReplacementReservationID, b.TargetSlotID
	ex.TargetTotal, ex.DeltaAmount, ex.TargetUnitAmount, ex.TargetPriceSnapshot = b.TargetTotal, b.DeltaAmount, b.TargetUnitAmount, b.PriceSnapshot
	return ex
}

// settleInStore settles ex with its own replacement order.
func settleInStore(t *testing.T, db *sql.DB, ctx context.Context, ex Exchange, unit int64) Exchange {
	t.Helper()
	ex = basisInStore(t, db, ctx, ex, unit)
	order, err := CreateExchangeReplacement(ctx, db, ex, ex.TargetTotal)
	if err != nil {
		t.Fatal(err)
	}
	ex.ReplacementOrderID = order
	t.Cleanup(func() {
		_, _ = db.Exec(`DELETE FROM order_exchanges WHERE organizer_id=$1`, ex.OrganizerID)
		_, _ = db.Exec(`DELETE FROM order_refunds WHERE order_id=$1`, order)
		_, _ = db.Exec(`DELETE FROM completion_outbox WHERE order_id=$1`, order)
		_, _ = db.Exec(`DELETE FROM orders WHERE id=$1`, order)
		_, _ = db.Exec(`DELETE FROM reservations WHERE id=$1`, ex.ReplacementReservationID)
	})
	if err := CompleteExchangeSettlement(ctx, db, ex.OrganizerID, ex.ID, order); err != nil {
		t.Fatal(err)
	}
	return ex
}

// asAnOlderVersion runs a bind of a replacement order that only an older version permitted. The order has another key
// during the bind, so the production bind writes the row, and the replay then reads the real identity.
func asAnOlderVersion(t *testing.T, db *sql.DB, ctx context.Context, order uuid.UUID, bind func()) {
	t.Helper()
	mustExec(t, db, ctx, `UPDATE orders SET idempotency_key='older-'||idempotency_key WHERE id=$1`, order)
	bind()
	mustExec(t, db, ctx, `UPDATE orders SET idempotency_key=substr(idempotency_key,7) WHERE id=$1`, order)
}

func TestAReplacementIsNotExchangedAgain(t *testing.T) {
	refused := func(t *testing.T, err error) {
		t.Helper()
		if !errors.Is(err, ErrReplacementNotExchangeable) || errors.Is(err, ErrOrderNotExchangeable) {
			t.Errorf("err = %v, want only ErrReplacementNotExchangeable", err)
		}
	}
	t.Run("load", func(t *testing.T) {
		db, ctx := outboxDB(t)
		b := settledReplacementOf(t, db, ctx, 1500)
		_, err := LoadExchangeSource(ctx, db, b.OrganizerID, b.OrderID)
		refused(t, err)
	})
	t.Run("bind", func(t *testing.T) {
		db, ctx := outboxDB(t)
		b := settledReplacementOf(t, db, ctx, 1500)
		_, err := BindOrderExchange(ctx, db, exchangeRequest(b, "second", uuid.New()))
		refused(t, err)
		if n := exchangeRowCount(t, db, ctx, b.OrderID); n != 0 {
			t.Errorf("%d exchange(s) of the replacement, want 0", n)
		}
	})
	for _, settled := range []bool{false, true} {
		name := "replay with a basis"
		if settled {
			name = "replay of a settled one"
		}
		t.Run(name, func(t *testing.T) {
			db, ctx := outboxDB(t)
			b := settledReplacementOf(t, db, ctx, 1500)
			in := exchangeRequest(b, "older-second", uuid.New())
			var old Exchange
			asAnOlderVersion(t, db, ctx, b.OrderID, func() {
				var err error
				if old, err = BindOrderExchange(ctx, db, in); err != nil {
					t.Fatal(err)
				}
			})
			if settled {
				settleInStore(t, db, ctx, old, 2000)
			} else {
				basisInStore(t, db, ctx, old, 2000)
			}
			got, err := BindOrderExchange(ctx, db, in)
			if err != nil || got.ID != old.ID || !got.BasisRecorded || got.Settled != settled || got.DeltaAmount != 1000 {
				t.Errorf("replay = %+v err=%v, want exchange %s with its basis, settled %t", got, err, old.ID, settled)
			}
		})
	}
}

func TestAReplacementIsNotRefunded(t *testing.T) {
	refunds := func(t *testing.T, db *sql.DB, ctx context.Context, order uuid.UUID) int {
		t.Helper()
		return countAbandonRows(t, db, ctx, `SELECT count(*) FROM order_refunds WHERE order_id=$1`, order)
	}
	refused := func(t *testing.T, db *sql.DB, ctx context.Context, in RefundRequest) {
		t.Helper()
		before := refunds(t, db, ctx, in.OrderID)
		_, err := BindOrderRefund(ctx, db, in)
		if !errors.Is(err, ErrReplacementNotRefundable) || errors.Is(err, ErrOrderNotRefundable) {
			t.Errorf("refund %s = %v, want only ErrReplacementNotRefundable", in.IdempotencyKey, err)
		}
		if n := refunds(t, db, ctx, in.OrderID); n != before {
			t.Errorf("%d refund row(s), want %d", n, before)
		}
	}
	t.Run("fresh", func(t *testing.T) {
		db, ctx := outboxDB(t)
		b := settledReplacementOf(t, db, ctx, 1500)
		refused(t, db, ctx, request(b, "staff", 1))
		refused(t, db, ctx, request(b, CancellationRefundKey(b.SlotID, b.OrderID), 2))
		// The answer about the replacement comes before the one about the quantity.
		refused(t, db, ctx, request(b, "staff-too-many", 3))
	})
	t.Run("existing row replays", func(t *testing.T) {
		db, ctx := outboxDB(t)
		b := settledReplacementOf(t, db, ctx, 1500)
		in := request(b, "older-staff", 2)
		var old Refund
		asAnOlderVersion(t, db, ctx, b.OrderID, func() { old = bindPending(t, ctx, db, b, in.IdempotencyKey, 2) })
		got, err := BindOrderRefund(ctx, db, in)
		if err != nil || got.ID != old.ID || !got.ExchangeReplacement || got.ReplacementSwitched {
			t.Errorf("replay = %+v err=%v, want refund %s of a replacement without a recorded switch", got, err, old.ID)
		}
	})
	t.Run("the order is not completed", func(t *testing.T) {
		db, ctx := outboxDB(t)
		b := settledReplacementOf(t, db, ctx, 1500)
		mustExec(t, db, ctx, `UPDATE orders SET status='refunded' WHERE id=$1`, b.OrderID)
		if _, err := BindOrderRefund(ctx, db, request(b, "staff", 1)); !errors.Is(err, ErrOrderNotRefundable) {
			t.Errorf("err = %v, want ErrOrderNotRefundable", err)
		}
	})
	t.Run("zero price", func(t *testing.T) {
		db, ctx := outboxDB(t)
		b := settledReplacementOf(t, db, ctx, 0)
		if _, err := BindOrderRefund(ctx, db, request(b, "staff", 1)); !errors.Is(err, ErrRefundNoMoney) {
			t.Errorf("err = %v, want ErrRefundNoMoney: a comped replacement keeps its void", err)
		}
	})
	t.Run("abandoned refund", func(t *testing.T) {
		db, ctx := outboxDB(t)
		b := settledReplacementOf(t, db, ctx, 1500)
		var old Refund
		asAnOlderVersion(t, db, ctx, b.OrderID, func() { old = bindPending(t, ctx, db, b, "older-staff", 2) })
		leaveReversalQueue(t, db, b.OrganizerID, old.ID)
		reserve(t, ctx, db, abandonedRequest(b, old.ID))
		if _, _, err := recordAbandoned(t, ctx, db, abandonedRequest(b, old.ID)); err != nil {
			t.Fatal(err)
		}
		if _, err := BindOrderRefund(ctx, db, request(b, CancellationRefundKey(b.SlotID, b.OrderID), 2)); !errors.Is(err, ErrOrderHasAbandonedRefund) {
			t.Errorf("fresh cancellation key = %v, want ErrOrderHasAbandonedRefund", err)
		}
		refused(t, db, ctx, request(b, "staff-again", 2))
	})
}
