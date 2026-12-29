//go:build smoke

package store

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
)

// gatePath is one production path that appends an admission under the scanner's occurrence id.
type gatePath struct {
	name string
	pass bool // the slot sells passes
	// admitted: the ticket already holds an admission, so the path appends duplicate_admit
	admitted bool
	record   func(context.Context, *Postgres, seeded, uuid.UUID) error
}

func gatePaths() []gatePath {
	live := func(ctx context.Context, st *Postgres, s seeded, occ uuid.UUID) error {
		_, err := st.Scan(ctx, scanInput(s, occ, AdmissionEntry, deviceTime()))
		return err
	}
	reconcile := func(ctx context.Context, st *Postgres, s seeded, occ uuid.UUID) error {
		_, err := st.ReconcileAdmission(ctx, s.reconcileInput(occ, deviceTime()))
		return err
	}
	return []gatePath{
		{name: "live single", record: live},
		{name: "live pass", pass: true, record: live},
		{name: "reconciled redemption", record: reconcile},
		{name: "reconciled duplicate", admitted: true, record: reconcile},
		{name: "reconciled pass", pass: true, record: reconcile},
	}
}

// Each ticket's lock serializes only its own ticket. When a writer holds the same occurrence id for ANOTHER ticket and
// did not commit yet, the replay check sees nothing, the append waits on the primary key, and the commit makes it a
// unique violation. The caller must receive ErrOccurrenceCollision and not a raw SQLSTATE error. The direct insert
// stands in for the other writer's append, so this trail is never verified.
func TestAnOccurrenceTakenDuringTheAppendIsACollisionOnEachGatePath(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	db := migratedDB(t, ctx)
	st := New(db, testConfig(t))
	for _, path := range gatePaths() {
		t.Run(path.name, func(t *testing.T) {
			mine, other := issueTicket(t, ctx, st, uuid.New()), issueTicket(t, ctx, st, uuid.New())
			if path.pass {
				seedPolicy(t, ctx, st, mine, ReEntryPolicy{Mode: "multi"})
			}
			if path.admitted {
				if err := path.record(ctx, st, mine, uuid.New()); err != nil {
					t.Fatal(err)
				}
			}
			before := countRows(t, ctx, db, `SELECT count(*) FROM lifecycle_events WHERE ticket_id=$1`, mine.ticketID)
			shared := uuid.New()
			competing, err := db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = competing.Rollback() }()
			if _, err = competing.ExecContext(ctx, `INSERT INTO lifecycle_events(id,ticket_id,event_type) VALUES($1,$2,'entry')`, shared, other.ticketID); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() { done <- path.record(ctx, st, mine, shared) }()
			// Commit only when the append really waits. Otherwise the replay check could see the row, which is another case.
			for deadline := time.Now().Add(10 * time.Second); countRows(t, ctx, db, `SELECT count(*) FROM pg_stat_activity
				WHERE datname=current_database() AND wait_event_type='Lock' AND query ILIKE '%INSERT INTO lifecycle_events%'`) == 0; time.Sleep(10 * time.Millisecond) {
				if time.Now().After(deadline) {
					t.Fatal("the append never waited for the other writer")
				}
			}
			if err = competing.Commit(); err != nil {
				t.Fatal(err)
			}
			if err = <-done; !errors.Is(err, ErrOccurrenceCollision) {
				t.Errorf("record = %v, want ErrOccurrenceCollision", err)
			}
			if after := countRows(t, ctx, db, `SELECT count(*) FROM lifecycle_events WHERE ticket_id=$1`, mine.ticketID); after != before {
				t.Errorf("the refused occurrence changed the ticket's events: %d, want %d", after, before)
			}
		})
	}
}

// Two calls with one occurrence id for one ticket append one event, the loser gets no error, and the trail verifies.
func TestConcurrentCallsWithOneOccurrenceAppendOnceOnEachGatePath(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	db := migratedDB(t, ctx)
	cfg := testConfig(t)
	st := New(db, cfg)
	for _, path := range gatePaths() {
		t.Run(path.name, func(t *testing.T) {
			s := issueTicket(t, ctx, st, uuid.New())
			if path.pass {
				seedPolicy(t, ctx, st, s, ReEntryPolicy{Mode: "multi"})
			}
			if path.admitted {
				if err := path.record(ctx, st, s, uuid.New()); err != nil {
					t.Fatal(err)
				}
			}
			before := countRows(t, ctx, db, `SELECT count(*) FROM lifecycle_events WHERE ticket_id=$1`, s.ticketID)
			occ := uuid.New()
			errs := make([]error, 2)
			var wg sync.WaitGroup
			for i := range errs {
				wg.Go(func() { errs[i] = path.record(ctx, st, s, occ) })
			}
			wg.Wait()
			if err := errors.Join(errs...); err != nil {
				t.Errorf("concurrent calls: %v", err)
			}
			if after := countRows(t, ctx, db, `SELECT count(*) FROM lifecycle_events WHERE ticket_id=$1`, s.ticketID); after != before+1 {
				t.Errorf("%d events, want %d", after, before+1)
			}
		})
	}
	if err := New(db, verifyOnlyConfig(t, cfg)).VerifyLifecycle(ctx, VerifyOptions{RequireCoverage: true}); err != nil {
		t.Errorf("verify: %v", err)
	}
}

