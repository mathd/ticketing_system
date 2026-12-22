package peerevidence

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"ticketing/services/commerce/internal/exactcall"
	"ticketing/services/commerce/internal/peercred"
	"ticketing/shared/httpx"
)

// The literal answers of services/payments/internal/api/server.go, operation. The brace is left
// open, so a row can add one member. The refund-leg rules are tested in exchangeunwind.
const (
	absence  = `{"error":"operation not found"}`
	bound    = `{"resolved":false,"occurred_at":"2026-11-21T10:00:00Z"`
	resolved = `{"resolved":true,"occurred_at":"2026-11-21T10:00:00Z"`
	fact     = `,"fact_id":"7f1c1f3e-8f53-4b0c-9a51-0f8f0b2f5e11"`
	declined = resolved + fact + `,"status":"declined"`
	noAmount = resolved + fact + `,"status":"captured"`
	pair     = `,"captured_amount":1000,"currency":"EUR"`
	legacy   = noAmount + pair
	captured = legacy + `,"confirmed_captured_amount":1000,"confirmed_currency":"EUR"`
	deadline = `,"status_replay_deadline_at":"2026-11-22T10:00:00Z"`
)

// payments serves one handler and returns a reader for it and the requests that it received.
func payments(t *testing.T, token string, answer http.HandlerFunc) (Reader, func() []*http.Request) {
	t.Helper()
	var mu sync.Mutex
	var seen []*http.Request
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Clone(context.Background()))
		mu.Unlock()
		answer(w, r)
	}))
	t.Cleanup(srv.Close)
	return Reader{Client: &http.Client{Timeout: 5 * time.Second}, PaymentsURL: srv.URL + "/base", Tokens: peercred.NewTokens("internal-token", token)},
		func() []*http.Request {
			mu.Lock()
			defer mu.Unlock()
			return slices.Clone(seen)
		}
}

func answer(status int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}
}

