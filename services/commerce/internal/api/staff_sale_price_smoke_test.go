//go:build smoke

package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/google/uuid"
)

// ADR-023. A staff sale is at the price of the hold that Inventory returns. The catalog price can change between a crash
// and its retry, and the reservation must then agree with the hold, not with the new price.
func TestAStaffSaleIsStoredAtThePriceOfItsHold(t *testing.T) {
	db, ctx := exchangeAPIDB(t)
	for _, path := range []string{"/internal/operational-holds/", "/internal/group-reservations/"} {
		action := map[string]string{"/internal/operational-holds/": "/convert", "/internal/group-reservations/": "/draw-down"}[path]
		for name, tc := range map[string]struct {
			status         int
			price          string
			amount, stored int64
			want           int
		}{
			"first sale":              {201, `"unit_amount":3000,"currency":"EUR"`, 6000, 3000, 201},
			"retry at the old price":  {200, `"unit_amount":2500,"currency":"EUR"`, 5000, 2500, 200},
			"retry of a comped sale":  {200, `"currency":"EUR"`, 0, 0, 200},
			"hold without a price":    {200, `"unit_amount":2500`, 0, 0, 502},
			"hold in another money":   {200, `"unit_amount":2500,"currency":"USD"`, 0, 0, 502},
			"negative price":          {200, `"unit_amount":-1,"currency":"EUR"`, 0, 0, 502},
			"total above the maximum": {200, `"unit_amount":9223372036854775807,"currency":"EUR"`, 0, 0, 502},
		} {
			t.Run(action[1:]+"/"+name, func(t *testing.T) {
				org, ticketType, slot, hold := uuid.New(), uuid.New(), uuid.New(), uuid.New()
				t.Cleanup(func() { _, _ = db.Exec(`DELETE FROM reservations WHERE organizer_id=$1`, org) })
				answer := func(status int, body string) *httptest.Server {
					server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
						w.Header().Set("Content-Type", "application/json")
						w.WriteHeader(status)
						_, _ = w.Write([]byte(body))
					}))
					t.Cleanup(server.Close)
					return server
				}
				catalog := answer(200, `{"id":"`+ticketType.String()+`","organizer_id":"`+org.String()+`","performance_id":"`+slot.String()+`","price":{"amount":3000,"currency":"EUR"}}`)
				inventory := answer(tc.status, `{"hold":{"hold_id":"`+hold.String()+`","organizer_id":"`+org.String()+`","slot_id":"`+slot.String()+`","quantity":2,"status":"held",`+
					tc.price+`,"expires_at":"2026-07-16T12:00:00Z","server_time":"2026-07-16T11:50:00Z"},"source_id":"`+uuid.NewString()+`","source_remaining":4,"source_status":"held"}`)

				s := newTestServer(db, http.DefaultClient, catalog.URL, inventory.URL, "", "secret")
				req := httptest.NewRequest(http.MethodPost, path+uuid.NewString()+action, strings.NewReader(
					`{"organizer_id":"`+org.String()+`","ticket_type_id":"`+ticketType.String()+`","quantity":2,"actor":"staff:amy","reason":"walk-up"}`))
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("Idempotency-Key", "k-"+uuid.NewString())
				req.Header.Set("X-Internal-Token", "secret")
				res := httptest.NewRecorder()
				s.Router(nil, true).ServeHTTP(res, req)
				if res.Code != tc.want {
					t.Fatalf("status=%d want=%d body=%s", res.Code, tc.want, res.Body)
				}
				var rows int
				if err := db.QueryRowContext(ctx, `SELECT count(*) FROM reservations WHERE organizer_id=$1`, org).Scan(&rows); err != nil {
					t.Fatal(err)
				}
				if tc.want == 502 {
					if rows != 0 {
						t.Fatalf("%d reservation(s) stored for a hold without a usable price", rows)
					}
					return
				}
				var out struct {
					Amount   int64  `json:"amount"`
					Currency string `json:"currency"`
				}
				if err := json.Unmarshal(res.Body.Bytes(), &out); err != nil {
					t.Fatal(err)
				}
				if out.Amount != tc.amount || out.Currency != "EUR" {
					t.Errorf("answer = %+v, want %d EUR", out, tc.amount)
				}
				var got string
				if err := db.QueryRowContext(ctx, `SELECT unit_amount||' '||total_amount||' '||face_value_amount||' '||currency FROM reservations WHERE organizer_id=$1 AND hold_id=$2`, org, hold).Scan(&got); err != nil {
					t.Fatal(err)
				}
				total := strconv.FormatInt(tc.amount, 10)
				if want := strconv.FormatInt(tc.stored, 10) + " " + total + " " + total + " EUR"; got != want {
					t.Errorf("reservation = %q, want %q", got, want)
				}
			})
		}
	}
}
