//go:build smoke

package api

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"testing"

	"github.com/google/uuid"

	"ticketing/services/commerce/internal/exchangeunwind"
	commercestore "ticketing/services/commerce/internal/store"
)

// The replacement order of an exchange cannot be exchanged or refunded again (TKT-734, ADR-039 §2). The refusal comes before
// each call that holds, prices, reads or pays something.

const (
	replacementNotExchangeable = "this order is the replacement of an earlier exchange; Commerce cannot exchange it"
	replacementNotRefundable   = "this order is the replacement of an earlier exchange; Commerce cannot refund it, follow the manual refund procedure"
)

// asAnOlderVersion runs a bind of a replacement order that only an older version permitted. The order has another key
// during the bind, so the production bind writes the row, and a replay then reads the real identity.
func asAnOlderVersion(t *testing.T, db *sql.DB, order uuid.UUID, bind func() error) {
	t.Helper()
	if _, err := db.Exec(`UPDATE orders SET idempotency_key='older-'||idempotency_key WHERE id=$1`, order); err != nil {
		t.Fatal(err)
	}
	if err := bind(); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE orders SET idempotency_key=substr(idempotency_key,7) WHERE id=$1`, order); err != nil {
		t.Fatal(err)
	}
}

// olderReplacementRefund binds the request of staffRefund for a replacement order, as an older version did.
func olderReplacementRefund(t *testing.T, db *sql.DB, ctx context.Context, org, order uuid.UUID, key string) {
	t.Helper()
	olderRefund(t, db, ctx, commercestore.RefundRequest{OrderID: order, OrganizerID: org, Quantity: 2,
		IdempotencyKey: key, Actor: "support", Reason: "target slot cancelled"})
}

func olderRefund(t *testing.T, db *sql.DB, ctx context.Context, in commercestore.RefundRequest) {
	t.Helper()
	asAnOlderVersion(t, db, in.OrderID, func() error {
		_, err := commercestore.BindOrderRefund(ctx, db, in)
		return err
	})
}

// termsOf is the request that exchangeWith sends.
func termsOf(f exchangeFixture, key string) commercestore.ExchangeRequest {
	return commercestore.ExchangeRequest{SourceOrderID: f.order, OrganizerID: f.organizer, TargetTicketTypeID: f.targetType,
		IdempotencyKey: key, Actor: "support@example.test", Reason: "wrong ticket type"}
}

func exchangesOf(t *testing.T, db *sql.DB, order uuid.UUID) int {
	t.Helper()
	return countCommerceRows(t, t.Context(), db, `SELECT count(*) FROM order_exchanges WHERE source_order_id=$1`, order)
}

func TestASecondExchangeStopsBeforeTheHold(t *testing.T) {
	for _, tc := range []struct {
		name  string
		bound bool
		// other changes the terms of the request after the row exists.
		other   bool
		message string
		rows    int
	}{
		{"new", false, false, replacementNotExchangeable, 0},
		// The exchange did not start: it has no price, no answer and no money. An operator unwinds it (ADR-067).
		{"bound without a basis", true, false, replacementNotExchangeable, 1},
		{"other terms", true, true, "exchange conflicts with an existing request", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, ctx := exchangeAPIDB(t)
			f := seedExchangeSource(t, db, ctx, "second-"+uuid.NewString(), 2, 1000)
			policy := &stubPolicy{}
			policy.catalogUnit.Store(1500)
			s := exchangeStackFor(t, db, f, policy)
			_, first := s.exchange(t, f, "first")
			replacement, err := uuid.Parse(first["replacement_order_id"].(string))
			if err != nil {
				t.Fatal(err)
			}
			b := f
			b.order, b.targetType = replacement, uuid.New()
			if tc.bound {
				asAnOlderVersion(t, db, b.order, func() error {
					_, err := commercestore.BindOrderExchange(ctx, db, termsOf(b, "second"))
					return err
				})
			}
			if tc.other {
				b.targetType = uuid.New()
			}
			policy.catalogUnit.Store(2000)
			before := s.dependencyCalls()
			status, out := s.exchange(t, b, "second")
			answers(t, "the second exchange", status, out, http.StatusConflict, tc.message, "")
			if n := s.dependencyCalls() - before; n != 0 {
				t.Errorf("the second exchange made %d call(s) to other services, want 0", n)
			}
			if n := exchangesOf(t, db, b.order); n != tc.rows {
				t.Errorf("%d exchange(s) of the replacement, want %d", n, tc.rows)
			}
		})
	}
}

// An exchange can stop after it wrote the replacement, and an operator can then unwind it. That removes the exchange and not
// the replacement, which looks like an ordinary completed order. Its identity must not depend on the exchange.
func TestAnUnwoundReplacementStaysOne(t *testing.T) {
	db, ctx := exchangeAPIDB(t)
	f := seedExchangeSource(t, db, ctx, "unwound-"+uuid.NewString(), 2, 1000)
	forgetUnwinds(t, db, f.organizer)
	policy := &stubPolicy{}
	policy.replayHolds.Store(true)
	policy.catalogUnit.Store(1000)
	s := exchangeStackFor(t, db, f, policy)
	const key = "stopped-before-the-settlement"
	gated, points := pausingDBAt(t, "", "SELECT settled_at, replacement_order_id, abandoned_at FROM order_exchanges")
	points[0].fail = errors.New("injected stop before the settlement")
	points[0].release()
	stopped := *s.server.exchanges
	stopped.DB = gated
	if _, err := stopped.Exchange(ctx, exchangeOf(f, key, "")); err == nil {
		t.Fatal("the exchange settled, want a stop after the replacement")
	}
	id := commercestore.ExchangeID(f.organizer, key)
	b := f
	b.targetType = uuid.New()
	if err := db.QueryRowContext(ctx, `SELECT id FROM orders WHERE reservation_id=$1`, commercestore.ReplacementReservationID(id)).Scan(&b.order); err != nil {
		t.Fatalf("read the replacement: %v", err)
	}
	t.Cleanup(func() { _, _ = db.Exec(`DELETE FROM order_refunds WHERE order_id=$1`, b.order) })
	if _, err := db.ExecContext(ctx, `UPDATE order_exchanges SET settling_at=now()-interval '1 hour',
		settling_attempted_at=now()-interval '1 hour' WHERE organizer_id=$1`, f.organizer); err != nil {
		t.Fatal(err)
	}
	// Inventory refuses to release a confirmed target, so the command fails after the unwind. The record proves the unwind.
	if _, err := s.operatorUnwind(ctx, db, f.organizer, id); !errors.Is(err, exchangeunwind.ErrReleaseRefused) {
		t.Errorf("unwind = %v, want ErrReleaseRefused for the confirmed target", err)
	}
	if recorded, _ := s.unwindRecord(t, ctx, f.organizer, id); !recorded || s.exchangeRowExists(t, ctx, f.organizer, key) {
		t.Fatal("the exchange is not unwound with its basis")
	}

	stub := newDependencyStub(t)
	refunds := replacementRefundServer(t, db, stub)
	status, out := staffRefund(t, refunds, f.organizer, b.order, "new-refund")
	answers(t, "a new refund", status, out, http.StatusConflict, replacementNotRefundable, "")
	if n := countCommerceRows(t, ctx, db, `SELECT count(*) FROM order_refunds WHERE order_id=$1`, b.order); n != 0 || len(stub.recorded()) != 0 {
		t.Errorf("%d refund row(s) and calls %v, want none", n, stub.recorded())
	}
	status, out = s.exchange(t, b, "new-exchange")
	answers(t, "a new exchange", status, out, http.StatusConflict, replacementNotExchangeable, "")
	if n := exchangesOf(t, db, b.order); n != 0 {
		t.Errorf("%d exchange(s) of the replacement, want 0", n)
	}

	if _, err := db.ExecContext(ctx, `DELETE FROM order_exchanges WHERE source_order_id=$1`, b.order); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM order_refunds WHERE order_id=$1`, b.order); err != nil {
		t.Fatal(err)
	}
	olderReplacementRefund(t, db, ctx, f.organizer, b.order, "older-refund")
	reads, sent := "/access/internal/orders/"+b.order.String()+"/admission", "/payments/internal/psp/partial-refund"
	asked, paid := stub.count(http.MethodGet, reads), stub.count(http.MethodPost, sent)
	status, out = staffRefund(t, refunds, f.organizer, b.order, "older-refund")
	answers(t, "the older refund", status, out, http.StatusBadGateway, "refund unresolved", "")
	if asked, paid = stub.count(http.MethodGet, reads)-asked, stub.count(http.MethodPost, sent)-paid; asked != 1 || paid != 0 {
		t.Errorf("the older refund asked Access %d time(s) and Payments %d time(s), want 1 and 0", asked, paid)
	}
}

func TestStaffRefundOfAReplacementIsRefused(t *testing.T) {
	db, ctx := exchangeAPIDB(t)
	f := seedSettledReplacement(t, db, ctx)
	stub := newDependencyStub(t)
	stub.set(f.quantity, http.StatusOK)
	status, out := staffRefund(t, replacementRefundServer(t, db, stub), f.organizer, f.replacementOrder, "staff")
	answers(t, "the refund", status, out, http.StatusConflict, replacementNotRefundable, "")
	if n := countCommerceRows(t, ctx, db, `SELECT count(*) FROM order_refunds WHERE organizer_id=$1`, f.organizer); n != 0 {
		t.Errorf("%d refund row(s), want 0", n)
	}
	if calls := stub.recorded(); len(calls) != 0 {
		t.Errorf("the refused refund made calls: %v", calls)
	}
}
