//go:build smoke

package api

import (
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	commercestore "ticketing/services/commerce/internal/store"
)

// peerRequest is one request that reached a peer: its route with each UUID replaced by {id}, and
// the X-Internal-Token it carried. "no header" is different from an empty value.
type peerRequest struct{ route, credential string }

const noCredentialHeader = "no header"

var uuidInPath = regexp.MustCompile(`[0-9a-f]{8}-[0-9a-f-]{27}`)

// TKT-589. All four peers are under one host, and every base URL starts with the payments URL. A
// rule that reads the credential from the URL sends the payments token everywhere here, so only
// a credential named at the call site gives these headers. The Server comes from New, as in
// cmd/commerce.
func TestEachPeerCallSendsTheCredentialOfItsCallSite(t *testing.T) {
	db, ctx := exchangeAPIDB(t)

	var mu sync.Mutex
	var seen []peerRequest
	var chargeStatus int
	peers := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		credential := noCredentialHeader
		if v, sent := r.Header["X-Internal-Token"]; sent {
			credential = strings.Join(v, ",")
		}
		seen = append(seen, peerRequest{r.Method + " " + uuidInPath.ReplaceAllString(r.URL.Path, "{id}"), credential})

		status, body := http.StatusOK, `{}`
		switch path := r.URL.Path; {
		case strings.HasSuffix(path, "/price-resolution"):
			body = resolutionBody(2500, false)
		case strings.HasSuffix(path, "/fee-resolution"):
			body = emptyFeeResolutionBody(nil)
		case strings.HasSuffix(path, "/holds"), strings.HasSuffix(path, "/holds/seats"):
			status, body = http.StatusConflict, `{"error":"insufficient capacity"}`
		case strings.HasSuffix(path, "/internal/charges"):
			status, body = chargeStatus, `{"status":"captured"}`
		case strings.HasSuffix(path, "/internal/psp/partial-refund"):
			body = `{"status":"refunded","fact_id":"` + uuid.NewString() + `"}`
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(peers.Close)

	s := New(ServerConfig{
		DB: db, Client: &http.Client{Timeout: 5 * time.Second},
		PaymentsURL:   peers.URL + "/payments",
		InventoryURL:  peers.URL + "/payments-inventory",
		CatalogURL:    peers.URL + "/payments-catalog",
		AccessURL:     peers.URL + "/payments-access",
		InternalToken: internalTok, PaymentsToken: wiringPaymentsTok,
		StaffWriteToken: staffTok, OrganizerAssertions: testOrgVerifier(t),
	})
	handler := s.Router(nil, true)

	reserve := func(t *testing.T, selection string) {
		req := httptest.NewRequest(http.MethodPost, "/reservations", strings.NewReader(
			`{"organizer_id":"`+pricingOrg+`","ticket_type_id":"`+pricingTT+`",`+selection+`}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Idempotency-Key", "peer-credential-"+uuid.NewString())
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusConflict {
			t.Fatalf("reserve = %d %s, want inventory's 409", rec.Code, rec.Body.String())
		}
	}
	checkout := func(t *testing.T, charge, want int) {
		mu.Lock()
		chargeStatus = charge
		mu.Unlock()
		call := tokenRefusalRoutes()[0].prepare(t, db, ctx)
		if rec := call.post(handler, "peer-credential-"+uuid.NewString()); rec.Code != want {
			t.Fatalf("checkout = %d %s, want %d", rec.Code, rec.Body.String(), want)
		}
	}

	const (
		pay       = "POST /payments/internal/"
		inventory = "POST /payments-inventory/"
		catalog   = "GET /payments-catalog/internal/ticket-types/{id}/"
	)
	resolutions := []peerRequest{{catalog + "price-resolution", internalTok}, {catalog + "fee-resolution", internalTok}}
	for _, tc := range []struct {
		name  string
		drive func(t *testing.T)
		want  []peerRequest
	}{
		{"general admission reserve", func(t *testing.T) { reserve(t, `"quantity":2`) },
			append(slices.Clone(resolutions), peerRequest{inventory + "holds", noCredentialHeader})},
		{"seated reserve", func(t *testing.T) { reserve(t, `"seat_identities":["A/1/1"]`) },
			append(slices.Clone(resolutions), peerRequest{inventory + "holds/seats", noCredentialHeader})},
		{"paid checkout", func(t *testing.T) { checkout(t, http.StatusOK, http.StatusOK) }, []peerRequest{
			{pay + "facts", wiringPaymentsTok},
			{inventory + "internal/holds/{id}/finalize", internalTok},
			{pay + "charges", wiringPaymentsTok},
			{inventory + "internal/holds/{id}/confirm", internalTok},
			{pay + "facts", wiringPaymentsTok},
		}},
		{"declined checkout", func(t *testing.T) { checkout(t, http.StatusPaymentRequired, http.StatusPaymentRequired) }, []peerRequest{
			{pay + "facts", wiringPaymentsTok},
			{inventory + "internal/holds/{id}/finalize", internalTok},
			{pay + "charges", wiringPaymentsTok},
			{inventory + "internal/holds/{id}/release", internalTok},
			{pay + "facts", wiringPaymentsTok},
		}},
		{"refund with reversal", func(t *testing.T) {
			f := seedExchangeSource(t, db, ctx, "peer-credential-"+uuid.NewString(), 2, 1000)
			t.Cleanup(func() { _, _ = db.Exec(`DELETE FROM order_refunds WHERE organizer_id=$1`, f.organizer) })
			if code, body := staffRefund(t, s, f.organizer, f.order, "peer-credential"); code != http.StatusOK {
				t.Fatalf("refund = %d %v, want 200", code, body)
			}
		}, []peerRequest{
			{pay + "psp/partial-refund", wiringPaymentsTok},
			{pay + "facts", wiringPaymentsTok},
			{"POST /payments-access/internal/orders/{id}/refunds", internalTok},
			{inventory + "internal/holds/{id}/refund-capacity", internalTok},
		}},
		// No exchange row exists, so only the local marker write fails, after the call under test.
		{"exchange capacity return", func(*testing.T) {
			s.Exchanges().DriveExchange(ctx, commercestore.ExchangeSwitch{
				ID: uuid.New(), OrganizerID: uuid.New(), SourceHoldID: uuid.New(), Quantity: 1, TicketsExchanged: true})
		}, []peerRequest{{inventory + "internal/holds/{id}/refund-capacity", internalTok}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mu.Lock()
			seen = nil
			mu.Unlock()
			tc.drive(t)
			mu.Lock()
			got := slices.Clone(seen)
			mu.Unlock()
			if !slices.Equal(got, tc.want) {
				t.Errorf("peer requests:\n got %q\nwant %q", got, tc.want)
			}
		})
	}
}
