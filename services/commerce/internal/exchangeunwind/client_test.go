package exchangeunwind

// The WIRE tier: what each payments answer means.
//
// Separate from service_test.go because the questions are different. That file pins WHICH
// endpoint is asked; this one pins what the answer is taken to mean — and the dangerous
// direction is uniform: every reading that is not a clean, positive proof must refuse. A
// single answer misread as absence deletes a charged buyer's binding.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
)

const (
	testOrg   = "33333333-3333-3333-3333-333333333333"
	testOrder = "44444444-4444-4444-4444-444444444444"
)

// Producer-valid operation answers (services/payments/internal/api/server.go, operation).
const (
	boundOperation    = `{"resolved":false,"occurred_at":"2026-08-23T10:00:00Z","order_id":"` + testOrder + `"`
	resolvedOperation = `{"resolved":true,"occurred_at":"2026-08-23T10:00:00Z","order_id":"` + testOrder + `","fact_id":"7f1c1f3e-8f53-4b0c-9a51-0f8f0b2f5e11"`
	capturedOperation = resolvedOperation + `,"status":"captured","captured_amount":1000,"currency":"EUR"}`
)

// evidenceReads are the two reads, each with the one 404 body that its endpoint writes.
var evidenceReads = []struct {
	name, absent string
	call         func(HTTPPayments) (MoneyEvidence, error)
}{
	{"charge operation", `{"error":"operation not found"}`, func(p HTTPPayments) (MoneyEvidence, error) {
		return p.LookupChargeOperation(context.Background(), uuid.MustParse(testOrg), uuid.MustParse(testOrder), "k")
	}},
	{"refund leg", `{"error":"refund leg not found"}`, func(p HTTPPayments) (MoneyEvidence, error) {
		return p.LookupRefundLeg(context.Background(), uuid.MustParse(testOrg), "s", "r")
	}},
}

// evidenceResult is one lookup's outcome plus the request payments actually received.
//
// A struct rather than three return values: staticcheck requires an error to be returned last,
// and the request is what most of these tests assert on, so threading it past the error read
// worse than naming the three things.
type evidenceResult struct {
	evidence MoneyEvidence
	req      *http.Request
	err      error
}

// requestOf runs one lookup against a payments that answers with the given status and body. The
// lookup must send exactly one request.
func requestOf(t *testing.T, status int, body string, call func(HTTPPayments) (MoneyEvidence, error)) evidenceResult {
	t.Helper()
	var mu sync.Mutex
	var got []*http.Request
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		got = append(got, r.Clone(context.Background()))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	p := NewHTTPPayments(srv.URL, "test-token", 5*time.Second)
	ev, err := call(p)
	mu.Lock()
	defer mu.Unlock()
	if len(got) != 1 {
		t.Fatalf("payments received %d request(s), want 1", len(got))
	}
	return evidenceResult{evidence: ev, req: got[0], err: err}
}

// wantIncomplete asserts whether err says that Payments has the operation or the leg with incomplete evidence. Only that
// permits a repeat of an upgrade under the same key (ADR-039 §3d).
func wantIncomplete(t *testing.T, err error, want bool) {
	t.Helper()
	if got := errors.Is(err, ErrIncompleteEvidence); got != want {
		t.Errorf("incomplete evidence = %t, want %t; err = %v", got, want, err)
	}
}

// assertPaymentsCredential requires exactly one credential header, with the payments value.
func assertPaymentsCredential(t *testing.T, r *http.Request) {
	t.Helper()
	if got := r.Header["X-Internal-Token"]; !slices.Equal(got, []string{"test-token"}) {
		t.Errorf("credential = %q, want only the payments one; payments fails closed on a missing "+
			"credential and it would read as an outage", got)
	}
}

// A 404 is the ONLY proof of absence, and payments documents it as exactly that.
func TestA404IsTheProofOfAbsenceForACharge(t *testing.T) {
	r := requestOf(t, http.StatusNotFound, `{"error":"operation not found"}`,
		func(p HTTPPayments) (MoneyEvidence, error) {
			return p.LookupChargeOperation(context.Background(), uuid.MustParse(testOrg), uuid.MustParse(testOrder), "exchange-charge:x")
		})
	if r.err != nil {
		t.Fatalf("LookupChargeOperation: %v", r.err)
	}
	if r.evidence != Absent {
		t.Errorf("evidence = %v, want absent — payments answering 404 IS the evidence the charge "+
			"was never submitted", r.evidence)
	}
	if got := r.req.URL.Path; got != "/internal/operations" {
		t.Errorf("path = %q, want /internal/operations", got)
	}
	if got := r.req.URL.Query().Get("idempotency_key"); got != "exchange-charge:x" {
		t.Errorf("idempotency_key = %q, want exchange-charge:x", got)
	}
	assertPaymentsCredential(t, r.req)
}

