//go:build smoke

package api

import (
	"encoding/json"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
)

// TKT-589, ADR-011. A fact is journalled only when Payments itself answers 200. A redirect to a
// server that answers 200 is no acknowledgment: checkout stops with 503, and the redirect target
// gets no request. The replay under the same key sends the same fact: the identity comes from the
// order and the type, and occurred_at is the first stored time.
func TestCheckoutTakesAJournalAcknowledgmentFromPaymentsOnly(t *testing.T) {
	type sentFact struct {
		FactID     string `json:"fact_id"`
		FactType   string `json:"fact_type"`
		OccurredAt string `json:"occurred_at"`
	}
	for _, tc := range []struct {
		factType     string
		chargeStatus int
		chargeBody   string
		// replayStatus is the answer after Payments acknowledges the fact directly.
		replayStatus int
	}{
		{"order.created", http.StatusOK, `{"status":"captured"}`, http.StatusOK},
		{"order.failed", http.StatusPaymentRequired, `{"error":"payment declined","status":"declined"}`, http.StatusPaymentRequired},
	} {
		t.Run(tc.factType, func(t *testing.T) {
			db, ctx := exchangeAPIDB(t)
			target := newRecordingServer(t, `{"sequence":1,"hash":"00","replay":false}`)
			var redirect atomic.Bool
			redirect.Store(true)
			sent := make(chan sentFact, 8)
			payments := newCountingStub(t, func(c *countingStub, w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if strings.HasSuffix(r.URL.Path, "/internal/charges") {
					c.hit("charges")
					w.WriteHeader(tc.chargeStatus)
					_, _ = w.Write([]byte(tc.chargeBody))
					return
				}
				var f sentFact
				if r.URL.Path != "/internal/facts" || json.NewDecoder(r.Body).Decode(&f) != nil {
					t.Errorf("unexpected payments request %s %s", r.Method, r.URL.Path)
				}
				if f.FactType == tc.factType {
					sent <- f
					if redirect.Load() {
						http.Redirect(w, r, target.URL+r.URL.RequestURI(), http.StatusFound)
						return
					}
				}
				_, _ = w.Write([]byte(`{"sequence":1,"hash":"00","replay":false}`))
			})
			_, inventory := tokenRefusalStubs(t, checkoutAnswers{})
			srv := newTestServer(db, http.DefaultClient, "", inventory.server.URL, payments.server.URL, "tok")
			handler := srv.Router(nil, true)
			call := tokenRefusalRoutes()[0].prepare(t, db, ctx)
			key := "journal-" + uuid.NewString()

			rec := call.post(handler, key)
			if got := strings.TrimSpace(rec.Body.String()); rec.Code != http.StatusServiceUnavailable || got != `{"error":"journal unavailable"}` {
				t.Errorf("checkout = %d %s, want 503 journal unavailable", rec.Code, got)
			}
			if got := target.received(); len(got) != 0 {
				t.Fatalf("the redirect target received %d request(s) with tokens %q, want 0", len(got), got)
			}
			if tc.factType == "order.created" && payments.count("charges") != 0 {
				t.Errorf("payments received %d charge(s) before order.created was acknowledged, want 0", payments.count("charges"))
			}

			redirect.Store(false)
			if rec := call.post(handler, key); rec.Code != tc.replayStatus {
				t.Fatalf("replay = %d %s, want %d", rec.Code, rec.Body.String(), tc.replayStatus)
			}
			if len(sent) != 2 {
				t.Fatalf("payments received %d %s fact(s), want 2: the first attempt and the replay", len(sent), tc.factType)
			}
			first, replay := <-sent, <-sent

			var order uuid.UUID
			if err := db.QueryRowContext(ctx, `SELECT id FROM orders WHERE reservation_id=$1`, call.reservation).Scan(&order); err != nil {
				t.Fatal(err)
			}
			factID := uuid.NewSHA1(uuid.NameSpaceOID, []byte(order.String()+":"+tc.factType))
			if first.FactID != factID.String() || replay != first {
				t.Errorf("facts = %+v then %+v, want both under %s with one occurred_at", first, replay, factID)
			}
			var stored time.Time
			if err := db.QueryRowContext(ctx, `SELECT occurred_at FROM order_facts WHERE fact_id=$1`, factID).Scan(&stored); err != nil {
				t.Fatal(err)
			}
			if at, err := time.Parse(time.RFC3339Nano, first.OccurredAt); err != nil || !at.Equal(stored) {
				t.Errorf("occurred_at sent = %q, want the stored %s", first.OccurredAt, stored)
			}
		})
	}
}
