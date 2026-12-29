package recovery

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"

	"ticketing/services/commerce/internal/exactcall"
	"ticketing/services/commerce/internal/peercred"
	"ticketing/services/commerce/internal/peerevidence"
	"ticketing/services/commerce/internal/store"
)

// HTTPClients adapts the recovery runner's ports to the internal service APIs. The
// runner is background work with no request on the stack, so it owns its own client
// rather than borrowing the API server's.
//
// It implements the Payments and Inventory ports only. Completer is a pure database
// transaction and Journal composes a database write with an HTTP post, so neither
// belongs on the type whose whole job is talking HTTP to another service.
type HTTPClients struct {
	Client                    *http.Client
	InventoryURL, PaymentsURL string
	// Token opens inventory's internal surface; PaymentsToken opens payments' (ai-review S8).
	// Each method names the credential kind that it sends (ADR-090). An empty PaymentsToken
	// takes Token, as in the API server; main.go never leaves it empty.
	Token         string
	PaymentsToken string
}

// maxPeerAnswerBytes bounds one answer. Each peer writes a small object of fixed fields. The one
// exception is the reference in a refund 422, which has no maximum length: above this limit the
// refusal is unresolved, and the pass retries (ADR-090).
const maxPeerAnswerBytes = 64 << 10

// do sends one request, with `in` as the JSON body when it is not nil. It returns the status and
// the complete body. A redirect, a cut body and an oversize body are errors, never an answer of
// the peer. For a 200 or a 422 it decodes the body into `out` when `out` is not nil.
func (c HTTPClients) do(ctx context.Context, kind peercred.Kind, method, url string, in, out any) (int, []byte, error) {
	peer := "inventory"
	if kind == peercred.Payments {
		peer = "payments"
	}
	req := exactcall.Request{Peer: peer, Method: method, URL: url, MaxBody: maxPeerAnswerBytes}
	if in != nil {
		body, err := json.Marshal(in)
		if err != nil {
			return 0, nil, err
		}
		req.JSONBody = body
	}
	if err := peercred.NewTokens(c.Token, c.PaymentsToken).Authorize(&req, kind); err != nil {
		return 0, nil, err
	}
	status, raw, err := exactcall.Send(ctx, c.Client, req)
	if err != nil {
		return status, nil, err
	}
	if out != nil && (status == http.StatusOK || status == http.StatusUnprocessableEntity) {
		// Unmarshal also refuses content after the first JSON value. The callers treat a decoded
		// 200 as proof enough to release seats and mark orders refunded, so
		// `{"status":"refunded"}garbage` must not decode (ai-review pass 2, F1).
		if err := json.Unmarshal(raw, out); err != nil {
			return status, nil, fmt.Errorf("decode response: %w", err)
		}
	}
	return status, raw, nil
}

// Sentinels for the PSP recovery surface (TKT-115). Each carries a distinct decision:
// ErrWrongCompensation re-derives, ErrProviderUnresolved retries later (the compensation
// stays bound in payments — never terminal), ErrReplayWindowExpired parks in ONE pass
// (retrying cannot help: the provider forgot the idempotency key, and a replay would
// mint a second PaymentIntent), ErrOperationNotFound parks as inconsistent durable
// state (an order in a PSP-recovery status must have a bound operation).
var (
	ErrWrongCompensation    = errors.New("compensation does not match the stored operation evidence")
	ErrProviderUnresolved   = errors.New("provider state unresolved; compensation stays bound")
	ErrProviderRefundFailed = errors.New("provider refund failed")
	ErrReplayWindowExpired  = errors.New("status replay window expired; manual reconciliation required")
	ErrOperationNotFound    = errors.New("payment operation not found")
)

// Ready asks Payments for its readiness, which includes its database. The route is public, so the
// request carries no credential.
func (c HTTPClients) Ready(ctx context.Context) error {
	status, _, err := exactcall.Send(ctx, c.Client, exactcall.Request{Peer: "payments", Method: http.MethodGet,
		URL: c.PaymentsURL + "/readyz", NoCredential: true, MaxBody: maxPeerAnswerBytes})
	if err != nil {
		return err
	}
	if status != http.StatusOK {
		return fmt.Errorf("payments readiness: HTTP %d", status)
	}
	return nil
}

