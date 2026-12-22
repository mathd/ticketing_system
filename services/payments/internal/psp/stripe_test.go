package psp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"
)

// All Stripe fixtures below are HAND-WRITTEN literal JSON — never marshalled from the
// adapter's own response structs. A fixture built from the type under test encodes the
// parser's own assumptions and cannot prove it parses a foreign Stripe payload (ADR-032,
// quality-practices §1). Each includes fields we do not parse (to prove the decoder
// tolerates unexpected keys) and omits fields that may be absent (latest_charge).

// A PaymentIntent confirmed with manual capture sits in requires_capture until captured.
const piRequiresCapture = `{
  "id": "pi_test_authonly",
  "object": "payment_intent",
  "amount": 1250,
  "amount_capturable": 1250,
  "amount_received": 0,
  "currency": "eur",
  "capture_method": "manual",
  "status": "requires_capture",
  "latest_charge": "ch_test_1",
  "some_future_field": {"nested": true},
  "metadata": {}
}`

// After capture, the PaymentIntent is succeeded.
const piSucceeded = `{
  "id": "pi_test_authonly",
  "object": "payment_intent",
  "amount": 1250,
  "amount_received": 1250,
  "currency": "eur",
  "status": "succeeded",
  "latest_charge": "ch_test_1"
}`

const cardDeclined = `{
  "error": {
    "code": "card_declined",
    "decline_code": "generic_decline",
    "message": "Your card was declined.",
    "type": "card_error"
  }
}`

// stripeStub is an httptest.Server recording the requests it received, so a test can assert
// the exact path/form/headers the adapter sent. handler maps "METHOD path" -> (status, body).
type stripeStub struct {
	srv      *httptest.Server
	requests []recordedReq
	routes   map[string]stubResp
}
type recordedReq struct {
	method, path, idempotencyKey, authUser string
	form                                   url.Values
	// query is the parsed URL query. The refund-list resolution (TKT-116) carries its
	// scoping in the query string, not the body, so asserting it needs this.
	query url.Values
}
type stubResp struct {
	status int
	body   string
}

