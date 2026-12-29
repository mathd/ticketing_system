//go:build smoke

package api

import (
	"bytes"
	"context"
	"crypto/sha256"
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
	orderCompletedFact                               int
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
			want: ownershipState{order: "completed", reservation: "completed", outcome: "captured", confirms: 1, completions: 1, orderCompletedFact: 1}},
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
					       (SELECT count(*) FROM order_facts f WHERE f.order_id=o.id AND f.fact_type='order.failed'),
					       (SELECT count(*) FROM order_facts f WHERE f.order_id=o.id AND f.fact_type='order.completed')
					FROM orders o JOIN reservations r ON r.id=o.reservation_id WHERE o.id=$1`, order).
					Scan(&got.order, &got.reservation, &got.reason, &got.parked, &got.completions, &got.orderFailedFact, &got.orderCompletedFact); err != nil {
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
					{"order.completed facts", got.orderCompletedFact, tc.want.orderCompletedFact},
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

// TKT-586: a key that Commerce mints for itself can become the Payments charge key of two orders.
func TestCheckoutRefusesKeysThatCommerceMints(t *testing.T) {
	const name, email, token = "Minted Key", "minted@example.test", "pm_minted_key"
	id := uuid.NewString()
	for _, tc := range []struct {
		name, header string
		refused      bool
		// stored is an older order of the same request under the same key.
		stored string
	}{
		{name: "exchange charge key", header: "exchange-charge:" + id, refused: true},
		{name: "replacement order key", header: "exchange:" + id, refused: true},
		{name: "partner order key", header: "partner:" + id, refused: true},
		{name: "bare prefix", header: "partner:", refused: true},
		{name: "leading space", header: " exchange-charge:" + id, refused: true},
		{name: "replay of a completed order", header: "exchange-charge:replay-" + id, refused: true,
			stored: `status='completed', guest_order_ref=gen_random_uuid()`},
		{name: "replay of a parked order", header: "exchange-charge:replay-" + id, refused: true,
			stored: `status='reconciliation_required', recovery_parked_at=now()`},
		{name: "another case", header: "Exchange-Charge:" + id},
		{name: "prefix inside the key", header: "my-exchange:" + id},
		{name: "ordinary key", header: id},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, ctx := exchangeAPIDB(t)
			org, reservation := seedCheckoutable(t, db, ctx)
			if tc.stored != "" {
				fingerprint := fmt.Sprintf("%x", sha256.Sum256([]byte(fmt.Sprintf("%s\n%s\n%s\n%s", reservation, name, email, token))))
				order := uuid.NewSHA1(uuid.NameSpaceOID, []byte("order:"+org.String()+":"+tc.header))
				if _, err := db.ExecContext(ctx, `INSERT INTO orders(id,reservation_id,status,idempotency_key,request_fingerprint)
					VALUES($1,$2,'created',$3,$4)`, order, reservation, tc.header, fingerprint); err != nil {
					t.Fatal(err)
				}
				if _, err := db.ExecContext(ctx, `UPDATE orders SET `+tc.stored+` WHERE id=$1`, order); err != nil {
					t.Fatal(err)
				}
			}
			stored := func() (n int, rows string) {
				t.Helper()
				if err := db.QueryRowContext(ctx, `SELECT count(*), coalesce(json_agg(o)::text,'') FROM orders o WHERE reservation_id=$1`, reservation).Scan(&n, &rows); err != nil {
					t.Fatal(err)
				}
				return n, rows
			}
			orders, before := stored()

			peer := newCountingStub(t, func(c *countingStub, w http.ResponseWriter, _ *http.Request) {
				c.hit("calls")
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(capturedChargeBody))
			})
			srv := newTestServer(db, http.DefaultClient, "", peer.server.URL, peer.server.URL, "tok")
			req := httptest.NewRequest(http.MethodPost, "/orders", strings.NewReader(fmt.Sprintf(
				`{"reservation_id":%q,"name":%q,"email":%q,"payment_token":%q}`, reservation, name, email, token)))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Idempotency-Key", tc.header)
			rec := httptest.NewRecorder()
			srv.Router(nil, true).ServeHTTP(rec, req)

			if !tc.refused {
				var key string
				if err := db.QueryRowContext(ctx, `SELECT idempotency_key FROM orders WHERE reservation_id=$1`, reservation).Scan(&key); err != nil {
					t.Fatalf("checkout = %d %s, stored order: %v", rec.Code, rec.Body.String(), err)
				}
				if rec.Code != http.StatusOK || key != tc.header {
					t.Fatalf("checkout = %d %s, stored key %q; want 200 and %q", rec.Code, rec.Body.String(), key, tc.header)
				}
				return
			}
			if rec.Code != http.StatusBadRequest {
				t.Errorf("status = %d, want 400", rec.Code)
			}
			if got, want := strings.TrimSpace(rec.Body.String()), `{"error":"Idempotency-Key uses a reserved prefix"}`; got != want {
				t.Errorf("body = %s, want %s", got, want)
			}
			if got := peer.count("calls"); got != 0 {
				t.Errorf("peer calls = %d, want 0", got)
			}
			if n, after := stored(); n != orders {
				t.Errorf("orders = %d, want %d", n, orders)
			} else if after != before {
				t.Errorf("stored order = %s, want %s", after, before)
			}
		})
	}
}