// Status resolves an operation's provider state via payments' provider-neutral
// GET /internal/psp/status. Only a 200 that decodes exactly and states its three flags is
// evidence; every other answer maps to a sentinel naming the decision it forces.
func (c HTTPClients) Status(ctx context.Context, org uuid.UUID, key string) (PSPStatus, error) {
	u := fmt.Sprintf("%s/internal/psp/status?organizer_id=%s&idempotency_key=%s",
		c.PaymentsURL, org, url.QueryEscape(key))
	code, raw, err := c.do(ctx, peercred.Payments, http.MethodGet, u, nil, nil)
	if err != nil {
		return PSPStatus{}, err
	}
	switch code {
	case http.StatusOK:
		var answer statusAnswer
		if exactcall.Decode(raw, &answer) != nil {
			// The text is fixed: the decoder error can quote the answer into recovery_last_error.
			return PSPStatus{}, fmt.Errorf("psp status: the body is not one object of the declared shape: %w", ErrProviderUnresolved)
		}
		if flag := answer.unstatedFlag(); flag != "" {
			return PSPStatus{}, fmt.Errorf("psp status: %s is missing or null: %w", flag, ErrProviderUnresolved)
		}
		body := PSPStatus{Outcome: answer.Outcome, TerminalNoSideEffect: *answer.TerminalNoSideEffect,
			Captured: *answer.Captured, Authorized: *answer.Authorized,
			AuthorizedAmount: answer.AuthorizedAmount, CapturedAmount: answer.CapturedAmount, Currency: answer.Currency}
		// A 200 is proof only when the outcome and the money flags AGREE. actOnProviderStatus
		// dispatches on Outcome alone, so a contradictory body (version skew, an upstream bug)
		// such as outcome=declined with captured=true would reach recordAndRelease and free
		// the seats against live money — exactly what ADR-016 §D3 forbids. Fail closed as
		// unresolved: the compensation stays bound and the next pass re-derives from fresh
		// evidence, never a terminal decision on a body we do not trust (ai-review pass 2, F2).
		if !consistentStatus(body) {
			return PSPStatus{}, fmt.Errorf("psp status: outcome %q contradicts captured=%t authorized=%t terminal_no_side_effect=%t: %w",
				body.Outcome, body.Captured, body.Authorized, body.TerminalNoSideEffect, ErrProviderUnresolved)
		}
		return body, nil
	case http.StatusNotFound:
		return PSPStatus{}, ErrOperationNotFound
	case http.StatusConflict:
		return PSPStatus{}, ErrReplayWindowExpired
	case http.StatusBadGateway:
		return PSPStatus{}, ErrProviderUnresolved
	default:
		return PSPStatus{}, fmt.Errorf("psp status: unexpected status %d", code)
	}
}

// consistentStatus reports whether a status body's money flags agree with its outcome, as
// payments actually emits them (services/payments/internal/api/psp.go statusBody):
// captured carries the authorization it captured; a refund's money already came back, so
// `refunded` carries NO live money and is NOT terminal-no-side-effect (ADR-032 amendment).
// An unrecognized outcome needs no check — actOnProviderStatus already proves nothing from
// it and retries. This is a boundary check, not a trust decision: it constrains an honest
// payments that has skewed or regressed, never an adversary with journal access (ADR-021).
func consistentStatus(s PSPStatus) bool {
	switch s.Outcome {
	case "captured":
		return s.Captured && !s.TerminalNoSideEffect
	case "authorized":
		return s.Authorized && !s.Captured && !s.TerminalNoSideEffect
	case "declined", "timeout", "voided", "invalid_instrument":
		return s.TerminalNoSideEffect && !s.Captured && !s.Authorized
	case "refunded":
		return !s.TerminalNoSideEffect && !s.Captured && !s.Authorized
	}
	return true
}

