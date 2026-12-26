//go:build smoke

package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"ticketing/services/payments/internal/psp"
	"ticketing/services/payments/internal/store"
)

// TKT-298. Two halves of the status endpoint's confirmation contract, at the tier that
// decides them.
//
// COS2 — the status resolver's fail-closed guard still refuses a genuinely unconfirmed
// Captured answer. This ticket made the FAKE confirm its success token, so the guard must
// be shown still standing against a provider that does not: the risk in a fix like this is
// buying COS1 by making the guard unreachable rather than by making the simulator honest.
//
// COS4 — a refund-superseded status answer publishes the compensation's own stored
// confirmation, which it previously dropped on the floor.
//
// TIER (AGENTS.md). Both are asserted here, at the HTTP handler, because both COS name a
// STATUS CODE and a RESPONSE BODY, and `pspStatus` is where those are decided. `statusBody`
// is the response boundary; a store-level test would prove the row holds the figure and say
// nothing about whether the endpoint publishes it, which is the entire finding.

// statusDivergentPSP answers a status REPLAY with money that does not match the operation's
// durable request. It exists because divergentPSP shadows Authorize and Refund only, and
// the status resolver is a different sink with its own guard (api/psp.go).
type statusDivergentPSP struct {
	psp.PSP
	amount   int64
	currency string
	// absent reports NO confirmation — silence, which the guard must not read as assent.
	// This is the case the fake produced for `fake-ok` before this ticket, and the reason
	// the offline stack could never resolve its own success token.
	absent bool
}

func (d *statusDivergentPSP) Status(_ context.Context, req psp.StatusRequest) (psp.Result, error) {
	res := psp.Result{Outcome: psp.Captured, Captured: true, Authorized: true, ProviderRef: "pi_statusdivergent"}
	if d.absent {
		return res, nil
	}
	c := psp.ConfirmedMoney{Amount: req.Amount, Currency: req.Currency}
	if d.amount != 0 {
		c.Amount = d.amount
	}
	if d.currency != "" {
		c.Currency = d.currency
	}
	res.Confirmed = &c
	return res, nil
}

// seedUnresolvedCharge writes the row a crash between bind and complete leaves behind:
// BOUND, `status IS NULL`, no fact, carrying the durable request the status replay is
// resolved against. This is the precondition of the whole ticket and no fixture in the
// suite constructed it before — which is why the gap was invisible to the gate.
func seedUnresolvedCharge(t *testing.T, db *sql.DB, ctx context.Context, org uuid.UUID, key, token string, amount int64, currency string) {
	t.Helper()
	if _, err := db.ExecContext(ctx, `
		INSERT INTO payment_operations(organizer_id,idempotency_key,request_fingerprint,order_id,buyer_id,
		                               request_amount,request_currency,payment_method_ref)
		VALUES($1,$2,'fingerprint',$3,$4,$5,$6,$7)`,
		org, key, uuid.New(), uuid.New(), amount, currency, token); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = db.Exec(`DELETE FROM payment_compensations WHERE organizer_id=$1`, org)
		_, _ = db.Exec(`DELETE FROM payment_operations WHERE organizer_id=$1`, org)
	})
}

func statusRequest(t *testing.T, h http.Handler, org uuid.UUID, key string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet,
		"/internal/psp/status?organizer_id="+org.String()+"&idempotency_key="+key, nil)
	req.Header.Set("X-Internal-Token", refundCredential)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// COS1's unit-tier half: the OFFLINE stack resolves its own success token. The composed
