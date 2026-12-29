//go:build smoke

package store_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"ticketing/services/commerce/internal/recovery"
	"ticketing/services/commerce/internal/store"
)

const terminalRefundReason = "provider_refund_failed: provider refused the refund (re_connected); manual reconciliation required"

type connectedPayments struct {
	t           *testing.T
	organizerID uuid.UUID
	orderID     uuid.UUID
	key         string
	refundCalls int
}

func (p *connectedPayments) Ready(context.Context) error { return nil }

func (p *connectedPayments) LookupOperation(_ context.Context, organizerID, orderID uuid.UUID, key string) (recovery.Operation, bool, error) {
	if organizerID != p.organizerID || orderID != p.orderID || key != p.key {
		p.t.Errorf("unexpected LookupOperation organizer=%s order=%s key=%q", organizerID, orderID, key)
		return recovery.Operation{}, false, recovery.ErrProviderUnresolved
	}
	return recovery.Operation{Resolved: true, Status: "captured"}, true, nil
}

func (p *connectedPayments) Status(_ context.Context, organizerID uuid.UUID, key string) (recovery.PSPStatus, error) {
	if organizerID != p.organizerID || key != p.key {
		p.t.Errorf("unexpected Status organizer=%s key=%q", organizerID, key)
		return recovery.PSPStatus{}, recovery.ErrProviderUnresolved
	}
	return recovery.PSPStatus{
		Outcome: "captured", Captured: true, Authorized: true,
		AuthorizedAmount: 1250, CapturedAmount: 1250, Currency: "EUR",
	}, nil
}

func (p *connectedPayments) Void(_ context.Context, organizerID uuid.UUID, key string) (recovery.CompensationResult, error) {
	p.t.Errorf("unexpected Void organizer=%s key=%q", organizerID, key)
	return recovery.CompensationResult{}, errors.New("unexpected void for seeded order")
}

func (p *connectedPayments) Refund(_ context.Context, organizerID uuid.UUID, key string) (recovery.CompensationResult, error) {
	if organizerID != p.organizerID || key != p.key {
		p.t.Errorf("unexpected Refund organizer=%s key=%q", organizerID, key)
		return recovery.CompensationResult{}, recovery.ErrProviderUnresolved
	}
	p.refundCalls++
	return recovery.CompensationResult{}, &recovery.ProviderRefundFailedError{ProviderRef: "re_connected"}
}

type connectedInventory struct {
	t *testing.T
}

func (i *connectedInventory) Confirm(_ context.Context, reservationID, holdID uuid.UUID) error {
	i.t.Errorf("unexpected inventory Confirm reservation=%s hold=%s", reservationID, holdID)
	return errors.New("unexpected inventory confirm")
}

func (i *connectedInventory) Release(_ context.Context, reservationID, holdID uuid.UUID) error {
	i.t.Errorf("unexpected inventory Release reservation=%s hold=%s", reservationID, holdID)
	return errors.New("unexpected inventory release")
}

type connectedJournal struct {
	t *testing.T
}

func (j *connectedJournal) OrderCreated(_ context.Context, s store.StuckOrder) error {
	j.t.Errorf("unexpected journal OrderCreated for order=%s", s.OrderID)
	return nil
}

func (j *connectedJournal) OrderCompleted(_ context.Context, s store.StuckOrder) error {
	j.t.Errorf("unexpected journal OrderCompleted for order=%s", s.OrderID)
	return nil
}

func (j *connectedJournal) OrderFailed(_ context.Context, s store.StuckOrder) error {
	j.t.Errorf("unexpected journal OrderFailed for order=%s", s.OrderID)
	return errors.New("unexpected journal call")
}

type connectedCompleter struct {
	t *testing.T
}

func (c *connectedCompleter) Complete(_ context.Context, s store.StuckOrder) error {
	c.t.Errorf("unexpected completer call for order=%s", s.OrderID)
	return errors.New("unexpected completer call")
}

// isolatedStore keeps the runner on this test's order. The claim is still the real SQL
// claim; foreign rows it picks up are handed back at once, uncharged. The brief lease this
// puts on those rows is safe only because nothing else uses this database while the test
// runs: the store package has no parallel tests, and TestCommerceSmokeDatabasesAreIsolated
// keeps every other package off commerce_store_smoke. Adding t.Parallel here breaks that.
type isolatedStore struct {
	recovery.DBStore
	t       *testing.T
	orderID uuid.UUID
}

func (s isolatedStore) ClaimStuckOrders(ctx context.Context, _ int, lease time.Duration) ([]store.StuckOrder, error) {
	rows, err := s.DBStore.ClaimStuckOrders(ctx, 10000, lease)
	if err != nil {
		return nil, err
	}
	var isolated []store.StuckOrder
	for _, row := range rows {
		if row.OrderID == s.orderID {
			isolated = append(isolated, row)
			continue
		}
		if err := s.AbandonRecoveryClaim(ctx, row.OrderID, row.ClaimID); err != nil {
			s.t.Errorf("abandon unrelated recovery claim for order %s: %v", row.OrderID, err)
			return nil, err
		}
	}
	return isolated, nil
}

// unreachablePayments is ready, but its operation lookup fails, so the drive reaches the release
// without a PSP answer. Every other PSP call is a test error: no status, void or refund is read for an order
// whose evidence never arrived.
type unreachablePayments struct {
	t *testing.T
}

func (p *unreachablePayments) Ready(context.Context) error { return nil }

func (p *unreachablePayments) LookupOperation(context.Context, uuid.UUID, uuid.UUID, string) (recovery.Operation, bool, error) {
	return recovery.Operation{}, false, errors.New("psp unreachable")
}

func (p *unreachablePayments) Status(context.Context, uuid.UUID, string) (recovery.PSPStatus, error) {
	p.t.Errorf("unexpected PSP status call: the lookup failed, so no status is read")
	return recovery.PSPStatus{}, errors.New("unexpected status call")
}

func (p *unreachablePayments) Void(context.Context, uuid.UUID, string) (recovery.CompensationResult, error) {
	p.t.Errorf("unexpected PSP void call: the lookup failed, so no compensation is driven")
	return recovery.CompensationResult{}, errors.New("unexpected void call")
}

func (p *unreachablePayments) Refund(context.Context, uuid.UUID, string) (recovery.CompensationResult, error) {
	p.t.Errorf("unexpected PSP refund call: the lookup failed, so no compensation is driven")
	return recovery.CompensationResult{}, errors.New("unexpected refund call")
}

