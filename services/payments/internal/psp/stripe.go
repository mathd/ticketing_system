package psp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"ticketing/shared/httpx"
)

// Stripe is the test-mode Stripe adapter behind the psp.PSP port (ADR-032). It talks to the
// Stripe REST API over an INJECTED *http.Client and base URL, so tests replay recorded JSON
// against an httptest.Server and the gate never touches api.stripe.com. It holds no durable
// state: the payments store owns the operation/compensation rows.
type Stripe struct {
	secretKey string
	baseURL   string // e.g. https://api.stripe.com (no trailing slash) or the httptest URL
	client    *http.Client
}

// stripeCallTimeout bounds a provider call when the caller supplies no client. It was
// http.DefaultClient — no timeout at all — on the outermost leg of the money path, so a
// hung Stripe call could outlive commerce's 2-minute recovery grace period and let a live
// checkout and the recovery runner act on the same order (TKT-116). It nests inside the
// 30s obs.Client() bound its callers sit behind, and outside recovery's stricter 10s.
const stripeCallTimeout = 15 * time.Second

// maxStripeResponseBytes bounds a provider response body. stripeCallTimeout bounds
// how LONG a call may take; it says nothing about how MANY bytes arrive, so a
// provider streaming steadily inside its deadline allocated without a ceiling on
// the outermost leg of the money path.
//
// 4 MiB is far above any real Stripe payload — the largest thing this adapter reads
// is a 100-item refund list page — and far below what threatens the process. An
// oversize body is refused rather than truncated, and every do() error path already
// maps to Unknown, so refusing one classifies the operation as ambiguous and leaves
// it recoverable. That is the required direction: a body we would not read is a body
// we cannot classify, and inventing a terminal outcome from one is how a captured
// payment gets recorded as declined (ADR-016 §Dec3).
const maxStripeResponseBytes int64 = 4 << 20

// NewStripe builds the adapter. secretKey is the Basic-auth username (password empty).
//
// The scheme is checked here rather than trusted from the caller: the secret key
// travels on EVERY request as Basic auth, so an http:// base URL puts a live
// credential on the wire in cleartext. Production hard-codes https://api.stripe.com
// today — this makes a later config change fail at boot instead of silently
// downgrading. Loopback is exempt because that is where httptest serves from, and
// nowhere else. A panic rather than an error: it is a boot-time misconfiguration
// with no recovery, and the alternative is a running payments service.
//
// The adapter follows no redirect (ADR-032): the answer of another request is not the answer to
// this one. The rule is set on a copy, because the caller can share its client.
func NewStripe(secretKey, baseURL string, client *http.Client) *Stripe {
	if !secureBaseURL(baseURL) {
		panic("psp: Stripe base URL must be https:// (loopback http is allowed for tests); got " + baseURL)
	}
	if client == nil {
		client = &http.Client{Timeout: stripeCallTimeout}
	}
	direct := *client
	direct.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &Stripe{secretKey: secretKey, baseURL: strings.TrimRight(baseURL, "/"), client: &direct}
}

// secureBaseURL reports whether baseURL may carry the secret key. Parsed rather
// than prefix-matched: "https://evil@..." and a bare host both have to resolve to a
// host before the loopback exemption can be judged, and net.ParseIP is what decides
// loopback — not a string test for "localhost" that 127.0.0.1 fails.
func secureBaseURL(baseURL string) bool {
	u, err := url.Parse(baseURL)
	if err != nil {
		return false
	}
	if u.Scheme == "https" {
		return true
	}
	if u.Scheme != "http" {
		return false
	}
	host := u.Hostname()
	return host == "localhost" || net.ParseIP(host).IsLoopback()
}

// stripePI is the subset of a PaymentIntent we read. Unknown fields are ignored by
// encoding/json, which is what lets a hand-written fixture carry extra keys.
type stripePI struct {
	ID           string `json:"id"`
	Status       string `json:"status"`
	Currency     string `json:"currency"`
	LatestCharge string `json:"latest_charge"`
	// AmountReceived is what Stripe says it actually captured, as opposed to the `amount`
	// we asked for (TKT-257). A POINTER because absence and zero are different states and
	// both occur: Stripe sends `amount_received: 0` on a requires_capture intent — a real
	// zero — while an intent that omits the key entirely has told us nothing. Recording the
	// second as zero would forge a confirmation; recording it as the request is the defect
	// this field exists to end.
	AmountReceived *int64 `json:"amount_received"`
}

// confirmedCapture builds the provider-confirmed money for a SETTLED capture, or nil when
// the provider reported no figure. Only ever called on the succeeded path: an authorization
// has moved no money, so its `amount_received: 0` must not become a confirmation of zero.
func (pi stripePI) confirmedCapture() *ConfirmedMoney {
	if pi.AmountReceived == nil {
		return nil
	}
	return &ConfirmedMoney{Amount: *pi.AmountReceived, Currency: uc(pi.Currency)}
}

