package recovery

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"ticketing/services/commerce/internal/exactcall"
	"ticketing/services/commerce/internal/peercred"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// answering returns clients whose every call gets a 200 with this body.
func answering(body string) HTTPClients {
	return HTTPClients{PaymentsURL: "http://payments", Token: "t",
		Client: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
		})}}
}

// paymentsStatus is the complete status answer that Payments writes for an outcome (statusBody in
// services/payments/internal/api/psp.go). The flags are the ones that psp.Result.Validate requires.
// A test takes one member away or changes one, so its answer has exactly one defect.
func paymentsStatus(outcome string) map[string]any {
	answer := map[string]any{
		"outcome": outcome, "terminal_no_side_effect": false, "captured": false, "authorized": false,
		"authorized_amount": 0, "captured_amount": 0, "currency": "CAD",
	}
	switch outcome {
	case "captured":
		answer["captured"], answer["authorized"] = true, true
		answer["captured_amount"], answer["authorized_amount"] = 5000, 5000
		answer["confirmed_captured_amount"], answer["confirmed_currency"] = 5000, "CAD"
	case "authorized":
		answer["authorized"], answer["authorized_amount"] = true, 5000
	case "declined", "timeout", "voided", "invalid_instrument":
		answer["terminal_no_side_effect"] = true
	case "refunded":
		answer["confirmed_refunded_amount"], answer["confirmed_currency"] = 5000, "CAD"
	case "unknown":
	default:
		panic("Payments has no outcome " + outcome)
	}
	return answer
}