// supersededStore hands the runner the claim the real claim SQL took, then writes a live
// successor claim onto the same row before the drive starts. The release therefore carries a
// token the row no longer holds, which is the state a lease lapsing mid-drive leaves behind.
// The row is read back right after that write, so the test can show later that nothing else
// wrote to it.
type supersededStore struct {
	isolatedStore
	claimA    uuid.UUID // the claim the runner was given
	successor uuid.UUID // the live claim written over it
	atHandoff string    // the row immediately after the successor claim was written
}

func (s *supersededStore) ClaimStuckOrders(ctx context.Context, limit int, lease time.Duration) ([]store.StuckOrder, error) {
	claimed, err := s.isolatedStore.ClaimStuckOrders(ctx, limit, lease)
	if err != nil || len(claimed) != 1 {
		return claimed, err
	}
	s.claimA = claimed[0].ClaimID
	s.successor = uuid.New()
	if _, err := s.DB.ExecContext(ctx, `
		UPDATE orders SET recovery_claim_id=$2, recovery_lease_until=now()+interval '5 minutes'
		WHERE id=$1 AND recovery_claim_id=$3`, s.orderID, s.successor, s.claimA); err != nil {
		return nil, err
	}
	s.atHandoff = rowState(s.t, s.DB, ctx, s.orderID)
	return claimed, nil
}

// rowState reads an order's recovery columns as one text value, so two reads compare exactly,
// microseconds included.
func rowState(t *testing.T, db *sql.DB, ctx context.Context, orderID uuid.UUID) string {
	t.Helper()
	var state string
	if err := db.QueryRowContext(ctx, `
		SELECT concat_ws('|',
		       coalesce(recovery_claim_id::text,'-'), coalesce(recovery_lease_until::text,'-'),
		       recovery_attempts::text, recovery_next_attempt_at::text,
		       coalesce(recovery_parked_at::text,'-'), coalesce(recovery_last_error,'-'),
		       status, updated_at::text)
		FROM orders WHERE id=$1`, orderID).Scan(&state); err != nil {
		t.Fatal(err)
	}
	return state
}

// runnerLogLine is one record of the runner's text log.
type runnerLogLine struct {
	level, msg, raw string
}

var runnerLogPattern = regexp.MustCompile(`level=(\S+) msg="([^"]*)"`)

// runnerLogLines parses a text-handler capture, one record per line. A line that does not parse
// fails the test, so an absence assertion cannot pass by skipping lines.
func runnerLogLines(t *testing.T, out string) []runnerLogLine {
	t.Helper()
	var lines []runnerLogLine
	for _, raw := range strings.Split(strings.TrimRight(out, "\n"), "\n") {
		if raw == "" {
			continue
		}
		m := runnerLogPattern.FindStringSubmatch(raw)
		if m == nil {
			t.Fatalf("log line does not parse as a text record: %q", raw)
		}
		lines = append(lines, runnerLogLine{level: m[1], msg: m[2], raw: raw})
	}
	return lines
}

// runnerLogged returns the records with this level and message.
func runnerLogged(lines []runnerLogLine, level, msg string) []runnerLogLine {
	var out []runnerLogLine
	for _, l := range lines {
		if l.level == level && l.msg == msg {
			out = append(out, l)
		}
	}
	return out
}