// end-to-end proof (order does not park) is smoke/psp_recovery_test.go; this one pins the
// payments-side answer that proof depends on, at the handler that produces it.
//
// Before this ticket the fake answered Captured with no confirmation, the guard below
// refused it, and this returned 502 forever.
func TestStatusResolvesAnUnresolvedFakeOKCharge(t *testing.T) {
	db, ctx := refundDB(t)
	org, key := uuid.New(), "status-fakeok-"+uuid.NewString()
	const amount, currency = 5600, "EUR"
	seedUnresolvedCharge(t, db, ctx, org, key, "fake-ok", amount, currency)

	rec := statusRequest(t, refundServerWithPSP(t, db, psp.NewFake()), org, key)
	if rec.Code != http.StatusOK {
		t.Fatalf("an unresolved fake-ok charge must resolve, got %d %s: the offline stack "+
			"cannot status-resolve its own success token", rec.Code, rec.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("body is not JSON: %s", rec.Body.String())
	}
	if body["outcome"] != "captured" {
		t.Fatalf("outcome = %v, want captured: %s", body["outcome"], rec.Body.String())
	}
	// The evidence must be PUBLISHED, not merely accepted. Commerce reads only this
	// endpoint, so a 200 that dropped the figure would resolve the operation and still
	// leave the caller unable to see what the provider confirmed.
	if got := body["confirmed_captured_amount"]; got != float64(amount) {
		t.Fatalf("confirmed_captured_amount = %v, want %d: %s", got, amount, rec.Body.String())
	}
	if got := body["confirmed_currency"]; got != currency {
		t.Fatalf("confirmed_currency = %v, want %q: %s", got, currency, rec.Body.String())
	}
	// And it landed durably, so a later read answers from stored truth without replaying.
	var confAmt sql.NullInt64
	var confCur sql.NullString
	var state sql.NullString
	if err := db.QueryRowContext(ctx,
		`SELECT confirmed_captured_amount,confirmed_currency,provider_state FROM payment_operations
		 WHERE organizer_id=$1 AND idempotency_key=$2`, org, key).Scan(&confAmt, &confCur, &state); err != nil {
		t.Fatal(err)
	}
	if !confAmt.Valid || confAmt.Int64 != amount || confCur.String != currency {
		t.Fatalf("stored confirmation = (%v,%d,%q), want (true,%d,%q)",
			confAmt.Valid, confAmt.Int64, confCur.String, amount, currency)
	}
	if state.String != "captured" {
		t.Fatalf("provider_state = %q, want captured", state.String)
	}
}

// COS2. The guard is unchanged and must still refuse every way a provider can fail to
// confirm a capture. One case per predicate, each satisfying the others so it goes red only
// when its OWN comparison is removed — the same discipline the charge/refund divergence
// tests in provider_confirmation_smoke_test.go already follow.
func TestStatusStillFailsClosedOnAnUnconfirmedCapture(t *testing.T) {
	for _, tc := range []struct {
		name string
		psp  *statusDivergentPSP
	}{
		// ABSENT: silence is not assent. This is the case the fake used to produce, and it
		// is why the fix had to be in the fake rather than in the guard: had this ticket
		// exempted the offline provider instead, this case would now pass and the whole
		// fail-closed property would be gone for one implementation.
		{"no confirmation at all", &statusDivergentPSP{absent: true}},
		// AMOUNT: currency matches, so only the amount comparison can refuse this.
		{"a different amount", &statusDivergentPSP{amount: 5599}},
		// CURRENCY: amount matches, so only the currency comparison can refuse this.
		{"a different currency", &statusDivergentPSP{currency: "USD"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, ctx := refundDB(t)
			org, key := uuid.New(), "status-diverge-"+uuid.NewString()
			const amount, currency = 5600, "EUR"
			// A token the FAKE cannot resolve, so the answer under test can only come from
			// the stub. With `fake-ok` the embedded fake would answer first for any method
			// the stub failed to shadow, and the test would pass without the guard.
			seedUnresolvedCharge(t, db, ctx, org, key, "pm_divergent", amount, currency)

			rec := statusRequest(t, refundServerWithPSP(t, db, tc.psp), org, key)
			if rec.Code != http.StatusBadGateway {
				t.Fatalf("a Captured resolution the provider did not confirm must be refused 502, got %d %s",
					rec.Code, rec.Body.String())
			}
			// The refusal must leave the operation exactly as recoverable as it was
			// (ADR-016 §Dec3). A 502 that had already recorded the disputed figure would be
			// the defect with an error message on top — and the response code alone cannot
			// tell the two apart, which is why this re-reads the row.
			var status, confCur sql.NullString
			var confAmt sql.NullInt64
			if err := db.QueryRowContext(ctx,
				`SELECT status,confirmed_captured_amount,confirmed_currency FROM payment_operations
				 WHERE organizer_id=$1 AND idempotency_key=$2`, org, key).Scan(&status, &confAmt, &confCur); err != nil {
				t.Fatal(err)
			}
			if status.Valid {
				t.Fatalf("a refused resolution resolved the operation to %q; it must stay recoverable",
					status.String)
			}
			if confAmt.Valid || confCur.Valid {
				t.Fatalf("a refused resolution recorded confirmed money (%d,%q)", confAmt.Int64, confCur.String)
			}
		})
	}
}

// COS4. A completed whole-refund compensation supersedes the operation's terminal status,
// and that answer must carry the REFUND's stored confirmation — what the provider said it
// returned — rather than nil.
//
// The seeded figures deliberately differ from the operation's captured amount. Seeding them
// equal would make the assertion pass against a handler that published the OPERATION's
// confirmation instead, which is a different value that happens to coincide.
func TestRefundSupersededStatusPublishesTheStoredRefundConfirmation(t *testing.T) {
	db, ctx := refundDB(t)
	org, key := uuid.New(), "status-refunded-"+uuid.NewString()
	const captured, refunded, currency = 5600, 4200, "EUR"

	seedUnresolvedCharge(t, db, ctx, org, key, "fake-ok", captured, currency)
	if _, err := db.ExecContext(ctx, `
		UPDATE payment_operations SET status='captured',fact_id=$3,provider_state='captured',
		    authorized_amount=$4,captured_amount=$4,confirmed_captured_amount=$4,confirmed_currency=$5,
		    provider_state_at=now()
		WHERE organizer_id=$1 AND idempotency_key=$2`,
		org, key, uuid.New(), int64(captured), currency); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `
		INSERT INTO payment_compensations(organizer_id,source_idempotency_key,kind,provider_idempotency_key,
		                                  status,provider_ref,fact_id,amount,currency,completed_at,
		                                  confirmed_amount,confirmed_currency)
		VALUES($1,$2,'refund',$3,'refunded','re_test',$4,$5,$6,now(),$7,$6)`,
		org, key, "provkey-"+key, uuid.New(), int64(captured), currency, int64(refunded)); err != nil {
		t.Fatal(err)
	}

	rec := statusRequest(t, refundServerWithPSP(t, db, psp.NewFake()), org, key)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d %s, want 200", rec.Code, rec.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("body is not JSON: %s", rec.Body.String())
	}
	if body["outcome"] != "refunded" {
		t.Fatalf("outcome = %v, want refunded: %s", body["outcome"], rec.Body.String())
	}
	// Under confirmed_REFUNDED_amount, not confirmed_captured_amount (ai-review [medium]).
	// The two confirm opposite movements, and the schema defines the capture field as what
	// the provider reported CAPTURING — publishing a refund's figure there would hand a
	// reconciliation consumer refund evidence under a capture-evidence name with nothing in
	// the payload to tell them apart.
	if got := body["confirmed_refunded_amount"]; got != float64(refunded) {
		t.Fatalf("confirmed_refunded_amount = %v, want the REFUND's stored %d: %s",
			got, refunded, rec.Body.String())
	}
	if _, present := body["confirmed_captured_amount"]; present {
		t.Fatalf("a refunded answer must NOT publish a capture confirmation (the capture was "+
			"reversed, and %d is not what the provider captured): %s", captured, rec.Body.String())
	}
	if got := body["confirmed_currency"]; got != currency {
		t.Fatalf("confirmed_currency = %v, want %q: %s", got, currency, rec.Body.String())
	}
}

