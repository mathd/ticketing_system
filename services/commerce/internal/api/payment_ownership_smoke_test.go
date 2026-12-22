//go:build smoke

package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"ticketing/services/commerce/internal/recovery"
	commercestore "ticketing/services/commerce/internal/store"
)

// TKT-586: one Payments operation, two Commerce orders. The checkout, the runner, the database and
// Payments are real. scripts/smoke.sh passes the Payments of the running stack. Inventory is a stub.

const anotherOrderReason = "payment operation belongs to another order; manual reconciliation required"

// oneOrderStore gives the runner only this test's order. The runner claims every due row of the
// database, and a row of another test must not reach the real Payments. It is safe only while no
// test of this package runs in parallel.
type oneOrderStore struct {
	recovery.DBStore
	order uuid.UUID
}

func (s oneOrderStore) ClaimStuckOrders(ctx context.Context, _ int, lease time.Duration) ([]commercestore.StuckOrder, error) {
	rows, err := s.DBStore.ClaimStuckOrders(ctx, 10000, lease)
	if err != nil {
		return nil, err
	}
	var own []commercestore.StuckOrder
	for _, row := range rows {
		if row.OrderID == s.order {
			own = append(own, row)
		} else if err := s.AbandonRecoveryClaim(ctx, row.OrderID, row.ClaimID); err != nil {
			return nil, err
		}
	}
	return own, nil
}

// chargeForAnotherOrder charges 100 EUR cents under key for an order that Commerce does not have.
func chargeForAnotherOrder(t *testing.T, paymentsURL, token string, org uuid.UUID, key, paymentToken string) int {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"order_id": uuid.New(), "organizer_id": org, "buyer_id": uuid.New(), "amount": 100, "currency": "EUR",
		"payment_token": paymentToken,
		"settlement":    map[string]any{"face_value": 100, "passed_on": 0, "absorbed": 0, "total_amount": 100, "currency": "EUR", "fees": []any{}},
	})
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPost, paymentsURL+"/internal/charges", bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Internal-Token", token)
	req.Header.Set("Idempotency-Key", key)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.StatusCode
}

// ownershipState is what one recovery pass leaves behind.
type ownershipState struct {
	order, reservation, reason, outcome              string
	parked                                           bool
	confirms, releases, completions, orderFailedFact int
}