// confirmedRefund builds the provider-confirmed money for a SETTLED refund. Stripe always
// sends `amount` on a refund object, so absence here means a malformed or foreign payload
// rather than a provider that declined to say — either way, no confirmation.
func (rf stripeRefund) confirmedRefund() *ConfirmedMoney {
	if rf.Amount == 0 && rf.Currency == "" {
		return nil
	}
	return &ConfirmedMoney{Amount: rf.Amount, Currency: uc(rf.Currency)}
}

type stripeRefund struct {
	ID     string `json:"id"`
	Status string `json:"status"`
	// The fields below identify a refund found by listing (TKT-116). Metadata carries the
	// compensation key we stamp at creation — it is what distinguishes a refund THIS system
	// issued from one someone made in the Stripe dashboard.
	Amount        int64  `json:"amount"`
	Currency      string `json:"currency"`
	Object        string `json:"object"`
	PaymentIntent string `json:"payment_intent"`
	// Metadata values are POINTERS (R4-2): a map[string]string decodes a null value to "",
	// which reads as "not our stamp". A present null stamp is unreadable evidence, not absence.
	Metadata map[string]*string `json:"metadata"`
}

// stripeRefundList is a Stripe list response. has_more drives cursor pagination.
//
// Data and HasMore are POINTERS on purpose (ai-review F1). Go zero values make a missing
// `has_more` read as false and a missing `data` read as empty — which is precisely the
// shape of "this PaymentIntent has no refunds", the one answer that licenses submitting a
// new one. A page that merely decodes without error is not evidence of absence; presence
// has to be checked, not inferred.
//
// Entries are pointers for the same reason (R2-2): a null entry decodes to a zero-value struct
// without error, and that struct has no stamp, so it would read as somebody else's refund.
type stripeRefundList struct {
	Object  string           `json:"object"`
	Data    *[]*stripeRefund `json:"data"`
	HasMore *bool            `json:"has_more"`
}

// complete reports whether the page carries the fields a conclusive answer needs.
func (l stripeRefundList) complete() bool {
	return l.Object == "list" && l.Data != nil && l.HasMore != nil
}

// refundMatch is the verdict on one listed refund. Three outcomes, not two: see classify.
type refundMatch int

const (
	// refundMatchNo — somebody else's refund. Says nothing about ours.
	refundMatchNo refundMatch = iota
	// refundMatchYes — ours, corroborated.
	refundMatchYes
	// refundMatchInconclusive — carries our stamp but the evidence disagrees or is absent.
	refundMatchInconclusive
)

type stripeError struct {
	Err struct {
		Code    string `json:"code"`
		Message string `json:"message"`
		Type    string `json:"type"`
		Param   string `json:"param"`
		// PaymentIntent is nil when the member is absent or null. Any other value says that an intent
		// exists, whatever its shape.
		PaymentIntent *json.RawMessage `json:"payment_intent"`
	} `json:"error"`
	// undecoded: the envelope did not decode without an error. The decoder keeps the members it read
	// before the error, so their values alone do not prove a readable envelope.
	undecoded bool
	// resent: the transport rewound the request body, so this can be the answer to a second send.
	resent bool
}

// errNoSuchPaymentMethod has a fixed text: Stripe's message names the token.
var errNoSuchPaymentMethod = fmt.Errorf("stripe: no such payment method: %w", ErrInvalidToken)

// missingPaymentMethod reports the one answer to a create-intent request that proves a token refusal
// (ADR-032 gives the reason for each predicate). It fails closed: every other answer keeps the
// result of classifyError.
func missingPaymentMethod(status int, se *stripeError) bool {
	return status == http.StatusBadRequest && !se.undecoded && !se.resent &&
		se.Err.Type == "invalid_request_error" &&
		se.Err.Code == "resource_missing" &&
		se.Err.Param == "payment_method" &&
		se.Err.PaymentIntent == nil
}

// unknown is a transport/ambiguity failure: no proof of side effect. NEVER terminal —
// recovery must not release a claim on it (ADR-016 §Dec3).
func unknown(err error) (Result, error) { return Result{Outcome: Unknown}, err }