// The legacy half of COS4 (ai-review [medium]): a whole-refund compensation completed BEFORE
// payments migration 0006 carries no confirmation and never can. Its superseding answer must
// omit the key entirely rather than publish a zero — `confirmed_refunded_amount: 0` reads as
// "the provider confirmed returning nothing", which is a claim about money, not an absence.
//
// This is the case the nil-check in confirmedCompensation exists for, and without a test the
// check is an untested guarantee.
func TestRefundSupersededStatusOmitsAMissingLegacyConfirmation(t *testing.T) {
	db, ctx := refundDB(t)
	org, key := uuid.New(), "status-refunded-legacy-"+uuid.NewString()
	const captured, currency = 5600, "EUR"

	seedUnresolvedCharge(t, db, ctx, org, key, "fake-ok", captured, currency)
	if _, err := db.ExecContext(ctx, `
		UPDATE payment_operations SET status='captured',fact_id=$3,provider_state='captured',
		    authorized_amount=$4,captured_amount=$4,provider_state_at=now()
		WHERE organizer_id=$1 AND idempotency_key=$2`,
		org, key, uuid.New(), int64(captured)); err != nil {
		t.Fatal(err)
	}
	// Completed, with confirmed_amount/confirmed_currency left NULL: the pre-0006 shape.
	if _, err := db.ExecContext(ctx, `
		INSERT INTO payment_compensations(organizer_id,source_idempotency_key,kind,provider_idempotency_key,
		                                  status,provider_ref,fact_id,amount,currency,completed_at)
		VALUES($1,$2,'refund',$3,'refunded','re_legacy',$4,$5,$6,now())`,
		org, key, "provkey-"+key, uuid.New(), int64(captured), currency); err != nil {
		t.Fatal(err)
	}

	rec := statusRequest(t, refundServerWithPSP(t, db, psp.NewFake()), org, key)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d %s, want 200", rec.Code, rec.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("body is not JSON: %s", rec.Body.String())
	}
	if body["outcome"] != "refunded" {
		t.Fatalf("outcome = %v, want refunded: %s", body["outcome"], rec.Body.String())
	}
	if _, present := body["confirmed_refunded_amount"]; present {
		t.Fatalf("a legacy refund has no confirmation and must publish none, got %s", rec.Body.String())
	}
	if _, present := body["confirmed_currency"]; present {
		t.Fatalf("a legacy refund must publish no confirmed currency, got %s", rec.Body.String())
	}
}

