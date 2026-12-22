// Package peerevidence reads what Payments recorded about one charge or one refund leg (ADR-090).
//
// It is the only Commerce reader of the two evidence endpoints. A caller releases seats, deletes a
// binding or refuses an operator on the result, so an answer is evidence only when Payments can
// have written it. Every other answer is Inconclusive and comes with an error.
//
// The producer is services/payments/internal/api: operation in server.go and refundLeg in
// refund_leg.go.
package peerevidence

import (
	"context"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"time"

	"github.com/google/uuid"

	"ticketing/services/commerce/internal/exactcall"
	"ticketing/services/commerce/internal/peercred"
	"ticketing/shared/httpx"
)

// Kind is what one answer proves.
type Kind uint8

const (
	Inconclusive Kind = iota // zero value: no conclusion
	Absent                   // the endpoint's own 404
	Unresolved               // recorded, no final result (a bound leg)
	Resolved                 // recorded with a final result (a completed leg)
)

// Money is an amount in minor units with its ISO currency code.
type Money struct {
	Amount   int64
	Currency string
}

// Operation is the evidence about one charge.
type Operation struct {
	Kind       Kind
	Status     string // "" unless Resolved; then captured, declined, timeout or invalid_instrument
	OccurredAt time.Time
	// StatusReplayDeadlineAt is only on an Unresolved operation, and only when the provider
	// bounds the replay of the request.
	StatusReplayDeadlineAt *time.Time
	// Captured can be set on an Unresolved operation: a status read can record the capture before
	// the operation has its final result. It is nil on a capture from before Payments stored the
	// amount. Confirmed is nil on a capture from before Payments stored confirmations.
	Captured, Confirmed *Money
}

// RefundLeg is the evidence about one refund leg. Confirmed is nil on a bound leg, and on a leg
// completed before Payments stored confirmations.
type RefundLeg struct {
	Kind      Kind
	Amount    Money
	Confirmed *Money
}

// Reader reads the evidence with the caller's client, so its timeout and transport apply.
type Reader struct {
	Client      *http.Client
	PaymentsURL string
	Tokens      peercred.Tokens
}

// maxBody bounds one answer. Both answers are small objects of fixed fields.
const maxBody = 64 << 10

// readError has a fixed text. Its cause is a value that this package makes, or nil. The errors of
// net/http and of the decoder can quote the URL, the key, a Location or a member name, and a
// caller can store the text or walk the chain.
type readError struct {
	text  string
	cause error
}

func (e *readError) Error() string { return e.text }
func (e *readError) Unwrap() error { return e.cause }

// sendError replaces an error of exactcall.Send.
func sendError(what string, err error) error {
	var redirect *exactcall.RedirectError
	switch {
	case errors.As(err, &redirect):
		safe := &exactcall.RedirectError{Peer: "payments", Status: redirect.Status}
		return &readError{what + ": " + safe.Error(), safe}
	case errors.Is(err, httpx.ErrResponseTooLarge):
		return &readError{what + ": " + httpx.ErrResponseTooLarge.Error(), httpx.ErrResponseTooLarge}
	case errors.Is(err, io.ErrUnexpectedEOF):
		return &readError{what + ": the answer is cut", io.ErrUnexpectedEOF}
	default:
		return &readError{text: what + ": no complete answer"}
	}
}

// member is one member of an answer. Set reports that the answer carries it. Payments omits a
// member that has no value and never writes null, so a null is refused: it must not read as an
// omission.
type member[T comparable] struct {
	Set   bool
	Value T
}

func (m *member[T]) UnmarshalJSONFrom(dec *jsontext.Decoder) error {
	if dec.PeekKind() == 'n' {
		return errors.New("a member is null")
	}
	m.Set = true
	return jsonv2.UnmarshalDecode(dec, &m.Value)
}

