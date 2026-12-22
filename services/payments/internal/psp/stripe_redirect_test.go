package psp

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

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

// redirectingStripe answers from routes, and redirects one route to the same path of target. An
// empty target sends no Location. It records each request in order.
func redirectingStripe(t *testing.T, routes map[string]stubResp, redirected, target string) (*Stripe, *[]string) {
	t.Helper()
	requests := &[]string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		route := r.Method + " " + r.URL.Path
		*requests = append(*requests, route)
		if route == redirected && target != "" {
			w.Header().Set("Location", target+r.URL.Path)
		}
		answer, ok := routes[route]
		if !ok {
			answer = stubResp{500, `{"error":{"message":"stub: no route","type":"api_error"}}`}
		}
		w.WriteHeader(answer.status)
		_, _ = w.Write([]byte(answer.body))
	}))
	t.Cleanup(srv.Close)
	return NewStripe("sk_test_dummy", srv.URL, srv.Client()), requests
}

// No request follows a redirect, and no 3xx is an answer (ADR-032). Each target holds an answer that
// the call would accept, for both methods, because a 302 changes a POST into a GET.
func TestStripeNeverFollowsARedirect(t *testing.T) {
	const (
		create  = "POST /v1/payment_intents"
		list    = "GET /v1/refunds"
		submit  = "POST /v1/refunds"
		reread  = "GET /v1/refunds/re_new"
		pi      = "GET /v1/payment_intents/pi_test_authonly"
		capture = "POST /v1/payment_intents/pi_test_authonly/capture"
		cancel  = "POST /v1/payment_intents/pi_test_authonly/cancel"
		key     = "psp-comp-v1:deadbeef"
	)
	const canceled = `{"id":"pi_test_authonly","object":"payment_intent","status":"canceled","currency":"eur"}`
	const refund = `{"id":"re_new","object":"refund","amount":1250,"currency":"eur","status":"succeeded","payment_intent":"pi_test_authonly","metadata":{}}`
	failedRefund := proofList(false, proofRefund("re_ours", "failed", "pi_test_authonly", key, 1250, "eur"))
	ctx := context.Background()
	authorize := func(s *Stripe) (Result, error) {
		return s.Authorize(ctx, AuthorizeRequest{Amount: 1250, Currency: "EUR", PaymentToken: "pm_gone", IdempotencyKey: "idem-redirect"})
	}
	refundCall := func(s *Stripe) (Result, error) { return s.Refund(ctx, "pi_test_authonly", key, 1250, "EUR") }
	status := func(ref string) func(*Stripe) (Result, error) {
		return func(s *Stripe) (Result, error) {
			return s.Status(ctx, StatusRequest{ProviderRef: ref, Amount: 1250, Currency: "EUR", PaymentToken: "pm_gone", IdempotencyKey: "idem-redirect"})
		}
	}

	for _, tc := range []struct {
		name       string
		status     int
		redirected string
		before     map[string]stubResp // the answers that lead to the redirected request
		requests   []string
		target     stubResp
		noLocation string // the body of a redirect without a Location
		call       func(*Stripe) (Result, error)
		ref        string
		wantErr    error // nil accepts each error that is not ErrInvalidToken
	}{
		{name: "authorize 302 to a missing payment method", status: 302, redirected: create, target: stubResp{400, missingPaymentMethodBody}, call: authorize},
		{name: "authorize 302 to a card error", status: 302, redirected: create, target: stubResp{402, cardDeclined}, call: authorize},
		{name: "authorize 302 to a capture", status: 302, redirected: create, target: stubResp{200, piSucceeded}, call: authorize},
		{name: "authorize 307 to a missing payment method", status: 307, redirected: create, target: stubResp{400, missingPaymentMethodBody}, call: authorize},
		{name: "authorize 307 to a card error", status: 307, redirected: create, target: stubResp{402, cardDeclined}, call: authorize},
		{name: "authorize 307 to a capture", status: 307, redirected: create, target: stubResp{200, piSucceeded}, call: authorize},
		{name: "authorize 302 without Location, card_error", status: 302, redirected: create, noLocation: cardDeclined, call: authorize},
		{name: "capture", status: 307, redirected: capture, target: stubResp{200, piSucceeded}, ref: "pi_test_authonly",
			call: func(s *Stripe) (Result, error) { return s.Capture(ctx, "pi_test_authonly", 1250, "EUR") }},
		{name: "void", status: 307, redirected: cancel, target: stubResp{200, canceled},
			call: func(s *Stripe) (Result, error) { return s.Void(ctx, "pi_test_authonly", key) }},
		{name: "refund listing", status: 302, redirected: list, target: stubResp{200, refundListEmpty}, call: refundCall},
		{name: "refund submission", status: 307, redirected: submit, target: stubResp{200, refund}, call: refundCall,
			before: map[string]stubResp{list: {200, refundListEmpty}}, requests: []string{list, submit}},
		{name: "refund re-read", status: 302, redirected: reread, target: stubResp{200, refund}, call: refundCall, ref: "re_new",
			before: map[string]stubResp{list: {200, refundListEmpty}, submit: {200, refund}}, requests: []string{list, submit, reread}},
		{name: "refund failure proof", status: 302, redirected: list, target: stubResp{200, failedRefund},
			call: func(s *Stripe) (Result, error) {
				proof, err := s.ProveRefundFailure(ctx, "pi_test_authonly", key, 1250, "EUR")
				return Result{Outcome: Unknown, ProviderRef: proof.ProviderRef}, err
			}, wantErr: ErrRefundProofInconclusive},
		{name: "status replay", status: 307, redirected: create, target: stubResp{200, piSucceeded}, call: status("")},
		{name: "status of a payment", status: 302, redirected: pi, target: stubResp{200, piSucceeded}, call: status("pi_test_authonly")},
		{name: "status of a refund", status: 302, redirected: reread, target: stubResp{200, refund}, call: status("re_new")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := tc.redirected[strings.Index(tc.redirected, "/"):]
			target := newStripeStub(t, map[string]stubResp{"GET " + path: tc.target, "POST " + path: tc.target})
			location := target.srv.URL
			if tc.noLocation != "" {
				location = ""
			}
			routes := map[string]stubResp{tc.redirected: {tc.status, tc.noLocation}}
			for route, answer := range tc.before {
				routes[route] = answer
			}
			s, requests := redirectingStripe(t, routes, tc.redirected, location)

			got, err := tc.call(s)
			if n := len(target.requests); n != 0 {
				t.Errorf("target requests = %d, want 0", n)
			}
			want := tc.requests
			if want == nil {
				want = []string{tc.redirected}
			}
			if !slices.Equal(*requests, want) {
				t.Errorf("origin requests = %v, want %v", *requests, want)
			}
			if got.Outcome != Unknown || got.TerminalNoSideEffect || got.ProviderRef != tc.ref {
				t.Errorf("outcome = %s, terminal %v, reference %q, want unknown, false, %q", got.Outcome, got.TerminalNoSideEffect, got.ProviderRef, tc.ref)
			}
			if err == nil || errors.Is(err, ErrInvalidToken) || strings.Contains(err.Error(), target.srv.URL) {
				t.Errorf("error = %v, want one that is not ErrInvalidToken and does not name the target", err)
			}
			if tc.wantErr != nil && !errors.Is(err, tc.wantErr) {
				t.Errorf("error = %v, want %v", err, tc.wantErr)
			}
		})
	}
}
