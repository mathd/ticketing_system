//go:build smoke

package api

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/google/uuid"

	"ticketing/services/inventory/internal/store"
)

// holdRows counts the claims and their history in the schema of one test.
type holdRows struct{ claims, history int }

func countHoldRows(t *testing.T, db *sql.DB) holdRows {
	t.Helper()
	var n holdRows
	if err := db.QueryRow(`SELECT (SELECT count(*) FROM claims), (SELECT count(*) FROM claim_history)`).Scan(&n.claims, &n.history); err != nil {
		t.Fatal(err)
	}
	return n
}

// claimRow is a whole claim as text, so that each changed column is visible.
func claimRow(t *testing.T, db *sql.DB, id string) string {
	t.Helper()
	var row string
	if err := db.QueryRow(`SELECT row_to_json(c)::text FROM claims c WHERE id=$1`, id).Scan(&row); err != nil {
		t.Fatalf("read claim %s: %v", id, err)
	}
	return row
}

func holdIDOf(t *testing.T, body string) string {
	t.Helper()
	var out struct {
		ID string `json:"hold_id"`
	}
	if err := json.Unmarshal([]byte(body), &out); err != nil || out.ID == "" {
		t.Fatalf("no hold id in %s (%v)", body, err)
	}
	return out.ID
}

