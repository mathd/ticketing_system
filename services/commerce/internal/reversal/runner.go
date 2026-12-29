// Package reversal discharges the obligations that a refund, a comped-order void or an exchange still owes
// (ADR-062, ADR-063).
//
// The request that creates an obligation also tries to discharge it. When a downstream service is not available, the row
// stays outstanding: a voided ticket admits, or capacity stays out of sale. This runner comes back for those rows.
//
// Three tables owe the same two obligations: first the tickets must stop admitting, and then the capacity returns. One
// runner serves them. Each table keeps its own claim SQL, which decides what is due, what an attempt costs and when a
// row parks. That SQL is tested against PostgreSQL in the store package.
//
// The runner composes no reversal of its own. It uses the units that the staff endpoints and the exchange callback use,
// and their ports cannot express a refund or a charge.
package reversal

import (
	"context"
	"log/slog"
	"time"

	"github.com/google/uuid"

	"ticketing/services/commerce/internal/store"
	"ticketing/services/commerce/internal/worklease"
)

// Queue is the outstanding rows of one table, as claims of type T.
type Queue[T any] interface {
	Claim(ctx context.Context, limit int, lease time.Duration) ([]T, error)
	// Release takes the obligations as seen AT CLAIM TIME and finds the progress in SQL against the row as it stands. It
	// takes no `progressed` flag: a staff replay, a cancellation run or the exchange callback can discharge an obligation
	// during the drive, and a verdict from this runner's own view would then park a row that is recovering.
	Release(ctx context.Context, org, id, claimID uuid.UUID, ticketsAtClaim, capacityAtClaim, refused bool, cause string) error
	Finish(ctx context.Context, org, id, claimID uuid.UUID) error
	// Abandon returns a claim that was not driven. It costs no attempt.
	Abandon(ctx context.Context, org, id, claimID uuid.UUID) error
}

// Reverser is the shared refund unit (internal/refunds).
type Reverser interface {
	DriveReversal(ctx context.Context, refund store.Refund) store.Refund
	DriveVoid(ctx context.Context, void store.OrderVoid) store.OrderVoid
}

// Discharger is the shared exchange unit (internal/exchanges). It returns capacity and nothing else.
//
// Only Access can say that the old tickets of an exchange stopped admitting. A runner that wrote that marker itself
// could free a seat whose ticket still admits, which is the one order that oversells (ADR-038 §1, ADR-063 §2). This port
// has no method for the marker, and Queue has none either.
type Discharger interface {
	DriveExchange(ctx context.Context, ex store.ExchangeSwitch) store.ExchangeSwitch
}

const (
	// callsPerRefund is the longest chain of calls for one refund or void: the Access void, then the capacity return.
	callsPerRefund = 2
	// callsPerExchange is one: Access switches the tickets itself, so only the capacity return is left.
	callsPerExchange = 1
	// maxBatchesPerPass bounds one pass, so a queue that never empties cannot hold the runner. The next tick takes the rest.
	maxBatchesPerPass = 64
)

// LeaseFor sizes the lease of a refund batch from the timeout of the service client.
func LeaseFor(batch int, callTimeout time.Duration) (time.Duration, error) {
	return leaseFor(batch, callsPerRefund, callTimeout)
}

// ExchangeLeaseFor is LeaseFor for an exchange batch.
func ExchangeLeaseFor(batch int, callTimeout time.Duration) (time.Duration, error) {
	return leaseFor(batch, callsPerExchange, callTimeout)
}

func leaseFor(batch, calls int, callTimeout time.Duration) (time.Duration, error) {
	if batch <= 0 {
		batch = 1
	}
	if callTimeout <= 0 {
		callTimeout = 30 * time.Second
	}
	return worklease.ForBatch(batch, calls, callTimeout, 60*time.Second)
}

// Runner drives one or more queues.
type Runner struct {
	queues   []func(context.Context, *Runner) int
	interval time.Duration
	batch    int
	lease    time.Duration
	log      *slog.Logger
}

// New returns the runner of refunds and comped-order voids.
func New(refunds Queue[store.ClaimedReversal], voids Queue[store.ClaimedVoid], rev Reverser,
	interval time.Duration, batch int, lease time.Duration, log *slog.Logger) *Runner {
	return newRunner(interval, batch, lease, log,
		source[store.ClaimedReversal]{
			name: "reversal", queue: refunds, waiting: "ticket voiding outstanding",
			claim: func(c store.ClaimedReversal) claim {
				return claim{c.Refund.OrganizerID, c.Refund.ID, c.ClaimID, c.Refund.TicketsVoided, c.Refund.CapacityReturned}
			},
			drive: func(ctx context.Context, c store.ClaimedReversal) result {
				after := rev.DriveReversal(ctx, c.Refund)
				return result{after.TicketsVoided, after.CapacityReturned, after.ReversalRefused}
			},
		}.pass,
		source[store.ClaimedVoid]{
			name: "void", queue: voids, waiting: "ticket voiding outstanding",
			claim: func(c store.ClaimedVoid) claim {
				return claim{c.Void.OrganizerID, c.Void.ID, c.ClaimID, c.Void.TicketsVoided, c.Void.CapacityReturned}
			},
			drive: func(ctx context.Context, c store.ClaimedVoid) result {
				after := rev.DriveVoid(ctx, c.Void)
				return result{after.TicketsVoided, after.CapacityReturned, after.ReversalRefused}
			},
		}.pass)
}