// The other half of COS4, and it is not decoration: a void moves no money, so its
// superseding answer must publish NO confirmation. CompleteCompensation refuses a
// confirmation on a void, so the column is guaranteed NULL — publishing one would report a
// value the store forbids writing, and `confirmed_captured_amount: 0` would read as
// "the provider confirmed zero" rather than "nothing was confirmed".
func TestVoidSupersededStatusPublishesNoConfirmation(t *testing.T) {
	db, ctx := refundDB(t)
	org, key := uuid.New(), "status-voided-"+uuid.NewString()
	const amount, currency = 5600, "EUR"

	seedUnresolvedCharge(t, db, ctx, org, key, "fake-auth-hold", amount, currency)
	if _, err := db.ExecContext(ctx, `
		INSERT INTO payment_compensations(organizer_id,source_idempotency_key,kind,provider_idempotency_key,
		                                  status,provider_ref,fact_id,amount,currency,completed_at)
		VALUES($1,$2,'void',$3,'voided','',$4,$5,$6,now())`,
		org, key, "provkey-"+key, uuid.New(), int64(amount), currency); err != nil {
		t.Fatal(err)
	}

	rec := statusRequest(t, refundServerWithPSP(t, db, psp.NewFake()), org, key)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d %s, want 200", rec.Code, rec.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("body is not JSON: %s", rec.Body.String())
	}
	if body["outcome"] != "voided" {
		t.Fatalf("outcome = %v, want voided: %s", body["outcome"], rec.Body.String())
	}
	if _, present := body["confirmed_captured_amount"]; present {
		t.Fatalf("a void must publish no confirmation, got %s", rec.Body.String())
	}
	if _, present := body["confirmed_currency"]; present {
		t.Fatalf("a void must publish no confirmed currency, got %s", rec.Body.String())
	}
}

// statusCountingPSP counts the status calls that reach the provider.
type statusCountingPSP struct {
	psp.PSP
	statuses int
}

func (p *statusCountingPSP) Status(ctx context.Context, req psp.StatusRequest) (psp.Result, error) {
	p.statuses++
	return p.PSP.Status(ctx, req)
}

// A refused token is resolved in the record of the operation (TKT-661), so both reads answer from it.
// The provider must not decide the status of an operation that Payments already closed.
func TestARefusedOperationAnswersFromTheRecord(t *testing.T) {
	db, _ := refundDB(t)
	provider := &statusCountingPSP{PSP: psp.NewFake()}
	h := refundServerWithPSP(t, db, provider)
	c := newRefusedCharge()
	assertTokenRefusal(t, "charge", postCharge(t, h, c.key, c.body))

	res := statusRequest(t, h, c.org, c.key)
	if provider.statuses != 0 {
		t.Errorf("provider Status calls = %d, want 0", provider.statuses)
	}
	wantStatus := map[string]any{"outcome": "invalid_instrument", "terminal_no_side_effect": true, "captured": false, "authorized": false,
		"authorized_amount": float64(0), "captured_amount": float64(0), "currency": "EUR"}
	if got := decodeEvidence(t, res); res.Code != http.StatusOK || !maps.Equal(got, wantStatus) {
		t.Errorf("provider status = %d %v, want 200 %v", res.Code, got, wantStatus)
	}

	res = getEvidence(t, h, operationPath(c.org, c.key), refundCredential)
	got := decodeEvidence(t, res)
	if at, _ := got["occurred_at"].(string); at == "" {
		t.Errorf("operation %v has no occurred_at", got)
	}
	delete(got, "occurred_at")
	wantOperation := map[string]any{"resolved": true, "status": "invalid_instrument", "fact_id": c.fact.String()}
	if res.Code != http.StatusOK || !maps.Equal(got, wantOperation) {
		t.Errorf("operation = %d %v, want 200 %v and no other member", res.Code, got, wantOperation)
	}
}

