//go:build smoke

package api

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"

	"ticketing/services/payments/internal/psp"
	"ticketing/services/payments/internal/store"
)

// TKT-217, found by adversarial review: the settlement plan was validated AFTER
// the provider had already taken the money. An internal caller sending a charge
// with a missing or unusable plan got an error back while the PSP had captured,
// leaving no payment.captured fact and no ledger — the deferred triggers cannot
// repair that, because they only govern journal commits, not the outside world.
//
// The assertion that matters is not the status code. It is that the provider was
// never called.

func (c *countingPSP) Authorize(ctx context.Context, req psp.AuthorizeRequest) (psp.Result, error) {
	c.mu.Lock()
	c.authorizes++
	c.mu.Unlock()
	return c.PSP.Authorize(ctx, req)
}

func (c *countingPSP) authorizeCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.authorizes
}

func chargeServer(t *testing.T) (http.Handler, *countingPSP) {
	t.Helper()
	db, _ := refundDB(t)
	ring, err := store.NewKeyring("refund-key", []byte("payments-refund-leg-key-0123456"), "")
	if err != nil {
		t.Fatal(err)
	}
	provider := &countingPSP{PSP: psp.NewFake()}
	return newTestServerWithPSP(store.New(db, ring), refundCredential, provider).Router(nil, true), provider
}

func postCharge(t *testing.T, h http.Handler, key, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/internal/charges", bytes.NewBufferString(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Internal-Token", refundCredential)
	req.Header.Set("Idempotency-Key", key)
	res := httptest.NewRecorder()
	h.ServeHTTP(res, req)
	return res
}

func TestAPlanlessChargeNeverReachesTheProvider(t *testing.T) {
	h, provider := chargeServer(t)
	org := uuid.New()
	body := `{"organizer_id":"` + org.String() + `","order_id":"` + uuid.New().String() +
		`","buyer_id":"` + uuid.New().String() +
		`","amount":5600,"currency":"EUR","payment_token":"fake-ok"}`

	res := postCharge(t, h, "planless-"+org.String(), body)
	if res.Code != http.StatusBadRequest {
		t.Errorf("status=%d body=%s, want 400", res.Code, res.Body.String())
	}
	if n := provider.authorizeCount(); n != 0 {
		t.Fatalf("provider called %d time(s) for a charge that cannot be settled — money "+
			"moved that the ledger can never account for", n)
	}
}

// The same guarantee for a plan that is present but cannot be built into a
// balanced ledger. A payout misconfiguration must not cost the buyer a capture
// that the system then refuses to record.
func TestAnUnusableSettlementPlanNeverReachesTheProvider(t *testing.T) {
	h, provider := chargeServer(t)
	org := uuid.New()
	// Shares that do not total 10000 bps: the allocator refuses, so no balanced
	// ledger exists for this charge.
	body := `{"organizer_id":"` + org.String() + `","order_id":"` + uuid.New().String() +
		`","buyer_id":"` + uuid.New().String() +
		`","amount":5600,"currency":"EUR","payment_token":"fake-ok","settlement":{` +
		`"face_value":5000,"passed_on":600,"absorbed":0,"total_amount":5600,"currency":"EUR","fees":[{"fee_code":"booking","incidence":"passed_on",` +
		`"amount":600,"currency":"EUR","parts":[{"payee_id":"` + uuid.New().String() +
		`","kind":"venue","display_name":"The venue","share_bps":4000}]}]}}`

	res := postCharge(t, h, "unusable-"+org.String(), body)
	if res.Code != http.StatusInternalServerError {
		t.Errorf("status=%d body=%s, want 500", res.Code, res.Body.String())
	}
	if n := provider.authorizeCount(); n != 0 {
		t.Fatalf("provider called %d time(s) for an unusable plan", n)
	}
}

// Second review pass, and a defect the FIRST pass's fix created: moving plan
// validation ahead of the provider left it behind BindOperation. A charge that
// cannot be settled then persisted a pending operation before failing — and a
// pending operation is not inert. Commerce's recovery path treats one as
// payment-unknown and resolves it against the provider, so an operation that
// never had a usable ledger could be confirmed as captured.
//
// Asserting "the provider was not called" was too weak to see this. The state
// that matters is the durable one.
func TestAnUnsettleableChargeLeavesNoOperationBehind(t *testing.T) {
	h, provider := chargeServer(t)
	db, ctx := refundDB(t)
	org := uuid.New()
	key := "no-operation-" + org.String()
	// The UNUSABLE plan, not the absent one. A plan-less charge is now refused by
	// the contract validator before the handler runs, so it proves nothing about
	// the handler's own ordering. A well-formed plan that cannot be allocated is
	// the case that actually reaches BindOperation.
	body := `{"organizer_id":"` + org.String() + `","order_id":"` + uuid.New().String() +
		`","buyer_id":"` + uuid.New().String() +
		`","amount":5600,"currency":"EUR","payment_token":"fake-ok","settlement":{` +
		`"face_value":5000,"passed_on":600,"absorbed":0,"total_amount":5600,"currency":"EUR",` +
		`"fees":[{"fee_code":"booking","incidence":"passed_on","amount":600,"currency":"EUR",` +
		`"parts":[{"payee_id":"` + uuid.New().String() +
		`","kind":"venue","display_name":"The venue","share_bps":4000}]}]}}`

	if res := postCharge(t, h, key, body); res.Code != http.StatusInternalServerError {
		t.Fatalf("status=%d body=%s, want 500", res.Code, res.Body.String())
	}
	if n := provider.authorizeCount(); n != 0 {
		t.Errorf("provider called %d time(s)", n)
	}
	var operations int
	if err := db.QueryRowContext(ctx,
		`SELECT count(*) FROM payment_operations WHERE organizer_id=$1 AND idempotency_key=$2`,
		org, key).Scan(&operations); err != nil {
		t.Fatal(err)
	}
	// Positive control. Without it this query could be observing nothing at all —
	// a wrong table, a wrong column, a scope that matches no row — and would read
	// as "no operation survived" no matter what the handler did.
	var settleable int
	good := `{"organizer_id":"` + org.String() + `","order_id":"` + uuid.New().String() +
		`","buyer_id":"` + uuid.New().String() +
		`","amount":5600,"currency":"EUR","payment_token":"fake-ok",` + feeFreePlan(5600) + `}`
	goodKey := "control-" + org.String()
	if res := postCharge(t, h, goodKey, good); res.Code != http.StatusOK {
		t.Fatalf("control charge: status=%d body=%s", res.Code, res.Body.String())
	}
	if err := db.QueryRowContext(ctx,
		`SELECT count(*) FROM payment_operations WHERE organizer_id=$1 AND idempotency_key=$2`,
		org, goodKey).Scan(&settleable); err != nil {
		t.Fatal(err)
	}
	if settleable != 1 {
		t.Fatalf("the control charge left %d operation(s), want 1 — this query cannot see "+
			"what it claims to be checking", settleable)
	}
	if operations != 0 {
		t.Fatalf("%d payment operation(s) survive a charge that can never be settled — "+
			"recovery can resolve a pending operation against the provider, so this one is "+
			"a capture waiting to happen with no ledger to record it", operations)
	}
}

