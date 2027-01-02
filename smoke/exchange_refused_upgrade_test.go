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

// upgradeHall is a slot with a ticket type and a dearer one, and the two databases that an exchange between them writes.
type upgradeHall struct {
	suffix, slot, source, target string
	commerce, inventory          *pgx.Conn
}

const upgradeSourcePrice, upgradeTargetPrice = 2500, 3500

func newUpgradeHall(t *testing.T, ctx context.Context, name string) upgradeHall {
	t.Helper()
	h := upgradeHall{suffix: admissionSuffix()}
	h.slot, h.source = publishedSlotAt(t, name+" "+h.suffix, 10, upgradeSourcePrice)
	h.target = fmt.Sprint(created(t, gatewayURL+"/api/catalog/ticket-types", map[string]any{
		"performance_id": h.slot, "name": map[string]string{"fr": "Or", "en": "Gold"},
		"price": map[string]any{"amount": upgradeTargetPrice, "currency": "EUR"},
	})["id"])
	commerce, err := pgx.Connect(ctx, dsn("postgres", "commerce"))
	if err != nil {
		t.Fatalf("connect commerce db: %v", err)
	}
	t.Cleanup(func() { _ = commerce.Close(context.Background()) })
	h.commerce, h.inventory = commerce, inventoryAdminConn(t)
	return h
}

