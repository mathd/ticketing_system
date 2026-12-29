//go:build smoke

package api

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
)

// TKT-618. A reservation that already exists is answered from its stored row at two call
// sites, and both must build the same response from the same kinds of stored values:
//
//   - the initial lookup, before pricing: every field comes from the stored row, except the
//     expiry and server time, which come from the Inventory replay;
//   - the insert loser, after pricing and the hold: the money, the fee fields and the seats
//     come from the winner's stored row, and the hold, buyer, currency and times come from
//     this request's own Inventory hold and composition.
//
// Rows are seeded directly so that each source has a value no other source has: a buyer that
// is not derived from the key, a hold and a currency that differ from the request's, a stored
// total and fee snapshot that differ from the request's local composition, and an expiry that
// differs from the server time. Swapping any two sources changes the answer.

var (
	replayExpiresAt  = time.Date(2026, 12, 1, 10, 15, 0, 0, time.UTC)
	replayServerTime = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
)

// The canonical seat set, and the same seats in a different order as the request sends them.
var (
	replayStoredSeats  = []string{"A/1/1", "A/1/2"}
	replayRequestSeats = []string{"A/1/2", "A/1/1"}
)

// storedRow is one reservation row as a test seeds it.
type storedRow struct {
	hold, buyer      uuid.UUID
	qty              int32
	total, face      int64
	currency         string
	seats            []string // nil for a GA row
	snapshot         string   // "" for a SQL NULL snapshot
	breakdown        string   // the snapshot's breakdown, as the response must carry it
	passedOn         int64
	ticketTypeChange bool    // the row names another ticket type than the request
	channel          *string // the row's channel_code; nil for SQL NULL
}

// replayFeeSnapshot is a stored envelope that agrees with its row (the table's CHECK).
func replayFeeSnapshot(face, total int64, breakdown string) string {
	return `{"resolution":{},"breakdown":` + breakdown + `,"face_value":` + itoa(face) +
		`,"passed_on_fees":` + itoa(total-face) + `,"total_amount":` + itoa(total) + `}`
}

// A seated row whose fees differ from any local composition in this file: a passed-on
// per-ticket fee of 75 and an absorbed per-order fee of 40.
func seatedFeeRow(currency string) storedRow {
	breakdown := `[{"fee_code":"service","basis":"per_ticket_fixed","incidence":"passed_on","amount":150,"currency":"` + currency + `"},` +
		`{"fee_code":"venue","basis":"per_order_fixed","incidence":"absorbed","amount":40,"currency":"` + currency + `"}]`
	return storedRow{hold: uuid.New(), buyer: uuid.New(), qty: 2, total: 1950, face: 1800, currency: currency,
		seats: replayStoredSeats, snapshot: replayFeeSnapshot(1800, 1950, breakdown), breakdown: breakdown, passedOn: 150}
}

// A GA row written before fee snapshots existed: no fee fields at all.
func legacyGARow(currency string) storedRow {
	return storedRow{hold: uuid.New(), buyer: uuid.New(), qty: 2, total: 1700, face: 1700, currency: currency}
}

// A GA row whose fee resolution matched no rule: the fee fields are present and the
// breakdown is an empty array.
func emptyBreakdownGARow(currency string) storedRow {
	return storedRow{hold: uuid.New(), buyer: uuid.New(), qty: 2, total: 1700, face: 1700, currency: currency,
		snapshot: replayFeeSnapshot(1700, 1700, `[]`), breakdown: `[]`, passedOn: 0}
}

// A row whose snapshot passes the table's CHECK but cannot be decoded into breakdown items.
func badSnapshotGARow(currency string) storedRow {
	return storedRow{hold: uuid.New(), buyer: uuid.New(), qty: 2, total: 1700, face: 1700, currency: currency,
		snapshot: replayFeeSnapshot(1700, 1700, `[17]`)}
}

