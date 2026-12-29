package reversal

import (
	"context"

	"go.opentelemetry.io/otel/metric"

	"ticketing/services/commerce/internal/store"
)

// The gauges make parking visible: a parked row is owed, and nothing drives it (ADR-062 §4). The oldest age is separate
// from the count, because a small old backlog is stuck and a large fresh one is an outage. The gauges are not a gate:
// commerce stays ready when a backlog cannot be read.

type gauge struct{ name, description string }

// ObserveRefunds registers the backlog gauges of refunds and voids.
func ObserveRefunds(meter metric.Meter, read func(context.Context) (store.ReversalBacklog, error)) error {
	return observe(meter, func(ctx context.Context) ([]int64, error) {
		b, err := read(ctx)
		return []int64{b.Outstanding, b.Parked, b.OldestAgeSeconds}, err
	},
		gauge{"commerce.refund.reversal.outstanding", "Completed refunds and comped-order voids whose tickets are not voided or whose capacity is not returned, parked included. Nonzero is normal and transient; sustained nonzero means a downstream is not recovering."},
		gauge{"commerce.refund.reversal.parked", "Outstanding reversals that spent their attempt budget and are no longer retried. These need a human: the obligation is owed and nothing is driving it."},
		gauge{"commerce.refund.reversal.oldest_age_seconds", "Age of the oldest outstanding reversal obligation. A small but old backlog is a different problem from a large fresh one."})
}

// ObserveExchanges registers the backlog gauges of exchanges. `awaiting_switch` counts the rows that this service can
// never complete, because only Access can confirm the switch.
func ObserveExchanges(meter metric.Meter, read func(context.Context) (store.ExchangeReversalBacklog, error)) error {
	return observe(meter, func(ctx context.Context) ([]int64, error) {
		b, err := read(ctx)
		return []int64{b.Outstanding, b.Parked, b.AwaitingSwitch, b.OldestAgeSeconds}, err
	},
		gauge{"commerce.exchange.reversal.outstanding", "Settled exchanges whose tickets are not switched or whose source capacity is not returned, parked included. Nonzero is normal and transient; sustained nonzero means a downstream is not recovering."},
		gauge{"commerce.exchange.reversal.parked", "Outstanding exchange obligations that spent their attempt budget and are no longer retried. These need a human: the obligation is owed and nothing is driving it."},
		gauge{"commerce.exchange.reversal.awaiting_switch", "Settled exchanges access has not confirmed switched. The sweep can NEVER complete these — only access can establish that the old tickets stopped admitting — so they are monitored rather than driven. Sustained nonzero means an access consumer is not delivering order.exchanged."},
		gauge{"commerce.exchange.reversal.oldest_age_seconds", "Age of the oldest outstanding exchange obligation, measured from settlement. A small but old backlog is a different problem from a large fresh one."})
}

// observe registers one gauge for each value that read returns, in the same order.
func observe(meter metric.Meter, read func(context.Context) ([]int64, error), gauges ...gauge) error {
	instruments := make([]metric.Int64ObservableGauge, len(gauges))
	observables := make([]metric.Observable, len(gauges))
	for i, g := range gauges {
		instrument, err := meter.Int64ObservableGauge(g.name, metric.WithDescription(g.description))
		if err != nil {
			return err
		}
		instruments[i], observables[i] = instrument, instrument
	}
	_, err := meter.RegisterCallback(func(ctx context.Context, o metric.Observer) error {
		values, err := read(ctx)
		if err != nil {
			return err
		}
		for i, value := range values {
			o.ObserveInt64(instruments[i], value)
		}
		return nil
	}, observables...)
	return err
}