// TKT-322, connected. A release that finds its claim superseded is logged as a supersession and
// nothing more. The successor claim is written by a plain UPDATE in supersededStore, after the
// real claim has run. The release is the real DBStore release, and only the payments port is
// faked, to fail the drive. The precondition is checked before the log is read.
func TestASupersededReleaseLogsOnceAndLeavesTheSuccessorsClaim(t *testing.T) {
	db, ctx := store.OutboxDBForTest(t)
	seeded := store.SeedStuckForTest(t, "created")
	if _, err := db.ExecContext(ctx, `UPDATE orders SET recovery_attempts=$2 WHERE id=$1`,
		seeded.OrderID, store.MaxRecoveryAttempts-1); err != nil {
		t.Fatal(err)
	}
	st := &supersededStore{isolatedStore: isolatedStore{DBStore: recovery.DBStore{DB: db}, t: t, orderID: seeded.OrderID}}
	var logs strings.Builder
	runner, err := recovery.New(st, &unreachablePayments{t: t}, &connectedInventory{t: t}, &connectedJournal{t: t},
		&connectedCompleter{t: t}, time.Minute, 16, time.Minute,
		slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	if err != nil {
		t.Fatal(err)
	}

	runner.RunOnce(ctx)

	// The precondition the log assertions depend on: the row holds a live successor claim that is
	// distinct from the claim the runner released with. Without it, a log line proves nothing
	// about the fence.
	if st.successor == uuid.Nil || st.successor == st.claimA {
		t.Fatalf("precondition: successor claim %s must differ from the runner's claim %s", st.successor, st.claimA)
	}
	var claim uuid.NullUUID
	var leaseLive bool
	if err := db.QueryRowContext(ctx, `SELECT recovery_claim_id, recovery_lease_until > now() FROM orders WHERE id=$1`,
		seeded.OrderID).Scan(&claim, &leaseLive); err != nil {
		t.Fatal(err)
	}
	if !claim.Valid || claim.UUID != st.successor || !leaseLive {
		t.Fatalf("precondition: row claim = %v live=%t, want the live successor %s", claim, leaseLive, st.successor)
	}

	lines := runnerLogLines(t, logs.String())
	superseded := runnerLogged(lines, "INFO", "recovery claim superseded")
	if len(lines) != 1 || len(superseded) != 1 || !strings.Contains(superseded[0].raw, seeded.OrderID.String()) {
		t.Fatalf("want exactly one INFO superseded record for order %s; logged %v", seeded.OrderID, lines)
	}
	if got := rowState(t, db, ctx, seeded.OrderID); got != st.atHandoff {
		t.Fatalf("the successor's row changed after the handoff:\n handoff %s\n now     %s", st.atHandoff, got)
	}
}

// TKT-322, connected. The parking the runner logs must be the parking the SQL performed. The order
// starts one failure short of the budget, so the real release reaches it: the row must carry the
// marker at the full attempt count, and the log must say parked and nothing else.
func TestTheRunnerLogsParkingOnlyWhenTheRealReleaseParksTheRow(t *testing.T) {
	db, ctx := store.OutboxDBForTest(t)
	seeded := store.SeedStuckForTest(t, "created")
	if _, err := db.ExecContext(ctx, `UPDATE orders SET recovery_attempts=$2 WHERE id=$1`,
		seeded.OrderID, store.MaxRecoveryAttempts-1); err != nil {
		t.Fatal(err)
	}
	var logs strings.Builder
	runner, err := recovery.New(isolatedStore{DBStore: recovery.DBStore{DB: db}, t: t, orderID: seeded.OrderID},
		&unreachablePayments{t: t}, &connectedInventory{t: t}, &connectedJournal{t: t}, &connectedCompleter{t: t},
		time.Minute, 16, time.Minute, slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	if err != nil {
		t.Fatal(err)
	}

	runner.RunOnce(ctx)

	var parked bool
	var attempts int
	if err := db.QueryRowContext(ctx, `SELECT recovery_parked_at IS NOT NULL, recovery_attempts FROM orders WHERE id=$1`,
		seeded.OrderID).Scan(&parked, &attempts); err != nil {
		t.Fatal(err)
	}
	if !parked || attempts != store.MaxRecoveryAttempts {
		t.Fatalf("row parked=%t attempts=%d, want parked at %d attempts", parked, attempts, store.MaxRecoveryAttempts)
	}
	lines := runnerLogLines(t, logs.String())
	if len(lines) != 1 {
		t.Fatalf("logged %d records, want exactly one parking record: %v", len(lines), lines)
	}
	if got := lines[0]; got.level != "ERROR" || got.msg != "stuck order parked after exhausting recovery attempts" ||
		!strings.Contains(got.raw, seeded.OrderID.String()) {
		t.Fatalf("logged %s %q, want the parked ERROR for order %s", got.level, got.msg, seeded.OrderID)
	}
}

func TestRunnerReparksAnUnparkedTerminalRefundInOnePass(t *testing.T) {
	db, ctx := store.OutboxDBForTest(t)
	seeded := store.SeedStuckForTest(t, "reconciliation_required")
	t.Cleanup(func() {
		if _, err := db.ExecContext(ctx, `DELETE FROM order_recovery_unparks WHERE order_id=$1`, seeded.OrderID); err != nil {
			t.Errorf("delete unpark records: %v", err)
		}
	})
	if err := db.QueryRowContext(ctx, `SELECT idempotency_key FROM orders WHERE id=$1`, seeded.OrderID).Scan(&seeded.IdempotencyKey); err != nil {
		t.Fatal(err)
	}
	// The smoke database is shared, so isolate the claim batch before the runner can drive other orders.
	// Abandoning other claims releases their leases without charging attempts; all later store calls use the real DBStore.
	dbStore := recovery.DBStore{DB: db}
	payments := &connectedPayments{t: t, organizerID: seeded.OrganizerID, orderID: seeded.OrderID, key: seeded.IdempotencyKey}
	inventory := &connectedInventory{t: t}
	journal := &connectedJournal{t: t}
	completer := &connectedCompleter{t: t}
	runner, err := recovery.New(isolatedStore{DBStore: dbStore, t: t, orderID: seeded.OrderID}, payments, inventory, journal, completer,
		time.Minute, 16, time.Minute, nil)
	if err != nil {
		t.Fatal(err)
	}

	assertParked := func(pass string) {
		t.Helper()
		var parked bool
		var lastError string
		var attempts int
		var claimID sql.NullString
		var status string
		if err := db.QueryRowContext(ctx, `
			SELECT recovery_parked_at IS NOT NULL, recovery_last_error,
			       recovery_attempts, recovery_claim_id::text, status
			FROM orders WHERE id=$1`, seeded.OrderID).
			Scan(&parked, &lastError, &attempts, &claimID, &status); err != nil {
			t.Fatalf("%s: read order: %v", pass, err)
		}
		if !parked || lastError != terminalRefundReason || attempts != 0 || claimID.Valid || status != "reconciliation_required" {
			t.Fatalf("%s: parked=%t last_error=%q attempts=%d claim_id=%v status=%q",
				pass, parked, lastError, attempts, claimID, status)
		}
	}

	runner.RunOnce(ctx)
	assertParked("first pass")
	if payments.refundCalls != 1 {
		t.Fatalf("refund calls after first pass = %d, want 1", payments.refundCalls)
	}

	if err := store.UnparkOrder(ctx, db, seeded.OrderID, "operator reviewed"); err != nil {
		t.Fatal(err)
	}
	// The earlier park refreshed updated_at. Backdate it past ClaimStuckOrders' two-minute
	// grace period so the next pass tests the re-drive, not the grace window.
	if _, err := db.ExecContext(ctx, `UPDATE orders SET updated_at=now()-interval '10 minutes' WHERE id=$1`, seeded.OrderID); err != nil {
		t.Fatal(err)
	}

	runner.RunOnce(ctx)
	assertParked("second pass")
	if payments.refundCalls != 2 {
		t.Fatalf("refund calls after second pass = %d, want 2", payments.refundCalls)
	}

	// Re-parking also refreshes updated_at, so age the row before checking parked-row exclusion.
	if _, err := db.ExecContext(ctx, `UPDATE orders SET updated_at=now()-interval '10 minutes' WHERE id=$1`, seeded.OrderID); err != nil {
		t.Fatal(err)
	}
	runner.RunOnce(ctx)
	if payments.refundCalls != 2 {
		t.Fatalf("refund calls after third pass = %d, want 2 for a parked order", payments.refundCalls)
	}
	assertParked("third pass")
}

// --- TKT-285: a recovered ZERO-TOTAL order, through the real claim SQL and the real completion
// transaction (D12, D17b).
//
// What the runner-tier tests cannot show is that the zero branch is reachable from what the
// database actually holds. They hand the runner a StuckOrder with Amount 0; this hands it a
// reservation whose total_amount is 0 and lets ClaimStuckOrders read it. Replace the SQL total
// with a positive constant and the order is a PAID order with no operation: the runner would
// release it, and connectedInventory.Release fails this test directly.

// zeroPayments permits EXACTLY ONE operation lookup, answered not-found, and fails the test on
// anything else: a PSP-skipped order has no charge to resolve, so status, void and refund are
// all calls about a charge that was never made. A second lookup is refused too — the runner
// reads the evidence once.
type zeroPayments struct {
	t           *testing.T
	organizerID uuid.UUID
	orderID     uuid.UUID
	key         string
	lookups     int
}

func (p *zeroPayments) Ready(context.Context) error { return nil }

func (p *zeroPayments) LookupOperation(_ context.Context, organizerID, orderID uuid.UUID, key string) (recovery.Operation, bool, error) {
	p.lookups++
	if organizerID != p.organizerID || orderID != p.orderID || key != p.key {
		p.t.Errorf("unexpected LookupOperation organizer=%s order=%s key=%q", organizerID, orderID, key)
	}
	return recovery.Operation{}, false, nil
}

func (p *zeroPayments) Status(_ context.Context, organizerID uuid.UUID, key string) (recovery.PSPStatus, error) {
	p.t.Errorf("unexpected Status for a PSP-skipped order organizer=%s key=%q", organizerID, key)
	return recovery.PSPStatus{}, errors.New("unexpected status call")
}

func (p *zeroPayments) Void(_ context.Context, organizerID uuid.UUID, key string) (recovery.CompensationResult, error) {
	p.t.Errorf("unexpected Void for a PSP-skipped order organizer=%s key=%q", organizerID, key)
	return recovery.CompensationResult{}, errors.New("unexpected void call")
}

func (p *zeroPayments) Refund(_ context.Context, organizerID uuid.UUID, key string) (recovery.CompensationResult, error) {
	p.t.Errorf("unexpected Refund for a PSP-skipped order organizer=%s key=%q", organizerID, key)
	return recovery.CompensationResult{}, errors.New("unexpected refund call")
}

// confirmingInventory records the two inventory calls a zero order can legitimately make.
type confirmingInventory struct {
	confirms, releases int
}

func (i *confirmingInventory) Confirm(context.Context, uuid.UUID, uuid.UUID) error {
	i.confirms++
	return nil
}

func (i *confirmingInventory) Release(context.Context, uuid.UUID, uuid.UUID) error {
	i.releases++
	return nil
}

// submittedFact is one request payments' /internal/facts received.
type submittedFact struct {
	FactID      uuid.UUID `json:"fact_id"`
	OrganizerID uuid.UUID `json:"organizer_id"`
	FactType    string    `json:"fact_type"`
	Amount      int64     `json:"amount"`
	Currency    string    `json:"currency"`
	OccurredAt  time.Time `json:"occurred_at"`
	Payload     struct {
		OrderID uuid.UUID `json:"order_id"`
	} `json:"payload"`
}

// zeroRecoveryRun seeds a coherent zero-total order in `status`, optionally with its
// order.created fact, and runs the REAL runner (real claim SQL, real completer, real fact
// table and fact submission) against a payments stub. It returns what the stub saw.
func zeroRecoveryRun(t *testing.T, status string, withIntent bool) (seeded store.StuckOrder, payments *zeroPayments, inventory *confirmingInventory, facts []submittedFact, db *sql.DB, ctx context.Context) {
	t.Helper()
	db, ctx = store.OutboxDBForTest(t)
	seeded = store.SeedZeroStuckForTest(t, status)
	if err := db.QueryRowContext(ctx, `SELECT idempotency_key FROM orders WHERE id=$1`, seeded.OrderID).Scan(&seeded.IdempotencyKey); err != nil {
		t.Fatal(err)
	}
	if withIntent {
		// Written through the same store function checkout's twin uses; the amount comes from
		// the order read back through the claim, not from the fixture.
		claimed := claimedZeroForRunner(t, db, ctx, seeded)
		if _, _, err := store.RecordOrderFact(ctx, db, claimed, "order.created"); err != nil {
			t.Fatal(err)
		}
		// The probe claim above leased the row; hand it back so the runner can claim it.
		if err := store.AbandonRecoveryClaim(ctx, db, claimed.OrderID, claimed.ClaimID); err != nil {
			t.Fatal(err)
		}
	}

	var mu sync.Mutex
	payments = &zeroPayments{t: t, organizerID: seeded.OrganizerID, orderID: seeded.OrderID, key: seeded.IdempotencyKey}
	inventory = &confirmingInventory{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var f submittedFact
		if r.URL.Path != "/internal/facts" || json.NewDecoder(r.Body).Decode(&f) != nil {
			t.Errorf("unexpected payments request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		mu.Lock()
		facts = append(facts, f)
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(server.Close)

	journal := recovery.JournalFact{Client: server.Client(), PaymentsURL: server.URL, Token: "t", DB: recovery.StoreFactDB{DB: db}}
	runner, err := recovery.New(isolatedStore{DBStore: recovery.DBStore{DB: db}, t: t, orderID: seeded.OrderID},
		payments, inventory, journal, recovery.StoreCompleter{DB: db}, time.Minute, 16, time.Minute, nil)
	if err != nil {
		t.Fatal(err)
	}
	runner.RunOnce(ctx)
	mu.Lock()
	defer mu.Unlock()
	return seeded, payments, inventory, append([]submittedFact(nil), facts...), db, ctx
}

// claimedZeroForRunner reads the order through the real claim SQL (see claimedZero in the
// store package's own tests; this package cannot reach its unexported helpers).
func claimedZeroForRunner(t *testing.T, db *sql.DB, ctx context.Context, s store.StuckOrder) store.StuckOrder {
	t.Helper()
	claimed, err := store.ClaimStuckOrders(ctx, db, 10000, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	var mine store.StuckOrder
	for _, c := range claimed {
		if c.OrderID == s.OrderID {
			mine = c
			continue
		}
		if err := store.AbandonRecoveryClaim(ctx, db, c.OrderID, c.ClaimID); err != nil {
			t.Fatal(err)
		}
	}
	if mine.OrderID == uuid.Nil {
		t.Fatalf("seeded order %s was not claimable", s.OrderID)
	}
	return mine
}

func TestRunnerCompletesAZeroTotalOrderWithOnlyALookupAndTheJournalFacts(t *testing.T) {
	for _, status := range []string{"created", "confirmation_pending"} {
		t.Run(status, func(t *testing.T) {
			seeded, payments, inventory, facts, db, ctx := zeroRecoveryRun(t, status, status == "created")

			var gotStatus string
			var guestRef sql.NullString
			var leaseClaim sql.NullString
			if err := db.QueryRowContext(ctx, `SELECT status, guest_order_ref::text, recovery_claim_id::text FROM orders WHERE id=$1`,
				seeded.OrderID).Scan(&gotStatus, &guestRef, &leaseClaim); err != nil {
				t.Fatal(err)
			}
			if gotStatus != "completed" || !guestRef.Valid || leaseClaim.Valid {
				t.Fatalf("order status=%q guest_ref=%v claim=%v, want completed, a guest reference and a cleared claim", gotStatus, guestRef, leaseClaim)
			}
			var owed int
			if err := db.QueryRowContext(ctx, `SELECT count(*) FROM completion_outbox WHERE order_id=$1`, seeded.OrderID).Scan(&owed); err != nil {
				t.Fatal(err)
			}
			if owed != 1 {
				t.Fatalf("completion outbox rows = %d, want 1: issuance depends on the event the completion owes", owed)
			}
			// Exactly ONE lookup, answered not-found, for both statuses: a zero order is classified by
			// operation evidence whatever its status (D21).
			if payments.lookups != 1 {
				t.Errorf("payments lookups = %d, want 1", payments.lookups)
			}
			if inventory.confirms != 1 || inventory.releases != 0 {
				t.Errorf("inventory confirm/release = %d/%d, want 1/0", inventory.confirms, inventory.releases)
			}
			// What payments received is what commerce stored: identity, amount, currency and
			// the first-written timestamp, for exactly the two order facts.
			if len(facts) != 2 || facts[0].FactType != "order.created" || facts[1].FactType != "order.completed" {
				t.Fatalf("payments received facts %+v, want exactly [order.created order.completed]", facts)
			}
			for _, f := range facts {
				var amount int64
				var currency string
				var stored time.Time
				if err := db.QueryRowContext(ctx, `SELECT amount, currency, occurred_at FROM order_facts WHERE fact_id=$1 AND order_id=$2`,
					f.FactID, seeded.OrderID).Scan(&amount, &currency, &stored); err != nil {
					t.Fatalf("%s was submitted but is not in order_facts: %v", f.FactType, err)
				}
				if amount != 0 || currency != "EUR" || f.Amount != 0 || f.Currency != "EUR" || !f.OccurredAt.Equal(stored) {
					t.Errorf("%s: stored %d %s at %s, submitted %d %s at %s; want 0 EUR and equal timestamps",
						f.FactType, amount, currency, stored, f.Amount, f.Currency, f.OccurredAt)
				}
			}
		})
	}
}

// A zero-total `created` order whose checkout never wrote its intent fact is released as
// `not_attempted`, exactly as a paid order with no operation is — through the real SQL.
func TestRunnerReleasesAZeroTotalOrderThatNeverRecordedItsIntent(t *testing.T) {
	seeded, payments, inventory, facts, db, ctx := zeroRecoveryRun(t, "created", false)

	var status, outcome, reservationStatus string
	var claim, lease sql.NullString
	if err := db.QueryRowContext(ctx, `
		SELECT o.status, coalesce(o.terminal_outcome,''), r.status, o.recovery_claim_id::text, o.recovery_lease_until::text
		FROM orders o JOIN reservations r ON r.id=o.reservation_id WHERE o.id=$1`, seeded.OrderID).
		Scan(&status, &outcome, &reservationStatus, &claim, &lease); err != nil {
		t.Fatal(err)
	}
	// Exactly the terminal state a paid order with no operation reaches: `not_attempted`
	// surfaces as `timeout`, the reservation is failed, and the recovery claim is released.
	if status != "timeout" || outcome != "not_attempted" || reservationStatus != "failed" || claim.Valid || lease.Valid {
		t.Fatalf("order status=%q outcome=%q reservation=%q claim=%v lease=%v, want timeout / not_attempted / failed with the claim and lease cleared",
			status, outcome, reservationStatus, claim, lease)
	}
	if payments.lookups != 1 || inventory.releases != 1 || inventory.confirms != 0 {
		t.Errorf("lookups=%d releases=%d confirms=%d, want 1/1/0", payments.lookups, inventory.releases, inventory.confirms)
	}
	if len(facts) != 1 || facts[0].FactType != "order.failed" {
		t.Fatalf("payments received %+v, want exactly one order.failed and nothing else", facts)
	}
}

// --- TKT-589: the release of a declined order, through the real HTTP clients, the real fact table
// and the real claim SQL.

// A redirect is not an acknowledgment at either step (ADR-016 §2, ADR-011). The redirect target
// answers 200, so a followed redirect would journal order.failed for a claim that Inventory still
// holds, or mark the order released without the fact. Each pass resumes where the last one
// stopped, and the last pass sends the same fact.
func TestRecoveryReleasesADeclinedOrderOnDirectAnswersOnly(t *testing.T) {
	db, ctx := store.OutboxDBForTest(t)
	seeded := store.SeedStuckForTest(t, "release_pending")
	if _, err := db.ExecContext(ctx, `UPDATE orders SET terminal_outcome='declined' WHERE id=$1`, seeded.OrderID); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var releaseRedirected, journalRedirected bool
	var lookups, releases, targetRequests int
	var facts []submittedFact
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		targetRequests++
		_, _ = w.Write([]byte(`{}`))
	}))
	defer target.Close()
	peers := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		redirected := journalRedirected
		switch r.URL.Path {
		case "/readyz":
			return
		case "/internal/operations":
			// The outcome came from this order's own decline, so each pass may go on.
			lookups++
			_, _ = fmt.Fprintf(w, `{"resolved":true,"occurred_at":"2026-11-21T10:00:00Z","order_id":%q,"status":"declined","fact_id":%q}`,
				seeded.OrderID, uuid.New())
			return
		case "/internal/holds/" + seeded.HoldID.String() + "/release":
			releases++
			redirected = releaseRedirected
		case "/internal/facts":
			var f submittedFact
			if err := json.NewDecoder(r.Body).Decode(&f); err != nil {
				t.Errorf("decode fact: %v", err)
			}
			facts = append(facts, f)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		if redirected {
			http.Redirect(w, r, target.URL+r.URL.RequestURI(), http.StatusFound)
			return
		}
		_, _ = w.Write([]byte(`{}`))
	}))
	defer peers.Close()

	client := &http.Client{Timeout: 5 * time.Second}
	clients := recovery.HTTPClients{Client: client, InventoryURL: peers.URL, PaymentsURL: peers.URL, Token: "t", PaymentsToken: "p"}
	journal := recovery.JournalFact{Client: client, PaymentsURL: peers.URL, Token: "p", DB: recovery.StoreFactDB{DB: db}}
	runner, err := recovery.New(isolatedStore{DBStore: recovery.DBStore{DB: db}, t: t, orderID: seeded.OrderID},
		clients, clients, journal, &connectedCompleter{t: t}, time.Minute, 16, time.Minute, nil)
	if err != nil {
		t.Fatal(err)
	}

	for _, pass := range []struct {
		name                       string
		redirectRelease, redirectJ bool
		order, reservation         string
		lookups, releases, facts   int
	}{
		{"redirected release", true, false, "release_pending", "finalizing", 1, 1, 0},
		{"redirected journal", false, true, "release_pending", "finalizing", 2, 2, 1},
		{"direct answers", false, false, "declined", "failed", 3, 3, 2},
	} {
		// Make the row due again: the failed pass backed it off and refreshed its age.
		if _, err := db.ExecContext(ctx, `UPDATE orders SET recovery_next_attempt_at=now(), updated_at=now()-interval '10 minutes' WHERE id=$1`, seeded.OrderID); err != nil {
			t.Fatal(err)
		}
		mu.Lock()
		releaseRedirected, journalRedirected = pass.redirectRelease, pass.redirectJ
		mu.Unlock()
		runner.RunOnce(ctx)

		var order, reservation string
		if err := db.QueryRowContext(ctx, `SELECT o.status, r.status FROM orders o JOIN reservations r ON r.id=o.reservation_id WHERE o.id=$1`,
			seeded.OrderID).Scan(&order, &reservation); err != nil {
			t.Fatal(err)
		}
		mu.Lock()
		if order != pass.order || reservation != pass.reservation {
			t.Errorf("%s: order/reservation = %s/%s, want %s/%s", pass.name, order, reservation, pass.order, pass.reservation)
		}
		if lookups != pass.lookups || releases != pass.releases || len(facts) != pass.facts || targetRequests != 0 {
			t.Errorf("%s: lookups=%d releases=%d facts=%d redirect target requests=%d, want %d/%d/%d/0", pass.name, lookups, releases, len(facts), targetRequests, pass.lookups, pass.releases, pass.facts)
		}
		mu.Unlock()
		if t.Failed() {
			t.FailNow()
		}
	}

	var stored time.Time
	if err := db.QueryRowContext(ctx, `SELECT occurred_at FROM order_facts WHERE fact_id=$1`, facts[0].FactID).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	wantID := uuid.NewSHA1(uuid.NameSpaceOID, []byte(seeded.OrderID.String()+":order.failed"))
	for i, f := range facts {
		if f.FactID != wantID || f.FactType != "order.failed" || !f.OccurredAt.Equal(stored) {
			t.Errorf("fact %d = %+v, want order.failed %s at %s", i, f, wantID, stored)
		}
	}
}

// --- TKT-694: the absence of a payment operation, through the real HTTP client and the real SQL.

// Only the exact 404 of the operation endpoint lets recovery release a seat. A 404 of a router or
// a proxy says nothing about the charge, so the order must stay as it is and the pass retries.
// The peers accept a release and a fact, so a wrong conclusion can go to its end.
func TestRecoveryKeepsAnOrderWhoseOperationLookupIsInconclusive(t *testing.T) {
	const genericBody = "404 page not found"
	for _, tc := range []struct {
		name, body                  string
		order, outcome, reservation string
		releases, facts, attempts   int
		lastError                   string
	}{
		{"generic 404", genericBody, "created", "none", "finalizing", 0, 0, 1,
			"lookup payment operation: payments operation read: HTTP 404 is not the endpoint's own absence answer"},
		{"exact 404", `{"error":"operation not found"}`, "timeout", "not_attempted", "failed", 1, 1, 0, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, ctx := store.OutboxDBForTest(t)
			seeded := store.SeedStuckForTest(t, "created")
			var key string
			if err := db.QueryRowContext(ctx, `SELECT idempotency_key FROM orders WHERE id=$1`, seeded.OrderID).Scan(&key); err != nil {
				t.Fatal(err)
			}

			var mu sync.Mutex
			var lookups []string
			var releases, facts int
			peers := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				switch r.URL.Path {
				case "/readyz":
					return
				case "/internal/operations":
					q := r.URL.Query()
					lookups = append(lookups, q.Get("organizer_id")+" "+q.Get("idempotency_key")+" "+q.Get("include_order_id"))
					w.WriteHeader(http.StatusNotFound)
					_, _ = w.Write([]byte(tc.body))
					return
				case "/internal/holds/" + seeded.HoldID.String() + "/release":
					releases++
				case "/internal/facts":
					facts++
				default:
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
				}
				_, _ = w.Write([]byte(`{}`))
			}))
			defer peers.Close()

			client := &http.Client{Timeout: 5 * time.Second}
			clients := recovery.HTTPClients{Client: client, InventoryURL: peers.URL, PaymentsURL: peers.URL, Token: "t", PaymentsToken: "p"}
			journal := recovery.JournalFact{Client: client, PaymentsURL: peers.URL, Token: "p", DB: recovery.StoreFactDB{DB: db}}
			runner, err := recovery.New(isolatedStore{DBStore: recovery.DBStore{DB: db}, t: t, orderID: seeded.OrderID},
				clients, clients, journal, &connectedCompleter{t: t}, time.Minute, 16, time.Minute, nil)
			if err != nil {
				t.Fatal(err)
			}
			runner.RunOnce(ctx)

			var order, outcome, reservation, lastError string
			var attempts int
			if err := db.QueryRowContext(ctx, `
				SELECT o.status, coalesce(o.terminal_outcome,'none'), r.status, o.recovery_attempts, coalesce(o.recovery_last_error,'')
				FROM orders o JOIN reservations r ON r.id=o.reservation_id WHERE o.id=$1`, seeded.OrderID).
				Scan(&order, &outcome, &reservation, &attempts, &lastError); err != nil {
				t.Fatal(err)
			}
			mu.Lock()
			defer mu.Unlock()
			if want := seeded.OrganizerID.String() + " " + key + " true"; len(lookups) != 1 || lookups[0] != want {
				t.Errorf("lookups = %q, want only %q", lookups, want)
			}
			if order != tc.order || outcome != tc.outcome || releases != tc.releases {
				t.Errorf("order %s terminal_outcome=%s releases=%d, want %s, %s and %d", order, outcome, releases, tc.order, tc.outcome, tc.releases)
			}
			if reservation != tc.reservation || facts != tc.facts || attempts != tc.attempts {
				t.Errorf("reservation=%s facts=%d attempts=%d, want %s, %d and %d", reservation, facts, attempts, tc.reservation, tc.facts, tc.attempts)
			}
			if lastError != tc.lastError || strings.Contains(lastError, genericBody) {
				t.Errorf("recovery_last_error = %q, want %q", lastError, tc.lastError)
			}
		})
	}
}