// A 404 with any other body is not that proof. A router, a proxy or a wrong base URL also answers
// 404, and reading it as absence deletes a charged buyer's binding.
func TestAnyOther404IsIndeterminate(t *testing.T) {
	for i, read := range evidenceReads {
		for _, tc := range []struct{ name, body string }{
			{"generic", "404 page not found\n"},
			{"without a body", ""},
			{"of the other endpoint", evidenceReads[1-i].absent},
		} {
			t.Run(read.name+" "+tc.name, func(t *testing.T) {
				r := requestOf(t, http.StatusNotFound, tc.body, read.call)
				if r.evidence != Indeterminate || r.err == nil {
					t.Errorf("evidence = %v, err = %v, want indeterminate with an error", r.evidence, r.err)
				}
				wantIncomplete(t, r.err, false)
			})
		}
	}
}

// A redirect is not an answer. The target answers the exact absence body, so a followed redirect
// would permit the unwind, and it would send the payments credential to the target.
func TestARedirectIsIndeterminateAndIsNotFollowed(t *testing.T) {
	for _, read := range evidenceReads {
		for _, status := range []int{http.StatusFound, http.StatusTemporaryRedirect} {
			t.Run(fmt.Sprintf("%s %d", read.name, status), func(t *testing.T) {
				var reached atomic.Int32
				target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					reached.Add(1)
					w.WriteHeader(http.StatusNotFound)
					_, _ = w.Write([]byte(read.absent))
				}))
				defer target.Close()
				origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					http.Redirect(w, r, target.URL+r.URL.RequestURI(), status)
				}))
				defer origin.Close()

				evidence, err := read.call(NewHTTPPayments(origin.URL, "test-token", 5*time.Second))
				if evidence != Indeterminate || err == nil {
					t.Errorf("evidence = %v, err = %v, want indeterminate with an error", evidence, err)
				}
				wantIncomplete(t, err, false)
				if n := reached.Load(); n != 0 {
					t.Errorf("the redirect target received %d request(s), want 0", n)
				}
			})
		}
	}
}