// buy completes an order of one source ticket and waits for its ticket.
func (h upgradeHall) buy(t *testing.T, name string) string {
	t.Helper()
	code, body := postWithKey(t, gatewayURL+"/api/commerce/reservations", name+"-reserve-"+h.suffix, map[string]any{
		"organizer_id": organizerID, "ticket_type_id": h.source, "quantity": 1,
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
	code, body = postWithKey(t, gatewayURL+"/api/commerce/orders", name+"-order-"+h.suffix, map[string]any{
		"reservation_id": reservation.ID, "name": "Refused Upgrade Buyer",
		"email": name + "-" + h.suffix + "@example.test", "payment_token": "fake-ok",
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

func (h upgradeHall) exchange(t *testing.T, order, key, token string) (int, []byte) {
	t.Helper()
	return h.exchangeTo(t, order, h.target, key, token)
}

func (h upgradeHall) exchangeTo(t *testing.T, order, target, key, token string) (int, []byte) {
	t.Helper()
	return internalJSON(t, http.MethodPost, fmt.Sprintf("%s/internal/orders/%s/exchanges", commerceURL, order), key, map[string]any{
		"organizer_id": organizerID, "target_ticket_type_id": target,
		"actor": "coverage@example.test", "reason": "wants a better seat", "payment_token": token,
	})
}

func upgradeExchangeID(key string) uuid.UUID {
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte("exchange:"+organizerID+":"+key))
}

// reservationIDs are the ids that Commerce gives to a reservation with this key on the public route and on the partner
// route (reservationID in services/commerce/internal/api/reserve.go).
func reservationIDs(key string) (public, partner uuid.UUID) {
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte("reservation:"+organizerID+":"+key)),
		uuid.NewSHA1(uuid.NameSpaceOID, []byte("reservation:"+organizerID+":"+partnerReseller()+":"+key))
}

// refuse starts an upgrade whose card is declined and returns its exchange.
func (h upgradeHall) refuse(t *testing.T, order, key string) uuid.UUID {
	t.Helper()
	code, body := h.exchange(t, order, key, "fake-decline")
	if code != http.StatusPaymentRequired || !strings.Contains(string(body), `"payment_declined"`) {
		t.Fatalf("declined upgrade = %d %s, want 402 payment_declined", code, body)
	}
	return upgradeExchangeID(key)
}

// targetHold reads the claim under the key of the exchange that an exchange without a reseller uses.
func (h upgradeHall) targetHold(t *testing.T, ctx context.Context, exchange uuid.UUID) (hold uuid.UUID, status string) {
	t.Helper()
	if err := h.inventory.QueryRow(ctx, `SELECT id, status FROM claims WHERE organizer_id=$1 AND idempotency_key=$2
		AND staff_scope IS NULL AND reseller_scope IS NULL`,
		organizerID, "exchange-target:"+exchange.String()).Scan(&hold, &status); err != nil {
		t.Fatalf("read the target hold of %s: %v", exchange, err)
	}
	return hold, status
}

// claimRow is a whole claim as text, so that each changed column is visible.
func (h upgradeHall) claimRow(t *testing.T, ctx context.Context, hold uuid.UUID) string {
	t.Helper()
	var row string
	if err := h.inventory.QueryRow(ctx, `SELECT row_to_json(c)::text FROM claims c WHERE id=$1`, hold).Scan(&row); err != nil {
		t.Fatalf("read claim %s: %v", hold, err)
	}
	return row
}

// age moves both settling times back, because the unwind waits five minutes after the last attempt.
func (h upgradeHall) age(t *testing.T, ctx context.Context, exchange uuid.UUID) {
	t.Helper()
	tag, err := h.commerce.Exec(ctx, `UPDATE order_exchanges SET settling_at=now()-interval '1 hour',
		settling_attempted_at=now()-interval '1 hour' WHERE id=$1`, exchange)
	if err != nil || tag.RowsAffected() != 1 {
		t.Fatalf("age exchange %s: %d row(s), %v", exchange, tag.RowsAffected(), err)
	}
}

// An exchange upgrade whose card is refused, with the real Payments, Inventory and operator command (ADR-039 §3d, ADR-067
// §7). The Commerce suite uses a payments stub and an inventory stub, so only this test proves that the services agree on
// the key of an attempt, on the evidence of a refusal and on the hold.
func TestARefusedExchangeUpgradeIsPaidWithAnotherCardOrClosed(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()
	h := newUpgradeHall(t, ctx, "Refused Upgrade Hall")
	suffix := h.suffix

	t.Run("another card", func(t *testing.T) {
		order, key := h.buy(t, "refused-paid"), "refused-paid-"+suffix
		id := h.refuse(t, order, key)
		code, body := h.exchange(t, order, key, "fake-ok")
		if code != http.StatusOK {
			t.Fatalf("another card = %d %s, want 200", code, body)
		}
		// The first key keeps its refusal, and the money is under the second one, for the difference only.
		code, body = internalJSON(t, http.MethodGet, fmt.Sprintf("%s/internal/operations?organizer_id=%s&idempotency_key=exchange-charge:%s",
			paymentsURL, organizerID, id), "", nil)
		if code != http.StatusOK || !strings.Contains(string(body), `"declined"`) {
			t.Errorf("first attempt = %d %s, want a recorded decline", code, body)
		}
		assertExchangeCharge(t, organizerID, id.String()+":1", upgradeTargetPrice-upgradeSourcePrice)
		if _, got := h.targetHold(t, ctx, id); got != "confirmed" {
			t.Errorf("target hold = %s, want confirmed", got)
		}
	})

	t.Run("closed by an operator", func(t *testing.T) {
		order, key := h.buy(t, "refused-closed"), "refused-closed-"+suffix
		id := h.refuse(t, order, key)
		if _, got := h.targetHold(t, ctx, id); got != "finalizing" {
			t.Fatalf("target hold after the refusal = %s, want finalizing", got)
		}
		h.age(t, ctx, id)
		if stdout, stderr, err := commerceCLI(t, "unwind-exchange", organizerID, id.String(), "the buyer has no other card"); err != nil {
			t.Fatalf("unwind-exchange: %v\n%s\n%s", err, stdout, stderr)
		}
		if _, got := h.targetHold(t, ctx, id); got != "released" {
			t.Errorf("target hold after the unwind = %s, want released", got)
		}
		if code, body := h.exchange(t, order, key, "fake-ok"); code != http.StatusConflict || !strings.Contains(string(body), "new Idempotency-Key") {
			t.Errorf("the key of the closed exchange = %d %s, want 409", code, body)
		}
		if code, body := h.exchange(t, order, key+"-new", "fake-ok"); code != http.StatusOK {
			t.Errorf("a new exchange = %d %s, want 200", code, body)
		}
	})
	// The key of a target can be computed by anybody who knows the organizer and the key of the exchange. A request with it
	// shared the claim of the exchange, and the unwind then freed the seats of that request (TKT-699, TKT-728 R3:P1).
	t.Run("another request sends the key of the exchange", func(t *testing.T) {
		const reserved = `{"code":"reserved_idempotency_key","error":"Idempotency-Key uses a reserved prefix"}`
		order, key := h.buy(t, "refused-shared"), "refused-shared-"+suffix
		id := upgradeExchangeID(key)
		targetKey := "exchange-target:" + id.String()
		refused := func(name string, code int, body []byte) {
			t.Helper()
			if got := strings.TrimSpace(string(body)); code != http.StatusBadRequest || got != reserved {
				t.Errorf("%s = %d %s, want 400 %s", name, code, got, reserved)
			}
		}
		reserve := func() (int, []byte) {
			t.Helper()
			return postWithKey(t, gatewayURL+"/api/commerce/reservations", targetKey, map[string]any{
				"organizer_id": organizerID, "ticket_type_id": h.target, "quantity": 1,
			})
		}
		terms := map[string]any{"organizer_id": organizerID, "slot_id": h.slot, "ticket_type_id": h.target, "quantity": 1,
			"unit_amount": upgradeTargetPrice, "currency": "EUR"}

		// Controls: an accepted reservation of each route has the id that reservationIDs gives. Without them, a different
		// rule for the id would make noReservation pass with a row present. The partner sells on its own slot, so that the
		// capacity of the exchange does not change.
		var accepted uuid.UUID
		if err := h.commerce.QueryRow(ctx, `SELECT reservation_id FROM orders WHERE id=$1`, order).Scan(&accepted); err != nil {
			t.Fatal(err)
		}
		if public, _ := reservationIDs("refused-shared-reserve-" + suffix); accepted != public {
			t.Fatalf("the public reservation is %s, want %s", accepted, public)
		}
		partnerSlot, partnerType := publishedSlotAt(t, "Refused Upgrade Partner Hall "+suffix, 10, upgradeSourcePrice)
		if code, body := internalJSON(t, http.MethodPut, fmt.Sprintf("%s/internal/slots/%s/channel-allocations", inventoryURL, partnerSlot), "", map[string]any{
			"organizer_id": organizerID,
			"allocations":  []map[string]any{{"channel": partnerChannel(), "cap": 2, "sold_by": partnerReseller()}},
		}); code != http.StatusOK {
			t.Fatalf("allocate to the partner = %d %s", code, body)
		}
		partnerKey := "refused-shared-partner-" + suffix
		code, body := partnerDo(t, http.MethodPost, "/api/commerce/partners/reservations", partnerKey, map[string]any{
			"organizer_id": organizerID, "ticket_type_id": partnerType, "quantity": 1,
		})
		var sold struct {
			ID uuid.UUID `json:"reservation_id"`
		}
		if err := json.Unmarshal(body, &sold); err != nil || code != http.StatusCreated {
			t.Fatalf("partner reservation = %d %s (%v), want 201", code, body, err)
		}
		if _, partner := reservationIDs(partnerKey); sold.ID != partner {
			t.Fatalf("the partner reservation is %s, want %s", sold.ID, partner)
		}
		// noReservation reads Commerce, because a refusal there can leave a reservation that has no claim in Inventory.
		noReservation := func(step string) {
			t.Helper()
			public, partner := reservationIDs(targetKey)
			for _, row := range []struct {
				route string
				id    uuid.UUID
			}{{"public", public}, {"partner", partner}} {
				var exists bool
				if err := h.commerce.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM reservations WHERE id=$1)`, row.id).Scan(&exists); err != nil {
					t.Fatal(err)
				}
				if exists {
					t.Errorf("%s: reservation %s of the %s route exists with the key of the exchange", step, row.id, row.route)
				}
			}
		}
		noReservation("before the first request")

		// shared is the hold of another reservation that got the claim. It stays zero when Commerce refuses the key.
		var shared uuid.UUID
		code, body = reserve()
		refused("the reservation with the key", code, body)
		noReservation("after the public refusal")
		if code == http.StatusCreated {
			var reservation struct {
				ID uuid.UUID `json:"reservation_id"`
			}
			if err := json.Unmarshal(body, &reservation); err != nil {
				t.Fatal(err)
			}
			if err := h.commerce.QueryRow(ctx, `SELECT hold_id FROM reservations WHERE id=$1`, reservation.ID).Scan(&shared); err != nil {
				t.Fatal(err)
			}
		}
		code, body = postWithKey(t, gatewayURL+"/api/inventory/holds", targetKey, terms)
		refused("the public hold with the key", code, body)
		code, body = partnerDo(t, http.MethodPost, "/api/commerce/partners/reservations", targetKey, map[string]any{
			"organizer_id": organizerID, "ticket_type_id": h.target, "quantity": 1,
		})
		refused("the partner reservation with the key", code, body)
		noReservation("after the partner refusal")
		var claims int
		if err := h.inventory.QueryRow(ctx, `SELECT count(*) FROM claims WHERE organizer_id=$1 AND idempotency_key=$2`,
			organizerID, targetKey).Scan(&claims); err != nil {
			t.Fatal(err)
		}
		if claims != 0 {
			t.Errorf("%d claim(s) have the key of the exchange before it starts, want 0", claims)
		}

		code, body = h.exchange(t, order, key, "fake-decline")
		if code != http.StatusPaymentRequired {
			t.Errorf("declined upgrade = %d %s, want 402", code, body)
			if shared == uuid.Nil || code != http.StatusConflict {
				return
			}
			if _, status := h.targetHold(t, ctx, id); status != "held" {
				t.Errorf("the claim of the other reservation is %s, want held", status)
			}
			var exchanges int
			if err := h.commerce.QueryRow(ctx, `SELECT count(*) FROM order_exchanges WHERE id=$1`, id).Scan(&exchanges); err != nil || exchanges != 0 {
				t.Errorf("%d exchange(s) (%v), want 0", exchanges, err)
			}
			return
		}
		hold, status := h.targetHold(t, ctx, id)
		if status != "finalizing" {
			t.Fatalf("target hold after the refusal = %s, want finalizing", status)
		}
		var bound uuid.UUID
		if err := h.commerce.QueryRow(ctx, `SELECT target_hold_id FROM order_exchanges WHERE id=$1`, id).Scan(&bound); err != nil || bound != hold {
			t.Errorf("the exchange names hold %s (%v), want %s", bound, err, hold)
		}
		if shared != uuid.Nil && shared == bound {
			t.Errorf("the exchange and another reservation share hold %s", shared)
		}

		before := h.claimRow(t, ctx, hold)
		code, body = reserve()
		refused("the repeated reservation with the key", code, body)
		noReservation("after the repeated public refusal")
		if after := h.claimRow(t, ctx, hold); after != before {
			t.Errorf("the claim of the exchange changed from %s to %s", before, after)
		}
		code, body = internalJSON(t, http.MethodPost, inventoryURL+"/internal/holds", targetKey, terms)
		var replay struct {
			ID uuid.UUID `json:"hold_id"`
		}
		if err := json.Unmarshal(body, &replay); err != nil || code != http.StatusOK || replay.ID != hold {
			t.Errorf("the internal replay = %d %s, want 200 with hold %s", code, body, hold)
		}

		h.age(t, ctx, id)
		if stdout, stderr, err := commerceCLI(t, "unwind-exchange", organizerID, id.String(), "the buyer has no other card"); err != nil {
			t.Fatalf("unwind-exchange: %v\n%s\n%s", err, stdout, stderr)
		}
		if _, status := h.targetHold(t, ctx, id); status != "released" {
			t.Errorf("target hold after the unwind = %s, want released", status)
		}
		if shared != uuid.Nil {
			if err := h.inventory.QueryRow(ctx, `SELECT status FROM claims WHERE id=$1`, shared).Scan(&status); err != nil || status == "released" {
				t.Errorf("the unwind freed the claim %s of another reservation: it is %s (%v)", shared, status, err)
			}
		}
	})
}
