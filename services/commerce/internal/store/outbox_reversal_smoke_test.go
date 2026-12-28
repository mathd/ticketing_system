//go:build smoke

package store_test

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/google/uuid"

	"ticketing/services/commerce/internal/store"
)

// A refund can complete before its order's tickets exist, because the event that issues them is still owed.
// Access then answers "not yet" until the reversal has no attempts left. The late event issues the tickets, so
// its publication must start the reversal again, or a refunded buyer keeps valid tickets (ADR-016, amendment
// of 2026-12-28).

type reversalState struct {
	attempts     int
	parked, due  bool
	voided, held bool
}

// refundWaitingForTickets is a completed refund of the order whose reversal has this many attempts, and is
// parked when they are used up.
func refundWaitingForTickets(t *testing.T, db *sql.DB, ctx context.Context, order uuid.UUID, attempts int) uuid.UUID {
	t.Helper()
	id := uuid.New()
	if _, err := db.ExecContext(ctx, `
		INSERT INTO order_refunds(organizer_id,id,order_id,idempotency_key,request_fingerprint,quantity,unit_amount,amount,currency,actor,reason,status,completed_at,payment_fact_id,
			reversal_attempts,reversal_parked_at,reversal_next_attempt_at)
		SELECT r.organizer_id,$2::uuid,o.id,$2::uuid::text,'fingerprint',r.quantity,1250,2500,'EUR','staff','outage','completed',now(),$3,
			$4::int,CASE WHEN $4::int>=$5::int THEN now() END,now()+interval '4 minutes'
		FROM orders o JOIN reservations r ON r.id=o.reservation_id WHERE o.id=$1`, order, id, uuid.New(), attempts, store.MaxReversalAttempts); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = db.Exec(`DELETE FROM order_refunds WHERE id=$1`, id) })
	return id
}