// TKT-285 (D9, COS2). A zero-amount charge is refused at the boundary, before it can bind an
// operation: payments used to admit it, bind, call the provider and only then refuse the
// result, which left a bound operation that nothing could ever resolve.
//
// The charge is otherwise VALID — a settlement plan that balances at zero, a token the fake
// accepts — so a 400 here is the amount's doing and not the plan's. The positive control
// (amount 1) proves the same body shape goes through, which is what makes the refusal about the
// amount rather than about a fixture the validator dislikes.
func TestAZeroAmountChargeIsRefusedAndLeavesNothingBehind(t *testing.T) {
	h, provider := chargeServer(t)
	db, ctx := refundDB(t)
	org := uuid.New()
	order, buyer := uuid.New().String(), uuid.New().String()
	bodyFor := func(amount int64) string {
		return `{"organizer_id":"` + org.String() + `","order_id":"` + order + `","buyer_id":"` + buyer +
			`","amount":` + fmt.Sprint(amount) + `,"currency":"EUR","payment_token":"fake-ok",` + feeFreePlan(amount) + `}`
	}
	operations := func(key string) int {
		var n int
		if err := db.QueryRowContext(ctx,
			`SELECT count(*) FROM payment_operations WHERE organizer_id=$1 AND idempotency_key=$2`,
			org, key).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	zeroKey := "zero-" + org.String()
	if res := postCharge(t, h, zeroKey, bodyFor(0)); res.Code != http.StatusBadRequest {
		t.Fatalf("zero charge: status=%d body=%s, want 400", res.Code, res.Body.String())
	}
	if n := provider.authorizeCount(); n != 0 {
		t.Errorf("provider called %d time(s) for a zero charge", n)
	}
	if n := operations(zeroKey); n != 0 {
		t.Errorf("%d payment operation(s) survive a refused zero charge", n)
	}

	// The journal, re-read: a refused zero charge appended nothing for this order. (A refusal
	// before the bind also left no row before this change, so this guards the journal rather than
	// distinguishing the fix.)
	var journalRows int
	if err := db.QueryRowContext(ctx,
		`SELECT count(*) FROM journal_entries WHERE organizer_id=$1 AND payload->>'order_id'=$2`,
		org, order).Scan(&journalRows); err != nil {
		t.Fatal(err)
	}
	if journalRows != 0 {
		t.Errorf("the journal holds %d row(s) for the order of a refused zero charge", journalRows)
	}

	oneKey := "one-" + org.String()
	if res := postCharge(t, h, oneKey, bodyFor(1)); res.Code != http.StatusOK {
		t.Fatalf("control charge of 1: status=%d body=%s, want 200", res.Code, res.Body.String())
	}
	if n := operations(oneKey); n != 1 {
		t.Fatalf("the control charge left %d operation(s), want 1 — this query cannot see what it claims to check", n)
	}
}

// A settlement plan that attributes the whole capture to the organizer and owes
// nobody a fee. Enough to make a charge settleable without involving payees.
func feeFreePlan(amount int64) string {
	return fmt.Sprintf(`"settlement":{"face_value":%d,"passed_on":0,"absorbed":0,`+
		`"total_amount":%d,"currency":"EUR","fees":[]}`, amount, amount)
}

// And the reused-key 409 must survive the same reordering: a different request
// under an existing key is a conflict whatever its plan looks like.
func TestAReusedKeyWithADifferentRequestStillConflicts(t *testing.T) {
	h, _ := chargeServer(t)
	org := uuid.New()
	key := "conflict-" + org.String()
	buyer := uuid.New().String()
	first := `{"organizer_id":"` + org.String() + `","order_id":"` + uuid.New().String() +
		`","buyer_id":"` + buyer + `","amount":5600,"currency":"EUR","payment_token":"fake-ok",` +
		feeFreePlan(5600) + `}`
	if res := postCharge(t, h, key, first); res.Code != http.StatusOK {
		t.Fatalf("first charge: status=%d body=%s", res.Code, res.Body.String())
	}
	// Different order and amount, same key, and a plan that cannot be allocated.
	other := `{"organizer_id":"` + org.String() + `","order_id":"` + uuid.New().String() +
		`","buyer_id":"` + buyer + `","amount":9900,"currency":"EUR","payment_token":"fake-ok",` +
		`"settlement":{"face_value":9000,"passed_on":900,"absorbed":0,"total_amount":9900,` +
		`"currency":"EUR","fees":[{"fee_code":"booking","incidence":"passed_on","amount":900,` +
		`"currency":"EUR","parts":[{"payee_id":"` + uuid.New().String() +
		`","kind":"venue","display_name":"The venue","share_bps":4000}]}]}}`
	res := postCharge(t, h, key, other)
	if res.Code != http.StatusConflict {
		t.Fatalf("status=%d body=%s, want 409 — a reused key with a different request is a "+
			"conflict, and an unusable plan must not answer in its place", res.Code, res.Body.String())
	}
}

// TKT-219, found by the fourth adversarial review pass on TKT-217.
//
// The request fingerprint covers order, buyer, amount, currency and token — not
// the settlement plan. An operation that bound, captured at the provider and
// died before journalling leaves an unresolved row; once its lease expires, a
// retry can arrive with a DIFFERENT valid plan and the already-captured money
// would be recorded under that new attribution.
//
// Seeded rather than raced: the state that matters is an unresolved operation
// with an expired lease and a known plan digest, and provoking it through a real
// crash would test the crash, not the rule.
func TestALeaseRetryCannotSwapTheSettlementPlan(t *testing.T) {
	h, provider := chargeServer(t)
	db, ctx := refundDB(t)
	org := uuid.New()
	order, buyer := uuid.New(), uuid.New()

	// The plan the operation bound with: the whole capture to the organizer.
	bound, err := store.BuildSettlementEntries(store.SettlementPlan{
		FaceValue: 5600, TotalAmount: 5600, Currency: "EUR",
	}, 5600)
	if err != nil {
		t.Fatal(err)
	}
	// A real charge first, only to obtain the fingerprint the handler computes,
	// so the fixture cannot drift from the real formula.
	seedKey := "lease-seed-" + org.String()
	body := `{"organizer_id":"` + org.String() + `","order_id":"` + order.String() +
		`","buyer_id":"` + buyer.String() +
		`","amount":5600,"currency":"EUR","payment_token":"fake-ok",` + feeFreePlan(5600) + `}`
	if res := postCharge(t, h, seedKey, body); res.Code != http.StatusOK {
		t.Fatalf("seed charge: status=%d body=%s", res.Code, res.Body.String())
	}
	var fingerprint string
	if err := db.QueryRowContext(ctx,
		`SELECT request_fingerprint FROM payment_operations WHERE organizer_id=$1 AND idempotency_key=$2`,
		org, seedKey).Scan(&fingerprint); err != nil {
		t.Fatal(err)
	}

	// The stranded operation: same request, no outcome, lease long expired.
	strandedKey := "lease-stranded-" + org.String()
	if _, err := db.ExecContext(ctx, `
		INSERT INTO payment_operations
		  (organizer_id,idempotency_key,request_fingerprint,order_id,buyer_id,
		   request_amount,request_currency,payment_method_ref,lease_until,settlement_digest)
		VALUES ($1,$2,$3,$4,$5,5600,'EUR','fake-ok',now()-interval '1 hour',$6)`,
		org, strandedKey, fingerprint, order, buyer, store.PlanDigest(bound)); err != nil {
		t.Fatal(err)
	}
	before := provider.authorizeCount()

	// The retry: same request in every field the fingerprint covers, and a
	// different attribution.
	swapped := `{"organizer_id":"` + org.String() + `","order_id":"` + order.String() +
		`","buyer_id":"` + buyer.String() +
		`","amount":5600,"currency":"EUR","payment_token":"fake-ok","settlement":{` +
		`"face_value":5000,"passed_on":600,"absorbed":0,"total_amount":5600,"currency":"EUR",` +
		`"fees":[{"fee_code":"booking","incidence":"passed_on","amount":600,"currency":"EUR",` +
		`"parts":[{"payee_id":"` + uuid.New().String() +
		`","kind":"venue","display_name":"The venue","share_bps":10000}]}]}}`
	res := postCharge(t, h, strandedKey, swapped)
	if res.Code != http.StatusConflict {
		t.Fatalf("status=%d body=%s, want 409 — a retry may not re-attribute money the "+
			"operation already bound a plan for", res.Code, res.Body.String())
	}
	if n := provider.authorizeCount(); n != before {
		t.Errorf("provider called %d extra time(s) for a refused retry", n-before)
	}

	// The control: the SAME plan still gets through after a lease expiry, or the
	// rule would have turned a recoverable operation into a stuck one.
	same := `{"organizer_id":"` + org.String() + `","order_id":"` + order.String() +
		`","buyer_id":"` + buyer.String() +
		`","amount":5600,"currency":"EUR","payment_token":"fake-ok",` + feeFreePlan(5600) + `}`
	if res := postCharge(t, h, strandedKey, same); res.Code != http.StatusOK {
		t.Fatalf("retry with the bound plan: status=%d body=%s, want 200 — an expired lease "+
			"must still be recoverable", res.Code, res.Body.String())
	}
}

// refusedCharge is one charge whose token the fake provider refuses, with the ids of its fact.
type refusedCharge struct {
	org, order, buyer, fact uuid.UUID
	key, body               string
}

func newRefusedCharge() refusedCharge {
	c := refusedCharge{org: uuid.New(), order: uuid.New(), buyer: uuid.New()}
	c.key = "refused-" + c.org.String()
	c.fact = uuid.NewSHA1(uuid.NameSpaceOID, []byte("payment:"+c.org.String()+":"+c.key+":payment.invalid_instrument"))
	c.body = `{"organizer_id":"` + c.org.String() + `","order_id":"` + c.order.String() + `","buyer_id":"` + c.buyer.String() +
		`","amount":5600,"currency":"EUR","payment_token":"not-a-token",` + feeFreePlan(5600) + `}`
	return c
}

// assertRecord requires the status and the fact of the operation, and the number of refusal facts.
func (c refusedCharge) assertRecord(t *testing.T, db *sql.DB, ctx context.Context, status string, fact uuid.UUID, facts int) {
	t.Helper()
	var gotStatus string
	var gotFact uuid.NullUUID
	var gotFacts int
	if err := db.QueryRowContext(ctx, `SELECT COALESCE(status,'NULL'),fact_id,
		(SELECT count(*) FROM journal_entries WHERE organizer_id=$1 AND fact_type='payment.invalid_instrument')
		FROM payment_operations WHERE organizer_id=$1 AND idempotency_key=$2`, c.org, c.key).Scan(&gotStatus, &gotFact, &gotFacts); err != nil {
		t.Fatal(err)
	}
	if gotFacts != facts {
		t.Errorf("facts = %d, want %d", gotFacts, facts)
	}
	if gotStatus != status || gotFact.UUID != fact {
		t.Errorf("operation status = %s with fact %s, want %s with fact %s", gotStatus, gotFact.UUID, status, fact)
	}
}

// expireLease lets the next attempt start. Both columns move, so their distance, which RefuseOperation
// reads, stays that of a first attempt.
func (c refusedCharge) expireLease(t *testing.T, db *sql.DB, ctx context.Context) {
	t.Helper()
	if _, err := db.ExecContext(ctx, `UPDATE payment_operations SET occurred_at=occurred_at-interval '1 hour',lease_until=lease_until-interval '1 hour'
		WHERE organizer_id=$1 AND idempotency_key=$2`, c.org, c.key); err != nil {
		t.Fatal(err)
	}
}

// insertOldOperation adds the open operation of this charge as a build from before migration 0008 leaves
// it: no stored provider key. The other columns come from a refused charge of the fake provider under
// another key, so the fingerprint cannot drift from the real formula and Stripe gets no request.
func (c refusedCharge) insertOldOperation(t *testing.T, db *sql.DB, ctx context.Context) {
	t.Helper()
	seedKey := "seed-" + c.key
	assertTokenRefusal(t, "seed charge", postCharge(t, refundServerWithPSP(t, db, psp.NewFake()), seedKey, c.body))
	if _, err := db.ExecContext(ctx, `INSERT INTO payment_operations(organizer_id,idempotency_key,request_fingerprint,order_id,buyer_id,request_amount,request_currency,payment_method_ref,settlement_digest)
		SELECT organizer_id,$3,request_fingerprint,order_id,buyer_id,request_amount,request_currency,payment_method_ref,settlement_digest
		FROM payment_operations WHERE organizer_id=$1 AND idempotency_key=$2`, c.org, seedKey, c.key); err != nil {
		t.Fatal(err)
	}
}

// assertWarning requires one warning that names the organizer and the order, and no secret.
func (c refusedCharge) assertWarning(t *testing.T, logs *lockedBuffer) {
	t.Helper()
	line := logs.String()
	if n := strings.Count(line, "level=WARN"); n != 1 {
		t.Errorf("warnings = %d, want 1: %q", n, line)
		return
	}
	if !strings.Contains(line, c.org.String()) || !strings.Contains(line, c.order.String()) {
		t.Errorf("log = %q, want the organizer and the order", line)
	}
	if strings.Contains(line, "not-a-token") || strings.Contains(line, c.key) {
		t.Errorf("log = %q, want neither the token nor the key", line)
	}
}

// The first refusal of a token is the final result of the operation (TKT-661): one fact with the
// attempted amount, the resolved operation, and the coded 400.
func TestAnInvalidTokenChargeResolvesTheOperation(t *testing.T) {
	h, provider := chargeServer(t)
	db, ctx := refundDB(t)
	c := newRefusedCharge()

	assertTokenRefusal(t, "first charge", postCharge(t, h, c.key, c.body))
	if n := provider.authorizeCount(); n != 1 {
		t.Errorf("provider called %d time(s), want 1", n)
	}
	c.assertRecord(t, db, ctx, "invalid_instrument", c.fact, 1)
	var amount int64
	var currency, order string
	var buyer uuid.UUID
	var sameTime bool
	if err := db.QueryRowContext(ctx, `SELECT e.amount,e.currency,e.buyer_id,e.payload->>'order_id',e.occurred_at=o.occurred_at
		FROM journal_entries e JOIN payment_operations o ON o.fact_id=e.fact_id AND o.organizer_id=e.organizer_id
		WHERE e.fact_id=$1`, c.fact).Scan(&amount, &currency, &buyer, &order, &sameTime); err != nil {
		t.Fatalf("read the fact of the operation: %v", err)
	}
	if amount != 5600 || currency != "EUR" || buyer != c.buyer || order != c.order.String() || !sameTime {
		t.Errorf("fact = %d %s buyer %s order %s, at the time of the operation: %v; want 5600 EUR buyer %s order %s, true",
			amount, currency, buyer, order, sameTime, c.buyer, c.order)
	}
}

// A refusal that Payments could not record is an error, never an answer about the token. The
// different fact under the id of the refusal makes the append fail after the operation row changed.
// The commit of the real failure can be lost too, so one warning names the order for an operator.
func TestAFailedRefusalWriteIsNotAnAnswer(t *testing.T) {
	h, _ := chargeServer(t)
	db, ctx := refundDB(t)
	c := newRefusedCharge()
	ring, err := store.NewKeyring("refund-key", []byte("payments-refund-leg-key-0123456"), "")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.New(db, ring).Append(ctx, store.Fact{ID: c.fact, OrganizerID: c.org, Type: "payment.declined", BuyerID: c.buyer,
		Amount: 5600, Currency: "EUR", Payload: map[string]string{"order_id": c.order.String()}}); err != nil {
		t.Fatal(err)
	}

	logs := captureLog(t)
	assertInternalError(t, "charge", postCharge(t, h, c.key, c.body), "persist payment result")
	c.assertRecord(t, db, ctx, "NULL", uuid.Nil, 0)
	c.assertWarning(t, logs)
}

// failingOncePSP loses its first answer. The next attempt reaches the wrapped provider.
type failingOncePSP struct {
	psp.PSP
	calls int
}

func (p *failingOncePSP) Authorize(ctx context.Context, req psp.AuthorizeRequest) (psp.Result, error) {
	p.calls++
	if p.calls == 1 {
		return psp.Result{}, errors.New("no answer")
	}
	return p.PSP.Authorize(ctx, req)
}

// A refusal on a second attempt says nothing about the first one, which can have moved money. The
// answer is a 500, so Commerce keeps the hold. The operation stays unresolved, and one warning names
// it for an operator.
func TestASecondAttemptRefusalStaysUnresolved(t *testing.T) {
	db, ctx := refundDB(t)
	provider := &failingOncePSP{PSP: psp.NewFake()}
	h := refundServerWithPSP(t, db, provider)
	c := newRefusedCharge()

	if res := postCharge(t, h, c.key, c.body); res.Code != http.StatusInternalServerError {
		t.Fatalf("first attempt: status=%d body=%s, want 500", res.Code, res.Body.String())
	}
	c.expireLease(t, db, ctx)
	logs := captureLog(t)
	assertInternalError(t, "second attempt", postCharge(t, h, c.key, c.body), "payment provider error")
	if provider.calls != 2 {
		t.Errorf("provider called %d time(s), want 2", provider.calls)
	}
	c.assertRecord(t, db, ctx, "NULL", uuid.Nil, 0)
	c.assertWarning(t, logs)
}

// stripeCreate is one create-intent request, in the fields that decide which payment it names.
type stripeCreate struct{ path, key, paymentMethod string }

// chargeStripe wires the real adapter to a loopback Stripe that gives these answers in order.
func chargeStripe(t *testing.T, db *sql.DB, answers ...func(http.ResponseWriter)) (http.Handler, *[]stripeCreate) {
	t.Helper()
	requests := &[]stripeCreate{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*requests = append(*requests, stripeCreate{r.Method + " " + r.URL.Path, r.Header.Get("Idempotency-Key"), r.FormValue("payment_method")})
		if len(*requests) > len(answers) {
			w.WriteHeader(http.StatusTeapot)
			return
		}
		answers[len(*requests)-1](w)
	}))
	t.Cleanup(srv.Close)
	return refundServerWithPSP(t, db, psp.NewStripe("sk_test_dummy", srv.URL, srv.Client())), requests
}