// do performs one Stripe HTTP call. A transport failure (no response) returns a non-nil
// error AND leaves the caller to map it to Unknown. A non-2xx returns the decoded error
// envelope. A 2xx returns the raw body for the caller to parse.
//
// There is a THIRD error mode, and it is the one that reads like the happy path: a
// response whose body exceeded maxStripeResponseBytes returns the real status code
// alongside a nil body and a non-nil error. Status is therefore NOT a safe thing to
// branch on first — a 200 here is a request Stripe answered and this adapter refused
// to read, which is Unknown, not success.
//
// A 3xx is the fourth mode, with or without a Location: its status, and a non-nil error that does
// not name the target. Its body is never read, so no caller can classify it. A Location that the Go
// client cannot parse is a transport failure instead, and that error quotes it.
//
// So: check err BEFORE status or the *stripeError, on every path. Every current call
// site does, which is what keeps an unread body ambiguous rather than terminal, and
// inventing a terminal outcome from one is how a captured payment gets recorded as
// declined (ADR-016 §Dec3).
func (s *Stripe) do(ctx context.Context, method, path, idempotencyKey string, form url.Values) (int, []byte, *stripeError, error) {
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	req, err := http.NewRequestWithContext(ctx, method, s.baseURL+path, body)
	if err != nil {
		return 0, nil, nil, err
	}
	// The transport can send a request again on a new connection, and it rewinds the body to do that.
	resent := false
	if rewind := req.GetBody; rewind != nil {
		req.GetBody = func() (io.ReadCloser, error) {
			resent = true
			return rewind()
		}
	}
	req.SetBasicAuth(s.secretKey, "")
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	if idempotencyKey != "" {
		req.Header.Set("Idempotency-Key", idempotencyKey)
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return 0, nil, nil, err // transport failure -> Unknown at the call site
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		return resp.StatusCode, nil, nil, fmt.Errorf("stripe status %d: redirect refused", resp.StatusCode)
	}
	raw, err := httpx.ReadResponseBody(resp.Body, maxStripeResponseBytes)
	if err != nil {
		return resp.StatusCode, nil, nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		se := stripeError{resent: resent}
		se.undecoded = json.Unmarshal(raw, &se) != nil // best effort; may be empty
		return resp.StatusCode, raw, &se, nil
	}
	return resp.StatusCode, raw, nil, nil
}

// classifyError maps a non-2xx Stripe response to a Result. A card_error / decline is the
// only TERMINAL mapping (Declined, no side effect). Everything else — rate limits, 5xx,
// auth/config errors, malformed envelopes — is Unknown or a hard error, never terminal
// (plan-final A1/A2, ADR-016 §Dec3).
func classifyError(status int, se *stripeError) (Result, error) {
	if se != nil && se.Err.Type == "card_error" {
		return Result{Outcome: Declined, TerminalNoSideEffect: true}, nil
	}
	// 429 / 5xx: the request may have reached Stripe — ambiguous, not terminal.
	// 401/403: configuration error — hard, non-terminal. 4xx invalid_request: hard, but the
	// durable operation stays recoverable rather than being invented as terminal.
	msg := "stripe error"
	if se != nil && se.Err.Message != "" {
		msg = se.Err.Message
	}
	return Result{Outcome: Unknown}, fmt.Errorf("stripe status %d: %s", status, msg)
}

// mapPIStatus maps a PaymentIntent status to a normalized Result. Known-but-not-terminal
// statuses (processing, requires_action, requires_confirmation, requires_payment_method)
// map to Unknown, never Declined (plan-final A2).
func mapPIStatus(pi stripePI) (Result, error) {
	switch pi.Status {
	case "requires_capture":
		return Result{Outcome: Authorized, Authorized: true, ProviderRef: pi.ID}, nil
	case "succeeded":
		return Result{Outcome: Captured, Captured: true, Authorized: true, ProviderRef: pi.ID, ProviderChargeRef: pi.LatestCharge, Confirmed: pi.confirmedCapture()}, nil
	case "canceled":
		return Result{Outcome: Voided, TerminalNoSideEffect: true, ProviderRef: pi.ID}, nil
	case "processing", "requires_action", "requires_confirmation", "requires_payment_method":
		return Result{Outcome: Unknown, ProviderRef: pi.ID}, fmt.Errorf("stripe payment intent not settled: %s", pi.Status)
	default:
		// Unknown/future status: fail closed as Unknown, never Declined.
		return Result{Outcome: Unknown, ProviderRef: pi.ID}, fmt.Errorf("stripe payment intent unknown status %q", pi.Status)
	}
}

func lc(currency string) string { return strings.ToLower(currency) }

// uc normalizes a provider currency to the uppercase ISO-4217 form payments stores and
// compares against (the schema pins `^[A-Z]{3}$`). Stripe speaks lowercase; every other
// money value in this service is uppercase, and comparing across the two would make a
// currency guard fail on every well-behaved response.
func uc(currency string) string { return strings.ToUpper(currency) }