// --- TKT-661: a refused payment token, through the real HTTP clients and the real SQL.

// recoveryPeers answers recovery's calls about one order and keeps every request in order. The
// operation is this order's own. The provider status is always a refused token. The operation read
// shows that result only when resolved is true.
type recoveryPeers struct {
	mu       sync.Mutex
	requests []string
}

func newRecoveryPeers(t *testing.T, order uuid.UUID, resolved bool) (*recoveryPeers, string) {
	t.Helper()
	p := &recoveryPeers{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/readyz" {
			return
		}
		request := r.Method + " " + r.URL.RequestURI()
		body := `{}`
		switch r.URL.Path {
		case "/internal/operations":
			body = fmt.Sprintf(`{"resolved":false,"occurred_at":"2026-11-21T10:00:00Z","order_id":%q}`, order)
			if resolved {
				body = fmt.Sprintf(`{"resolved":true,"occurred_at":"2026-11-21T10:00:00Z","order_id":%q,"status":"invalid_instrument","fact_id":%q}`,
					order, uuid.New())
			}
		case "/internal/psp/status":
			body = `{"outcome":"invalid_instrument","terminal_no_side_effect":true,"captured":false,"authorized":false,"authorized_amount":0,"captured_amount":0,"currency":"EUR"}`
		case "/internal/facts":
			var f submittedFact
			if err := json.NewDecoder(r.Body).Decode(&f); err != nil {
				t.Errorf("decode fact: %v", err)
			}
			request += factLine(f)
		}
		p.mu.Lock()
		p.requests = append(p.requests, request)
		p.mu.Unlock()
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return p, srv.URL
}