func newStripeStub(t *testing.T, routes map[string]stubResp) *stripeStub {
	t.Helper()
	s := &stripeStub{routes: routes}
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		form, _ := url.ParseQuery(string(body))
		user, _, _ := r.BasicAuth()
		s.requests = append(s.requests, recordedReq{
			method: r.Method, path: r.URL.Path,
			idempotencyKey: r.Header.Get("Idempotency-Key"), authUser: user, form: form,
			query: r.URL.Query(),
		})
		key := r.Method + " " + r.URL.Path
		resp, ok := s.routes[key]
		if !ok {
			w.WriteHeader(500)
			_, _ = w.Write([]byte(`{"error":{"message":"stub: no route for ` + key + `","type":"invalid_request_error"}}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(resp.status)
		_, _ = w.Write([]byte(resp.body))
	}))
	t.Cleanup(s.srv.Close)
	return s
}

// assertOnlyRequest also proves that the answer came from route: the stub answers another route with
// an error that these tests cannot tell from a refusal that is not mapped.
func assertOnlyRequest(t *testing.T, stub *stripeStub, route string) {
	t.Helper()
	if len(stub.requests) != 1 || stub.requests[0].method+" "+stub.requests[0].path != route {
		t.Errorf("requests = %+v, want %s alone", stub.requests, route)
	}
}

func newStripeForStub(stub *stripeStub) *Stripe {
	return NewStripe("sk_test_dummy", stub.srv.URL, stub.srv.Client())
}

// Authorize on the charge path does confirm-then-capture INTERNALLY (plan-final F2): the
// manual-capture PaymentIntent is created (requires_capture), then captured, so the charge
// handler observes Captured exactly as it did with the fake — no charge-handler change, no
// stranded auth. Two Stripe calls, one Result.
func TestStripeAuthorizeConfirmsThenCaptures(t *testing.T) {
	stub := newStripeStub(t, map[string]stubResp{
		"POST /v1/payment_intents":                          {200, piRequiresCapture},
		"POST /v1/payment_intents/pi_test_authonly/capture": {200, piSucceeded},
	})
	s := newStripeForStub(stub)
	got, err := s.Authorize(context.Background(), AuthorizeRequest{
		OrganizerID: "org", OrderID: "ord", BuyerID: "buy",
		Amount: 1250, Currency: "EUR", PaymentToken: "pm_card_visa", IdempotencyKey: "idem-charge-1",
	})
	if err != nil {
		t.Fatalf("Authorize: %v", err)
	}
	// Confirmed is compared by VALUE below rather than folded into this struct equality:
	// Result carries a *ConfirmedMoney (TKT-257), and `got != want` on a pointer field
	// compares addresses, so a struct literal here would fail against an equal value.
	want := Result{Outcome: Captured, Captured: true, Authorized: true, ProviderRef: "pi_test_authonly", ProviderChargeRef: "ch_test_1"}
	gotSansMoney := got
	gotSansMoney.Confirmed = nil
	if gotSansMoney != want {
		t.Fatalf("Authorize\n got=%+v\nwant=%+v", gotSansMoney, want)
	}
	// The capture response (piSucceeded) reports amount_received 1250 in eur, and the
	// adapter must carry Stripe's OWN figure rather than the 1250 we asked for — the two
	// agree here, which is why this assertion is regression cover and the divergence tests
	// in stripe_confirmed_test.go are what prove the mechanism.
	if got.Confirmed == nil || *got.Confirmed != (ConfirmedMoney{Amount: 1250, Currency: "EUR"}) {
		t.Fatalf("want confirmed 1250 EUR from the PaymentIntent, got %+v", got.Confirmed)
	}
	if err := got.Validate(); err != nil {
		t.Fatalf("result failed Validate: %v", err)
	}
	// Verify the wire: create carried lowercase currency, manual capture, confirm, the pm,
	// and the idempotency key; capture reused the same idempotency key derivation.
	if len(stub.requests) != 2 {
		t.Fatalf("want 2 Stripe calls (create+capture), got %d", len(stub.requests))
	}
	create := stub.requests[0]
	if create.form.Get("currency") != "eur" {
		t.Errorf("currency not lowercased outbound: %q", create.form.Get("currency"))
	}
	if create.form.Get("capture_method") != "manual" || create.form.Get("confirm") != "true" {
		t.Errorf("create missing manual/confirm: %v", create.form)
	}
	if create.form.Get("amount") != "1250" || create.form.Get("payment_method") != "pm_card_visa" {
		t.Errorf("create amount/pm wrong: %v", create.form)
	}
	if create.idempotencyKey == "" || create.authUser != "sk_test_dummy" {
		t.Errorf("create idem/auth wrong: idem=%q auth=%q", create.idempotencyKey, create.authUser)
	}
}

// A card decline on create is terminal-no-side-effect, mapped to Declined — unchanged
// charge-handler semantics (402).
func TestStripeAuthorizeDeclineIsTerminal(t *testing.T) {
	stub := newStripeStub(t, map[string]stubResp{
		"POST /v1/payment_intents": {402, cardDeclined},
	})
	s := newStripeForStub(stub)
	got, err := s.Authorize(context.Background(), AuthorizeRequest{
		OrganizerID: "org", OrderID: "ord", BuyerID: "buy",
		Amount: 1250, Currency: "EUR", PaymentToken: "pm_card_chargeDeclined", IdempotencyKey: "idem-d",
	})
	if err != nil {
		t.Fatalf("decline should be a normal Result, not an error: %v", err)
	}
	if got.Outcome != Declined || !got.TerminalNoSideEffect {
		t.Fatalf("want Declined+terminal, got %+v", got)
	}
	if err := got.Validate(); err != nil {
		t.Fatalf("decline result failed Validate: %v", err)
	}
	// A decline must NOT have attempted a capture.
	if len(stub.requests) != 1 {
		t.Fatalf("decline must not capture; got %d calls", len(stub.requests))
	}
}

// missingPaymentMethodBody is a hand-written answer of Stripe for a payment method that does not
// exist. Its message names the method, as the real one does.
const missingPaymentMethodBody = `{
  "error": {
    "code": "resource_missing",
    "doc_url": "https://stripe.com/docs/error-codes/resource-missing",
    "message": "No such PaymentMethod: 'pm_gone'",
    "param": "payment_method",
    "type": "invalid_request_error"
  }
}`

// Authorize reports a missing payment method only for the exact answer of ADR-032. Each near miss
// satisfies the other predicates, so only its own can refuse it.
func TestStripeAuthorizeMapsAMissingPaymentMethod(t *testing.T) {
	replace := func(old, new string) string {
		if strings.Count(missingPaymentMethodBody, old) != 1 {
			t.Fatalf("the fixture does not hold %s once", old)
		}
		return strings.Replace(missingPaymentMethodBody, old, new, 1)
	}
	const param = `"param": "payment_method"`
	for _, tc := range []struct {
		name   string
		answer stubResp
		mapped bool
	}{
		{"payment_intent absent", stubResp{400, missingPaymentMethodBody}, true},
		{"payment_intent null", stubResp{400, replace(param, param+`, "payment_intent": null`)}, true},
		{"another status", stubResp{404, missingPaymentMethodBody}, false},
		{"another type", stubResp{400, replace("invalid_request_error", "idempotency_error")}, false},
		{"another code", stubResp{400, replace(`"code": "resource_missing"`, `"code": "parameter_invalid_empty"`)}, false},
		{"another param", stubResp{400, replace(param, `"param": "customer"`)}, false},
		{"payment_intent present", stubResp{400, replace(param, param+`, "payment_intent": {"id": "pi_made", "status": "requires_payment_method"}`)}, false},
		// The decoder fills the other members before it refuses this one.
		{"message is an object", stubResp{400, replace(`"No such PaymentMethod: 'pm_gone'"`, `{"text": "No such PaymentMethod: 'pm_gone'"}`)}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stub := newStripeStub(t, map[string]stubResp{"POST /v1/payment_intents": tc.answer})
			got, err := newStripeForStub(stub).Authorize(context.Background(), AuthorizeRequest{
				Amount: 1250, Currency: "EUR", PaymentToken: "pm_gone", IdempotencyKey: "idem-gone",
			})
			if err == nil {
				t.Fatal("error = nil, want one")
			}
			if mapped := errors.Is(err, ErrInvalidToken); mapped != tc.mapped {
				t.Errorf("errors.Is(ErrInvalidToken) = %v, want %v: %v", mapped, tc.mapped, err)
			}
			if tc.mapped && err.Error() != "stripe: no such payment method: psp: invalid payment token" {
				t.Errorf("error = %q, want the fixed text with neither the token nor the message", err)
			}
			if got != (Result{Outcome: Unknown}) {
				t.Errorf("result = %+v, want unknown alone", got)
			}
			assertOnlyRequest(t, stub, "POST /v1/payment_intents")
		})
	}
}

// The transport sends a create again when a reused connection closes before the answer starts. The
// refusal then answers the second create only, and the first one can have made an intent.
func TestStripeMissingPaymentMethodAfterAResendStaysUnknown(t *testing.T) {
	var creates []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := io.ReadAll(r.Body); err != nil {
			t.Errorf("read the request: %v", err)
		}
		if r.Method == http.MethodGet {
			_, _ = w.Write([]byte(piRequiresCapture)) // leaves an idle connection to reuse
			return
		}
		creates = append(creates, r.Method+" "+r.URL.Path+" "+r.Header.Get("Idempotency-Key"))
		if len(creates) == 1 {
			conn, _, err := http.NewResponseController(w).Hijack()
			if err != nil {
				t.Errorf("hijack: %v", err)
				return
			}
			_ = conn.Close()
			return
		}
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(missingPaymentMethodBody))
	}))
	t.Cleanup(srv.Close)
	s := NewStripe("sk_test_dummy", srv.URL, srv.Client())
	if _, err := s.Status(context.Background(), StatusRequest{ProviderRef: "pi_test_authonly"}); err != nil {
		t.Fatal(err)
	}

	got, err := s.Authorize(context.Background(), AuthorizeRequest{
		Amount: 1250, Currency: "EUR", PaymentToken: "pm_gone", IdempotencyKey: "idem-resent",
	})
	if want := "POST /v1/payment_intents idem-resent"; !slices.Equal(creates, []string{want, want}) {
		t.Fatalf("creates = %v, want two of %s", creates, want)
	}
	if err == nil || errors.Is(err, ErrInvalidToken) {
		t.Errorf("errors.Is(ErrInvalidToken) = %v, want false with an error: %v", errors.Is(err, ErrInvalidToken), err)
	}
	if got != (Result{Outcome: Unknown}) {
		t.Errorf("result = %+v, want unknown alone", got)
	}
}

// The same answer to another request says nothing about a charge: a status replay can follow a create
// that worked, and the other calls name no payment method.
func TestStripeMissingPaymentMethodIsNotEvidenceOutsideAuthorize(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name, route string
		call        func(*Stripe) (Result, error)
	}{
		{"status replay", "POST /v1/payment_intents", func(s *Stripe) (Result, error) {
			return s.Status(ctx, StatusRequest{Amount: 1250, Currency: "EUR", PaymentToken: "pm_gone", IdempotencyKey: "idem-gone"})
		}},
		{"void", "POST /v1/payment_intents/pi_x/cancel", func(s *Stripe) (Result, error) { return s.Void(ctx, "pi_x", "k") }},
		{"refund listing", "GET /v1/refunds", func(s *Stripe) (Result, error) { return s.Refund(ctx, "pi_x", "k", 1250, "EUR") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stub := newStripeStub(t, map[string]stubResp{tc.route: {400, missingPaymentMethodBody}})
			got, err := tc.call(newStripeForStub(stub))
			if err == nil || errors.Is(err, ErrInvalidToken) {
				t.Errorf("ErrInvalidToken = %v, want false with an error: %v", errors.Is(err, ErrInvalidToken), err)
			}
			if got != (Result{Outcome: Unknown}) {
				t.Errorf("result = %+v, want unknown alone", got)
			}
			assertOnlyRequest(t, stub, tc.route)
		})
	}
}

// A transport failure (no HTTP response) is Unknown, never terminal — recovery must not
// release a claim on it (ADR-016 §Dec3). Simulated by pointing the adapter at a closed server.
func TestStripeAuthorizeTransportFailureIsUnknown(t *testing.T) {
	stub := newStripeStub(t, nil)
	baseURL := stub.srv.URL
	stub.srv.Close() // now connections fail
	s := NewStripe("sk_test_dummy", baseURL, http.DefaultClient)
	got, err := s.Authorize(context.Background(), AuthorizeRequest{
		OrganizerID: "org", OrderID: "ord", BuyerID: "buy",
		Amount: 1250, Currency: "EUR", PaymentToken: "pm", IdempotencyKey: "idem-t",
	})
	if err == nil {
		t.Fatal("transport failure should return a non-nil error")
	}
	if got.Outcome != Unknown || got.TerminalNoSideEffect {
		t.Fatalf("want Unknown+non-terminal, got %+v", got)
	}
	if err := got.Validate(); err != nil {
		t.Fatalf("unknown result failed Validate: %v", err)
	}
}

// ---- refund-list fixtures (TKT-116) ----
// Hand-written literals, as above: a list built by marshalling stripeRefund would encode
// the adapter's own field set and could not prove it reads a foreign payload.

// The compensation's own refund, already settled by Stripe on an attempt whose response we
// lost. metadata.compensation_key is what makes it OURS rather than a dashboard refund.
const refundListSettled = `{
  "object": "list",
  "url": "/v1/refunds",
  "has_more": false,
  "data": [
    {"id": "re_lost_1", "object": "refund", "amount": 1250, "currency": "eur",
     "status": "succeeded", "payment_intent": "pi_test_authonly", "charge": "ch_test_1",
     "reason": null, "metadata": {"compensation_key": "psp-comp-v1:deadbeef"},
     "some_future_field": {"nested": true}}
  ]
}`

const refundListEmpty = `{"object":"list","url":"/v1/refunds","has_more":false,"data":[]}`

// A refund the provider accepted but has not settled: resolution must surface it as
// pending (so the caller persists the re_), never as a reason to submit a second refund.
const refundListPending = `{
  "object": "list", "has_more": false,
  "data": [{"id": "re_lost_2", "object": "refund", "amount": 1250, "currency": "eur",
            "status": "pending", "payment_intent": "pi_test_authonly",
            "metadata": {"compensation_key": "psp-comp-v1:deadbeef"}}]
}`

// A refund that FAILED: the money did not come back. Re-submitting would be a fresh money
// movement decided by a heuristic, so the adapter stays unresolved and a human reconciles.
const refundListFailed = `{
  "object": "list", "has_more": false,
  "data": [{"id": "re_lost_3", "object": "refund", "amount": 1250, "currency": "eur",
            "status": "failed", "payment_intent": "pi_test_authonly",
            "failure_reason": "expired_or_canceled_card",
            "metadata": {"compensation_key": "psp-comp-v1:deadbeef"}}]
}`

// Someone refunded this PaymentIntent from the Stripe dashboard: no compensation_key, so it
// is NOT ours and must not be adopted as a payments-owned compensation.
const refundListForeignOnly = `{
  "object": "list", "has_more": false,
  "data": [{"id": "re_dashboard", "object": "refund", "amount": 1250, "currency": "eur",
            "status": "succeeded", "payment_intent": "pi_test_authonly", "metadata": {}}]
}`

// A settled refund whose response was lost leaves NO re_ reference to retrieve. Past
// Stripe's ~24h idempotency retention the same key would submit a SECOND refund, which
// fails as already-fully-refunded and wedges the compensation forever (TKT-116, ADR-032
// §Status/replay: the retention window is a hard deadline, not a retry budget). So Refund
// RESOLVES first — it lists the PaymentIntent's refunds and adopts its own.
func TestStripeRefundResolvesExistingRefundInsteadOfResubmitting(t *testing.T) {
	stub := newStripeStub(t, map[string]stubResp{"GET /v1/refunds": {200, refundListSettled}})
	s := newStripeForStub(stub)
	got, err := s.Refund(context.Background(), "pi_test_authonly", "psp-comp-v1:deadbeef", 1250, "EUR")
	if err != nil {
		t.Fatalf("Refund: %v", err)
	}
	if got.Outcome != Refunded || got.ProviderRef != "re_lost_1" {
		t.Fatalf("want the ALREADY-SETTLED refund adopted, got %+v", got)
	}
	if err := got.Validate(); err != nil {
		t.Fatalf("resolved refund failed Validate: %v", err)
	}
	// The whole point: no second refund was created.
	for _, req := range stub.requests {
		if req.method == http.MethodPost {
			t.Fatalf("resolution must not POST a refund, got %s %s form=%v", req.method, req.path, req.form)
		}
	}
	if n := len(stub.requests); n != 1 {
		t.Fatalf("want exactly one list call, got %d requests", n)
	}
	if q := stub.requests[0].query; q.Get("payment_intent") != "pi_test_authonly" {
		t.Errorf("list not scoped to the PaymentIntent: %v", q)
	}
}

// A pending refund found by resolution is still pending: the caller persists its re_ and
// retrieves it later. It must NOT become a second POST.
func TestStripeRefundResolutionSurfacesPendingWithoutResubmitting(t *testing.T) {
	stub := newStripeStub(t, map[string]stubResp{"GET /v1/refunds": {200, refundListPending}})
	s := newStripeForStub(stub)
	got, err := s.Refund(context.Background(), "pi_test_authonly", "psp-comp-v1:deadbeef", 1250, "EUR")
	if !errors.Is(err, ErrRefundPending) {
		t.Fatalf("want ErrRefundPending, got %v (%+v)", err, got)
	}
	if got.ProviderRef != "re_lost_2" {
		t.Fatalf("pending resolution must carry the re_ so the caller can persist it: %+v", got)
	}
	if len(stub.requests) != 1 {
		t.Fatalf("pending resolution must not submit: %d requests", len(stub.requests))
	}
}

// A FAILED refund found during resolution is terminal and carries the re_ reference. It
// does not license a re-submit; the platform never re-submits one (ADR-032 §Refund rule 3, TKT-347).
func TestStripeRefundResolutionFailsClosedOnAFailedRefund(t *testing.T) {
	stub := newStripeStub(t, map[string]stubResp{"GET /v1/refunds": {200, refundListFailed}})
	s := newStripeForStub(stub)
	got, err := s.Refund(context.Background(), "pi_test_authonly", "psp-comp-v1:deadbeef", 1250, "EUR")
	if err == nil || err.Error() != "psp: refund failed" {
		t.Fatalf("a failed refund must be a terminal refusal, got %v (%+v)", err, got)
	}
	if got.Outcome == Refunded {
		t.Fatalf("failed refund must never map to Refunded: %+v", got)
	}
	if len(stub.requests) != 1 || stub.requests[0].method != http.MethodGet {
		t.Fatalf("want exactly one list call and no submit, got %+v", stub.requests)
	}
	if got.ProviderRef != "re_lost_3" {
		t.Fatalf("the failed refund's ref is the evidence a human reconciles from: %+v", got)
	}
}

func TestStripeRefundPostSurfacesFailedAndCanceledAsTerminal(t *testing.T) {
	for _, status := range []string{"failed", "canceled"} {
		t.Run(status, func(t *testing.T) {
			const refundList = `{"object":"list","data":[],"has_more":false}`
			const refundID = "re_post_terminal"
			refund := `{"id":"` + refundID + `","object":"refund","amount":1250,"currency":"eur","status":"` + status + `","payment_intent":"pi_test_authonly"}`
			stub := newStripeStub(t, map[string]stubResp{
				"GET /v1/refunds":  {200, refundList},
				"POST /v1/refunds": {200, refund},
			})
			s := newStripeForStub(stub)
			_, err := s.Refund(context.Background(), "pi_test_authonly", "psp-comp-v1:deadbeef", 1250, "EUR")
			var terminal *RefundFailedError
			if !errors.Is(err, ErrRefundFailed) || !errors.As(err, &terminal) || terminal.ProviderRef != refundID {
				t.Fatalf("Refund error = %v, want ErrRefundFailed carrying %s", err, refundID)
			}
			posts := 0
			for _, req := range stub.requests {
				if req.method == http.MethodPost {
					posts++
					if req.path != "/v1/refunds" {
						t.Errorf("POST path = %q, want /v1/refunds", req.path)
					}
				}
			}
			if posts != 1 {
				t.Fatalf("POST count = %d, want exactly 1; requests=%+v", posts, stub.requests)
			}
		})
	}
}

func TestMapRefundStatusClassifiesTerminalAndNonTerminalStatuses(t *testing.T) {
	for _, tc := range []struct {
		status  string
		wantErr string
		wantOut Outcome
	}{
		{status: "failed", wantErr: "psp: refund failed", wantOut: Unknown},
		{status: "canceled", wantErr: "psp: refund failed", wantOut: Unknown},
		{status: "pending", wantErr: ErrRefundPending.Error(), wantOut: Unknown},
		{status: "succeeded", wantOut: Refunded},
		{status: "requires_action", wantErr: `stripe refund not settled: status "requires_action"`, wantOut: Unknown},
		{status: "", wantErr: `stripe refund not settled: status ""`, wantOut: Unknown},
	} {
		t.Run(tc.status, func(t *testing.T) {
			got, err := mapRefundStatus(stripeRefund{ID: "re_status", Status: tc.status})
			if got.Outcome != tc.wantOut {
				t.Fatalf("Outcome = %v, want %v", got.Outcome, tc.wantOut)
			}
			if got.ProviderRef != "re_status" {
				t.Fatalf("ProviderRef = %q, want re_status", got.ProviderRef)
			}
			if tc.wantErr == "" && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if tc.wantErr != "" && (err == nil || err.Error() != tc.wantErr) {
				t.Fatalf("error = %v, want %q", err, tc.wantErr)
			}
			if tc.status == "failed" || tc.status == "canceled" {
				var terminal *RefundFailedError
				if !errors.Is(err, ErrRefundFailed) || !errors.As(err, &terminal) || terminal.ProviderRef != "re_status" {
					t.Fatalf("terminal error = %v, want ErrRefundFailed carrying re_status", err)
				}
			}
		})
	}
}

// A refund created outside this system carries no compensation_key. Adopting it would
// fabricate a payments-owned fact for money we did not move (ADR-032 §the externally
// released hold: no fact is fabricated for an out-of-band provider action).
func TestStripeRefundResolutionIgnoresForeignRefunds(t *testing.T) {
	stub := newStripeStub(t, map[string]stubResp{
		"GET /v1/refunds":         {200, refundListForeignOnly},
		"POST /v1/refunds":        {200, `{"id":"re_ours","object":"refund","amount":1250,"currency":"eur","status":"succeeded","payment_intent":"pi_test_authonly","metadata":{"compensation_key":"psp-comp-v1:deadbeef"}}`},
		"GET /v1/refunds/re_ours": {200, `{"id":"re_ours","object":"refund","amount":1250,"currency":"eur","status":"succeeded","payment_intent":"pi_test_authonly","metadata":{"compensation_key":"psp-comp-v1:deadbeef"}}`},
	})
	s := newStripeForStub(stub)
	got, err := s.Refund(context.Background(), "pi_test_authonly", "psp-comp-v1:deadbeef", 1250, "EUR")
	if err != nil {
		t.Fatalf("Refund: %v", err)
	}
	if got.ProviderRef != "re_ours" {
		t.Fatalf("a dashboard refund must not be adopted; want our own re_, got %+v", got)
	}
	if len(stub.requests) != 3 || stub.requests[0].method != http.MethodGet || stub.requests[1].method != http.MethodPost ||
		stub.requests[2].method != http.MethodGet || stub.requests[2].path != "/v1/refunds/re_ours" {
		t.Fatalf("want list, submit, then a re-read of the submitted refund; got %+v", stub.requests)
	}
}

// The listing must be CONCLUSIVE before a refund is submitted. A provider error while
// listing proves nothing about whether a refund exists, so submitting on it could
// double-refund: fail closed instead.
func TestStripeRefundDoesNotSubmitWhenTheListingFails(t *testing.T) {
	stub := newStripeStub(t, map[string]stubResp{
		"GET /v1/refunds":  {500, `{"error":{"message":"stripe is down","type":"api_error"}}`},
		"POST /v1/refunds": {200, `{"id":"re_never","object":"refund","status":"succeeded"}`},
	})
	s := newStripeForStub(stub)
	got, err := s.Refund(context.Background(), "pi_test_authonly", "psp-comp-v1:deadbeef", 1250, "EUR")
	if err == nil {
		t.Fatalf("an inconclusive listing must not resolve: %+v", got)
	}
	if got.Outcome == Refunded {
		t.Fatalf("must not claim Refunded on a failed listing: %+v", got)
	}
	for _, req := range stub.requests {
		if req.method == http.MethodPost {
			t.Fatalf("must not submit a refund after an inconclusive listing")
		}
	}
}

// Refund maps a succeeded Stripe refund to the Refunded outcome (money moved back, NOT
// terminal-no-side-effect). Uses the payment_intent ref. The empty list is what proves no
// refund exists yet and licenses the POST (TKT-116).
func TestStripeRefundSucceeded(t *testing.T) {
	const refundOK = `{"id":"re_test_1","object":"refund","amount":1250,"currency":"eur","status":"succeeded","payment_intent":"pi_test_authonly","charge":"ch_test_1"}`
	stub := newStripeStub(t, map[string]stubResp{
		"GET /v1/refunds":           {200, refundListEmpty},
		"POST /v1/refunds":          {200, refundOK},
		"GET /v1/refunds/re_test_1": {200, refundOK},
	})
	s := newStripeForStub(stub)
	got, err := s.Refund(context.Background(), "pi_test_authonly", "psp-comp-v1:deadbeef", 1250, "EUR")
	if err != nil {
		t.Fatalf("Refund: %v", err)
	}
	if got.Outcome != Refunded || got.TerminalNoSideEffect || got.ProviderRef != "re_test_1" {
		t.Fatalf("want Refunded+non-terminal+re_, got %+v", got)
	}
	if err := got.Validate(); err != nil {
		t.Fatalf("refund result failed Validate: %v", err)
	}
	if stub.requests[0].method != http.MethodGet {
		t.Fatalf("the list must precede the submit, got %s first", stub.requests[0].method)
	}
	req := stub.requests[1]
	if req.form.Get("payment_intent") != "pi_test_authonly" || req.form.Get("amount") != "1250" {
		t.Errorf("refund form wrong: %v", req.form)
	}
	// Without this metadata the refund is unrecognizable on a later resolution pass —
	// the stamp is what makes the whole convergence work.
	if req.form.Get("metadata[compensation_key]") != "psp-comp-v1:deadbeef" {
		t.Errorf("refund not stamped with its compensation key: %v", req.form)
	}
	if req.idempotencyKey != "psp-comp-v1:deadbeef" {
		t.Errorf("refund idempotency key not passed through: %q", req.idempotencyKey)
	}
}

// The adapter's default client must be BOUNDED. It was http.DefaultClient — no timeout at
// all — on the outermost leg of the money path, so a hung Stripe call could outlive
// commerce's 2-minute recovery grace period (TKT-116).
func TestNewStripeDefaultClientIsBounded(t *testing.T) {
	s := NewStripe("sk_test_dummy", "https://api.stripe.com", nil)
	if s.client.Timeout <= 0 {
		t.Fatal("NewStripe's default client has no timeout")
	}
	if s.client.Timeout >= 2*time.Minute {
		t.Fatalf("default timeout %s does not bound below the recovery grace period", s.client.Timeout)
	}

	// The redirect rule belongs to the adapter. A caller can pass http.DefaultClient.
	t.Run("a caller's client", func(t *testing.T) {
		caller := &http.Client{Timeout: 7 * time.Second}
		s := NewStripe("sk_test_dummy", "https://api.stripe.com", caller)
		if caller.CheckRedirect != nil {
			t.Error("the caller's CheckRedirect changed")
		}
		if s.client.Timeout != caller.Timeout {
			t.Errorf("timeout = %s, want %s", s.client.Timeout, caller.Timeout)
		}
	})
}

// The secret key rides on every request as Basic auth, so a plaintext base URL is a
// credential on the wire. The loopback exemption is what lets every other test in this
// file point at httptest — it must not stretch to a routable host.
func TestNewStripeRefusesPlaintextBaseURL(t *testing.T) {
	for _, allowed := range []string{"https://api.stripe.com", "http://127.0.0.1:9999", "http://localhost:9999", "http://[::1]:9999"} {
		if !secureBaseURL(allowed) {
			t.Errorf("secureBaseURL(%q) = false, want true", allowed)
		}
	}
	for _, refused := range []string{"http://api.stripe.com", "http://192.168.1.10:9999", "http://localhost.evil.test", "ftp://api.stripe.com", "://nonsense"} {
		if secureBaseURL(refused) {
			t.Errorf("secureBaseURL(%q) = true, want false", refused)
		}
	}
	defer func() {
		if recover() == nil {
			t.Fatal("NewStripe accepted a plaintext base URL")
		}
	}()
	NewStripe("sk_test_dummy", "http://api.stripe.com", nil)
}

// A refund still pending must NOT be reported as Refunded (the journal is append-only; a
// later 'failed' can't be retracted — plan-final A7). Pending surfaces as a non-terminal
// error so the caller keeps the compensation bound and retries.
func TestStripeRefundPendingIsNotDone(t *testing.T) {
	const refundPending = `{"id":"re_test_2","object":"refund","amount":1250,"currency":"eur","status":"pending","payment_intent":"pi_x"}`
	stub := newStripeStub(t, map[string]stubResp{
		"GET /v1/refunds":  {200, refundListEmpty},
		"POST /v1/refunds": {200, refundPending},
	})
	s := newStripeForStub(stub)
	got, err := s.Refund(context.Background(), "pi_x", "k", 1250, "EUR")
	if err == nil {
		t.Fatal("a pending refund must be a non-terminal error, not a Refunded Result")
	}
	if got.Outcome == Refunded {
		t.Fatalf("pending must not map to Refunded: %+v", got)
	}
}

// Void cancels an uncaptured authorization -> Voided (terminal-no-side-effect: nothing moved).
func TestStripeVoidSucceeded(t *testing.T) {
	const canceled = `{"id":"pi_test_authonly","object":"payment_intent","status":"canceled","currency":"eur"}`
	stub := newStripeStub(t, map[string]stubResp{"POST /v1/payment_intents/pi_test_authonly/cancel": {200, canceled}})
	s := newStripeForStub(stub)
	got, err := s.Void(context.Background(), "pi_test_authonly", "psp-comp-v1:void1")
	if err != nil {
		t.Fatalf("Void: %v", err)
	}
	if got.Outcome != Voided || !got.TerminalNoSideEffect {
		t.Fatalf("want Voided+terminal, got %+v", got)
	}
	if err := got.Validate(); err != nil {
		t.Fatalf("void result failed Validate: %v", err)
	}
}

// Status maps requires_capture->Authorized and succeeded->Captured via GET retrieve.
func TestStripeStatusMapsState(t *testing.T) {
	stub := newStripeStub(t, map[string]stubResp{"GET /v1/payment_intents/pi_test_authonly": {200, piRequiresCapture}})
	s := newStripeForStub(stub)
	got, err := s.Status(context.Background(), StatusRequest{ProviderRef: "pi_test_authonly"})
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if got.Outcome != Authorized {
		t.Fatalf("want Authorized from requires_capture, got %+v", got)
	}
}

// Status with no ProviderRef replays the original create under the SAME idempotency key
// (crash-safe replay, ADR-032 §Status/replay) — never a fresh key, never a duplicate charge.
func TestStripeStatusReplaysUnderSameKey(t *testing.T) {
	stub := newStripeStub(t, map[string]stubResp{"POST /v1/payment_intents": {200, piRequiresCapture}})
	s := newStripeForStub(stub)
	_, err := s.Status(context.Background(), StatusRequest{
		ProviderRef: "", IdempotencyKey: "idem-original", Amount: 1250, Currency: "EUR", PaymentToken: "pm_card_visa",
	})
	if err != nil {
		t.Fatalf("Status replay: %v", err)
	}
	if len(stub.requests) != 1 || stub.requests[0].method != http.MethodPost {
		t.Fatalf("replay should POST create, got %+v", stub.requests)
	}
	if stub.requests[0].idempotencyKey != "idem-original" {
		t.Fatalf("replay must reuse the ORIGINAL idempotency key, got %q", stub.requests[0].idempotencyKey)
	}
	if strings.HasSuffix(stub.requests[0].path, "/capture") {
		t.Fatal("replay must not capture — it only re-creates to learn the outcome")
	}
}

// The charge reference (ch_) rides latest_charge on the captured PaymentIntent; the
// adapter surfaces it as ProviderChargeRef so the store can persist both pi_ and ch_
// (ADR-032 §provider reference identity). A PaymentIntent without latest_charge (or
// null) simply yields an empty ChargeRef — never an error.
func TestStripeCaptureExtractsChargeRef(t *testing.T) {
	stub := newStripeStub(t, map[string]stubResp{
		"POST /v1/payment_intents":                          {200, piRequiresCapture},
		"POST /v1/payment_intents/pi_test_authonly/capture": {200, piSucceeded},
	})
	s := newStripeForStub(stub)
	got, err := s.Authorize(context.Background(), AuthorizeRequest{
		OrganizerID: "org", OrderID: "ord", BuyerID: "buy",
		Amount: 1250, Currency: "EUR", PaymentToken: "pm_card_visa", IdempotencyKey: "idem-ch-1",
	})
	if err != nil {
		t.Fatalf("Authorize: %v", err)
	}
	if got.ProviderChargeRef != "ch_test_1" {
		t.Fatalf("want ProviderChargeRef ch_test_1 from latest_charge, got %q", got.ProviderChargeRef)
	}
	// null latest_charge: hand-written literal with explicit null — parses, empty ref.
	const piNullCharge = `{"id":"pi_nl","object":"payment_intent","status":"succeeded","currency":"eur","latest_charge":null}`
	stub2 := newStripeStub(t, map[string]stubResp{"GET /v1/payment_intents/pi_nl": {200, piNullCharge}})
	s2 := newStripeForStub(stub2)
	got2, err := s2.Status(context.Background(), StatusRequest{ProviderRef: "pi_nl"})
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if got2.ProviderChargeRef != "" {
		t.Fatalf("null latest_charge must yield empty ChargeRef, got %q", got2.ProviderChargeRef)
	}
}

// 429 and 5xx mean the request may have reached Stripe: ambiguous, never terminal, never
// Declined (plan-final A1/A2, ADR-016 §Dec3).
func TestStripeRateLimitAndServerErrorsAreUnknown(t *testing.T) {
	for name, resp := range map[string]stubResp{
		"rate limited":            {429, `{"error":{"message":"Too many requests","type":"rate_limit_error"}}`},
		"server error":            {500, `{"error":{"message":"boom","type":"api_error"}}`},
		"bad gateway no envelope": {502, `<html>bad gateway</html>`},
	} {
		t.Run(name, func(t *testing.T) {
			stub := newStripeStub(t, map[string]stubResp{"POST /v1/payment_intents": resp})
			s := newStripeForStub(stub)
			got, err := s.Authorize(context.Background(), AuthorizeRequest{
				Amount: 100, Currency: "EUR", PaymentToken: "pm", IdempotencyKey: "idem-u",
			})
			if err == nil {
				t.Fatal("ambiguous provider failure must surface an error")
			}
			if got.Outcome != Unknown || got.TerminalNoSideEffect {
				t.Fatalf("want Unknown+non-terminal, got %+v", got)
			}
		})
	}
}

// A capture-stage failure is NEVER terminal Declined: createIntent already succeeded, so a
// live authorization exists at Stripe holding the customer's funds. Mapping it Declined
// would record "no side effect" while money is held AND drop the pi_ identity needed to
// void it (ai-review A1). It must stay Unknown, with the ProviderRef preserved.
func TestStripeCaptureFailureIsUnknownAndKeepsProviderRef(t *testing.T) {
	stub := newStripeStub(t, map[string]stubResp{
		"POST /v1/payment_intents":                          {200, piRequiresCapture},
		"POST /v1/payment_intents/pi_test_authonly/capture": {402, cardDeclined},
	})
	s := newStripeForStub(stub)
	got, err := s.Authorize(context.Background(), AuthorizeRequest{
		Amount: 1250, Currency: "EUR", PaymentToken: "pm_card_visa", IdempotencyKey: "idem-capfail",
	})
	if err == nil {
		t.Fatal("a failed capture of a live authorization must surface an error")
	}
	if got.Outcome != Unknown || got.TerminalNoSideEffect {
		t.Fatalf("capture failure must be Unknown+non-terminal (a hold exists), got %+v", got)
	}
	if got.ProviderRef != "pi_test_authonly" {
		t.Fatalf("capture failure must preserve the pi_ identity for recovery, got %q", got.ProviderRef)
	}
}

// Status dispatches a re_ provider ref to the refund object (ai-review B3): a pending
// refund is resolved by RETRIEVING it — re-POSTing /v1/refunds under the same idempotency
// key would replay Stripe's original "pending" snapshot forever (and after key expiry,
// mint a SECOND refund). succeeded -> Refunded; pending -> ErrRefundPending.
func TestStripeStatusResolvesRefundRef(t *testing.T) {
	const refundDone = `{"id":"re_test_9","object":"refund","amount":1250,"currency":"eur","status":"succeeded","payment_intent":"pi_x","charge":"ch_x"}`
	stub := newStripeStub(t, map[string]stubResp{"GET /v1/refunds/re_test_9": {200, refundDone}})
	s := newStripeForStub(stub)
	got, err := s.Status(context.Background(), StatusRequest{ProviderRef: "re_test_9"})
	if err != nil {
		t.Fatalf("Status(re_): %v", err)
	}
	if got.Outcome != Refunded || got.ProviderRef != "re_test_9" {
		t.Fatalf("want Refunded re_test_9, got %+v", got)
	}
	const refundStillPending = `{"id":"re_test_10","object":"refund","amount":1250,"currency":"eur","status":"pending"}`
	stub2 := newStripeStub(t, map[string]stubResp{"GET /v1/refunds/re_test_10": {200, refundStillPending}})
	s2 := newStripeForStub(stub2)
	got2, err := s2.Status(context.Background(), StatusRequest{ProviderRef: "re_test_10"})
	if !errors.Is(err, ErrRefundPending) {
		t.Fatalf("pending refund retrieve must be ErrRefundPending, got %v", err)
	}
	if got2.Outcome == Refunded {
		t.Fatalf("pending must not map to Refunded: %+v", got2)
	}
	const refundFailed = `{"id":"re_test_11","object":"refund","amount":1250,"currency":"eur","status":"canceled"}`
	stub3 := newStripeStub(t, map[string]stubResp{"GET /v1/refunds/re_test_11": {200, refundFailed}})
	s3 := newStripeForStub(stub3)
	got3, err := s3.Status(context.Background(), StatusRequest{ProviderRef: "re_test_11"})
	var terminal *RefundFailedError
	if !errors.Is(err, ErrRefundFailed) || !errors.As(err, &terminal) || terminal.ProviderRef != "re_test_11" || got3.Outcome != Unknown {
		t.Fatalf("Status(canceled): result=%+v error=%v, want typed terminal refusal", got3, err)
	}
}

// ---- ai-review F1: incomplete evidence is not absence (TKT-116) ----
// The fail-closed rule is "only a CONCLUSIVE listing licenses a submit". A page that
// decodes without error is not automatically conclusive: Go zero values make a missing
// `has_more` read as false and a missing `data` read as empty, which is exactly the shape
// of "no refunds exist". Presence has to be checked, not inferred.

// missing has_more: cannot know whether a later page holds our refund.
const refundListNoHasMore = `{"object":"list","url":"/v1/refunds","data":[]}`

// missing data: an empty page and an absent page are not the same claim.
const refundListNoData = `{"object":"list","url":"/v1/refunds","has_more":false}`

// has_more with nothing to advance the cursor past: no progress is possible.
const refundListMorePagesButEmpty = `{"object":"list","has_more":true,"data":[]}`

// Our compensation key on a refund for a DIFFERENT PaymentIntent. Neither ours (the
// evidence disagrees) nor absent (something carries our key) — inconclusive.
const refundListKeyWrongIntent = `{
  "object": "list", "has_more": false,
  "data": [{"id": "re_mis", "object": "refund", "amount": 1250, "currency": "eur",
            "status": "succeeded", "payment_intent": "pi_someone_else",
            "metadata": {"compensation_key": "psp-comp-v1:deadbeef"}}]
}`

func assertNoSubmit(t *testing.T, stub *stripeStub, got Result, err error) {
	t.Helper()
	if err == nil {
		t.Fatalf("incomplete evidence must not resolve: %+v", got)
	}
	if got.Outcome == Refunded {
		t.Fatalf("incomplete evidence must never map to Refunded: %+v", got)
	}
	for _, req := range stub.requests {
		if req.method == http.MethodPost {
			t.Fatalf("incomplete evidence must not license a submit; requests=%+v", stub.requests)
		}
	}
}

// A page whose required fields are absent is malformed, not empty. Treating it as empty
// licenses a POST on top of a refund that may already exist.
func TestStripeRefundTreatsIncompleteListPagesAsInconclusive(t *testing.T) {
	for name, page := range map[string]string{
		"missing has_more":     refundListNoHasMore,
		"missing data":         refundListNoData,
		"not a list":           `{"object":"refund","has_more":false,"data":[]}`,
		"more pages but empty": refundListMorePagesButEmpty,
		// R2-2: an entry that cannot be classified is not somebody else's refund.
		"a null entry":              `{"object":"list","has_more":false,"data":[null]}`,
		"an entry with no metadata": `{"object":"list","has_more":false,"data":[{"id":"re_x","object":"refund","amount":1250,"currency":"eur","status":"succeeded","payment_intent":"pi_test_authonly"}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			stub := newStripeStub(t, map[string]stubResp{
				"GET /v1/refunds":  {200, page},
				"POST /v1/refunds": {200, `{"id":"re_never","object":"refund","status":"succeeded"}`},
			})
			s := newStripeForStub(stub)
			got, err := s.Refund(context.Background(), "pi_test_authonly", "psp-comp-v1:deadbeef", 1250, "EUR")
			assertNoSubmit(t, stub, got, err)
		})
	}
}

// A refund carrying OUR compensation key whose corroborating evidence disagrees is the
// dangerous middle case: calling it "not ours" would license a second refund on top of one
// that probably is ours, and calling it ours would append a money fact on evidence that
// does not confirm it. Fail closed both ways.
func TestStripeRefundTreatsMismatchedEvidenceAsInconclusive(t *testing.T) {
	stub := newStripeStub(t, map[string]stubResp{
		"GET /v1/refunds":  {200, refundListKeyWrongIntent},
		"POST /v1/refunds": {200, `{"id":"re_never","object":"refund","status":"succeeded"}`},
	})
	s := newStripeForStub(stub)
	got, err := s.Refund(context.Background(), "pi_test_authonly", "psp-comp-v1:deadbeef", 1250, "EUR")
	assertNoSubmit(t, stub, got, err)
}

// A match on a later page must be found. The cursor advances by the last id on each page.
func TestStripeRefundResolvesAMatchOnALaterPage(t *testing.T) {
	page1 := `{"object":"list","has_more":true,"data":[
	  {"id":"re_other_1","object":"refund","amount":500,"currency":"eur","status":"succeeded",
	   "payment_intent":"pi_test_authonly","metadata":{}}]}`
	page2 := `{"object":"list","has_more":false,"data":[
	  {"id":"re_ours_p2","object":"refund","amount":1250,"currency":"eur","status":"succeeded",
	   "payment_intent":"pi_test_authonly","metadata":{"compensation_key":"psp-comp-v1:deadbeef"}}]}`
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Header().Set("Content-Type", "application/json")
		if calls == 1 {
			_, _ = w.Write([]byte(page1))
			return
		}
		if got := r.URL.Query().Get("starting_after"); got != "re_other_1" {
			t.Errorf("page 2 cursor = %q, want re_other_1", got)
		}
		_, _ = w.Write([]byte(page2))
	}))
	t.Cleanup(srv.Close)
	s := NewStripe("sk_test_dummy", srv.URL, srv.Client())
	got, err := s.Refund(context.Background(), "pi_test_authonly", "psp-comp-v1:deadbeef", 1250, "EUR")
	if err != nil {
		t.Fatalf("Refund: %v", err)
	}
	if got.ProviderRef != "re_ours_p2" {
		t.Fatalf("want the page-2 match adopted, got %+v", got)
	}
}

