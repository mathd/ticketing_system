//go:build smoke

package store

import (
	"errors"
	"testing"

	"github.com/google/uuid"
)

// The first checkout of a reservation decides its key, its terms and its customer. A replay gets the same order.
func TestClaimCheckoutKeepsTheFirstRequest(t *testing.T) {
	db, ctx := outboxDB(t)
	first := CheckoutRequest{ReservationID: uuid.New(), OrganizerID: uuid.New(), Amount: 2500, Key: "claim-" + uuid.NewString(), Fingerprint: "terms",
		Customer: uuid.NullUUID{UUID: registerForAttribution(t, db, ctx), Valid: true}}
	if _, err := db.ExecContext(ctx, `
		INSERT INTO reservations(id,organizer_id,hold_id,slot_id,ticket_type_id,buyer_id,quantity,unit_amount,total_amount,face_value_amount,currency,status)
		VALUES($1,$2,$3,$4,$5,$6,1,2500,2500,2500,'EUR','held')`, first.ReservationID, first.OrganizerID, uuid.New(), uuid.New(), uuid.New(), uuid.New()); err != nil {
		t.Fatal(err)
	}
	created, err := ClaimCheckout(ctx, db, first)
	if err != nil || !created.Inserted || created.Status != "created" || created.Parked {
		t.Fatalf("first claim = %+v err=%v", created, err)
	}

	guest := first
	guest.Customer = uuid.NullUUID{}
	if replay, err := ClaimCheckout(ctx, db, guest); err != nil || replay.Inserted || replay.OrderID != created.OrderID {
		t.Errorf("replay = %+v err=%v, want the order %s and not inserted", replay, err, created.OrderID)
	}
	if got := attributionOf(t, db, ctx, created.OrderID); got != first.Customer {
		t.Errorf("customer = %v, want %v from the first request", got, first.Customer)
	}

	otherKey, otherTerms := first, first
	otherKey.Key, otherTerms.Fingerprint = "claim-"+uuid.NewString(), "other terms"
	for name, in := range map[string]CheckoutRequest{"another key": otherKey, "other terms": otherTerms} {
		if _, err := ClaimCheckout(ctx, db, in); !errors.Is(err, ErrCheckoutConflict) {
			t.Errorf("%s = %v, want ErrCheckoutConflict", name, err)
		}
	}

	// Recovery decides from a lookup that is true only while nobody else can charge the order.
	lease := func(until string) {
		if _, err := db.ExecContext(ctx, `UPDATE orders SET recovery_claim_id=gen_random_uuid(), recovery_lease_until=now()+$2::interval WHERE id=$1`, created.OrderID, until); err != nil {
			t.Fatal(err)
		}
	}
	lease("1 minute")
	if _, err := ClaimCheckout(ctx, db, first); !errors.Is(err, ErrRecoveryInProgress) {
		t.Errorf("claim under a live recovery lease = %v, want ErrRecoveryInProgress", err)
	}
	lease("-1 minute")
	if _, err := ClaimCheckout(ctx, db, first); err != nil {
		t.Errorf("claim after the lease ended = %v", err)
	}
}