// createIntent creates+confirms a manual-capture PaymentIntent under idempotencyKey.
func (s *Stripe) createIntent(ctx context.Context, req AuthorizeRequest) (stripePI, *stripeError, int, error) {
	form := url.Values{}
	form.Set("amount", strconv.FormatInt(req.Amount, 10))
	form.Set("currency", lc(req.Currency))
	form.Set("capture_method", "manual")
	form.Set("payment_method", req.PaymentToken)
	form.Set("confirm", "true")
	status, raw, se, err := s.do(ctx, http.MethodPost, "/v1/payment_intents", req.IdempotencyKey, form)
	if err != nil {
		return stripePI{}, nil, status, err
	}
	if se != nil {
		return stripePI{}, se, status, nil
	}
	var pi stripePI
	if err := json.Unmarshal(raw, &pi); err != nil {
		return stripePI{}, nil, status, err
	}
	return pi, nil, status, nil
}

// Authorize creates a manual-capture PaymentIntent and, on the immediate-capture charge
// path, captures it internally — returning Captured, exactly like the fake, so the charge
// handler is unchanged and never leaves a hold stranded (plan-final F2). A decline on create
// is Declined (terminal); a transport failure is Unknown. A missing payment method is
// ErrInvalidToken, here only: the same answer to a status replay can follow a create that worked.
func (s *Stripe) Authorize(ctx context.Context, req AuthorizeRequest) (Result, error) {
	pi, se, status, err := s.createIntent(ctx, req)
	if err != nil {
		return unknown(err)
	}
	if se != nil {
		if missingPaymentMethod(status, se) {
			return unknown(errNoSuchPaymentMethod)
		}
		return classifyError(status, se)
	}
	switch pi.Status {
	case "requires_capture":
		// Authorized — now capture it (immediate-capture charge flow). Reuse a derived
		// idempotency key so a retry of the whole Authorize is safe.
		return s.Capture(ctx, pi.ID, req.Amount, req.Currency)
	case "succeeded":
		// Already captured (some flows capture on confirm) — done.
		return Result{Outcome: Captured, Captured: true, Authorized: true, ProviderRef: pi.ID, ProviderChargeRef: pi.LatestCharge, Confirmed: pi.confirmedCapture()}, nil
	default:
		// requires_action / processing / etc. on the charge path: not settled, not terminal.
		return mapPIStatus(pi)
	}
}

// Capture captures a prior authorization -> Captured. Any capture-stage failure — even a
// card_error — is Unknown with the ProviderRef PRESERVED, never terminal Declined: the
// PaymentIntent already exists holding the customer's funds, so "no side effect" would be
// a lie and dropping the pi_ identity would strand the hold with no way to void it
// (ai-review A1). The unresolved operation stays recoverable via Status.
func (s *Stripe) Capture(ctx context.Context, providerRef string, amount int64, currency string) (Result, error) {
	form := url.Values{}
	if amount > 0 {
		form.Set("amount_to_capture", strconv.FormatInt(amount, 10))
	}
	// The capture key is operation-derived and stable; like the Status replay it is only
	// idempotent within Stripe's ~24h key retention (ADR-032 §Status/replay amendment).
	// Past the window an already-captured PI answers with an error we map to Unknown —
	// still recoverable, because Status's GET retrieve does not depend on the key.
	status, raw, se, err := s.do(ctx, http.MethodPost, "/v1/payment_intents/"+providerRef+"/capture", "capture:"+providerRef, form)
	if err != nil {
		return Result{Outcome: Unknown, ProviderRef: providerRef}, err
	}
	if se != nil {
		msg := "stripe capture failed"
		if se.Err.Message != "" {
			msg = se.Err.Message
		}
		return Result{Outcome: Unknown, ProviderRef: providerRef}, fmt.Errorf("stripe capture status %d: %s", status, msg)
	}
	var pi stripePI
	if err := json.Unmarshal(raw, &pi); err != nil {
		return Result{Outcome: Unknown, ProviderRef: providerRef}, err
	}
	if pi.Status == "succeeded" {
		return Result{Outcome: Captured, Captured: true, Authorized: true, ProviderRef: pi.ID, ProviderChargeRef: pi.LatestCharge, Confirmed: pi.confirmedCapture()}, nil
	}
	return mapPIStatus(pi)
}

// Void cancels an uncaptured authorization -> Voided (terminal-no-side-effect).
func (s *Stripe) Void(ctx context.Context, providerRef, idempotencyKey string) (Result, error) {
	status, raw, se, err := s.do(ctx, http.MethodPost, "/v1/payment_intents/"+providerRef+"/cancel", idempotencyKey, url.Values{})
	if err != nil {
		return unknown(err)
	}
	if se != nil {
		return classifyError(status, se)
	}
	var pi stripePI
	if err := json.Unmarshal(raw, &pi); err != nil {
		return unknown(err)
	}
	if pi.Status == "canceled" {
		return Result{Outcome: Voided, TerminalNoSideEffect: true, ProviderRef: pi.ID}, nil
	}
	return Result{Outcome: Unknown, ProviderRef: pi.ID}, fmt.Errorf("stripe void did not cancel: status %q", pi.Status)
}

