//go:build smoke

package api

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	_ "github.com/jackc/pgx/v5/stdlib"

	commercestore "ticketing/services/commerce/internal/store"
)

// TKT-301: the payment token is OPAQUE to commerce.
//
// Payments' port declares it so — "for Stripe it is a PaymentMethod/PaymentIntent
// reference" (psp/port.go:68-70) — and commerce's own contract declares it so:
// `payment_token: {type: string, minLength: 1}`. But commerce's handler judged it against
// `fakepsp.ValidToken`, the four-token vocabulary of the LOCAL SIMULATOR, so no real
// provider's token could survive checkout. ADR-032's provider neutrality was foreclosed by
// a different service, through `shared/`.
//
// THE ASSERTION IS THAT PAYMENTS WAS ASKED, not that the request was refused. Both the old
// and the new behaviour can answer 400 for a bad token; what distinguishes them is WHO
// decided. A test asserting only the status cannot tell "payments rejected it" from
// "commerce rejected it locally" — which is the entire subject of this ticket — and would
// pass with the local check restored.
func TestCheckoutTreatsThePaymentTokenAsOpaque(t *testing.T) {
	// A token no fake vocabulary contains and that looks like a real provider reference.
	// If commerce judges tokens at all, this one never reaches payments.
	const stripeLike = "pm_1QcXyZ2eZvKYlo2CkQhF9xYz"

	db, ctx := exchangeAPIDB(t)
	_, reservation := seedCheckoutable(t, db, ctx)

	var chargedToken string
	payments := newCountingStub(t, func(c *countingStub, w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		// Scoped to the charge endpoint. The payments base URL also serves the evidence
		// reads commerce makes around a checkout, and counting those would make the
		// assertion below about traffic volume rather than about the charge.
		if !strings.HasSuffix(r.URL.Path, "/internal/charges") {
			_, _ = w.Write([]byte(`{}`))
			return
		}
		c.hit("charges")
		chargedToken = bodyField(r, "payment_token")
		_, _ = w.Write([]byte(capturedChargeBody))
	})
	inventory := newCountingStub(t, func(c *countingStub, w http.ResponseWriter, r *http.Request) {
		c.hit("inventory")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	})

	srv := newTestServer(db, http.DefaultClient, "", inventory.server.URL, payments.server.URL, "tok")
	r := chi.NewRouter()
	r.Post("/reservations/{id}/checkout", srv.checkout)

	body := fmt.Sprintf(`{"reservation_id":%q,"name":"Opaque Buyer","email":"opaque@example.test","payment_token":%q}`,
		reservation, stripeLike)
	req := httptest.NewRequest(http.MethodPost, "/reservations/"+reservation.String()+"/checkout",
		strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", "opaque-"+uuid.NewString())
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	// The load-bearing assertion. Restoring commerce's local fakepsp check drops this to 0
	// while the response stays a 400 — which is why the count, not the status, is what this
	// test is about.
	if got := payments.count("charges"); got != 1 {
		t.Fatalf("payments received %d charge requests, want 1: commerce must forward an opaque "+
			"token and let payments judge it. Response was %d %s", got, rec.Code, rec.Body.String())
	}
	// And it must arrive UNCHANGED — forwarding a token commerce rewrote would be the same
	// defect wearing a different hat.
	if chargedToken != stripeLike {
		t.Fatalf("payments received token %q, want %q verbatim", chargedToken, stripeLike)
	}
}

// The complement, and it is what stops the test above from being satisfied by deleting all
// validation: commerce still refuses a token it can judge WITHOUT knowing any provider's
// vocabulary. Empty is not a provider question.
//
// Asserted at the same seam, by the same measure: payments is never asked.
func TestCheckoutStillRefusesAnEmptyPaymentTokenLocally(t *testing.T) {
	db, ctx := exchangeAPIDB(t)
	_, reservation := seedCheckoutable(t, db, ctx)

	payments := newCountingStub(t, func(c *countingStub, w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/internal/charges") {
			c.hit("charges")
		}
		_, _ = w.Write([]byte(`{"status":"captured"}`))
	})

	srv := newTestServer(db, http.DefaultClient, "", "", payments.server.URL, "tok")
	r := chi.NewRouter()
	r.Post("/reservations/{id}/checkout", srv.checkout)

	body := fmt.Sprintf(`{"reservation_id":%q,"name":"Empty Buyer","email":"empty@example.test","payment_token":""}`,
		reservation)
	req := httptest.NewRequest(http.MethodPost, "/reservations/"+reservation.String()+"/checkout",
		strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", "empty-"+uuid.NewString())
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 for an empty token: presence is not a provider question",
			rec.Code)
	}
	if got := payments.count("charges"); got != 0 {
		t.Fatalf("payments was asked %d times about an empty token, want 0", got)
	}
}

// seedCheckoutable inserts a reservation checkout can actually claim: HELD, with no order
// against it. seedExchangeSource deliberately builds a COMPLETED reservation with an order,
// which checkout answers 409 for — correct behaviour, and the wrong fixture for this test.
func seedCheckoutable(t *testing.T, db *sql.DB, ctx context.Context) (organizer, reservation uuid.UUID) {
	t.Helper()
	return seedCheckoutableAt(t, db, ctx, 2500)
}

// seedCheckoutableAt is seedCheckoutable at an explicit gross total (TKT-285 needs zero).
// Face value equals the total: no fee snapshot is seeded, so settlementPlanFromSnapshot
// accepts only a reservation whose gross is its face value.
func seedCheckoutableAt(t *testing.T, db *sql.DB, ctx context.Context, unit int64) (organizer, reservation uuid.UUID) {
	t.Helper()
	organizer, reservation = uuid.New(), uuid.New()
	const quantity = 1
	if _, err := db.ExecContext(ctx, `
		INSERT INTO reservations(id,organizer_id,hold_id,slot_id,ticket_type_id,buyer_id,quantity,
		                         unit_amount,total_amount,face_value_amount,currency,status)
		VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$9,'EUR','held')`,
		reservation, organizer, uuid.New(), uuid.New(), uuid.New(), uuid.New(),
		quantity, int64(unit), int64(unit*quantity)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = db.Exec(`DELETE FROM order_facts WHERE organizer_id=$1`, organizer)
		_, _ = db.Exec(`DELETE FROM completion_outbox WHERE order_id IN
			(SELECT o.id FROM orders o JOIN reservations r ON r.id = o.reservation_id
			 WHERE r.organizer_id=$1)`, organizer)
		_, _ = db.Exec(`DELETE FROM orders WHERE reservation_id IN
			(SELECT id FROM reservations WHERE organizer_id=$1)`, organizer)
		_, _ = db.Exec(`DELETE FROM reservations WHERE organizer_id=$1`, organizer)
	})
	return organizer, reservation
}