// lostStatusPSP loses the answer of each status call: the provider can have received the create.
type lostStatusPSP struct{ psp.PSP }

func (lostStatusPSP) Status(context.Context, psp.StatusRequest) (psp.Result, error) {
	return psp.Result{Outcome: psp.Unknown}, errors.New("no answer")
}

// operationRow is the complete row, so a test can show that nothing in it changed.
func operationRow(t *testing.T, db *sql.DB, ctx context.Context, org uuid.UUID, key string) string {
	t.Helper()
	var row string
	if err := db.QueryRowContext(ctx, `SELECT to_jsonb(o)::text FROM payment_operations o WHERE organizer_id=$1 AND idempotency_key=$2`, org, key).Scan(&row); err != nil {
		t.Fatal(err)
	}
	return row
}

// Without a provider reference, a status call sends the create again (ADR-032). So it is an attempt:
// a refusal that arrives after it proves nothing about what that create did, also when the answer of
// the status call was lost.
func TestAStatusCallDuringAChargeStopsTheRefusal(t *testing.T) {
	db, ctx := refundDB(t)
	c := newRefusedCharge()
	var h http.Handler
	h = refundServerWithPSP(t, db, &refusingPSP{PSP: lostStatusPSP{}, during: func() {
		if res := statusRequest(t, h, c.org, c.key); res.Code != http.StatusBadGateway {
			t.Errorf("status call = %d %s, want 502", res.Code, res.Body.String())
		}
	}})

	logs := captureLog(t)
	assertInternalError(t, "charge", postCharge(t, h, c.key, c.body), "payment provider error")
	c.assertRecord(t, db, ctx, "NULL", uuid.Nil, 0)
	c.assertWarning(t, logs)
}

// requestBehindALock sends a request while a transaction holds the operation, and calls finish when that
// request waits for the row. It reports whether the request waited.
func requestBehindALock(t *testing.T, db *sql.DB, ctx context.Context, send func() *httptest.ResponseRecorder,
	hold, finish func(*sql.Tx) error) (*httptest.ResponseRecorder, bool) {
	t.Helper()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := hold(tx); err != nil {
		t.Fatal(err)
	}
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- send() }()
	(&proofFixture{db: db, ctx: ctx}).waitForLockWaiters(t, 1, done)
	waited := len(done) == 0
	if err := finish(tx); err != nil {
		t.Fatal(err)
	}
	return <-done, waited
}

// statusBehindALock is requestBehindALock for a status request.
func statusBehindALock(t *testing.T, db *sql.DB, ctx context.Context, h http.Handler, org uuid.UUID, key string,
	hold, finish func(*sql.Tx) error) (*httptest.ResponseRecorder, bool) {
	t.Helper()
	return requestBehindALock(t, db, ctx, func() *httptest.ResponseRecorder { return statusRequest(t, h, org, key) }, hold, finish)
}

