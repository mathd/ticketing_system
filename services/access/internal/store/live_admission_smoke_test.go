//go:build smoke

package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	_ "github.com/jackc/pgx/v5/stdlib"

	"ticketing/services/access/internal/testdb"
)

// The two live paths share the ticket lock, the identity check and the commercial
// refusal lookup (TKT-620). The single-path refusals already have tests in
// refunds_smoke_test.go and exchanges_smoke_test.go. The cases here cover the
// remainder: the pass-path refusals, the historical dual-fact precedence on both
// paths, and the identity check reached through Scan on both paths.

// liveClock is the injected Config.Now of a scan-only store. For each read it records
// whether a COMMIT on the traced scan pool had completed, so a refusal must read the
// clock exactly once, and only after its commit.
type liveClock struct {
	mu        sync.Mutex
	at        time.Time
	committed bool   // a COMMIT on the scan pool succeeded after the last expectCommit
	reads     []bool // one entry per read: the value of committed at that read
}

func (c *liveClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.reads = append(c.reads, c.committed)
	return c.at
}

// expectCommit clears the commit marker. The pgx tracer sets it again when the next
// COMMIT on the scan pool ends without an error.
func (c *liveClock) expectCommit(trace *testdb.Fixture) {
	c.mu.Lock()
	c.committed = false
	c.mu.Unlock()
	trace.Once(testdb.AtEnd, "commit", func(e testdb.QueryEvent) {
		if e.Err != nil || !strings.EqualFold(strings.TrimSpace(e.SQL), "commit") {
			return
		}
		c.mu.Lock()
		c.committed = true
		c.mu.Unlock()
	})
}

// readsSince returns the commit marker of each read after the first n reads.
func (c *liveClock) readsSince(n int) []bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]bool(nil), c.reads[n:]...)
}

func (c *liveClock) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.reads)
}

type liveFixture struct {
	db    *sql.DB         // the healthy admin handle: seeding, corruption and readback
	st    *Postgres       // seeds tickets, refunds and exchanges with the real clock
	scan  *Postgres       // the same keys on the traced pool, with liveClock; used only for scans
	trace *testdb.Fixture // traces every statement of scan
	clock *liveClock
}

func newLiveFixture(t *testing.T, ctx context.Context) liveFixture {
	t.Helper()
	trace := testdb.New(t, ctx, testdb.Options{Migrate: Migrate})
	cfg := testConfig(t)
	// A microsecond-precise UTC instant that no real clock returns, so an
	// equal OccurredAt can only come from this clock.
	clock := &liveClock{at: time.Date(2031, 3, 4, 5, 6, 7, 123456000, time.UTC)}
	scanCfg := cfg
	scanCfg.Now = clock.now
	return liveFixture{db: trace.Admin, st: New(trace.Admin, cfg), scan: New(trace.DB, scanCfg), trace: trace, clock: clock}
}

// livePaths are the two policy routes through Scan.
var livePaths = []struct {
	name string
	pass bool
}{{"single", false}, {"pass", true}}

// liveOrder issues n tickets on one order and slot. On the pass route the slot gets
// a multi policy, so Scan dispatches to admitPass.
func liveOrder(t *testing.T, ctx context.Context, f liveFixture, pass bool, n int) (uuid.UUID, []uuid.UUID, []seeded) {
	t.Helper()
	order, sorted, seeds := issueOrder(t, ctx, f.st, uuid.New(), n)
	if pass {
		seedPolicy(t, ctx, f.st, seeds[0], ReEntryPolicy{Mode: "multi"})
	}
	return order, sorted, seeds
}

func seedOf(t *testing.T, seeds []seeded, ticketID uuid.UUID) seeded {
	t.Helper()
	for _, s := range seeds {
		if s.ticketID == ticketID {
			return s
		}
	}
	t.Fatalf("ticket %s was not issued", ticketID)
	return seeded{}
}

// liveEntry is a modern entry scan. The single route accepts the occurrence, and the
// pass route requires it.
func liveEntry(s seeded) ScanInput {
	return scanInput(s, uuid.New(), AdmissionEntry, deviceTime())
}

