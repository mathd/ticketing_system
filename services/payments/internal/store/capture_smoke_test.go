//go:build smoke

package store

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

// CompleteCapture (ADR-048 §3f): which operations may become a capture, and what the database then holds.
// The API tests cover the two callers.

type boundCharge struct {
	org uuid.UUID
	key string
	req OperationRequest
}

// bindCharge binds a charge of 5600 as the charge path does, with its plan.
func bindCharge(t *testing.T, db *sql.DB, ctx context.Context, j *Journal) boundCharge {
	t.Helper()
	plan := balancedEntries(5000, 600, 400)
	c := boundCharge{org: uuid.New(), key: "capture-" + uuid.NewString(), req: OperationRequest{OrderID: uuid.New(), BuyerID: uuid.New(),
		Amount: 5600, Currency: "EUR", PaymentMethodRef: "tok", SettlementDigest: PlanDigest(plan), SettlementPlan: plan}}
	c.bind(t, ctx, j)
	t.Cleanup(func() { _, _ = db.Exec(`DELETE FROM payment_operations WHERE organizer_id=$1`, c.org) })
	return c
}

func (c boundCharge) bind(t *testing.T, ctx context.Context, j *Journal) {
	t.Helper()
	if _, _, _, _, resolved, err := j.BindOperation(ctx, c.org, c.key, "fingerprint", c.req); err != nil || resolved {
		t.Fatalf("bind = resolved %t, %v", resolved, err)
	}
}

func (c boundCharge) exec(t *testing.T, db *sql.DB, ctx context.Context, set string, args ...any) {
	t.Helper()
	res, err := db.ExecContext(ctx, `UPDATE payment_operations SET `+set+` WHERE organizer_id=$1 AND idempotency_key=$2`, append([]any{c.org, c.key}, args...)...)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		t.Fatalf("updated %d operations (%v), want 1", n, err)
	}
}

func (c boundCharge) row(t *testing.T, db *sql.DB, ctx context.Context) string {
	t.Helper()
	var row string
	if err := db.QueryRowContext(ctx, `SELECT to_jsonb(o)::text FROM payment_operations o WHERE organizer_id=$1 AND idempotency_key=$2`, c.org, c.key).Scan(&row); err != nil {
		t.Fatal(err)
	}
	return row
}