// noSuchPaymentMethod is a hand-written answer of Stripe for a payment method that does not exist.
func noSuchPaymentMethod(w http.ResponseWriter) {
	w.WriteHeader(http.StatusBadRequest)
	_, _ = w.Write([]byte(`{"error":{"code":"resource_missing","message":"No such PaymentMethod: 'not-a-token'","param":"payment_method","type":"invalid_request_error"}}`))
}

// stripeServerError is an answer that does not say if Stripe made an intent.
func stripeServerError(w http.ResponseWriter) {
	w.WriteHeader(http.StatusInternalServerError)
	_, _ = w.Write([]byte(`{"error":{"message":"An error occurred.","type":"api_error"}}`))
}

// Stripe's answer for a missing payment method ends the operation, as a refusal of the fake does
// (TKT-687). The replay answers from the record.
func TestAStripeMissingPaymentMethodResolvesTheOperation(t *testing.T) {
	db, ctx := refundDB(t)
	h, requests := chargeStripe(t, db, noSuchPaymentMethod)
	c := newRefusedCharge()

	assertTokenRefusal(t, "charge", postCharge(t, h, c.key, c.body))
	c.assertRecord(t, db, ctx, "invalid_instrument", c.fact, 1)
	assertTokenRefusal(t, "replay", postCharge(t, h, c.key, c.body))
	c.assertRecord(t, db, ctx, "invalid_instrument", c.fact, 1)
	if want := []stripeCreate{{"POST /v1/payment_intents", store.ChargeKey(c.org, c.key), "not-a-token"}}; !slices.Equal(*requests, want) {
		t.Errorf("Stripe requests = %v, want %v", *requests, want)
	}
}

