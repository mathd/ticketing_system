//go:build smoke

package smoke_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// seatMapPinRow is one exact Catalog pin row. readPinnedSeatIdentities keeps only the
// distinct seat identities, so it cannot see a second holder added to a seat that is
// already pinned. This reader keeps pinned_by.
type seatMapPinRow struct {
	SeatIdentity string
	PinnedBy     string
}

// claimSnapshot is the claim state that a replay must not change.
type claimSnapshot struct {
	ID               string
	Status           string
	Quantity         int32
	ReturnedQuantity int32
}

// liveSeatRow is one live claim_seats row: the seat and the claim that consumes it.
type liveSeatRow struct {
	SeatIdentity string
	ClaimID      string
}

// readExactSeatMapPins returns every pin row of the map's family for the smoke
// organizer, as (seat_identity, pinned_by) pairs in a fixed order.
func readExactSeatMapPins(t *testing.T, mapID string) []seatMapPinRow {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn, err := pgx.Connect(ctx, dsn("catalog", "catalog"))
	if err != nil {
		t.Fatalf("connect catalog database: %v", err)
	}
	defer func() { _ = conn.Close(context.Background()) }()
	rows, err := conn.Query(ctx, `SELECT p.seat_identity, p.pinned_by
		FROM seat_map_pins p
		JOIN seat_maps m ON m.map_family_id = p.map_family_id
		WHERE m.id = $1 AND p.organizer_id = $2
		ORDER BY p.seat_identity, p.pinned_by`, mapID, organizerID)
	if err != nil {
		t.Fatalf("read seat map pins: %v", err)
	}
	defer rows.Close()
	var out []seatMapPinRow
	for rows.Next() {
		var row seatMapPinRow
		if err := rows.Scan(&row.SeatIdentity, &row.PinnedBy); err != nil {
			t.Fatalf("scan seat map pin: %v", err)
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read seat map pins: %v", err)
	}
	return out
}

// readPoolClaims returns every claim of the pool. It reads the whole pool, not only
// the two buyers' claims, so a replay that writes any claim row is visible.
func readPoolClaims(t *testing.T, conn *pgx.Conn, slotID string) []claimSnapshot {
	t.Helper()
	rows, err := conn.Query(t.Context(), `SELECT id::text, status, quantity, returned_quantity
		FROM claims WHERE pool_id = $1 ORDER BY id`, slotID)
	if err != nil {
		t.Fatalf("read pool claims: %v", err)
	}
	defer rows.Close()
	var out []claimSnapshot
	for rows.Next() {
		var row claimSnapshot
		if err := rows.Scan(&row.ID, &row.Status, &row.Quantity, &row.ReturnedQuantity); err != nil {
			t.Fatalf("scan pool claim: %v", err)
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read pool claims: %v", err)
	}
	return out
}

// readLivePoolSeats returns every live claim_seats row of the pool.
func readLivePoolSeats(t *testing.T, conn *pgx.Conn, slotID string) []liveSeatRow {
	t.Helper()
	rows, err := conn.Query(t.Context(), `SELECT seat_identity, claim_id::text
		FROM claim_seats WHERE pool_id = $1 AND released_at IS NULL
		ORDER BY seat_identity, claim_id`, slotID)
	if err != nil {
		t.Fatalf("read live pool seats: %v", err)
	}
	defer rows.Close()
	var out []liveSeatRow
	for rows.Next() {
		var row liveSeatRow
		if err := rows.Scan(&row.SeatIdentity, &row.ClaimID); err != nil {
			t.Fatalf("scan live pool seat: %v", err)
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read live pool seats: %v", err)
	}
	return out
}

// TestSeatedRefundedKeyReplayCannotTakeAnotherBuyersSeat is TKT-662 end to end. Buyer A
// buys Stalls/A/1, staff refund the whole order, and buyer B then holds the same seat.
// A retry of buyer A's original reserve key must not succeed: a full seated return
// leaves claim A at status 'confirmed' with its seat row released (ADR-038), and a
// replay that answers that claim as a live hold re-pins the seat in Catalog beside
// buyer B's pin (Catalog does not arbitrate holders, ADR-029).
//
// The expected answer is Commerce's code-less refusal, not hold_spent: Inventory
// refuses with a bare conflict (ADR-010, ADR-031), the same answer the best-available
// replay gives for the same state (ADR-061).
//
// The replay must write nothing. The BEFORE and AFTER snapshots compare whole row
// sets, never "contains", so an added pin row on an already-pinned seat is visible.
func TestSeatedRefundedKeyReplayCannotTakeAnotherBuyersSeat(t *testing.T) {
	slotID, seatMapID, ticketTypeID := createRuleOffSeatedPerformance(t, 1, 3)
	suffix := uuid.NewString()[:8]
	const seat = "Stalls/A/1"

	reservations := gatewayURL + "/api/commerce/reservations"
	reserveBody := func(seat string) map[string]any {
		return map[string]any{"organizer_id": organizerID, "ticket_type_id": ticketTypeID,
			"seat_identities": []string{seat}}
	}
	// Inventory provisions the seated pool asynchronously off the publication event.
	// The probe holds Stalls/A/3, which the test does not otherwise use.
	var code int
	var body []byte
	for i := 0; i < 40; i++ {
		if code, body = postWithKey(t, reservations, "refund-replay-probe-"+suffix, reserveBody("Stalls/A/3")); code == http.StatusCreated {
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
	mustReserve := func(t *testing.T, key string) reservation {
		t.Helper()
		code, body := postWithKey(t, reservations, key, reserveBody(seat))
		if code != http.StatusCreated {
			t.Fatalf("reserve %s with key %s = %d %s, want 201", seat, key, code, body)
		}
		var out reservation
		if err := json.Unmarshal(body, &out); err != nil {
			t.Fatalf("decode reservation: %v (%s)", err, body)
		}
		if len(out.Seats) != 1 || out.Seats[0] != seat || out.HoldID == "" || out.ReservationID == "" {
			t.Fatalf("reservation = %+v, want one hold on %s", out, seat)
		}
		return out
	}

	// Buyer A reserves the seat and checks out.
	keyA := "refund-replay-a-" + suffix
	buyerA := mustReserve(t, keyA)
	claimA := buyerA.HoldID
	code, body = postWithKey(t, gatewayURL+"/api/commerce/orders", "refund-replay-order-"+suffix, map[string]any{
		"reservation_id": buyerA.ReservationID, "name": "Buyer Refunded", "email": "refunded@example.test",
		"payment_token": "fake-ok"})
	if code != http.StatusOK {
		t.Fatalf("checkout = %d %s, want 200", code, body)
	}
	var order struct {
		OrderID       string `json:"order_id"`
		Status        string `json:"status"`
		GuestOrderRef string `json:"guest_order_ref"`
	}
	if err := json.Unmarshal(body, &order); err != nil {
		t.Fatalf("decode order: %v (%s)", err, body)
	}
	if order.Status != "completed" || order.OrderID == "" || order.GuestOrderRef == "" {
		t.Fatalf("order = %s, want a completed order", body)
	}

	// Refund only after issuance: Commerce voids the ticket before it returns capacity,
	// and Access refuses the void until the ticket exists.
	retry(t, 10*time.Second, func() error {
		code, body, _ := getWithHeaders(t, gatewayURL+"/api/access/orders/"+order.GuestOrderRef+"/tickets")
		if code != http.StatusOK {
			return fmt.Errorf("ticket bundle %d %s", code, body)
		}
		var bundle struct {
			Tickets []json.RawMessage `json:"tickets"`
		}
		if err := json.Unmarshal(body, &bundle); err != nil {
			return err
		}
		if len(bundle.Tickets) != 1 {
			return fmt.Errorf("issued tickets = %d, want 1", len(bundle.Tickets))
		}
		return nil
	})

	// Full refund through the staff route.
	code, body = commerceStaffCall(t, http.MethodPost, fmt.Sprintf("%s/internal/orders/%s/refunds", commerceURL, order.OrderID),
		"refund-replay-refund-"+suffix, staffHeaders(t, organizerID),
		map[string]any{"quantity": 1, "actor": "smoke@example.test", "reason": "full seated refund"})
	if code != http.StatusOK {
		t.Fatalf("full refund = %d %s, want 200", code, body)
	}
	var refunded struct {
		RefundStatus     string `json:"refund_status"`
		RefundedQuantity int    `json:"refunded_quantity"`
		TicketsVoided    bool   `json:"tickets_voided"`
		CapacityReturned bool   `json:"capacity_returned"`
	}
	if err := json.Unmarshal(body, &refunded); err != nil {
		t.Fatalf("decode refund: %v (%s)", err, body)
	}
	if refunded.RefundStatus != "full" || refunded.RefundedQuantity != 1 || !refunded.TicketsVoided || !refunded.CapacityReturned {
		t.Fatalf("refund = %+v, want full, 1 refunded, tickets voided and capacity returned", refunded)
	}

	// The return released the seat row and left the claim confirmed (ADR-038), and the
	// Inventory refund handler removed claim A's pin.
	conn := inventoryConnection(t)
	var statusA string
	var quantityA, returnedA int32
	if err := conn.QueryRow(t.Context(), `SELECT status, quantity, returned_quantity FROM claims WHERE id = $1`, claimA).
		Scan(&statusA, &quantityA, &returnedA); err != nil {
		t.Fatalf("read claim A: %v", err)
	}
	if statusA != "confirmed" || quantityA != 1 || returnedA != 1 {
		t.Fatalf("claim A = %s quantity %d returned %d, want confirmed 1 returned 1", statusA, quantityA, returnedA)
	}
	var seatReleased bool
	if err := conn.QueryRow(t.Context(), `SELECT released_at IS NOT NULL FROM claim_seats WHERE claim_id = $1 AND seat_identity = $2`, claimA, seat).
		Scan(&seatReleased); err != nil {
		t.Fatalf("read claim A seat row: %v", err)
	}
	if !seatReleased {
		t.Fatalf("claim A's %s row is still live after the full refund", seat)
	}
	holdA := "hold:" + claimA
	for _, pin := range readExactSeatMapPins(t, seatMapID) {
		if pin.PinnedBy == holdA {
			t.Fatalf("claim A's pin %+v survived the full refund", pin)
		}
	}

	// Buyer B takes the released seat with a key of their own.
	buyerB := mustReserve(t, "refund-replay-b-"+suffix)
	claimB := buyerB.HoldID
	if claimB == claimA {
		t.Fatalf("buyer B received buyer A's claim %s", claimA)
	}

	beforeClaims := readPoolClaims(t, conn, slotID)
	beforeLive := readLivePoolSeats(t, conn, slotID)
	beforePins := readExactSeatMapPins(t, seatMapID)
	if !slices.Contains(beforePins, seatMapPinRow{SeatIdentity: seat, PinnedBy: "hold:" + claimB}) {
		t.Fatalf("fixture: Catalog has no (%s, hold:%s) pin for buyer B before the replay: %+v", seat, claimB, beforePins)
	}

	// Buyer A retries the original reserve request with the original key.
	replayCode, replayBody := postWithKey(t, reservations, keyA, reserveBody(seat))
	afterClaims := readPoolClaims(t, conn, slotID)
	afterLive := readLivePoolSeats(t, conn, slotID)
	afterPins := readExactSeatMapPins(t, seatMapID)

	// Log the evidence before any assertion, so a failing run records it.
	t.Logf("claim A %s, claim B %s", claimA, claimB)
	t.Logf("replay response: %d %s", replayCode, replayBody)
	t.Logf("claims BEFORE %+v", beforeClaims)
	t.Logf("claims AFTER  %+v", afterClaims)
	t.Logf("live seats BEFORE %+v", beforeLive)
	t.Logf("live seats AFTER  %+v", afterLive)
	t.Logf("pins BEFORE %+v", beforePins)
	t.Logf("pins AFTER  %+v", afterPins)

	if replayCode != http.StatusConflict {
		t.Errorf("replay of the refunded key = %d %s, want 409", replayCode, replayBody)
	}
	var refusal map[string]any
	if err := json.Unmarshal(replayBody, &refusal); err != nil {
		t.Errorf("decode replay body: %v (%s)", err, replayBody)
	}
	if _, hasCode := refusal["code"]; hasCode || len(refusal) != 1 || refusal["error"] != "inventory unavailable" {
		t.Errorf("replay body = %s, want exactly {\"error\":\"inventory unavailable\"} with no code", replayBody)
	}
	if !slices.Equal(afterClaims, beforeClaims) {
		t.Errorf("the replay changed the pool's claims:\nbefore %+v\nafter  %+v", beforeClaims, afterClaims)
	}
	if !slices.Equal(afterLive, beforeLive) {
		t.Errorf("the replay changed the pool's live seat rows:\nbefore %+v\nafter  %+v", beforeLive, afterLive)
	}
	if !slices.Equal(afterPins, beforePins) {
		t.Errorf("the replay changed the Catalog pin rows:\nbefore %+v\nafter  %+v", beforePins, afterPins)
	}
	if !slices.Contains(afterLive, liveSeatRow{SeatIdentity: seat, ClaimID: claimB}) {
		t.Errorf("buyer B's claim %s does not own the live %s row: %+v", claimB, seat, afterLive)
	}
	if !slices.ContainsFunc(afterClaims, func(c claimSnapshot) bool { return c.ID == claimA }) ||
		!slices.ContainsFunc(afterClaims, func(c claimSnapshot) bool { return c.ID == claimB }) {
		t.Errorf("the claim snapshot lacks claim A %s or claim B %s: %+v", claimA, claimB, afterClaims)
	}
	for _, pin := range afterPins {
		if pin.PinnedBy == holdA {
			t.Errorf("the replay pinned %s for the refunded claim: %+v", pin.SeatIdentity, pin)
		}
	}
}