func factLine(f submittedFact) string {
	return fmt.Sprintf(" %s organizer=%s order=%s %s %d %s %s", f.FactID, f.OrganizerID, f.Payload.OrderID, f.FactType, f.Amount, f.Currency, f.OccurredAt.UTC().Format(time.RFC3339Nano))
}

// One pass finishes the order from each state that a refused token can leave, and charges no
// attempt. The operation is read one time in each state, also when the outcome is recorded
// (TKT-586). A fact row of an earlier attempt gives its id and its time to the submission. The rows
// that ask for the status are at their last attempt, so a pass that fails parks them (TKT-707).
func TestRecoveryFinishesAnInvalidInstrumentOrder(t *testing.T) {
	for _, tc := range []struct {
		name, status string
		resolved     bool // the operation read shows the refusal
		asksStatus   bool
	}{
		{"created", "created", true, false},
		{"payment_unknown", "payment_unknown", true, false},
		{"release_pending", "release_pending", true, false},
		{"created, refused after the operation read", "created", false, true},
		{"reconciliation_required", "reconciliation_required", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, ctx := store.OutboxDBForTest(t)
			seeded := store.SeedStuckForTest(t, tc.status)
			t.Cleanup(func() { _, _ = db.Exec(`DELETE FROM order_facts WHERE order_id=$1`, seeded.OrderID) })
			if err := db.QueryRowContext(ctx, `SELECT idempotency_key FROM orders WHERE id=$1`, seeded.OrderID).Scan(&seeded.IdempotencyKey); err != nil {
				t.Fatal(err)
			}
			exec := func(query string, args ...any) {
				t.Helper()
				if _, err := db.ExecContext(ctx, query, args...); err != nil {
					t.Fatal(err)
				}
			}
			factID := uuid.NewSHA1(uuid.NameSpaceOID, []byte(seeded.OrderID.String()+":order.failed"))
			var earlier time.Time
			switch tc.status {
			case "payment_unknown":
				exec(`UPDATE reservations SET status='unknown' WHERE id=$1`, seeded.ReservationID)
			case "release_pending":
				earlier = time.Now().Add(-time.Hour).Truncate(time.Microsecond)
				exec(`UPDATE orders SET terminal_outcome='invalid_instrument' WHERE id=$1`, seeded.OrderID)
				exec(`INSERT INTO order_facts(fact_id,order_id,organizer_id,buyer_id,fact_type,amount,currency,occurred_at)
					SELECT $1,$2,organizer_id,buyer_id,'order.failed',total_amount,currency,$3 FROM reservations WHERE id=$4`,
					factID, seeded.OrderID, earlier, seeded.ReservationID)
			}
			if tc.asksStatus {
				seeded.Attempts = store.MaxRecoveryAttempts - 1
				exec(`UPDATE orders SET recovery_attempts=$2 WHERE id=$1`, seeded.OrderID, seeded.Attempts)
			}
			peers, base := newRecoveryPeers(t, seeded.OrderID, tc.resolved)
			client := &http.Client{Timeout: 5 * time.Second}
			clients := recovery.HTTPClients{Client: client, InventoryURL: base, PaymentsURL: base, Token: "t", PaymentsToken: "p"}
			journal := recovery.JournalFact{Client: client, PaymentsURL: base, Token: "p", DB: recovery.StoreFactDB{DB: db}}
			runner, err := recovery.New(isolatedStore{DBStore: recovery.DBStore{DB: db}, t: t, orderID: seeded.OrderID},
				clients, clients, journal, &connectedCompleter{t: t}, time.Minute, 16, time.Minute, nil)
			if err != nil {
				t.Fatal(err)
			}
			runner.RunOnce(ctx)
			assertInvalidInstrumentFinished(t, db, ctx, seeded, factID, earlier, peers, tc.asksStatus)
		})
	}
}

