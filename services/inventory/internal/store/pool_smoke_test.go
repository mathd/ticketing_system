//go:build smoke

package store

import (
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
)

// Every writer that takes a slot id from its caller also takes the organizer, and lockPool compares them. Without that,
// one organizer could sell or change another one's capacity.
func TestNoWriterReachesAPoolOfAnotherOrganizer(t *testing.T) {
	ctx, st, db := storeForTest(t, time.Minute)
	_, open := provisioned(t, ctx, st, 10)
	_, seated, _ := provisionedSeated(t, ctx, st, 10)
	stranger := uuid.New()
	for name, write := range map[string]func() error{
		"public hold": func() error {
			_, _, err := st.CreateHold(ctx, stranger, open, uuid.New(), 1, 100, "EUR", "", "k1")
			return err
		},
		"named seats": func() error {
			_, err := st.CreateSeatHold(ctx, stranger, seated, uuid.New(), []string{"A/1/1"}, 100, "EUR", "k2")
			return err
		},
		"best available": func() error {
			_, err := st.CreateBestAvailableSeatHold(ctx, stranger, seated, uuid.New(), 1, 100, "EUR", "k3")
			return err
		},
		"operational hold": func() error {
			_, _, err := st.PlaceOperationalHold(ctx, stranger, open, 1, "house", "x", "staff", "r", "k4")
			return err
		},
		"group reservation": func() error {
			_, _, err := st.PlaceGroupReservation(ctx, stranger, open, 1, "agency", time.Now().Add(time.Hour), "", "staff", "r", "k5")
			return err
		},
		"capacity": func() error {
			_, _, err := st.AdjustCapacity(ctx, stranger, open, 5, "staff", "r", "k6")
			return err
		},
		"allocations": func() error {
			_, err := st.ReplaceChannelAllocations(ctx, stranger, open, []ChannelAllocation{{Channel: "web", Cap: 1}}, nil)
			return err
		},
	} {
		if err := write(); !errors.Is(err, ErrNotFound) {
			t.Errorf("%s in another organizer's pool = %v, want ErrNotFound", name, err)
		}
	}
	var changed int
	if err := db.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM claims)+(SELECT count(*) FROM channel_allocations)+(SELECT count(*) FROM claim_history)
		+(SELECT count(*) FROM inventory_pools WHERE capacity<>10 OR target_capacity IS NOT NULL OR allocation_revision<>0)`).Scan(&changed); err != nil || changed != 0 {
		t.Errorf("%d row(s) changed, err=%v", changed, err)
	}
}

// The channel's cap does not replace the pool's limit, also for a group reservation.
func TestAChannelReservationNeedsHeadroomInThePool(t *testing.T) {
	ctx, st, _ := storeForTest(t, time.Minute)
	org, slot := provisioned(t, ctx, st, 10)
	mustReplace(t, ctx, st, org, slot, []ChannelAllocation{{Channel: "agency", Cap: 6}})
	if _, _, err := st.PlaceOperationalHold(ctx, org, slot, 8, "house", "x", "staff", "r", "op"); err != nil {
		t.Fatal(err)
	}
	place := func(quantity int32, key string) error {
		_, _, err := st.PlaceGroupReservation(ctx, org, slot, quantity, "agency", time.Now().Add(time.Hour), "agency", "staff", "r", key)
		return err
	}
	if err := place(3, "three"); !errors.Is(err, ErrUnavailable) {
		t.Errorf("3 places with 2 left in the pool = %v, want ErrUnavailable", err)
	}
	if err := place(2, "two"); err != nil {
		t.Errorf("2 places with 2 left in the pool = %v", err)
	}
}

// While a cut drains, the stored capacity is still higher than the organizer asked for.
func TestAllocationsAreLimitedByAPendingCut(t *testing.T) {
	ctx, st, _ := storeForTest(t, time.Minute)
	org, slot := provisioned(t, ctx, st, 10)
	if _, _, err := st.PlaceOperationalHold(ctx, org, slot, 8, "house", "x", "staff", "r", "op"); err != nil {
		t.Fatal(err)
	}
	if adj, _, err := st.AdjustCapacity(ctx, org, slot, 5, "staff", "r", "cut"); err != nil || adj.Capacity != 8 || adj.TargetCapacity == nil || *adj.TargetCapacity != 5 {
		t.Fatalf("the cut must stay pending at 8 with the target 5: %+v err=%v", adj, err)
	}
	if _, err := st.ReplaceChannelAllocations(ctx, org, slot, []ChannelAllocation{{Channel: "web", Cap: 6}}, nil); err == nil {
		t.Error("an allocation of 6 was accepted while the capacity is cut to 5")
	}
	if _, err := st.ReplaceChannelAllocations(ctx, org, slot, []ChannelAllocation{{Channel: "web", Cap: 5}}, nil); err != nil {
		t.Errorf("an allocation of 5 = %v", err)
	}
}

// The index is the real protection of a seat. A writer that does not take the pool lock must still answer "taken".
func TestASeatThatAnotherClaimTookIsTakenAndNotAServerError(t *testing.T) {
	ctx, st, db := storeForTest(t, time.Minute)
	org, slot, _ := provisionedSeated(t, ctx, st, 10)
	hold := func(seat, key string) SeatHold {
		h, err := st.CreateSeatHold(ctx, org, slot, uuid.New(), []string{seat}, 100, "EUR", key)
		if err != nil {
			t.Fatal(err)
		}
		return h
	}
	hold("A/1/1", "one")
	two := hold("A/1/2", "two")
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if err = insertSeats(ctx, tx, two.Claim.ID, slot, []string{"A/1/1"}); !errors.Is(err, ErrSeatTaken) {
		t.Errorf("insert of a held seat = %v, want ErrSeatTaken", err)
	}
}
