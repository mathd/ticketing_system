package reversal

import (
	"context"
	"errors"
	"maps"
	"testing"

	"go.opentelemetry.io/otel/metric"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"ticketing/services/commerce/internal/store"
)

// Dashboards read these names. Each value must reach its own gauge.
func TestEachBacklogValueReachesItsGauge(t *testing.T) {
	refunds := func(err error) func(metric.Meter) error {
		return func(m metric.Meter) error {
			return ObserveRefunds(m, func(context.Context) (store.ReversalBacklog, error) {
				return store.ReversalBacklog{Outstanding: 7, Parked: 2, OldestAgeSeconds: 90}, err
			})
		}
	}
	exchanges := func(m metric.Meter) error {
		return ObserveExchanges(m, func(context.Context) (store.ExchangeReversalBacklog, error) {
			return store.ExchangeReversalBacklog{Outstanding: 8, Parked: 3, AwaitingSwitch: 4, OldestAgeSeconds: 91}, nil
		})
	}
	for name, tc := range map[string]struct {
		observe func(metric.Meter) error
		want    map[string]int64
		fails   bool
	}{
		"refunds": {refunds(nil), map[string]int64{"commerce.refund.reversal.outstanding": 7, "commerce.refund.reversal.parked": 2,
			"commerce.refund.reversal.oldest_age_seconds": 90}, false},
		"exchanges": {exchanges, map[string]int64{"commerce.exchange.reversal.outstanding": 8, "commerce.exchange.reversal.parked": 3,
			"commerce.exchange.reversal.awaiting_switch": 4, "commerce.exchange.reversal.oldest_age_seconds": 91}, false},
		// A backlog that cannot be read reports nothing. A zero would say that nothing is owed.
		"unreadable": {refunds(errors.New("database is down")), map[string]int64{}, true},
	} {
		t.Run(name, func(t *testing.T) {
			reader := sdkmetric.NewManualReader()
			if err := tc.observe(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)).Meter("test")); err != nil {
				t.Fatal(err)
			}
			var data metricdata.ResourceMetrics
			if err := reader.Collect(t.Context(), &data); (err != nil) != tc.fails {
				t.Fatalf("collect = %v, want an error: %t", err, tc.fails)
			}
			got := map[string]int64{}
			for _, scope := range data.ScopeMetrics {
				for _, m := range scope.Metrics {
					for _, point := range m.Data.(metricdata.Gauge[int64]).DataPoints {
						got[m.Name] = point.Value
					}
				}
			}
			if !maps.Equal(got, tc.want) {
				t.Errorf("gauges = %v, want %v", got, tc.want)
			}
		})
	}
}