// The first create can have made an intent although its answer was a 500. So the refusal of the
// second one is not recorded, whatever the age of the operation.
func TestALaterStripeRefusalIsNotRecorded(t *testing.T) {
	db, ctx := refundDB(t)
	h, requests := chargeStripe(t, db, stripeServerError, noSuchPaymentMethod)
	c := newRefusedCharge()

	assertInternalError(t, "first attempt", postCharge(t, h, c.key, c.body), "payment provider error")
	c.expireLease(t, db, ctx)
	logs := captureLog(t)
	assertInternalError(t, "second attempt", postCharge(t, h, c.key, c.body), "payment provider error")
	c.assertRecord(t, db, ctx, "NULL", uuid.Nil, 0)
	c.assertWarning(t, logs)
	create := stripeCreate{"POST /v1/payment_intents", store.ChargeKey(c.org, c.key), "not-a-token"}
	if want := []stripeCreate{create, create}; !slices.Equal(*requests, want) {
		t.Errorf("Stripe requests = %v, want %v", *requests, want)
	}
}

// All organizers share one Stripe account, and two organizers can use one key. The
// two charges must never name one PaymentIntent (TKT-702).
func TestTwoOrganizersWithOneKeySendTwoStripeKeys(t *testing.T) {
	db, _ := refundDB(t)
	h, requests := chargeStripe(t, db, noSuchPaymentMethod, noSuchPaymentMethod)
	first, second := newRefusedCharge(), newRefusedCharge()

	assertTokenRefusal(t, "first organizer", postCharge(t, h, first.key, first.body))
	assertTokenRefusal(t, "second organizer", postCharge(t, h, first.key, second.body))
	if len(*requests) != 2 {
		t.Fatalf("Stripe requests = %v, want 2", *requests)
	}
	// Not compared with store.ChargeKey: that would accept a derivation without the organizer.
	one, two := (*requests)[0].key, (*requests)[1].key
	if one == two {
		t.Errorf("both organizers sent the key %q", one)
	}
	for _, key := range []string{one, two} {
		if key == first.key {
			t.Errorf("Stripe got the raw key %q", key)
		}
	}
}

