//go:build smoke

package store

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/google/uuid"
)

// RefuseOperation resolves an operation only when nothing but this first attempt can have happened
// under its key (TKT-661). Each guard row satisfies the other predicates, so only its own can refuse
// it. The real BindOperation and the real re-lease write the lease, so "first attempt" also turns red
// when the default lease and the predicate no longer use the same 30 seconds.
func TestRefuseOperation(t *testing.T) {
	db, ctx := journalDB(t)
	j := New(db, fullRing(t))
	exec := func(t *testing.T, query string, args ...any) {
		t.Helper()
		res, err := db.ExecContext(ctx, query, args...)
		if err != nil {
			t.Fatal(err)
		}
		if n, _ := res.RowsAffected(); n != 1 {
			t.Fatalf("the fixture changed %d rows, want 1: %s", n, query)
		}
	}

	for _, tc := range []struct {
		name       string
		prepare    func(t *testing.T, org uuid.UUID, key string, f Fact)
		refused    bool
		err        string
		wantStatus string
		wantFacts  int
	}{
		{name: "first attempt", refused: true, wantStatus: "invalid_instrument", wantFacts: 1},
		{name: "already declined", wantStatus: "declined", prepare: func(t *testing.T, org uuid.UUID, key string, _ Fact) {
			exec(t, `UPDATE payment_operations SET status='declined',fact_id=$3 WHERE organizer_id=$1 AND idempotency_key=$2`, org, key, uuid.New())
		}},
		{name: "provider state recorded", wantStatus: "NULL", prepare: func(t *testing.T, org uuid.UUID, key string, _ Fact) {
			if ok, err := j.RecordProviderState(ctx, org, key, ProviderResult{State: "authorized", AuthorizedAmount: 5600}); !ok || err != nil {
				t.Fatalf("record provider state = %v, %v", ok, err)
			}
		}},
		{name: "second attempt", wantStatus: "NULL", prepare: func(t *testing.T, org uuid.UUID, key string, f Fact) {
			// Both columns move, so the equality still holds until the real re-lease breaks it.
			exec(t, `UPDATE payment_operations SET occurred_at=occurred_at-interval '1 hour',lease_until=lease_until-interval '1 hour' WHERE organizer_id=$1 AND idempotency_key=$2`, org, key)
			bindRefusal(t, j, ctx, org, key, f)
		}},
		{name: "append refused", wantStatus: "NULL", err: "fact id reused with different content", prepare: func(t *testing.T, _ uuid.UUID, _ string, f Fact) {
			other := f
			other.Type = "payment.declined"
			if _, _, err := j.Append(ctx, other); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			org, key := uuid.New(), "refuse-operation"
			f := fact(org)
			f.Type, f.Amount = "payment.invalid_instrument", 5600
			// Two first attempts that satisfy every predicate and that this refusal does not name.
			otherOrg, otherKey := uuid.New(), "refuse-operation-2"
			t.Cleanup(func() {
				_, _ = db.Exec(`DELETE FROM payment_operations WHERE organizer_id IN ($1,$2)`, org, otherOrg)
			})
			bindRefusal(t, j, ctx, otherOrg, key, f)
			bindRefusal(t, j, ctx, org, otherKey, f)
			bindRefusal(t, j, ctx, org, key, f)
			if tc.prepare != nil {
				tc.prepare(t, org, key, f)
			}

			refused, err := j.RefuseOperation(ctx, org, key, f)
			if got := errText(err); got != tc.err {
				t.Errorf("error = %q, want %q", got, tc.err)
			}
			if refused != tc.refused {
				t.Errorf("refused = %v, want %v", refused, tc.refused)
			}
			status, factID := operationResult(t, db, ctx, org, key)
			if status != tc.wantStatus {
				t.Errorf("operation status = %s, want %s", status, tc.wantStatus)
			}
			if tc.refused && factID != f.ID {
				t.Errorf("operation fact = %s, want %s", factID, f.ID)
			}
			var facts int
			if err := db.QueryRowContext(ctx, `SELECT count(*) FROM journal_entries WHERE organizer_id=$1 AND fact_type='payment.invalid_instrument'`, org).Scan(&facts); err != nil {
				t.Fatal(err)
			}
			if facts != tc.wantFacts {
				t.Errorf("facts = %d, want %d", facts, tc.wantFacts)
			}
			if status, _ := operationResult(t, db, ctx, otherOrg, key); status != "NULL" {
				t.Errorf("the operation of another organizer = %s, want NULL", status)
			}
			if status, _ := operationResult(t, db, ctx, org, otherKey); status != "NULL" {
				t.Errorf("the operation under another key = %s, want NULL", status)
			}
		})
	}
}

