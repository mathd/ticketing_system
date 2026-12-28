//go:build smoke

package store_test

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/google/uuid"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"ticketing/services/commerce/internal/events"
	"ticketing/services/commerce/internal/outbox"
	"ticketing/services/commerce/internal/store"
)

// An owed event outlives an outage of the broker (ADR-016, amendment of 2026-12-28). These tests drive the
// real drainer over the real table: the claim predicate and the quarantine rule are SQL.

// scriptedBroker fails each publish with err, or accepts it when err is nil.
type scriptedBroker struct {
	err  error
	sent map[uuid.UUID][][]byte
}

func (b *scriptedBroker) PublishRaw(_ context.Context, _ string, eventID uuid.UUID, envelope []byte) error {
	if b.err != nil {
		return b.err
	}
	if b.sent == nil {
		b.sent = map[uuid.UUID][][]byte{}
	}
	b.sent[eventID] = append(b.sent[eventID], bytes.Clone(envelope))
	return nil
}

// owe completes an order, which owes its event, and returns the event with its frozen bytes.
func owe(t *testing.T, db *sql.DB, ctx context.Context, key string) (order, event uuid.UUID, envelope []byte) {
	t.Helper()
	c, ref := store.SeedCompletableForTest(t, db, ctx, key)
	if _, err := store.CompleteOrder(ctx, db, c, ref); err != nil {
		t.Fatal(err)
	}
	event, _, envelope, ok, err := store.FrozenEnvelope(ctx, db, c.OrderID)
	if err != nil || !ok {
		t.Fatalf("frozen envelope: %t, %v", ok, err)
	}
	return c.OrderID, event, envelope
}

// drain runs one pass in which only this order is due, so that the rows of other tests stay out.
func drain(t *testing.T, db *sql.DB, ctx context.Context, broker *scriptedBroker, order uuid.UUID) {
	t.Helper()
	if _, err := db.ExecContext(ctx, `UPDATE completion_outbox SET next_attempt_at=CASE WHEN order_id=$1 THEN now() ELSE now()+interval '1 hour' END
		WHERE published_at IS NULL`, order); err != nil {
		t.Fatal(err)
	}
	outbox.New(db, broker, 0, 0, nil, nil).DrainOnce(ctx)
}

func TestAnOwedEventSurvivesALongOutage(t *testing.T) {
	db, ctx := store.OutboxDBForTest(t)
	order, event, envelope := owe(t, db, ctx, "outbox-outage")
	broker := &scriptedBroker{err: errors.New("publish platform.commerce.order.completed: nats: no servers available for connection")}
	const passes = 3 * store.MaxOutboxAttempts
	for range passes {
		drain(t, db, ctx, broker, order)
	}
	var attempts int
	var maxDelay float64
	if err := db.QueryRowContext(ctx, `SELECT attempts,extract(epoch FROM next_attempt_at-now()) FROM completion_outbox WHERE event_id=$1`, event).Scan(&attempts, &maxDelay); err != nil {
		t.Fatal(err)
	}
	if attempts != passes {
		t.Errorf("attempts = %d, want %d: the drainer stopped", attempts, passes)
	}
	if maxDelay > 300 {
		t.Errorf("next attempt in %.0f s, want at most 300", maxDelay)
	}

	broker.err = nil
	drain(t, db, ctx, broker, order)
	if got := broker.sent[event]; len(got) != 1 || !bytes.Equal(got[0], envelope) {
		t.Errorf("after the outage the broker got %q, want one publish of %s", got, envelope)
	}
	drain(t, db, ctx, broker, order)
	if n := len(broker.sent[event]); n != 1 {
		t.Errorf("publishes = %d, want 1: a published event must not go out again", n)
	}
}

var errRejected = fmt.Errorf("publish: %w: nats: maximum payload exceeded", events.ErrMessageRejected)

