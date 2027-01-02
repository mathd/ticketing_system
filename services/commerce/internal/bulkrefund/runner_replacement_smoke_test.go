//go:build smoke

package bulkrefund

import (
	"context"
	"database/sql"
	"encoding/json"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"ticketing/services/commerce/internal/peercred"
	"ticketing/services/commerce/internal/refunds"
	"ticketing/services/commerce/internal/store"
)

// TKT-498 (plan v2 Build order 4, D10, D18, D22). A cancellation of the exchange's TARGET slot
// enumerates the exchange's replacement order and refunds it through the shared refund unit.
// The real refunds.New runs against a real Commerce database; its HTTP is the recording
// transport below.

// replacementTransport answers Access's admission read with `issued` tickets and answers
// success to any partial refund. That answer is a dispatch control, not the TKT-586 alias:
// payments' exact-key lookup is not exercised. Every call is recorded with its body.
type replacementTransport struct {
	mu     sync.Mutex
	issued int32
	calls  []string
}

func (c *replacementTransport) call(_ context.Context, method, u, _ string, in any, _ peercred.Kind) (int, []byte, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	body, _ := json.Marshal(in)
	c.calls = append(c.calls, method+" "+u+" "+string(body))
	switch {
	case strings.HasPrefix(u, "http://access.test/internal/orders/") && strings.Contains(u, "/admission?"):
		return 200, []byte(`{"admitted":false,"issued_count":` + strconv.Itoa(int(c.issued)) + `}`), nil
	case strings.HasSuffix(u, "/internal/psp/partial-refund"):
		return 200, []byte(`{"status":"refunded","fact_id":"` + uuid.NewString() + `","amount":3000,"currency":"EUR","replay":false}`), nil
	}
	return 200, []byte(`{}`), nil
}

// admission is the same transport as an accessadmission.Caller, which has its own signature.
func (c *replacementTransport) admission(ctx context.Context, method, u, key string, in any, _ bool) (int, []byte, error) {
	return c.call(ctx, method, u, key, in, peercred.Internal)
}

func (c *replacementTransport) matching(prefix string) []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []string
	for _, call := range c.calls {
		if strings.HasPrefix(call, prefix) {
			out = append(out, call)
		}
	}
	return out
}

type settledReplacement struct {
	org, exchange, targetSlot      uuid.UUID
	replacementOrder, replacement  uuid.UUID
	sourceOrder, sourceReservation uuid.UUID
}

