package reversal

import (
	"context"
	"errors"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"

	"ticketing/services/commerce/internal/store"
	"ticketing/shared/obs"
)

// These tests cover the runner's decisions against fakes: what it finishes, releases and abandons, and what a shutdown
// does. Eligibility, the lease, the claim fence, the backoff, progress and parking are SQL, and the store's PostgreSQL
// tests cover them. A fake that repeats that SQL would only agree with itself.

type released struct {
	id                                         uuid.UUID
	ticketsAtClaim, capacityAtClaim, isRefused bool
	cause                                      string
}

// calls is what one queue received.
type calls struct {
	limit, claims int
	released      []released
	finished      []uuid.UUID
	abandoned     []uuid.UUID
	detached      []bool // for each abandon: did its context have its own deadline?
}

type fakeQueue[T any] struct {
	calls
	next     func(limit int) []T
	claimErr error
}

func (q *fakeQueue[T]) Claim(_ context.Context, limit int, _ time.Duration) ([]T, error) {
	q.claims++
	q.limit = limit
	if q.claimErr != nil || q.next == nil {
		return nil, q.claimErr
	}
	return q.next(limit), nil
}

// Each write fails on an ended context, as the real one does.
func (q *fakeQueue[T]) Release(ctx context.Context, _, id, _ uuid.UUID, tickets, capacity, refused bool, cause string) error {
	if ctx.Err() == nil {
		q.released = append(q.released, released{id, tickets, capacity, refused, cause})
	}
	return ctx.Err()
}

func (q *fakeQueue[T]) Finish(ctx context.Context, _, id, _ uuid.UUID) error {
	if ctx.Err() == nil {
		q.finished = append(q.finished, id)
	}
	return ctx.Err()
}

func (q *fakeQueue[T]) Abandon(ctx context.Context, _, id, _ uuid.UUID) error {
	if ctx.Err() == nil {
		q.abandoned = append(q.abandoned, id)
		_, ownDeadline := ctx.Deadline()
		q.detached = append(q.detached, ownDeadline)
	}
	return ctx.Err()
}

// units is each shared unit. It answers what the test says.
type units struct {
	drive func(claim) result
	seen  []claim
}

func (u *units) do(c claim) result {
	u.seen = append(u.seen, c)
	if u.drive == nil {
		return result{ticketsDone: c.ticketsDone, capacityDone: c.capacityDone}
	}
	return u.drive(c)
}

func (u *units) DriveReversal(_ context.Context, in store.Refund) store.Refund {
	out := u.do(claim{org: in.OrganizerID, id: in.ID, ticketsDone: in.TicketsVoided, capacityDone: in.CapacityReturned})
	in.TicketsVoided, in.CapacityReturned, in.ReversalRefused = out.ticketsDone, out.capacityDone, out.refused
	return in
}

func (u *units) DriveVoid(_ context.Context, in store.OrderVoid) store.OrderVoid {
	out := u.do(claim{org: in.OrganizerID, id: in.ID, ticketsDone: in.TicketsVoided, capacityDone: in.CapacityReturned})
	in.TicketsVoided, in.CapacityReturned, in.ReversalRefused = out.ticketsDone, out.capacityDone, out.refused
	return in
}

func (u *units) DriveExchange(_ context.Context, in store.ExchangeSwitch) store.ExchangeSwitch {
	out := u.do(claim{org: in.OrganizerID, id: in.ID, ticketsDone: in.TicketsExchanged, capacityDone: in.CapacityReturned})
	in.TicketsExchanged, in.CapacityReturned, in.ReversalRefused = out.ticketsDone, out.capacityDone, out.refused
	return in
}

func refundRow(c claim) store.ClaimedReversal {
	return store.ClaimedReversal{ClaimID: c.claimID, Refund: store.Refund{ID: c.id, OrganizerID: c.org, TicketsVoided: c.ticketsDone, CapacityReturned: c.capacityDone}}
}

func voidRow(c claim) store.ClaimedVoid {
	return store.ClaimedVoid{ClaimID: c.claimID, Void: store.OrderVoid{ID: c.id, OrganizerID: c.org, TicketsVoided: c.ticketsDone, CapacityReturned: c.capacityDone}}
}