// statusAnswer is the 200 body of GET /internal/psp/status. It declares every member that Payments
// can write (statusBody in services/payments/internal/api/psp.go), because exactcall.Decode refuses
// an unknown one. Payments always writes the three flags: nil means missing or null, never false.
type statusAnswer struct {
	Outcome              string `json:"outcome"`
	TerminalNoSideEffect *bool  `json:"terminal_no_side_effect"`
	Captured             *bool  `json:"captured"`
	Authorized           *bool  `json:"authorized"`
	AuthorizedAmount     int64  `json:"authorized_amount"`
	CapturedAmount       int64  `json:"captured_amount"`
	Currency             string `json:"currency"`
	// Optional. Recovery does not use them.
	ConfirmedCapturedAmount int64  `json:"confirmed_captured_amount"`
	ConfirmedRefundedAmount int64  `json:"confirmed_refunded_amount"`
	ConfirmedCurrency       string `json:"confirmed_currency"`
}

// unstatedFlag names the first flag that the answer does not state, or returns "".
func (a statusAnswer) unstatedFlag() string {
	switch {
	case a.TerminalNoSideEffect == nil:
		return "terminal_no_side_effect"
	case a.Captured == nil:
		return "captured"
	case a.Authorized == nil:
		return "authorized"
	}
	return ""
}

// Void cancels an authorized, uncaptured operation via POST /internal/psp/void.
func (c HTTPClients) Void(ctx context.Context, org uuid.UUID, key string) (CompensationResult, error) {
	return c.compensate(ctx, "void", org, key)
}

// Refund returns captured money via POST /internal/psp/refund. Amounts come from
// payments' stored evidence; the request carries only the operation identity.
func (c HTTPClients) Refund(ctx context.Context, org uuid.UUID, key string) (CompensationResult, error) {
	return c.compensate(ctx, "refund", org, key)
}

func (c HTTPClients) compensate(ctx context.Context, kind string, org uuid.UUID, key string) (CompensationResult, error) {
	var body CompensationResult
	code, _, err := c.do(ctx, peercred.Payments, http.MethodPost, c.PaymentsURL+"/internal/psp/"+kind,
		map[string]any{"organizer_id": org, "idempotency_key": key}, &body)
	if err != nil {
		if code == http.StatusUnprocessableEntity {
			return CompensationResult{}, ErrProviderUnresolved
		}
		return CompensationResult{}, err
	}
	switch code {
	case http.StatusOK:
		// A 200 is proof only when it SAYS the compensation completed. An empty or
		// unexpected body (version skew, a bug upstream) must read as unresolved — the
		// callers release seats and mark orders refunded on this answer, so it fails
		// closed like every other ambiguous provider signal (ai-review B1).
		// The text names only what was expected: the cause reaches recovery_last_error.
		if want := kind + "ed"; body.Status != want {
			return CompensationResult{}, fmt.Errorf("psp %s: 200 without status %q: %w",
				kind, want, ErrProviderUnresolved)
		}
		return body, nil
	case http.StatusNotFound:
		return CompensationResult{}, ErrOperationNotFound
	case http.StatusConflict:
		return CompensationResult{}, ErrWrongCompensation
	case http.StatusBadGateway:
		return CompensationResult{}, ErrProviderUnresolved
	case http.StatusUnprocessableEntity:
		if kind != "refund" || body.Code != "provider_refund_failed" || !usableRefundRef(body.ProviderRef) {
			return CompensationResult{}, ErrProviderUnresolved
		}
		return CompensationResult{}, &ProviderRefundFailedError{ProviderRef: body.ProviderRef}
	default:
		return CompensationResult{}, fmt.Errorf("psp %s: unexpected status %d", kind, code)
	}
}

type ProviderRefundFailedError struct {
	ProviderRef string
}

func (e *ProviderRefundFailedError) Error() string {
	return fmt.Sprintf("%s (%s); manual reconciliation required", ErrProviderRefundFailed, e.ProviderRef)
}

func (e *ProviderRefundFailedError) Unwrap() error { return ErrProviderRefundFailed }

func usableRefundRef(ref string) bool { return strings.HasPrefix(ref, "re_") && len(ref) > len("re_") }

