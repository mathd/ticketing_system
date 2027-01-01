package api

import (
	"bytes"
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	_ "github.com/jackc/pgx/v5/stdlib"
)

const (
	testExchangeTargetKey = "exchange-target:5b0c6f0e-3a51-4d6b-9a8e-0d5c1f7e2a10"
	reservedKeyBody       = `{"code":"reserved_idempotency_key","error":"Idempotency-Key uses a reserved prefix"}`
)

// Two bytes for each é: 116 characters, which the contract allows, and 216 bytes, which the handler does not.
var longExchangeTargetKey = "exchange-target:" + strings.Repeat("é", 100)

// keyUpstreams is a Catalog that prices each request and an Inventory that refuses each hold and keeps its key.
type keyUpstreams struct {
	catalog, inventory *httptest.Server
	mu                 sync.Mutex
	catalogCalls       int
	holdKeys           []string
}

func newKeyUpstreams(t *testing.T, channel *string) *keyUpstreams {
	t.Helper()
	u := &keyUpstreams{}
	u.catalog = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u.mu.Lock()
		u.catalogCalls++
		u.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		if strings.HasSuffix(r.URL.Path, "/fee-resolution") {
			_, _ = w.Write([]byte(emptyFeeResolutionBody(channel)))
			return
		}
		_, _ = w.Write([]byte(resolutionBodyFor(2500, false, channel)))
	}))
	t.Cleanup(u.catalog.Close)
	u.inventory = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u.mu.Lock()
		u.holdKeys = append(u.holdKeys, r.Header.Get("Idempotency-Key"))
		u.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`{"error":"unavailable"}`))
	}))
	t.Cleanup(u.inventory.Close)
	return u
}

func (u *keyUpstreams) seen() (catalog int, holds []string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.catalogCalls, append([]string(nil), u.holdKeys...)
}

// A reservation sends its key to Inventory without a change. A buyer and a partner can compute the key of an exchange
// target, so each reserve route refuses its prefix before it reads anything (TKT-699, ADR-024 §Decision 10).
func TestAReservationCannotUseTheKeyOfAnExchangeTarget(t *testing.T) {
	channel := "reseller-acme"
	scope := &partnerScope{CredentialID: uuid.New(), ResellerID: uuid.New(), OrganizerID: uuid.MustParse(pricingOrg), ChannelCode: channel}
	ga := `{"organizer_id":"` + pricingOrg + `","ticket_type_id":"` + pricingTT + `","quantity":2}`
	seated := `{"organizer_id":"` + pricingOrg + `","ticket_type_id":"` + pricingTT + `","seat_identities":["A/1/1"]}`
	public := func(s *Server, key, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/reservations", bytes.NewBufferString(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Idempotency-Key", key)
		rec := httptest.NewRecorder()
		s.Router(nil, true).ServeHTTP(rec, req)
		return rec
	}
	// The scope is injected, as in reserveAsPartner: the authentication needs a database.
	partner := func(s *Server, key, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/partners/reservations", bytes.NewBufferString(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Idempotency-Key", key)
		rec := httptest.NewRecorder()
		s.partnerReserve(rec, req.WithContext(context.WithValue(req.Context(), partnerScopeKey{}, scope)))
		return rec
	}
	for _, route := range []struct {
		name, body string
		channel    *string
		post       func(*Server, string, string) *httptest.ResponseRecorder
	}{
		{"public_ga", ga, nil, public},
		{"public_seated", seated, nil, public},
		{"partner_ga", ga, &channel, partner},
	} {
		t.Run(route.name, func(t *testing.T) {
			for _, tc := range []struct {
				name, key string
				refused   bool
			}{
				{"exact", testExchangeTargetKey, true},
				{"space", " " + testExchangeTargetKey, true},
				{"tab", "\t" + testExchangeTargetKey, true},
				{"nbsp", "\u00a0" + testExchangeTargetKey, true},
				{"bare_prefix", "exchange-target:", true},
				{"multibyte", longExchangeTargetKey, true},
				{"control_case", "Exchange-Target:x", false},
				{"control_contains", "my-exchange-target:x", false},
			} {
				t.Run(tc.name, func(t *testing.T) {
					up := newKeyUpstreams(t, route.channel)
					res := route.post(newTestServer(nil, http.DefaultClient, up.catalog.URL, up.inventory.URL, "", "secret"), tc.key, route.body)
					body := strings.TrimSpace(res.Body.String())
					catalog, holds := up.seen()
					if !tc.refused {
						if len(holds) != 1 || holds[0] != tc.key {
							t.Errorf("answer %d %s, and inventory got the keys %q; want one hold with %q", res.Code, body, holds, tc.key)
						}
						return
					}
					if res.Code != http.StatusBadRequest || body != reservedKeyBody {
						t.Errorf("answer = %d %s, want 400 %s", res.Code, body, reservedKeyBody)
					}
					if catalog != 0 || len(holds) != 0 {
						t.Errorf("%d call(s) to catalog and %d to inventory, want none", catalog, len(holds))
					}
				})
			}
		})
	}

	// Each read of a closed database fails. So the refusal comes before the read of a stored reservation.
	t.Run("order", func(t *testing.T) {
		t.Run("lookup", func(t *testing.T) {
			db, err := sql.Open("pgx", "postgres://unused.invalid/unused")
			if err != nil {
				t.Fatal(err)
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			s := newTestServer(db, http.DefaultClient, "", "", "", "secret")
			for key, want := range map[string]struct {
				code int
				body string
			}{
				testExchangeTargetKey: {http.StatusBadRequest, reservedKeyBody},
				"normal-key":          {http.StatusInternalServerError, `{"error":"persist reservation"}`},
			} {
				res := public(s, key, ga)
				if body := strings.TrimSpace(res.Body.String()); res.Code != want.code || body != want.body {
					t.Errorf("key %q = %d %s, want %d %s", key, res.Code, body, want.code, want.body)
				}
			}
		})
	})
}
