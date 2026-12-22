//go:build smoke

package store

import (
	"context"
	"database/sql"
	"testing"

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
			t.Cleanup(func() {
				_, _ = db.Exec(`DELETE FROM payment_operations WHERE organizer_id=$1 OR idempotency_key=$2`, org, key)
			})
			// Two first attempts that satisfy every predicate and that this refusal does not name.
			otherOrg, otherKey := uuid.New(), "refuse-operation-2"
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

func bindRefusal(t *testing.T, j *Journal, ctx context.Context, org uuid.UUID, key string, f Fact) {
	t.Helper()
	if _, _, _, resolved, err := j.BindOperation(ctx, org, key, "fingerprint", OperationRequest{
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