// Refund refunds a captured charge -> Refunded (only on Stripe status "succeeded"; a
// "pending" refund is ErrRefundPending and a "failed" or "canceled" one is the terminal
// ErrRefundFailed (TKT-144). Both are errors, so the caller keeps the compensation bound and
// does not append payment.refunded to the append-only journal — plan-final A7). A POST that
// answers "succeeded" is re-read by its id, and the current refund decides (currentRefund).
func (s *Stripe) Refund(ctx context.Context, providerRef, idempotencyKey string, amount int64, currency string) (Result, error) {
	// RESOLVE before submitting. A refund Stripe settled whose response we lost leaves no
	// re_ reference to retrieve, so the recorded-ref dispatch cannot help. Within Stripe's
	// ~24h idempotency retention a same-key POST replays the original; past it the SAME key
	// submits a SECOND refund, which fails as already-fully-refunded — payments 502s
	// forever and commerce parks an order whose buyer already has their money (TKT-116).
	// ADR-032 §Status/replay: the retention window is a hard deadline, not a retry budget.
	if res, done, err := s.resolveRefund(ctx, providerRef, idempotencyKey, amount, currency); done {
		return res, err
	}
	form := url.Values{}
	form.Set("payment_intent", providerRef)
	if amount > 0 {
		form.Set("amount", strconv.FormatInt(amount, 10))
	}
	// The stamp that makes this refund recognizable as ours on a later resolution pass.
	// Without it the convergence above cannot tell our refund from a dashboard one.
	form.Set("metadata["+compensationKeyMetadata+"]", idempotencyKey)
	status, raw, se, err := s.do(ctx, http.MethodPost, "/v1/refunds", idempotencyKey, form)
	if err != nil {
		return unknown(err)
	}
	if se != nil {
		return classifyError(status, se)
	}
	var rf stripeRefund
	if err := json.Unmarshal(raw, &rf); err != nil {
		return unknown(err)
	}
	res, err := mapRefundStatus(rf)
	if err != nil || res.Outcome != Refunded {
		return res, err
	}
	return s.currentRefund(ctx, rf.ID)
}

// currentRefund re-reads a refund that a POST answered `succeeded`, and maps its CURRENT state
// (RA5-2, ADR-087 §13). A POST answer is not current evidence: within the key retention Stripe
// replays the original response body for the same key, and a refund that succeeded can fail
// later. So the retrieved object decides the outcome and carries the confirmed money. A failed
// re-read, or an object that is not the refund the POST named, is Unknown: the caller keeps the
// leg bound, and the next dispatch resolves from the listing.
func (s *Stripe) currentRefund(ctx context.Context, id string) (Result, error) {
	if id == "" {
		return unknown(errors.New("stripe refund POST answered succeeded with no refund id"))
	}
	status, raw, se, err := s.do(ctx, http.MethodGet, "/v1/refunds/"+url.PathEscape(id), "", nil)
	if err != nil {
		return Result{Outcome: Unknown, ProviderRef: id}, err
	}
	if se != nil {
		// Never classifyError: its card_error mapping is terminal-no-side-effect, and this
		// refund was created. Any error envelope here is Unknown.
		return Result{Outcome: Unknown, ProviderRef: id}, fmt.Errorf("stripe refund re-read status %d: %s", status, se.Err.Message)
	}
	var cur stripeRefund
	if err := json.Unmarshal(raw, &cur); err != nil {
		return Result{Outcome: Unknown, ProviderRef: id}, err
	}
	if cur.ID != id {
		return Result{Outcome: Unknown, ProviderRef: id}, fmt.Errorf("stripe refund re-read of %q returned %q", id, cur.ID)
	}
	// The retrieve must describe a refund: another object type with the same id, status and
	// money is not evidence that money came back (TKT-525).
	if cur.Object != "refund" {
		return Result{Outcome: Unknown, ProviderRef: id}, fmt.Errorf("stripe refund re-read of %q returned object %q", id, cur.Object)
	}
	return mapRefundStatus(cur)
}

// compensationKeyMetadata is the Stripe refund metadata key carrying the compensation's
// idempotency key. Stripe does not echo the Idempotency-Key header on the refund object,
// so this stamp is the only way a later listing can identify a refund as ours.
const compensationKeyMetadata = "compensation_key"

// refundListPages bounds cursor pagination. A PaymentIntent has a handful of refunds at
// most; the bound exists so a provider that never clears has_more cannot spin forever.
const refundListPages = 10