// Stripe can have made an intent under the key of the first create, although its answer was a 500. A
// second create under another key could then take the money twice, so each later one sends the key of
// the first, also after ChargeKey gets another form (TKT-702). An operation from before migration 0008
// has no stored key: its first create had the raw key, and nothing may fill the column.
func TestEachCreateSendsTheKeyOfItsFirstRequest(t *testing.T) {
	const otherForm = "psp-charge-v0:test-only-stored-key"
	for _, tc := range []struct {
		name   string
		old    bool   // inserted as by an older build, with no stored key and no request of this build
		stored string // replaces the stored key after the first create
		status bool   // the second create comes from a status call, not from a charge
	}{
		{name: "new operation, charge after the lease ends"},
		{name: "new operation, status replay", status: true},
		{name: "stored key of another form, charge after the lease ends", stored: otherForm},
		{name: "stored key of another form, status replay", stored: otherForm, status: true},
		{name: "old operation, charge after the lease ends", old: true},
		{name: "old operation, status replay", old: true, status: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, ctx := refundDB(t)
			h, requests := chargeStripe(t, db, stripeServerError, stripeServerError)
			c := newRefusedCharge()
			var want []stripeCreate
			create := func(key string) stripeCreate {
				return stripeCreate{"POST /v1/payment_intents", key, "not-a-token"}
			}
			second := sql.NullString{String: store.ChargeKey(c.org, c.key), Valid: true}
			if tc.old {
				second = sql.NullString{}
				c.insertOldOperation(t, db, ctx)
			} else {
				assertInternalError(t, "first create", postCharge(t, h, c.key, c.body), "payment provider error")
				want = append(want, create(second.String))
			}
			if tc.stored != "" {
				second.String = tc.stored
				if _, err := db.ExecContext(ctx, `UPDATE payment_operations SET provider_idempotency_key=$3 WHERE organizer_id=$1 AND idempotency_key=$2`, c.org, c.key, tc.stored); err != nil {
					t.Fatal(err)
				}
			}
			c.expireLease(t, db, ctx)

			if tc.status {
				if res := statusRequest(t, h, c.org, c.key); res.Code != http.StatusBadGateway {
					t.Errorf("status call: status=%d body=%s, want 502", res.Code, res.Body.String())
				}
			} else {
				assertInternalError(t, "second charge", postCharge(t, h, c.key, c.body), "payment provider error")
			}
			if second.Valid {
				want = append(want, create(second.String))
			} else {
				want = append(want, create(c.key))
			}
			if !slices.Equal(*requests, want) {
				t.Errorf("Stripe requests = %v, want %v", *requests, want)
			}
			var stored sql.NullString
			if err := db.QueryRowContext(ctx, `SELECT provider_idempotency_key FROM payment_operations WHERE organizer_id=$1 AND idempotency_key=$2`, c.org, c.key).Scan(&stored); err != nil {
				t.Fatal(err)
			}
			if stored != second {
				t.Errorf("stored key = %+v, want %+v", stored, second)
			}
		})
	}
}