// The operation is resolved while the status call waits to mark it. The call then answers from the
// records, in the same order as a call that finds them at once, and the provider gets no request.
func TestARefusalBeforeTheMarkStopsTheStatusCall(t *testing.T) {
	const captured, refunded = 5600, 4200
	for _, tc := range []struct {
		name    string
		resolve []string // each statement gets the organizer and the key
		want    map[string]any
	}{
		{"refused", []string{
			`UPDATE payment_operations SET status='invalid_instrument',fact_id=gen_random_uuid() WHERE organizer_id=$1 AND idempotency_key=$2`,
		}, map[string]any{"outcome": "invalid_instrument", "terminal_no_side_effect": true, "captured": false, "authorized": false,
			"authorized_amount": float64(0), "captured_amount": float64(0), "currency": "EUR"}},
		{"captured and refunded", []string{
			`UPDATE payment_operations SET status='captured',fact_id=gen_random_uuid(),provider_state='captured',authorized_amount=5600,captured_amount=5600,
			 confirmed_captured_amount=5600,confirmed_currency='EUR',provider_state_at=now() WHERE organizer_id=$1 AND idempotency_key=$2`,
			`INSERT INTO payment_compensations(organizer_id,source_idempotency_key,kind,provider_idempotency_key,status,provider_ref,fact_id,
			 amount,currency,completed_at,confirmed_amount,confirmed_currency)
			 VALUES($1,$2,'refund','provkey-'||$2,'refunded','re_test',gen_random_uuid(),5600,'EUR',now(),4200,'EUR')`,
		}, map[string]any{"outcome": "refunded", "terminal_no_side_effect": false, "captured": false, "authorized": false,
			"authorized_amount": float64(0), "captured_amount": float64(0), "currency": "EUR",
			"confirmed_refunded_amount": float64(refunded), "confirmed_currency": "EUR"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, ctx := refundDB(t)
			provider := &statusCountingPSP{PSP: psp.NewFake()}
			h := refundServerWithPSP(t, db, provider)
			org, key := uuid.New(), "status-missed-mark-"+uuid.NewString()
			seedUnresolvedCharge(t, db, ctx, org, key, "fake-ok", captured, "EUR")

			var resolved string
			res, _ := statusBehindALock(t, db, ctx, h, org, key, func(tx *sql.Tx) error {
				for _, statement := range tc.resolve {
					if _, err := tx.ExecContext(ctx, statement, org, key); err != nil {
						return err
					}
				}
				return tx.QueryRowContext(ctx, `SELECT to_jsonb(o)::text FROM payment_operations o WHERE organizer_id=$1 AND idempotency_key=$2`, org, key).Scan(&resolved)
			}, (*sql.Tx).Commit)

			if provider.statuses != 0 {
				t.Errorf("provider Status calls = %d, want 0", provider.statuses)
			}
			got := decodeEvidence(t, res)
			if res.Code != http.StatusOK || !maps.Equal(got, tc.want) {
				t.Errorf("status = %d %v, want 200 %v", res.Code, got, tc.want)
			}
			if row := operationRow(t, db, ctx, org, key); row != resolved {
				t.Errorf("operation = %s, want %s", row, resolved)
			}
		})
	}
}

// assertStatusStops requires the exact answer of a status call that sends nothing and changes nothing.
func assertStatusStops(t *testing.T, db *sql.DB, ctx context.Context, provider *statusCountingPSP, org uuid.UUID, key, message string) {
	t.Helper()
	before := operationRow(t, db, ctx, org, key)
	assertInternalError(t, "status call", statusRequest(t, refundServerWithPSP(t, db, provider), org, key), message)
	if provider.statuses != 0 {
		t.Errorf("provider Status calls = %d, want 0", provider.statuses)
	}
	if after := operationRow(t, db, ctx, org, key); after != before {
		t.Errorf("operation = %s, want %s", after, before)
	}
}

// Without its mark, a status call could send a create that a later refusal does not know of.
func TestAFailedMarkStopsTheStatusCall(t *testing.T) {
	db, ctx := refundDB(t)
	org, key := uuid.New(), "status-failed-mark-"+uuid.NewString()
	seedUnresolvedCharge(t, db, ctx, org, key, "fake-ok", 5600, "EUR")
	t.Cleanup(func() { _, _ = db.Exec(`DROP FUNCTION IF EXISTS refuse_update() CASCADE`) })
	if _, err := db.ExecContext(ctx, `
		CREATE FUNCTION refuse_update() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'refused by the test'; END $$;
		CREATE TRIGGER refuse_update BEFORE UPDATE ON payment_operations FOR EACH ROW
		WHEN (OLD.organizer_id='`+org.String()+`') EXECUTE FUNCTION refuse_update()`); err != nil {
		t.Fatal(err)
	}
	assertStatusStops(t, db, ctx, &statusCountingPSP{PSP: psp.NewFake()}, org, key, "lookup operation")
}

