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
	"net/http"
	"net/http/httptest"
	"os"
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

// Idempotency must not depend on the settlement plan travelling with every retry.
// The plan is not part of the request fingerprint, and a replay of a captured
// charge has to return that capture — not a plan error from validation that now
// runs earlier than the operation lookup.
func TestAReplayedCaptureIsAnsweredFromTheRecord(t *testing.T) {
	h, provider := chargeServer(t)
	org := uuid.New()
	key := "replay-" + org.String()
	order, buyer := uuid.New().String(), uuid.New().String()
	base := `{"organizer_id":"` + org.String() + `","order_id":"` + order +
		`","buyer_id":"` + buyer + `","amount":5600,"currency":"EUR","payment_token":"fake-ok",`

	first := postCharge(t, h, key, base+feeFreePlan(5600)+`}`)
	if first.Code != http.StatusOK {
		t.Fatalf("first charge: status=%d body=%s", first.Code, first.Body.String())
	}
	// The same charge again, this time carrying a plan that cannot be allocated.
	unusable := base + `"settlement":{"face_value":5000,"passed_on":600,"absorbed":0,` +
		`"total_amount":5600,"currency":"EUR","fees":[{"fee_code":"booking",` +
		`"incidence":"passed_on","amount":600,"currency":"EUR","parts":[{"payee_id":"` +
		uuid.New().String() + `","kind":"venue","display_name":"The venue","share_bps":4000}]}]}}`
	second := postCharge(t, h, key, unusable)
	if second.Code != http.StatusOK {
		t.Fatalf("replay: status=%d body=%s, want the stored 200 — a decided operation is "+
			"answered from the record, not re-validated", second.Code, second.Body.String())
	}
	if n := provider.authorizeCount(); n != 1 {
		t.Errorf("provider called %d time(s) across a charge and its replay, want 1", n)
	}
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

// TKT-618. A resolved charge is answered from its record at TWO replay points, and both
// must give the same answer for every recorded outcome:
//
//   - the lookup, before the plan is validated. The replay carries a plan that passes the
//     request schema but cannot be allocated, so a request that left this branch fails
//     plan validation (500) instead of replaying (A1);
//   - the bind, after a valid plan. A connector makes the lookup find nothing, or fail, for
//     the replay request only, and the real BindOperation then reads the completed row.
//
// Each replay must answer the stored outcome's status code with exactly `status`,
// `payment_id` (the stored fact id) and `replay: true`. It has no `sequence`, and the
// provider is not called again.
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
	}{
		{"fake-ok", "captured", http.StatusOK},
		{"fake-decline", "declined", http.StatusPaymentRequired},
		{"fake-timeout", "timeout", http.StatusRequestTimeout},
	} {
		t.Run(tc.status, func(t *testing.T) {
			org := uuid.New()
			key := "resolved-replay-" + org.String()
			base := `{"organizer_id":"` + org.String() + `","order_id":"` + uuid.New().String() +
				`","buyer_id":"` + uuid.New().String() + `","amount":5600,"currency":"EUR","payment_token":"` + tc.token + `",`
			// The fresh charge runs on the unwrapped server, so the fake connector is never
			// armed for it (A4).
			first := postCharge(t, plain, key, base+feeFreePlan(5600)+`}`)
			if first.Code != tc.code {
				t.Fatalf("fresh charge: status=%d body=%s, want %d", first.Code, first.Body.String(), tc.code)
			}
			var stored struct {
				status string
				factID uuid.UUID
			}
			if err := db.QueryRowContext(ctx,
				`SELECT status, fact_id FROM payment_operations WHERE organizer_id=$1 AND idempotency_key=$2`,
				org, key).Scan(&stored.status, &stored.factID); err != nil {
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
			assertResolvedReplay(t, "lookup replay", postCharge(t, plain, key, unusable), tc.code, tc.status, stored.factID)

			for _, mode := range []lookupFake{lookupMiss, lookupError} {
				faked.arm(mode)
				res := postCharge(t, viaBind, key, base+feeFreePlan(5600)+`}`)
				lookups, binds, args := faked.disarm()
				assertResolvedReplay(t, mode.String()+" replay", res, tc.code, tc.status, stored.factID)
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