func exchangeRow(c claim) store.ClaimedExchangeReversal {
	return store.ClaimedExchangeReversal{ClaimID: c.claimID, Exchange: store.ExchangeSwitch{ID: c.id, OrganizerID: c.org, TicketsExchanged: c.ticketsDone, CapacityReturned: c.capacityDone}}
}

// table is one of the three queues, with its rows given as claims.
type table struct {
	name, waiting string
	run           func(ctx context.Context, batch int, u *units, next func(limit int) []claim) (calls, int)
}

func runQueue[T any](build func(*fakeQueue[T], *units, int) *Runner, row func(claim) T) func(context.Context, int, *units, func(int) []claim) (calls, int) {
	return func(ctx context.Context, batch int, u *units, next func(int) []claim) (calls, int) {
		q := &fakeQueue[T]{next: func(limit int) []T {
			var rows []T
			for _, c := range next(limit) {
				rows = append(rows, row(c))
			}
			return rows
		}}
		done := build(q, u, batch).RunOnce(ctx)
		return q.calls, done
	}
}

func tables() []table {
	return []table{
		{"refund", "ticket voiding outstanding", runQueue(func(q *fakeQueue[store.ClaimedReversal], u *units, batch int) *Runner {
			return New(q, &fakeQueue[store.ClaimedVoid]{}, u, time.Minute, batch, time.Minute, nil)
		}, refundRow)},
		{"void", "ticket voiding outstanding", runQueue(func(q *fakeQueue[store.ClaimedVoid], u *units, batch int) *Runner {
			return New(&fakeQueue[store.ClaimedReversal]{}, q, u, time.Minute, batch, time.Minute, nil)
		}, voidRow)},
		{"exchange", "awaiting access switch confirmation", runQueue(func(q *fakeQueue[store.ClaimedExchangeReversal], u *units, batch int) *Runner {
			return NewExchanges(q, u, time.Minute, batch, time.Minute, nil)
		}, exchangeRow)},
	}
}

func eachTable(t *testing.T, test func(t *testing.T, tb table)) {
	t.Helper()
	for _, tb := range tables() {
		t.Run(tb.name, func(t *testing.T) { test(t, tb) })
	}
}

func outstanding(ticketsDone bool) claim {
	return claim{org: uuid.New(), id: uuid.New(), claimID: uuid.New(), ticketsDone: ticketsDone}
}

// batches gives the batches in order, and then an empty queue.
func batches(rows ...[]claim) func(int) []claim {
	return func(int) []claim {
		if len(rows) == 0 {
			return nil
		}
		next := rows[0]
		rows = rows[1:]
		return next
	}
}

// A row is finished only when both obligations are discharged. Otherwise it is released with the state AT CLAIM TIME,
// the cause and the refusal, because the store derives the progress and the parking from them.
func TestTheRunnerRecordsWhatADriveAchieved(t *testing.T) {
	eachTable(t, func(t *testing.T, tb table) {
		for name, tc := range map[string]struct {
			ticketsAtClaim bool
			after          result
			cause          string // empty: the row is complete
		}{
			"both discharged":             {false, result{ticketsDone: true, capacityDone: true}, ""},
			"the last one discharged":     {true, result{ticketsDone: true, capacityDone: true}, ""},
			"nothing discharged":          {false, result{}, tb.waiting},
			"only the tickets":            {false, result{ticketsDone: true}, "capacity return outstanding"},
			"the capacity still fails":    {true, result{ticketsDone: true}, "capacity return outstanding"},
			"the capacity is refused":     {true, result{ticketsDone: true, refused: true}, "capacity return outstanding"},
			"the tickets are refused":     {false, result{refused: true}, tb.waiting},
			"a unit that breaks its rule": {false, result{capacityDone: true}, tb.waiting}, // see the next test
		} {
			t.Run(name, func(t *testing.T) {
				c := outstanding(tc.ticketsAtClaim)
				got, done := tb.run(context.Background(), 8, &units{drive: func(claim) result { return tc.after }}, batches([]claim{c}))
				if len(got.abandoned) != 0 {
					t.Errorf("abandoned = %v", got.abandoned)
				}
				if tc.cause == "" {
					if done != 1 || !slices.Equal(got.finished, []uuid.UUID{c.id}) || len(got.released) != 0 {
						t.Errorf("done = %d, finished = %v, released = %+v; want the row finished", done, got.finished, got.released)
					}
					return
				}
				want := []released{{c.id, tc.ticketsAtClaim, false, tc.after.refused, tc.cause}}
				if done != 0 || len(got.finished) != 0 || !slices.Equal(got.released, want) {
					t.Errorf("done = %d, finished = %v, released = %+v; want %+v", done, got.finished, got.released, want)
				}
			})
		}
	})
}

