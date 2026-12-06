//go:build smoke

package smoke_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
)

// TestSeatedSpentHoldReplayReturnsHoldSpentAndFreshKeySucceeds is TKT-654 end to end,
// through the gateway with real Commerce and real Inventory. A seated reserve key whose
// claim is spent (the TTL elapsed, or a declined checkout released it) replays as 409
// with exactly `code: "hold_spent"`, and a fresh key reserves the same seat again.
// postWithKey validates every response against the service contract.
//
// The provisioning probe holds Stalls/A/3, which neither variant uses, so each variant
// starts with no live hold on its seat.
func TestSeatedSpentHoldReplayReturnsHoldSpentAndFreshKeySucceeds(t *testing.T) {
	catalog := gatewayURL + "/api/catalog"
	suffix := uuid.NewString()[:8]

	venue := created(t, catalog+"/venues", map[string]any{
		"name": "Spent Hold " + suffix, "ga_capacity": 50})
	event := created(t, catalog+"/events", map[string]any{
		"name": map[string]string{"fr": "Concert " + suffix, "en": "Concert " + suffix}})
	seatMap := created(t, catalog+"/venues/"+fmt.Sprint(venue["id"])+"/seat-maps", map[string]any{
		"name": "Stalls " + suffix})
	section := created(t, catalog+"/seat-maps/"+fmt.Sprint(seatMap["id"])+"/sections", map[string]any{
		"name": "Stalls", "position": 1})
	row := created(t, catalog+"/seat-maps/"+fmt.Sprint(seatMap["id"])+"/rows", map[string]any{
		"section_id": section["id"], "label": "A", "position": 1})
	for i := 1; i <= 3; i++ {
		created(t, catalog+"/seat-maps/"+fmt.Sprint(seatMap["id"])+"/seats", map[string]any{
			"row_id": row["id"], "label": fmt.Sprint(i), "position": i})
	}
	if code, body := postJSON(t, catalog+"/seat-maps/"+fmt.Sprint(seatMap["id"])+"/publish", nil); code != http.StatusOK {
		t.Fatalf("publish seat map: %d %s", code, body)
	}
	perf := created(t, catalog+"/performances", map[string]any{
		"event_id": event["id"], "venue_id": venue["id"],
		"starts_at": "2026-11-05T20:00:00Z", "timezone": "UTC", "seat_map_id": seatMap["id"]})
	tt := created(t, catalog+"/ticket-types", map[string]any{
		"performance_id": perf["id"],
		"name":           map[string]string{"fr": "Place", "en": "Seat"},
		"price":          map[string]any{"amount": 3000, "currency": "EUR"}})
	if code, body := postJSON(t, fmt.Sprintf("%s/performances/%v/publish", catalog, perf["id"]), nil); code != http.StatusOK {
		t.Fatalf("publish performance: %d %s", code, body)
	}

	reservations := gatewayURL + "/api/commerce/reservations"
	reserve := func(t *testing.T, key, seat string) (int, []byte) {
		t.Helper()
		return postWithKey(t, reservations, key, map[string]any{
			"organizer_id": organizerID, "ticket_type_id": tt["id"],
			"seat_identities": []string{seat}})
	}
	// Inventory provisions the seated pool asynchronously off the publication event.
	var code int
	var body []byte
	for i := 0; i < 40; i++ {
		if code, body = reserve(t, "spent-probe-"+suffix, "Stalls/A/3"); code == http.StatusCreated {
			break
		}
		time.Sleep(250 * time.Millisecond)
	}
	if code != http.StatusCreated {
		t.Fatalf("seated reservation never became possible: %d %s", code, body)
	}

	type reservation struct {
		ReservationID string   `json:"reservation_id"`
		HoldID        string   `json:"hold_id"`
		Seats         []string `json:"seats"`
	}
	mustReserve := func(t *testing.T, key, seat string) reservation {
		t.Helper()
		code, body := reserve(t, key, seat)
		if code != http.StatusCreated {
			t.Fatalf("reserve %s with key %s = %d %s, want 201", seat, key, code, body)
		}
		var out reservation
		if err := json.Unmarshal(body, &out); err != nil {
			t.Fatalf("decode reservation: %v (%s)", err, body)
		}
		if len(out.Seats) != 1 || out.Seats[0] != seat || out.HoldID == "" {
			t.Fatalf("reservation = %+v, want one hold on %s", out, seat)
		}
		return out
	}
	assertHoldSpent := func(t *testing.T, key, seat string) {
		t.Helper()
		code, body := reserve(t, key, seat)
		if code != http.StatusConflict {
			t.Fatalf("replay of spent key %s = %d %s, want 409", key, code, body)
		}
		var out map[string]any
		if err := json.Unmarshal(body, &out); err != nil {
			t.Fatalf("decode refusal: %v (%s)", err, body)
		}
		if len(out) != 2 || out["code"] != "hold_spent" || out["error"] != "the hold for this reservation has ended" {
			t.Fatalf("replay of spent key %s body = %s, want exactly code hold_spent and its static error", key, body)
		}
	}

	t.Run("elapsed TTL", func(t *testing.T) {
		seat, key := "Stalls/A/1", "spent-elapsed-"+suffix
		first := mustReserve(t, key, seat)
		expireInventoryHold(t, first.HoldID)
		assertHoldSpent(t, key, seat)
		fresh := mustReserve(t, "spent-elapsed-fresh-"+suffix, seat)
		if fresh.HoldID == first.HoldID {
			t.Fatalf("fresh key returned the spent hold %s", first.HoldID)
		}
	})

	t.Run("released by a declined checkout", func(t *testing.T) {
		seat, key := "Stalls/A/2", "spent-declined-"+suffix
		first := mustReserve(t, key, seat)
		code, body := postWithKey(t, gatewayURL+"/api/commerce/orders", "spent-declined-order-"+suffix, map[string]any{
			"reservation_id": first.ReservationID, "name": "Buyer Spent", "email": "spent@example.test",
			"payment_token": "fake-decline"})
		if code != http.StatusPaymentRequired {
			t.Fatalf("declined checkout = %d %s, want 402", code, body)
		}
		assertHoldSpent(t, key, seat)
		fresh := mustReserve(t, "spent-declined-fresh-"+suffix, seat)
		if fresh.HoldID == first.HoldID {
			t.Fatalf("fresh key returned the released hold %s", first.HoldID)
		}
	})
}