// refusingPSP refuses each token, after during has run inside the provider call.
type refusingPSP struct {
	psp.PSP
	during func()
}

func (p *refusingPSP) Authorize(context.Context, psp.AuthorizeRequest) (psp.Result, error) {
	p.during()
	return psp.Result{}, psp.ErrInvalidToken
}

// Another attempt captures while this one waits for its refusal. The capture stays the result of the
// operation, so the refusal is not an answer about it, and the next replay says captured.
func TestACompletionDuringARefusedCallKeepsItsResult(t *testing.T) {
	db, ctx := refundDB(t)
	ring, err := store.NewKeyring("refund-key", []byte("payments-refund-leg-key-0123456"), "")
	if err != nil {
		t.Fatal(err)
	}
	c := newRefusedCharge()
	captured := uuid.NewSHA1(uuid.NameSpaceOID, []byte("payment:"+c.org.String()+":"+c.key+":payment.captured"))
	h := refundServerWithPSP(t, db, &refusingPSP{during: func() {
		if err := store.New(db, ring).CompleteOperation(ctx, c.org, c.key, "captured", captured,
			store.ProviderResult{State: "captured", AuthorizedAmount: 5600, CapturedAmount: 5600}); err != nil {
			t.Errorf("complete the operation: %v", err)
		}
	}})

	logs := captureLog(t)
	assertInternalError(t, "refused charge", postCharge(t, h, c.key, c.body), "payment provider error")
	c.assertRecord(t, db, ctx, "captured", captured, 0)
	c.assertWarning(t, logs)
	assertResolvedReplay(t, "replay", postCharge(t, h, c.key, c.body), http.StatusOK, "captured", captured)
}