// seedSettledReplacement writes a settled, unswitched exchange whose replacement order sits on
// the target slot, as settlement leaves it.
func seedSettledReplacement(t *testing.T, ctx context.Context, db *sql.DB) settledReplacement {
	t.Helper()
	f := settledReplacement{org: uuid.New(), exchange: uuid.New(), targetSlot: uuid.New(),
		replacementOrder: uuid.New(), sourceOrder: uuid.New(), sourceReservation: uuid.New()}
	f.replacement = store.ReplacementReservationID(f.exchange)
	buyer, targetHold, targetType := uuid.New(), uuid.New(), uuid.New()
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO reservations(id,organizer_id,hold_id,slot_id,ticket_type_id,buyer_id,quantity,unit_amount,total_amount,face_value_amount,currency,status)
		VALUES($1,$2,$3,$4,$5,$6,2,1000,2000,2000,'EUR','completed')`, f.sourceReservation, f.org, uuid.New(), uuid.New(), uuid.New(), buyer)
	exec(`INSERT INTO orders(id,reservation_id,status,idempotency_key,request_fingerprint,guest_order_ref)
		VALUES($1,$2,'completed',$3,'fp',$4)`, f.sourceOrder, f.sourceReservation, "src-"+f.sourceOrder.String(), uuid.New())
	exec(`INSERT INTO reservations(id,organizer_id,hold_id,slot_id,ticket_type_id,buyer_id,quantity,unit_amount,total_amount,face_value_amount,currency,status)
		VALUES($1,$2,$3,$4,$5,$6,2,1500,3000,3000,'EUR','completed')`, f.replacement, f.org, targetHold, f.targetSlot, targetType, buyer)
	exec(`INSERT INTO orders(id,reservation_id,status,idempotency_key,request_fingerprint)
		VALUES($1,$2,'completed',$3,'exchange')`, f.replacementOrder, f.replacement, "exchange:"+f.exchange.String())
	exec(`INSERT INTO order_exchanges(organizer_id,id,source_order_id,replacement_order_id,target_ticket_type_id,
		                            idempotency_key,request_fingerprint,quantity,source_total,source_gross_total,
		                            target_total,delta_amount,target_unit_amount,target_hold_id,
		                            replacement_reservation_id,target_slot_id,basis_at,
		                            currency,actor,reason,created_at,settled_at)
		VALUES($1,$2,$3,$4,$5,$6,'fp',2,2000,2000,3000,1000,1500,$7,$8,$9,now() - interval '2 minutes',
		       'EUR','ops','buyer asked',now() - interval '2 minutes',now() - interval '1 minute')`,
		f.org, f.exchange, f.sourceOrder, f.replacementOrder, targetType, "xkey-"+f.exchange.String(),
		targetHold, f.replacement, f.targetSlot)
	t.Cleanup(func() {
		_, _ = db.Exec(`DELETE FROM order_exchanges WHERE organizer_id=$1`, f.org)
		_, _ = db.Exec(`DELETE FROM cancellation_refund_orders WHERE organizer_id=$1`, f.org)
		_, _ = db.Exec(`DELETE FROM cancellation_refund_runs WHERE organizer_id=$1`, f.org)
		_, _ = db.Exec(`DELETE FROM order_facts WHERE organizer_id=$1`, f.org)
		_, _ = db.Exec(`DELETE FROM order_refunds WHERE organizer_id=$1`, f.org)
		_, _ = db.Exec(`DELETE FROM orders WHERE reservation_id IN (SELECT id FROM reservations WHERE organizer_id=$1)`, f.org)
		_, _ = db.Exec(`DELETE FROM reservations WHERE organizer_id=$1`, f.org)
	})
	return f
}

func cancelTargetSlot(t *testing.T, ctx context.Context, db *sql.DB, f settledReplacement) {
	t.Helper()
	if _, err := store.BindCancellationRun(ctx, db, store.CancellationRunRequest{
		OrganizerID: f.org, SlotID: f.targetSlot, IdempotencyKey: "cancel-" + f.targetSlot.String(),
		Actor: "ops", Reason: "target slot cancelled",
	}); err != nil {
		t.Fatal(err)
	}
}

// olderCancellationRefund binds the cancellation refund of the replacement, as only an older version did. The order has
// another key during the bind, so the production bind writes the row, and a replay then reads the real identity.
func olderCancellationRefund(t *testing.T, ctx context.Context, db *sql.DB, f settledReplacement) {
	t.Helper()
	rekey := func(q string) {
		t.Helper()
		if _, err := db.ExecContext(ctx, q, f.replacementOrder); err != nil {
			t.Fatal(err)
		}
	}
	rekey(`UPDATE orders SET idempotency_key='older-'||idempotency_key WHERE id=$1`)
	if _, err := store.BindOrderRefund(ctx, db, store.RefundRequest{OrderID: f.replacementOrder, OrganizerID: f.org, Quantity: 2,
		IdempotencyKey: store.CancellationRefundKey(f.targetSlot, f.replacementOrder),
		Actor:          store.CancellationRefundActor, Reason: store.CancellationRefundReason}); err != nil {
		t.Fatal(err)
	}
	rekey(`UPDATE orders SET idempotency_key=substr(idempotency_key,7) WHERE id=$1`)
}

func replacementVerdict(t *testing.T, ctx context.Context, db *sql.DB, f settledReplacement) (outcome, code string, attempts int) {
	t.Helper()
	var o, c sql.NullString
	if err := db.QueryRowContext(ctx, `
		SELECT outcome, failure_code, attempts FROM cancellation_refund_orders WHERE organizer_id=$1 AND order_id=$2`,
		f.org, f.replacementOrder).Scan(&o, &c, &attempts); err != nil {
		t.Fatalf("read the replacement's cancellation row: %v", err)
	}
	return o.String, c.String, attempts
}

// With no issued replacement ticket, the bulk refund of the replacement asks Access once and
// sends nothing to payments; the row stays unresolved with one attempt charged, which is how the
// runner records the retryable `unavailable` (runner.record). Its refund stays pending. A switched replacement,
// whose tickets Access reports, passes and reaches payments under the replacement's own key.
func TestBulkRefundOfAnUnissuedReplacementNeverReachesPayments(t *testing.T) {
	db, ctx := runnerDB(t)
	f := seedSettledReplacement(t, ctx, db)
	cancelTargetSlot(t, ctx, db, f)
	olderCancellationRefund(t, ctx, db, f)
	transport := &replacementTransport{issued: 0}
	refunder := refunds.New(db, transport.call, transport.admission, "http://payments.test", "http://access.test", "http://inventory.test")
	New(DBStore{DB: db}, refunder, time.Minute, 10, time.Minute).RunOnce(ctx)

	if calls := transport.matching("POST http://payments.test"); len(calls) != 0 {
		t.Fatalf("the bulk refund reached payments with no issued replacement ticket: %v", calls)
	}
	admission := "GET http://access.test/internal/orders/" + f.replacementOrder.String() + "/admission?organizer_id=" + f.org.String()
	if calls := transport.matching(admission); len(calls) != 1 {
		t.Fatalf("the replacement's scoped admission was read %d time(s), want 1; calls: %v", len(calls), transport.matching(""))
	}
	if outcome, code, attempts := replacementVerdict(t, ctx, db, f); outcome != "" || code != "" || attempts != 1 {
		t.Fatalf("verdict = %q/%q after %d attempt(s), want an unresolved row with one attempt charged", outcome, code, attempts)
	}
	var status string
	if err := db.QueryRowContext(ctx, `SELECT status FROM order_refunds WHERE organizer_id=$1 AND order_id=$2`,
		f.org, f.replacementOrder).Scan(&status); err != nil || status != "pending" {
		t.Fatalf("replacement refund status = %q (err %v), want pending", status, err)
	}

	// The same replacement after Access switched its tickets: the next pass reaches payments.
	if _, err := db.ExecContext(ctx, `UPDATE cancellation_refund_orders SET lease_until = now() - interval '1 second'
		WHERE organizer_id=$1 AND order_id=$2`, f.org, f.replacementOrder); err != nil {
		t.Fatal(err)
	}
	transport.mu.Lock()
	transport.issued = 2
	transport.mu.Unlock()
	New(DBStore{DB: db}, refunder, time.Minute, 10, time.Minute).RunOnce(ctx)
	refundsSent := transport.matching("POST http://payments.test/internal/psp/partial-refund")
	if len(refundsSent) != 1 {
		t.Fatalf("a switched replacement made %d partial refund(s), want 1: %v", len(refundsSent), transport.matching(""))
	}
	if !strings.Contains(refundsSent[0], `"idempotency_key":"exchange:`+f.exchange.String()+`"`) ||
		!strings.Contains(refundsSent[0], `"organizer_id":"`+f.org.String()+`"`) {
		t.Fatalf("partial refund = %s, want the replacement's own key in its organizer", refundsSent[0])
	}
}

// R2-1. The longest path one order can drive: an issued replacement whose switch Commerce has
// not recorded asks Access first, then makes the four calls of an ordinary refund. Its count is
// what MaxCallsPerOrder, and so the claim lease, must cover.
func TestTheLongestBulkRefundPathFitsTheCallBudget(t *testing.T) {
	db, ctx := runnerDB(t)
	f := seedSettledReplacement(t, ctx, db)
	cancelTargetSlot(t, ctx, db, f)
	olderCancellationRefund(t, ctx, db, f)
	// The older attempt also fixed its quantity. So the runner reads the refund as its own, and not as already refunded.
	var run uuid.UUID
	if err := db.QueryRowContext(ctx, `SELECT id FROM cancellation_refund_runs WHERE organizer_id=$1`, f.org).Scan(&run); err != nil {
		t.Fatal(err)
	}
	if _, err := store.EnumerateCancellationBook(ctx, db, f.org, run, 100); err != nil {
		t.Fatal(err)
	}
	if res, err := db.ExecContext(ctx, `UPDATE cancellation_refund_orders SET requested_quantity=2 WHERE organizer_id=$1 AND run_id=$2 AND order_id=$3`,
		f.org, run, f.replacementOrder); err != nil {
		t.Fatal(err)
	} else if n, _ := res.RowsAffected(); n != 1 {
		t.Fatalf("fixed the quantity on %d rows", n)
	}
	transport := &replacementTransport{issued: 2}
	refunder := refunds.New(db, transport.call, transport.admission, "http://payments.test", "http://access.test", "http://inventory.test")
	New(DBStore{DB: db}, refunder, time.Minute, 10, time.Minute).RunOnce(ctx)

	var got []string
	for _, c := range transport.matching("") {
		method, rest, _ := strings.Cut(c, " ")
		u, _, _ := strings.Cut(rest, " ")
		u, _, _ = strings.Cut(u, "?")
		got = append(got, method+" "+u)
	}
	want := []string{
		"GET http://access.test/internal/orders/" + f.replacementOrder.String() + "/admission",
		"POST http://payments.test/internal/psp/partial-refund",
		"POST http://payments.test/internal/facts",
		"POST http://access.test/internal/orders/" + f.replacementOrder.String() + "/refunds",
		"POST http://inventory.test/internal/holds/",
	}
	if len(got) != len(want) {
		t.Fatalf("the order made %d call(s), want %d: %v", len(got), len(want), got)
	}
	for i := range want {
		if !strings.HasPrefix(got[i], want[i]) {
			t.Fatalf("call %d = %q, want %q; calls: %v", i+1, got[i], want[i], got)
		}
	}
	if len(got) > MaxCallsPerOrder {
		t.Fatalf("the longest path made %d calls, but MaxCallsPerOrder = %d: the lease does not cover its own pass", len(got), MaxCallsPerOrder)
	}
	if outcome, code, _ := replacementVerdict(t, ctx, db, f); outcome != "refunded" || code != "" {
		t.Fatalf("verdict = %q/%q, want refunded", outcome, code)
	}
}

// After the exchange's abandonment reserves, the bulk bind of the replacement is refused with
// the existing `not_refundable` classification (D18), and nothing is sent downstream.
func TestBulkRefundOfAReplacementAfterTheAbandonmentReservationIsNotRefundable(t *testing.T) {
	db, ctx := runnerDB(t)
	f := seedSettledReplacement(t, ctx, db)
	e, err := store.LoadSettledExchange(ctx, db, f.org, f.exchange)
	if err != nil {
		t.Fatal(err)
	}
	attribution, err := store.NewAbandonmentAttribution("Ada Operator", "source admitted before the switch")
	if err != nil {
		t.Fatal(err)
	}
	if _, reserved, err := store.ReserveExchangeAbandonment(ctx, db, store.AbandonmentReservation{Expected: e, Attribution: attribution}); err != nil || !reserved {
		t.Fatalf("reserve: reserved=%v err=%v", reserved, err)
	}
	cancelTargetSlot(t, ctx, db, f)
	transport := &replacementTransport{issued: 2}
	refunder := refunds.New(db, transport.call, transport.admission, "http://payments.test", "http://access.test", "http://inventory.test")
	New(DBStore{DB: db}, refunder, time.Minute, 10, time.Minute).RunOnce(ctx)

	if calls := transport.matching(""); len(calls) != 0 {
		t.Fatalf("a refused bulk refund made dependency calls: %v", calls)
	}
	if outcome, code, _ := replacementVerdict(t, ctx, db, f); outcome != "failed" || code != "not_refundable" {
		t.Fatalf("verdict = %q/%q, want failed/not_refundable", outcome, code)
	}
	var n int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM order_refunds WHERE organizer_id=$1`, f.org).Scan(&n); err != nil || n != 0 {
		t.Fatalf("%d refund rows (err %v), want none bound after the reservation", n, err)
	}
}

