package emission

import (
	"context"
	"log/slog"
	"time"

	"github.com/google/uuid"

	"ticketing/services/catalog/internal/store"
)

const (
	// RelayInterval is the time between two passes.
	RelayInterval = 15 * time.Second
	// relayGrace leaves a new transition to its handler, which sends the event at once.
	relayGrace = 15 * time.Second
	relayPage  = 100
	// relaySendTimeout limits one row, so an outage of NATS does not hold a pass on it.
	relaySendTimeout = 5 * time.Second
)

// OwedStore lists the rows that owe an event for longer than a grace period, in id order after a given id.
type OwedStore interface {
	ListOwedPerformances(ctx context.Context, grace time.Duration, after uuid.UUID, limit int) ([]store.OwedPerformance, error)
	ListOwedSeatMaps(ctx context.Context, grace time.Duration, after uuid.UUID, limit int) ([]store.SeatMap, error)
}

// Relay sends the owed events that no handler sent. Without it, a performance whose handler stopped after the commit is
// public but has no inventory until somebody publishes it again.
type Relay struct {
	owed     OwedStore
	emitter  *Emitter
	interval time.Duration
	log      *slog.Logger
}

func NewRelay(owed OwedStore, emitter *Emitter, interval time.Duration, log *slog.Logger) *Relay {
	return &Relay{owed: owed, emitter: emitter, interval: interval, log: log}
}

// Run makes a pass at once, because a restart is when a crash left something, and then one at each interval.
func (r *Relay) Run(ctx context.Context) {
	ticker := time.NewTicker(r.interval)
	defer ticker.Stop()
	for {
		r.Pass(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// Pass tries each owed row once and returns the number of rows that owe nothing more. A row that fails does not stop
// the rows after it: the next page starts after its id, and the next pass tries it again.
func (r *Relay) Pass(ctx context.Context) int {
	sent := relayPages(ctx, r, "performances", r.owed.ListOwedPerformances,
		func(o store.OwedPerformance) uuid.UUID { return o.Performance.ID },
		func(ctx context.Context, o store.OwedPerformance) error {
			_, err := r.emitter.Performance(ctx, o.Performance, o.Owed)
			return err
		})
	sent += relayPages(ctx, r, "seat maps", r.owed.ListOwedSeatMaps,
		func(m store.SeatMap) uuid.UUID { return m.ID }, r.emitter.SeatMap)
	if sent > 0 {
		r.log.WarnContext(ctx, "sent domain events that a handler left owed", "rows", sent)
	}
	return sent
}

func relayPages[T any](ctx context.Context, r *Relay, kind string,
	list func(context.Context, time.Duration, uuid.UUID, int) ([]T, error), id func(T) uuid.UUID, emit func(context.Context, T) error) int {
	sent, after := 0, uuid.Nil
	for {
		rows, err := list(ctx, relayGrace, after, relayPage)
		if err != nil {
			if ctx.Err() == nil {
				r.log.ErrorContext(ctx, "list owed domain events", "kind", kind, "err", err)
			}
			return sent
		}
		for _, row := range rows {
			if ctx.Err() != nil {
				return sent
			}
			after = id(row)
			sendCtx, cancel := context.WithTimeout(ctx, relaySendTimeout)
			if emit(sendCtx, row) == nil {
				sent++
			}
			cancel()
		}
		if len(rows) < relayPage {
			return sent
		}
	}
}