func requireNoLiveAdmission(t *testing.T, ctx context.Context, db *sql.DB, ticketID uuid.UUID) {
	t.Helper()
	if n := countRows(t, ctx, db, `SELECT count(*) FROM lifecycle_events WHERE ticket_id=$1 AND event_type IN ('redeemed','entry','exit','duplicate_admit')`, ticketID); n != 0 {
		t.Fatalf("a refused scan appended %d admission events", n)
	}
	if n := countRows(t, ctx, db, `SELECT count(*) FROM lifecycle_integrity_quarantine WHERE ticket_id=$1`, ticketID); n != 0 {
		t.Fatalf("a refused scan wrote %d quarantine rows", n)
	}
}

// requireCommercialRefusal scans s on the traced store and requires the exact refusal,
// the injected time from one clock read after a successful COMMIT, and no admission or
// quarantine.
func requireCommercialRefusal(t *testing.T, ctx context.Context, f liveFixture, s seeded, want Decision) {
	t.Helper()
	before := f.clock.count()
	f.clock.expectCommit(f.trace)
	result, err := f.scan.Scan(ctx, liveEntry(s))
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	if result.Accepted || result.Decision != want {
		t.Fatalf("accepted=%t decision=%q, want refused as %q", result.Accepted, result.Decision, want)
	}
	if !result.OccurredAt.Equal(f.clock.at) {
		t.Fatalf("occurred_at = %s, want the injected clock's %s", result.OccurredAt, f.clock.at)
	}
	reads := f.clock.readsSince(before)
	if len(reads) != 1 {
		t.Fatalf("the refusal read the clock %d times, want 1", len(reads))
	}
	if !reads[0] {
		t.Fatal("the refusal read the clock before its COMMIT completed")
	}
	requireNoLiveAdmission(t, ctx, f.db, s.ticketID)
}

// The pass route refuses a refunded ticket, and only that ticket: its sibling on the
// same order and slot still enters. The sibling fails a lookup keyed on the order.
func TestPassScanRefusesARefundedTicketAndAdmitsItsSibling(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	f := newLiveFixture(t, ctx)
	order, sorted, seeds := liveOrder(t, ctx, f, true, 2)
	if _, err := f.st.RefundOrderTickets(ctx, seeds[0].id.OrganizerID, order, uuid.New(), 1); err != nil {
		t.Fatal(err)
	}
	refunded, sibling := seedOf(t, seeds, sorted[0]), seedOf(t, seeds, sorted[1])

	requireCommercialRefusal(t, ctx, f, refunded, DecisionRefunded)

	result, err := f.st.Scan(ctx, liveEntry(sibling))
	if err != nil {
		t.Fatal(err)
	}
	if !result.Accepted || result.Decision != DecisionAccepted {
		t.Fatalf("the unrefunded sibling: accepted=%t decision=%q, want accepted", result.Accepted, result.Decision)
	}
	if n := countEvents(t, ctx, f.db, sibling.ticketID, "entry"); n != 1 {
		t.Fatalf("sibling entry events = %d, want 1", n)
	}
}

// The pass route refuses each void before chain verification. A corrupt chain takes
// the degraded posture and admits once (ADR-021 §D6), so a later lookup would admit a
// voided ticket. Each fixture carries only its own void, so a refund cannot mask the
// exchange case.
func TestPassScanCommercialRefusalPrecedesIntegrityFailOpen(t *testing.T) {
	cases := []struct {
		name string
		void func(t *testing.T, ctx context.Context, f liveFixture, order uuid.UUID, s seeded)
		want Decision
	}{
		{"refunded", func(t *testing.T, ctx context.Context, f liveFixture, order uuid.UUID, s seeded) {
			if _, err := f.st.RefundOrderTickets(ctx, s.id.OrganizerID, order, uuid.New(), 1); err != nil {
				t.Fatal(err)
			}
		}, DecisionRefunded},
		{"exchanged", func(t *testing.T, ctx context.Context, f liveFixture, order uuid.UUID, s seeded) {
			if err := f.st.SwitchExchange(ctx, SwitchExchangeInput{
				EventID: uuid.New(), ExchangeID: uuid.New(), SourceOrderID: order, OrganizerID: s.id.OrganizerID,
				Tickets: replacementTickets(uuid.New(), s.id.OrganizerID, uuid.New(), 1),
			}); err != nil {
				t.Fatal(err)
			}
		}, DecisionExchanged},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()
			f := newLiveFixture(t, ctx)
			order, _, seeds := liveOrder(t, ctx, f, true, 1)
			tc.void(t, ctx, f, order, seeds[0])
			corruptChain(t, ctx, f.db, seeds[0].ticketID)

			requireCommercialRefusal(t, ctx, f, seeds[0], tc.want)
		})
	}
}

