package exchangeunwind

// The read-only payments evidence client, and the inventory client that releases a hold.
//
// Deliberately its own type rather than a method set bolted onto `recovery.HTTPClients`:
// that type carries Void, Refund and the inventory surface, and the whole point of this
// package's port is that the unwind holds nothing capable of moving money. The reads and the
// rules for a valid answer are peerevidence's; this client decides what the evidence means for
// an unwind.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/google/uuid"

	"ticketing/services/commerce/internal/exactcall"
	"ticketing/services/commerce/internal/peercred"
	"ticketing/services/commerce/internal/peerevidence"
)

// ErrIncompleteEvidence reports that payments has a valid record of this exchange under the requested key, and that the
// record does not say if money moved: an operation without a result, a capture from before payments stored the amount, or
// a refund leg that is not complete. It permits only a repeat under the same key (TKT-734). It does not prove that no money
// moved, so the value is Indeterminate and an unwind refuses. A failed read and the record of another owner do not have it.
var ErrIncompleteEvidence = errors.New("payments has the record, but its evidence is incomplete")

// HTTPPayments reads payments' two evidence endpoints.
type HTTPPayments struct {
	Client      *http.Client
	PaymentsURL string
	Token       string
}

func NewHTTPPayments(paymentsURL, token string, timeout time.Duration) HTTPPayments {
	return HTTPPayments{
		Client:      &http.Client{Timeout: timeout},
		PaymentsURL: paymentsURL,
		Token:       token,
	}
}

// reader never falls back to the shared credential: payments refuses it.
func (p HTTPPayments) reader() peerevidence.Reader {
	return peerevidence.Reader{Client: p.Client, PaymentsURL: p.PaymentsURL, Tokens: peercred.NewTokens("", p.Token)}
}

// LookupChargeOperation reads the operation of an upgrade's charge key.
//
// Only the endpoint's exact 404 is absence. A recorded operation is NOT automatically presence,
// and the difference decides whether an operator is told they have a charged buyer or an
// unanswerable question:
//
//   - with capture evidence → money moved. Present, also when the operation is unresolved.
//   - resolved as declined, timeout or invalid_instrument → Refused. It is a final result that
//     Payments recorded: checkout releases the buyer's seats on it, and a capture never
//     replaces it (ADR-048 §3f). Each other status has no such rule and stays Indeterminate.
//   - captured before payments stored the amount → Indeterminate, for the same reason: the
//     status alone is not capture evidence.
//   - bound but UNRESOLVED, without capture evidence → payments does not know either.
//     Indeterminate.
//   - owned by an order that is not the source order → no evidence about this exchange.
//     Indeterminate.
func (p HTTPPayments) LookupChargeOperation(ctx context.Context, org, sourceOrder uuid.UUID, key string) (MoneyEvidence, error) {
	op, err := p.reader().Operation(ctx, org, sourceOrder, key)
	switch {
	case err != nil:
		return Indeterminate, err
	case op.Kind == peerevidence.Absent:
		return Absent, nil
	case op.Captured != nil:
		return Present, nil
	case op.Kind == peerevidence.Resolved && (op.Status == "declined" || op.Status == "timeout" || op.Status == "invalid_instrument"):
		return Refused, nil
	default:
		return Indeterminate, fmt.Errorf(
			"%w: payments answered 200 for %s without capture evidence (resolved=%t status=%q): "+
				"this is not proof the charge is absent", ErrIncompleteEvidence, key, op.Kind == peerevidence.Resolved, op.Status)
	}
}

// LookupRefundLeg reads the refund leg of a downgrade's refund key.
//
// THE ENDPOINT AND THE KEYS ARE BOTH DIFFERENT from the upgrade path, which is the entire
// reason this method exists separately. A downgrade's money lives in payments' refund-leg
// table, not in `payment_operations`, and asking the operations endpoint about a refund key
// returns 404 — an answer that looks exactly like proof of safety and is not.
//
// A completed leg settled; payments' own comment on the other kind is that "a bound leg is money
// the buyer has not received back". Either way money is in flight against this exchange, so both
// refuse — a bound-but-uncompleted leg is Indeterminate rather than Absent.
func (p HTTPPayments) LookupRefundLeg(ctx context.Context, org uuid.UUID, sourceKey, refundKey string) (MoneyEvidence, error) {
	leg, err := p.reader().RefundLeg(ctx, org, sourceKey, refundKey)
	switch {
	case err != nil:
		return Indeterminate, err
	case leg.Kind == peerevidence.Absent:
		return Absent, nil
	case leg.Kind == peerevidence.Resolved:
		return Present, nil
	default:
		return Indeterminate, fmt.Errorf(
			"%w: payments holds an uncompleted refund leg for %s (amount=%d): money is bound "+
				"against this exchange and has not settled", ErrIncompleteEvidence, refundKey, leg.Amount.Amount)
	}
}

// HTTPInventory releases the target hold of an unwound exchange.
type HTTPInventory struct {
	Client       *http.Client
	InventoryURL string
	Token        string
}

func NewHTTPInventory(inventoryURL, token string, timeout time.Duration) HTTPInventory {
	return HTTPInventory{Client: &http.Client{Timeout: timeout}, InventoryURL: inventoryURL, Token: token}
}

// ReleaseHold returns the capacity of a hold. Inventory answers 200 for a hold that is already released or expired, so a
// repeat is harmless. It refuses a confirmed hold with 409, and only that answer is ErrReleaseRefused: each other error
// says nothing about the hold.
func (i HTTPInventory) ReleaseHold(ctx context.Context, org, hold uuid.UUID) error {
	req := exactcall.Request{Peer: "inventory", Method: http.MethodPost, MaxBody: 64 << 10,
		URL: fmt.Sprintf("%s/internal/holds/%s/release?organizer_id=%s", i.InventoryURL, hold, org)}
	if err := peercred.NewTokens(i.Token, "").Authorize(&req, peercred.Internal); err != nil {
		return err
	}
	status, _, err := exactcall.Send(ctx, i.Client, req)
	if err != nil {
		return err
	}
	if status == http.StatusConflict {
		return fmt.Errorf("%w of hold %s", ErrReleaseRefused, hold)
	}
	if status != http.StatusOK {
		return fmt.Errorf("inventory answered %d to the release of hold %s", status, hold)
	}
	return nil
}