// record is the number of facts and ledger lines of the organizer, and the sum of the lines.
func (c boundCharge) record(t *testing.T, db *sql.DB, ctx context.Context) (facts, lines int, sum int64) {
	t.Helper()
	if err := db.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM journal_entries WHERE organizer_id=$1),
		(SELECT count(*) FROM settlement_entries WHERE organizer_id=$1),(SELECT COALESCE(sum(amount),0) FROM settlement_entries WHERE organizer_id=$1)`, c.org).
		Scan(&facts, &lines, &sum); err != nil {
		t.Fatal(err)
	}
	return facts, lines, sum
}

func (c boundCharge) assertRecord(t *testing.T, db *sql.DB, ctx context.Context, facts, lines int, sum int64) {
	t.Helper()
	if f, l, s := c.record(t, db, ctx); f != facts || l != lines || s != sum {
		t.Errorf("record = %d facts and %d lines of %d, want %d facts and %d lines of %d", f, l, s, facts, lines, sum)
	}
}

func proven() ProviderResult {
	amount := int64(5600)
	return ProviderResult{PaymentRef: "pi_test", ChargeRef: "ch_test", State: "captured", AuthorizedAmount: amount, CapturedAmount: amount,
		ConfirmedCapturedAmount: &amount, ConfirmedCurrency: "EUR"}
}

func TestCompleteCaptureWritesTheWholeRecordOnce(t *testing.T) {
	db, ctx := journalDB(t)
	j := New(db, fullRing(t))
	c := bindCharge(t, db, ctx, j)

	first, replay, err := j.CompleteCapture(ctx, c.org, c.key, proven())
	if err != nil || replay {
		t.Fatalf("first call: replay=%t err=%v, want a new record", replay, err)
	}
	op, _, err := j.LookupOperation(ctx, c.org, c.key)
	if err != nil {
		t.Fatal(err)
	}
	if op.Status != "captured" || op.FactID != first.ID || op.ProviderState != "captured" || op.ProviderPaymentRef != "pi_test" ||
		op.ProviderChargeRef != "ch_test" || op.AuthorizedAmount != 5600 || op.CapturedAmount != 5600 ||
		op.ConfirmedCapturedAmount == nil || *op.ConfirmedCapturedAmount != 5600 || op.ConfirmedCurrency != "EUR" {
		t.Errorf("operation = %+v, want the captured 5600 EUR with its references", op)
	}
	if !first.OccurredAt.Equal(op.OccurredAt) {
		t.Errorf("fact time = %v, want the time of the operation %v", first.OccurredAt, op.OccurredAt)
	}

	before := c.row(t, db, ctx)
	second, replay, err := j.CompleteCapture(ctx, c.org, c.key, ProviderResult{})
	if err != nil || !replay || second.Sequence != first.Sequence || second.ID != first.ID {
		t.Errorf("second call = sequence %d replay %t err %v, want a replay of sequence %d", second.Sequence, replay, err, first.Sequence)
	}
	if after := c.row(t, db, ctx); after != before {
		t.Errorf("the second call changed the operation: %s", after)
	}
	c.assertRecord(t, db, ctx, 2, 3, 5600)
	if err := j.Verify(ctx); err != nil {
		t.Errorf("journal: %v", err)
	}
}

// Each case passes every other check, so only its own guard can refuse.
func TestCompleteCaptureRefusesAnOperationThatIsNotAnOpenCharge(t *testing.T) {
	for _, tc := range []struct {
		name string
		set  string
		args []any
		want error
	}{
		{"another result", "status='declined',fact_id=$3", []any{uuid.New()}, ErrOperationNotCompleted},
		{"a declined state", "provider_state='declined'", nil, ErrOperationNotCompleted},
		{"a timeout state", "provider_state='timeout'", nil, ErrOperationNotCompleted},
		{"a voided state", "provider_state='voided'", nil, ErrOperationNotCompleted},
		{"no plan", "settlement_plan=NULL", nil, ErrNoSettlementPlan},
		{"no order", "order_id=NULL", nil, ErrNoSettlementPlan},
		{"no buyer", "buyer_id=NULL", nil, ErrNoSettlementPlan},
		{"no amount", "request_amount=NULL", nil, ErrNoSettlementPlan},
		{"no currency", "request_currency=NULL", nil, ErrNoSettlementPlan},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, ctx := journalDB(t)
			j := New(db, fullRing(t))
			c := bindCharge(t, db, ctx, j)
			c.exec(t, db, ctx, tc.set, tc.args...)
			before := c.row(t, db, ctx)

			if _, _, err := j.CompleteCapture(ctx, c.org, c.key, proven()); !errors.Is(err, tc.want) {
				t.Errorf("error = %v, want %v", err, tc.want)
			}
			if after := c.row(t, db, ctx); after != before {
				t.Errorf("operation = %s, want no change of %s", after, before)
			}
			c.assertRecord(t, db, ctx, 0, 0, 0)
		})
	}

	t.Run("no operation", func(t *testing.T) {
		db, ctx := journalDB(t)
		if _, _, err := New(db, fullRing(t)).CompleteCapture(ctx, uuid.New(), "missing", proven()); !errors.Is(err, ErrOperationNotCompleted) {
			t.Errorf("error = %v, want %v", err, ErrOperationNotCompleted)
		}
	})
}

// A hold that is later captured, and a capture whose evidence an earlier status call stored, are complete
// records too. A stored reference stays when the later answer has none.
func TestCompleteCaptureAcceptsEarlierEvidence(t *testing.T) {
	for _, state := range []string{"authorized", "captured"} {
		t.Run(state, func(t *testing.T) {
			db, ctx := journalDB(t)
			j := New(db, fullRing(t))
			c := bindCharge(t, db, ctx, j)
			evidence := proven()
			evidence.State = state
			if ok, err := j.RecordProviderState(ctx, c.org, c.key, evidence); err != nil || !ok {
				t.Fatalf("record %s: %t, %v", state, ok, err)
			}
			if _, _, err := j.CompleteCapture(ctx, c.org, c.key, ProviderResult{State: "captured"}); err != nil {
				t.Fatal(err)
			}
			op, _, err := j.LookupOperation(ctx, c.org, c.key)
			if err != nil || op.Status != "captured" || op.ProviderPaymentRef != "pi_test" || op.ProviderChargeRef != "ch_test" ||
				op.ConfirmedCapturedAmount == nil || op.ConfirmedCurrency != "EUR" {
				t.Errorf("operation = %+v (%v), want a capture that keeps its references and confirmation", op, err)
			}
			c.assertRecord(t, db, ctx, 2, 3, 5600)
		})
	}
}

// An older build committed the facts, then stopped before it resolved the operation, which has no plan. The
// money is in the journal, so the operation resolves, and the report never lists it.
func TestCompleteCaptureResolvesAnOperationThatIsAlreadyJournaled(t *testing.T) {
	db, ctx := journalDB(t)
	j := New(db, fullRing(t))
	c := bindCharge(t, db, ctx, j)
	op, _, err := j.LookupOperation(ctx, c.org, c.key)
	if err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct {
		kind string
		plan []SettlementEntry
	}{{"payment.authorized", nil}, {"payment.captured", c.req.SettlementPlan}} {
		if _, _, err := j.AppendWithSettlement(ctx, Fact{ID: paymentFactID(c.org, c.key, step.kind), OrganizerID: c.org, Type: step.kind, OccurredAt: op.OccurredAt,
			BuyerID: c.req.BuyerID, Amount: 5600, Currency: "EUR", Payload: map[string]string{"order_id": c.req.OrderID.String()}}, step.plan); err != nil {
			t.Fatal(err)
		}
	}
	c.exec(t, db, ctx, "settlement_plan=NULL,provider_state='captured',captured_amount=5600")
	if listed := c.listed(t, db, ctx); len(listed) != 0 {
		t.Errorf("report = %+v, want no journaled capture", listed)
	}

	if _, replay, err := j.CompleteCapture(ctx, c.org, c.key, proven()); err != nil || !replay {
		t.Errorf("replay = %t, err = %v, want a replay", replay, err)
	}
	if status, factID := operationResult(t, db, ctx, c.org, c.key); status != "captured" || factID != paymentFactID(c.org, c.key, "payment.captured") {
		t.Errorf("operation = %s with fact %s, want the capture", status, factID)
	}
	c.assertRecord(t, db, ctx, 2, 3, 5600)
}

func (c boundCharge) listed(t *testing.T, db *sql.DB, ctx context.Context) []UnjournaledCapture {
	t.Helper()
	all, err := ListUnjournaledCaptures(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	return slices.DeleteFunc(all, func(u UnjournaledCapture) bool { return u.OrganizerID != c.org })
}

// After a rollback, an older build stores the evidence of a capture and ignores the plan. The row then has all
// that the record needs. The report offers the repair only when no part is missing or different.
func TestTheReportOffersARepairOnlyForACompleteRow(t *testing.T) {
	for _, tc := range []struct {
		name string
		set  string
		want bool
	}{
		{"complete", "provider_state='captured'", true},
		{"no plan", "settlement_plan=NULL", false},
		{"no confirmation", "confirmed_captured_amount=NULL,confirmed_currency=NULL", false},
		{"another confirmed amount", "confirmed_captured_amount=5599", false},
		{"another confirmed currency", "confirmed_currency='USD'", false},
		{"another state", "provider_state='voided'", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, ctx := journalDB(t)
			j := New(db, fullRing(t))
			c := bindCharge(t, db, ctx, j)
			if ok, err := j.RecordProviderState(ctx, c.org, c.key, proven()); err != nil || !ok {
				t.Fatalf("record the evidence as an older build does: %t, %v", ok, err)
			}
			c.exec(t, db, ctx, tc.set)
			listed := c.listed(t, db, ctx)
			if len(listed) != 1 || listed[0].Repairable != tc.want {
				t.Fatalf("report = %+v, want one line with repairable = %t", listed, tc.want)
			}
			if !tc.want {
				return
			}
			if _, _, err := j.CompleteCapture(ctx, c.org, c.key, ProviderResult{}); err != nil {
				t.Fatal(err)
			}
			c.assertRecord(t, db, ctx, 2, 3, 5600)
			if listed := c.listed(t, db, ctx); len(listed) != 0 {
				t.Errorf("report after the repair = %+v, want none", listed)
			}
		})
	}
}

// Two resolutions of one operation at the same time write one record.
func TestConcurrentCapturesWriteOneRecord(t *testing.T) {
	db, ctx := journalDB(t)
	j := New(db, fullRing(t))
	c := bindCharge(t, db, ctx, j)
	const callers = 8
	start, results := make(chan struct{}), make(chan error, callers)
	replays := make(chan bool, callers)
	for range callers {
		go func() {
			<-start
			_, replay, err := j.CompleteCapture(ctx, c.org, c.key, proven())
			replays <- replay
			results <- err
		}()
	}
	close(start)
	written := 0
	for range callers {
		if err := <-results; err != nil {
			t.Errorf("capture: %v", err)
		}
		if !<-replays {
			written++
		}
	}
	if written != 1 {
		t.Errorf("new records = %d, want 1", written)
	}
	c.assertRecord(t, db, ctx, 2, 3, 5600)
}

// A row from before migration 0002 has none of the request columns. A repeated charge fills them and the
// plan, and the fingerprint proves that they are the ones of the first request.
func TestARepeatedChargeFillsAnOldRow(t *testing.T) {
	db, ctx := journalDB(t)
	j := New(db, fullRing(t))
	c := bindCharge(t, db, ctx, j)
	c.exec(t, db, ctx, "order_id=NULL,buyer_id=NULL,request_amount=NULL,request_currency=NULL,settlement_digest=NULL,settlement_plan=NULL,lease_until=now()-interval '1 second'")
	c.bind(t, ctx, j)
	if _, _, err := j.CompleteCapture(ctx, c.org, c.key, proven()); err != nil {
		t.Fatal(err)
	}
	c.assertRecord(t, db, ctx, 2, 3, 5600)
}

// 0009 gives an existing operation no plan. Its Down refuses while an open operation has one, also when that
// bind commits while the Down waits, because only the plan can settle the operation. A resolved one is free.
func TestMigration0009(t *testing.T) {
	db, ctx := migrationDB(t, migration0008Env)
	if err := migrateUpTo(ctx, db, 8); err != nil {
		t.Fatal(err)
	}
	org := uuid.New()
	bindBefore0008(t, db, ctx, org, "before-0009")
	if err := Migrate(ctx, db); err != nil {
		t.Fatalf("0009 must apply over existing operations: %v", err)
	}
	var plan sql.NullString
	if err := db.QueryRowContext(ctx, `SELECT settlement_plan::text FROM payment_operations WHERE organizer_id=$1`, org).Scan(&plan); err != nil || plan.Valid {
		t.Fatalf("plan of an old operation = %+v (%v), want NULL", plan, err)
	}

	writer, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = writer.Rollback() }()
	if _, err := writer.ExecContext(ctx, `INSERT INTO payment_operations(organizer_id,idempotency_key,request_fingerprint,settlement_plan) VALUES($1,'open','fingerprint','[]')`, org); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- migrateDownTo(ctx, db, 8) }()
	waitForDownLock(t, ctx, db, done, "LOCK TABLE payment_operations IN ACCESS EXCLUSIVE MODE")
	if err := writer.Commit(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "cannot roll back 0009") {
			t.Fatalf("Down over an open operation with a plan: %v, want a refusal", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the Down did not end")
	}

	if _, err := db.ExecContext(ctx, `UPDATE payment_operations SET status='captured' WHERE idempotency_key='open'`); err != nil {
		t.Fatal(err)
	}
	if err := migrateDownTo(ctx, db, 8); err != nil {
		t.Fatalf("Down with only a resolved plan: %v", err)
	}
}

// Another result can commit while the capture waits for the operation. The capture must then see that result
// and write nothing: it must neither replace the result nor journal the money under it.
func TestCompleteCaptureWaitsForAResultInProgress(t *testing.T) {
	db, ctx := journalDB(t)
	j := New(db, fullRing(t))
	c := bindCharge(t, db, ctx, j)
	other := uuid.New()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `UPDATE payment_operations SET status='invalid_instrument',fact_id=$3 WHERE organizer_id=$1 AND idempotency_key=$2`, c.org, c.key, other); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, _, err := j.CompleteCapture(ctx, c.org, c.key, proven())
		done <- err
	}()
	waitForDownLock(t, ctx, db, done, "") // any statement of this database that waits for a lock
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; !errors.Is(err, ErrOperationNotCompleted) {
		t.Errorf("error = %v, want %v", err, ErrOperationNotCompleted)
	}
	if status, factID := operationResult(t, db, ctx, c.org, c.key); status != "invalid_instrument" || factID != other {
		t.Errorf("operation = %s with fact %s, want the first result", status, factID)
	}
	c.assertRecord(t, db, ctx, 0, 0, 0)
}
