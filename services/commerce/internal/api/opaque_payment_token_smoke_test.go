//go:build smoke

package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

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
		_, _ = w.Write([]byte(`{"status":"captured","fact_id":"` + uuid.NewString() + `"}`))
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
// This is the other half of moving the judge. Commerce used to answer its own 400 before
// payments was asked; now payments answers, and its provider-neutral 400 has to survive the
// trip back. Left to fall through it did not: a 400 matched no arm in the outcome switch,
// reached the confirm call, and the request came back 202 `payment_unknown` — an order
// parked for a recovery runner to retry, over a token that will be just as invalid every
// time. A caller error dressed as an operational one, filling a recovery queue with work
// that can never succeed.
//
// TKT-651 adds the code and the order: Commerce releases the hold first and sends
// `code: invalid_payment_token` only after the release answered 200. The storefront retires
// its reserve key on that code, so the code must prove that no claim is left behind.
//
// Routed through Router(nil, true) on purpose: ADR-028's response validator rewrites a body
// whose `code` the contract does not declare to a 500, and a bare chi router would hide that.
//
// The partner route reaches the same executeCheckout (partner.go), so it gets the same
// answer (D8, R1-5). Its row authenticates with a real enrolled credential.
func TestAPaymentsTokenRefusalIsAnswered400NotParkedForRecovery(t *testing.T) {
	for _, route := range tokenRefusalRoutes() {
		t.Run(route.name, func(t *testing.T) {
			db, ctx := exchangeAPIDB(t)
			payments, inventory := tokenRefusalStubs(t, checkoutAnswers{})
			srv := newTestServer(db, http.DefaultClient, "", inventory.server.URL, payments.server.URL, "tok")
			handler := srv.Router(nil, true)
			call := route.prepare(t, db, ctx)

			key := "bad-" + uuid.NewString()
			rec := call.post(handler, key)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400: payments refused the token and the release answered "+
					"200, which is a permanent caller error — 202 payment_unknown would queue a "+
					"recovery retry that can never succeed. body=%s", rec.Code, rec.Body.String())
			}
			var resp struct {
				Error string `json:"error"`
				Code  string `json:"code"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
				t.Fatalf("decode 400 body %s: %v", rec.Body.String(), err)
			}
			if resp.Error != "invalid payment token" || resp.Code != "invalid_payment_token" {
				t.Fatalf("400 body = %s, want error=%q code=%q: the storefront retires its reserve "+
					"key on this exact code (TKT-651)", rec.Body.String(), "invalid payment token",
					"invalid_payment_token")
			}
			// And payments really was the one that decided, which is the whole point of TKT-301.
			if got := payments.count("charges"); got != 1 {
				t.Fatalf("payments received %d charge requests, want 1", got)
			}
			// The capacity comes back, and BEFORE the answer: the code promises the release.
			if got := inventory.count("release"); got != 1 {
				t.Fatalf("inventory releases = %d, want 1: a refused token must return the capacity", got)
			}
			// NOT "declined", and not any other terminal outcome. Every value the column admits
			// would be a lie here: `declined`/`timeout` are provider answers and no provider saw
			// this token; `not_attempted` means payments bound no charge, and payments binds
			// before it validates. The row stays `created` (residual: TKT-661).
			orderStatus, resStatus := tokenRefusalState(t, db, ctx, call.reservation)
			if orderStatus != "created" {
				t.Fatalf("order status = %q, want %q: a token the provider never saw must not be "+
					"recorded as a provider decision, and must not park the order as payment_unknown",
					orderStatus, "created")
			}
			if resStatus != "finalizing" {
				t.Fatalf("reservation status = %q, want %q", resStatus, "finalizing")
			}

			// THE SAME-KEY REPLAY IS REFUSED BY INVENTORY. The hold was released, and the real
			// Inventory refuses to finalize a released claim, so the stub answers the replay's
			// finalize with 409 (D12). Commerce must then answer 409 "hold expired" — not a
			// completed order behind the old key, and not a terminal status written now.
			rec2 := call.post(handler, key)
			var replay struct {
				Error string `json:"error"`
			}
			if err := json.Unmarshal(rec2.Body.Bytes(), &replay); err != nil {
				t.Fatalf("decode replay body %s: %v", rec2.Body.String(), err)
			}
			if rec2.Code != http.StatusConflict || replay.Error != "hold expired" {
				t.Fatalf("replay = %d %s, want 409 {\"error\":\"hold expired\"}: the released claim "+
					"cannot be finalized again", rec2.Code, rec2.Body.String())
			}
			if got := payments.count("charges"); got != 1 {
				t.Fatalf("payments received %d charge requests after the replay, want 1", got)
			}
			if got := inventory.count("release"); got != 1 {
				t.Fatalf("inventory releases = %d after the replay, want 1", got)
			}
			if got, _ := tokenRefusalState(t, db, ctx, call.reservation); got != "created" {
				t.Fatalf("order status after the replay = %q, want %q", got, "created")
			}
		})
	}
}

// A token refusal whose release FAILS is not answered 400 (TKT-651, COS-1).
//
// The coded 400 tells the storefront that no claim is left, and the storefront then retires
// its reserve key. If the release did not answer 200, a live claim can still exist, so
// Commerce answers 202 `release_pending` with the order id and no code, exactly like the
// 402/408 arm.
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
		{name: "partner release 500", route: partner, release: func(_ *testing.T, w http.ResponseWriter) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":"internal"}`))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, ctx := exchangeAPIDB(t)
			target := newRecordingServer(t, `{"status":"released"}`)
			payments, inventory := tokenRefusalStubs(t, checkoutAnswers{release: func(w http.ResponseWriter, r *http.Request) {
				if tc.redirect {
					http.Redirect(w, r, target.URL+r.URL.RequestURI(), http.StatusFound)
					return
				}
				tc.release(t, w)
			}})
			srv := newTestServer(db, http.DefaultClient, "", inventory.server.URL, payments.server.URL, "tok")
			handler := srv.Router(nil, true)
			call := tc.route.prepare(t, db, ctx)

			rec := call.post(handler, "release-fails-"+uuid.NewString())
			if got := target.received(); len(got) != 0 {
				t.Errorf("the redirect target received %d request(s), want 0", len(got))
			}
			if rec.Code != http.StatusAccepted {
				t.Fatalf("status = %d, want 202 release_pending: the release did not answer 200, so "+
					"a live claim can still exist and the coded 400 would retire the reserve key "+
					"too early. body=%s", rec.Code, rec.Body.String())
			}
			var body map[string]any
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatalf("decode 202 body %s: %v", rec.Body.String(), err)
			}
			var orderID string
			if err := db.QueryRowContext(ctx, `SELECT id::text FROM orders WHERE reservation_id=$1`, call.reservation).Scan(&orderID); err != nil {
				t.Fatal(err)
			}
			if body["status"] != "release_pending" || body["order_id"] != orderID {
				t.Fatalf("202 body = %s, want status=release_pending and order_id=%s", rec.Body.String(), orderID)
			}
			if _, hasCode := body["code"]; hasCode {
				t.Fatalf("202 body = %s carries a code: only a 200 release may send invalid_payment_token",
					rec.Body.String())
			}
			if got := payments.count("charges"); got != 1 {
				t.Fatalf("payments received %d charge requests, want 1", got)
			}
			if got := inventory.count("release"); got != 1 {
				t.Fatalf("inventory releases = %d, want 1", got)
			}
			orderStatus, resStatus := tokenRefusalState(t, db, ctx, call.reservation)
			if orderStatus != "created" || resStatus != "finalizing" {
				t.Fatalf("order/reservation status = %q/%q, want created/finalizing", orderStatus, resStatus)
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
			if order, res := tokenRefusalState(t, db, ctx, call.reservation); order != "created" || res != "finalizing" {
				t.Errorf("order/reservation status = %q/%q, want created/finalizing", order, res)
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
				cutAnswer(w, http.StatusOK, `{"status":"captured"}`)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, ctx := exchangeAPIDB(t)
			target := newRecordingServerAnswering(t, http.StatusBadRequest,
				`{"error":"invalid payment token","code":"invalid_payment_token"}`)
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
			if order, _ := tokenRefusalState(t, db, ctx, call.reservation); order != "payment_unknown" {
				t.Errorf("order status = %q, want payment_unknown", order)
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
	var orderID string
	if err := db.QueryRowContext(ctx, `SELECT id::text FROM orders WHERE reservation_id=$1`, reservation).Scan(&orderID); err != nil {
		t.Fatal(err)
	}
	if _, hasCode := body["code"]; rec.Code != http.StatusAccepted || body["status"] != status || body["order_id"] != orderID || hasCode {
		t.Errorf("checkout = %d %s, want 202 status=%s order_id=%s and no code", rec.Code, rec.Body.String(), status, orderID)
	}
}

// checkoutAnswers replaces the default answers of tokenRefusalStubs. A nil field keeps the default.
type checkoutAnswers struct {
	charge, release http.HandlerFunc
}

// tokenRefusalStubs builds the payments stub that refuses every token and the inventory stub
// that honours a release. After a 200 release, a finalize answers 409 "hold expired", as the
// real Inventory refuses a released claim (D12). An answer in `with` replaces the default one,
// and a replaced release does not count as a release that happened.
func tokenRefusalStubs(t *testing.T, with checkoutAnswers) (payments, inventory *countingStub) {
	t.Helper()
	payments = newCountingStub(t, func(c *countingStub, w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/internal/charges"):
			c.hit("charges")
			c.keepHeaders("charges", r)
			if with.charge != nil {
				with.charge(w, r)
				return
			}
			// Payments' own provider-neutral refusal, verbatim.
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"invalid payment token"}`))
			return
		case strings.HasSuffix(r.URL.Path, "/internal/facts"):
			c.hit("fact:" + bodyField(r, "fact_type"))
		}
		_, _ = w.Write([]byte(`{}`))
	})
	inventory = newCountingStub(t, func(c *countingStub, w http.ResponseWriter, r *http.Request) {
		c.hit("inventory")
		switch {
		case strings.HasSuffix(r.URL.Path, "/release"):
			c.hit("release")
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

// tokenRefusalState reads the order and reservation status of one checkout.
func tokenRefusalState(t *testing.T, db *sql.DB, ctx context.Context, reservation uuid.UUID) (order, res string) {
	t.Helper()
	if err := db.QueryRowContext(ctx, `SELECT status FROM orders WHERE reservation_id=$1`, reservation).Scan(&order); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRowContext(ctx, `SELECT status FROM reservations WHERE id=$1`, reservation).Scan(&res); err != nil {
		t.Fatal(err)
	}
	return order, res
}

// tokenRefusalRoute is one route that reaches executeCheckout: the public POST /orders and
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
