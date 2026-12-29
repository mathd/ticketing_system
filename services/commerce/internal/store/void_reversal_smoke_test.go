//go:build smoke

package store_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"ticketing/services/commerce/internal/peercred"
	"ticketing/services/commerce/internal/refunds"
	"ticketing/services/commerce/internal/reversal"
	"ticketing/services/commerce/internal/store"
)

// Comped-order voids are retried by the reversal worker (ADR-062, amendment of 2026-12-28).

func bindVoid(t *testing.T, db *sql.DB, ctx context.Context) store.OrderVoid {
	t.Helper()
	c, _ := store.SeedCompletedForTest(t, db, ctx, "void-retry-"+uuid.NewString(), 2, 0)
	v, err := store.BindOrderVoid(ctx, db, store.VoidRequest{OrderID: c.OrderID, OrganizerID: c.OrganizerID, Actor: "staff", Reason: "comp"})
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func claimVoid(t *testing.T, db *sql.DB, ctx context.Context, id uuid.UUID) (store.ClaimedVoid, bool) {
	t.Helper()
	claimed, err := store.ClaimOutstandingVoids(ctx, db, 1000, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range claimed {
		if c.Void.ID == id {
			return c, true
		}
	}
	return store.ClaimedVoid{}, false
}

func setVoid(t *testing.T, db *sql.DB, ctx context.Context, id uuid.UUID, assignments string) {
	t.Helper()
	if _, err := db.ExecContext(ctx, `UPDATE order_voids SET `+assignments+` WHERE id=$1`, id); err != nil {
		t.Fatal(err)
	}
}

// peers answers Access and Inventory, and keeps the order of the calls about one order.
type peers struct {
	order, hold uuid.UUID
	accessDown  bool
	calls       []string
}

func (p *peers) call(_ context.Context, _, url, _ string, in any, _ peercred.Kind) (int, []byte, error) {
	body, _ := json.Marshal(in)
	switch {
	case strings.Contains(url, "/internal/orders/"+p.order.String()+"/refunds"):
		p.calls = append(p.calls, "access "+string(body))
		if p.accessDown {
			return 0, nil, errors.New("connection refused")
		}
	case strings.Contains(url, "/internal/holds/"+p.hold.String()+"/refund-capacity"):
		p.calls = append(p.calls, "inventory "+string(body))
	}
	return http.StatusOK, nil, nil
}

// Access is down when staff void a comped order, and stays down for one pass of the worker. After it returns, the
// worker finishes the void with no client call. The seat never comes back before the tickets are void: that order
// is the one that can oversell (ADR-038 §1).
func TestTheWorkerFinishesAVoidAfterAnAccessOutage(t *testing.T) {
	db, ctx := store.OutboxDBForTest(t)
	c, _ := store.SeedCompletedForTest(t, db, ctx, "void-outage-"+uuid.NewString(), 2, 0)
	p := &peers{order: c.OrderID, accessDown: true}
	if err := db.QueryRowContext(ctx, `SELECT hold_id FROM reservations WHERE id=$1`, c.ReservationID).Scan(&p.hold); err != nil {
		t.Fatal(err)
	}
	unit := refunds.New(db, p.call, nil, "http://payments.test", "http://access.test", "http://inventory.test")
	worker := reversal.New(reversal.RefundQueue(db), reversal.VoidQueue(db), unit, time.Minute, 100, time.Minute, nil)

	out, err := unit.Void(ctx, store.VoidRequest{OrderID: c.OrderID, OrganizerID: c.OrganizerID, Actor: "staff", Reason: "comp"})
	if err != nil || out.Void.TicketsVoided || out.Void.CapacityReturned {
		t.Fatalf("void during the outage = %+v, %v, want both obligations owed", out.Void, err)
	}
	worker.RunOnce(ctx)
	if len(p.calls) != 2 || strings.HasPrefix(p.calls[1], "inventory") {
		t.Fatalf("calls after one pass in the outage = %q, want two Access calls and nothing else", p.calls)
	}

	p.accessDown = false
	setVoid(t, db, ctx, out.Void.ID, `reversal_next_attempt_at=now()`)
	worker.RunOnce(ctx)
	kinds := make([]string, 0, len(p.calls))
	for _, call := range p.calls {
		kind, body, _ := strings.Cut(call, " ")
		kinds = append(kinds, kind)
		if !strings.Contains(body, out.Void.ID.String()) {
			t.Errorf("%s call does not carry the void's id: %s", kind, body)
		}
	}
	if want := []string{"access", "access", "access", "inventory"}; !slices.Equal(kinds, want) {
		t.Errorf("calls = %v, want %v", kinds, want)
	}
	after, _, err := store.LookupOrderVoid(ctx, db, c.OrganizerID, c.OrderID)
	if err != nil || !after.TicketsVoided || !after.CapacityReturned {
		t.Errorf("void after recovery = %+v, %v, want both obligations done", after, err)
	}
	worker.RunOnce(ctx)
	if len(p.calls) != 4 {
		t.Errorf("a finished void was driven again: %q", p.calls)
	}
}

// Each predicate of the claim, with all the others satisfied.
func TestOnlyADueOutstandingVoidIsClaimed(t *testing.T) {
	db, ctx := store.OutboxDBForTest(t)
	cases := []struct {
		name, assignments string
		want              bool
	}{
		{"new", "", true},
		{"tickets void, capacity owed", `tickets_voided_at=now()`, true},
		{"lapsed lease", `reversal_claim_id=gen_random_uuid(),reversal_lease_until=now()-interval '1 second'`, true},
		{"done", `tickets_voided_at=now(),capacity_returned_at=now()`, false},
		{"parked", `reversal_parked_at=now()`, false},
		{"not due", `reversal_next_attempt_at=now()+interval '1 minute'`, false},
		{"leased", `reversal_claim_id=gen_random_uuid(),reversal_lease_until=now()+interval '1 minute'`, false},
	}
	ids := make([]uuid.UUID, len(cases))
	for i, tc := range cases {
		ids[i] = bindVoid(t, db, ctx).ID
		if tc.assignments != "" {
			setVoid(t, db, ctx, ids[i], tc.assignments)
		}
	}
	claimed, err := store.ClaimOutstandingVoids(ctx, db, 1000, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	got := map[uuid.UUID]bool{}
	for _, c := range claimed {
		got[c.Void.ID] = true
	}
	for i, tc := range cases {
		if got[ids[i]] != tc.want {
			t.Errorf("%s: claimed = %t, want %t", tc.name, got[ids[i]], tc.want)
		}
	}
}

// A void whose reservation belongs to another organizer must not take a lease that nothing would release
// (TKT-267).
func TestAVoidOfAnotherOrganizersReservationTakesNoLease(t *testing.T) {
	db, ctx := store.OutboxDBForTest(t)
	v := bindVoid(t, db, ctx)
	setVoid(t, db, ctx, v.ID, `organizer_id=gen_random_uuid()`)
	if _, ok := claimVoid(t, db, ctx, v.ID); ok {
		t.Error("the void was claimed")
	}
	var leased bool
	if err := db.QueryRowContext(ctx, `SELECT reversal_claim_id IS NOT NULL FROM order_voids WHERE id=$1`, v.ID).Scan(&leased); err != nil || leased {
		t.Errorf("leased = %t, %v, want no lease", leased, err)
	}
}

// The claim carries what DriveVoid needs. Without the hold the capacity return does nothing.
func TestAClaimedVoidIsTheVoidThatWasBound(t *testing.T) {
	db, ctx := store.OutboxDBForTest(t)
	v := bindVoid(t, db, ctx)
	got, ok := claimVoid(t, db, ctx, v.ID)
	if !ok || got.Void != v || v.HoldID == uuid.Nil {
		t.Errorf("claimed %+v (found %t), want %+v", got.Void, ok, v)
	}
	if _, again := claimVoid(t, db, ctx, v.ID); again {
		t.Error("a second worker claimed a leased void")
	}
}

// The statements serve two tables, so each case also proves that they change only the void. The refund here has the
// same organizer and the same id, which only a mix-up of the tables could reach.
func TestVoidClaimWritesChangeOnlyTheClaimedVoid(t *testing.T) {
	type write func(db store.OutboxDB, ctx context.Context, org, id, claim uuid.UUID) error
	writes := map[string]write{
		"release": func(db store.OutboxDB, ctx context.Context, org, id, claim uuid.UUID) error {
			return store.ReleaseVoidClaim(ctx, db, org, id, claim, false, false, true, "ticket voiding outstanding")
		},
		"finish": func(db store.OutboxDB, ctx context.Context, org, id, claim uuid.UUID) error {
			return store.FinishVoidClaim(ctx, db, org, id, claim)
		},
		"abandon": func(db store.OutboxDB, ctx context.Context, org, id, claim uuid.UUID) error {
			return store.AbandonVoidClaim(ctx, db, org, id, claim)
		},
	}
	for name, write := range writes {
		t.Run(name, func(t *testing.T) {
			db, ctx := store.OutboxDBForTest(t)
			v := bindVoid(t, db, ctx)
			c, ok := claimVoid(t, db, ctx, v.ID)
			if !ok {
				t.Fatal("the void was not claimed")
			}
			refund := refundWaitingForTickets(t, db, ctx, v.OrderID, 3)
			if _, err := db.ExecContext(ctx, `UPDATE order_refunds SET id=$2,reversal_claim_id=$3,reversal_lease_until=now()+interval '1 minute' WHERE id=$1`, refund, v.ID, c.ClaimID); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _, _ = db.Exec(`DELETE FROM order_refunds WHERE id=$1`, v.ID) })
			leased := func() (held bool) {
				if err := db.QueryRowContext(ctx, `SELECT reversal_claim_id IS NOT NULL FROM order_voids WHERE id=$1`, v.ID).Scan(&held); err != nil {
					t.Fatal(err)
				}
				return
			}
			for what, args := range map[string][2]uuid.UUID{"a stale claim": {v.OrganizerID, uuid.New()}, "another organizer": {uuid.New(), c.ClaimID}} {
				if err := write(db, ctx, args[0], v.ID, args[1]); err != nil {
					t.Fatal(err)
				}
				if !leased() {
					t.Errorf("%s released the lease", what)
				}
			}
			if err := write(db, ctx, v.OrganizerID, v.ID, c.ClaimID); err != nil {
				t.Fatal(err)
			}
			if leased() {
				t.Error("the owner's write did not release the lease")
			}
			if got := readReversal(t, db, ctx, v.ID); !got.held || got.attempts != 3 {
				t.Errorf("the refund with the same id changed: %+v", got)
			}
		})
	}
}

// A void that is refused on every attempt parks after its budget and is then visible in the gauge.
func TestARefusedVoidParksAndIsCounted(t *testing.T) {
	db, ctx := store.OutboxDBForTest(t)
	before, err := store.ReadReversalBacklog(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	v := bindVoid(t, db, ctx)
	setVoid(t, db, ctx, v.ID, `created_at=now()-interval '20 years'`)
	owed, err := store.ReadReversalBacklog(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	if owed.Outstanding != before.Outstanding+1 || owed.Parked != before.Parked || owed.OldestAgeSeconds < 600_000_000 {
		t.Errorf("backlog with the new void = %+v, before = %+v, want one more outstanding, 20 years old", owed, before)
	}
	for attempt := 1; attempt <= store.MaxReversalAttempts; attempt++ {
		c, ok := claimVoid(t, db, ctx, v.ID)
		if !ok {
			t.Fatalf("attempt %d: the void was not claimed", attempt)
		}
		if err := store.ReleaseVoidClaim(ctx, db, v.OrganizerID, v.ID, c.ClaimID, false, false, true, "ticket voiding outstanding"); err != nil {
			t.Fatal(err)
		}
		setVoid(t, db, ctx, v.ID, `reversal_next_attempt_at=now()`)
	}
	if _, ok := claimVoid(t, db, ctx, v.ID); ok {
		t.Error("a parked void was claimed")
	}
	parked, err := store.ReadReversalBacklog(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	if parked.Outstanding != before.Outstanding+1 || parked.Parked != before.Parked+1 {
		t.Errorf("backlog = %+v, before = %+v, want one more outstanding and one more parked", parked, before)
	}
	if err := store.MarkVoidTicketsVoided(ctx, db, v.OrganizerID, v.ID); err != nil {
		t.Fatal(err)
	}
	if err := store.MarkVoidCapacityReturned(ctx, db, v.OrganizerID, v.ID); err != nil {
		t.Fatal(err)
	}
	if after, err := store.ReadReversalBacklog(ctx, db); err != nil || after.Outstanding != before.Outstanding || after.Parked != before.Parked {
		t.Errorf("backlog after the void is done = %+v, %v, want %+v", after, err, before)
	}
}

// The three queues have one rule: any number of failed calls keeps the row, and after the budget the first refusal parks
// it. The outage here has more attempts than the budget.
func TestAnOutageNeverParksAReversal(t *testing.T) {
	db, ctx := store.OutboxDBForTest(t)
	queues := map[string]struct {
		table   string
		seed    func(t *testing.T) (org, id uuid.UUID)
		release func(org, id, claim uuid.UUID, refused bool) error
	}{
		"refund": {"order_refunds", func(t *testing.T) (uuid.UUID, uuid.UUID) {
			c, _ := store.SeedCompletedForTest(t, db, ctx, "outage-"+uuid.NewString(), 2, 1250)
			return c.OrganizerID, refundWaitingForTickets(t, db, ctx, c.OrderID, 0)
		}, func(org, id, claim uuid.UUID, refused bool) error {
			return store.ReleaseReversalClaim(ctx, db, org, id, claim, false, false, refused, "ticket voiding outstanding")
		}},
		"void": {"order_voids", func(t *testing.T) (uuid.UUID, uuid.UUID) {
			v := bindVoid(t, db, ctx)
			return v.OrganizerID, v.ID
		}, func(org, id, claim uuid.UUID, refused bool) error {
			return store.ReleaseVoidClaim(ctx, db, org, id, claim, false, false, refused, "ticket voiding outstanding")
		}},
		"exchange": {"order_exchanges", func(t *testing.T) (uuid.UUID, uuid.UUID) {
			return store.SeedSwitchedExchangeForTest(t, db, ctx)
		}, func(org, id, claim uuid.UUID, refused bool) error {
			return store.ReleaseExchangeReversalClaim(ctx, db, org, id, claim, true, false, refused, "capacity return outstanding")
		}},
	}
	for name, q := range queues {
		t.Run(name, func(t *testing.T) {
			org, id := q.seed(t)
			attempt := func(refused bool) (attempts int, parked, wait bool) {
				claim := uuid.New()
				if _, err := db.ExecContext(ctx, `UPDATE `+q.table+` SET reversal_claim_id=$3,reversal_lease_until=now()+interval '1 minute' WHERE organizer_id=$1 AND id=$2`, org, id, claim); err != nil {
					t.Fatal(err)
				}
				if err := q.release(org, id, claim, refused); err != nil {
					t.Fatal(err)
				}
				if err := db.QueryRowContext(ctx, `SELECT reversal_attempts,reversal_parked_at IS NOT NULL,reversal_next_attempt_at BETWEEN now() AND now()+interval '5 minutes' FROM `+q.table+` WHERE organizer_id=$1 AND id=$2`, org, id).
					Scan(&attempts, &parked, &wait); err != nil {
					t.Fatal(err)
				}
				return
			}
			for i := 1; i <= store.MaxReversalAttempts+3; i++ {
				if attempts, parked, wait := attempt(false); attempts != i || parked || !wait {
					t.Fatalf("failed call %d: attempts=%d parked=%t next within 5 minutes=%t, want %d, false, true", i, attempts, parked, wait, i)
				}
			}
			if _, parked, _ := attempt(true); !parked {
				t.Error("a refusal after the budget did not park the row")
			}
		})
	}
}