func encode(t *testing.T, answer map[string]any) string {
	t.Helper()
	body, err := json.Marshal(answer)
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

func TestRefund422RequiresValidTerminalBody(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
		want bool
	}{
		{"valid", `{"code":"provider_refund_failed","provider_ref":"re_terminal"}`, true},
		{"wrong code", `{"code":"other","provider_ref":"re_terminal"}`, false},
		{"missing reference", `{"code":"provider_refund_failed"}`, false},
		{"bad reference", `{"code":"provider_refund_failed","provider_ref":"pi_wrong"}`, false},
		{"malformed JSON", `{`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusUnprocessableEntity, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(tc.body))}, nil
			})}
			c := HTTPClients{Client: client, PaymentsURL: "http://payments", Token: "t"}
			_, err := c.Refund(context.Background(), uuid.New(), "key")
			if tc.want {
				var terminal *ProviderRefundFailedError
				if !errors.As(err, &terminal) || !errors.Is(err, ErrProviderRefundFailed) || terminal.ProviderRef != "re_terminal" {
					t.Fatalf("Refund error = %v, want terminal refusal with re_terminal", err)
				}
			} else if !errors.Is(err, ErrProviderUnresolved) {
				t.Fatalf("Refund error = %v, want unresolved", err)
			}
		})
	}
	// A cut 422 is unresolved too, also when the part that arrives is a valid terminal refusal.
	cut := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		cutAnswer(w, http.StatusUnprocessableEntity, `{"error":"provider refund failed","code":"provider_refund_failed","provider_ref":"re_terminal"}`)
	}))
	defer cut.Close()
	if _, err := (HTTPClients{Client: cut.Client(), PaymentsURL: cut.URL, Token: "t"}).Refund(context.Background(), uuid.New(), "key"); !errors.Is(err, ErrProviderUnresolved) || errors.Is(err, ErrProviderRefundFailed) {
		t.Fatalf("Refund with a cut 422 = %v, want unresolved", err)
	}
	client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusBadGateway, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{}`))}, nil
	})}
	c := HTTPClients{Client: client, PaymentsURL: "http://payments", Token: "t"}
	if _, err := c.Refund(context.Background(), uuid.New(), "key"); !errors.Is(err, ErrProviderUnresolved) {
		t.Fatalf("Refund 502 = %v, want unresolved", err)
	}
}

// Inventory's transition handler answers 200 when the claim already IS the target
// (services/inventory/internal/store/store.go: `if c.Status == target`). So on the
// release path an already-released claim is a 200, and a 409 can only mean a terminal
// state that is NOT released — in practice `confirmed`.
//
// The two verbs are therefore asymmetric, and reading 409 as "already gone" on both is
// what makes it dangerous: on confirm it means gone, on release it means sold.
//
// A 404 has a meaning only with the exact body that Inventory writes for a missing claim
// (TKT-589). A router, a proxy or a wrong base URL also answers 404. On release that would
// discharge an obligation that still exists, and on confirm it would queue the refund of a
// captured, valid sale.
func TestInventoryStatusMapping(t *testing.T) {
	type row struct {
		name   string
		verb   string
		status int
		body   string
		cut    bool
		want   error
	}
	// The body as Inventory's JSON encoder writes it, with the newline.
	const missingClaim = `{"error":"not found"}` + "\n"
	rows := []row{
		{name: "release already released", verb: "release", status: http.StatusOK},
		{name: "release of a missing claim", verb: "release", status: http.StatusNotFound, body: missingClaim},
		// The one that matters: a confirmed claim must not read as a successful release.
		{name: "release of a confirmed claim", verb: "release", status: http.StatusConflict, want: ErrClaimNotReleasable},
		{name: "confirm ok", verb: "confirm", status: http.StatusOK},
		{name: "confirm of a released claim", verb: "confirm", status: http.StatusConflict, want: ErrClaimGone},
		{name: "confirm of a missing claim", verb: "confirm", status: http.StatusNotFound, body: missingClaim, want: ErrClaimGone},
	}
	for _, verb := range []string{"release", "confirm"} {
		for _, other := range []row{
			{name: "generic 404", body: "404 page not found\n"},
			{name: "404 without a body"},
			{name: "404 with another message", body: `{"error":"organizer not found"}`},
			{name: "404 without the error member", body: `{}`},
			{name: "404 with a null error", body: `{"error":null}`},
			{name: "404 with one more member", body: `{"error":"not found","code":"route_unknown"}`},
			{name: "404 with a cut body", body: missingClaim, cut: true},
		} {
			other.name, other.verb = verb+" "+other.name, verb
			other.status, other.want = http.StatusNotFound, ErrClaimAbsenceUnproven
			rows = append(rows, other)
		}
	}
	for _, tc := range rows {
		t.Run(tc.name, func(t *testing.T) {
			org, hold := uuid.New(), uuid.New()
			// Pin the request line, not just the status mapping: a stale URL must not pass
			// because the fake answers any path (TKT-124).
			var gotPath, gotQuery, gotToken string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotPath, gotQuery, gotToken = r.URL.Path, r.URL.RawQuery, r.Header.Get("X-Internal-Token")
				if tc.cut {
					cutAnswer(w, tc.status, tc.body)
					return
				}
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			c := HTTPClients{Client: srv.Client(), InventoryURL: srv.URL, Token: "t"}
			var err error
			if tc.verb == "release" {
				err = c.Release(context.Background(), org, hold)
			} else {
				err = c.Confirm(context.Background(), org, hold)
			}

			if want := "/internal/holds/" + hold.String() + "/" + tc.verb; gotPath != want {
				t.Fatalf("path = %q, want %q", gotPath, want)
			}
			if want := "organizer_id=" + org.String(); gotQuery != want {
				t.Fatalf("query = %q, want %q", gotQuery, want)
			}
			if gotToken != "t" {
				t.Fatalf("X-Internal-Token = %q, want %q", gotToken, "t")
			}

			if tc.want == nil {
				if err != nil {
					t.Fatalf("%s %d = %v, want nil", tc.verb, tc.status, err)
				}
				return
			}
			if !errors.Is(err, tc.want) {
				t.Fatalf("%s %d = %v, want %v", tc.verb, tc.status, err, tc.want)
			}
		})
	}
}

// cutAnswer declares a longer body than it writes, so net/http closes the connection inside the
// body. The part that arrives can be a complete JSON value: only the transport can see the cut.
func cutAnswer(w http.ResponseWriter, status int, written string) {
	w.Header().Set("Content-Length", strconv.Itoa(len(written)+10))
	w.WriteHeader(status)
	_, _ = w.Write([]byte(written))
}

// peerCall is one recovery call to another service, with the 200 body that satisfies it.
type peerCall struct {
	name, route, ok string
	credential      string
	send            func(HTTPClients) error
}

func peerCalls() []peerCall {
	ctx := context.Background()
	return []peerCall{
		{"Status", "GET /payments/internal/psp/status", `{"outcome":"captured","terminal_no_side_effect":false,"captured":true,"authorized":true}`, paymentsTok,
			func(c HTTPClients) error { _, err := c.Status(ctx, uuid.New(), "k"); return err }},
		{"Void", "POST /payments/internal/psp/void", `{"status":"voided"}`, paymentsTok,
			func(c HTTPClients) error { _, err := c.Void(ctx, uuid.New(), "k"); return err }},
		{"Refund", "POST /payments/internal/psp/refund", `{"status":"refunded"}`, paymentsTok,
			func(c HTTPClients) error { _, err := c.Refund(ctx, uuid.New(), "k"); return err }},
		{"LookupOperation", "GET /payments/internal/operations", capturedOperation, paymentsTok,
			func(c HTTPClients) error {
				_, found, err := c.LookupOperation(ctx, uuid.New(), uuid.MustParse(operationOrder), "k")
				if err != nil && found {
					return errors.New("an operation was reported beside an error")
				}
				return err
			}},
		{"Confirm", "POST /payments-inventory/internal/holds/" + peerHold.String() + "/confirm", `{"status":"confirmed"}`, sharedTok,
			func(c HTTPClients) error { return c.Confirm(ctx, uuid.New(), peerHold) }},
		{"Release", "POST /payments-inventory/internal/holds/" + peerHold.String() + "/release", `{"status":"released"}`, sharedTok,
			func(c HTTPClients) error { return c.Release(ctx, uuid.New(), peerHold) }},
		// The journal is a client of its own with its own token field, so it is built here from
		// the same base URL.
		{"JournalFact", "POST /payments/internal/facts", `{"sequence":1}`, paymentsTok,
			func(c HTTPClients) error {
				return JournalFact{Client: c.Client, PaymentsURL: c.PaymentsURL, Token: c.PaymentsToken,
					DB: &recordingFactDB{id: uuid.New(), occurred: time.Now()}}.OrderFailed(ctx, zeroStuck("created"))
			}},
	}
}

const (
	sharedTok   = "shared-token"
	paymentsTok = "payments-only-token"
)

var peerHold = uuid.MustParse("00000000-0000-0000-0000-0000000000d1")

// sharedPrefixClients puts both peers under one host, with an Inventory URL that starts with the
// Payments URL. Only a credential named at the call site is correct here.
func sharedPrefixClients(base string) HTTPClients {
	return HTTPClients{Client: &http.Client{Timeout: 5 * time.Second},
		PaymentsURL: base + "/payments", InventoryURL: base + "/payments-inventory",
		Token: sharedTok, PaymentsToken: paymentsTok}
}

// verdicts are the classifications that need an answer of the peer. A transport failure must give
// none of them.
var verdicts = []error{ErrClaimGone, ErrClaimNotReleasable, ErrOperationNotFound, ErrReplayWindowExpired,
	ErrWrongCompensation, ErrProviderRefundFailed}

func assertNoVerdict(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		t.Error("the call succeeded, want an error")
	}
	for _, verdict := range verdicts {
		if errors.Is(err, verdict) {
			t.Errorf("err = %v is the verdict %q, which a transport failure must not give", err, verdict)
		}
	}
}

// TKT-589. Sending the payments token to Inventory is as wrong as the reverse: Inventory would
// refuse the confirm, and the hold would leak.
func TestRecoveryCallsSendTheCredentialOfTheirCallSite(t *testing.T) {
	for _, call := range peerCalls() {
		t.Run(call.name, func(t *testing.T) {
			var mu sync.Mutex
			var routes []string
			var credentials [][]string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				routes = append(routes, r.Method+" "+r.URL.Path)
				credentials = append(credentials, r.Header["X-Internal-Token"])
				mu.Unlock()
				_, _ = w.Write([]byte(call.ok))
			}))
			defer srv.Close()
			if err := call.send(sharedPrefixClients(srv.URL)); err != nil {
				t.Fatal(err)
			}
			mu.Lock()
			defer mu.Unlock()
			// An extra request can leak a credential too, so the last request alone proves nothing.
			if len(routes) != 1 || routes[0] != call.route || !slices.Equal(credentials[0], []string{call.credential}) {
				t.Errorf("sent %q with credentials %q, want only %s with %q", routes, credentials, call.route, call.credential)
			}
		})
	}
}

// TKT-589, ADR-016 §2. A redirect is not evidence. The target gets no request, and its status is
// never read as the answer of the peer: not a 200, not an absence, not a conflict.
func TestRecoveryNeverFollowsARedirect(t *testing.T) {
	for _, call := range peerCalls() {
		for _, targetStatus := range []int{http.StatusOK, http.StatusNotFound, http.StatusConflict} {
			t.Run(fmt.Sprintf("%s to a %d", call.name, targetStatus), func(t *testing.T) {
				var targetRequests atomic.Int32
				target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					targetRequests.Add(1)
					body := call.ok
					if targetStatus == http.StatusNotFound {
						body = `{"error":"not found"}`
					}
					w.WriteHeader(targetStatus)
					_, _ = w.Write([]byte(body))
				}))
				defer target.Close()
				origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					http.Redirect(w, r, target.URL+r.URL.RequestURI(), http.StatusFound)
				}))
				defer origin.Close()

				err := call.send(sharedPrefixClients(origin.URL))
				if n := targetRequests.Load(); n != 0 {
					t.Errorf("the redirect target received %d request(s), want 0", n)
				}
				assertNoVerdict(t, err)
				var refused *exactcall.RedirectError
				if !errors.As(err, &refused) || refused.Status != http.StatusFound {
					t.Errorf("err = %v, want the refused redirect with its status", err)
				}
			})
		}
	}
}

// TKT-589. Every status is read with its complete body. The cut answers carry a complete JSON
// value, so a decoder alone cannot see the cut.
func TestRecoveryRefusesACutAnswer(t *testing.T) {
	for _, call := range peerCalls() {
		for _, status := range []int{http.StatusOK, http.StatusNotFound, http.StatusConflict, http.StatusBadGateway} {
			t.Run(fmt.Sprintf("%s %d", call.name, status), func(t *testing.T) {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					body := call.ok
					if status == http.StatusNotFound {
						body = `{"error":"not found"}`
					}
					cutAnswer(w, status, body)
				}))
				defer srv.Close()
				err := call.send(sharedPrefixClients(srv.URL))
				assertNoVerdict(t, err)
				if !errors.Is(err, io.ErrUnexpectedEOF) {
					t.Errorf("err = %v, want the read error of the cut body", err)
				}
			})
		}
	}
}

// TKT-589. A call that names no credential kind is a defect, and nothing may leave the process.
func TestRecoverySendsNothingWithoutACredentialKind(t *testing.T) {
	for name, kind := range map[string]peercred.Kind{"zero": 0, "unknown": peercred.Payments + 1} {
		t.Run(name, func(t *testing.T) {
			var requests atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { requests.Add(1) }))
			defer srv.Close()
			if _, _, err := sharedPrefixClients(srv.URL).do(context.Background(), kind, http.MethodGet, srv.URL, nil, nil); err == nil {
				t.Error("do accepted the kind, want an error")
			}
			if n := requests.Load(); n != 0 {
				t.Errorf("the peer received %d request(s), want 0", n)
			}
		})
	}
}

// answerLimit is the size of the longest answer that recovery accepts (TKT-589).
const answerLimit = 64 << 10

// The refund 422 is the one Payments answer with a field that has no maximum length. At the limit
// the terminal refusal keeps its whole reference. Above it the refusal is unresolved: the pass
// retries, and the reference is not used.
func TestRefund422AtTheAnswerLimit(t *testing.T) {
	const prefix, suffix = `{"error":"provider refund failed","code":"provider_refund_failed","provider_ref":"`, `"}`
	for _, tc := range []struct {
		name string
		size int
		want error
	}{
		{"at the limit", answerLimit, ErrProviderRefundFailed},
		{"one byte over", answerLimit + 1, ErrProviderUnresolved},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ref := "re_" + strings.Repeat("x", tc.size-len(prefix)-len(suffix)-len("re_"))
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusUnprocessableEntity)
				_, _ = w.Write([]byte(prefix + ref + suffix))
			}))
			defer srv.Close()
			_, err := sharedPrefixClients(srv.URL).Refund(context.Background(), uuid.New(), "k")
			if !errors.Is(err, tc.want) {
				t.Fatalf("a %d-byte refusal gives %.120v, want %v", tc.size, err, tc.want)
			}
			var terminal *ProviderRefundFailedError
			if isTerminal := errors.As(err, &terminal); isTerminal != (errors.Is(tc.want, ErrProviderRefundFailed)) {
				t.Fatalf("terminal refusal = %t, want %t", isTerminal, !isTerminal)
			}
			if terminal != nil && terminal.ProviderRef != ref {
				t.Fatalf("the reference has %d bytes, want all %d", len(terminal.ProviderRef), len(ref))
			}
		})
	}
}

// An unexpected status must not be read as success: the claim's state is unknown, and
// assuming it was released is exactly the inference ADR-016 §Decision 2 forbids.
func TestUnexpectedInventoryStatusIsAnError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	c := HTTPClients{Client: srv.Client(), InventoryURL: srv.URL, Token: "t"}
	if err := c.Release(context.Background(), uuid.New(), uuid.New()); err == nil {
		t.Fatal("release must not treat a 500 as success")
	}
	if err := c.Confirm(context.Background(), uuid.New(), uuid.New()); err == nil {
		t.Fatal("confirm must not treat a 500 as success")
	}
}

// Producer-valid operation answers (services/payments/internal/api/server.go, operation).
const (
	operationOrder    = "0f2b6b52-6a52-4b57-9a1e-2f9d8f0c1d3a"
	resolvedFact      = `"resolved":true,"occurred_at":"2026-07-22T12:00:00Z","order_id":"` + operationOrder + `","fact_id":"7f1c1f3e-8f53-4b0c-9a51-0f8f0b2f5e11"`
	capturedOperation = `{` + resolvedFact + `,"status":"captured","captured_amount":1250,"currency":"EUR"}`
)

// The runner releases seats when no operation exists. Only the endpoint's own 404 proves that:
// a router, a proxy or a wrong base URL also answers 404. An answer that Payments cannot write
// is an error too, never a recorded outcome.
func TestLookupOperationDistinguishesAbsenceFromFailure(t *testing.T) {
	const absenceRule = "HTTP 404 is not the endpoint's own absence answer"
	for _, tc := range []struct {
		name   string
		status int
		body   string
		found  string // the status of the operation that is found; "" means none
		err    string // "" means no error
	}{
		{"the endpoint's own 404 is absence", http.StatusNotFound, `{"error":"operation not found"}` + "\n", "", ""},
		{"a captured operation is found", http.StatusOK, capturedOperation, "captured", ""},
		{"a refused token is found", http.StatusOK, `{` + resolvedFact + `,"status":"invalid_instrument"}`, "invalid_instrument", ""},
		{"generic 404", http.StatusNotFound, "404 page not found\n", "", absenceRule},
		{"404 without a body", http.StatusNotFound, "", "", absenceRule},
		{"404 of another endpoint", http.StatusNotFound, `{"error":"refund leg not found"}`, "", absenceRule},
		{"500", http.StatusInternalServerError, "", "", "unexpected HTTP status 500"},
		{"declined with a capture", http.StatusOK, `{` + resolvedFact + `,"status":"declined","captured_amount":1250,"currency":"EUR"}`, "", "an operation that did not capture has capture evidence"},
		{"a body without order_id", http.StatusOK, `{"resolved":false,"occurred_at":"2026-07-22T12:00:00Z"}`, "", "the operation has no valid order id"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			c := HTTPClients{Client: srv.Client(), PaymentsURL: srv.URL, Token: "t"}
			op, found, err := c.LookupOperation(context.Background(), uuid.New(), uuid.MustParse(operationOrder), "k")
			var text string
			if err != nil {
				text = err.Error()
			}
			wantErr := tc.err
			if wantErr != "" {
				wantErr = "payments operation read: " + wantErr
			}
			if found != (tc.found != "") || text != wantErr {
				t.Fatalf("operation = %+v, found=%t, err=%q; want status %q, err=%q", op, found, text, tc.found, wantErr)
			}
			want := Operation{}
			if tc.found != "" {
				want = Operation{Resolved: true, Status: tc.found, OccurredAt: time.Date(2026, time.July, 22, 12, 0, 0, 0, time.UTC)}
			}
			if op != want {
				t.Fatalf("operation = %+v, want %+v", op, want)
			}
		})
	}
}

// The PSP status mapping is the recovery decision table's front door (TKT-115): each
// non-200 carries a distinct meaning — 404 evidence-of-inconsistency, 409 the expired
// replay window (park, never retry), 502 still-ambiguous (retry, never terminal). A
// generic error for any of them would collapse "park" and "retry later" into one path.
func TestPSPStatusMapping(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
		want   error
	}{
		{"expired replay window parks", http.StatusConflict, `{"error":"status replay window expired"}`, ErrReplayWindowExpired},
		{"still ambiguous retries", http.StatusBadGateway, `{"error":"provider status unresolved"}`, ErrProviderUnresolved},
		{"missing operation is inconsistent state", http.StatusNotFound, `{"error":"operation not found"}`, ErrOperationNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()
			c := HTTPClients{Client: srv.Client(), PaymentsURL: srv.URL, Token: "t"}
			_, err := c.Status(context.Background(), uuid.New(), "k1")
			if !errors.Is(err, tc.want) {
				t.Fatalf("status %d = %v, want %v", tc.status, err, tc.want)
			}
		})
	}
}

// A decoded 200 carries the full provider-neutral evidence, integer minor units intact.
func TestPSPStatusDecodesEvidence(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/internal/psp/status" {
			t.Errorf("path = %s", r.URL.Path)
		}
		if r.Header.Get("X-Internal-Token") != "t" {
			t.Error("internal token missing")
		}
		if r.URL.Query().Get("idempotency_key") != "k1" {
			t.Errorf("idempotency_key = %q", r.URL.Query().Get("idempotency_key"))
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"outcome":"captured","terminal_no_side_effect":false,"captured":true,"authorized":true,"authorized_amount":1250,"captured_amount":1250,"currency":"EUR"}`))
	}))
	defer srv.Close()
	c := HTTPClients{Client: srv.Client(), PaymentsURL: srv.URL, Token: "t"}
	got, err := c.Status(context.Background(), uuid.New(), "k1")
	if err != nil {
		t.Fatal(err)
	}
	want := PSPStatus{Outcome: "captured", Captured: true, Authorized: true, AuthorizedAmount: 1250, CapturedAmount: 1250, Currency: "EUR"}
	if got != want {
		t.Fatalf("status = %+v, want %+v", got, want)
	}
}