// THE SAFETY TEST (ADR-038 §1, ADR-063 §2). A row whose tickets can still admit is never complete, also when its
// capacity came back. The real units refuse to produce that state, so the fake must, or a runner that forgot the ticket
// half would still pass.
func TestARowWhoseTicketsCanAdmitIsNeverComplete(t *testing.T) {
	eachTable(t, func(t *testing.T, tb table) {
		got, done := tb.run(context.Background(), 8, &units{drive: func(claim) result { return result{capacityDone: true} }}, batches([]claim{outstanding(false)}))
		if done != 0 || len(got.finished) != 0 || len(got.released) != 1 || got.released[0].cause != tb.waiting {
			t.Errorf("done = %d, finished = %v, released = %+v", done, got.finished, got.released)
		}
	})
}

// Two organizers can hold the same id: each primary key includes the organizer.
func TestTwoOrganizersWithOneIDAreBothDriven(t *testing.T) {
	eachTable(t, func(t *testing.T, tb table) {
		one, two := outstanding(true), outstanding(true)
		two.id = one.id
		u := &units{}
		got, _ := tb.run(context.Background(), 8, u, batches([]claim{one, two}))
		if len(u.seen) != 2 || len(got.abandoned) != 0 {
			t.Errorf("drove %d row(s) and abandoned %v, want both driven", len(u.seen), got.abandoned)
		}
	})
}

// A released row can be due again before the pass ends. A second drive in the same pass would spend its attempts, and
// could park it. It is handed back on the caller's context, because this is not a shutdown.
func TestARowIsDrivenOnceInAPass(t *testing.T) {
	eachTable(t, func(t *testing.T, tb table) {
		c := outstanding(false)
		u := &units{}
		got, _ := tb.run(context.Background(), 1, u, batches([]claim{c}, []claim{c}, []claim{c}))
		if len(u.seen) != 1 || len(got.released) != 1 {
			t.Errorf("drives = %d, releases = %d, want 1 and 1", len(u.seen), len(got.released))
		}
		if len(got.abandoned) == 0 || slices.Contains(got.detached, true) {
			t.Errorf("abandoned = %v, detached = %v; want the repeated claim handed back on the caller's context", got.abandoned, got.detached)
		}
	})
}

func TestAFullBatchIsFollowedByAnotherClaimAndAShortOneIsNot(t *testing.T) {
	eachTable(t, func(t *testing.T, tb table) {
		if got, _ := tb.run(context.Background(), 1, &units{}, batches([]claim{outstanding(true)}, []claim{outstanding(true)})); got.claims != 3 {
			t.Errorf("two full batches: %d claims, want 3", got.claims)
		}
		if got, _ := tb.run(context.Background(), 8, &units{}, batches([]claim{outstanding(true)})); got.claims != 1 || got.limit != 8 {
			t.Errorf("a short batch: %d claims with limit %d, want 1 with limit 8", got.claims, got.limit)
		}
	})
}

// The number is written here on purpose: a test against the constant would move with it.
func TestAPassEndsAgainstAQueueThatNeverEmpties(t *testing.T) {
	eachTable(t, func(t *testing.T, tb table) {
		got, _ := tb.run(context.Background(), 2, &units{}, func(limit int) []claim {
			var rows []claim
			for range limit {
				rows = append(rows, outstanding(true))
			}
			return rows
		})
		if got.claims != 64 {
			t.Errorf("%d claims, want 64", got.claims)
		}
	})
}

