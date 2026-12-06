//go:build smoke

package api

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
)

// TKT-654, the PERSISTED-REPLAY call site. A seated reserve whose reservation row
// already exists replays inventory's seat hold with the persisted seat set. When
// inventory answers `hold_spent`, commerce forwards its static `hold_spent` body; every
// other refusal keeps the code-less answer.
//
// Inventory gets exactly one /holds/seats call with the reserve key and the persisted
// seats, and catalog gets none: a replay never prices again.
func TestAPersistedSeatedReplayForwardsHoldSpent(t *testing.T) {
	db, ctx := exchangeAPIDB(t)
	for name, tc := range map[string]struct {
		status          int
		inventory, want string
	}{
		"hold spent":            {http.StatusConflict, inventoryHoldSpent, commerceHoldSpent},
		"code-less refusal":     {http.StatusConflict, `{"error":"conflicting terminal state"}`, commerceCodeless},
		"transient pin failure": {http.StatusServiceUnavailable, `{"error":"seat pin temporarily unavailable, retry","code":"pin_unavailable"}`, commerceCodeless},
	} {
		t.Run(name, func(t *testing.T) {
			org, ticketType := uuid.New(), uuid.New()
			key := "hold-spent-replay-" + uuid.NewString()
			id := reservationID(org, key, nil)
			if _, err := db.ExecContext(ctx, `
				INSERT INTO reservations(id, organizer_id, hold_id, slot_id, ticket_type_id, buyer_id, quantity,
				                         unit_amount, total_amount, face_value_amount, currency, status, seat_identities)
				VALUES($1, $2, $3, $4, $5, $6, 1, 2500, 2500, 2500, 'EUR', 'held', '["A/1/1"]'::jsonb)`,
				id, org, uuid.New(), uuid.New(), ticketType, uuid.New()); err != nil {
				t.Fatalf("seed reservation: %v", err)
			}
			t.Cleanup(func() { _, _ = db.Exec(`DELETE FROM reservations WHERE id=$1`, id) })

			var mu sync.Mutex
			var paths, keys []string
			var seats [][]string
			inventory := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				raw, _ := io.ReadAll(r.Body)
				var in struct {
					SeatIdentities []string `json:"seat_identities"`
				}
				_ = json.Unmarshal(raw, &in)
				mu.Lock()
				paths = append(paths, r.URL.Path)
				keys = append(keys, r.Header.Get("Idempotency-Key"))
				seats = append(seats, in.SeatIdentities)
				mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.inventory))
			}))
			defer inventory.Close()
			catalog := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				t.Errorf("a persisted replay called catalog: %s", r.URL.Path)
				w.WriteHeader(http.StatusInternalServerError)
			}))
			defer catalog.Close()

			s := newTestServer(db, http.DefaultClient, catalog.URL, inventory.URL, "", "secret")
			body := `{"organizer_id":"` + org.String() + `","ticket_type_id":"` + ticketType.String() +
				`","seat_identities":["A/1/1"]}`
			req := httptest.NewRequest(http.MethodPost, "/reservations", bytes.NewBufferString(body))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Idempotency-Key", key)
			res := httptest.NewRecorder()
			s.Router(nil, true).ServeHTTP(res, req)

			mu.Lock()
			defer mu.Unlock()
			if len(paths) != 1 || paths[0] != "/holds/seats" {
				t.Fatalf("inventory calls = %v, want exactly one /holds/seats: the fixture must reach the seated replay path", paths)
			}
			if keys[0] != key {
				t.Fatalf("inventory replay Idempotency-Key = %q, want %q", keys[0], key)
			}
			if len(seats[0]) != 1 || seats[0][0] != "A/1/1" {
				t.Fatalf("inventory replay seats = %v, want the persisted [A/1/1]", seats[0])
			}
			if got := strings.TrimSpace(res.Body.String()); res.Code != http.StatusConflict || got != tc.want {
				t.Fatalf("replay answered %d %s, want 409 %s", res.Code, got, tc.want)
			}
		})
	}
}