// A historical ticket can hold both an exchange and a later refund (see
// TestValidityAfterExchangeThenRefund). Both live routes answer refunded, which is
// the precedence the validity read also uses.
func TestLiveScanRefundPrecedesExchangeOnAHistoricalDualFact(t *testing.T) {
	for _, path := range livePaths {
		t.Run(path.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()
			f := newLiveFixture(t, ctx)
			order, _, seeds := liveOrder(t, ctx, f, path.pass, 1)
			s := seeds[0]
			if err := f.st.SwitchExchange(ctx, SwitchExchangeInput{
				EventID: uuid.New(), ExchangeID: uuid.New(), SourceOrderID: order, OrganizerID: s.id.OrganizerID,
				Tickets: replacementTickets(uuid.New(), s.id.OrganizerID, uuid.New(), 1),
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := f.st.appendLifecycleForTest(ctx, s.ticketID, order, s.id.OrganizerID, "refunded"); err != nil {
				t.Fatalf("seed the historical refund after exchange: %v", err)
			}
			if countEvents(t, ctx, f.db, s.ticketID, "exchanged") != 1 || countEvents(t, ctx, f.db, s.ticketID, "refunded") != 1 {
				t.Fatal("the seeded ticket must hold one exchanged and one refunded fact")
			}

			requireCommercialRefusal(t, ctx, f, s, DecisionRefunded)
		})
	}
}

// Through Scan, on both routes, a credential that names no ticket or differs from the
// locked row in one field is refused as ErrTicketCredential and writes nothing. Each
// case changes one field of a genuine credential on its own ticket. On the pass route
// the wrong slot is another pass slot, so the input still dispatches to admitPass.
// The genuine credential then admits on the expected route, which proves the fixture.
func TestLiveScanRefusesAMismatchedCredential(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(in *ScanInput, otherSlot uuid.UUID)
	}{
		{"absent ticket", func(in *ScanInput, _ uuid.UUID) { in.TicketID = uuid.New() }},
		{"order", func(in *ScanInput, _ uuid.UUID) { in.OrderID = uuid.New() }},
		{"organizer", func(in *ScanInput, _ uuid.UUID) { in.OrganizerID = uuid.New() }},
		{"slot", func(in *ScanInput, otherSlot uuid.UUID) { in.SlotID = otherSlot }},
	}
	for _, path := range livePaths {
		t.Run(path.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()
			f := newLiveFixture(t, ctx)
			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					_, _, seeds := liveOrder(t, ctx, f, path.pass, 1)
					s := seeds[0]
					otherSlot := uuid.New()
					// Only the wrong-slot case uses the other pass slot (TKT-620 R3-4).
					if path.pass && tc.name == "slot" {
						if err := f.st.UpsertSlotPolicy(ctx, uuid.New(), SlotPolicy{SlotID: otherSlot, OrganizerID: s.id.OrganizerID, Policy: ReEntryPolicy{Mode: "multi"}}); err != nil {
							t.Fatal(err)
						}
					}
					in := liveEntry(s)
					tc.mutate(&in, otherSlot)
					result, err := f.st.Scan(ctx, in)
					if !errors.Is(err, ErrTicketCredential) {
						t.Fatalf("result=%+v err=%v, want ErrTicketCredential", result, err)
					}
					requireNoLiveAdmission(t, ctx, f.db, s.ticketID)

					result, err = f.st.Scan(ctx, liveEntry(s))
					if err != nil {
						t.Fatal(err)
					}
					if !result.Accepted || result.Decision != DecisionAccepted {
						t.Fatalf("the genuine credential: accepted=%t decision=%q, want accepted", result.Accepted, result.Decision)
					}
					admission := "redeemed"
					if path.pass {
						admission = "entry"
					}
					if n := countEvents(t, ctx, f.db, s.ticketID, admission); n != 1 {
						t.Fatalf("%s events = %d, want 1 on the %s route", admission, n, path.name)
					}
				})
			}
		})
	}
}