// An exchange target and a public hold with the same key and terms are one claim. A buyer can compute that key, so a
// public route must refuse it, or the unwind of the exchange frees the seats of somebody else (TKT-699, TKT-728 R3:P1).
func TestAPublicHoldCannotUseTheClaimOfAnExchange(t *testing.T) {
	router := func(st *store.Postgres) http.Handler {
		return New(st, internalTok, &recordingPinner{}).Router(nil, true)
	}
	ga := publicHoldRoutes[0]
	gaStack := func(t *testing.T) (http.Handler, *sql.DB, uuid.UUID, uuid.UUID) {
		t.Helper()
		st, db, org, slot := soldOutAPIStoreDB(t, 100)
		return router(st), db, org, slot
	}
	// refused asserts the exact answer and that nothing was written.
	refused := func(t *testing.T, h http.Handler, db *sql.DB, path, key string, body map[string]any) {
		t.Helper()
		before := countHoldRows(t, db)
		if code, out := postHold(t, h, path, key, "", body); code != http.StatusBadRequest || out != reservedKeyBody {
			t.Errorf("%s with key %q = %d %s, want 400 %s", path, key, code, out, reservedKeyBody)
		}
		if after := countHoldRows(t, db); after != before {
			t.Errorf("%s with key %q changed the rows from %+v to %+v", path, key, before, after)
		}
	}
	// accepted is the positive control: the same pool and body, and another key.
	accepted := func(t *testing.T, h http.Handler, db *sql.DB, path, key string, body map[string]any) {
		t.Helper()
		before := countHoldRows(t, db)
		if code, out := postHold(t, h, path, key, "", body); code != http.StatusCreated {
			t.Errorf("%s with key %q = %d %s, want 201", path, key, code, out)
		}
		after := countHoldRows(t, db)
		if after.claims-before.claims != 1 || after.history-before.history != 1 {
			t.Errorf("%s with key %q changed the rows from %+v to %+v, want one more of each", path, key, before, after)
		}
	}

	t.Run("route", func(t *testing.T) {
		stacks := map[string]func(*testing.T) (*store.Postgres, *sql.DB, uuid.UUID, uuid.UUID){
			"ga":    func(t *testing.T) (*store.Postgres, *sql.DB, uuid.UUID, uuid.UUID) { return soldOutAPIStoreDB(t, 100) },
			"seats": seatAPIStoreDB,
			"best_available": func(t *testing.T) (*store.Postgres, *sql.DB, uuid.UUID, uuid.UUID) {
				st, db, org, slot, _ := bestAvailableAPIStoreDB(t, 10)
				return st, db, org, slot
			},
		}
		for _, route := range publicHoldRoutes {
			t.Run(route.name, func(t *testing.T) {
				st, db, org, slot := stacks[route.name](t)
				h, body := router(st), route.body(org, slot)
				refused(t, h, db, route.path, testExchangeTargetKey, body)
				accepted(t, h, db, route.path, "normal-"+uuid.NewString(), body)
			})
		}
	})

	t.Run("spelling", func(t *testing.T) {
		for name, key := range map[string]string{
			"space": " " + testExchangeTargetKey, "tab": "\t" + testExchangeTargetKey,
			"nbsp": "\u00a0" + testExchangeTargetKey, "bare_prefix": "exchange-target:",
		} {
			t.Run(name, func(t *testing.T) {
				h, db, org, slot := gaStack(t)
				refused(t, h, db, ga.path, key, ga.body(org, slot))
			})
		}
	})
	t.Run("control", func(t *testing.T) {
		for name, key := range map[string]string{"case": "Exchange-Target:x", "contains": "my-exchange-target:x"} {
			t.Run(name, func(t *testing.T) {
				h, db, org, slot := gaStack(t)
				accepted(t, h, db, ga.path, key, ga.body(org, slot))
			})
		}
	})

	t.Run("replay", func(t *testing.T) {
		h, db, org, slot := gaStack(t)
		code, out := postHold(t, h, "/internal/holds", testExchangeTargetKey, internalTok, ga.body(org, slot))
		if code != http.StatusCreated {
			t.Fatalf("the target of the exchange = %d %s, want 201", code, out)
		}
		target := holdIDOf(t, out)
		before := claimRow(t, db, target)
		refused(t, h, db, ga.path, testExchangeTargetKey, ga.body(org, slot))
		if after := claimRow(t, db, target); after != before {
			t.Errorf("the claim of the exchange changed from %s to %s", before, after)
		}
		// The answer says nothing about a claim: it is equal for another organizer and for a key without a claim.
		refused(t, h, db, ga.path, testExchangeTargetKey, ga.body(uuid.New(), slot))
		refused(t, h, db, ga.path, "exchange-target:"+uuid.NewString(), ga.body(org, slot))
	})

	t.Run("internal", func(t *testing.T) {
		t.Run("replay", func(t *testing.T) {
			h, db, org, slot := gaStack(t)
			for _, reseller := range []string{"", resellerUUID} {
				body := ga.body(org, slot)
				if reseller != "" {
					body["reseller_id"] = reseller
				}
				before := countHoldRows(t, db)
				first, created := postHold(t, h, "/internal/holds", testExchangeTargetKey, internalTok, body)
				again, replayed := postHold(t, h, "/internal/holds", testExchangeTargetKey, internalTok, body)
				if first != http.StatusCreated || again != http.StatusOK {
					t.Fatalf("reseller %q: %d %s, then %d %s; want 201 and 200", reseller, first, created, again, replayed)
				}
				if a, b := holdIDOf(t, created), holdIDOf(t, replayed); a != b {
					t.Errorf("reseller %q: the replay has hold %s, want %s", reseller, b, a)
				}
				if after := countHoldRows(t, db); after.claims-before.claims != 1 || after.history-before.history != 1 {
					t.Errorf("reseller %q: rows from %+v to %+v, want one more of each", reseller, before, after)
				}
			}
		})
		t.Run("no_credential", func(t *testing.T) {
			h, db, org, slot := gaStack(t)
			body, before := ga.body(org, slot), countHoldRows(t, db)
			if code, out := postHold(t, h, "/internal/holds", testExchangeTargetKey, "", body); code != http.StatusUnauthorized {
				t.Errorf("without the credential = %d %s, want 401", code, out)
			}
			if after := countHoldRows(t, db); after != before {
				t.Errorf("the refusal changed the rows from %+v to %+v", before, after)
			}
			if code, out := postHold(t, h, "/internal/holds", testExchangeTargetKey, internalTok, body); code != http.StatusCreated {
				t.Errorf("the same body with the credential = %d %s, want 201", code, out)
			}
		})
	})

	// The staff routes do not refuse the prefix, because their keys have their own namespace (migration 0019).
	t.Run("staff", func(t *testing.T) {
		h, db, org, slot := gaStack(t)
		code, out := postHold(t, h, "/internal/holds", testExchangeTargetKey, internalTok, ga.body(org, slot))
		if code != http.StatusCreated {
			t.Fatalf("the target of the exchange = %d %s, want 201", code, out)
		}
		target := holdIDOf(t, out)
		if code, out = postHold(t, h, "/internal/operational-holds", testExchangeTargetKey, internalTok, map[string]any{
			"organizer_id": org, "slot_id": slot, "quantity": 2, "purpose": "house", "label": "front row",
			"actor": "staff:amy", "reason": "hold back"}); code != http.StatusCreated {
			t.Fatalf("staff hold = %d %s, want 201", code, out)
		}
		if staff := holdIDOf(t, out); staff == target {
			t.Errorf("the staff hold and the target are one claim %s", target)
		}
		if n := countHoldRows(t, db).claims; n != 2 {
			t.Errorf("%d claims, want 2", n)
		}
	})
}