// RA5-2: a POST answer is not current evidence. Within the key retention Stripe replays the
// ORIGINAL response body for the same key, and a refund that answered `succeeded` can fail
// later. So a POSTed `succeeded` is re-read by its id before the adapter accepts it, and the
// CURRENT object decides the result and carries the confirmed money. Every other POST answer
// (pending, failed, canceled) is already not a success and is not re-read.
func TestStripeRefundPostSuccessIsReReadFromTheCurrentRefund(t *testing.T) {
	const posted = `{"id":"re_cached","object":"refund","amount":1250,"currency":"eur","status":"succeeded","payment_intent":"pi_test_authonly","metadata":{"compensation_key":"psp-comp-v1:deadbeef"}}`
	current := func(status string, amount int64, currency string) string {
		return fmt.Sprintf(`{"id":"re_cached","object":"refund","amount":%d,"currency":%q,"status":%q,"payment_intent":"pi_test_authonly","metadata":{"compensation_key":"psp-comp-v1:deadbeef"}}`, amount, currency, status)
	}
	for _, c := range []struct {
		name    string
		post    string
		reread  stubResp
		check   func(t *testing.T, got Result, err error)
		rereads int
	}{
		{"the current refund failed", posted, stubResp{200, current("failed", 1250, "eur")}, func(t *testing.T, got Result, err error) {
			var failed *RefundFailedError
			if !errors.As(err, &failed) || failed.ProviderRef != "re_cached" || got.Outcome != Unknown {
				t.Fatalf("Refund = %+v err=%v, want the terminal failure of re_cached", got, err)
			}
		}, 1},
		{"the current refund was canceled", posted, stubResp{200, current("canceled", 1250, "eur")}, func(t *testing.T, got Result, err error) {
			if !errors.Is(err, ErrRefundFailed) || got.Outcome != Unknown {
				t.Fatalf("Refund = %+v err=%v, want ErrRefundFailed", got, err)
			}
		}, 1},
		{"the current refund is pending", posted, stubResp{200, current("pending", 1250, "eur")}, func(t *testing.T, got Result, err error) {
			if !errors.Is(err, ErrRefundPending) || got.Outcome != Unknown || got.Confirmed != nil {
				t.Fatalf("Refund = %+v err=%v, want ErrRefundPending with no confirmation", got, err)
			}
		}, 1},
		{"the current refund carries other money", posted, stubResp{200, current("succeeded", 999, "eur")}, func(t *testing.T, got Result, err error) {
			if err != nil || got.Outcome != Refunded || got.Confirmed == nil || *got.Confirmed != (ConfirmedMoney{999, "EUR"}) {
				t.Fatalf("Refund = %+v err=%v, want Refunded confirmed by the current object (999 EUR)", got, err)
			}
		}, 1},
		{"the posted body has no currency and the current one has", `{"id":"re_cached","object":"refund","amount":1250,"status":"succeeded","payment_intent":"pi_test_authonly"}`,
			stubResp{200, current("succeeded", 1250, "eur")}, func(t *testing.T, got Result, err error) {
				if err != nil || got.Outcome != Refunded || got.ProviderRef != "re_cached" || !got.Confirmed.Agrees(1250, "EUR") {
					t.Fatalf("Refund = %+v err=%v, want Refunded confirmed by the current object", got, err)
				}
			}, 1},
		{"the re-read fails", posted, stubResp{500, `{"error":{"message":"down","type":"api_error"}}`}, func(t *testing.T, got Result, err error) {
			if err == nil || got.Outcome != Unknown {
				t.Fatalf("Refund = %+v err=%v, want Unknown", got, err)
			}
		}, 1},
		{"the re-read answers a card error", posted, stubResp{402, `{"error":{"message":"declined","type":"card_error"}}`}, func(t *testing.T, got Result, err error) {
			if err == nil || got.Outcome != Unknown || got.TerminalNoSideEffect {
				t.Fatalf("Refund = %+v err=%v, want Unknown and not terminal-no-side-effect: the refund was created", got, err)
			}
		}, 1},
		{"the re-read names another refund", posted, stubResp{200, `{"id":"re_other","object":"refund","amount":1250,"currency":"eur","status":"succeeded","payment_intent":"pi_test_authonly"}`}, func(t *testing.T, got Result, err error) {
			if err == nil || got.Outcome != Unknown {
				t.Fatalf("Refund = %+v err=%v, want Unknown", got, err)
			}
		}, 1},
		{"the re-read is not a refund object", posted, stubResp{200, `{"id":"re_cached","object":"charge","amount":1250,"currency":"eur","status":"succeeded","payment_intent":"pi_test_authonly"}`}, func(t *testing.T, got Result, err error) {
			if err == nil || got.Outcome != Unknown || got.ProviderRef != "re_cached" {
				t.Fatalf("Refund = %+v err=%v, want Unknown for re_cached: a charge object does not confirm a refund", got, err)
			}
		}, 1},
		{"the re-read has no object type", posted, stubResp{200, `{"id":"re_cached","amount":1250,"currency":"eur","status":"succeeded","payment_intent":"pi_test_authonly"}`}, func(t *testing.T, got Result, err error) {
			if err == nil || got.Outcome != Unknown {
				t.Fatalf("Refund = %+v err=%v, want Unknown: a missing object type does not confirm a refund", got, err)
			}
		}, 1},
		{"the posted success has no id", `{"object":"refund","amount":1250,"currency":"eur","status":"succeeded","payment_intent":"pi_test_authonly"}`,
			stubResp{200, current("succeeded", 1250, "eur")}, func(t *testing.T, got Result, err error) {
				if err == nil || got.Outcome != Unknown {
					t.Fatalf("Refund = %+v err=%v, want Unknown", got, err)
				}
			}, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			stub := newStripeStub(t, map[string]stubResp{
				"GET /v1/refunds":           {200, refundListEmpty},
				"POST /v1/refunds":          {200, c.post},
				"GET /v1/refunds/re_cached": c.reread,
			})
			got, err := newStripeForStub(stub).Refund(context.Background(), "pi_test_authonly", "psp-comp-v1:deadbeef", 1250, "EUR")
			c.check(t, got, err)
			posts, rereads := 0, 0
			for _, req := range stub.requests {
				switch {
				case req.method == http.MethodPost:
					posts++
				case req.path != "/v1/refunds":
					// Any GET other than the listing is a re-read, wherever it points.
					rereads++
					if req.idempotencyKey != "" {
						t.Fatalf("the re-read sent an Idempotency-Key %q", req.idempotencyKey)
					}
				}
			}
			if posts != 1 || rereads != c.rereads {
				t.Fatalf("POSTs = %d, re-reads = %d, want 1 and %d; requests=%+v", posts, rereads, c.rereads, stub.requests)
			}
		})
	}
}
