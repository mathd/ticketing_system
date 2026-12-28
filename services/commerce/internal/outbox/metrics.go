package outbox

import (
	"context"

	"go.opentelemetry.io/otel/metric"

	"ticketing/services/commerce/internal/store"
)

// ObserveMetrics registers the backlog gauges of the completion outbox (ADR-016, amendment of 2026-12-28).
// They are observability and not a gate: they never change readiness.
func (d *Drainer) ObserveMetrics(meter metric.Meter) error {
	owed, err := meter.Int64ObservableGauge("commerce.completion_outbox.owed",
		metric.WithDescription("Completion and exchange events that the broker does not have yet and that the drainer still retries. Nonzero is normal for a few seconds. A sustained value means that NATS does not accept events and buyers wait for tickets."))
	if err != nil {
		return err
	}
	deadLettered, err := meter.Int64ObservableGauge("commerce.completion_outbox.dead_lettered",
		metric.WithDescription("Owed events that the broker rejected and that nothing retries. Each one is a paid order without tickets, or a settled exchange without its switch. These need a person."))
	if err != nil {
		return err
	}
	oldestAge, err := meter.Int64ObservableGauge("commerce.completion_outbox.oldest_age_seconds",
		metric.WithDescription("Age of the oldest event that the broker does not have, dead-lettered events included, from the completion that owes it."))
	if err != nil {
		return err
	}
	_, err = meter.RegisterCallback(func(ctx context.Context, o metric.Observer) error {
		b, err := store.ReadOutboxBacklog(ctx, d.db)
		if err != nil {
			return err
		}
		o.ObserveInt64(owed, b.Owed)
		o.ObserveInt64(deadLettered, b.DeadLettered)
		o.ObserveInt64(oldestAge, b.OldestAgeSeconds)
		return nil
	}, owed, deadLettered, oldestAge)
	return err
}