func seedReservation(t *testing.T, db *sql.DB, id, org, slot, ticketType uuid.UUID, row storedRow) {
	t.Helper()
	var seats, snapshot, channel any
	if row.channel != nil {
		channel = *row.channel
	}
	if row.seats != nil {
		encoded, err := json.Marshal(row.seats)
		if err != nil {
			t.Fatal(err)
		}
		seats = encoded
	}
	if row.snapshot != "" {
		snapshot = []byte(row.snapshot)
	}
	if row.ticketTypeChange {
		ticketType = uuid.New()
	}
	if _, err := db.Exec(`
		INSERT INTO reservations(id, organizer_id, hold_id, slot_id, ticket_type_id, buyer_id, quantity,
		                         unit_amount, total_amount, face_value_amount, currency, status,
		                         seat_identities, fee_resolution_snapshot, channel_code)
		VALUES($1, $2, $3, $4, $5, $6, $7, 900, $8, $9, $10, 'held', $11, $12, $13)`,
		id, org, row.hold, slot, ticketType, row.buyer, row.qty, row.total, row.face, row.currency,
		seats, snapshot, channel); err != nil {
		t.Fatalf("seed reservation: %v", err)
	}
}

// replayUpstreams is a Catalog and an Inventory for one reserve. Catalog prices at 900 per
// ticket with one passed-on fee of 100 per ticket, so a local composition of two tickets is
// a total of 2000. Inventory answers every hold with `hold` and the fixture times, and the
// canonical seat set for a seated hold. Both record what they were asked.
type replayUpstreams struct {
	catalog, inventory *httptest.Server
	mu                 sync.Mutex
	catalogPaths       []string
	inventoryPaths     []string
	inventoryBodies    []map[string]any
}

func newReplayUpstreams(t *testing.T, org, slot, hold uuid.UUID) *replayUpstreams {
	t.Helper()
	u := &replayUpstreams{}
	u.catalog = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u.mu.Lock()
		u.catalogPaths = append(u.catalogPaths, r.URL.Path)
		u.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		if strings.HasSuffix(r.URL.Path, "/fee-resolution") {
			_, _ = w.Write([]byte(`{"resolver_version":1,"evaluated_at":"2026-08-05T12:00:00Z",` +
				`"organizer_id":"` + org.String() + `","performance_id":"` + slot.String() + `",` +
				`"currency":"EUR","channel_code":null,"fees":[{"fee_code":"booking","winner":` +
				`{"rule_id":"22222222-2222-2222-2222-222222222222","fee_code":"booking","basis":"per_ticket_fixed",` +
				`"amount":100,"rate_bps":null,"currency":"EUR","incidence":"passed_on"}}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"resolver_version":3,"evaluated_at":"2026-07-31T00:00:00Z",` +
			`"organizer_id":"` + org.String() + `","performance_id":"` + slot.String() + `",` +
			`"base_price":{"amount":900,"currency":"EUR"},"resolved_price":{"amount":900,"currency":"EUR"},` +
			`"channel_code":null,"winner":null,"candidates":[],"fallback_reason":"no_eligible_rule"}`))
	}))
	t.Cleanup(u.catalog.Close)
	u.inventory = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		u.mu.Lock()
		u.inventoryPaths = append(u.inventoryPaths, r.URL.Path)
		u.inventoryBodies = append(u.inventoryBodies, body)
		u.mu.Unlock()
		out := map[string]any{"hold_id": hold, "expires_at": replayExpiresAt, "server_time": replayServerTime}
		if r.URL.Path == "/holds/seats" {
			out["seats"], out["quantity"] = replayStoredSeats, len(replayStoredSeats)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(out)
	}))
	t.Cleanup(u.inventory.Close)
	return u
}

func (u *replayUpstreams) calls() (catalog, inventory []string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]string(nil), u.catalogPaths...), append([]string(nil), u.inventoryPaths...)
}

func (u *replayUpstreams) inventoryBody(i int) map[string]any {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.inventoryBodies[i]
}

func replayReserveBody(org, ticketType uuid.UUID, seated bool) string {
	if seated {
		seats, _ := json.Marshal(replayRequestSeats)
		return `{"organizer_id":"` + org.String() + `","ticket_type_id":"` + ticketType.String() +
			`","seat_identities":` + string(seats) + `}`
	}
	return `{"organizer_id":"` + org.String() + `","ticket_type_id":"` + ticketType.String() + `","quantity":2}`
}

