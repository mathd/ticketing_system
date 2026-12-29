package api

import (
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"

	"ticketing/services/commerce/internal/checkout"
)

// The storefront and the partners read these codes and bodies. Each outcome has one answer.
func TestEachCheckoutOutcomeHasItsAnswer(t *testing.T) {
	order, reference := uuid.New(), uuid.New()
	id := `"order_id":"` + order.String() + `"`
	yes, no := true, false
	for _, tc := range []struct {
		out  checkout.Outcome
		code int
		body string
	}{
		{checkout.Outcome{Answer: checkout.Completed, OrderID: order, GuestReference: reference, Status: "completed"}, 200, `{"guest_order_ref":"` + reference.String() + `",` + id + `,"status":"completed"}`},
		{checkout.Outcome{Answer: checkout.Pending, OrderID: order, Status: "payment_unknown"}, 202, `{` + id + `,"status":"payment_unknown"}`},
		{checkout.Outcome{Answer: checkout.Declined, OrderID: order, Status: "refunded", Replay: &yes}, 402, `{` + id + `,"replay":true,"status":"refunded"}`},
		{checkout.Outcome{Answer: checkout.Declined, OrderID: order, Status: "declined"}, 402, `{` + id + `,"status":"declined"}`},
		{checkout.Outcome{Answer: checkout.TimedOut, OrderID: order, Status: "timeout", Replay: &no}, 408, `{` + id + `,"replay":false,"status":"timeout"}`},
		{checkout.Outcome{Answer: checkout.AwaitingReconciliation, OrderID: order, Status: "created"}, 409, `{"error":"order awaiting payment reconciliation",` + id + `,"status":"created"}`},
		{checkout.Outcome{Answer: checkout.PaymentInProgress, OrderID: order}, 409, `{"error":"payment operation in progress; retry with the same idempotency key",` + id + `,"status":"payment_in_progress"}`},
		{checkout.Outcome{Answer: checkout.HoldExpired}, 409, `{"error":"hold expired"}`},
		{checkout.Outcome{Answer: checkout.Conflict}, 409, `{"error":"checkout conflicts with an existing request"}`},
		{checkout.Outcome{Answer: checkout.Recovering}, 409, `{"error":"this order is being recovered; retry shortly"}`},
		{checkout.Outcome{Answer: checkout.InvalidPaymentToken}, 400, `{"code":"invalid_payment_token","error":"invalid payment token"}`},
		{checkout.Outcome{Answer: checkout.JournalUnavailable}, 503, `{"error":"journal unavailable"}`},
		{checkout.Outcome{Answer: checkout.IssuancePending}, 503, `{"error":"ticket issuance pending; retry checkout"}`},
		{checkout.Outcome{Step: "persist buyer"}, 500, `{"error":"persist buyer"}`},
	} {
		w := httptest.NewRecorder()
		writeCheckout(w, tc.out)
		if got := strings.TrimSpace(w.Body.String()); w.Code != tc.code || got != tc.body {
			t.Errorf("answer %d = %d %s\nwant %d %s", tc.out.Answer, w.Code, got, tc.code, tc.body)
		}
	}
}