// resolveRefund searches the PaymentIntent's refunds for one THIS system already created
// under idempotencyKey.
//
// done=true means Refund must return (res, err) WITHOUT submitting — either a match was
// found, or the listing did not conclusively prove that no refund exists. The second case
// is the important one: a transport failure, a provider error or a malformed page proves
// nothing, and submitting on it is how you refund twice. Fail closed; the compensation
// stays bound and recoverable, which is what a 502 upstream already means.
//
// done=false — the only path that licenses a POST — requires a complete, successful
// listing with no match.
func (s *Stripe) resolveRefund(ctx context.Context, providerRef, idempotencyKey string, amount int64, currency string) (Result, bool, error) {
	var res Result
	var resErr error
	matched := false
	if fail := s.listRefunds(ctx, providerRef, func(rf stripeRefund) bool {
		switch rf.classify(providerRef, idempotencyKey, amount, currency) {
		case refundMatchYes:
			// Including a FAILED refund: the money did not come back, so this is not
			// resolved — but re-submitting would be a fresh money movement chosen by a
			// heuristic. mapRefundStatus returns the terminal ErrRefundFailed carrying
			// the re_, which is the evidence a human reconciles from. The platform never
			// re-submits a failed refund (ADR-032 §Refund rule 3, TKT-347).
			res, resErr = mapRefundStatus(rf)
			matched = true
			return true
		case refundMatchInconclusive:
			res, resErr = unknown(fmt.Errorf("stripe refund %q carries this compensation key with evidence that does not corroborate it", rf.ID))
			matched = true
			return true
		}
		return false
	}); fail != nil {
		return fail.res, true, fail.err
	}
	if matched {
		return res, true, resErr
	}
	return Result{}, false, nil // conclusively absent: submitting is safe
}

// refundListFailure is a listing that did not complete: what Refund returns instead of a POST.
type refundListFailure struct {
	res Result
	err error
}

// listRefunds pages through a PaymentIntent's refunds and calls visit on each, in order, until
// visit returns true or the listing ends. It is the ONE listing path, shared by resolveRefund
// (which may lead to a POST) and ProveRefundFailure (which never does), so the two cannot
// disagree about what a complete listing is.
//
// The WHOLE listing is read and validated before visit sees any entry (R4-1, R4-2): a page that
// decodes is not evidence on its own, and a later page can show that an earlier one was not what
// it claimed.
//
// nil means the listing completed or visit stopped it. Anything else is a failure that proves
// nothing: a transport failure, a provider error, a malformed or incomplete page, an entry that
// is not a refund, an entry with no id or no metadata, a null compensation stamp, a refund id
// listed twice anywhere in the listing (which also covers a page that holds its own cursor or an
// older one, and a cursor that does not advance), an empty page after a page that said more
// follow, or a listing that does not terminate.
func (s *Stripe) listRefunds(ctx context.Context, providerRef string, visit func(stripeRefund) bool) *refundListFailure {
	fail := func(res Result, err error) *refundListFailure { return &refundListFailure{res: res, err: err} }
	q := url.Values{}
	q.Set("payment_intent", providerRef)
	q.Set("limit", "100")
	seen := map[string]bool{}
	var all []stripeRefund
	for page := 0; ; page++ {
		if page == refundListPages {
			return fail(unknown(errors.New("stripe refund list did not terminate")))
		}
		status, raw, se, err := s.do(ctx, http.MethodGet, "/v1/refunds?"+q.Encode(), "", nil)
		if err != nil {
			return fail(unknown(err))
		}
		if se != nil {
			return fail(classifyError(status, se))
		}
		var list stripeRefundList
		if err := json.Unmarshal(raw, &list); err != nil {
			return fail(unknown(err))
		}
		if !list.complete() {
			return fail(unknown(errors.New("stripe refund list page is missing object/data/has_more")))
		}
		data := *list.Data
		// A page after the first exists only because the page before it said more entries
		// follow. An empty one contradicts that promise, whatever its own has_more says (RA5-1):
		// the entries the cursor led to are missing, so absence is unprovable. Only the FIRST
		// page may be empty, and only when it is also the last (the guard after the entries).
		if page > 0 && len(data) == 0 {
			return fail(unknown(errors.New("stripe refund list returned an empty page after a page that promised more")))
		}
		// Every entry must be classifiable: a refund object, an id to name it and a metadata
		// object to read the stamp from. Stripe sends `metadata: {}` on an unstamped refund; a
		// null or missing one is not evidence that the refund is unstamped, and neither is a
		// stamp that is present but null.
		//
		// Every id must be new to the WHOLE listing, the final page included (R4-1). A repeated
		// id means the provider did not advance past it: what the listing claims to complete
		// proves nothing.
		for _, rf := range data {
			if rf == nil || rf.Object != "refund" || rf.ID == "" || rf.Metadata == nil {
				return fail(unknown(errors.New("stripe refund list entry is not a refund with an id and metadata")))
			}
			if stamp, ok := rf.Metadata[compensationKeyMetadata]; ok && stamp == nil {
				return fail(unknown(fmt.Errorf("stripe refund %q has a null compensation stamp", rf.ID)))
			}
			if seen[rf.ID] {
				return fail(unknown(fmt.Errorf("stripe refund list holds refund %q twice", rf.ID)))
			}
			seen[rf.ID] = true
			all = append(all, *rf)
		}
		if !*list.HasMore {
			break
		}
		if len(data) == 0 {
			// More pages exist but this one carries no id to advance the cursor past, so
			// no further page can be reached: absence is unprovable.
			return fail(unknown(errors.New("stripe refund list reports more pages but returned none")))
		}
		q.Set("starting_after", data[len(data)-1].ID)
	}
	for _, rf := range all {
		if visit(rf) {
			return nil
		}
	}
	return nil
}