func postReserve(s *Server, key, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/reservations", bytes.NewBufferString(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", key)
	res := httptest.NewRecorder()
	s.Router(nil, true).ServeHTTP(res, req)
	return res
}

// expectedReply is a stored reservation response, field by field, as raw JSON.
type expectedReply struct {
	reservation, hold, buyer uuid.UUID
	currency                 string
	row                      storedRow
}

// assertStoredReply checks the status, the exact key set and every value. Money is compared
// as the raw JSON token, so an amount must be an integer, and a key that must be absent must
// not be present at all.
func assertStoredReply(t *testing.T, res *httptest.ResponseRecorder, want expectedReply) {
	t.Helper()
	if res.Code != http.StatusCreated {
		t.Fatalf("status=%d body=%s, want 201", res.Code, res.Body.String())
	}
	var got map[string]json.RawMessage
	if err := json.Unmarshal(res.Body.Bytes(), &got); err != nil {
		t.Fatalf("body %s: %v", res.Body.String(), err)
	}
	fields := map[string]string{
		"reservation_id": `"` + want.reservation.String() + `"`,
		"hold_id":        `"` + want.hold.String() + `"`,
		"buyer_id":       `"` + want.buyer.String() + `"`,
		"amount":         itoa(want.row.total),
		"currency":       `"` + want.currency + `"`,
	}
	if want.row.seats != nil {
		seats, _ := json.Marshal(want.row.seats)
		fields["seats"] = string(seats)
	}
	if want.row.snapshot != "" {
		fields["face_value"] = itoa(want.row.face)
		fields["passed_on_fees"] = itoa(want.row.passedOn)
		fields["fee_breakdown"] = want.row.breakdown
	}
	// The value checks below fail for every missing key, and the exact count then fails for
	// any extra key, such as `seats` on a GA row.
	if len(got) != len(fields)+2 {
		t.Errorf("body has %d keys, want %d: %s", len(got), len(fields)+2, res.Body.String())
	}
	for k, v := range fields {
		if !jsonEqual(t, got[k], v) {
			t.Errorf("%s = %s, want %s", k, got[k], v)
		}
	}
	for k, v := range map[string]time.Time{"expires_at": replayExpiresAt, "server_time": replayServerTime} {
		var at time.Time
		if err := json.Unmarshal(got[k], &at); err != nil || !at.Equal(v) {
			t.Errorf("%s = %s, want %s", k, got[k], v.Format(time.RFC3339))
		}
	}
}

// jsonEqual compares two JSON documents after decoding with exact numbers.
func jsonEqual(t *testing.T, got json.RawMessage, want string) bool {
	t.Helper()
	if got == nil {
		return false
	}
	decode := func(b []byte) any {
		d := json.NewDecoder(bytes.NewReader(b))
		d.UseNumber()
		var v any
		if err := d.Decode(&v); err != nil {
			t.Fatalf("decode %s: %v", b, err)
		}
		return v
	}
	g, _ := json.Marshal(decode(got))
	w, _ := json.Marshal(decode([]byte(want)))
	return bytes.Equal(g, w)
}

func assertErrorReply(t *testing.T, res *httptest.ResponseRecorder, code int, body string) {
	t.Helper()
	if got := strings.TrimSpace(res.Body.String()); res.Code != code || got != body {
		t.Fatalf("answered %d %s, want %d %s", res.Code, got, code, body)
	}
}

const (
	changedTermsBody   = `{"error":"idempotency key reused with different terms"}`
	persistFailureBody = `{"error":"persist reservation"}`
	holdMismatchBody   = `{"error":"hold no longer matches the reservation"}`
)

