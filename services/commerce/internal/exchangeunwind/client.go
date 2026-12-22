package exchangeunwind

// The read-only payments evidence client.
//
// Deliberately its own type rather than a method set bolted onto `recovery.HTTPClients`:
// that type carries Void, Refund and the inventory surface, and the whole point of this
// package's port is that the unwind holds nothing capable of moving money. The reads and the
// rules for a valid answer are peerevidence's; this client decides what the evidence means for
// an unwind.

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/google/uuid"

	"ticketing/services/commerce/internal/peercred"
	"ticketing/services/commerce/internal/peerevidence"
)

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
//   - resolved but DECLINED → no money moved, but this unit refuses to call that Absent.
//     Deciding that a declined operation is safe to unwind means reasoning about provider
//     semantics from a status string, and the cost of being wrong is a charged buyer's
//     binding deleted. It answers Indeterminate, and the operator sees why.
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
	default:
		return Indeterminate, fmt.Errorf(
			"payments answered 200 for %s without capture evidence (resolved=%t status=%q): "+
				"this is not proof the charge is absent", key, op.Kind == peerevidence.Resolved, op.Status)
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
			"payments holds an uncompleted refund leg for %s (amount=%d): money is bound "+
				"against this exchange and has not settled", refundKey, leg.Amount.Amount)
	}
}