// TKT-301, the other half: an exchange UPGRADE has no payment instrument, so it is refused
// rather than charged against a token commerce invented.
//
// `settleExchangeDelta`'s upgrade arm submitted `"payment_token": "fake-ok"` — the local
// simulator's approve token. The charge therefore succeeded by construction of the fake and
// **no buyer instrument was ever collected for an upgrade**. Against a real provider that
// literal is not a token at all, so upgrades would silently stop charging anyone. The
// decision was recorded in no ADR; ADR-069 records it now.
//
// What this asserts, and why each part is here:
//
//   - the refusal is 409, NOT the 502 every other settlement failure answers. A permanent
//     refusal answered as "unresolved" invites a retry loop against something that can
//     never succeed, and 502 is what the surrounding code returns for genuinely transient
//     provider trouble.
//   - payments is never asked. A refusal that still sent the charge would be the defect
//     with an error message on top.
//
// Downgrades and equal exchanges are unaffected and are covered by the existing suite; only
// the arm that needs an instrument is refused.
func TestAnExchangeUpgradeIsRefusedRatherThanChargedAgainstAFakeToken(t *testing.T) {
	db, ctx := exchangeAPIDB(t)
	f := seedExchangeSource(t, db, ctx, "upgrade-refused-"+uuid.NewString(), 2, 1000)
	policy := &stubPolicy{}
	policy.catalogUnit.Store(1500) // target 2 × 1500 = 3000 against a 2000 source: delta +1000
	s := exchangeStackFor(t, db, f, policy)

	// Posted WITHOUT payment_token — the shared helper supplies one, and the whole point
	// here is its absence.
	reqBody := fmt.Sprintf(`{"organizer_id":%q,"target_ticket_type_id":%q,
		"actor":"support@example.test","reason":"wrong ticket type"}`, f.organizer, f.targetType)
	req := httptest.NewRequest(http.MethodPost, "/internal/orders/"+f.order.String()+"/exchanges",
		strings.NewReader(reqBody))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Internal-Token", s.token)
	req.Header.Set("Idempotency-Key", "upgrade-refused-1")
	rec := httptest.NewRecorder()
	s.handler.ServeHTTP(rec, req)
	code, body := rec.Code, rec.Body.String()

	if code != http.StatusConflict {
		t.Fatalf("status = %d, want 409: an upgrade needs an instrument nobody collected, which "+
			"is a permanent refusal — 502 would say 'unresolved' and invite a retry that can "+
			"never succeed. body=%s", code, body)
	}
	if got := s.payments.count("charge-submissions"); got != 0 {
		t.Fatalf("payments received %d charge submissions, want 0: a refused upgrade must not "+
			"reach the provider at all", got)
	}

	// AND IT LEAVES NOTHING BEHIND. This is the half a status-only assertion misses, and it
	// was a real defect: refusing at settlement alone meant the target hold was taken and
	// finalized, the exchange row bound, the basis recorded and `settling_at` set before
	// the 409 — so the source order was blocked from another exchange or refund, inside
	// ADR-067's settling grace window, by a request that was always going to be refused.
	// A refusal that wedges the thing it refuses is not a refusal.
	if n := countExchangeRows(t, ctx, db, f.organizer); n != 0 {
		t.Fatalf("order_exchanges rows = %d, want 0: a refused upgrade must bind nothing", n)
	}
}