// The initial lookup answers from the stored row. Catalog is never called, and Inventory is
// replayed once, on the seated route for a seated row.
func TestAStoredReservationIsAnsweredFromItsRowAtTheInitialLookup(t *testing.T) {
	db, _ := exchangeAPIDB(t)
	for _, tc := range []struct {
		name   string
		row    storedRow
		seated bool
		// inventoryHold overrides the hold Inventory returns. uuid.Nil returns the stored hold.
		inventoryHold uuid.UUID
		code          int
		body          string // the exact error body, for a refusal
		replays       int    // Inventory calls
	}{
		{name: "seated with fees", row: seatedFeeRow("GBP"), seated: true, code: 201, replays: 1},
		{name: "GA with a NULL fee snapshot", row: legacyGARow("GBP"), code: 201, replays: 1},
		{name: "GA with an empty breakdown", row: emptyBreakdownGARow("GBP"), code: 201, replays: 1},
		{name: "changed terms", row: func() storedRow { r := legacyGARow("GBP"); r.ticketTypeChange = true; return r }(),
			code: 409, body: changedTermsBody, replays: 0},
		{name: "a different hold from Inventory", row: legacyGARow("GBP"), inventoryHold: uuid.New(),
			code: 409, body: holdMismatchBody, replays: 1},
		{name: "an undecodable fee snapshot", row: badSnapshotGARow("GBP"), code: 500, body: persistFailureBody, replays: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			org, slot, ticketType := uuid.New(), uuid.New(), uuid.New()
			key := "stored-replay-" + uuid.NewString()
			id := reservationID(org, key, nil)
			seedReservation(t, db, id, org, slot, ticketType, tc.row)
			t.Cleanup(func() { _, _ = db.Exec(`DELETE FROM reservations WHERE id=$1`, id) })
			inventoryHold := tc.row.hold
			if tc.inventoryHold != uuid.Nil {
				inventoryHold = tc.inventoryHold
			}
			up := newReplayUpstreams(t, org, slot, inventoryHold)
			s := newTestServer(db, http.DefaultClient, up.catalog.URL, up.inventory.URL, "", "secret")

			res := postReserve(s, key, replayReserveBody(org, ticketType, tc.seated))

			catalog, inventory := up.calls()
			if len(catalog) != 0 {
				t.Errorf("the initial replay called Catalog: %v", catalog)
			}
			if len(inventory) != tc.replays {
				t.Fatalf("Inventory calls = %v, want %d: the fixture must reach the intended branch", inventory, tc.replays)
			}
			if tc.replays == 1 {
				wantPath := "/holds"
				if tc.seated {
					wantPath = "/holds/seats"
				}
				if inventory[0] != wantPath {
					t.Errorf("Inventory replay went to %s, want %s", inventory[0], wantPath)
				}
				// The replay carries the PINNED terms: the stored unit amount and currency, and
				// the stored canonical seat set rather than the request's order.
				body := up.inventoryBody(0)
				if got, _ := json.Marshal(body["unit_amount"]); string(got) != "900" || body["currency"] != tc.row.currency {
					t.Errorf("Inventory replay priced %s %v, want the stored 900 %s", got, body["currency"], tc.row.currency)
				}
				if tc.seated {
					got, _ := json.Marshal(body["seat_identities"])
					want, _ := json.Marshal(replayStoredSeats)
					if string(got) != string(want) {
						t.Errorf("Inventory replay seats = %s, want the stored canonical set %s", got, want)
					}
				}
			}
			if tc.code != 201 {
				assertErrorReply(t, res, tc.code, tc.body)
				return
			}
			// Every field from the stored row: the stored hold, the seeded buyer (not one derived
			// from the key), the stored currency and money.
			assertStoredReply(t, res, expectedReply{reservation: id, hold: tc.row.hold, buyer: tc.row.buyer,
				currency: tc.row.currency, row: tc.row})
		})
	}
}