// A captured operation is presence. `captured_amount` is published ONLY when the provider
// state is `captured`, which makes its presence the least interpretive signal available.
func TestACapturedOperationIsPresence(t *testing.T) {
	for _, tc := range []struct{ name, body string }{
		{"resolved", capturedOperation},
		// A status read can record the capture before the operation has its final result.
		{"unresolved with a capture", boundOperation + `,"captured_amount":1000,"currency":"EUR"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := requestOf(t, http.StatusOK, tc.body, evidenceReads[0].call)
			if r.err != nil {
				t.Fatalf("LookupChargeOperation: %v", r.err)
			}
			if r.evidence != Present {
				t.Errorf("evidence = %v, want present — the buyer was charged", r.evidence)
			}
		})
	}
}

// A 200 WITHOUT capture evidence is indeterminate, never absent.
//
// Every shape here must refuse: an operation bound but unresolved (payments
// does not know either), a capture recorded before payments stored the
// amount, and a capture of another order under the same key (TKT-586). Refusing is the safe answer for each; the operator is told which they are looking at.
func TestA200WithoutCaptureEvidenceIsIndeterminate(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		incomplete bool
	}{
		{"bound but unresolved", boundOperation + `}`, true},
		{"resolved without a known status", resolvedOperation + `,"status":"voided"}`, false},
		{"captured without its amount", resolvedOperation + `,"status":"captured"}`, true},
		{"another order's capture", strings.Replace(capturedOperation, testOrder, "55555555-5555-5555-5555-555555555555", 1), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := requestOf(t, http.StatusOK, tc.body,
				func(p HTTPPayments) (MoneyEvidence, error) {
					return p.LookupChargeOperation(context.Background(), uuid.MustParse(testOrg), uuid.MustParse(testOrder), "k")
				})
			if r.evidence == Absent {
				t.Fatalf("evidence = absent for %q. A 200 means an operation EXISTS; only a 404 "+
					"proves one does not. Reading this as absence permits deleting the binding of "+
					"a buyer whose charge may have moved", tc.name)
			}
			if r.evidence != Indeterminate {
				t.Errorf("evidence = %v, want indeterminate", r.evidence)
			}
			if r.err == nil {
				t.Error("no error returned; the operator needs to be told WHY this refused")
			}
			wantIncomplete(t, r.err, tc.incomplete)
		})
	}
}

// A recorded refusal proves that no money moved, only for the order that asks.
func TestARecordedRefusalIsRefused(t *testing.T) {
	for _, status := range []string{"declined", "timeout", "invalid_instrument"} {
		body := resolvedOperation + `,"status":"` + status + `"}`
		if r := requestOf(t, http.StatusOK, body, evidenceReads[0].call); r.evidence != Refused || r.err != nil {
			t.Errorf("%s: evidence = %v, err = %v, want refused", status, r.evidence, r.err)
		}
		other := strings.Replace(body, testOrder, "55555555-5555-5555-5555-555555555555", 1)
		if r := requestOf(t, http.StatusOK, other, evidenceReads[0].call); r.evidence != Indeterminate || r.err == nil {
			t.Errorf("%s of another order: evidence = %v, err = %v, want indeterminate with an error", status, r.evidence, r.err)
		} else {
			wantIncomplete(t, r.err, false)
		}
	}
}

// A 5xx is indeterminate. An outage must never read as permission.
func TestAServerErrorIsIndeterminate(t *testing.T) {
	r := requestOf(t, http.StatusInternalServerError, `{"error":"lookup operation"}`,
		func(p HTTPPayments) (MoneyEvidence, error) {
			return p.LookupChargeOperation(context.Background(), uuid.MustParse(testOrg), uuid.MustParse(testOrder), "k")
		})
	if r.evidence == Absent {
		t.Fatal("a 500 read as ABSENT — an outage would permit unwinding a charged exchange")
	}
	if r.evidence != Indeterminate || r.err == nil {
		t.Errorf("evidence = %v r.err = %v, want indeterminate with an error", r.evidence, r.err)
	}
	wantIncomplete(t, r.err, false)
}

// A transport failure is indeterminate. Nothing was asked, so nothing is known.
func TestATransportFailureIsIndeterminate(t *testing.T) {
	// A URL that cannot connect: the server is created and immediately closed.
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	url := srv.URL
	srv.Close()
	p := NewHTTPPayments(url, "test-token", 2*time.Second)

	ev, err := p.LookupChargeOperation(context.Background(), uuid.MustParse(testOrg), uuid.MustParse(testOrder), "k")
	if ev == Absent {
		t.Fatal("an unreachable payments read as ABSENT")
	}
	if ev != Indeterminate || err == nil {
		t.Errorf("evidence = %v err = %v, want indeterminate with an error", ev, err)
	}
	wantIncomplete(t, err, false)
}

// The refund-leg read sends ALL THREE parameters payments requires, to the refund-leg path.
func TestTheRefundLegReadSendsBothKeysToTheRefundLegEndpoint(t *testing.T) {
	r := requestOf(t, http.StatusNotFound, `{"error":"refund leg not found"}`,
		func(p HTTPPayments) (MoneyEvidence, error) {
			return p.LookupRefundLeg(context.Background(), uuid.MustParse(testOrg), "src-key", "exchange-refund:x")
		})
	if r.err != nil {
		t.Fatalf("LookupRefundLeg: %v", r.err)
	}
	if r.evidence != Absent {
		t.Errorf("evidence = %v, want absent", r.evidence)
	}
	if got := r.req.URL.Path; got != "/internal/refund-legs" {
		t.Fatalf("path = %q, want /internal/refund-legs. A downgrade's money is NOT in "+
			"payment_operations, and asking that endpoint returns 404 — which looks exactly like "+
			"proof of safety and is not", got)
	}
	q := r.req.URL.Query()
	if q.Get("organizer_id") != testOrg || q.Get("source_idempotency_key") != "src-key" ||
		q.Get("refund_idempotency_key") != "exchange-refund:x" {
		t.Errorf("query = %v; payments requires all three — (organizer, source key) identifies a "+
			"charge that may carry many legs, and only the refund key picks this one", q)
	}
	assertPaymentsCredential(t, r.req)
}

// A completed refund leg is presence: the buyer got their money back.
func TestACompletedRefundLegIsPresence(t *testing.T) {
	for _, tc := range []struct{ name, body string }{
		{"confirmed", completedLeg + `,"confirmed_amount":1000,"confirmed_currency":"EUR"}`},
		{"completed before payments recorded confirmations", completedLeg + `}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := requestOf(t, http.StatusOK, tc.body, evidenceReads[1].call)
			if r.err != nil {
				t.Fatalf("LookupRefundLeg: %v", r.err)
			}
			if r.evidence != Present {
				t.Errorf("evidence = %v, want present", r.evidence)
			}
		})
	}
}

// Producer-valid refund legs (services/payments/internal/api/refund_leg.go), without the brace.
const (
	completedLeg = `{"completed":true,"amount":1000,"currency":"EUR"`
	boundLeg     = `{"completed":false,"amount":1000,"currency":"EUR"`
)