// LookupOperation reads payments' recorded outcome for an order's idempotency key. Read-only:
// it never binds an operation, so a recovery pass cannot fabricate one for an order
// that never charged. An answer that is not evidence for this order is an error (peerevidence).
func (c HTTPClients) LookupOperation(ctx context.Context, org, order uuid.UUID, key string) (Operation, bool, error) {
	reader := peerevidence.Reader{Client: c.Client, PaymentsURL: c.PaymentsURL, Tokens: peercred.NewTokens(c.Token, c.PaymentsToken)}
	op, err := reader.Operation(ctx, org, order, key)
	if err != nil || op.Kind == peerevidence.Absent {
		return Operation{}, false, err
	}
	return Operation{Resolved: op.Kind == peerevidence.Resolved, Status: op.Status,
		OccurredAt: op.OccurredAt, StatusReplayDeadlineAt: op.StatusReplayDeadlineAt}, true, nil
}

// ErrClaimAbsenceUnproven reports a 404 that is not Inventory's own answer for a missing claim. A
// router, a proxy or a wrong base URL also answers 404. The runner has no branch for this error:
// it retries, and then parks the order through the attempt budget.
var ErrClaimAbsenceUnproven = errors.New("inventory did not prove that the claim is absent")

// provenAbsence returns nil only for the exact body that Inventory writes for a missing claim,
// {"error":"not found"}. raw and err are what `do` returned beside the 404. A missing or null
// member leaves the message empty, which is not that body.
func provenAbsence(raw []byte, err error) error {
	if err != nil {
		return fmt.Errorf("%w: %w", ErrClaimAbsenceUnproven, err)
	}
	var answer struct {
		Error string `json:"error"`
	}
	if exactcall.Decode(raw, &answer) != nil || answer.Error != "not found" {
		return ErrClaimAbsenceUnproven
	}
	return nil
}

func (c HTTPClients) Confirm(ctx context.Context, org, hold uuid.UUID) error {
	u := fmt.Sprintf("%s/internal/holds/%s/confirm?organizer_id=%s", c.InventoryURL, hold, org)
	code, raw, err := c.do(ctx, peercred.Internal, http.MethodPost, u, nil, nil)
	if code == http.StatusNotFound {
		if err := provenAbsence(raw, err); err != nil {
			return err
		}
		return ErrClaimGone
	}
	if err != nil {
		return err
	}
	switch code {
	case http.StatusOK:
		return nil
	case http.StatusConflict:
		// The claim is terminally unconfirmable — released, expired, or gone. Distinct
		// from a transport failure: this one never succeeds on retry, and the caller
		// must treat captured money against it as needing compensation, not another go.
		return ErrClaimGone
	default:
		return fmt.Errorf("confirm claim: status %d", code)
	}
}

// ErrClaimNotReleasable reports that a release was refused because the claim reached a
// terminal state that is not `released` — in practice `confirmed`. The seat is sold and
// the order must not be journalled as failed against it.
var ErrClaimNotReleasable = errors.New("inventory claim cannot be released")

func (c HTTPClients) Release(ctx context.Context, org, hold uuid.UUID) error {
	u := fmt.Sprintf("%s/internal/holds/%s/release?organizer_id=%s", c.InventoryURL, hold, org)
	code, raw, err := c.do(ctx, peercred.Internal, http.MethodPost, u, nil, nil)
	if code == http.StatusNotFound {
		// No such claim for this organizer. Nothing is holding the seat, so there is no
		// obligation left to discharge and the release is vacuously satisfied.
		return provenAbsence(raw, err)
	}
	if err != nil {
		return err
	}
	switch code {
	case http.StatusOK:
		// Inventory returns 200 when the claim is already `released` (status == target),
		// which is exactly the "committed but response lost" case that makes an ambiguous
		// release ambiguous. Genuinely idempotent for a repeated target.
		return nil
	case http.StatusConflict:
		// NOT "already gone". Inventory answers 200 for an already-released claim AND
		// for an expired one (expiry already freed the seats — TKT-115), so a 409 here
		// means a terminal state that is neither — `confirmed`, i.e. the seat is sold.
		// Treating it as success would journal order.failed for an order inventory
		// counts as confirmed, and permanently strand the seat as sold against a failed
		// order. Surface it: the runner parks it for a human.
		return ErrClaimNotReleasable
	default:
		return fmt.Errorf("release claim: status %d", code)
	}
}

