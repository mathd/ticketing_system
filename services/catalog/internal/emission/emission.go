// Package emission sends the domain events that a committed Catalog transition owes (ADR-009, ADR-018).
//
// A transition commits first, and its row then owes the event until a marker says that the stream has it. The handler
// sends the event at once. The Relay sends what the handler did not: a crash, a disconnected caller or a NATS outage can
// come between the commit and the marker. Both use the Emitter, so they keep the same order.
//
// Delivery is at least once. The event ids are deterministic, and consumers ignore an id that they know, so it does no
// harm when the handler and the relay, or two relays, send the same event.
package emission

import (
	"context"
	"log/slog"

	"github.com/google/uuid"

	"ticketing/services/catalog/internal/events"
	"ticketing/services/catalog/internal/store"
)

// Event names an owed event in a log line and in the caller's answer.
type Event string

const (
	Publication Event = "publication"
	Closure     Event = "closure"
	Archive     Event = "archive"
)

// Marker records that the stream has an event.
type Marker interface {
	MarkPerformanceEventEmitted(ctx context.Context, id uuid.UUID) error
	MarkPerformanceArchiveEmitted(ctx context.Context, id uuid.UUID) error
	MarkClosureEmitted(ctx context.Context, id uuid.UUID, version int32) error
	MarkSeatMapEventEmitted(ctx context.Context, id uuid.UUID) error
}

type Emitter struct {
	pub  events.Publisher
	mark Marker
	log  *slog.Logger
}

func New(pub events.Publisher, mark Marker, log *slog.Logger) *Emitter {
	return &Emitter{pub: pub, mark: mark, log: log}
}

// Performance sends the events that p owes, in the order of the slot's life: publication, closure, archive. A consumer
// thus never sees a closure or an archive of a slot that it does not know. It stops at the first event that the stream
// did not accept, logs it and names it: that event and the ones after it are still owed.
func (e *Emitter) Performance(ctx context.Context, p store.Performance, owed store.OwedEvents) (Event, error) {
	closureEvent := e.pub.SlotReopened
	if p.Closure.Status == "closed" {
		closureEvent = e.pub.SlotClosed
	}
	for _, step := range []struct {
		event Event
		owed  bool
		send  func(context.Context, store.Performance) error
		mark  func() error
	}{
		{Publication, owed.Publication, e.pub.PerformancePublished, func() error { return e.mark.MarkPerformanceEventEmitted(ctx, p.ID) }},
		{Closure, owed.Closure, closureEvent, func() error { return e.mark.MarkClosureEmitted(ctx, p.ID, p.Closure.Version) }},
		{Archive, owed.Archive, e.pub.PerformanceArchived, func() error { return e.mark.MarkPerformanceArchiveEmitted(ctx, p.ID) }},
	} {
		if !step.owed {
			continue
		}
		if err := step.send(ctx, p); err != nil {
			e.log.ErrorContext(ctx, "domain event not sent; it is still owed", "event", step.event, "performance_id", p.ID, "err", err)
			return step.event, err
		}
		if err := step.mark(); err != nil {
			// The stream has the event, so the transition is complete. A later attempt sends the same id again.
			e.log.ErrorContext(ctx, "domain event sent but not marked", "event", step.event, "performance_id", p.ID, "err", err)
		}
	}
	return "", nil
}

// SeatMap sends the publication event that m owes.
func (e *Emitter) SeatMap(ctx context.Context, m store.SeatMap) error {
	if err := e.pub.SeatMapPublished(ctx, m); err != nil {
		e.log.ErrorContext(ctx, "domain event not sent; it is still owed", "event", "seat map publication", "seat_map_id", m.ID, "version", m.Version, "err", err)
		return err
	}
	if err := e.mark.MarkSeatMapEventEmitted(ctx, m.ID); err != nil {
		e.log.ErrorContext(ctx, "domain event sent but not marked", "event", "seat map publication", "seat_map_id", m.ID, "err", err)
	}
	return nil
}
