//go:build smoke

package smoke_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

// The replacement order of an exchange cannot be exchanged or refunded again (TKT-734), with the real services. Before this
// rule, a second exchange took a claim and a charge and then stopped at Access, and a refund had no charge at Payments.

const replacementNotRefundable = "this order is the replacement of an earlier exchange; Commerce cannot refund it, follow the manual refund procedure"

// replace exchanges a paid order for the dearer ticket type and waits for the new ticket. It returns the replacement order.
func (h upgradeHall) replace(t *testing.T, name string) (source, replacement string) {
	t.Helper()
	source = h.buy(t, name)
	code, body := h.exchange(t, source, name+"-"+h.suffix, "fake-ok")
	var out struct {
		Replacement string `json:"replacement_order_id"`
	}
	if err := json.Unmarshal(body, &out); err != nil || code != http.StatusOK || out.Replacement == "" {
		t.Fatalf("the first exchange = %d %s, want 200 with a replacement", code, body)
	}
	waitForExchangeTickets(t, out.Replacement, 1)
	return source, out.Replacement
}

func (h upgradeHall) commerceRows(t *testing.T, ctx context.Context, query string, args ...any) (n int) {
	t.Helper()
	if err := h.commerce.QueryRow(ctx, query, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestASecondExchangeIsRefused(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	h := newUpgradeHall(t, ctx, "Second Exchange Hall")
	const thirdPrice = 4000
	third := fmt.Sprint(created(t, gatewayURL+"/api/catalog/ticket-types", map[string]any{
		"performance_id": h.slot, "name": map[string]string{"fr": "Platine", "en": "Platinum"},
		"price": map[string]any{"amount": thirdPrice, "currency": "EUR"},
	})["id"])
	_, replacement := h.replace(t, "second-exchange")

	key := "second-exchange-again-" + h.suffix
	id := upgradeExchangeID(key)
	code, body := h.exchangeTo(t, replacement, third, key, "fake-ok")
	const want = `{"error":"this order is the replacement of an earlier exchange; Commerce cannot exchange it"}`
	if got := strings.TrimSpace(string(body)); code != http.StatusConflict || got != want {
		t.Errorf("the second exchange = %d %s, want 409 %s", code, got, want)
	}
	if n := h.commerceRows(t, ctx, `SELECT count(*) FROM order_exchanges WHERE source_order_id=$1`, replacement); n != 0 {
		t.Errorf("%d exchange(s) of the replacement, want 0", n)
	}
	var claims int
	if err := h.inventory.QueryRow(ctx, `SELECT count(*) FROM claims WHERE organizer_id=$1 AND idempotency_key=$2`,
		organizerID, "exchange-target:"+id.String()).Scan(&claims); err != nil {
		t.Fatal(err)
	}
	if claims != 0 {
		t.Errorf("%d target claim(s) of the second exchange, want 0", claims)
	}
	code, body = internalJSON(t, http.MethodGet, fmt.Sprintf("%s/internal/operations?organizer_id=%s&idempotency_key=exchange-charge:%s",
		paymentsURL, organizerID, id), "", nil)
	if code != http.StatusNotFound {
		t.Errorf("the charge of the second exchange = %d %s, want 404: no charge", code, body)
	}
}

func TestStaffCannotRefundAnExchangedOrder(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	h := newUpgradeHall(t, ctx, "Refund Of A Replacement Hall")
	_, replacement := h.replace(t, "staff-refund")
	client := signInAs(t, "box_office")
	page := lookupOrder(t, client, replacement, "")
	page = readBody(t, submitRefund(t, client, replacement, refundFormKey(t, page), "1", "the buyer asked"))
	if !strings.Contains(page, replacementNotRefundable) {
		_, result, _ := strings.Cut(page, `class="refund-result"`)
		t.Errorf("the page does not show %q; result=%.600s", replacementNotRefundable, result)
	}
	if n := h.commerceRows(t, ctx, `SELECT count(*) FROM order_refunds WHERE order_id=$1`, replacement); n != 0 {
		t.Errorf("%d refund row(s) of the replacement, want 0", n)
	}
}

func TestACancellationReportsAnExchangedOrder(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Second)
	defer cancel()
	h := newUpgradeHall(t, ctx, "Cancelled Exchange Hall")
	ordinary := h.buy(t, "cancel-ordinary")
	source, replacement := h.replace(t, "cancel-exchanged")
	run := startRun(t, h.slot, "cancel-exchanged-"+h.suffix)

	// The verdict of the replacement comes from its first attempt. So this does not wait for a run that cannot end.
	runID := uuid.MustParse(run.RunID)
	retry(t, 60*time.Second, func() error {
		if n := h.commerceRows(t, ctx, `SELECT coalesce(max(attempts),0) FROM cancellation_refund_orders WHERE run_id=$1 AND order_id=$2`, runID, replacement); n == 0 {
			return fmt.Errorf("the run has not tried the replacement")
		}
		return nil
	})
	if n := h.commerceRows(t, ctx, `SELECT count(*) FROM cancellation_refund_orders WHERE run_id=$1 AND order_id=$2 AND attempts=1 AND outcome='failed'`, runID, replacement); n != 1 {
		t.Fatalf("the replacement has no verdict after its first attempt, and %d refund row(s)",
			h.commerceRows(t, ctx, `SELECT count(*) FROM order_refunds WHERE order_id=$1`, replacement))
	}

	report := awaitReport(t, run.RunID)
	if report.Run.Status != "completed" || report.Counts.Total != 3 {
		t.Errorf("run %q with %d order(s), want completed with 3", report.Run.Status, report.Counts.Total)
	}
	got := map[string]string{}
	for _, o := range report.Orders {
		got[o.OrderID] = strings.Trim(o.Outcome+" "+o.Failure.Code+" "+o.Failure.Reason, " ")
	}
	for order, want := range map[string]string{
		ordinary:    "refunded",
		source:      "failed not_refundable only a completed order can be refunded",
		replacement: "failed not_refundable " + replacementNotRefundable,
	} {
		if got[order] != want {
			t.Errorf("order %s = %q, want %q", order, got[order], want)
		}
	}
}