// A 200 that is not exactly one object of the declared shape is not evidence. The caller must get
// the unresolved error, never a PSPStatus that it might read as terminal. The duplicate and the
// undeclared member are beside a complete answer, so only the decoder can refuse them.
func TestPSPStatusMalformed200IsAnError(t *testing.T) {
	complete := encode(t, paymentsStatus("invalid_instrument"))
	for _, tc := range []struct{ name, body string }{
		{"cut object", `{`},
		{"duplicate member", `{"captured":true,` + complete[1:]},
		{"undeclared member", `{"settled":true,` + complete[1:]},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := answering(tc.body).Status(context.Background(), uuid.New(), "k1")
			if !errors.Is(err, ErrProviderUnresolved) || !strings.Contains(err.Error(), "declared shape") {
				t.Errorf("Status(%s) error = %v, want ErrProviderUnresolved for the declared shape", tc.body, err)
			}
			if got != (PSPStatus{}) {
				t.Errorf("Status returned %+v beside the error", got)
			}
		})
	}
}

// Void and refund share the compensation mapping: 409 = wrong compensation for the
// stored evidence (re-derive, not failure, not success), 502 = bound and recoverable.
// The POST body carries only the operation identity — amounts live in payments.
func TestCompensationMapping(t *testing.T) {
	org := uuid.New()
	for _, verb := range []string{"void", "refund"} {
		t.Run(verb, func(t *testing.T) {
			var gotPath, gotBody string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotPath = r.URL.Path
				b := make([]byte, 1024)
				n, _ := r.Body.Read(b)
				gotBody = string(b[:n])
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"status":"` + verb + `ed","fact_id":"` + uuid.NewString() + `","replay":false}`))
			}))
			defer srv.Close()
			c := HTTPClients{Client: srv.Client(), PaymentsURL: srv.URL, Token: "t"}
			call := c.Void
			if verb == "refund" {
				call = c.Refund
			}
			res, err := call(context.Background(), org, "k1")
			if err != nil {
				t.Fatal(err)
			}
			if res.Status != verb+"ed" || res.Replay {
				t.Fatalf("result = %+v", res)
			}
			if gotPath != "/internal/psp/"+verb {
				t.Fatalf("path = %s", gotPath)
			}
			if !strings.Contains(gotBody, org.String()) || !strings.Contains(gotBody, `"k1"`) {
				t.Fatalf("body must carry the operation identity, got %s", gotBody)
			}
		})
	}
	// A 200 whose body does not SAY the compensation completed is not proof of anything
	// — an empty or wrong-status answer (version skew, an upstream bug) must fail
	// closed as unresolved, because callers release seats and mark orders refunded on
	// this result (ai-review B1).
	for _, body := range []string{`{}`, `{"status":"pending","replay":false}`, `{"status":"voided","replay":false}`} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(body))
		}))
		c := HTTPClients{Client: srv.Client(), PaymentsURL: srv.URL, Token: "t"}
		if _, err := c.Refund(context.Background(), org, "k1"); !errors.Is(err, ErrProviderUnresolved) {
			t.Fatalf("refund 200 with body %s = %v, want ErrProviderUnresolved", body, err)
		}
		srv.Close()
	}
	// The cause reaches recovery_last_error, so it does not quote the answer's status.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"card 4242424242424242"}`))
	}))
	defer srv.Close()
	c := HTTPClients{Client: srv.Client(), PaymentsURL: srv.URL, Token: "t"}
	for kind, call := range map[string]func() (CompensationResult, error){
		"void":   func() (CompensationResult, error) { return c.Void(context.Background(), org, "k1") },
		"refund": func() (CompensationResult, error) { return c.Refund(context.Background(), org, "k1") },
	} {
		if _, err := call(); !errors.Is(err, ErrProviderUnresolved) || strings.Contains(err.Error(), "4242") {
			t.Fatalf("%s 200 with an unknown status = %v, want ErrProviderUnresolved without the status", kind, err)
		}
	}
	for _, tc := range []struct {
		status int
		want   error
	}{
		{http.StatusConflict, ErrWrongCompensation},
		{http.StatusBadGateway, ErrProviderUnresolved},
		{http.StatusNotFound, ErrOperationNotFound},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(tc.status)
		}))
		c := HTTPClients{Client: srv.Client(), PaymentsURL: srv.URL, Token: "t"}
		if _, err := c.Refund(context.Background(), org, "k1"); !errors.Is(err, tc.want) {
			t.Fatalf("refund %d = %v, want %v", tc.status, err, tc.want)
		}
		srv.Close()
	}
}