func countExchangeRows(t *testing.T, ctx context.Context, db *sql.DB, org uuid.UUID) int {
	t.Helper()
	var n int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM order_exchanges WHERE organizer_id=$1`, org).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// The complement, and it is what stops the refusal above from being satisfied by simply
// breaking upgrades: given an instrument, an upgrade charges it — and charges THAT token,
// not a literal commerce chose.
//
// The two together are the rule: an upgrade either collects an instrument or is refused,
// never silently charged against a fake. Asserting only the refusal would leave "upgrades
// no longer work at all" indistinguishable from the fix.
func TestAnExchangeUpgradeChargesTheSuppliedInstrument(t *testing.T) {
	db, ctx := exchangeAPIDB(t)
	f := seedExchangeSource(t, db, ctx, "upgrade-charged-"+uuid.NewString(), 2, 1000)
	policy := &stubPolicy{}
	policy.catalogUnit.Store(1500) // delta +1000, an upgrade
	s := exchangeStackFor(t, db, f, policy)

	code, _ := s.exchange(t, f, "upgrade-charged-1")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200: an upgrade carrying an instrument must settle", code)
	}
	if got := s.payments.count("charge-submissions"); got != 1 {
		t.Fatalf("charge submissions = %d, want 1", got)
	}
	// The token payments received is the one the request supplied, verbatim. A commerce
	// that substituted its own would be the original defect with an extra step.
	if got := s.payments.lastChargeToken(); got != "pm_exchange_instrument" {
		t.Fatalf("payments was given token %q, want the request's own %q",
			got, "pm_exchange_instrument")
	}
}

// When payments refuses the token, the caller learns THAT — not that something unknown
// happened (TKT-301) — and only after the hold is gone (TKT-651).
//
// Commerce records the outcome before it releases the hold, submits order.failed after the
// release, and writes the final status after the fact (TKT-661, ADR-016). So a crash at any step
// leaves a state that recovery finishes. The stubs read the order at the release and at
// order.failed, because the final row looks the same for every order of these steps.
//
// Routed through Router(nil, true) on purpose: ADR-028's response validator rewrites a body
// whose `code` the contract does not declare to a 500, and a bare chi router would hide that.
//
// The partner route reaches the same Service.Checkout (partner.go), so it gets the same
// answer (D8, R1-5). Its row authenticates with a real enrolled credential.
func TestAPaymentsTokenRefusalIsAnswered400NotParkedForRecovery(t *testing.T) {
	const recorded = "release_pending invalid_instrument finalizing"
	for _, route := range tokenRefusalRoutes() {
		t.Run(route.name, func(t *testing.T) {
			db, ctx := exchangeAPIDB(t)
			call := route.prepare(t, db, ctx)
			requests := &requestLog{}
			var atRelease, atFailed string
			payments, inventory := tokenRefusalStubs(t, checkoutAnswers{
				requests:  requests,
				atRelease: func() { atRelease = refusalState(t, db, ctx, call.reservation) },
				atFailed:  func() { atFailed = refusalState(t, db, ctx, call.reservation) },
			})
			handler := newTestServer(db, http.DefaultClient, "", inventory.server.URL, payments.server.URL, "tok").Router(nil, true)

			key := "bad-" + uuid.NewString()
			assertCodedRefusal(t, "checkout", call.post(handler, key))
			if atRelease != recorded {
				t.Errorf("at release: %s, want %s", atRelease, recorded)
			}
			if atFailed != recorded {
				t.Errorf("at order.failed: %s, want %s", atFailed, recorded)
			}
			const finished = "invalid_instrument invalid_instrument failed"
			if got := refusalState(t, db, ctx, call.reservation); got != finished {
				t.Errorf("order = %s, want %s", got, finished)
			}
			assertRequests(t, "checkout", requests, refusedCheckoutRequests(t, db, ctx, call.reservation, 5))

			assertCodedRefusal(t, "replay", call.post(handler, key))
			assertRequests(t, "replay", requests, nil)
			if got := refusalState(t, db, ctx, call.reservation); got != finished {
				t.Errorf("order after the replay = %s, want %s", got, finished)
			}
		})
	}
}

// Only the exact coded body records a refusal (TKT-661). Another 400 of the charge endpoint keeps
// the behaviour from before: the hold is released and the buyer gets the coded answer, but the
// order and the reservation stay as they are and no fact is sent. The real Inventory then refuses
// to finalize the released claim, so a replay answers 409 "hold expired" (D12).
func TestARefusalWithoutACodeKeepsTheOrder(t *testing.T) {
	db, ctx := exchangeAPIDB(t)
	call := tokenRefusalRoutes()[0].prepare(t, db, ctx)
	requests := &requestLog{}
	payments, inventory := tokenRefusalStubs(t, checkoutAnswers{requests: requests, charge: refuseWithoutACode})
	handler := newTestServer(db, http.DefaultClient, "", inventory.server.URL, payments.server.URL, "tok").Router(nil, true)

	key := "no-code-" + uuid.NewString()
	assertCodedRefusal(t, "checkout", call.post(handler, key))
	const kept = "created none finalizing"
	if got := refusalState(t, db, ctx, call.reservation); got != kept {
		t.Errorf("order = %s, want %s", got, kept)
	}
	want := refusedCheckoutRequests(t, db, ctx, call.reservation, 4)
	assertRequests(t, "checkout", requests, want)

	rec := call.post(handler, key)
	if got := strings.TrimSpace(rec.Body.String()); rec.Code != http.StatusConflict || got != `{"error":"hold expired"}` {
		t.Errorf("replay = %d %s, want 409 hold expired", rec.Code, got)
	}
	assertRequests(t, "replay", requests, want[:2])
	if got := refusalState(t, db, ctx, call.reservation); got != kept {
		t.Errorf("order after the replay = %s, want %s", got, kept)
	}
}

// The first charge gives no usable answer, so the order is payment_unknown and its reservation is
// unknown. The same key then gets the refusal. A recorded refusal is lost and repeats with its code.
// The outcome write must accept that order state, and the final write must accept that reservation
// state (TKT-661). A refusal that Payments could not record is a 500, which releases nothing
// (TKT-687). A Payments build from before TKT-687 sends it as a 400 without a code.
func TestAResumedCheckoutRecordsTheRefusal(t *testing.T) {
	releaseFails := func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusInternalServerError) }
	lostRefusal := func(w http.ResponseWriter, _ *http.Request) { cutAnswer(w, http.StatusBadRequest, codedRefusalBody) }
	providerError := func(w http.ResponseWriter, _ *http.Request) {
		write(w, http.StatusInternalServerError, map[string]string{"error": "payment provider error"})
	}
	for _, tc := range []struct {
		name    string
		first   http.HandlerFunc
		refuse  http.HandlerFunc
		release http.HandlerFunc // nil is a good release
		pending string           // the status of the 202, or empty for the coded refusal
		state   string
		calls   int
	}{
		{"good release", lostRefusal, refuseWithACode, nil, "", "invalid_instrument invalid_instrument failed", 5},
		{"failed release", lostRefusal, refuseWithACode, releaseFails, "release_pending", "release_pending invalid_instrument unknown", 4},
		{"refusal without a code", providerError, refuseWithoutACode, nil, "", "payment_unknown none unknown", 4},
		{"refusal that is not recorded", lostRefusal, providerError, nil, "payment_unknown", "payment_unknown none unknown", 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, ctx := exchangeAPIDB(t)
			call := tokenRefusalRoutes()[0].prepare(t, db, ctx)
			requests := &requestLog{}
			var first atomic.Bool
			first.Store(true)
			payments, inventory := tokenRefusalStubs(t, checkoutAnswers{requests: requests, release: tc.release,
				charge: func(w http.ResponseWriter, r *http.Request) {
					if first.Load() {
						tc.first(w, r)
						return
					}
					tc.refuse(w, r)
				}})
			handler := newTestServer(db, http.DefaultClient, "", inventory.server.URL, payments.server.URL, "tok").Router(nil, true)

			key := "resumed-" + uuid.NewString()
			assertPendingCheckout(t, db, ctx, call.post(handler, key), call.reservation, "payment_unknown")
			if got := refusalState(t, db, ctx, call.reservation); got != "payment_unknown none unknown" {
				t.Fatalf("the first charge left %s, want payment_unknown none unknown", got)
			}
			assertRequests(t, "first charge", requests, refusedCheckoutRequests(t, db, ctx, call.reservation, 3))
			first.Store(false)

			rec := call.post(handler, key)
			if tc.pending == "" {
				assertCodedRefusal(t, "resumed checkout", rec)
			} else {
				assertPendingCheckout(t, db, ctx, rec, call.reservation, tc.pending)
			}
			if got := refusalState(t, db, ctx, call.reservation); got != tc.state {
				t.Errorf("order = %s, want %s", got, tc.state)
			}
			assertRequests(t, "resumed checkout", requests, refusedCheckoutRequests(t, db, ctx, call.reservation, tc.calls))
		})
	}
}

// A 200 to a charge is a payment only when its body says captured (TKT-661, ADR-069). Anything else
// is ambiguous, as a lost answer is: no confirm, and recovery reads what Payments recorded.
func TestA200WithoutACaptureIsPaymentUnknown(t *testing.T) {
	for name, body := range map[string]string{
		"the status of a refused token": olderPaymentsRefusalBody,
		"an empty object":               `{}`,
	} {
		t.Run(name, func(t *testing.T) {
			db, ctx := exchangeAPIDB(t)
			call := tokenRefusalRoutes()[0].prepare(t, db, ctx)
			payments, inventory := tokenRefusalStubs(t, checkoutAnswers{charge: func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(body))
			}})
			handler := newTestServer(db, http.DefaultClient, "", inventory.server.URL, payments.server.URL, "tok").Router(nil, true)

			assertPendingCheckout(t, db, ctx, call.post(handler, "no-capture-"+uuid.NewString()), call.reservation, "payment_unknown")
			if n := inventory.count("confirm"); n != 0 {
				t.Errorf("confirms = %d, want 0", n)
			}
			if n := inventory.count("release"); n != 0 {
				t.Errorf("releases = %d, want 0", n)
			}
			if got := refusalState(t, db, ctx, call.reservation); got != "payment_unknown none unknown" {
				t.Errorf("order = %s, want payment_unknown none unknown", got)
			}
		})
	}
}

// Payments answers a coded 409 when it can no longer send a charge (TKT-703). A repeat then cannot help, so
// the buyer gets no advice to repeat: the payment is unknown, the hold stays, and a person must look. A
// plain 409 is still a charge in progress. The coded body with a 500 is a control of the status test:
// Payments cannot send it.
//
// Recovery can move the order first. Its durable state is then the answer. When the write is lost and the
// order says nothing more, the 409 still goes out: it says only that the result is uncertain.
func TestAnExpiredChargeWindowAwaitsReconciliation(t *testing.T) {
	const (
		awaiting   = "order awaiting payment reconciliation"
		inProgress = "payment operation in progress; retry with the same idempotency key"
	)
	routes := tokenRefusalRoutes()
	for _, tc := range []struct {
		name     string
		routes   []tokenRefusalRoute
		answer   http.HandlerFunc
		atCharge string // SQL that runs while Payments has the charge; $1 is the reservation
		drop     bool   // the write of payment_unknown changes no row
		posts    int
		code     int
		message  string // the error member of the answer; a 202 has none
		status   string // the status member of the answer
		state    string // see refusalState
	}{
		{name: "coded 409", routes: routes, answer: answerCharge(http.StatusConflict, expiredWindowBody), posts: 2,
			code: 409, message: awaiting, status: "payment_unknown", state: "payment_unknown none unknown"},
		{name: "plain 409", routes: routes, answer: answerCharge(http.StatusConflict, `{"error":"payment operation in progress"}`), posts: 1,
			code: 409, message: inProgress, status: "payment_in_progress", state: "created none finalizing"},
		{name: "coded body with a 500", routes: routes, answer: answerCharge(http.StatusInternalServerError, expiredWindowBody), posts: 1,
			code: 202, status: "payment_unknown", state: "payment_unknown none unknown"},
		{name: "coded 409, recovery moved the order", routes: routes[:1], answer: answerCharge(http.StatusConflict, expiredWindowBody), posts: 1,
			atCharge: `UPDATE orders SET status='reconciliation_required' WHERE reservation_id=$1`,
			code:     409, message: awaiting, status: "reconciliation_required", state: "reconciliation_required none unknown"},
		{name: "coded 409, the write is lost", routes: routes[:1], answer: answerCharge(http.StatusConflict, expiredWindowBody), posts: 1, drop: true,
			code: 409, message: awaiting, status: "payment_unknown", state: "created none unknown"},
	} {
		for _, route := range tc.routes {
			t.Run(tc.name+", "+route.name, func(t *testing.T) {
				db, ctx := exchangeAPIDB(t)
				call := route.prepare(t, db, ctx)
				requests := &requestLog{}
				with := checkoutAnswers{requests: requests, charge: tc.answer}
				if tc.atCharge != "" {
					with.atCharge = func() {
						if _, err := db.ExecContext(ctx, tc.atCharge, call.reservation); err != nil {
							t.Errorf("the race did not happen: %v", err)
						}
					}
				}
				if tc.drop {
					interceptUpdate(t, db, ctx, "orders", `NEW.status='payment_unknown' AND NEW.reservation_id='`+call.reservation.String()+`'`, `RETURN NULL`)
				}
				payments, inventory := tokenRefusalStubs(t, with)
				handler := newTestServer(db, http.DefaultClient, "", inventory.server.URL, payments.server.URL, "tok").Router(nil, true)

				key := "expired-window-" + uuid.NewString()
				for post := 1; post <= tc.posts; post++ {
					rec := call.post(handler, key)
					want := map[string]string{"order_id": orderIDFor(t, db, ctx, call.reservation).String(), "status": tc.status}
					if tc.message != "" {
						want["error"] = tc.message
					}
					var body map[string]string
					if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || rec.Code != tc.code || !maps.Equal(body, want) {
						t.Errorf("checkout %d = %d %s, want %d %v", post, rec.Code, rec.Body.String(), tc.code, want)
					}
					if got := refusalState(t, db, ctx, call.reservation); got != tc.state {
						t.Errorf("order after checkout %d = %s, want %s", post, got, tc.state)
					}
					assertRequests(t, fmt.Sprintf("checkout %d", post), requests, refusedCheckoutRequests(t, db, ctx, call.reservation, 3))
				}
				if releases, confirms := inventory.count("release"), inventory.count("confirm"); releases != 0 || confirms != 0 {
					t.Errorf("releases = %d and confirms = %d, want 0 and 0", releases, confirms)
				}
			})
		}
	}
}

// A token refusal whose release FAILS is not answered 400 (TKT-651, COS-1).
//
// The coded 400 tells the storefront that no claim is left, and the storefront then retires
// its reserve key. If the release did not answer 200, a live claim can still exist, so
// Commerce answers 202 `release_pending` with the order id and no code, exactly like the
// 402/408 arm.
//
// After a coded refusal the row says the same: release_pending with its outcome, which recovery
// finishes (TKT-661). A replay repeats the answer, calls no peer, and leaves updated_at alone, so
// it cannot delay that recovery.
//
// One row per predicate of `releaseErr != nil || releaseCode != 200`:
//   - "transport error" closes the connection before any header: call() returns (0, err).
//     It cannot isolate releaseErr, because 0 != 200 also takes the branch.
//   - "truncated 200 body" sends a 200 header and then closes inside the body: call() returns
//     (200, err). This row is the one that isolates `releaseErr != nil` (D9).
//   - "release 409" and "release 500" return a clean body with a non-200 status: they isolate
//     `releaseCode != 200`.
//   - "redirected release" answers 302 to a target that answers 200 (TKT-589). The target gets no
//     request, so its 200 cannot stand in for Inventory's release.
//
// The partner row proves that POST /partners/orders shares the arm (R1-5).
func TestATokenRefusalWhoseReleaseFailsIsNotAnswered400(t *testing.T) {
	public, partner := tokenRefusalRoutes()[0], tokenRefusalRoutes()[1]
	for _, tc := range []struct {
		name    string
		route   tokenRefusalRoute
		release func(t *testing.T, w http.ResponseWriter)
		// redirect answers the release with a 302 to a server that answers 200.
		redirect bool
		// withoutCode is a refusal that does not carry the code, so nothing is recorded.
		withoutCode bool
	}{
		{name: "redirected release", route: public, redirect: true},
		{name: "transport error", route: public, release: func(t *testing.T, w http.ResponseWriter) {
			conn, _, err := w.(http.Hijacker).Hijack()
			if err != nil {
				t.Errorf("hijack: %v", err)
				return
			}
			_ = conn.Close()
		}},
		{name: "truncated 200 body", route: public, release: func(t *testing.T, w http.ResponseWriter) {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Content-Length", "100")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"status":`))
			w.(http.Flusher).Flush()
			conn, _, err := w.(http.Hijacker).Hijack()
			if err != nil {
				t.Errorf("hijack: %v", err)
				return
			}
			_ = conn.Close()
		}},
		{name: "release 409", route: public, release: func(_ *testing.T, w http.ResponseWriter) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"error":"conflict"}`))
		}},
		{name: "release 500", route: public, release: func(_ *testing.T, w http.ResponseWriter) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":"internal"}`))
		}},
		{name: "release 500, refusal without a code", route: public, withoutCode: true, release: func(_ *testing.T, w http.ResponseWriter) {
			w.WriteHeader(http.StatusInternalServerError)
		}},
		{name: "partner release 500", route: partner, release: func(_ *testing.T, w http.ResponseWriter) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":"internal"}`))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, ctx := exchangeAPIDB(t)
			target := newRecordingServer(t, `{"status":"released"}`)
			requests := &requestLog{}
			with := checkoutAnswers{requests: requests, release: func(w http.ResponseWriter, r *http.Request) {
				if tc.redirect {
					http.Redirect(w, r, target.URL+r.URL.RequestURI(), http.StatusFound)
					return
				}
				tc.release(t, w)
			}}
			want := "release_pending invalid_instrument finalizing"
			if tc.withoutCode {
				with.charge = refuseWithoutACode
				want = "created none finalizing"
			}
			payments, inventory := tokenRefusalStubs(t, with)
			srv := newTestServer(db, http.DefaultClient, "", inventory.server.URL, payments.server.URL, "tok")
			handler := srv.Router(nil, true)
			call := tc.route.prepare(t, db, ctx)

			key := "release-fails-" + uuid.NewString()
			rec := call.post(handler, key)
			if got := target.received(); len(got) != 0 {
				t.Errorf("the redirect target received %d request(s), want 0", len(got))
			}
			if rec.Code != http.StatusAccepted {
				t.Fatalf("status = %d, want 202 release_pending: the release did not answer 200, so "+
					"a live claim can still exist and the coded 400 would retire the reserve key "+
					"too early. body=%s", rec.Code, rec.Body.String())
			}
			assertPendingCheckout(t, db, ctx, rec, call.reservation, "release_pending")
			assertRequests(t, "checkout", requests, refusedCheckoutRequests(t, db, ctx, call.reservation, 4))
			if got := refusalState(t, db, ctx, call.reservation); got != want {
				t.Fatalf("order = %s, want %s", got, want)
			}
			if tc.withoutCode {
				return
			}

			before := orderUpdatedAt(t, ctx, db, call.reservation)
			assertPendingCheckout(t, db, ctx, call.post(handler, key), call.reservation, "release_pending")
			assertRequests(t, "replay", requests, nil)
			if after := orderUpdatedAt(t, ctx, db, call.reservation); !after.Equal(before) {
				t.Errorf("updated_at moved from %s to %s on a replay, want no change", before, after)
			}
			if got := refusalState(t, db, ctx, call.reservation); got != want {
				t.Errorf("order after the replay = %s, want %s", got, want)
			}
		})
	}
}