// reject makes the broker refuse this message until the drainer quarantines it.
func reject(t *testing.T, db *sql.DB, ctx context.Context, order uuid.UUID) {
	t.Helper()
	for range store.MaxOutboxAttempts {
		drain(t, db, ctx, &scriptedBroker{err: errRejected}, order)
	}
	if !deadLettered(t, db, ctx, order) {
		t.Fatalf("a message rejected %d times is still in the queue", store.MaxOutboxAttempts)
	}
}

func deadLettered(t *testing.T, db *sql.DB, ctx context.Context, order uuid.UUID) bool {
	t.Helper()
	var dead bool
	if err := db.QueryRowContext(ctx, `SELECT dead_lettered_at IS NOT NULL FROM completion_outbox WHERE order_id=$1`, order).Scan(&dead); err != nil {
		t.Fatal(err)
	}
	return dead
}

// A rejected message leaves the queue after its attempts and not before. The requeue command puts it back
// with its original bytes, and a second run finds nothing.
func TestARejectedEventIsQuarantinedUntilItIsRequeued(t *testing.T) {
	db, ctx := store.OutboxDBForTest(t)
	order, event, envelope := owe(t, db, ctx, "outbox-requeue")
	broker := &scriptedBroker{err: errRejected}
	for range store.MaxOutboxAttempts - 1 {
		drain(t, db, ctx, broker, order)
	}
	if deadLettered(t, db, ctx, order) {
		t.Fatalf("quarantined before attempt %d", store.MaxOutboxAttempts)
	}
	drain(t, db, ctx, broker, order)
	if !deadLettered(t, db, ctx, order) {
		t.Fatalf("not quarantined at attempt %d", store.MaxOutboxAttempts)
	}
	broker.err = nil
	drain(t, db, ctx, broker, order)
	if n := len(broker.sent[event]); n != 0 {
		t.Fatalf("a quarantined event went out %d time(s)", n)
	}

	// The backoff of the last attempt is still open, so only the requeue can make the event due.
	if _, err := db.ExecContext(ctx, `UPDATE completion_outbox SET next_attempt_at=now()+interval '1 hour' WHERE event_id=$1`, event); err != nil {
		t.Fatal(err)
	}
	requeued, err := store.RequeueDeadLettered(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	var found int
	for _, e := range requeued {
		if e.EventID == event {
			found++
			if e.OrderID != order || e.Subject != events.SubjectOrderCompleted || e.LastError.String != errRejected.Error() {
				t.Errorf("requeued event = %+v, want its order, subject and last error", e)
			}
		}
	}
	if found != 1 {
		t.Errorf("the event was requeued %d time(s), want 1", found)
	}
	if again, err := store.RequeueDeadLettered(ctx, db); err != nil || len(again) != 0 {
		t.Errorf("second run = %+v, %v, want nothing", again, err)
	}
	var attempts int
	if err := db.QueryRowContext(ctx, `SELECT attempts FROM completion_outbox WHERE event_id=$1`, event).Scan(&attempts); err != nil || attempts != 0 {
		t.Errorf("attempts after the requeue = %d (%v), want 0", attempts, err)
	}
	// Due now: the pass below does not move next_attempt_at.
	outbox.New(db, broker, 0, 1000, nil, nil).DrainOnce(ctx)
	if got := broker.sent[event]; len(got) != 1 || !bytes.Equal(got[0], envelope) {
		t.Errorf("after the requeue the broker got %q, want one publish of %s", got, envelope)
	}
	if again, err := store.RequeueDeadLettered(ctx, db); err != nil || len(again) != 0 {
		t.Errorf("run after the publication = %+v, %v, want nothing", again, err)
	}
}

// A checkout replay publishes an owed event also when it is quarantined. It is then done: the requeue must not
// send it again, and the gauge must not count it.
func TestAQuarantinedEventThatACheckoutPublishedIsDone(t *testing.T) {
	db, ctx := store.OutboxDBForTest(t)
	order, event, _ := owe(t, db, ctx, "outbox-inline-after-quarantine")
	reject(t, db, ctx, order)
	before, err := store.ReadOutboxBacklog(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.MarkPublishedByOrder(ctx, db, order); err != nil {
		t.Fatal(err)
	}
	after, err := store.ReadOutboxBacklog(ctx, db)
	if err != nil || after.DeadLettered != before.DeadLettered-1 {
		t.Errorf("dead-lettered events = %d (%v), want %d", after.DeadLettered, err, before.DeadLettered-1)
	}
	requeued, err := store.RequeueDeadLettered(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range requeued {
		if e.EventID == event {
			t.Error("a published event returned to the queue")
		}
	}
}

// The gauges report the table, and each value has its own number, so that a swap fails.
func TestTheOutboxGaugesReportTheBacklog(t *testing.T) {
	db, ctx := store.OutboxDBForTest(t)
	// The table is shared with the tests before this one. A published row is not in the backlog.
	if _, err := db.ExecContext(ctx, `UPDATE completion_outbox SET published_at=now() WHERE published_at IS NULL`); err != nil {
		t.Fatal(err)
	}
	assertGauges(t, db, 0, 0, 0)

	first, _, _ := owe(t, db, ctx, "gauge-owed-1")
	owe(t, db, ctx, "gauge-owed-2")
	rejected, _, _ := owe(t, db, ctx, "gauge-rejected")
	reject(t, db, ctx, rejected)
	if _, err := db.ExecContext(ctx, `UPDATE completion_outbox SET created_at=now()-interval '2 hours' WHERE order_id=$1`, rejected); err != nil {
		t.Fatal(err)
	}
	assertGauges(t, db, 2, 1, 7200)

	// The oldest event decides the age, also when it is still retried.
	if _, err := db.ExecContext(ctx, `UPDATE completion_outbox SET created_at=now()-interval '3 hours' WHERE order_id=$1`, first); err != nil {
		t.Fatal(err)
	}
	assertGauges(t, db, 2, 1, 10800)

	if _, err := store.RequeueDeadLettered(ctx, db); err != nil {
		t.Fatal(err)
	}
	outbox.New(db, &scriptedBroker{}, 0, 1000, nil, nil).DrainOnce(ctx)
	if _, err := db.ExecContext(ctx, `UPDATE completion_outbox SET next_attempt_at=now() WHERE published_at IS NULL`); err != nil {
		t.Fatal(err)
	}
	outbox.New(db, &scriptedBroker{}, 0, 1000, nil, nil).DrainOnce(ctx)
	assertGauges(t, db, 0, 0, 0)
}

func assertGauges(t *testing.T, db *sql.DB, owed, dead, age int64) {
	t.Helper()
	reader := sdkmetric.NewManualReader()
	if err := outbox.New(db, nil, 0, 0, nil, nil).ObserveMetrics(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)).Meter("test")); err != nil {
		t.Fatal(err)
	}
	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatal(err)
	}
	got := map[string]int64{}
	for _, scope := range rm.ScopeMetrics {
		for _, m := range scope.Metrics {
			for _, point := range m.Data.(metricdata.Gauge[int64]).DataPoints {
				got[m.Name] = point.Value
			}
		}
	}
	// A slow run can add some seconds to an age.
	gotAge := got["commerce.completion_outbox.oldest_age_seconds"]
	if len(got) != 3 || got["commerce.completion_outbox.owed"] != owed || got["commerce.completion_outbox.dead_lettered"] != dead || gotAge < age || gotAge > age+30 {
		t.Errorf("gauges = %v, want owed %d, dead lettered %d and an oldest age of %d s", got, owed, dead, age)
	}
}

// The gauges read on each metrics export, and the table keeps every completed order.
func TestTheOutboxHasAnIndexOfUnpublishedEvents(t *testing.T) {
	db, ctx := store.OutboxDBForTest(t)
	var definition string
	if err := db.QueryRowContext(ctx, `SELECT indexdef FROM pg_indexes WHERE schemaname=current_schema() AND indexname='completion_outbox_unpublished_idx'`).Scan(&definition); err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(definition, "(created_at) WHERE (published_at IS NULL)") {
		t.Errorf("index = %s, want every unpublished row", definition)
	}
}