// Each refused row changes one property of an accepted answer, so the earlier rules pass, and it
// names the rule that refuses it.
func TestOperationReadsOnlyProducerAnswers(t *testing.T) {
	at := time.Date(2026, time.November, 21, 10, 0, 0, 0, time.UTC)
	until := at.Add(24 * time.Hour)
	eur := func(amount int64) *Money { return &Money{Amount: amount, Currency: "EUR"} }
	for _, tc := range []struct {
		name   string
		status int
		body   string
		want   Operation
	}{
		{"absent", 404, absence + "\n", Operation{Kind: Absent}},
		{"captured and confirmed", 200, captured + `}`, Operation{Kind: Resolved, Status: "captured", OccurredAt: at, Captured: eur(1000), Confirmed: eur(1000)}},
		{"captured before confirmations", 200, legacy + `}`, Operation{Kind: Resolved, Status: "captured", OccurredAt: at, Captured: eur(1000)}},
		{"captured before amounts", 200, noAmount + `}`, Operation{Kind: Resolved, Status: "captured", OccurredAt: at}},
		{"captured amount 0", 200, noAmount + `,"captured_amount":0,"currency":"EUR"}`, Operation{Kind: Resolved, Status: "captured", OccurredAt: at, Captured: eur(0)}},
		{"declined", 200, declined + `}`, Operation{Kind: Resolved, Status: "declined", OccurredAt: at}},
		{"timeout", 200, resolved + fact + `,"status":"timeout"}`, Operation{Kind: Resolved, Status: "timeout", OccurredAt: at}},
		{"unresolved", 200, bound + `}`, Operation{Kind: Unresolved, OccurredAt: at}},
		{"unresolved with a deadline", 200, bound + deadline + `}`, Operation{Kind: Unresolved, OccurredAt: at, StatusReplayDeadlineAt: &until}},
		{"unresolved with a capture", 200, bound + pair + `}`, Operation{Kind: Unresolved, OccurredAt: at, Captured: eur(1000)}},
	} {
		r, _ := payments(t, "payments-token", answer(tc.status, tc.body))
		if got, err := r.Operation(t.Context(), uuid.New(), "k"); err != nil || !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: operation = %+v, err = %v, want %+v", tc.name, got, err, tc.want)
		}
	}

	const (
		absenceRule      = "HTTP 404 is not the endpoint's own absence answer"
		shapeRule        = "the body is not one object of the declared shape"
		bindRule         = "no bind time"
		factRule         = "a resolved operation has no valid fact id"
		statusRule       = "a resolved operation has no known status"
		unresolvedRule   = "an unresolved operation has a status or a fact id"
		deadlineRule     = "the status-replay deadline is not after the bind time"
		pairRule         = "the capture evidence is not a valid money pair"
		confirmationRule = "the confirmation differs from the capture"
	)
	for _, tc := range []struct {
		name   string
		status int
		body   string
		rule   string
	}{
		{"generic 404", 404, "404 page not found\n", absenceRule},
		{"404 without a body", 404, ``, absenceRule},
		{"404 with one more member", 404, `{"error":"operation not found","code":"x"}`, absenceRule},
		{"404 with two errors", 404, `{"error":"not found","error":"operation not found"}`, absenceRule},
		{"404 of the refund-leg endpoint", 404, `{"error":"refund leg not found"}`, absenceRule},
		{"500 with the absence body", 500, absence, "unexpected HTTP status 500"},
		{"500 with a capture", 500, captured + `}`, "unexpected HTTP status 500"},
		{"unknown member", 200, captured + `,"extra":1}`, shapeRule},
		{"duplicate member, escaped", 200, captured + `,"res\u006flved":true}`, shapeRule},
		{"case variant of a member", 200, strings.Replace(captured, `"status"`, `"Status"`, 1) + `}`, shapeRule},
		{"a second value", 200, captured + `}{}`, shapeRule},
		{"null confirmation", 200, legacy + `,"confirmed_captured_amount":null,"confirmed_currency":null}`, shapeRule},
		{"no resolved", 200, `{"occurred_at":"2026-11-21T10:00:00Z"}`, "no resolved member"},
		{"no bind time", 200, `{"resolved":false}`, bindRule},
		{"zero bind time", 200, `{"resolved":false,"occurred_at":"0001-01-01T00:00:00Z"}`, bindRule},
		{"declined without a fact id", 200, resolved + `,"status":"declined"}`, factRule},
		{"declined with the nil fact id", 200, resolved + `,"status":"declined","fact_id":"00000000-0000-0000-0000-000000000000"}`, factRule},
		{"declined with a character around the fact id", 200, resolved + `,"status":"declined","fact_id":"X7f1c1f3e-8f53-4b0c-9a51-0f8f0b2f5e11Y"}`, factRule},
		{"declined with an uppercase fact id", 200, resolved + `,"status":"declined","fact_id":"7F1C1F3E-8F53-4B0C-9A51-0F8F0B2F5E11"}`, factRule},
		{"unknown status", 200, resolved + fact + `,"status":"succeeded"}`, statusRule},
		{"resolved without a status", 200, resolved + fact + `}`, statusRule},
		{"unresolved with a status", 200, bound + `,"status":"captured"}`, unresolvedRule},
		{"unresolved with a fact id", 200, bound + fact + `}`, unresolvedRule},
		{"resolved with a deadline", 200, declined + deadline + `}`, "a resolved operation has a status-replay deadline"},
		{"deadline at the bind time", 200, bound + `,"status_replay_deadline_at":"2026-11-21T10:00:00Z"}`, deadlineRule},
		{"deadline before the bind time", 200, bound + `,"status_replay_deadline_at":"2026-11-20T10:00:00Z"}`, deadlineRule},
		{"currency without an amount", 200, bound + `,"currency":"EUR"}`, pairRule},
		{"negative amount", 200, bound + `,"captured_amount":-1,"currency":"EUR"}`, pairRule},
		{"amount without a currency", 200, bound + `,"captured_amount":1000}`, pairRule},
		{"lowercase currency", 200, bound + `,"captured_amount":1000,"currency":"eur"}`, pairRule},
		{"empty currency", 200, bound + `,"captured_amount":1000,"currency":""}`, pairRule},
		{"declined with a capture", 200, declined + pair + `}`, "an operation that did not capture has capture evidence"},
		{"another confirmed amount", 200, legacy + `,"confirmed_captured_amount":999,"confirmed_currency":"EUR"}`, confirmationRule},
		{"another confirmed currency", 200, legacy + `,"confirmed_captured_amount":1000,"confirmed_currency":"USD"}`, confirmationRule},
		{"only the confirmed amount", 200, legacy + `,"confirmed_captured_amount":1000}`, confirmationRule},
		{"only the confirmed currency", 200, legacy + `,"confirmed_currency":"EUR"}`, confirmationRule},
		{"amount 0 with only the confirmed currency", 200, noAmount + `,"captured_amount":0,"currency":"EUR","confirmed_currency":"EUR"}`, confirmationRule},
		{"confirmation without a capture", 200, bound + `,"confirmed_captured_amount":1000,"confirmed_currency":"EUR"}`, confirmationRule},
	} {
		r, _ := payments(t, "payments-token", answer(tc.status, tc.body))
		got, err := r.Operation(t.Context(), uuid.New(), "k")
		want := "payments operation read: " + tc.rule
		if err == nil || err.Error() != want || got != (Operation{}) {
			t.Errorf("%s: operation = %+v, err = %v, want the zero value and %q", tc.name, got, err, want)
			continue
		}
		if cause := errors.Unwrap(err); cause != nil {
			t.Errorf("%s: cause = %v, want none", tc.name, cause)
		}
	}
}