// A target-slot cancellation of a comped replacement whose exchange abandonment started binds no
// void and does not replay one bound before the reservation (D23). The row fails with the
// existing void refusal, nothing is called downstream, and an existing void row stays.
func TestBulkVoidOfACompedReplacementAfterTheAbandonmentReservationIsRefused(t *testing.T) {
	for _, tc := range []struct {
		name     string
		preBound bool
	}{{"fresh void", false}, {"void bound before the reservation", true}} {
		t.Run(tc.name, func(t *testing.T) {
			db, ctx := runnerDB(t)
			f := seedSettledReplacement(t, ctx, db)
			for _, q := range []string{
				`UPDATE reservations SET unit_amount=0, total_amount=0, face_value_amount=0 WHERE organizer_id=$1 AND id=$2`,
				`UPDATE order_exchanges SET target_total=0, target_unit_amount=0, delta_amount=-source_total WHERE organizer_id=$1 AND replacement_reservation_id=$2`,
			} {
				if _, err := db.ExecContext(ctx, q, f.org, f.replacement); err != nil {
					t.Fatal(err)
				}
			}
			t.Cleanup(func() { _, _ = db.Exec(`DELETE FROM order_voids WHERE organizer_id=$1`, f.org) })
			if tc.preBound {
				if _, err := store.BindOrderVoid(ctx, db, store.VoidRequest{OrderID: f.replacementOrder, OrganizerID: f.org,
					IdempotencyKey: "staff-void", Actor: "support", Reason: "comp withdrawn"}); err != nil {
					t.Fatalf("void before the reservation: %v", err)
				}
			}
			e, err := store.LoadSettledExchange(ctx, db, f.org, f.exchange)
			if err != nil {
				t.Fatal(err)
			}
			attribution, err := store.NewAbandonmentAttribution("Ada Operator", "source admitted before the switch")
			if err != nil {
				t.Fatal(err)
			}
			if _, reserved, err := store.ReserveExchangeAbandonment(ctx, db, store.AbandonmentReservation{Expected: e, Attribution: attribution}); err != nil || !reserved {
				t.Fatalf("reserve: reserved=%v err=%v", reserved, err)
			}
			cancelTargetSlot(t, ctx, db, f)
			transport := &replacementTransport{issued: 0}
			refunder := refunds.New(db, transport.call, transport.admission, "http://payments.test", "http://access.test", "http://inventory.test")
			New(DBStore{DB: db}, refunder, time.Minute, 10, time.Minute).RunOnce(ctx)

			if calls := transport.matching(""); len(calls) != 0 {
				t.Fatalf("a refused bulk void made dependency calls: %v", calls)
			}
			if outcome, code, _ := replacementVerdict(t, ctx, db, f); outcome != "failed" || code != "refund_refused" {
				t.Fatalf("verdict = %q/%q, want failed/refund_refused", outcome, code)
			}
			want := 0
			if tc.preBound {
				want = 1
			}
			var n int
			if err := db.QueryRowContext(ctx, `SELECT count(*) FROM order_voids WHERE organizer_id=$1 AND order_id=$2`,
				f.org, f.replacementOrder).Scan(&n); err != nil || n != want {
				t.Fatalf("%d void rows (err %v), want %d", n, err, want)
			}
		})
	}
}