// ProveRefundFailure implements RefundFailureProver (TKT-525, ADR-087). It lists and reads; it
// never submits.
//
// It shares resolveRefund's listing, its match rule (classify) and its status mapping
// (mapRefundStatus), with one difference that matters for proof: it scans the WHOLE listing
// rather than stopping at the first match. resolveRefund only needs to know whether to submit;
// a proof must also know that no second stamped refund exists, because a second one means the
// leg's history is not what its row says.
func (s *Stripe) ProveRefundFailure(ctx context.Context, providerRef, idempotencyKey string, amount int64, currency string) (RefundFailureProof, error) {
	if providerRef == "" || idempotencyKey == "" {
		return RefundFailureProof{}, fmt.Errorf("%w: no provider charge reference or refund key to look under", ErrRefundProofInconclusive)
	}
	// Uncorroborated stamped evidence is tracked by a count, never by its id: an object with no
	// id is uncorroborated too, and an empty id must not read as "none seen" (R1-2). It takes
	// precedence over any corroborated match, so mixed stamped evidence is 502, not 409.
	var matches []stripeRefund
	uncorroborated := 0
	if fail := s.listRefunds(ctx, providerRef, func(rf stripeRefund) bool {
		switch rf.classify(providerRef, idempotencyKey, amount, currency) {
		case refundMatchYes:
			matches = append(matches, rf)
		case refundMatchInconclusive:
			uncorroborated++
		}
		return false
	}); fail != nil {
		return RefundFailureProof{}, fmt.Errorf("%w: %v", ErrRefundProofInconclusive, fail.err)
	}
	if uncorroborated > 0 {
		return RefundFailureProof{}, fmt.Errorf("%w: %d stripe refunds carry this key with evidence that does not corroborate it", ErrRefundProofInconclusive, uncorroborated)
	}
	switch len(matches) {
	case 0:
		return RefundFailureProof{}, fmt.Errorf("%w: no refund carries this key", ErrRefundProofInconclusive)
	case 1:
	default:
		return RefundFailureProof{}, fmt.Errorf("%w: %d refunds carry this key", ErrRefundProofContradicted, len(matches))
	}
	res, err := mapRefundStatus(matches[0])
	var failed *RefundFailedError
	switch {
	case errors.As(err, &failed):
		if !strings.HasPrefix(failed.ProviderRef, "re_") || len(failed.ProviderRef) <= len("re_") {
			return RefundFailureProof{}, fmt.Errorf("%w: failed refund has no usable reference", ErrRefundProofInconclusive)
		}
		return RefundFailureProof{ProviderRef: failed.ProviderRef}, nil
	case err == nil && res.Outcome == Refunded:
		return RefundFailureProof{}, fmt.Errorf("%w: stripe refund %q succeeded", ErrRefundProofContradicted, matches[0].ID)
	default:
		return RefundFailureProof{}, fmt.Errorf("%w: stripe refund %q is not terminal (%q)", ErrRefundProofInconclusive, matches[0].ID, matches[0].Status)
	}
}

// classify decides whether a listed refund is the one this compensation created.
//
// Three verdicts, not two (ai-review F1). The metadata stamp is the identity: a refund
// without it is somebody else's action — a dashboard refund — and adopting it would
// fabricate a payments-owned fact for money we did not move, the same rule ADR-032 applies
// to an externally released hold. That is a clean NO.
//
// The third verdict exists for the dangerous middle: a refund carrying OUR key whose
// corroborating evidence is absent or disagrees. Calling that NO would license a second
// refund on top of one that probably is ours; calling it YES would append a money fact on
// evidence that does not confirm it. Neither is defensible, so it fails closed and a human
// looks. An earlier revision folded this case into NO — the reviewer was right that the
// leniency quietly broke the fail-closed rule the rest of this function exists to keep.
func (rf stripeRefund) classify(providerRef, idempotencyKey string, amount int64, currency string) refundMatch {
	stamp := rf.Metadata[compensationKeyMetadata]
	if idempotencyKey == "" || stamp == nil || *stamp != idempotencyKey {
		return refundMatchNo
	}
	if rf.ID == "" || rf.PaymentIntent != providerRef || rf.Currency != lc(currency) {
		return refundMatchInconclusive
	}
	// amount is the compensation's durable basis and is always the stored captured amount,
	// which compensationAllowed guarantees is positive. A non-positive one cannot
	// corroborate anything, so it does not get to license adoption either.
	if amount <= 0 || rf.Amount != amount {
		return refundMatchInconclusive
	}
	return refundMatchYes
}