// The 402 arm has the same release rule (TKT-589): without a direct, complete 200 from Inventory
// the answer is 202 `release_pending`, no terminal status is written and no order.failed fact is
// sent. The redirect target answers 200, so a followed redirect would finish the decline while
// Inventory still holds the claim.
func TestADeclineWithoutADirectReleaseAnswerStaysReleasePending(t *testing.T) {
	for _, tc := range []struct {
		name    string
		release func(target string) http.HandlerFunc
	}{
		{"redirected release", func(target string) http.HandlerFunc {
			return func(w http.ResponseWriter, r *http.Request) {
				http.Redirect(w, r, target+r.URL.RequestURI(), http.StatusFound)
			}
		}},
		{"cut 200 body", func(string) http.HandlerFunc {
			return func(w http.ResponseWriter, _ *http.Request) {
				cutAnswer(w, http.StatusOK, `{"status":"released"}`)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, ctx := exchangeAPIDB(t)
			target := newRecordingServer(t, `{"status":"released"}`)
			payments, inventory := tokenRefusalStubs(t, checkoutAnswers{
				charge: func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(http.StatusPaymentRequired)
					_, _ = w.Write([]byte(`{"error":"payment declined","status":"declined"}`))
				},
				release: tc.release(target.URL),
			})
			srv := newTestServer(db, http.DefaultClient, "", inventory.server.URL, payments.server.URL, "tok")
			call := tokenRefusalRoutes()[0].prepare(t, db, ctx)

			rec := call.post(srv.Router(nil, true), "decline-release-"+uuid.NewString())
			assertPendingCheckout(t, db, ctx, rec, call.reservation, "release_pending")
			if got := target.received(); len(got) != 0 {
				t.Errorf("the redirect target received %d request(s), want 0", len(got))
			}
			if got := inventory.count("release"); got != 1 {
				t.Errorf("inventory releases = %d, want 1", got)
			}
			if got := payments.count("fact:order.failed"); got != 0 {
				t.Errorf("payments received %d order.failed fact(s), want 0 before a proven release", got)
			}
			if got := refusalState(t, db, ctx, call.reservation); got != "created none finalizing" {
				t.Errorf("order = %s, want created none finalizing", got)
			}
		})
	}
}

