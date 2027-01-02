package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
)

// The key of an exchange target has a prefix that only the service credential can use (TKT-699, ADR-024 §Decision 10).

const (
	testExchangeTargetKey = "exchange-target:5b0c6f0e-3a51-4d6b-9a8e-0d5c1f7e2a10"
	reservedKeyBody       = `{"code":"reserved_idempotency_key","error":"Idempotency-Key uses a reserved prefix"}`
)

// Two bytes for each é: 116 characters, which the contract allows, and 216 bytes, which the handlers do not.
var longExchangeTargetKey = "exchange-target:" + strings.Repeat("é", 100)

// publicHoldRoute is one route that takes a hold without a credential, with a body that it accepts.
type publicHoldRoute struct {
	name, path string
	body       func(org, slot uuid.UUID) map[string]any
}

var publicHoldRoutes = []publicHoldRoute{
	{"ga", "/holds", func(org, slot uuid.UUID) map[string]any {
		return map[string]any{"organizer_id": org, "slot_id": slot, "quantity": 2,
			"ticket_type_id": ttypeUUID, "unit_amount": 4500, "currency": "EUR"}
	}},
	{"seats", "/holds/seats", func(org, slot uuid.UUID) map[string]any {
		return map[string]any{"organizer_id": org, "slot_id": slot, "seat_identities": []string{"A/1/1", "A/1/2"},
			"ticket_type_id": ttypeUUID, "unit_amount": 4500, "currency": "EUR"}
	}},
	{"best_available", "/holds/seats/best-available", func(org, slot uuid.UUID) map[string]any {
		return map[string]any{"organizer_id": org, "slot_id": slot, "seat_count": 2,
			"ticket_type_id": ttypeUUID, "unit_amount": 4500, "currency": "EUR"}
	}},
}

// postHold sends one hold. An empty credential sends no header.
func postHold(t *testing.T, h http.Handler, path, key, credential string, body map[string]any) (int, string) {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", key)
	if credential != "" {
		req.Header.Set("X-Internal-Token", credential)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec.Code, strings.TrimSpace(rec.Body.String())
}

// Each POST route outside /internal/ can create or replay a claim with the key of the caller. A new one must be in the
// table above, and it must refuse the prefix. The server has no store, so a route that does not refuse panics there.
func TestEveryPublicHoldRouteIsWrapped(t *testing.T) {
	r := chi.NewRouter()
	server(t).registerRoutes(r)
	var served []string
	if err := chi.Walk(r, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		if method == http.MethodPost && !strings.HasPrefix(route, "/internal/") {
			served = append(served, route)
		}
		return nil
	}); err != nil {
		t.Fatalf("walk router: %v", err)
	}
	var listed []string
	for _, route := range publicHoldRoutes {
		listed = append(listed, route.path)
	}
	slices.Sort(served)
	slices.Sort(listed)
	if !slices.Equal(served, listed) {
		t.Errorf("public POST routes = %v, and the table has %v", served, listed)
	}
	for _, route := range publicHoldRoutes {
		t.Run(route.name, func(t *testing.T) {
			defer func() {
				if p := recover(); p != nil {
					t.Errorf("%s reached the store with the key of an exchange target: %v", route.path, p)
				}
			}()
			for _, key := range []string{testExchangeTargetKey, longExchangeTargetKey} {
				code, body := postHold(t, server(t).Router(nil, true), route.path, key, "", route.body(uuid.New(), uuid.New()))
				if code != http.StatusBadRequest || body != reservedKeyBody {
					t.Errorf("%s with key %q = %d %s, want 400 %s", route.path, key, code, body, reservedKeyBody)
				}
			}
		})
	}
}