// A status that this build does not know, for example after a rollback, is a result: the operation
// gets no mark, so the provider gets no request.
func TestAStatusCallOnAnUnknownStatusStopsBeforeTheProvider(t *testing.T) {
	db, ctx := refundDB(t)
	org, key := uuid.New(), "status-unknown-"+uuid.NewString()
	seedUnresolvedCharge(t, db, ctx, org, key, "fake-ok", 5600, "EUR")
	if _, err := db.ExecContext(ctx, `UPDATE payment_operations SET status='a_later_status',fact_id=gen_random_uuid() WHERE organizer_id=$1 AND idempotency_key=$2`, org, key); err != nil {
		t.Fatal(err)
	}
	assertStatusStops(t, db, ctx, &statusCountingPSP{PSP: psp.NewFake()}, org, key, "provider evidence inconsistent")
}

// The mark can wait for a row lock. The replay deadline is checked after it, so a call that waited
// past the deadline sends nothing.
func TestAStatusCallThatWaitsPastTheDeadlineSendsNothing(t *testing.T) {
	const retention = time.Hour
	db, ctx := refundDB(t)
	ring, err := store.NewKeyring("refund-key", []byte("payments-refund-leg-key-0123456"), "")
	if err != nil {
		t.Fatal(err)
	}
	provider := &statusCountingPSP{PSP: psp.NewFake()}
	h := New(ServerConfig{Journal: store.New(db, ring), Credential: refundCredential, Provider: provider, StatusReplayRetention: retention}).Router(nil, true)
	org, key := uuid.New(), "status-deadline-"+uuid.NewString()
	seedUnresolvedCharge(t, db, ctx, org, key, "fake-ok", 5600, "EUR")
	var occurredAt time.Time
	if err := db.QueryRowContext(ctx, `UPDATE payment_operations SET occurred_at=now()-interval '1 hour'+interval '2 seconds'
		WHERE organizer_id=$1 AND idempotency_key=$2 RETURNING occurred_at`, org, key).Scan(&occurredAt); err != nil {
		t.Fatal(err)
	}
	deadline := occurredAt.Add(retention)

	res, waited := statusBehindALock(t, db, ctx, h, org, key, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `SELECT 1 FROM payment_operations WHERE organizer_id=$1 AND idempotency_key=$2 FOR UPDATE`, org, key)
		return err
	}, func(tx *sql.Tx) error {
		if !time.Now().Before(deadline) {
			t.Errorf("the request reached the lock only after the deadline")
		}
		time.Sleep(time.Until(deadline) + 50*time.Millisecond)
		return tx.Rollback()
	})
	if !waited {
		t.Error("the status call did not wait for the operation")
	}
	if provider.statuses != 0 {
		t.Errorf("provider Status calls = %d, want 0", provider.statuses)
	}
	if got := decodeEvidence(t, res); res.Code != http.StatusConflict || !maps.Equal(got, map[string]any{"error": "status replay window expired; manual reconciliation required"}) {
		t.Errorf("status = %d %v, want 409 and the expired window", res.Code, got)
	}
}

// Recovery can poll an order just before its buyer repeats the checkout. The mark must not look like
// a charge in progress.
func TestAStatusCallDoesNotDelayTheNextCharge(t *testing.T) {
	db, ctx := refundDB(t)
	h := refundServerWithPSP(t, db, lostStatusPSP{&failingOncePSP{PSP: psp.NewFake()}})
	c := newRefusedCharge()
	body := strings.Replace(c.body, "not-a-token", "fake-ok", 1)

	assertInternalError(t, "first attempt", postCharge(t, h, c.key, body), "payment provider error")
	c.expireLease(t, db, ctx)
	if res := statusRequest(t, h, c.org, c.key); res.Code != http.StatusBadGateway {
		t.Fatalf("status call = %d %s, want 502", res.Code, res.Body.String())
	}
	if res := postCharge(t, h, c.key, body); res.Code != http.StatusOK {
		t.Errorf("status = %d, want 200: %s", res.Code, res.Body.String())
	}
}

// refundServerWithPSP wires the real store and router against an arbitrary PSP, mirroring
// divergentChargeServer's shape. The provided PSP is used as-is: a stub that shadows only
// some methods must embed psp.PSP itself and be given a delegate by its own test.
func refundServerWithPSP(t *testing.T, db *sql.DB, p psp.PSP) http.Handler {
	t.Helper()
	ring, err := store.NewKeyring("refund-key", []byte("payments-refund-leg-key-0123456"), "")
	if err != nil {
		t.Fatal(err)
	}
	return newTestServerWithPSP(store.New(db, ring), refundCredential, p).Router(nil, true)
}