// assertInvalidInstrumentFinished checks the final rows and the full list of requests. earlier is the
// time of a fact row from before the pass, or zero.
func assertInvalidInstrumentFinished(t *testing.T, db *sql.DB, ctx context.Context, s store.StuckOrder, factID uuid.UUID, earlier time.Time, peers *recoveryPeers, asksStatus bool) {
	t.Helper()
	var order, outcome, reservation, currency string
	var attempts int
	var free bool
	var amount int64
	if err := db.QueryRowContext(ctx, `
		SELECT o.status, coalesce(o.terminal_outcome,'none'), r.status, o.recovery_attempts, r.total_amount, r.currency,
		       o.recovery_claim_id IS NULL AND o.recovery_lease_until IS NULL AND o.recovery_parked_at IS NULL
		FROM orders o JOIN reservations r ON r.id=o.reservation_id WHERE o.id=$1`, s.OrderID).
		Scan(&order, &outcome, &reservation, &attempts, &amount, &currency, &free); err != nil {
		t.Fatal(err)
	}
	if order != "invalid_instrument" || outcome != "invalid_instrument" || reservation != "failed" {
		t.Errorf("order = %s, terminal_outcome = %s, reservation = %s, want invalid_instrument, invalid_instrument and failed", order, outcome, reservation)
	}
	if attempts != s.Attempts || !free {
		t.Errorf("attempts = %d, no claim, lease or park = %t, want %d and true", attempts, free, s.Attempts)
	}
	var occurred time.Time
	if err := db.QueryRowContext(ctx, `SELECT occurred_at FROM order_facts WHERE fact_id=$1`, factID).Scan(&occurred); err != nil && !errors.Is(err, sql.ErrNoRows) {
		t.Fatal(err)
	}
	if !earlier.IsZero() && !occurred.Equal(earlier) {
		t.Errorf("order.failed is stored at %s, want the earlier %s", occurred, earlier)
	}
	query := url.Values{"organizer_id": {s.OrganizerID.String()}, "idempotency_key": {s.IdempotencyKey}, "include_order_id": {"true"}}
	failed := submittedFact{FactID: factID, OrganizerID: s.OrganizerID, FactType: "order.failed", Amount: amount, Currency: currency, OccurredAt: occurred}
	failed.Payload.OrderID = s.OrderID
	want := []string{"GET /internal/operations?" + query.Encode()}
	if asksStatus {
		want = append(want, "GET /internal/psp/status?organizer_id="+s.OrganizerID.String()+"&idempotency_key="+url.QueryEscape(s.IdempotencyKey))
	}
	want = append(want,
		"POST /internal/holds/"+s.HoldID.String()+"/release?organizer_id="+s.OrganizerID.String(),
		"POST /internal/facts"+factLine(failed))
	peers.mu.Lock()
	defer peers.mu.Unlock()
	if !slices.Equal(peers.requests, want) {
		t.Errorf("requests =\n%s\nwant\n%s", strings.Join(peers.requests, "\n"), strings.Join(want, "\n"))
	}
}

