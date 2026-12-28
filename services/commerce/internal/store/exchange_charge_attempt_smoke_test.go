//go:build smoke

package store

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
)

// Each refusal of one attempt starts the next one once, however many requests saw it.
func TestAdvanceExchangeChargeStartsOneAttemptForOneRefusal(t *testing.T) {
	db, ctx := outboxDB(t)
	c, ex := seedWedged(t, db, ctx, "advance-charge")
	withBasis(t, db, ctx, c, ex, 1000)

	var wg sync.WaitGroup
	for range 6 {
		wg.Go(func() {
			if got, err := AdvanceExchangeCharge(ctx, db, c.OrganizerID, ex.ID, 0); got != 1 || err != nil {
				t.Errorf("attempt after the refusal of 0 = %d, %v, want 1", got, err)
			}
		})
	}
	wg.Wait()
	if got, err := AdvanceExchangeCharge(ctx, db, c.OrganizerID, ex.ID, 1); got != 2 || err != nil {
		t.Errorf("attempt after the refusal of 1 = %d, %v, want 2", got, err)
	}
	// A late request that still has the first refusal gets the current attempt.
	if got, err := AdvanceExchangeCharge(ctx, db, c.OrganizerID, ex.ID, 0); got != 2 || err != nil {
		t.Errorf("late refusal of 0 = %d, %v, want 2", got, err)
	}
	if got, err := AdvanceExchangeCharge(ctx, db, uuid.New(), ex.ID, 2); !errors.Is(err, ErrExchangeUnwound) {
		t.Errorf("another organizer = %d, %v, want ErrExchangeUnwound", got, err)
	}
	if err := UnwindWedgedExchange(ctx, db, c.OrganizerID, ex.ID, "closed", false); err != nil {
		t.Fatal(err)
	}
	if got, err := AdvanceExchangeCharge(ctx, db, c.OrganizerID, ex.ID, 2); !errors.Is(err, ErrExchangeUnwound) {
		t.Errorf("an unwound exchange = %d, %v, want ErrExchangeUnwound", got, err)
	}
}

// The key of an unwound exchange cannot bring it back, at the first read and under the order lock of the bind.
func TestAnUnwoundExchangeIsNotBoundAgain(t *testing.T) {
	db, ctx := outboxDB(t)
	c, ex := seedWedged(t, db, ctx, "unwound-again")
	request := exchangeRequest(c, "unwound-again", ex.TargetTicketTypeID)
	if ExchangeID(c.OrganizerID, request.IdempotencyKey) != ex.ID {
		t.Fatal("the request does not name the seeded exchange, so this test proves nothing")
	}
	if err := UnwindWedgedExchange(ctx, db, c.OrganizerID, ex.ID, "closed", false); err != nil {
		t.Fatal(err)
	}
	if _, found, err := LookupExchangeFor(ctx, db, request); found || !errors.Is(err, ErrExchangeUnwound) {
		t.Errorf("lookup: found %t, err %v, want ErrExchangeUnwound", found, err)
	}
	if _, err := BindOrderExchange(ctx, db, request); !errors.Is(err, ErrExchangeUnwound) {
		t.Errorf("bind: %v, want ErrExchangeUnwound", err)
	}
	if n := exchangeRowCount(t, db, ctx, c.OrderID); n != 0 {
		t.Errorf("%d exchange rows, want 0", n)
	}
	request.IdempotencyKey = "after-the-unwind"
	if _, err := BindOrderExchange(ctx, db, request); err != nil {
		t.Errorf("a new key: %v", err)
	}
}

// The attempt of a settled exchange names the charge that has the money, so nothing may change it.
func TestAdvanceExchangeChargeRefusesASettledExchange(t *testing.T) {
	db, ctx := outboxDB(t)
	c, ex := seedWedged(t, db, ctx, "advance-settled")
	withBasis(t, db, ctx, c, ex, 1000)
	replacement := uuid.New()
	seedReplacementOrder(t, db, ctx, c, replacement)
	if err := CompleteExchangeSettlement(ctx, db, c.OrganizerID, ex.ID, replacement); err != nil {
		t.Fatal(err)
	}
	if got, err := AdvanceExchangeCharge(ctx, db, c.OrganizerID, ex.ID, 0); err == nil {
		t.Errorf("attempt = %d without an error", got)
	}
	var attempt int32
	if err := db.QueryRowContext(ctx, `SELECT charge_attempt FROM order_exchanges WHERE id=$1`, ex.ID).Scan(&attempt); err != nil || attempt != 0 {
		t.Errorf("stored attempt = %d (%v), want 0", attempt, err)
	}
}

// The rollback of 0034 stops while a second attempt exists, in either table.
func TestTheChargeAttemptRollbackStopsWhileAnAttemptExists(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	db, provider := schemaDB(t, ctx)
	if _, err := provider.UpTo(ctx, 34); err != nil {
		t.Fatal(err)
	}
	c, ex := seedWedged(t, db, ctx, "rollback-0034")
	withBasis(t, db, ctx, c, ex, 1000)
	refuse := func(where string) {
		t.Helper()
		if _, err := provider.Down(ctx); err == nil || !strings.Contains(err.Error(), "0034 is irreversible") {
			t.Fatalf("%s: rollback error = %v, want the 0034 refusal", where, err)
		}
	}
	if _, err := AdvanceExchangeCharge(ctx, db, c.OrganizerID, ex.ID, 0); err != nil {
		t.Fatal(err)
	}
	refuse("an exchange with a second attempt")
	if err := UnwindWedgedExchange(ctx, db, c.OrganizerID, ex.ID, "closed", false); err != nil {
		t.Fatal(err)
	}
	refuse("the record of an unwind with a second attempt")
	if _, err := db.ExecContext(ctx, `DELETE FROM order_exchange_unwinds`); err != nil {
		t.Fatal(err)
	}
	if _, err := provider.Down(ctx); err != nil {
		t.Fatalf("rollback without a second attempt: %v", err)
	}
}