// A shutdown hands each undriven claim back at once, on its own context, so the row does not wait for the lease.
func TestAShutdownHandsBackTheClaimsThatItDidNotDrive(t *testing.T) {
	eachTable(t, func(t *testing.T, tb table) {
		first, second, third := outstanding(false), outstanding(false), outstanding(false)
		ctx, cancel := context.WithCancel(context.Background())
		u := &units{drive: func(claim) result { cancel(); return result{} }}
		got, _ := tb.run(ctx, 8, u, batches([]claim{first, second, third}))
		if len(u.seen) != 1 || !slices.Equal(got.abandoned, []uuid.UUID{second.id, third.id}) || slices.Contains(got.detached, false) {
			t.Errorf("drives = %d, abandoned = %v, detached = %v", len(u.seen), got.abandoned, got.detached)
		}
	})
}

// The shutdown can also end the context of the write that ends a drive. The claim must still end.
func TestAShutdownDuringADriveStillEndsTheClaim(t *testing.T) {
	eachTable(t, func(t *testing.T, tb table) {
		for _, complete := range []bool{true, false} {
			ctx, cancel := context.WithCancel(context.Background())
			u := &units{drive: func(claim) result { cancel(); return result{ticketsDone: true, capacityDone: complete} }}
			got, _ := tb.run(ctx, 8, u, batches([]claim{outstanding(false)}))
			if finished := len(got.finished) == 1; finished != complete || (len(got.released) == 1) == complete {
				t.Errorf("complete = %t: finished = %v, released = %+v", complete, got.finished, got.released)
			}
		}
	})
}

// One queue that cannot be read must not stop the other queue of the same runner.
func TestAFailedRefundClaimDoesNotStopTheVoids(t *testing.T) {
	refunds := &fakeQueue[store.ClaimedReversal]{claimErr: errors.New("database is down")}
	c := outstanding(true)
	voids := &fakeQueue[store.ClaimedVoid]{next: func() func(int) []store.ClaimedVoid {
		next := batches([]claim{c})
		return func(limit int) []store.ClaimedVoid {
			var rows []store.ClaimedVoid
			for _, c := range next(limit) {
				rows = append(rows, voidRow(c))
			}
			return rows
		}
	}()}
	u := &units{drive: func(claim) result { return result{ticketsDone: true, capacityDone: true} }}
	if done := New(refunds, voids, u, time.Minute, 8, time.Minute, nil).RunOnce(context.Background()); done != 1 || refunds.claims != 1 || !slices.Equal(voids.finished, []uuid.UUID{c.id}) {
		t.Errorf("done = %d, refund claims = %d, finished voids = %v", done, refunds.claims, voids.finished)
	}
}

// The claim token protects the database write only. A lease that ends too early lets a second replica repeat the calls.
func TestTheLeaseOutlastsItsBatch(t *testing.T) {
	for name, tc := range map[string]struct {
		lease func(int, time.Duration) (time.Duration, error)
		calls int
	}{"refunds": {LeaseFor, 2}, "exchanges": {ExchangeLeaseFor, 1}} {
		for _, batch := range []int{1, 8, 16, 64} {
			worst := time.Duration(batch*tc.calls) * obs.ClientTimeout
			if got, err := tc.lease(batch, obs.ClientTimeout); err != nil || got <= worst {
				t.Errorf("%s, batch %d: lease = %s err=%v, want more than %s", name, batch, got, err, worst)
			}
		}
	}
}

func TestRunDrivesAtOnceAndAtEachInterval(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		q := &fakeQueue[store.ClaimedExchangeReversal]{}
		ctx, cancel := context.WithCancel(t.Context())
		go NewExchanges(q, &units{}, time.Minute, 8, time.Minute, nil).Run(ctx)
		synctest.Wait()
		first := q.claims
		time.Sleep(2 * time.Minute)
		synctest.Wait()
		cancel()
		if first != 1 || q.claims != 3 {
			t.Errorf("claims at the start = %d and after two intervals = %d, want 1 and 3", first, q.claims)
		}
	})
}