// A cancellation cannot refund a replacement (TKT-734). The row ends after one attempt with its own reason, and the run ends
// too, so an operator finds it in the report.
func TestBulkRefundOfAReplacementIsNotRefundable(t *testing.T) {
	db, ctx := runnerDB(t)
	f := seedSettledReplacement(t, ctx, db)
	cancelTargetSlot(t, ctx, db, f)
	transport := &replacementTransport{issued: 2}
	refunder := refunds.New(db, transport.call, transport.admission, "http://payments.test", "http://access.test", "http://inventory.test")
	New(DBStore{DB: db}, refunder, time.Minute, 10, time.Minute).RunOnce(ctx)

	if calls := transport.matching(""); len(calls) != 0 {
		t.Errorf("the refused refund made calls: %v", calls)
	}
	if outcome, code, attempts := replacementVerdict(t, ctx, db, f); outcome != "failed" || code != "not_refundable" || attempts != 1 {
		t.Errorf("verdict = %q/%q after %d attempt(s), want failed/not_refundable after 1", outcome, code, attempts)
	}
	var reason, run sql.NullString
	var rows int
	if err := db.QueryRowContext(ctx, `SELECT o.failure_reason, r.status, (SELECT count(*) FROM order_refunds WHERE organizer_id=$1)
		FROM cancellation_refund_orders o JOIN cancellation_refund_runs r ON r.organizer_id=o.organizer_id AND r.id=o.run_id
		WHERE o.organizer_id=$1 AND o.order_id=$2`, f.org, f.replacementOrder).Scan(&reason, &run, &rows); err != nil {
		t.Fatal(err)
	}
	const want = "this order is the replacement of an earlier exchange; Commerce cannot refund it, follow the manual refund procedure"
	if reason.String != want || run.String != "completed" || rows != 0 {
		t.Errorf("reason %q, run %q and %d refund row(s); want %q, completed and 0", reason.String, run.String, rows, want)
	}
}