// A status call marks its own operation only: the same key of another organizer, and another key of
// the same organizer, are first attempts whose refusal still counts.
func TestMarkStatusAttemptChangesOnlyItsOperation(t *testing.T) {
	db, ctx := journalDB(t)
	j := New(db, fullRing(t))
	org, otherOrg := uuid.New(), uuid.New()
	const key, otherKey = "mark", "mark-2"
	t.Cleanup(func() {
		_, _ = db.Exec(`DELETE FROM payment_operations WHERE organizer_id IN ($1,$2)`, org, otherOrg)
	})
	for _, op := range []struct {
		org uuid.UUID
		key string
	}{{org, key}, {otherOrg, key}, {org, otherKey}} {
		bindRefusal(t, j, ctx, op.org, op.key, fact(op.org))
	}
	if marked, err := j.MarkStatusAttempt(ctx, org, key); !marked || err != nil {
		t.Fatalf("mark = %v, %v, want true", marked, err)
	}
	const first = 30 * time.Second
	if got := leaseLength(t, db, ctx, org, key); got != first-time.Microsecond {
		t.Errorf("lease = %s, want %s", got, first-time.Microsecond)
	}
	if got := leaseLength(t, db, ctx, otherOrg, key); got != first {
		t.Errorf("the lease of another organizer = %s, want %s", got, first)
	}
	if got := leaseLength(t, db, ctx, org, otherKey); got != first {
		t.Errorf("the lease under another key = %s, want %s", got, first)
	}
}

// No number of status calls brings the first lease value back, so no refusal is recorded after one.
func TestAMarkActsOnce(t *testing.T) {
	db, ctx := journalDB(t)
	j := New(db, fullRing(t))
	const first = 30 * time.Second
	for _, tc := range []struct {
		name         string
		lease, after time.Duration
	}{
		{"first lease", first, first - time.Microsecond},
		{"lease above the first value", first + time.Microsecond, first + time.Microsecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			org, key := uuid.New(), "mark-once"
			f := fact(org)
			f.Type, f.Amount = "payment.invalid_instrument", 5600
			t.Cleanup(func() { _, _ = db.Exec(`DELETE FROM payment_operations WHERE organizer_id=$1`, org) })
			bindRefusal(t, j, ctx, org, key, f)
			if _, err := db.ExecContext(ctx, `UPDATE payment_operations SET lease_until=occurred_at+$2*interval '1 microsecond' WHERE organizer_id=$1`, org, tc.lease.Microseconds()); err != nil {
				t.Fatal(err)
			}
			for call := 1; call <= 2; call++ {
				if marked, err := j.MarkStatusAttempt(ctx, org, key); !marked || err != nil {
					t.Errorf("mark %d = %v, %v, want true", call, marked, err)
				}
				if got := leaseLength(t, db, ctx, org, key); got != tc.after {
					t.Errorf("lease after mark %d = %s, want %s", call, got, tc.after)
				}
				if refused, err := j.RefuseOperation(ctx, org, key, f); refused || err != nil {
					t.Errorf("RefuseOperation after mark %d = %v, %v, want false", call, refused, err)
				}
			}
		})
	}
}

// leaseLength is the exact distance from occurred_at to lease_until, which RefuseOperation reads.
func leaseLength(t *testing.T, db *sql.DB, ctx context.Context, org uuid.UUID, key string) time.Duration {
	t.Helper()
	var occurredAt, leaseUntil time.Time
	if err := db.QueryRowContext(ctx, `SELECT occurred_at,lease_until FROM payment_operations WHERE organizer_id=$1 AND idempotency_key=$2`, org, key).Scan(&occurredAt, &leaseUntil); err != nil {
		t.Fatal(err)
	}
	return leaseUntil.Sub(occurredAt)
}

func bindRefusal(t *testing.T, j *Journal, ctx context.Context, org uuid.UUID, key string, f Fact) {
	t.Helper()
	if _, _, _, _, resolved, err := j.BindOperation(ctx, org, key, "fingerprint", OperationRequest{
		OrderID: uuid.MustParse(f.Payload["order_id"]), BuyerID: f.BuyerID, Amount: f.Amount, Currency: f.Currency, PaymentMethodRef: "tok",
	}); err != nil || resolved {
		t.Fatalf("bind = resolved %v, %v", resolved, err)
	}
}

func operationResult(t *testing.T, db *sql.DB, ctx context.Context, org uuid.UUID, key string) (string, uuid.UUID) {
	t.Helper()
	var status string
	var factID uuid.NullUUID
	if err := db.QueryRowContext(ctx, `SELECT COALESCE(status,'NULL'),fact_id FROM payment_operations WHERE organizer_id=$1 AND idempotency_key=$2`, org, key).Scan(&status, &factID); err != nil {
		t.Fatal(err)
	}
	return status, factID.UUID
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
