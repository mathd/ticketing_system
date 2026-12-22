// Package accessadmission reads Access's admission summary of one order:
// `GET /internal/orders/{id}/admission?organizer_id=…`.
//
// It is the one strict reader of that answer. Three callers share it and keep their own rule:
//
//   - the exchange's pre-money check refuses an admitted or incompletely issued source;
//   - the settled-exchange abandonment (TKT-498) requires an admitted, fully issued source and
//     then a replacement with no issued ticket;
//   - the replacement refund dispatch guard requires issued replacement tickets before money.
//
// The reader decides only whether Access gave a well-formed answer. It never turns a failure
// to ask into a verdict: every answer that is not a well-formed 200 is ErrUnavailable.
//
// Every caller reads through NewCaller (R2-2, RA2-1): it sends the shared internal token that
// its constructor names and never follows a redirect. A transport that picks the credential
// from the URL, or follows a 3xx, can send the internal credential to the redirect target and
// take that target's answer as evidence. NewCaller sends through exactcall.Send (TKT-600),
// which refuses a 3xx before it reads the body.
package accessadmission

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/google/uuid"

	"ticketing/services/commerce/internal/exactcall"
)

// Caller performs one service-to-service HTTP call with the internal token. NewCaller builds the
// production one. It is not refunds.Caller, whose last parameter names a credential kind.
type Caller func(ctx context.Context, method, url, key string, in any, internal bool) (int, []byte, error)

// maxAnswerBytes bounds one admission answer, which is two short fields.
const maxAnswerBytes = 64 << 10

// NewCaller returns the Access caller for admission reads. It always sends internalToken as
// X-Internal-Token, whatever the URL. A 3xx answer is an *exactcall.RedirectError whose body is
// not read; a 3xx whose Location cannot be parsed is a transport error from Client.Do instead.
// Read reports both as ErrUnavailable, and the redirect target receives no request.
// exactcall applies the rule to a copy of client on each call, so the client's other users keep
// their own redirect policy. A nil client makes every read unavailable, and a request body is
// refused.
func NewCaller(client *http.Client, internalToken string) Caller {
	return func(ctx context.Context, method, url, _ string, in any, _ bool) (int, []byte, error) {
		if client == nil {
			return 0, nil, errors.New("no HTTP client is configured")
		}
		if in != nil {
			return 0, nil, errors.New("an admission read sends no body")
		}
		return exactcall.Send(ctx, client, exactcall.Request{
			Peer: "access", Method: method, URL: url,
			Credential: internalToken, MaxBody: maxAnswerBytes,
		})
	}
}

// Admission is Access's summary: whether any of the order's tickets was admitted, and how many
// tickets Access issued for the order in the organizer.
type Admission struct {
	Admitted    bool
	IssuedCount int32
}

// ErrUnavailable reports that Access could not be asked or did not answer with a well-formed
// summary. It is not evidence about the order.
var ErrUnavailable = errors.New("access admission unavailable")

// maxIssuedCount is the order quantity bound. A larger count is not an answer about one order.
const maxIssuedCount = 50

// Read asks Access for one order's admission summary, scoped by the organizer.
func Read(ctx context.Context, call Caller, accessURL string, order, organizer uuid.UUID) (Admission, error) {
	if accessURL == "" {
		return Admission{}, fmt.Errorf("%w: Access is not configured", ErrUnavailable)
	}
	url := fmt.Sprintf("%s/internal/orders/%s/admission?organizer_id=%s", accessURL, order, organizer)
	status, body, err := call(ctx, http.MethodGet, url, "", nil, true)
	if err != nil {
		return Admission{}, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	if status != http.StatusOK {
		return Admission{}, fmt.Errorf("%w: access answered %d", ErrUnavailable, status)
	}
	return decode(body)
}

// decode accepts exactly one object with both declared fields, each of its declared type, no
// unknown field, no duplicate member name, no trailing content, an issued count in 0-50, and no
// admission without an issued ticket.
//
// It decodes through exactcall.Decode (encoding/json/v2), which matches member names exactly and
// refuses a duplicate name, escaped spellings included. The v1 decoder matches names without
// regard to case, so `issued_count` and `Issued_Count` were two values for one field and the last
// one won (R2-3, R3-1).
func decode(body []byte) (Admission, error) {
	var answer struct {
		Admitted    *bool  `json:"admitted"`
		IssuedCount *int32 `json:"issued_count"`
	}
	if err := exactcall.Decode(body, &answer); err != nil {
		return Admission{}, fmt.Errorf("%w: decode: %v", ErrUnavailable, err)
	}
	if answer.Admitted == nil || answer.IssuedCount == nil {
		return Admission{}, fmt.Errorf("%w: a declared field is missing or null", ErrUnavailable)
	}
	if *answer.IssuedCount < 0 || *answer.IssuedCount > maxIssuedCount {
		return Admission{}, fmt.Errorf("%w: issued_count %d is out of range", ErrUnavailable, *answer.IssuedCount)
	}
	// Access reports an admission only for one of the order's issued tickets
	// (services/access/internal/store/admission.go). An admission with no issued ticket
	// contradicts itself, and must not read as "zero tickets" (R2-3).
	if *answer.Admitted && *answer.IssuedCount == 0 {
		return Admission{}, fmt.Errorf("%w: admitted with no issued ticket", ErrUnavailable)
	}
	return Admission{Admitted: *answer.Admitted, IssuedCount: *answer.IssuedCount}, nil
}