// --- Code review, COM-05: a paid order through an outage of Payments, with the real SQL and the real
// HTTP clients.

// A paid order waits, uncharged, while Payments is down. It completes only when the journal has
// order.completed, and a repeat sends the same fact.
func TestAPaidOrderSurvivesAnOutageAndCompletesWithItsJournalFact(t *testing.T) {
	db, ctx := store.OutboxDBForTest(t)
	seeded := store.SeedStuckForTest(t, "confirmation_pending")
	// One attempt is left, so a single charged pass would park the order.
	if _, err := db.ExecContext(ctx, `UPDATE orders SET recovery_attempts=$2 WHERE id=$1`, seeded.OrderID, store.MaxRecoveryAttempts-1); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var readiness, journal int
	var requests []string
	var facts []submittedFact
	peers := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.URL.Path {
		case "/readyz":
			w.WriteHeader(readiness)
			return
		case "/internal/facts":
			var f submittedFact
			if err := json.NewDecoder(r.Body).Decode(&f); err != nil {
				t.Errorf("decode fact: %v", err)
			}
			facts = append(facts, f)
			w.WriteHeader(journal)
		}
		requests = append(requests, r.URL.Path)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer peers.Close()
	client := &http.Client{Timeout: 5 * time.Second}
	clients := recovery.HTTPClients{Client: client, InventoryURL: peers.URL, PaymentsURL: peers.URL, Token: "t", PaymentsToken: "p"}
	runner, err := recovery.New(isolatedStore{DBStore: recovery.DBStore{DB: db}, t: t, orderID: seeded.OrderID}, clients, clients,
		recovery.JournalFact{Client: client, PaymentsURL: peers.URL, Token: "p", DB: recovery.StoreFactDB{DB: db}},
		recovery.StoreCompleter{DB: db}, time.Minute, 16, time.Minute, nil)
	if err != nil {
		t.Fatal(err)
	}

	confirm, fact := "/internal/holds/"+seeded.HoldID.String()+"/confirm", "/internal/facts"
	for _, pass := range []struct {
		name               string
		readiness, journal int
		requests           []string
		status             string
		attempts, outbox   int
		parked             bool
	}{
		{"outage", 503, 200, nil, "confirmation_pending", store.MaxRecoveryAttempts - 1, 0, false},
		{"outage goes on", 503, 200, nil, "confirmation_pending", store.MaxRecoveryAttempts - 1, 0, false},
		// Payments is up and refuses this fact, so the attempt counts and the order goes to a person.
		{"journal refuses", 200, 400, []string{confirm, fact}, "confirmation_pending", store.MaxRecoveryAttempts, 0, true},
		{"unparked", 200, 200, []string{confirm, fact}, "completed", 0, 1, false},
	} {
		if pass.name == "unparked" {
			if err := store.UnparkOrder(ctx, db, seeded.OrderID, "payments restored"); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _, _ = db.Exec(`DELETE FROM order_recovery_unparks WHERE order_id=$1`, seeded.OrderID) })
		}
		if _, err := db.ExecContext(ctx, `UPDATE orders SET updated_at=now()-interval '10 minutes' WHERE id=$1`, seeded.OrderID); err != nil {
			t.Fatal(err)
		}
		mu.Lock()
		readiness, journal, requests = pass.readiness, pass.journal, nil
		mu.Unlock()
		runner.RunOnce(ctx)

		var status string
		var attempts, outbox int
		var parked, leased bool
		if err := db.QueryRowContext(ctx, `
			SELECT status, recovery_attempts, recovery_parked_at IS NOT NULL, recovery_claim_id IS NOT NULL,
			       (SELECT count(*) FROM completion_outbox c WHERE c.order_id=o.id)
			FROM orders o WHERE id=$1`, seeded.OrderID).Scan(&status, &attempts, &parked, &leased, &outbox); err != nil {
			t.Fatal(err)
		}
		if status != pass.status || attempts != pass.attempts || parked != pass.parked || leased || outbox != pass.outbox {
			t.Errorf("%s: status=%s attempts=%d parked=%t leased=%t outbox=%d, want %s %d %t false %d",
				pass.name, status, attempts, parked, leased, outbox, pass.status, pass.attempts, pass.parked, pass.outbox)
		}
		if !slices.Equal(requests, pass.requests) {
			t.Errorf("%s: requests = %v, want %v", pass.name, requests, pass.requests)
		}
	}

	var want submittedFact
	if err := db.QueryRowContext(ctx, `
		SELECT f.fact_id, f.organizer_id, f.fact_type, r.total_amount, r.currency, f.occurred_at
		FROM order_facts f JOIN orders o ON o.id=f.order_id JOIN reservations r ON r.id=o.reservation_id
		WHERE f.order_id=$1`, seeded.OrderID).
		Scan(&want.FactID, &want.OrganizerID, &want.FactType, &want.Amount, &want.Currency, &want.OccurredAt); err != nil {
		t.Fatal(err)
	}
	want.Payload.OrderID = seeded.OrderID
	if want.FactType != "order.completed" || want.Amount == 0 || len(facts) != 2 {
		t.Fatalf("stored fact %+v and %d submissions, want order.completed with an amount, sent twice", want, len(facts))
	}
	for _, f := range facts {
		if factLine(f) != factLine(want) {
			t.Errorf("submitted%s, want%s", factLine(f), factLine(want))
		}
	}
}