// The live single path has its own test, because an old scanner may send no occurrence id there.
func TestPassAndReconcilePathsRefuseAnInvalidOccurrence(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	db := migratedDB(t, ctx)
	st := New(db, testConfig(t))
	s := issueTicket(t, ctx, st, uuid.New())
	seedPolicy(t, ctx, st, s, ReEntryPolicy{Mode: "multi"})
	notV4 := uuid.NewSHA1(uuid.NameSpaceOID, []byte("gate:entry"))
	reconcile := func(occ uuid.UUID, at time.Time, eventType AdmissionEventType) error {
		in := s.reconcileInput(occ, at)
		in.Type = eventType
		_, err := st.ReconcileAdmission(ctx, in)
		return err
	}
	scan := func(occ uuid.UUID, at time.Time, eventType AdmissionEventType) error {
		_, err := st.Scan(ctx, scanInput(s, occ, eventType, at))
		return err
	}
	for name, err := range map[string]error{
		"reconcile without an id":        reconcile(uuid.Nil, deviceTime(), AdmissionEntry),
		"reconcile with a SHA-1 id":      reconcile(notV4, deviceTime(), AdmissionEntry),
		"reconcile without a time":       reconcile(uuid.New(), time.Time{}, AdmissionEntry),
		"reconcile of a duplicate_admit": reconcile(uuid.New(), deviceTime(), AdmissionDuplicateAdmit),
		"reconcile of a redeemed event":  reconcile(uuid.New(), deviceTime(), "redeemed"),
		"pass scan with a SHA-1 id":      scan(notV4, deviceTime(), AdmissionEntry),
		"pass scan without a time":       scan(uuid.New(), time.Time{}, AdmissionEntry),
		"pass scan of a duplicate_admit": scan(uuid.New(), deviceTime(), AdmissionDuplicateAdmit),
		"pass scan of a redeemed event":  scan(uuid.New(), deviceTime(), "redeemed"),
	} {
		if err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
	if n := countRows(t, ctx, db, `SELECT count(*) FROM lifecycle_events WHERE ticket_id=$1`, s.ticketID); n != 1 {
		t.Errorf("%d events, want only the issue", n)
	}
}

// An occurrence id that another ticket holds on the QUARANTINE side is a collision too, for a live degraded admission and for
// a recording. Without the ticket check, one ticket would get the answer of the other, and the gate would open.
func TestAQuarantinedOccurrenceOfAnotherTicketIsACollisionOnEachGatePath(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	db := migratedDB(t, ctx)
	st := New(db, testConfig(t))
	for _, side := range []struct {
		name   string
		record func(seeded, uuid.UUID) error
	}{
		{"live degraded admission", func(s seeded, occ uuid.UUID) error {
			_, err := st.Scan(ctx, scanInput(s, occ, AdmissionEntry, deviceTime()))
			return err
		}},
		{"reconciled occurrence", func(s seeded, occ uuid.UUID) error {
			_, err := st.ReconcileAdmission(ctx, s.reconcileInput(occ, deviceTime()))
			return err
		}},
	} {
		for _, path := range gatePaths() {
			t.Run(side.name+"/"+path.name, func(t *testing.T) {
				mine, other := issueTicket(t, ctx, st, uuid.New()), issueTicket(t, ctx, st, uuid.New())
				if path.pass {
					seedPolicy(t, ctx, st, mine, ReEntryPolicy{Mode: "multi"})
				}
				corruptChain(t, ctx, db, other.ticketID)
				shared := uuid.New()
				if err := side.record(other, shared); err != nil {
					t.Fatal(err)
				}
				if n := countRows(t, ctx, db, `SELECT count(*) FROM lifecycle_integrity_quarantine WHERE occurrence_id=$1 AND ticket_id=$2`, shared, other.ticketID); n != 1 {
					t.Fatalf("quarantine rows of the other ticket = %d, want 1: the fixture does not hold", n)
				}
				before := countRows(t, ctx, db, `SELECT count(*) FROM lifecycle_events WHERE ticket_id=$1`, mine.ticketID)
				if err := path.record(ctx, st, mine, shared); !errors.Is(err, ErrOccurrenceCollision) {
					t.Errorf("record = %v, want ErrOccurrenceCollision", err)
				}
				if after := countRows(t, ctx, db, `SELECT count(*) FROM lifecycle_events WHERE ticket_id=$1`, mine.ticketID); after != before {
					t.Errorf("the refused occurrence changed the ticket's events: %d, want %d", after, before)
				}
			})
		}
	}
}