// read sends one evidence request and decodes a 200 into out. found is false only for the
// endpoint's own absence answer, a 404 with exactly {"error": notFound}. A router, a proxy or a
// wrong base URL also answers 404, and that says nothing about the record.
func (r Reader) read(ctx context.Context, what, path string, q url.Values, notFound string, out any) (found bool, err error) {
	req := exactcall.Request{Peer: "payments", Method: http.MethodGet, URL: r.PaymentsURL + path + "?" + q.Encode(), MaxBody: maxBody}
	if err := r.Tokens.Authorize(&req, peercred.Payments); err != nil {
		return false, err
	}
	status, raw, err := exactcall.Send(ctx, r.Client, req)
	if err != nil {
		return false, sendError(what, err)
	}
	switch status {
	case http.StatusOK:
		if exactcall.Decode(raw, out) != nil {
			return false, &readError{text: what + ": the body is not one object of the declared shape"}
		}
		return true, nil
	case http.StatusNotFound:
		var absence struct {
			Error member[string] `json:"error"`
		}
		if exactcall.Decode(raw, &absence) != nil || absence.Error.Value != notFound {
			return false, &readError{text: what + ": HTTP 404 is not the endpoint's own absence answer"}
		}
		return false, nil
	default:
		return false, &readError{text: fmt.Sprintf("%s: unexpected HTTP status %d", what, status)}
	}
}

var currencyCode = regexp.MustCompile(`^[A-Z]{3}$`)

// money returns the pair, or nil when the answer does not carry it.
func money(amount member[int64], currency member[string]) *Money {
	if !amount.Set {
		return nil
	}
	return &Money{Amount: amount.Value, Currency: currency.Value}
}

// wireUUID reports that s is a UUID as Payments writes one: 36 lowercase characters, and not nil.
// Decoding into a uuid.UUID is not that check. It accepts other forms, and it ignores the first and
// the last character of any 38.
func wireUUID(s string) bool {
	id, _ := uuid.Parse(s)
	return id != uuid.Nil && id.String() == s
}

type operationBody struct {
	OrderID                member[string]    `json:"order_id"`
	Resolved               member[bool]      `json:"resolved"`
	OccurredAt             member[time.Time] `json:"occurred_at"`
	Status                 member[string]    `json:"status"`
	FactID                 member[string]    `json:"fact_id"`
	CapturedAmount         member[int64]     `json:"captured_amount"`
	Currency               member[string]    `json:"currency"`
	ConfirmedAmount        member[int64]     `json:"confirmed_captured_amount"`
	ConfirmedCurrency      member[string]    `json:"confirmed_currency"`
	StatusReplayDeadlineAt member[time.Time] `json:"status_replay_deadline_at"`
}

// refusal names the first rule that b breaks, or returns "".
func (b operationBody) refusal() string {
	resolved := b.Resolved.Value
	switch {
	case !b.Resolved.Set:
		return "no resolved member"
	case b.OccurredAt.Value.IsZero():
		return "no bind time"
	case resolved && !wireUUID(b.FactID.Value):
		return "a resolved operation has no valid fact id"
	case resolved && b.Status.Value != "captured" && b.Status.Value != "declined" && b.Status.Value != "timeout" && b.Status.Value != "invalid_instrument":
		return "a resolved operation has no known status"
	case !resolved && (b.Status.Set || b.FactID.Set):
		return "an unresolved operation has a status or a fact id"
	case resolved && b.StatusReplayDeadlineAt.Set:
		return "a resolved operation has a status-replay deadline"
	case b.StatusReplayDeadlineAt.Set && !b.StatusReplayDeadlineAt.Value.After(b.OccurredAt.Value):
		return "the status-replay deadline is not after the bind time"
	case (b.CapturedAmount.Set || b.Currency.Set) &&
		(!b.CapturedAmount.Set || b.CapturedAmount.Value < 0 || !currencyCode.MatchString(b.Currency.Value)):
		return "the capture evidence is not a valid money pair"
	case resolved && b.CapturedAmount.Set && b.Status.Value != "captured":
		return "an operation that did not capture has capture evidence"
	case (b.ConfirmedAmount.Set || b.ConfirmedCurrency.Set) &&
		(b.ConfirmedAmount != b.CapturedAmount || b.ConfirmedCurrency != b.Currency):
		return "the confirmation differs from the capture"
	case !wireUUID(b.OrderID.Value):
		return "the operation has no valid order id"
	}
	return ""
}

