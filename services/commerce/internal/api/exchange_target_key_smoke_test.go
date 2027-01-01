//go:build smoke

package api

import (
	"net/http"
	"testing"

	"github.com/google/uuid"
)

// The refusal does not depend on a stored reservation: the answer has no reservation id, and nobody asks Inventory. The
// same row under a normal key is replayed, so the row itself is valid (TKT-699).
func TestAReservationCannotUseAStoredKeyOfAnExchangeTarget(t *testing.T) {
	db, _ := exchangeAPIDB(t)
	for _, tc := range []struct {
		name, key string
		refused   bool
	}{
		{"reserved", "exchange-target:" + uuid.NewString(), true},
		{"normal", "stored-" + uuid.NewString(), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			org, slot, ticketType, row := uuid.New(), uuid.New(), uuid.New(), legacyGARow("EUR")
			id := reservationID(org, tc.key, nil)
			seedReservation(t, db, id, org, slot, ticketType, row)
			t.Cleanup(func() { _, _ = db.Exec(`DELETE FROM reservations WHERE id=$1`, id) })
			up := newReplayUpstreams(t, org, slot, row.hold)
			s := newTestServer(db, http.DefaultClient, up.catalog.URL, up.inventory.URL, "", "secret")
			res := postReserve(s, tc.key, replayReserveBody(org, ticketType, false))
			catalog, inventory := up.calls()
			if !tc.refused {
				assertStoredReply(t, res, expectedReply{reservation: id, hold: row.hold, buyer: row.buyer, currency: "EUR", row: row})
				if len(inventory) != 1 {
					t.Errorf("%d inventory call(s), want 1", len(inventory))
				}
				return
			}
			assertErrorReply(t, res, http.StatusBadRequest, reservedKeyBody)
			if len(catalog)+len(inventory) != 0 {
				t.Errorf("calls to catalog %v and inventory %v, want none", catalog, inventory)
			}
		})
	}
}