// LookupOperation now surfaces the durable bind time and, when the provider bounds
// same-key replay, the deadline — the runner's park-before-call check reads these.
func TestLookupOperationParsesDeadline(t *testing.T) {
	occurred := time.Date(2026, time.July, 22, 12, 0, 0, 0, time.UTC)
	deadline := occurred.Add(24 * time.Hour)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"resolved":false,"occurred_at":"2026-07-22T12:00:00Z","order_id":"` + operationOrder + `","status_replay_deadline_at":"2026-07-23T12:00:00Z"}`))
	}))
	defer srv.Close()
	c := HTTPClients{Client: srv.Client(), PaymentsURL: srv.URL, Token: "t"}
	op, found, err := c.LookupOperation(context.Background(), uuid.New(), uuid.MustParse(operationOrder), "k1")
	if err != nil || !found {
		t.Fatalf("lookup: found=%v err=%v", found, err)
	}
	if !op.OccurredAt.Equal(occurred) {
		t.Fatalf("occurred_at = %v, want %v", op.OccurredAt, occurred)
	}
	if op.StatusReplayDeadlineAt == nil || !op.StatusReplayDeadlineAt.Equal(deadline) {
		t.Fatalf("deadline = %v, want %v", op.StatusReplayDeadlineAt, deadline)
	}
}

// json.Decoder.Decode stops at the first complete value, so a 200 body with trailing
// bytes decoded cleanly and — since the B1 status check only reads the decoded prefix —
// was accepted as proof a refund completed. The callers release seats and mark orders
// refunded on that answer (ai-review pass 2, F1).
func TestCompensationRejectsTrailingContent(t *testing.T) {
	for _, body := range []string{
		`{"status":"refunded"}garbage`,
		`{"status":"refunded"}{"status":"voided"}`,
		// A `}` or `]` trailer is the case dec.More() answered false for, so the first
		// cut of this fix accepted all three of these — including a whole second value
		// hiding behind a stray brace (ai-review pass 3, P3-3).
		`{"status":"refunded"}}`,
		`{"status":"refunded"}]`,
		`{"status":"refunded"}} {"status":"voided"}`,
	} {
		t.Run(body, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(body))
			}))
			defer srv.Close()

			c := HTTPClients{Client: srv.Client(), PaymentsURL: srv.URL, Token: "t"}
			got, err := c.Refund(context.Background(), uuid.New(), "key")
			if err == nil {
				t.Fatalf("Refund accepted a body with trailing content: %+v", got)
			}
			if got.Status != "" {
				t.Fatalf("Refund returned a result alongside the error: %+v", got)
			}
		})
	}
}

// actOnProviderStatus dispatches on Outcome alone: `declined` goes straight to
// recordAndRelease. A body whose outcome contradicts its money flags would therefore
// free the seats against money the same body says is captured — the release-on-unproven
// case ADR-016 §D3 forbids. Fail closed at the boundary (ai-review pass 2, F2).
//
// Each refused row flips one flag of a complete answer, so it has exactly one contradiction and no
// other check can refuse it (TKT-712).
func TestStatusRejectsContradictoryEvidence(t *testing.T) {
	const noSideEffect, captured, authorized = "terminal_no_side_effect", "captured", "authorized"
	for _, tc := range []struct {
		name, outcome string
		flip          string // the flag to change, or "" for the answer that Payments writes
		ok            bool
	}{
		// The dangerous shapes: a terminal answer carrying live money.
		{"declined but captured", "declined", captured, false},
		{"timeout but authorized", "timeout", authorized, false},
		{"voided but captured", "voided", captured, false},
		{"declined without no-side-effect", "declined", noSideEffect, false},
		{"captured but flagged no-side-effect", "captured", noSideEffect, false},
		{"captured without captured money", "captured", captured, false},
		{"authorized but captured", "authorized", captured, false},
		{"authorized without authorized money", "authorized", authorized, false},
		{"authorized but flagged no-side-effect", "authorized", noSideEffect, false},
		{"invalid_instrument but captured", "invalid_instrument", captured, false},
		{"invalid_instrument but authorized", "invalid_instrument", authorized, false},
		{"invalid_instrument without no-side-effect", "invalid_instrument", noSideEffect, false},
		// A refund's money already came back: no live money, NOT no-side-effect.
		{"refunded flagged no-side-effect", "refunded", noSideEffect, false},
		{"refunded but captured", "refunded", captured, false},
		{"refunded but authorized", "refunded", authorized, false},
		// The shapes payments actually emits must keep passing.
		{"captured", "captured", "", true},
		{"authorized", "authorized", "", true},
		{"declined", "declined", "", true},
		{"timeout", "timeout", "", true},
		{"voided", "voided", "", true},
		{"invalid_instrument", "invalid_instrument", "", true},
		{"refunded", "refunded", "", true},
		// An unknown outcome proves nothing on its own; the runner retries it.
		{"unknown", "unknown", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			answer := paymentsStatus(tc.outcome)
			if tc.flip != "" {
				answer[tc.flip] = !answer[tc.flip].(bool)
			}
			body := encode(t, answer)
			_, err := answering(body).Status(context.Background(), uuid.New(), "key")
			if tc.ok {
				if err != nil {
					t.Fatalf("Status rejected a body payments emits: %v", err)
				}
				return
			}
			if !errors.Is(err, ErrProviderUnresolved) || !strings.Contains(err.Error(), "contradicts") {
				t.Fatalf("Status(%s) = %v, want ErrProviderUnresolved for the contradiction", body, err)
			}
		})
	}
}

// An unset PaymentsToken must behave as it did before the split rather than
// sending an empty credential, which payments fails closed on — a total outage
// presented as an authentication bug.
func TestRecoveryClientsFallBackToTheSharedTokenWhenUnsplit(t *testing.T) {
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Get("X-Internal-Token")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"outcome":"captured","terminal_no_side_effect":false,"captured":true,"authorized":true,"authorized_amount":1,"captured_amount":1,"currency":"EUR"}`))
	}))
	defer srv.Close()
	c := HTTPClients{Client: srv.Client(), PaymentsURL: srv.URL, Token: "shared-token"}
	if _, err := c.Status(context.Background(), uuid.New(), "k1"); err != nil {
		t.Fatalf("status: %v", err)
	}
	if got != "shared-token" {
		t.Errorf("payments received %q, want the shared credential as the fallback", got)
	}
}
