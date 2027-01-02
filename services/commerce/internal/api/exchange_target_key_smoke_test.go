//go:build smoke

package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"

	commercestore "ticketing/services/commerce/internal/store"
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

// The refusal through the whole partner route: the contract, the credential in the database and the rate limit come first.
// The contract counts characters and the handler counts bytes, so the long key passes the contract and needs the prefix
// check before the length check (TKT-699).
func TestAnAuthenticatedPartnerCannotUseTheKeyOfAnExchangeTarget(t *testing.T) {
	db, ctx := exchangeAPIDB(t)
	org := uuid.MustParse(pricingOrg)
	_, token, err := commercestore.EnrolResellerCredential(ctx, db, org, uuid.New(), "reseller-acme", "reserved key")
	if err != nil {
		t.Fatal(err)
	}
	channel := "reseller-acme"
	for _, tc := range []struct {
		name, credential, key string
		code                  int
		body                  string
		holds                 int
	}{
		{"exact", token, testExchangeTargetKey, http.StatusBadRequest, reservedKeyBody, 0},
		{"multibyte", token, longExchangeTargetKey, http.StatusBadRequest, reservedKeyBody, 0},
		{"normal key", token, "normal-" + uuid.NewString(), http.StatusConflict, `{"error":"inventory unavailable"}`, 1},
		{"no credential", "", testExchangeTargetKey, http.StatusUnauthorized, "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			up := newKeyUpstreams(t, &channel)
			s := newTestServer(db, http.DefaultClient, up.catalog.URL, up.inventory.URL, "", "secret")
			req := httptest.NewRequest(http.MethodPost, "/partners/reservations",
				strings.NewReader(`{"organizer_id":"`+pricingOrg+`","ticket_type_id":"`+pricingTT+`","quantity":2}`))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Idempotency-Key", tc.key)
			if tc.credential != "" {
				req.Header.Set(partnerCredentialHeader, tc.credential)
			}
			res := httptest.NewRecorder()
			s.Router(nil, true).ServeHTTP(res, req)
			body := strings.TrimSpace(res.Body.String())
			if res.Code != tc.code || (tc.body != "" && body != tc.body) {
				t.Errorf("answer = %d %s, want %d %s", res.Code, body, tc.code, tc.body)
			}
			if _, holds := up.seen(); len(holds) != tc.holds {
				t.Errorf("%d hold(s), want %d", len(holds), tc.holds)
			}
		})
	}
}