// TKT-618. A resolved charge is answered from its record at TWO replay points, and both
// must give the same answer for every recorded outcome:
//
//   - the lookup, before the plan is validated. Idempotency must not depend on the
//     settlement plan travelling with every retry: the plan is not part of the request
//     fingerprint. The replay carries a plan that passes the request schema but cannot be
//     allocated, so a request that left this branch fails plan validation (500) instead of
//     replaying (A1);
//   - the bind, after a valid plan. A connector makes the lookup find nothing for the replay
//     request only, and the real BindOperation then reads the completed row. Every outcome
//     replays from a lookup miss. A lookup error reaches the same bind and the same writer,
//     so one outcome (captured) is enough to show that the error falls through to the bind.
//
// Each replay must answer the stored outcome's status code with exactly `status`,
// `payment_id` (the stored fact id) and `replay: true`. It has no `sequence`. A refused token
// replays the coded 400 of its first answer, because a 200 would complete an unpaid order at a
// Commerce build that does not read the body (TKT-661). The fresh
// charge calls the provider exactly once, and no replay calls it again.
func TestAResolvedChargeReplaysTheSameAnswerAtTheLookupAndAtTheBind(t *testing.T) {
	db, ctx := refundDB(t)
	ring, err := store.NewKeyring("refund-key", []byte("payments-refund-leg-key-0123456"), "")
	if err != nil {
		t.Fatal(err)
	}
	provider := &countingPSP{PSP: psp.NewFake()}
	plain := newTestServerWithPSP(store.New(db, ring), refundCredential, provider).Router(nil, true)
	faked := newLookupFakeDB(t)
	viaBind := newTestServerWithPSP(store.New(faked.db, ring), refundCredential, provider).Router(nil, true)

	for _, tc := range []struct {
		token, status string
		code          int
		bindModes     []lookupFake // the faked lookup outcomes that must reach the bind replay
	}{
		{"fake-ok", "captured", http.StatusOK, []lookupFake{lookupMiss, lookupError}},
		{"fake-decline", "declined", http.StatusPaymentRequired, []lookupFake{lookupMiss}},
		{"fake-timeout", "timeout", http.StatusRequestTimeout, []lookupFake{lookupMiss}},
		{"not-a-token", "invalid_instrument", http.StatusBadRequest, []lookupFake{lookupMiss}},
	} {
		t.Run(tc.status, func(t *testing.T) {
			org := uuid.New()
			key := "resolved-replay-" + org.String()
			base := `{"organizer_id":"` + org.String() + `","order_id":"` + uuid.New().String() +
				`","buyer_id":"` + uuid.New().String() + `","amount":5600,"currency":"EUR","payment_token":"` + tc.token + `",`
			// The fresh charge runs on the unwrapped server, so the fake connector is never
			// armed for it (A4).
			before := provider.authorizeCount()
			first := postCharge(t, plain, key, base+feeFreePlan(5600)+`}`)
			if first.Code != tc.code {
				t.Fatalf("fresh charge: status=%d body=%s, want %d", first.Code, first.Body.String(), tc.code)
			}
			if n := provider.authorizeCount() - before; n != 1 {
				t.Fatalf("the fresh charge called the provider %d time(s), want 1", n)
			}
			var stored struct {
				status string
				factID uuid.UUID
			}
			if err := db.QueryRowContext(ctx,
				`SELECT COALESCE(status,'NULL'), COALESCE(fact_id,$3) FROM payment_operations WHERE organizer_id=$1 AND idempotency_key=$2`,
				org, key, uuid.Nil).Scan(&stored.status, &stored.factID); err != nil {
				t.Fatal(err)
			}
			if stored.status != tc.status || stored.factID == uuid.Nil {
				t.Fatalf("stored operation = %q %s, want %q with a fact id", stored.status, stored.factID, tc.status)
			}
			calls := provider.authorizeCount()

			unusable := base + `"settlement":{"face_value":5000,"passed_on":600,"absorbed":0,` +
				`"total_amount":5600,"currency":"EUR","fees":[{"fee_code":"booking",` +
				`"incidence":"passed_on","amount":600,"currency":"EUR","parts":[{"payee_id":"` +
				uuid.New().String() + `","kind":"venue","display_name":"The venue","share_bps":4000}]}]}}`
			assertReplay := func(name string, res *httptest.ResponseRecorder) {
				t.Helper()
				if tc.status == "invalid_instrument" {
					assertTokenRefusal(t, name, res)
					return
				}
				assertResolvedReplay(t, name, res, tc.code, tc.status, stored.factID)
			}
			assertReplay("lookup replay", postCharge(t, plain, key, unusable))

			for _, mode := range tc.bindModes {
				faked.arm(mode)
				res := postCharge(t, viaBind, key, base+feeFreePlan(5600)+`}`)
				lookups, binds, args := faked.disarm()
				assertReplay(mode.String()+" replay", res)
				if lookups != 1 || binds != 1 {
					t.Fatalf("%s replay: faked lookups=%d bind reads=%d, want exactly one of each: "+
						"the answer must come from the bind replay point", mode, lookups, binds)
				}
				if len(args) != 2 || fmt.Sprint(args[0]) != org.String() || fmt.Sprint(args[1]) != key {
					t.Fatalf("%s replay: the lookup was asked for %v, want organizer %s and key %s", mode, args, org, key)
				}
			}
			if n := provider.authorizeCount(); n != calls {
				t.Fatalf("the replays called the provider %d more time(s), want 0", n-calls)
			}
		})
	}
}