func TestRecoveryNeverActsOnAnotherOrdersPayment(t *testing.T) {
	paymentsURL := strings.TrimSuffix(os.Getenv("COMMERCE_REFUNDOUTCOME_PAYMENTS_URL"), "/")
	paymentsToken := os.Getenv("COMMERCE_REFUNDOUTCOME_PAYMENTS_TOKEN")
	if paymentsURL == "" || paymentsToken == "" {
		t.Skip("COMMERCE_REFUNDOUTCOME_PAYMENTS_URL and _TOKEN are not set")
	}
	// What an older recovery committed from the other order's decline, before its release.
	const releaseFromForeignDecline = `status='release_pending', terminal_outcome='declined'`
	parkedOn := func(outcome string) ownershipState {
		return ownershipState{order: "reconciliation_required", reservation: "finalizing", reason: anotherOrderReason, outcome: outcome, parked: true}
	}
	for _, tc := range []struct {
		name string
		// foreign is the payment token of the other order's charge under the same key, and charged
		// its answer. "" means that this order makes the charge itself.
		foreign string
		charged int
		confirm int    // Inventory's answer to the runner's confirm
		row     string // what an earlier recovery left on the order
		unpark  bool   // an operator unparks the order before the first pass
		again   bool   // an operator unparks the order after it, and a second pass runs
		want    ownershipState
	}{
		{name: "a: captured, hold confirmable", foreign: "fake-ok", charged: 200, confirm: 200, want: parkedOn("captured")},
		{name: "b: captured, hold gone", foreign: "fake-ok", charged: 200, confirm: 409, again: true, want: parkedOn("captured")},
		{name: "c: authorized", foreign: "fake-auth-hold", charged: 500, confirm: 200, want: parkedOn("authorized")},
		{name: "d: queued for a refund", foreign: "fake-ok", charged: 200, confirm: 409, row: `status='reconciliation_required'`, want: parkedOn("captured")},
		{name: "e: own capture, hold confirmable", confirm: 200,
			want: ownershipState{order: "completed", reservation: "completed", outcome: "captured", confirms: 1, completions: 1}},
		{name: "f: own capture, hold gone", confirm: 409,
			want: ownershipState{order: "refunded", reservation: "failed", reason: "captured payment whose claim is gone; refunding via PSP port", outcome: "refunded", confirms: 1, releases: 1, orderFailedFact: 1}},
		{name: "g: release from a foreign decline", foreign: "fake-decline", charged: 402, confirm: 200, row: releaseFromForeignDecline, want: parkedOn("declined")},
		{name: "h: the same, unparked", foreign: "fake-decline", charged: 402, confirm: 200, unpark: true,
			row: releaseFromForeignDecline + `, recovery_parked_at=now(), recovery_attempts=10`, want: parkedOn("declined")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, ctx := exchangeAPIDB(t)
			org, reservation := seedCheckoutable(t, db, ctx)
			key := "ownership-" + uuid.NewString()
			if tc.foreign != "" {
				if got := chargeForAnotherOrder(t, paymentsURL, paymentsToken, org, key, tc.foreign); got != tc.charged {
					t.Fatalf("the other order's charge = %d, want %d", got, tc.charged)
				}
			}

			confirm := http.StatusServiceUnavailable
			inventory := newCountingStub(t, func(c *countingStub, w http.ResponseWriter, r *http.Request) {
				action := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
				c.hit(action)
				w.Header().Set("Content-Type", "application/json")
				if action == "confirm" {
					w.WriteHeader(confirm)
				}
				_, _ = w.Write([]byte(`{}`))
			})
			srv := newTestServer(db, http.DefaultClient, "", inventory.server.URL, paymentsURL, "tok").WithPaymentsToken(paymentsToken)
			req := httptest.NewRequest(http.MethodPost, "/orders", strings.NewReader(fmt.Sprintf(
				`{"reservation_id":%q,"name":"Owner","email":"owner@example.test","payment_token":"fake-ok"}`, reservation)))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Idempotency-Key", key)
			rec := httptest.NewRecorder()
			srv.Router(nil, true).ServeHTTP(rec, req)

			// With its own charge, the failed confirm leaves a paid confirmation_pending order. The
			// lookup is under test, so the row goes back to created, as when the process stops
			// before that write.
			wantCode, wantStatus := http.StatusConflict, "created"
			if tc.foreign == "" {
				wantCode, wantStatus = http.StatusAccepted, "confirmation_pending"
			}
			var order uuid.UUID
			var status string
			if err := db.QueryRowContext(ctx, `SELECT id, status FROM orders WHERE reservation_id=$1`, reservation).Scan(&order, &status); err != nil {
				t.Fatal(err)
			}
			if rec.Code != wantCode || status != wantStatus {
				t.Fatalf("checkout = %d %s, order %s; want %d and %s", rec.Code, rec.Body.String(), status, wantCode, wantStatus)
			}
			t.Cleanup(func() { _, _ = db.Exec(`DELETE FROM order_recovery_unparks WHERE order_id=$1`, order) })
			row := tc.row
			if row == "" {
				row = `status='created'`
			}
			if _, err := db.ExecContext(ctx, `UPDATE orders SET `+row+` WHERE id=$1`, order); err != nil {
				t.Fatal(err)
			}
			confirm = tc.confirm
			inventory.reset()

			client := &http.Client{Timeout: 10 * time.Second}
			peers := recovery.HTTPClients{Client: client, InventoryURL: inventory.server.URL, PaymentsURL: paymentsURL, Token: "tok", PaymentsToken: paymentsToken}
			journal := recovery.JournalFact{Client: client, PaymentsURL: paymentsURL, Token: paymentsToken, DB: recovery.StoreFactDB{DB: db}}
			runner, err := recovery.New(oneOrderStore{DBStore: recovery.DBStore{DB: db}, order: order}, peers, peers, journal,
				recovery.StoreCompleter{DB: db}, time.Minute, 16, time.Minute, nil)
			if err != nil {
				t.Fatal(err)
			}
			unpark := func() {
				t.Helper()
				if err := commercestore.UnparkOrder(ctx, db, order, "TKT-586 test"); err != nil {
					t.Fatalf("unpark the order: %v", err)
				}
			}
			pass := func(name string) {
				t.Helper()
				// Recovery takes no order that changed in the last two minutes.
				if _, err := db.ExecContext(ctx, `UPDATE orders SET updated_at=now()-interval '10 minutes' WHERE id=$1`, order); err != nil {
					t.Fatal(err)
				}
				runner.RunOnce(ctx)
				got := ownershipState{confirms: inventory.count("confirm"), releases: inventory.count("release")}
				if err := db.QueryRowContext(ctx, `
					SELECT o.status, r.status, coalesce(o.recovery_last_error,''), o.recovery_parked_at IS NOT NULL,
					       (SELECT count(*) FROM completion_outbox c WHERE c.order_id=o.id),
					       (SELECT count(*) FROM order_facts f WHERE f.order_id=o.id AND f.fact_type='order.failed')
					FROM orders o JOIN reservations r ON r.id=o.reservation_id WHERE o.id=$1`, order).
					Scan(&got.order, &got.reservation, &got.reason, &got.parked, &got.completions, &got.orderFailedFact); err != nil {
					t.Fatal(err)
				}
				answer, err := peers.Status(ctx, org, key)
				if err != nil {
					t.Fatalf("read the Payments status: %v", err)
				}
				got.outcome = answer.Outcome
				for _, f := range []struct {
					name      string
					got, want any
				}{
					{"order status", got.order, tc.want.order},
					{"reservation status", got.reservation, tc.want.reservation},
					{"recovery_last_error", got.reason, tc.want.reason},
					{"parked", got.parked, tc.want.parked},
					{"Payments outcome", got.outcome, tc.want.outcome},
					{"confirms", got.confirms, tc.want.confirms},
					{"releases", got.releases, tc.want.releases},
					{"completion_outbox rows", got.completions, tc.want.completions},
					{"order.failed facts", got.orderFailedFact, tc.want.orderFailedFact},
				} {
					if f.got != f.want {
						t.Errorf("%s: %s = %v, want %v", name, f.name, f.got, f.want)
					}
				}
			}

			if tc.unpark {
				unpark()
			}
			pass("first pass")
			if tc.again {
				unpark()
				pass("second pass")
			}
			if tc.foreign == "" {
				// A process can stop between the refund and the last write of its pass. The next
				// pass finishes the order only when this read still gives evidence.
				if op, found, err := peers.LookupOperation(ctx, org, order, key); err != nil || !found || op.Status != "captured" {
					t.Errorf("own operation after the pass = %+v found=%t err=%v, want captured evidence", op, found, err)
				}
			}
		})
	}
}