// A leg that payments cannot write is no evidence. Every row changes one property of a valid leg
// and names the rule that refuses it: the evidence alone cannot show which rule did.
func TestAnImpossibleRefundLegIsIndeterminate(t *testing.T) {
	const amountRule, currencyRule = "the amount is not positive", "the currency is not three uppercase letters"
	const boundRule, confirmationRule = "a bound leg has a confirmation", "the confirmation differs from the leg"
	for _, tc := range []struct{ name, body, rule string }{
		{"no completed", `{"amount":1000,"currency":"EUR"}`, "no completed member"},
		{"no amount", `{"completed":true,"currency":"EUR"}`, amountRule},
		{"amount 0", `{"completed":true,"amount":0,"currency":"EUR"}`, amountRule},
		{"negative amount", `{"completed":true,"amount":-1,"currency":"EUR"}`, amountRule},
		{"no currency", `{"completed":true,"amount":1000}`, currencyRule},
		{"lowercase currency", `{"completed":true,"amount":1000,"currency":"eur"}`, currencyRule},
		{"bound with a confirmed amount", boundLeg + `,"confirmed_amount":1000}`, boundRule},
		{"bound with a confirmed currency", boundLeg + `,"confirmed_currency":"EUR"}`, boundRule},
		{"confirmed with another amount", completedLeg + `,"confirmed_amount":999,"confirmed_currency":"EUR"}`, confirmationRule},
		{"confirmed with another currency", completedLeg + `,"confirmed_amount":1000,"confirmed_currency":"USD"}`, confirmationRule},
		{"only the confirmed amount", completedLeg + `,"confirmed_amount":1000}`, confirmationRule},
		{"only the confirmed currency", completedLeg + `,"confirmed_currency":"EUR"}`, confirmationRule},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := requestOf(t, http.StatusOK, tc.body, evidenceReads[1].call)
			want := "payments refund-leg read: " + tc.rule
			if r.evidence != Indeterminate || r.err == nil || r.err.Error() != want {
				t.Errorf("evidence = %v, err = %v; want indeterminate and %q", r.evidence, r.err, want)
			}
			wantIncomplete(t, r.err, false)
		})
	}
}

// A BOUND but uncompleted leg is indeterminate, not absent. Payments' own words: "a bound
// leg is money the buyer has not received back" — money is in flight either way.
func TestAnUncompletedRefundLegIsIndeterminateNotAbsent(t *testing.T) {
	r := requestOf(t, http.StatusOK, `{"completed":false,"amount":1000,"currency":"EUR"}`,
		func(p HTTPPayments) (MoneyEvidence, error) {
			return p.LookupRefundLeg(context.Background(), uuid.MustParse(testOrg), "s", "r")
		})
	if r.evidence == Absent {
		t.Fatal("a bound-but-uncompleted refund leg read as ABSENT. A leg exists, so money is " +
			"bound against this exchange; only a 404 means none ever was")
	}
	if r.evidence != Indeterminate || r.err == nil {
		t.Errorf("evidence = %v r.err = %v, want indeterminate with an error", r.evidence, r.err)
	}
	wantIncomplete(t, r.err, true)
}

// Only the 409 of inventory is a refusal. After any other failure the command does not know if the hold is released, so the
// two must stay apart (TKT-699).
func TestAReleaseAnswerIsClassified(t *testing.T) {
	hold := uuid.MustParse("55555555-5555-5555-5555-555555555555")
	release := func(url string) error {
		return NewHTTPInventory(url, "test-token", 5*time.Second).ReleaseHold(t.Context(), uuid.MustParse(testOrg), hold)
	}
	for _, tc := range []struct {
		status  int
		refused bool
		message string
	}{
		{http.StatusOK, false, ""},
		{http.StatusConflict, true, "inventory refused (409) the release of hold " + hold.String()},
		{http.StatusNotFound, false, "inventory answered 404 to the release of hold " + hold.String()},
		{http.StatusServiceUnavailable, false, "inventory answered 503 to the release of hold " + hold.String()},
	} {
		t.Run(fmt.Sprint(tc.status), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(tc.status) }))
			defer srv.Close()
			err := release(srv.URL)
			if got := errorText(err); got != tc.message || errors.Is(err, ErrReleaseRefused) != tc.refused {
				t.Errorf("release = %q, refused %t; want %q, %t", got, errors.Is(err, ErrReleaseRefused), tc.message, tc.refused)
			}
		})
	}
	t.Run("transport", func(t *testing.T) {
		srv := httptest.NewServer(http.NotFoundHandler())
		srv.Close()
		if err := release(srv.URL); err == nil || errors.Is(err, ErrReleaseRefused) {
			t.Errorf("release without a server = %v, want an error that is not ErrReleaseRefused", err)
		}
	})
}

func errorText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