// The insert loser answers from the winner's row. Request A misses the initial lookup,
// prices, takes its hold and stops before its INSERT. The test then writes the winner's row
// directly and releases A, whose INSERT now writes nothing (A2).
//
// The winner's row has its own hold, buyer and currency (CHF) and its own total and fees. A's
// local composition is 2000 EUR with one passed-on fee of 200. So the response must carry the
// winner's money, fee fields and seats, and A's hold, derived buyer, currency and times.
func TestAnInsertLoserIsAnsweredFromTheWinnersRow(t *testing.T) {
	db, _ := exchangeAPIDB(t)
	for _, tc := range []struct {
		name   string
		row    storedRow
		seated bool
		code   int
		body   string
	}{
		{name: "seated with fees", row: seatedFeeRow("CHF"), seated: true, code: 201},
		{name: "GA with a NULL fee snapshot", row: legacyGARow("CHF"), code: 201},
		{name: "GA with an empty breakdown", row: emptyBreakdownGARow("CHF"), code: 201},
		{name: "changed terms", row: func() storedRow { r := legacyGARow("CHF"); r.ticketTypeChange = true; return r }(),
			code: 409, body: changedTermsBody},
		// Only the channel differs: the winner's row names a channel and A, a public GA sale,
		// names none. The ticket type, quantity and seat terms match, so only the stored
		// channel that A reads back from the winner's row can refuse it.
		{name: "a channel-only difference", row: func() storedRow {
			r, channel := legacyGARow("CHF"), "box-office"
			r.channel = &channel
			return r
		}(), code: 409, body: changedTermsBody},
		{name: "an undecodable fee snapshot", row: badSnapshotGARow("CHF"), code: 500, body: persistFailureBody},
	} {
		t.Run(tc.name, func(t *testing.T) {
			org, slot, ticketType, aHold := uuid.New(), uuid.New(), uuid.New(), uuid.New()
			key := "insert-loser-" + uuid.NewString()
			id := reservationID(org, key, nil)
			t.Cleanup(func() { _, _ = db.Exec(`DELETE FROM reservations WHERE id=$1`, id) })
			up := newReplayUpstreams(t, org, slot, aHold)
			// One gate per case: it fires once (A2).
			gated, arrived, release := pausingDB(t, "INSERT INTO reservations")
			s := newTestServer(gated, http.DefaultClient, up.catalog.URL, up.inventory.URL, "", "secret")

			answered := make(chan *httptest.ResponseRecorder, 1)
			go func() { answered <- postReserve(s, key, replayReserveBody(org, ticketType, tc.seated)) }()
			select {
			case <-arrived:
			case res := <-answered:
				t.Fatalf("request A answered %d %s before its INSERT", res.Code, res.Body.String())
			case <-time.After(10 * time.Second):
				t.Fatal("request A never reached its INSERT")
			}
			seedReservation(t, db, id, org, slot, ticketType, tc.row)
			release()
			var res *httptest.ResponseRecorder
			select {
			case res = <-answered:
			case <-time.After(10 * time.Second):
				t.Fatal("request A never answered after its INSERT was released")
			}

			catalog, inventory := up.calls()
			if len(catalog) != 2 || len(inventory) != 1 {
				t.Fatalf("Catalog calls %v and Inventory calls %v, want two and one: A must price and hold "+
					"before it loses the INSERT", catalog, inventory)
			}
			var stored int
			if err := db.QueryRow(`SELECT count(*) FROM reservations WHERE id=$1 AND hold_id=$2`, id, tc.row.hold).
				Scan(&stored); err != nil || stored != 1 {
				t.Fatalf("the winner's row count = %d (%v), want 1: A's INSERT must not replace it", stored, err)
			}
			if tc.code != 201 {
				assertErrorReply(t, res, tc.code, tc.body)
				return
			}
			// The buyer A would have written. Recomputed here because A's row never persists; the
			// winner's seeded buyer is random, so a response carrying it fails this comparison.
			buyer := uuid.NewSHA1(uuid.NameSpaceOID, []byte("buyer:"+id.String()))
			assertStoredReply(t, res, expectedReply{reservation: id, hold: aHold, buyer: buyer, currency: "EUR", row: tc.row})
		})
	}
}