// NewExchanges returns the runner of settled exchanges. It is the backstop of the tickets-switched callback, which
// normally discharges the exchange at once. It has its own runner, so a slow Access does not delay it.
func NewExchanges(exchanges Queue[store.ClaimedExchangeReversal], d Discharger,
	interval time.Duration, batch int, lease time.Duration, log *slog.Logger) *Runner {
	return newRunner(interval, batch, lease, log,
		source[store.ClaimedExchangeReversal]{
			// The store charges no attempt for a row that waits for Access, and it reads that from the row, not from this cause.
			name: "exchange", queue: exchanges, waiting: "awaiting access switch confirmation",
			claim: func(c store.ClaimedExchangeReversal) claim {
				return claim{c.Exchange.OrganizerID, c.Exchange.ID, c.ClaimID, c.Exchange.TicketsExchanged, c.Exchange.CapacityReturned}
			},
			drive: func(ctx context.Context, c store.ClaimedExchangeReversal) result {
				after := d.DriveExchange(ctx, c.Exchange)
				return result{after.TicketsExchanged, after.CapacityReturned, after.ReversalRefused}
			},
		}.pass)
}

func newRunner(interval time.Duration, batch int, lease time.Duration, log *slog.Logger, queues ...func(context.Context, *Runner) int) *Runner {
	if interval <= 0 {
		interval = time.Minute
	}
	if batch <= 0 {
		batch = 16
	}
	if log == nil {
		log = slog.Default()
	}
	return &Runner{queues: queues, interval: interval, batch: batch, lease: lease, log: log}
}

// Run drives until ctx ends.
func (r *Runner) Run(ctx context.Context) {
	worklease.Every(ctx, r.interval, func(ctx context.Context) { r.RunOnce(ctx) })
}

// RunOnce drains each queue in bounded batches and returns how many reversals it completed.
func (r *Runner) RunOnce(ctx context.Context) int {
	done := 0
	for _, pass := range r.queues {
		done += pass(ctx, r)
	}
	return done
}

// claim is a claimed row: its identity and the obligations that were discharged at claim time.
type claim struct {
	org, id, claimID          uuid.UUID
	ticketsDone, capacityDone bool
}

// result is what a drive saw. refused means that a downstream answered that it will not do the work.
type result struct {
	ticketsDone, capacityDone, refused bool
}

// rowKey identifies a row in a pass. The primary key of each table includes the organizer, so the id alone could make
// one organizer's row hide another's.
type rowKey struct{ org, id uuid.UUID }

// source is one queue and what the runner must know about its rows.
type source[T any] struct {
	name    string
	queue   Queue[T]
	waiting string // the recorded cause while the tickets can still admit
	claim   func(T) claim
	drive   func(context.Context, T) result
}

func (s source[T]) pass(ctx context.Context, r *Runner) int {
	return worklease.Drain(ctx, worklease.Adapter[T, rowKey]{
		Claim: s.queue.Claim,
		Key: func(row T) rowKey {
			c := s.claim(row)
			return rowKey{c.org, c.id}
		},
		Process: func(ctx context.Context, row T) bool { return s.settle(ctx, r.log, s.claim(row), s.drive(ctx, row)) },
		Abandon: func(ctx context.Context, row T) error {
			c := s.claim(row)
			return s.queue.Abandon(ctx, c.org, c.id, c.claimID)
		},
		Batch: r.batch, Lease: r.lease, MaxBatchesPerPass: maxBatchesPerPass, Log: r.log, Name: s.name,
	})
}

// settle records what one drive achieved and reports whether the reversal is complete.
//
// Commerce cannot see why a downstream refused. A row that can never complete is thus found because it makes no
// progress, and the store decides that.
func (s source[T]) settle(ctx context.Context, log *slog.Logger, c claim, after result) bool {
	ctx, cancel := worklease.WriteContext(ctx)
	defer cancel()
	if after.ticketsDone && after.capacityDone {
		if err := s.queue.Finish(ctx, c.org, c.id, c.claimID); err != nil {
			log.ErrorContext(ctx, "finish reversal claim", "queue", s.name, "id", c.id, "err", err)
		}
		return true
	}
	cause := s.waiting
	if after.ticketsDone {
		cause = "capacity return outstanding"
	}
	if err := s.queue.Release(ctx, c.org, c.id, c.claimID, c.ticketsDone, c.capacityDone, after.refused, cause); err != nil {
		log.ErrorContext(ctx, "release reversal claim", "queue", s.name, "id", c.id, "err", err)
	}
	return false
}