// chain returns the text of err and of every error that it wraps.
func chain(err error) []string {
	if err == nil {
		return nil
	}
	texts := []string{err.Error()}
	switch e := err.(type) { //nolint:errorlint // reads each node of the tree, one by one
	case interface{ Unwrap() error }:
		texts = append(texts, chain(e.Unwrap())...)
	case interface{ Unwrap() []error }:
		for _, wrapped := range e.Unwrap() {
			texts = append(texts, chain(wrapped)...)
		}
	}
	return texts
}

// Recovery stores the error text, and net/http and the decoder quote what the peer sent. The
// sentinel is in the key, the credential and every answer.
func TestARefusalNeverQuotesTheAnswer(t *testing.T) {
	const sentinel = "s3ntinel"
	const incomplete = "no complete answer"
	noCause := func(err error) bool { return errors.Unwrap(err) == nil }
	redirectTo := func(location string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Location", location)
			w.WriteHeader(http.StatusFound)
		}
	}
	for _, tc := range []struct {
		name   string
		answer http.HandlerFunc // nil closes the server first
		text   string
		cause  func(error) bool
	}{
		{"malformed Location", redirectTo("http://%zz" + sentinel), incomplete, noCause},
		{"unknown member", answer(200, `{"`+sentinel+`":1}`), "the body is not one object of the declared shape", noCause},
		{"duplicate member", answer(200, `{"status":"`+sentinel+`","status":"`+sentinel+`"}`), "the body is not one object of the declared shape", noCause},
		{"404", answer(404, `{"error":"`+sentinel+`"}`), "HTTP 404 is not the endpoint's own absence answer", noCause},
		{"500", answer(500, sentinel), "unexpected HTTP status 500", noCause},
		{"closed server", nil, incomplete, noCause},
		{"redirect", redirectTo("http://" + sentinel + ".invalid/"), "payments redirect refused (HTTP 302)", func(err error) bool {
			var refused *exactcall.RedirectError
			return errors.As(err, &refused) && *refused == exactcall.RedirectError{Peer: "payments", Status: 302}
		}},
		{"cut answer", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Length", strconv.Itoa(len(sentinel)+10))
			_, _ = io.WriteString(w, sentinel)
		}, "the answer is cut", func(err error) bool { return errors.Is(err, io.ErrUnexpectedEOF) }},
		{"oversize answer", answer(200, sentinel+strings.Repeat(" ", 64<<10)), "upstream response body too large", func(err error) bool {
			return errors.Is(err, httpx.ErrResponseTooLarge)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, _ := payments(t, "token-"+sentinel, tc.answer)
			if tc.answer == nil {
				closed := httptest.NewServer(http.NotFoundHandler())
				r.PaymentsURL = closed.URL
				closed.Close()
			}
			got, err := r.Operation(t.Context(), uuid.New(), "key-"+sentinel)
			if err == nil || got != (Operation{}) {
				t.Fatalf("operation = %+v, err = %v, want the zero value and an error", got, err)
			}
			for _, text := range chain(err) {
				if strings.Contains(text, sentinel) {
					t.Errorf("the error quotes the answer: %q", text)
				}
			}
			if want := "payments operation read: " + tc.text; err.Error() != want || !tc.cause(err) {
				t.Errorf("err = %q with cause %v, want %q and its cause", err, errors.Unwrap(err), want)
			}
		})
	}
}

func TestOperationRequest(t *testing.T) {
	org, key := uuid.New(), "exchange-charge:a b&c=d"
	r, seen := payments(t, "payments-token", answer(404, absence))
	if got, err := r.Operation(t.Context(), org, key); err != nil || got.Kind != Absent {
		t.Fatalf("operation = %+v, err = %v, want absent", got, err)
	}
	requests := seen()
	if len(requests) != 1 {
		t.Fatalf("payments received %d request(s), want 1", len(requests))
	}
	got, query := requests[0], url.Values{"organizer_id": {org.String()}, "idempotency_key": {key}}
	if got.Method != http.MethodGet || got.URL.Path != "/base/internal/operations" || !reflect.DeepEqual(got.URL.Query(), query) {
		t.Errorf("request = %s %s, want GET /base/internal/operations with %v", got.Method, got.URL, query)
	}
	if credential := got.Header["X-Internal-Token"]; !slices.Equal(credential, []string{"payments-token"}) {
		t.Errorf("credential = %q, want only the payments one", credential)
	}

	// The target answers the exact absence body, so a followed redirect would prove absence.
	for _, status := range []int{http.StatusFound, http.StatusTemporaryRedirect} {
		target, reached := payments(t, "payments-token", answer(404, absence))
		origin, _ := payments(t, "payments-token", func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, target.PaymentsURL+r.URL.RequestURI(), status)
		})
		if got, err := origin.Operation(t.Context(), org, key); err == nil || got != (Operation{}) {
			t.Errorf("%d: operation = %+v, err = %v, want the zero value and an error", status, got, err)
		}
		if n := len(reached()); n != 0 {
			t.Errorf("%d: the redirect target received %d request(s), want 0", status, n)
		}
	}
}