// A new reservation stores what it answers, on the CLAIMED quantity. The seated request names one
// seat twice, and Inventory claims two seats, so the buyer pays for two.
func TestANewReservationStoresTheClaimedQuantityAndItsTotal(t *testing.T) {
	db, _ := exchangeAPIDB(t)
	for _, tc := range []struct{ name, terms string }{
		{"GA", `"quantity":2`},
		{"seated", `"seat_identities":["A/1/2","A/1/1","A/1/2"]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			org, slot, ticketType, hold := uuid.New(), uuid.New(), uuid.New(), uuid.New()
			key := "new-reservation-" + uuid.NewString()
			id := reservationID(org, key, nil)
			t.Cleanup(func() { _, _ = db.Exec(`DELETE FROM reservations WHERE id=$1`, id) })
			up := newReplayUpstreams(t, org, slot, hold)
			s := newTestServer(db, http.DefaultClient, up.catalog.URL, up.inventory.URL, "", "secret")

			row := storedRow{hold: hold, buyer: uuid.NewSHA1(uuid.NameSpaceOID, []byte("buyer:"+id.String())), qty: 2, total: 2000, face: 1800, currency: "EUR",
				snapshot: "stored", passedOn: 200, breakdown: `[{"fee_code":"booking","basis":"per_ticket_fixed","incidence":"passed_on","amount":200,"currency":"EUR"}]`}
			if tc.name == "seated" {
				row.seats = replayStoredSeats
			}
			want := expectedReply{reservation: id, hold: hold, buyer: row.buyer, currency: "EUR", row: row}
			body := `{"organizer_id":"` + org.String() + `","ticket_type_id":"` + ticketType.String() + `",` + tc.terms + `}`
			assertStoredReply(t, postReserve(s, key, body), want)

			var quantity, unit, total, face int64
			if err := db.QueryRow(`SELECT quantity,unit_amount,total_amount,face_value_amount FROM reservations WHERE id=$1 AND hold_id=$2 AND slot_id=$3 AND status='held'`,
				id, hold, slot).Scan(&quantity, &unit, &total, &face); err != nil {
				t.Fatal(err)
			}
			if got := [4]int64{quantity, unit, total, face}; got != [4]int64{2, 900, 2000, 1800} {
				t.Errorf("stored quantity, unit, total, face = %v", got)
			}
			// The retry reads that row and gives the same answer.
			assertStoredReply(t, postReserve(s, key, body), want)
		})
	}
}

// A partner's retry carries the channel and the reseller of its credential again. Inventory
// fingerprints the request, so a replay without them is refused as a different one (TKT-246).
func TestAPartnerReplayCarriesItsSellerScope(t *testing.T) {
	db, _ := exchangeAPIDB(t)
	org, slot, ticketType := uuid.New(), uuid.New(), uuid.New()
	scope := &partnerScope{CredentialID: uuid.New(), ResellerID: uuid.New(), OrganizerID: org, ChannelCode: "reseller-acme"}
	key := "partner-replay-" + uuid.NewString()
	id := reservationID(org, key, scope)
	row := legacyGARow("EUR")
	row.channel = &scope.ChannelCode
	seedReservation(t, db, id, org, slot, ticketType, row)
	t.Cleanup(func() { _, _ = db.Exec(`DELETE FROM reservations WHERE id=$1`, id) })
	up := newReplayUpstreams(t, org, slot, row.hold)
	s := newTestServer(db, http.DefaultClient, up.catalog.URL, up.inventory.URL, "", "secret")

	req := httptest.NewRequest(http.MethodPost, "/partners/reservations", strings.NewReader(replayReserveBody(org, ticketType, false)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", key)
	res := httptest.NewRecorder()
	s.reserveWithScope(res, req, scope)

	assertStoredReply(t, res, expectedReply{reservation: id, hold: row.hold, buyer: row.buyer, currency: "EUR", row: row})
	if catalog, inventory := up.calls(); len(catalog) != 0 || len(inventory) != 1 || inventory[0] != "/internal/holds" {
		t.Fatalf("Catalog calls %v, Inventory calls %v, want none and one /internal/holds", catalog, inventory)
	}
	if body := up.inventoryBody(0); body["channel"] != scope.ChannelCode || body["reseller_id"] != scope.ResellerID.String() {
		t.Errorf("the replayed hold names channel %v and reseller %v", body["channel"], body["reseller_id"])
	}
}