// A charge without a direct, complete answer has an unknown outcome (TKT-589). The redirect target
// answers the coded token refusal: if Commerce followed the redirect, it would release the hold
// and answer 400 for a charge that Payments never judged. The cut 200 says `captured`, and
// Commerce must not confirm on it either.
func TestAChargeWithoutADirectAnswerIsPaymentUnknown(t *testing.T) {
	redirect := func(status int) func(string) http.HandlerFunc {
		return func(target string) http.HandlerFunc {
			return func(w http.ResponseWriter, r *http.Request) {
				http.Redirect(w, r, target+r.URL.RequestURI(), status)
			}
		}
	}
	for _, tc := range []struct {
		name   string
		charge func(target string) http.HandlerFunc
	}{
		{"redirect 307", redirect(http.StatusTemporaryRedirect)},
		{"redirect 302", redirect(http.StatusFound)},
		{"cut 200 body", func(string) http.HandlerFunc {
			return func(w http.ResponseWriter, _ *http.Request) {
				cutAnswer(w, http.StatusOK, capturedChargeBody)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, ctx := exchangeAPIDB(t)
			target := newRecordingServerAnswering(t, http.StatusBadRequest, codedRefusalBody)
			payments, inventory := tokenRefusalStubs(t, checkoutAnswers{charge: tc.charge(target.URL)})
			srv := newTestServer(db, http.DefaultClient, "", inventory.server.URL, payments.server.URL, "tok").
				WithPaymentsToken(wiringPaymentsTok)
			call := tokenRefusalRoutes()[0].prepare(t, db, ctx)

			key := "charge-unknown-" + uuid.NewString()
			rec := call.post(srv.Router(nil, true), key)
			assertPendingCheckout(t, db, ctx, rec, call.reservation, "payment_unknown")
			if got := target.received(); len(got) != 0 {
				t.Errorf("the redirect target received %d request(s) with tokens %q, want 0", len(got), got)
			}
			if got := refusalState(t, db, ctx, call.reservation); got != "payment_unknown none unknown" {
				t.Errorf("order = %s, want payment_unknown none unknown", got)
			}
			if rel, conf := inventory.count("release"), inventory.count("confirm"); rel != 0 || conf != 0 {
				t.Errorf("inventory releases/confirms = %d/%d, want 0/0 on an unknown charge", rel, conf)
			}
			if got := payments.count("fact:order.failed"); got != 0 {
				t.Errorf("payments received %d order.failed fact(s), want 0", got)
			}
			charges := payments.headersOf("charges")
			if len(charges) != 1 {
				t.Fatalf("payments received %d charges, want 1", len(charges))
			}
			if got := charges[0].Get("Idempotency-Key"); got != key {
				t.Errorf("charge Idempotency-Key = %q, want the checkout key %q", got, key)
			}
			if got := charges[0].Get("X-Internal-Token"); got != wiringPaymentsTok {
				t.Errorf("charge X-Internal-Token = %q, want the payments credential", got)
			}
		})
	}
}

// assertPendingCheckout checks a 202 that names the order and `status`, and carries no code.
func assertPendingCheckout(t *testing.T, db *sql.DB, ctx context.Context, rec *httptest.ResponseRecorder, reservation uuid.UUID, status string) {
	t.Helper()
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode checkout answer %d %s: %v", rec.Code, rec.Body.String(), err)
	}
	orderID := orderIDFor(t, db, ctx, reservation).String()
	if _, hasCode := body["code"]; rec.Code != http.StatusAccepted || body["status"] != status || body["order_id"] != orderID || hasCode {
		t.Errorf("checkout = %d %s, want 202 status=%s order_id=%s and no code", rec.Code, rec.Body.String(), status, orderID)
	}
}