// assertInternalError requires the exact 500 body, which has no code.
func assertInternalError(t *testing.T, name string, res *httptest.ResponseRecorder, message string) {
	t.Helper()
	if body := strings.TrimSpace(res.Body.String()); res.Code != http.StatusInternalServerError || body != `{"error":"`+message+`"}` {
		t.Errorf("%s: status = %d, want 500 %s: %s", name, res.Code, message, body)
	}
}

// assertTokenRefusal requires the exact body of a refused token. The code says that Payments
// recorded the refusal as the result of the operation.
func assertTokenRefusal(t *testing.T, name string, res *httptest.ResponseRecorder) {
	t.Helper()
	if res.Code != http.StatusBadRequest {
		t.Fatalf("%s: status=%d body=%s, want 400", name, res.Code, res.Body.String())
	}
	var body map[string]string
	if err := json.Unmarshal(res.Body.Bytes(), &body); err != nil {
		t.Fatalf("%s: body %s: %v", name, res.Body.String(), err)
	}
	want := map[string]string{"error": "invalid payment token", "code": "invalid_payment_token"}
	if !maps.Equal(body, want) {
		t.Errorf("%s: body = %s, want %v", name, res.Body.String(), want)
	}
}

func assertResolvedReplay(t *testing.T, name string, res *httptest.ResponseRecorder, code int, status string, factID uuid.UUID) {
	t.Helper()
	if res.Code != code {
		t.Fatalf("%s: status=%d body=%s, want %d", name, res.Code, res.Body.String(), code)
	}
	var body map[string]json.RawMessage
	if err := json.Unmarshal(res.Body.Bytes(), &body); err != nil {
		t.Fatalf("%s: body %s: %v", name, res.Body.String(), err)
	}
	want := map[string]string{
		"status":     `"` + status + `"`,
		"payment_id": `"` + factID.String() + `"`,
		"replay":     `true`,
	}
	if len(body) != len(want) {
		t.Fatalf("%s: body %s, want exactly the keys status, payment_id and replay", name, res.Body.String())
	}
	for k, v := range want {
		if string(body[k]) != v {
			t.Fatalf("%s: %s = %s, want %s (body %s)", name, k, body[k], v, res.Body.String())
		}
	}
}

type lookupFake int32

const (
	lookupOff lookupFake = iota
	lookupMiss
	lookupError
)

func (m lookupFake) String() string {
	switch m {
	case lookupMiss:
		return "lookup miss"
	case lookupError:
		return "lookup error"
	}
	return "off"
}

// lookupFakeDB is a pool on this package's smoke database whose LookupOperation read can be
// made to find no row or to fail. It counts the lookups it faked and the BindOperation reads,
// and records the lookup's arguments. Every other statement runs unchanged.
type lookupFakeDB struct {
	db *sql.DB
	mu sync.Mutex
	// guarded by mu
	mode            lookupFake
	lookups, binds  int
	lookupArguments []any
}

const (
	lookupStatement = "SELECT status,fact_id,occurred_at,order_id"
	bindStatement   = "SELECT request_fingerprint,status,fact_id,occurred_at,lease_until,settlement_digest"
)

func newLookupFakeDB(t *testing.T) *lookupFakeDB {
	t.Helper()
	cfg, err := pgx.ParseConfig(os.Getenv("PAYMENTS_API_TEST_DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	f := &lookupFakeDB{}
	f.db = sql.OpenDB(lookupFakeConnector{Connector: stdlib.GetConnector(*cfg), fake: f})
	t.Cleanup(func() { _ = f.db.Close() })
	return f
}

func (f *lookupFakeDB) arm(mode lookupFake) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.mode, f.lookups, f.binds, f.lookupArguments = mode, 0, 0, nil
}

func (f *lookupFakeDB) disarm() (lookups, binds int, args []any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.mode = lookupOff
	return f.lookups, f.binds, f.lookupArguments
}

// rewrite returns the query to run, or an error to return in its place.
func (f *lookupFakeDB) rewrite(query string, args []driver.NamedValue) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.mode == lookupOff {
		return query, nil
	}
	if strings.HasPrefix(query, bindStatement) {
		f.binds++
	}
	if !strings.HasPrefix(query, lookupStatement) {
		return query, nil
	}
	f.lookups++
	f.lookupArguments = nil
	for _, a := range args {
		f.lookupArguments = append(f.lookupArguments, a.Value)
	}
	if f.mode == lookupError {
		return "", errors.New("injected lookup failure")
	}
	// The real statement, made to match nothing: Scan then returns sql.ErrNoRows.
	return query + " AND false", nil
}

type lookupFakeConnector struct {
	driver.Connector
	fake *lookupFakeDB
}

func (c lookupFakeConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.Connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return lookupFakeConn{Conn: conn.(*stdlib.Conn), fake: c.fake}, nil
}

type lookupFakeConn struct {
	*stdlib.Conn
	fake *lookupFakeDB
}

func (c lookupFakeConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	query, err := c.fake.rewrite(query, args)
	if err != nil {
		return nil, err
	}
	return c.Conn.QueryContext(ctx, query, args)
}
