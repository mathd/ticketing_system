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
	"github.com/jackc/pgx/v5"
)

// An exchange upgrade whose card is refused, with the real Payments, Inventory and operator command (ADR-039 §3d, ADR-067
// §7). The Commerce suite uses a payments stub and an inventory stub, so only this test proves that the services agree on
// the key of an attempt, on the evidence of a refusal and on the hold.
func TestARefusedExchangeUpgradeIsPaidWithAnotherCardOrClosed(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()
	const sourcePrice, targetPrice = 2500, 3500
	suffix := admissionSuffix()
	slot, sourceType := publishedSlotAt(t, "Refused Upgrade Hall "+suffix, 10, sourcePrice)
	target := created(t, gatewayURL+"/api/catalog/ticket-types", map[string]any{
		"performance_id": slot, "name": map[string]string{"fr": "Or", "en": "Gold"},
		"price": map[string]any{"amount": targetPrice, "currency": "EUR"},
	})
	commerce, err := pgx.Connect(ctx, dsn("postgres", "commerce"))
	if err != nil {
		t.Fatalf("connect commerce db: %v", err)
	}
	t.Cleanup(func() { _ = commerce.Close(context.Background()) })
	inventory := inventoryAdminConn(t)

	buy := func(name string) string {
		t.Helper()
		code, body := postWithKey(t, gatewayURL+"/api/commerce/reservations", name+"-reserve-"+suffix, map[string]any{
			"organizer_id": organizerID, "ticket_type_id": sourceType, "quantity": 1,
		})
		if code != http.StatusCreated {
			t.Fatalf("%s reservation %d %s", name, code, body)
		}
		var reservation struct {
			ID string `json:"reservation_id"`
		}
		if err := json.Unmarshal(body, &reservation); err != nil {
			t.Fatal(err)
		}
		code, body = postWithKey(t, gatewayURL+"/api/commerce/orders", name+"-order-"+suffix, map[string]any{
			"reservation_id": reservation.ID, "name": "Refused Upgrade Buyer",
			"email": name + "-" + suffix + "@example.test", "payment_token": "fake-ok",
		})
		if code != http.StatusOK {
			t.Fatalf("%s checkout %d %s", name, code, body)
		}
		var order struct {
			ID string `json:"order_id"`
		}
		if err := json.Unmarshal(body, &order); err != nil {
			t.Fatal(err)
		}
		waitForExchangeTickets(t, order.ID, 1)
		return order.ID
	}
	exchange := func(order, key, token string) (int, []byte) {
		t.Helper()
		return internalJSON(t, http.MethodPost, fmt.Sprintf("%s/internal/orders/%s/exchanges", commerceURL, order), key, map[string]any{
			"organizer_id": organizerID, "target_ticket_type_id": target["id"],
			"actor": "coverage@example.test", "reason": "wants a better seat", "payment_token": token,
		})
	}
	refuse := func(order, key string) uuid.UUID {
		t.Helper()
		code, body := exchange(order, key, "fake-decline")
		if code != http.StatusPaymentRequired || !strings.Contains(string(body), `"payment_declined"`) {
			t.Fatalf("declined upgrade = %d %s, want 402 payment_declined", code, body)
		}
		return uuid.NewSHA1(uuid.NameSpaceOID, []byte("exchange:"+organizerID+":"+key))
	}
	holdStatus := func(id uuid.UUID) string {
		t.Helper()
		var status string
		if err := inventory.QueryRow(ctx, `SELECT status FROM claims WHERE organizer_id=$1 AND idempotency_key=$2`,
			organizerID, "exchange-target:"+id.String()).Scan(&status); err != nil {
			t.Fatalf("read the target hold of %s: %v", id, err)
		}
		return status
	}

	t.Run("another card", func(t *testing.T) {
		order, key := buy("refused-paid"), "refused-paid-"+suffix
		id := refuse(order, key)
		code, body := exchange(order, key, "fake-ok")
		if code != http.StatusOK {
			t.Fatalf("another card = %d %s, want 200", code, body)
		}
		// The first key keeps its refusal, and the money is under the second one, for the difference only.
		code, body = internalJSON(t, http.MethodGet, fmt.Sprintf("%s/internal/operations?organizer_id=%s&idempotency_key=exchange-charge:%s",
			paymentsURL, organizerID, id), "", nil)
		if code != http.StatusOK || !strings.Contains(string(body), `"declined"`) {
			t.Errorf("first attempt = %d %s, want a recorded decline", code, body)
		}
		assertExchangeCharge(t, organizerID, id.String()+":1", targetPrice-sourcePrice)
		if got := holdStatus(id); got != "confirmed" {
			t.Errorf("target hold = %s, want confirmed", got)
		}
	})

	t.Run("closed by an operator", func(t *testing.T) {
		order, key := buy("refused-closed"), "refused-closed-"+suffix
		id := refuse(order, key)
		if got := holdStatus(id); got != "finalizing" {
			t.Fatalf("target hold after the refusal = %s, want finalizing", got)
		}
		// The unwind waits five minutes after the last attempt.
		if _, err := commerce.Exec(ctx, `UPDATE order_exchanges SET settling_at=now()-interval '1 hour',
			settling_attempted_at=now()-interval '1 hour' WHERE id=$1`, id); err != nil {
			t.Fatal(err)
		}
		if stdout, stderr, err := commerceCLI(t, "unwind-exchange", organizerID, id.String(), "the buyer has no other card"); err != nil {
			t.Fatalf("unwind-exchange: %v\n%s\n%s", err, stdout, stderr)
		}
		if got := holdStatus(id); got != "released" {
			t.Errorf("target hold after the unwind = %s, want released", got)
		}
		if code, body := exchange(order, key, "fake-ok"); code != http.StatusConflict || !strings.Contains(string(body), "new Idempotency-Key") {
			t.Errorf("the key of the closed exchange = %d %s, want 409", code, body)
		}
		if code, body := exchange(order, key+"-new", "fake-ok"); code != http.StatusOK {
			t.Errorf("a new exchange = %d %s, want 200", code, body)
		}
	})
}