// codedRefusalBody is Payments' recorded token refusal.
const codedRefusalBody = `{"error":"invalid payment token","code":"invalid_payment_token"}`

func refuseWithACode(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusBadRequest)
	_, _ = w.Write([]byte(codedRefusalBody))
}

// refuseWithoutACode is a refusal that a Payments build from before TKT-687 did not record as final.
func refuseWithoutACode(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusBadRequest)
	_, _ = w.Write([]byte(`{"error":"invalid payment token"}`))
}

// expiredWindowBody is the answer of Payments to a charge that it can no longer send (TKT-703).
const expiredWindowBody = `{"code":"charge_window_expired","error":"charge window expired; manual reconciliation required"}`

func answerCharge(status int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}
}

// assertCodedRefusal checks the whole buyer answer for a refused token: it has no order id.
func assertCodedRefusal(t *testing.T, step string, rec *httptest.ResponseRecorder) {
	t.Helper()
	var got map[string]string
	want := map[string]string{"error": "invalid payment token", "code": "invalid_payment_token"}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || rec.Code != http.StatusBadRequest || !maps.Equal(got, want) {
		t.Errorf("%s = %d %s, want 400 %v", step, rec.Code, rec.Body.String(), want)
	}
}

// requestLog keeps the requests of one checkout in the order in which the peers received them.
type requestLog struct {
	mu    sync.Mutex
	lines []string
}