// mapRefundStatus maps a refund object to a Result. pending is ErrRefundPending so the
// caller persists the re_ ref and later RESOLVES it via Status — never re-submits.
func mapRefundStatus(rf stripeRefund) (Result, error) {
	switch rf.Status {
	case "succeeded":
		// Attached HERE, inside the shared mapper, and not at the callers: this function
		// has three (the Refund POST, resolveRefund's adoption of a lost refund, and
		// Status's re_ retrieve). Confirming at the callers would leave the two
		// crash-recovery paths — the ones that exist precisely because a response was
		// lost — carrying no confirmation (TKT-257).
		return Result{Outcome: Refunded, ProviderRef: rf.ID, Confirmed: rf.confirmedRefund()}, nil
	case "pending":
		return Result{Outcome: Unknown, ProviderRef: rf.ID}, ErrRefundPending
	case "failed", "canceled":
		return Result{Outcome: Unknown, ProviderRef: rf.ID}, &RefundFailedError{ProviderRef: rf.ID}
	default:
		return Result{Outcome: Unknown, ProviderRef: rf.ID}, fmt.Errorf("stripe refund not settled: status %q", rf.Status)
	}
}

// RefundFailedError reports a provider-terminal refund refusal and carries its Stripe
// refund reference for reconciliation.
type RefundFailedError struct {
	ProviderRef string
}

func (e *RefundFailedError) Error() string { return ErrRefundFailed.Error() }

func (e *RefundFailedError) Unwrap() error { return ErrRefundFailed }

// ErrRefundFailed reports a refund the provider definitively failed or canceled.
var ErrRefundFailed = errors.New("psp: refund failed")

// ErrRefundPending reports a refund the provider accepted but has not settled. The caller
// keeps the compensation bound, persists the refund reference, and resolves it later by
// retrieving that reference (Status with a re_ ProviderRef) — re-submitting the refund
// under the same idempotency key would only replay the provider's original "pending"
// snapshot, and after key expiry could mint a second refund (ai-review B3).
var ErrRefundPending = errors.New("psp: refund pending")

// Status resolves an operation via ProviderRef (GET retrieve) or, when no ProviderRef was
// persisted, by REPLAYING the original create under the SAME idempotency key (never a fresh
// key — Stripe idempotency returns the original PaymentIntent, so no duplicate charge).
func (s *Stripe) Status(ctx context.Context, req StatusRequest) (Result, error) {
	// A refund reference resolves against the refund object (ai-review B3): retrieving is
	// the only way to observe a pending refund settle.
	if strings.HasPrefix(req.ProviderRef, "re_") {
		status, raw, se, err := s.do(ctx, http.MethodGet, "/v1/refunds/"+req.ProviderRef, "", nil)
		if err != nil {
			return unknown(err)
		}
		if se != nil {
			return classifyError(status, se)
		}
		var rf stripeRefund
		if err := json.Unmarshal(raw, &rf); err != nil {
			return unknown(err)
		}
		return mapRefundStatus(rf)
	}
	if req.ProviderRef != "" {
		status, raw, se, err := s.do(ctx, http.MethodGet, "/v1/payment_intents/"+req.ProviderRef, "", nil)
		if err != nil {
			return unknown(err)
		}
		if se != nil {
			return classifyError(status, se)
		}
		var pi stripePI
		if err := json.Unmarshal(raw, &pi); err != nil {
			return unknown(err)
		}
		return mapPIStatus(pi)
	}
	// No provider ref: replay the create under the ORIGINAL key. This only learns the
	// outcome; it does not capture. BOUNDED: Stripe retains idempotency keys ~24h — after
	// that this same-key replay would CREATE a new PaymentIntent instead of returning the
	// original (ADR-032 §Status/replay amendment). Resolution must happen within the
	// window; an older ref-less operation is a manual-reconciliation case.
	pi, se, status, err := s.createIntent(ctx, AuthorizeRequest{
		Amount: req.Amount, Currency: req.Currency, PaymentToken: req.PaymentToken, IdempotencyKey: req.IdempotencyKey,
	})
	if err != nil {
		return unknown(err)
	}
	if se != nil {
		return classifyError(status, se)
	}
	return mapPIStatus(pi)
}