// StoreCompleter completes an order through the same store transaction the checkout
// path uses. No HTTP: completion is commerce's own state.
type StoreCompleter struct {
	DB *sql.DB
}

// Complete finishes a stuck order whose claim is confirmed. The completion transaction
// owes the event via the outbox (ADR-016 §Decision 6), so the recovery runner does not
// publish anything itself — the drainer already mounted in this service picks the row
// up. That is why StuckOrder carries the projection: recovery reuses the checkout
// path's completion rather than a parallel one that could drift from it.
//
// The guest reference is a fresh candidate, not a stored value: CompleteOrder returns
// the persisted canonical ref and only commits a candidate for an order that had none.
// A re-drive of an already-completed order therefore short-circuits and keeps the
// reference the buyer was originally shown.
func (c StoreCompleter) Complete(ctx context.Context, s store.StuckOrder) error {
	_, err := store.CompleteOrder(ctx, c.DB, s.Completion(), uuid.New())
	return err
}

// JournalFact submits order facts (order.failed, and since TKT-285 order.created and
// order.completed) through payments, mirroring the checkout path's fact submission.
type JournalFact struct {
	Client      *http.Client
	PaymentsURL string
	// Token is the PAYMENTS credential (ai-review S8): this client posts to
	// payments' journal and nowhere else.
	Token string
	DB    FactDB
}

// FactDB is the commerce-side fact table write the journal submission is derived from.
type FactDB interface {
	RecordOrderFact(ctx context.Context, s store.StuckOrder, factType string) (uuid.UUID, time.Time, error)
}

// StoreFactDB binds FactDB to the commerce store.
type StoreFactDB struct {
	DB *sql.DB
}

func (f StoreFactDB) RecordOrderFact(ctx context.Context, s store.StuckOrder, factType string) (uuid.UUID, time.Time, error) {
	return store.RecordOrderFact(ctx, f.DB, s, factType)
}

// OrderFailed journals order.failed for an order recovery released or refunded.
func (j JournalFact) OrderFailed(ctx context.Context, s store.StuckOrder) error {
	return j.submit(ctx, s, "order.failed")
}

// OrderCreated re-submits the order.created fact. The checkout wrote it before it died; the
// derived id and the first stored timestamp make this a replay of the same fact, so it is
// safe to repeat and it cannot mint a second one (TKT-285, ADR-011).
func (j JournalFact) OrderCreated(ctx context.Context, s store.StuckOrder) error {
	return j.submit(ctx, s, "order.created")
}

// OrderCompleted submits the order.completed fact for an order recovery is completing.
func (j JournalFact) OrderCompleted(ctx context.Context, s store.StuckOrder) error {
	return j.submit(ctx, s, "order.completed")
}

func (j JournalFact) submit(ctx context.Context, s store.StuckOrder, factType string) error {
	factID, occurred, err := j.DB.RecordOrderFact(ctx, s, factType)
	if err != nil {
		return fmt.Errorf("record order fact: %w", err)
	}
	payload := map[string]any{
		"fact_id": factID, "organizer_id": s.OrganizerID, "fact_type": factType,
		"buyer_id": s.BuyerID, "amount": s.Amount, "currency": s.Currency,
		"occurred_at": occurred, "payload": map[string]string{"order_id": s.OrderID.String()},
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	status, _, err := exactcall.Send(ctx, j.Client, exactcall.Request{
		Peer: "payments", Method: http.MethodPost, URL: j.PaymentsURL + "/internal/facts",
		Credential: j.Token, JSONBody: body, MaxBody: maxPeerAnswerBytes,
	})
	if err != nil {
		return err
	}
	if status != http.StatusOK {
		return fmt.Errorf("journal %s: status %d", factType, status)
	}
	return nil
}