func (l *requestLog) add(line string) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, line)
}

func (l *requestLog) take() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	lines := l.lines
	l.lines = nil
	return lines
}

func assertRequests(t *testing.T, step string, l *requestLog, want []string) {
	t.Helper()
	if got := l.take(); !slices.Equal(got, want) {
		t.Errorf("%s sent\n%s\nwant\n%s", step, strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// refusedCheckoutRequests is the first n requests of a checkout whose token is refused:
// order.created, finalize, charge, release and order.failed. The identities come from the rows.
func refusedCheckoutRequests(t *testing.T, db *sql.DB, ctx context.Context, reservation uuid.UUID, n int) []string {
	t.Helper()
	var order, hold, organizer uuid.UUID
	var key string
	if err := db.QueryRowContext(ctx, `SELECT o.id, o.idempotency_key, r.hold_id, r.organizer_id
		FROM orders o JOIN reservations r ON r.id=o.reservation_id WHERE r.id=$1`, reservation).Scan(&order, &key, &hold, &organizer); err != nil {
		t.Fatal(err)
	}
	inventory := func(action string) string {
		return fmt.Sprintf("/internal/holds/%s/%s?organizer_id=%s", hold, action, organizer)
	}
	fact := func(typ string) string {
		id := uuid.NewSHA1(uuid.NameSpaceOID, []byte(order.String()+":"+typ))
		var at time.Time
		if err := db.QueryRowContext(ctx, `SELECT occurred_at FROM order_facts WHERE fact_id=$1`, id).Scan(&at); err != nil {
			t.Fatalf("%s is not recorded: %v", typ, err)
		}
		return factLine(id.String(), typ, organizer.String(), order.String(), at)
	}
	lines := []string{fact("order.created"), inventory("finalize"), chargeLine(key, organizer.String(), order.String()), inventory("release")}
	if n > len(lines) {
		lines = append(lines, fact("order.failed"))
	}
	return lines[:n]
}

func chargeLine(key, organizer, order string) string {
	return "/internal/charges " + key + " organizer=" + organizer + " order=" + order
}

func factLine(id, typ, organizer, order string, at time.Time) string {
	return "/internal/facts " + id + " " + typ + " organizer=" + organizer + " order=" + order + " " + at.UTC().Format(time.RFC3339Nano)
}

// factOrder is the order id in the payload of a submitted fact.
func factOrder(t *testing.T, r *http.Request) string {
	t.Helper()
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		t.Errorf("read fact: %v", err)
	}
	r.Body = io.NopCloser(bytes.NewReader(raw))
	var fact struct {
		Payload struct {
			OrderID string `json:"order_id"`
		} `json:"payload"`
	}
	if err := json.Unmarshal(raw, &fact); err != nil {
		t.Errorf("decode fact: %v", err)
	}
	return fact.Payload.OrderID
}

// checkoutAnswers replaces the default answers of tokenRefusalStubs. A nil field keeps the default.
type checkoutAnswers struct {
	charge, release, failed http.HandlerFunc
	// atCharge, atRelease and atFailed run when the charge, the release or order.failed arrives,
	// before the answer.
	atCharge, atRelease, atFailed func()
	requests                      *requestLog
}

// tokenRefusalStubs builds the payments stub that refuses every token with a code and the inventory
// stub that honours a release. After a 200 release, a finalize answers 409 "hold expired", as the
// real Inventory refuses a released claim (D12). An answer in `with` replaces the default one,
// and a replaced release does not count as a release that happened.
func tokenRefusalStubs(t *testing.T, with checkoutAnswers) (payments, inventory *countingStub) {
	t.Helper()
	at := func(hook func()) {
		if hook != nil {
			hook()
		}
	}
	payments = newCountingStub(t, func(c *countingStub, w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/internal/charges"):
			c.hit("charges")
			c.keepHeaders("charges", r)
			with.requests.add(chargeLine(r.Header.Get("Idempotency-Key"), bodyField(r, "organizer_id"), bodyField(r, "order_id")))
			at(with.atCharge)
			if with.charge != nil {
				with.charge(w, r)
				return
			}
			refuseWithACode(w, r)
			return
		case strings.HasSuffix(r.URL.Path, "/internal/facts"):
			typ := bodyField(r, "fact_type")
			c.hit("fact:" + typ)
			occurred, err := time.Parse(time.RFC3339Nano, bodyField(r, "occurred_at"))
			if err != nil {
				t.Errorf("%s has no usable occurred_at: %v", typ, err)
			}
			with.requests.add(factLine(bodyField(r, "fact_id"), typ, bodyField(r, "organizer_id"), factOrder(t, r), occurred))
			if typ == "order.failed" {
				at(with.atFailed)
				if with.failed != nil {
					with.failed(w, r)
					return
				}
			}
		default:
			with.requests.add(r.URL.RequestURI())
		}
		_, _ = w.Write([]byte(`{}`))
	})
	inventory = newCountingStub(t, func(c *countingStub, w http.ResponseWriter, r *http.Request) {
		c.hit("inventory")
		with.requests.add(r.URL.RequestURI())
		switch {
		case strings.HasSuffix(r.URL.Path, "/release"):
			c.hit("release")
			at(with.atRelease)
			if with.release != nil {
				with.release(w, r)
				return
			}
			c.hit("released")
		case strings.HasSuffix(r.URL.Path, "/confirm"):
			c.hit("confirm")
		case strings.HasSuffix(r.URL.Path, "/finalize") && c.count("released") > 0:
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"error":"hold expired"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	})
	return payments, inventory
}

// refusalState reads "order-status terminal-outcome reservation-status" of one checkout.
func refusalState(t *testing.T, db *sql.DB, ctx context.Context, reservation uuid.UUID) string {
	t.Helper()
	var state string
	if err := db.QueryRowContext(ctx, `SELECT concat_ws(' ', o.status, coalesce(o.terminal_outcome,'none'), r.status)
		FROM orders o JOIN reservations r ON r.id=o.reservation_id WHERE r.id=$1`, reservation).Scan(&state); err != nil {
		t.Errorf("read the order of reservation %s: %v", reservation, err)
	}
	return state
}

// tokenRefusalRoute is one route that reaches Service.Checkout: the public POST /orders and
// the partner POST /partners/orders.
type tokenRefusalRoute struct {
	name    string
	prepare func(t *testing.T, db *sql.DB, ctx context.Context) tokenRefusalCall
}

// tokenRefusalCall is one seeded reservation and the request that checks it out.
type tokenRefusalCall struct {
	reservation uuid.UUID
	post        func(h http.Handler, key string) *httptest.ResponseRecorder
}

func tokenRefusalRoutes() []tokenRefusalRoute {
	send := func(h http.Handler, path, body, key string, header map[string]string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Idempotency-Key", key)
		for k, v := range header {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	return []tokenRefusalRoute{
		{name: "POST /orders", prepare: func(t *testing.T, db *sql.DB, ctx context.Context) tokenRefusalCall {
			_, reservation := seedCheckoutable(t, db, ctx)
			body := fmt.Sprintf(`{"reservation_id":%q,"name":"Bad Token","email":"bad@example.test","payment_token":"pm_not_a_real_one"}`,
				reservation)
			return tokenRefusalCall{reservation: reservation, post: func(h http.Handler, key string) *httptest.ResponseRecorder {
				return send(h, "/orders", body, key, nil)
			}}
		}},
		{name: "POST /partners/orders", prepare: func(t *testing.T, db *sql.DB, ctx context.Context) tokenRefusalCall {
			t.Helper()
			orgID, resellerID := uuid.New(), uuid.New()
			channel := "reseller-token-refusal"
			snapshot := sampleCommissionSnapshot(channel, resellerID, 10000, "reseller:"+resellerID.String())
			reservation := seedPartnerReservationFixture(t, db, ctx, orgID, resellerID, &channel, nil, snapshot)
			cred, token, err := commercestore.EnrolResellerCredential(ctx, db, orgID, resellerID, channel, "token refusal")
			if err != nil {
				t.Fatalf("enrol reseller credential: %v", err)
			}
			t.Cleanup(func() { _, _ = db.Exec(`DELETE FROM reseller_credentials WHERE id=$1`, cred.ID) })
			body := fmt.Sprintf(`{"reservation_id":%q,"name":"Bad Token","email":"bad@example.test","payment_token":"pm_not_a_real_one"}`,
				reservation)
			return tokenRefusalCall{reservation: reservation, post: func(h http.Handler, key string) *httptest.ResponseRecorder {
				return send(h, "/partners/orders", body, key, map[string]string{partnerCredentialHeader: token})
			}}
		}},
	}
}

// The token is OPTIONAL, and only an upgrade needs it (TKT-301, ADR-069).
//
// The shared exchange helper supplies one to every request, which is convenient and hides
// exactly one regression: a handler that required a token for ALL exchanges would satisfy
// the entire pre-existing suite while contradicting both the OpenAPI declaration (the field
// is optional) and this ADR. These two post WITHOUT one.
//
// A downgrade refunds against the ORIGINAL charge by its idempotency key and an equal
// exchange moves no money, so neither has anything to charge and neither may be refused for
// lacking an instrument.
func TestOnlyAnUpgradeNeedsAnInstrument(t *testing.T) {
	for _, tc := range []struct {
		name string
		unit int64 // source is 2 × 1000 = 2000
	}{
		{name: "a downgrade refunds against the original charge", unit: 600},
		{name: "an equal exchange moves no money", unit: 1000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, ctx := exchangeAPIDB(t)
			f := seedExchangeSource(t, db, ctx, "no-instrument-"+uuid.NewString(), 2, 1000)
			policy := &stubPolicy{}
			policy.catalogUnit.Store(tc.unit)
			s := exchangeStackFor(t, db, f, policy)

			reqBody := fmt.Sprintf(`{"organizer_id":%q,"target_ticket_type_id":%q,
				"actor":"support@example.test","reason":"wrong ticket type"}`, f.organizer, f.targetType)
			req := httptest.NewRequest(http.MethodPost, "/internal/orders/"+f.order.String()+"/exchanges",
				strings.NewReader(reqBody))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-Internal-Token", s.token)
			req.Header.Set("Idempotency-Key", "no-instrument-1")
			rec := httptest.NewRecorder()
			s.handler.ServeHTTP(rec, req)

			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200: this exchange owes the buyer nothing, so it needs "+
					"no instrument. body=%s", rec.Code, rec.Body.String())
			}
			// And it never charged: the refund leg addresses the original payment, and an
			// equal exchange calls nobody.
			if got := s.payments.count("charge-submissions"); got != 0 {
				t.Fatalf("charge submissions = %d, want 0", got)
			}
			if n := countExchangeRows(t, ctx, db, f.organizer); n != 1 {
				t.Fatalf("order_exchanges rows = %d, want 1 — the exchange must have settled", n)
			}
		})
	}
}