func readReversal(t *testing.T, db *sql.DB, ctx context.Context, refund uuid.UUID) reversalState {
	t.Helper()
	var s reversalState
	if err := db.QueryRowContext(ctx, `SELECT reversal_attempts,reversal_parked_at IS NOT NULL,reversal_next_attempt_at<=now(),tickets_voided_at IS NOT NULL,reversal_claim_id IS NOT NULL
		FROM order_refunds WHERE id=$1`, refund).Scan(&s.attempts, &s.parked, &s.due, &s.voided, &s.held); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestPublishingALateEventReopensItsRefundReversals(t *testing.T) {
	publishers := map[string]func(*testing.T, *sql.DB, context.Context, uuid.UUID){
		"drainer": func(t *testing.T, db *sql.DB, ctx context.Context, order uuid.UUID) {
			drain(t, db, ctx, &scriptedBroker{}, order)
		},
		"checkout replay": func(t *testing.T, db *sql.DB, ctx context.Context, order uuid.UUID) {
			if err := store.MarkPublishedByOrder(ctx, db, order); err != nil {
				t.Fatal(err)
			}
		},
	}
	for name, publish := range publishers {
		t.Run(name, func(t *testing.T) {
			db, ctx := store.OutboxDBForTest(t)
			order, _, _ := owe(t, db, ctx, "late-event-"+uuid.NewString())
			other, _, _ := owe(t, db, ctx, "late-event-other-"+uuid.NewString())
			parked := refundWaitingForTickets(t, db, ctx, order, store.MaxReversalAttempts)
			almost := refundWaitingForTickets(t, db, ctx, order, store.MaxReversalAttempts-1)
			voided := refundWaitingForTickets(t, db, ctx, order, store.MaxReversalAttempts)
			pending := refundWaitingForTickets(t, db, ctx, order, 3)
			foreign := refundWaitingForTickets(t, db, ctx, other, store.MaxReversalAttempts)
			if _, err := db.ExecContext(ctx, `UPDATE order_refunds SET tickets_voided_at=now() WHERE id=$1`, voided); err != nil {
				t.Fatal(err)
			}
			if _, err := db.ExecContext(ctx, `UPDATE order_refunds SET status='pending',completed_at=NULL,payment_fact_id=NULL WHERE id=$1`, pending); err != nil {
				t.Fatal(err)
			}
			unchanged := map[string]uuid.UUID{"tickets already void": voided, "money not returned": pending, "another order": foreign}
			before := map[string]reversalState{}
			for what, id := range unchanged {
				before[what] = readReversal(t, db, ctx, id)
			}

			publish(t, db, ctx, order)

			for what, id := range map[string]uuid.UUID{"parked": parked, "one attempt left": almost} {
				if got := readReversal(t, db, ctx, id); got != (reversalState{due: true}) {
					t.Errorf("%s reversal = %+v, want due now with a new budget", what, got)
				}
			}
			for what, id := range unchanged {
				if got := readReversal(t, db, ctx, id); got != before[what] {
					t.Errorf("reversal with %s = %+v, want no change of %+v", what, got, before[what])
				}
			}
			claimed, err := store.ClaimOutstandingReversals(ctx, db, 1000, time.Minute)
			if err != nil {
				t.Fatal(err)
			}
			got := map[uuid.UUID]bool{}
			for _, c := range claimed {
				got[c.Refund.ID] = true
			}
			if !got[parked] || !got[almost] || got[foreign] {
				t.Errorf("the reversal worker claims parked=%t almost=%t foreign=%t, want true, true, false", got[parked], got[almost], got[foreign])
			}
		})
	}
}

// A publish that a drainer no longer owns retires no event, so it must not change a reversal.
func TestALostClaimReopensNoReversal(t *testing.T) {
	db, ctx := store.OutboxDBForTest(t)
	order, event, _ := owe(t, db, ctx, "late-event-lost-claim")
	refund := refundWaitingForTickets(t, db, ctx, order, store.MaxReversalAttempts)
	before := readReversal(t, db, ctx, refund)
	if retired, err := store.MarkPublished(ctx, db, event, uuid.New()); err != nil || retired {
		t.Fatalf("retired = %t, %v, want a lost claim", retired, err)
	}
	if got := readReversal(t, db, ctx, refund); got != before {
		t.Errorf("reversal = %+v, want no change of %+v", got, before)
	}
}

// The same for a comped-order void. A void has no other column that says that it is complete, so the only
// condition is that its tickets are not void yet.
func TestPublishingALateEventReopensItsVoid(t *testing.T) {
	db, ctx := store.OutboxDBForTest(t)
	parkedVoid := func(key string, voided bool) (order, void uuid.UUID) {
		order, _, _ = owe(t, db, ctx, key+uuid.NewString())
		void = uuid.New()
		if _, err := db.ExecContext(ctx, `
			INSERT INTO order_voids(organizer_id,id,order_id,request_fingerprint,quantity,actor,reason,
				reversal_attempts,reversal_parked_at,reversal_next_attempt_at,tickets_voided_at)
			SELECT r.organizer_id,$2,o.id,'fingerprint',r.quantity,'staff','outage',$3,now(),now()+interval '4 minutes',CASE WHEN $4 THEN now() END
			FROM orders o JOIN reservations r ON r.id=o.reservation_id WHERE o.id=$1`, order, void, store.MaxReversalAttempts, voided); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _, _ = db.Exec(`DELETE FROM order_voids WHERE id=$1`, void) })
		return order, void
	}
	parked := func(void uuid.UUID) (attempts int, isParked, due bool) {
		if err := db.QueryRowContext(ctx, `SELECT reversal_attempts,reversal_parked_at IS NOT NULL,reversal_next_attempt_at<=now() FROM order_voids WHERE id=$1`, void).
			Scan(&attempts, &isParked, &due); err != nil {
			t.Fatal(err)
		}
		return
	}
	order, waiting := parkedVoid("late-void", false)
	orderDone, ticketsVoid := parkedVoid("late-void-done", true)
	_, foreign := parkedVoid("late-void-other", false)

	for _, id := range []uuid.UUID{order, orderDone} {
		if err := store.MarkPublishedByOrder(ctx, db, id); err != nil {
			t.Fatal(err)
		}
	}
	if attempts, isParked, due := parked(waiting); attempts != 0 || isParked || !due {
		t.Errorf("void that waits for tickets: attempts=%d parked=%t due=%t, want 0, false, true", attempts, isParked, due)
	}
	for what, id := range map[string]uuid.UUID{"tickets already void": ticketsVoid, "another order": foreign} {
		if attempts, isParked, due := parked(id); attempts != store.MaxReversalAttempts || !isParked || due {
			t.Errorf("void with %s: attempts=%d parked=%t due=%t, want no change", what, attempts, isParked, due)
		}
	}
}