// ErrOtherOrder reports a valid operation that another order owns. It is not evidence for the caller.
var ErrOtherOrder = errors.New("the operation belongs to another order")

// Operation reads the charge that org recorded under key for order. A nil error means that the
// kind is not Inconclusive. An error comes with the zero Operation. Two orders can have one key, so
// the operation is evidence only when Payments names order as its owner. A missing owner is a
// different error from ErrOtherOrder: a row from before Payments stored the owner has none, and an
// older Payments does not answer it, so nothing is known about the order.
func (r Reader) Operation(ctx context.Context, org, order uuid.UUID, key string) (Operation, error) {
	const what = "payments operation read"
	var b operationBody
	found, err := r.read(ctx, what, "/internal/operations",
		url.Values{"organizer_id": {org.String()}, "idempotency_key": {key}, "include_order_id": {"true"}}, "operation not found", &b)
	if err != nil {
		return Operation{}, err
	}
	if !found {
		return Operation{Kind: Absent}, nil
	}
	if rule := b.refusal(); rule != "" {
		return Operation{}, &readError{text: what + ": " + rule}
	}
	if b.OrderID.Value != order.String() {
		return Operation{}, &readError{text: what + ": " + ErrOtherOrder.Error(), cause: ErrOtherOrder}
	}
	op := Operation{
		Kind: Unresolved, Status: b.Status.Value, OccurredAt: b.OccurredAt.Value,
		Captured:  money(b.CapturedAmount, b.Currency),
		Confirmed: money(b.ConfirmedAmount, b.ConfirmedCurrency),
	}
	if b.Resolved.Value {
		op.Kind = Resolved
	}
	if b.StatusReplayDeadlineAt.Set {
		op.StatusReplayDeadlineAt = &b.StatusReplayDeadlineAt.Value
	}
	return op, nil
}

type refundLegBody struct {
	Completed         member[bool]   `json:"completed"`
	Amount            member[int64]  `json:"amount"`
	Currency          member[string] `json:"currency"`
	ConfirmedAmount   member[int64]  `json:"confirmed_amount"`
	ConfirmedCurrency member[string] `json:"confirmed_currency"`
}

// refusal names the first rule that b breaks, or returns "".
func (b refundLegBody) refusal() string {
	confirmed := b.ConfirmedAmount.Set || b.ConfirmedCurrency.Set
	switch {
	case !b.Completed.Set:
		return "no completed member"
	case b.Amount.Value <= 0:
		return "the amount is not positive"
	case !currencyCode.MatchString(b.Currency.Value):
		return "the currency is not three uppercase letters"
	case !b.Completed.Value && confirmed:
		return "a bound leg has a confirmation"
	case confirmed && (b.ConfirmedAmount != b.Amount || b.ConfirmedCurrency != b.Currency):
		return "the confirmation differs from the leg"
	}
	return ""
}

// RefundLeg reads the leg that org recorded under sourceKey and refundKey. A nil error means that
// the kind is not Inconclusive. An error comes with the zero RefundLeg.
func (r Reader) RefundLeg(ctx context.Context, org uuid.UUID, sourceKey, refundKey string) (RefundLeg, error) {
	const what = "payments refund-leg read"
	var b refundLegBody
	found, err := r.read(ctx, what, "/internal/refund-legs", url.Values{"organizer_id": {org.String()},
		"source_idempotency_key": {sourceKey}, "refund_idempotency_key": {refundKey}}, "refund leg not found", &b)
	if err != nil {
		return RefundLeg{}, err
	}
	if !found {
		return RefundLeg{Kind: Absent}, nil
	}
	if rule := b.refusal(); rule != "" {
		return RefundLeg{}, &readError{text: what + ": " + rule}
	}
	leg := RefundLeg{
		Kind: Unresolved, Amount: Money{Amount: b.Amount.Value, Currency: b.Currency.Value},
		Confirmed: money(b.ConfirmedAmount, b.ConfirmedCurrency),
	}
	if b.Completed.Value {
		leg.Kind = Resolved
	}
	return leg, nil
}
