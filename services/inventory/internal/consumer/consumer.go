package consumer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/nats-io/nats.go/jetstream"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"ticketing/services/inventory/internal/store"
	"ticketing/shared/domainevent"
	"ticketing/shared/durableconsumer"
)

const (
	subjectPublished = "platform.catalog.performance.published"
	subjectArchived  = "platform.catalog.performance.archived"
	subjectClosed    = "platform.catalog.performance.closed"
	subjectReopened  = "platform.catalog.performance.reopened"
)

// catalogStore is what the consumer needs from the store; *store.Postgres implements it,
// and the disposition tests substitute a recorder.
type catalogStore interface {
	Provision(ctx context.Context, eventID, slotID, organizerID uuid.UUID, capacity int32) error
	ProvisionSeated(ctx context.Context, eventID, slotID, organizerID, seatMapID uuid.UUID, capacity int32, orphanPrevention bool, adjacency []store.SeatAdjacencyRow) error
	ApplyArchive(ctx context.Context, eventID, pool uuid.UUID) error
	ApplyClosure(ctx context.Context, eventID, pool, performance uuid.UUID, closed bool, version int32) error
	QuarantineCatalogEvent(ctx context.Context, subject string, eventID uuid.UUID, schema int, envelope []byte) error
	HasPendingCatalogQuarantine(ctx context.Context) (bool, error)
	ListPublishedPoolOfferings(ctx context.Context) ([]store.PoolOffering, error)
	// The moot disposition (TKT-317 D1): a durable record of a moot outcome, and the fallback that
	// consumes an offering event on a publication record when the pool is absent (D7).
	RecordMootSlot(ctx context.Context, eventID, organizerID, slotID uuid.UUID, source store.MootSource) error
	ConsumeMootOffering(ctx context.Context, eventID, organizerID, slotID, poolID uuid.UUID) (bool, error)
	// The unusable-answer disposition (TKT-317 D2): a durable record of a terminated event.
	ParkCatalogEvent(ctx context.Context, e store.ParkedCatalogEvent) (bool, error)
}

type Consumer struct {
	// terminated latches once the consume context has closed. Separate from
	// ready because it is one-way: readiness is a running assessment, this is a
	// fact about the consumer's lifetime (TKT-122).
	terminated atomic.Bool
	js         jetstream.JetStream
	st         catalogStore
	resolver   PerformanceResolver
	ready      atomic.Bool
	// readinessMu serializes the two writers that can decide readiness once
	// consumption is running (TKT-90 reorder): handle's skew latch and
	// refreshStartupReadiness. Without it, the startup check can read the
	// quarantine table before a concurrent skew insert commits and then
	// Store(true) AFTER that event latched false — silently ready with a
	// pending quarantine, which is the exact state the latch exists to shout
	// about. Serialized, either order converges on unready — but only because
	// the quarantine insert COMMITS before the latch is taken; latch first and
	// the commit escapes the critical section, reopening the race.
	readinessMu sync.Mutex
	log         *slog.Logger
	// retryBackoff paces startupConverge's reconciliation retries; the zero
	// value (used by tests) retries immediately.
	retryBackoff time.Duration
	// meter is set by WithMeter and read once by New. parked counts events parked after unusable
	// catalog answers (TKT-317 D2). It is nil only for a Consumer built as a struct literal.
	meter  metric.Meter
	parked metric.Int64Counter
}

// parkAfterDeliveries is the delivery count at which an unusable catalog answer stops being
// retried and is parked (TKT-317 D2, ADR-077). It counts every delivery of the message, whatever
// answered before it, so earlier transport failures do not give the message a fresh allowance.
const parkAfterDeliveries = 5

// Option tunes a Consumer at construction.
type Option func(*Consumer)

// WithMeter sets the meter that the consumer's counters are created from. Without it, New uses
// the process-global provider. Tests pass a local provider, so they never replace the global one.
func WithMeter(m metric.Meter) Option {
	return func(c *Consumer) { c.meter = m }
}

// meterScope names the instrumentation scope of the consumer's counters.
const meterScope = "ticketing/services/inventory/internal/consumer"

// parkedMetric counts catalog events parked after unusable answers (TKT-317 D2).
const parkedMetric = "inventory.catalog.events.parked"

func New(js jetstream.JetStream, st catalogStore, resolver PerformanceResolver, log *slog.Logger, opts ...Option) *Consumer {
	c := &Consumer{js: js, st: st, resolver: resolver, log: log, retryBackoff: 5 * time.Second}
	for _, opt := range opts {
		opt(c)
	}
	meter := c.meter
	if meter == nil {
		meter = otel.Meter(meterScope)
	}
	parked, err := meter.Int64Counter(parkedMetric,
		metric.WithDescription("Catalog events parked after their catalog answer stayed unusable through the delivery bound. Each one needs an operator: the event is terminated and is not re-driven by the consumer."))
	if err != nil {
		log.Error("create the catalog parked counter; parks will not be counted", "err", err)
	}
	c.parked = parked
	return c
}

// Ready is false once termination has been observed, whatever the latch says.
//
// ready alone is not enough (TKT-122 ai-review). durableconsumer.Wait stores
// false through a plain atomic, WITHOUT readinessMu — it is a third readiness
// writer that TKT-90's mutex never contemplated, since that mutex was introduced
// to serialize handle's skew latch against refreshStartupReadiness. So a startup
// pass that checked "not cancelled" and then stored true could overwrite a false
// Wait had just latched, and /readyz would report healthy for a terminated
// consumer until Run's deferred store ran. Serializing the re-assert would only
// SHRINK that window to a mutex handoff; a terminal flag closes it, because
// termination never self-heals (ADR-017 §240-241) and so a latch that outlives
// the flag can never be right.
func (c *Consumer) Ready() bool { return c.ready.Load() && !c.terminated.Load() }

// publicationData is the per-subject payload — inventory's own, and it stays
// here (ADR-033 puts only the envelope in the kernel). publication is the
// envelope carrying it, decoded once the schema arm is known.
type publicationData struct {
	PerformanceID   uuid.UUID  `json:"performance_id"`
	OrganizerID     uuid.UUID  `json:"organizer_id"`
	Capacity        int32      `json:"capacity"`
	CapacityGroupID *uuid.UUID `json:"capacity_group_id,omitempty"`
	SharedCapacity  *int32     `json:"shared_capacity,omitempty"`
	SeatMapID       *uuid.UUID `json:"seat_map_id,omitempty"`
	// OrphanPreventionEnabled rides on schema 5 only (ADR-041). Absent on every
	// earlier variant, where it decodes to false — which is the correct reading:
	// those maps predate the rule.
	OrphanPreventionEnabled bool `json:"orphan_prevention_enabled,omitempty"`
}

type publication = domainevent.Decoded[publicationData]

type provisionInput struct {
	organizerID uuid.UUID
	poolID      uuid.UUID
	capacity    int32
	// seatMapID is set (non-nil) only for a seated pool (schema 4/5); it routes the
	// apply to ProvisionSeated. Zero for a GA/festival pool.
	seatMapID uuid.UUID
	// orphanPrevention is the claim-rule switch. The projection is fetched for every
	// seated schema-4 or schema-5 publication. Rule-off pools can fall back to no
	// projection when geometry is invalid.
	orphanPrevention bool
	adjacency        []store.SeatAdjacencyRow
}

func (c *Consumer) provisionInput(ctx context.Context, e publication) (provisionInput, error) {
	if e.ID == uuid.Nil || e.Data.PerformanceID == uuid.Nil || e.Data.OrganizerID == uuid.Nil {
		return provisionInput{}, fmt.Errorf("publication is missing required identifiers")
	}
	switch e.Schema {
	case 2:
		if e.Data.Capacity <= 0 {
			return provisionInput{}, fmt.Errorf("schema-2 publication has invalid capacity")
		}
		if e.Data.CapacityGroupID != nil || e.Data.SharedCapacity != nil {
			return provisionInput{}, fmt.Errorf("schema-2 publication must not carry festival capacity")
		}
		return provisionInput{organizerID: e.Data.OrganizerID, poolID: e.Data.PerformanceID, capacity: e.Data.Capacity}, nil
	case 4:
		// Seated fork (TKT-103): a slot claimed seat-by-seat (TKT-80). This provisions
		// a SEATED pool — distinct from a GA quantity pool — with the catalog seat map,
		// its ordering projection when usable, and a coarse capacity ceiling. The tight
		// per-seat oversell boundary is the claim_seats unique index + PinSeats existence
		// validation, not this capacity (ADR-031).
		if e.Data.PerformanceID == uuid.Nil || e.Data.OrganizerID == uuid.Nil {
			return provisionInput{}, fmt.Errorf("schema-4 seated publication is missing required identifiers")
		}
		if e.Data.SeatMapID == nil || *e.Data.SeatMapID == uuid.Nil {
			return provisionInput{}, fmt.Errorf("schema-4 seated publication has no seat map reference")
		}
		if e.Data.CapacityGroupID != nil || e.Data.SharedCapacity != nil {
			return provisionInput{}, fmt.Errorf("schema-4 seated publication must not carry festival capacity")
		}
		// `capacity` is the venue GA snapshot, used only as a coarse ceiling — but it
		// MUST be vetted here (the schema-2 arm's validation does not cover this arm):
		// a non-positive value would provision a stillborn pool where every hold fails.
		if e.Data.Capacity <= 0 {
			return provisionInput{}, fmt.Errorf("schema-4 seated publication has invalid capacity")
		}
		in := provisionInput{organizerID: e.Data.OrganizerID, poolID: e.Data.PerformanceID,
			capacity: e.Data.Capacity, seatMapID: *e.Data.SeatMapID}
		// Schema 4 is rule-off. Deterministically-invalid geometry cannot support
		// best-available, but terminating would also discard the seated inventory
		// that predates this projection. Fall back without adjacency; a catalog
		// transport failure remains retryable and never provisions an incomplete pool.
		if err := c.resolveSeatMapAdjacency(ctx, &in, 4, true); err != nil {
			return provisionInput{}, err
		}
		return in, nil
	case 5:
		// Same seated pool as schema 4, plus the orphan-prevention flag and the
		// adjacency projection for the EXACT published version this slot is
		// seated against (ADR-029 makes that version immutable, which is what allows a
		// one-time projection).
		//
		// The fetch happens here, before the caller opens its transaction: a network
		// round trip inside the claim path's transaction is what ADR-010 exists to
		// prevent, and provisioning is the one moment where paying for it is free.
		if e.Data.SeatMapID == nil || *e.Data.SeatMapID == uuid.Nil {
			return provisionInput{}, fmt.Errorf("schema-5 seated publication has no seat map reference")
		}
		if e.Data.CapacityGroupID != nil || e.Data.SharedCapacity != nil {
			return provisionInput{}, fmt.Errorf("schema-5 seated publication must not carry festival capacity")
		}
		if e.Data.Capacity <= 0 {
			return provisionInput{}, fmt.Errorf("schema-5 seated publication has invalid capacity")
		}
		in := provisionInput{organizerID: e.Data.OrganizerID, poolID: e.Data.PerformanceID,
			capacity: e.Data.Capacity, seatMapID: *e.Data.SeatMapID,
			orphanPrevention: e.Data.OrphanPreventionEnabled}
		// Rule-off schema 5 has the same fallback as schema 4: preserve the seated
		// inventory and let best-available report unsupported until the map is fixed.
		// Rule-on cannot work without this projection, so invalid geometry terminates.
		// A transport failure retries in either case and never provisions without it.
		if err := c.resolveSeatMapAdjacency(ctx, &in, 5, !in.orphanPrevention); err != nil {
			return provisionInput{}, err
		}
		return in, nil
	case 3:
		// Deploy this consumer before catalog starts emitting Schema 3 so grouped
		// festival publications remain safe during a rolling rollout.
		if e.Data.CapacityGroupID == nil || *e.Data.CapacityGroupID == uuid.Nil || e.Data.SharedCapacity == nil || *e.Data.SharedCapacity <= 0 {
			return provisionInput{}, fmt.Errorf("schema-3 publication has invalid festival capacity")
		}
		return provisionInput{organizerID: e.Data.OrganizerID, poolID: *e.Data.CapacityGroupID, capacity: *e.Data.SharedCapacity}, nil
	case 1:
		if c.resolver == nil {
			return provisionInput{}, fmt.Errorf("schema-1 publication needs catalog resolver")
		}
		resolved, err := c.resolver.PublishedPerformance(ctx, e.Data.PerformanceID)
		if err != nil {
			return provisionInput{}, err
		}
		if resolved.OrganizerID != e.Data.OrganizerID {
			return provisionInput{}, fmt.Errorf("schema-1 publication conflicts with catalog")
		}
		if resolved.CapacityGroupID == nil {
			if resolved.SharedCapacity != nil || resolved.Capacity <= 0 {
				return provisionInput{}, fmt.Errorf("schema-1 publication conflicts with catalog")
			}
			return provisionInput{organizerID: resolved.OrganizerID, poolID: e.Data.PerformanceID, capacity: resolved.Capacity}, nil
		}
		if *resolved.CapacityGroupID == uuid.Nil || resolved.SharedCapacity == nil || *resolved.SharedCapacity <= 0 {
			return provisionInput{}, fmt.Errorf("schema-1 publication conflicts with catalog")
		}
		return provisionInput{organizerID: resolved.OrganizerID, poolID: *resolved.CapacityGroupID, capacity: *resolved.SharedCapacity}, nil
	default:
		return provisionInput{}, fmt.Errorf("unsupported publication schema %d", e.Schema)
	}
}

func (c *Consumer) resolveSeatMapAdjacency(ctx context.Context, in *provisionInput, schema int, allowInvalidFallback bool) error {
	if c.resolver == nil {
		return fmt.Errorf("schema-%d seated publication needs catalog resolver", schema)
	}
	adjacency, err := c.resolver.SeatMapAdjacency(ctx, in.seatMapID)
	if errors.Is(err, ErrGeometryInvalid) {
		if allowInvalidFallback {
			c.log.Warn("invalid seat map geometry; provisioning rule-off pool without best-available ordering",
				"seat_map_id", in.seatMapID, "reason", err)
			return nil
		}
		// Invalid geometry cannot be repaired by retrying this publication. The
		// caller terminates because its rule-on selection requires the projection.
		return fmt.Errorf("schema-%d adjacency projection: %w", schema, err)
	}
	if err != nil {
		// Do not provision without the projection after a transport failure. Retry
		// the publication because a catalog outage can clear without changing bytes.
		return fmt.Errorf("%w: schema-%d adjacency projection: %v", errResolveUnavailable, schema, err)
	}
	for _, a := range adjacency {
		rowKey, position, rank := a.RowKey, a.Position, a.RowRank
		in.adjacency = append(in.adjacency, store.SeatAdjacencyRow{
			SeatIdentity: a.SeatIdentity, Left: a.Left, Right: a.Right,
			RowKey: &rowKey, Position: &position, RowRank: &rank,
		})
	}
	return nil
}

// maxKnownPublicationSchema is the highest `performance.published` variant this binary can read.
// Keep it in step with provisionInput's case arms above — TestEveryKnownSchemaHasAnArm is the
// tripwire if you add an arm and forget, and TestMaxKnownSchemaIsNotBehindTheArms if you bump it
// without adding one. Schema 4 is the seated fork (TKT-103): a KNOWN variant that provisions a
// SEATED pool for seat-level claims (TKT-80) — see provisionInput's case 4.
//
// Schema 5 (TKT-181 / ADR-041) is the orphan-prevention seated fork. It arrives WITH its
// adjacency projection, and that pairing is not optional: ProvisionSeated records the event in
// consumed_events, so a binary that consumed schema 5 without building the projection would
// make that pool PERMANENTLY rule-less — a later, capable binary short-circuits on the
// consumed event and can never repair it. TKT-180 removed exactly such an arm for that
// reason. This one fetches the geometry BEFORE the transaction and fails closed if it cannot.
const maxKnownPublicationSchema = 5

// errResolveUnavailable marks a failure to REACH catalog, as opposed to a failure to
// understand the payload. The two get opposite dispositions — retry versus terminate —
// and conflating them either drops good events on a blip or retries corrupt ones for
// ever.
var errResolveUnavailable = errors.New("catalog resolution unavailable")

// knownSchemas is the per-subject registry of variants this binary can read (ADR-017 §5b′).
// Above max is the future (park + latch unready); at or below zero is a broken envelope; a gap
// below min was never emitted by any catalog (archived started at 2) — both are poison.
var knownSchemas = map[string]struct{ min, max int }{
	subjectPublished: {1, maxKnownPublicationSchema},
	subjectArchived:  {2, 3},
	subjectClosed:    {1, 1},
	subjectReopened:  {1, 1},
}

// envelope is the shared platform decode view (ADR-033). `data` stays raw on purpose: dispatch has
// to happen on `schema` alone, before anything reads `data`, because a variant this binary does not
// know may reshape `data` arbitrarily — that is what a bump *means* (ADR-017 §3). Decoding a future
// variant against today's struct would reject it as malformed and terminate it, dropping precisely
// what TKT-61 exists to preserve. The shared type makes that structural: there is nothing typed to
// decode into until this consumer has chosen an arm.
type envelope = domainevent.Raw

// delivery is the part of a jetstream.Msg that the handlers below use. A jetstream.Msg satisfies
// it, and so does reprocess-quarantine's recording delivery (TKT-326 D5). The handlers stay the
// ONE implementation of every disposition: reprocess runs them unchanged and reads which call
// they made.
type delivery interface {
	Subject() string
	Data() []byte
	Metadata() (*jetstream.MsgMetadata, error)
	Ack() error
	Nak() error
	NakWithDelay(time.Duration) error
	Term() error
}

// liveDelivery is a delivery from JetStream. A handler answers a failed store write with Nak, and
// reprocess-quarantine reads that call as a store failure. For a live message, an immediate NAK
// makes JetStream send the message again at once, so a database outage became a busy loop. The live
// message waits like every other retry.
type liveDelivery struct{ jetstream.Msg }

func (d liveDelivery) Nak() error { return d.NakWithDelay(5 * time.Second) }

// receive is the handler that the subscription gets.
func (c *Consumer) receive(ctx context.Context) jetstream.MessageHandler {
	return func(msg jetstream.Msg) { c.handle(ctx, liveDelivery{msg}) }
}

// handle is the message handler, split out of Run's Consume closure so the disposition it actually
// ships can be tested against a fake jetstream.Msg (the shape services/access already uses). The
// disposition is what dropped inventory in TKT-61, so it does not get to go untested.
//
// The order of the three questions below is load-bearing, and they are asked from the outside in:
// is the envelope readable, is the variant ours to judge, and only then is the payload valid. Ask
// them in any other order and a future variant gets judged by rules that were never written for it.
func (c *Consumer) handle(ctx context.Context, msg delivery) {
	// Read the envelope only. Dispatch on (subject, `schema`) before `data` is decoded — see
	// envelope's doc comment for why the ordering is the whole fix and not a style choice.
	// The bottom-end rule (`schema <= 0`) is the shared one; everything below it here — the
	// subject registry, this subject's minimum, the disposition — is inventory's own (ADR-033).
	// decodeErr is held rather than acted on immediately so the question order is unchanged:
	// an unknown subject is still answered before a broken schema.
	env, decodeErr := domainevent.DecodeEnvelope(msg.Data())
	if decodeErr != nil && !errors.Is(decodeErr, domainevent.ErrInvalidSchema) {
		c.log.Error("invalid catalog event", "subject", msg.Subject(), "err", decodeErr)
		_ = msg.Term()
		return
	}
	spec, ok := knownSchemas[msg.Subject()]
	if !ok {
		// The durable filter should make this unreachable; if it happens it is a wiring bug,
		// not the future — parking it would stall the stream behind a subject nobody owns.
		c.log.Error("unexpected subject", "subject", msg.Subject(), "event_id", env.ID)
		_ = msg.Term()
		return
	}
	if decodeErr != nil {
		// Not a variant from the future: an envelope with no usable schema, which ADR-009 §5
		// requires. No binary will ever apply it — poison, so terminate. Readiness is
		// deliberately untouched: a broken producer must not be able to take inventory down.
		c.log.Error("invalid catalog event", "subject", msg.Subject(), "event_id", env.ID,
			"schema", env.Schema, "err", "envelope has no usable schema")
		_ = msg.Term()
		return
	}
	if env.ID == uuid.Nil {
		// `id` is stable across every schema variant (ADR-009 §5), so its absence is a broken
		// envelope even when the schema claims to be from the future — parking it would NAK
		// forever and latch readiness for an event no binary will ever apply (ai-review finding 3).
		c.log.Error("invalid catalog event", "subject", msg.Subject(), "schema", env.Schema,
			"err", "envelope has no usable id")
		_ = msg.Term()
		return
	}
	if env.Type != msg.Subject() {
		// `type` is stable across every schema variant (ADR-009 §5), exactly like `id`
		// above, so a mismatch is a broken envelope even when `schema` claims to be from
		// the future — which is why this sits BEFORE the schema-range check: a future
		// variant with the wrong type is a contract violation, not version skew, and
		// quarantining it would latch readiness for an event no binary will ever apply.
		//
		// Inventory dispatches on the subject, so this changes no routing; it closes the
		// gap where a non-string `type` failed the shared decode and terminated while a
		// wrong-string one was accepted — the same violation getting two dispositions
		// depending on its JSON representation (TKT-123, absorbed TKT-133). Access has
		// checked this in both consumers since TKT-61.
		//
		// Honest-writer consistency, not security (ADR-021): anyone who can publish to
		// this subject can publish a matching forged `type`.
		c.log.Error("invalid catalog event", "subject", msg.Subject(), "event_id", env.ID,
			"schema", env.Schema, "type", env.Type, "err", "envelope type does not match subject")
		_ = msg.Term()
		return
	}
	if env.Schema > spec.max {
		// Version skew: persist the raw envelope to the bounded quarantine and ack the
		// original — a parked event occupies the durable's ack window, and ~1000 of them
		// stall every variant behind them, including ones this binary understands (TKT-68).
		// Readiness still latches false and never self-heals: recovery is a supporting
		// binary + reprocess-quarantine + restart, because a drop nobody notices is the
		// whole of TKT-61 — being loudly unready beats being quietly wrong.
		c.log.Error("unsupported catalog event schema; quarantining", "subject", msg.Subject(), "event_id", env.ID, "schema", env.Schema)
		raw := append([]byte(nil), msg.Data()...)
		err := c.st.QuarantineCatalogEvent(ctx, msg.Subject(), env.ID, env.Schema, raw)
		if errors.Is(err, store.ErrCatalogQuarantineCollision) {
			// Two payloads under one id is a producer invariant break (ADR-009 §5), not
			// skew: the row will never be overwritten, so a NAK would re-park it forever.
			// Poison — terminate, readiness untouched; the first copy stays quarantined.
			c.log.Error("catalog event id collision; terminating", "subject", msg.Subject(), "event_id", env.ID, "schema", env.Schema)
			_ = msg.Term()
			return
		}
		c.readinessMu.Lock()
		c.ready.Store(false)
		c.readinessMu.Unlock()
		if err != nil {
			// Includes ErrCatalogQuarantineFull: without a committed copy the event must
			// stay outstanding — at the quarantine cap the stall is deliberate, explicit,
			// inventory-owned backpressure, never a drop.
			c.log.Error("quarantine catalog event", "subject", msg.Subject(), "event_id", env.ID, "err", err)
			_ = msg.NakWithDelay(5 * time.Second)
			return
		}
		_ = msg.Ack()
		return
	}
	if env.Schema < spec.min {
		// Below the subject's first variant: no catalog ever emitted it, so no binary — present
		// or future — will apply it. Poison, same as the broken envelope above.
		c.log.Error("invalid catalog event", "subject", msg.Subject(), "event_id", env.ID,
			"schema", env.Schema, "err", "schema below the subject's first variant")
		_ = msg.Term()
		return
	}
	switch msg.Subject() {
	case subjectArchived:
		c.handleArchived(ctx, msg, env)
	case subjectClosed, subjectReopened:
		c.handleClosure(ctx, msg, env, msg.Subject() == subjectClosed)
	default:
		c.handlePublication(ctx, msg, env)
	}
}

func (c *Consumer) handlePublication(ctx context.Context, msg delivery, env envelope) {
	// Known variant: now it is ours to judge, so read and validate `data` as this schema defines it.
	var e publication
	if err := json.Unmarshal(msg.Data(), &e); err != nil {
		c.log.Error("invalid publication event", "event_id", env.ID, "err", err)
		_ = msg.Term()
		return
	}
	input, err := c.provisionInput(ctx, e)
	if err != nil {
		// A schema-1 slot that is NO LONGER PUBLISHED is moot, not poison and not
		// transient (TKT-307). Catalog answered, definitively: the slot archived after
		// this publication was emitted, and the archived event later in the stream owns
		// the pool's terminal state. Retrying re-asks a settled question for ever, and
		// terminating is merely the wrong word for the same outcome. This is exactly the
		// call the CLOSURE handler already makes on this error (see handleClosure), and
		// the two paths disagreeing about one catalog answer was the defect.
		//
		// The outcome is recorded before the ack (TKT-317 D1). recordMoot writes a publication
		// record for the organizer and slot, and this event's consumed_events row, in one
		// transaction. A later archive finds no pool, and the publication record lets it through.
		// Without the record the archive would wait for a pool that never comes. The record is not
		// proof that the slot's pool can never exist. See ADR-077.
		//
		// A later publication of the same slot, such as a catalog re-emit, has its own event id, so
		// consumed_events does not dedupe it, and it provisions normally.
		if errors.Is(err, ErrPerformanceNotFound) {
			c.log.Info("publication for a no-longer-published slot; recording as moot",
				"event_id", e.ID, "performance_id", e.Data.PerformanceID)
			c.recordMoot(ctx, msg, e.ID, e.Data.OrganizerID, e.Data.PerformanceID, store.MootSourcePublication)
			return
		}
		// A CATALOG lookup failure is a dependency outage, not corrupt data, and the
		// distinction is the difference between a retry and permanent loss. Schemas 1,
		// 4, and 5 call catalog; terminating on a timeout would drop the
		// publication for ever and leave the slot with no inventory at all
		// (ai-review). Payload validation failures below are genuinely poison.
		//
		// NARROWED from `e.Schema == 1 || …` (TKT-307). That swept EVERY schema-1
		// failure into the retry branch, including ones that reach no dependency at all
		// — missing identifiers (provisionInput's first guard) and "conflicts with
		// catalog", which is catalog having answered and disagreed. Each such event held
		// one of 64 MaxAckPending slots for ever on a five-second loop with no readiness
		// signal, which is the shape ErrGeometryInvalid's comment in catalog.go warns
		// about in the other direction. The condition now names the transient thing
		// rather than the schema, so a deterministic schema-1 failure falls through to
		// the poison branch below where it belongs.
		if errors.Is(err, errResolveUnavailable) {
			c.log.Error("resolve publication against catalog", "event_id", e.ID, "schema", e.Schema, "err", err)
			_ = msg.NakWithDelay(5 * time.Second)
			return
		}
		// Catalog answered, and the answer cannot be used. This is bounded by delivery count, and
		// the event is parked at the bound (TKT-317 D2).
		if errors.Is(err, errCatalogUnusable) {
			c.unusableAnswer(ctx, msg, env, e.Data.PerformanceID, e.Data.OrganizerID, err)
			return
		}
		// Bad at a schema we know: poison. No binary can provision it, so it terminates —
		// this is what stops parking from becoming an infinite retry loop for corrupt data.
		c.log.Error("invalid publication event", "event_id", e.ID, "err", err)
		_ = msg.Term()
		return
	}
	// A seated publication (schema 4) provisions a seated pool carrying its seat map;
	// everything else is a GA/festival quantity pool. Grouped festival days deliberately
	// converge on the festival id (slot→group resolution is TKT-14, out of scope).
	if input.seatMapID != uuid.Nil {
		if err := c.st.ProvisionSeated(ctx, e.ID, input.poolID, input.organizerID, input.seatMapID, input.capacity, input.orphanPrevention, input.adjacency); err != nil {
			c.log.Error("provision seated inventory", "err", err)
			if errors.Is(err, store.ErrSeatProjectionIncomplete) {
				// Same disposition as ErrGeometryInvalid, for the same reason: a
				// projection the store refuses as incomplete or non-reciprocal is a
				// property of these bytes, and no retry changes them.
				_ = msg.Term()
				return
			}
			_ = msg.Nak()
			return
		}
		_ = msg.Ack()
		return
	}
	if err := c.st.Provision(ctx, e.ID, input.poolID, input.organizerID, input.capacity); err != nil {
		c.log.Error("provision inventory", "err", err)
		_ = msg.Nak()
		return
	}
	_ = msg.Ack()
}

type archivedData struct {
	PerformanceID   uuid.UUID  `json:"performance_id"`
	OrganizerID     uuid.UUID  `json:"organizer_id"`
	CapacityGroupID *uuid.UUID `json:"capacity_group_id,omitempty"`
}

// handleArchived marks the pool terminally archived (TKT-75). Schema 2 is a solo slot,
// schema 3 a grouped one whose pool is the festival's capacity group — the same pool
// convergence the publication path uses.
func (c *Consumer) handleArchived(ctx context.Context, msg delivery, env envelope) {
	var d archivedData
	if err := json.Unmarshal(env.Data, &d); err != nil {
		c.log.Error("invalid archived event", "event_id", env.ID, "err", err)
		_ = msg.Term()
		return
	}
	pool := d.PerformanceID
	switch {
	case env.ID == uuid.Nil || d.PerformanceID == uuid.Nil || d.OrganizerID == uuid.Nil:
		c.log.Error("invalid archived event", "event_id", env.ID, "err", "missing required identifiers")
		_ = msg.Term()
		return
	case env.Schema == 2 && d.CapacityGroupID != nil:
		c.log.Error("invalid archived event", "event_id", env.ID, "err", "schema-2 archive must not carry a capacity group")
		_ = msg.Term()
		return
	case env.Schema == 3:
		if d.CapacityGroupID == nil || *d.CapacityGroupID == uuid.Nil {
			c.log.Error("invalid archived event", "event_id", env.ID, "err", "schema-3 archive has no capacity group")
			_ = msg.Term()
			return
		}
		pool = *d.CapacityGroupID
	}
	c.applyOffering(ctx, msg, env.ID, d.OrganizerID, d.PerformanceID, pool, func() error { return c.st.ApplyArchive(ctx, env.ID, pool) })
}

type closureData struct {
	PerformanceID uuid.UUID `json:"performance_id"`
	OrganizerID   uuid.UUID `json:"organizer_id"`
	Version       int32     `json:"closure_version"`
}

// handleClosure applies a closed/reopened toggle at the catalog's monotonic closure version
// (TKT-75). The payload carries no capacity group, so the pool is resolved against catalog —
// a grouped day converges on the shared festival pool, closing it whole (owner decision at
// Gate 2; day-level offer state is TKT-14's).
func (c *Consumer) handleClosure(ctx context.Context, msg delivery, env envelope, closed bool) {
	var d closureData
	if err := json.Unmarshal(env.Data, &d); err != nil {
		c.log.Error("invalid closure event", "event_id", env.ID, "err", err)
		_ = msg.Term()
		return
	}
	if env.ID == uuid.Nil || d.PerformanceID == uuid.Nil || d.OrganizerID == uuid.Nil || d.Version < 1 {
		c.log.Error("invalid closure event", "event_id", env.ID, "err", "missing identifiers or closure version")
		_ = msg.Term()
		return
	}
	if c.resolver == nil {
		c.log.Error("closure event needs catalog resolver", "event_id", env.ID)
		_ = msg.NakWithDelay(5 * time.Second)
		return
	}
	resolved, err := c.resolver.PublishedPerformance(ctx, d.PerformanceID)
	if errors.Is(err, ErrPerformanceNotFound) {
		// Not transient and not skew: closure transitions only exist while published (spike
		// TKT-50 §Case 3), so a 404 means the slot has been archived since. The archived event
		// later in the stream owns the pool's terminal state — this toggle is moot. Parking it
		// instead would be poison: the slot never comes back.
		// The outcome is recorded before the ack (TKT-317 D1). The record is a closure record, and it
		// authorises nothing (D7): the archive that follows waits for its pool.
		c.log.Info("closure event for a no-longer-published slot; recording as moot", "event_id", env.ID, "performance_id", d.PerformanceID)
		c.recordMoot(ctx, msg, env.ID, d.OrganizerID, d.PerformanceID, store.MootSourceClosure)
		return
	}
	// Catalog answered, and the answer cannot be used. This is bounded by delivery count, and the
	// event is parked at the bound (TKT-317 D2).
	if errors.Is(err, errCatalogUnusable) {
		c.unusableAnswer(ctx, msg, env, d.PerformanceID, d.OrganizerID, err)
		return
	}
	if err != nil {
		c.log.Error("resolve closure event", "event_id", env.ID, "err", err)
		_ = msg.NakWithDelay(5 * time.Second)
		return
	}
	if resolved.OrganizerID != d.OrganizerID {
		c.log.Error("invalid closure event", "event_id", env.ID, "err", "closure event conflicts with catalog")
		_ = msg.Term()
		return
	}
	pool := d.PerformanceID
	if resolved.CapacityGroupID != nil && *resolved.CapacityGroupID != uuid.Nil {
		pool = *resolved.CapacityGroupID
	}
	c.applyOffering(ctx, msg, env.ID, d.OrganizerID, d.PerformanceID, pool, func() error {
		return c.st.ApplyClosure(ctx, env.ID, pool, d.PerformanceID, closed, d.Version)
	})
}

// recordMoot acks a moot outcome only once it is durable (TKT-317 D1). A failed write keeps the
// message for redelivery, so an acked moot event always has its record. The source decides what
// the record authorises: only a publication record lets a later archive through (D7).
func (c *Consumer) recordMoot(ctx context.Context, msg delivery, eventID, organizerID, slotID uuid.UUID, source store.MootSource) {
	if err := c.st.RecordMootSlot(ctx, eventID, organizerID, slotID, source); err != nil {
		c.log.Error("record moot outcome; retrying", "subject", msg.Subject(), "event_id", eventID, "err", err)
		_ = msg.NakWithDelay(5 * time.Second)
		return
	}
	_ = msg.Ack()
}

// unusableAnswer disposes of a catalog answer that arrived but cannot be used (TKT-317 D2). Below
// parkAfterDeliveries the message is retried. At the bound, the exact envelope is committed to
// catalog_event_parked, the park is counted and logged at ERROR, and the message is terminated.
// A store failure keeps the message for redelivery. Readiness is not touched: this is not version
// skew, and a broken catalog must not take inventory out of service.
func (c *Consumer) unusableAnswer(ctx context.Context, msg delivery, env envelope, slotID, organizerID uuid.UUID, cause error) {
	meta, err := msg.Metadata()
	if err != nil {
		// cause is logged here too: reprocess-quarantine always takes this branch (it has no
		// delivery count), and this line is the only place its operator can read why (TKT-326).
		c.log.Error("catalog event delivery count unreadable; retrying", "subject", msg.Subject(), "event_id", env.ID, "err", err, "cause", cause)
		_ = msg.NakWithDelay(5 * time.Second)
		return
	}
	if meta.NumDelivered < parkAfterDeliveries {
		c.log.Error("catalog answer unusable; retrying", "subject", msg.Subject(), "event_id", env.ID,
			"deliveries", meta.NumDelivered, "err", cause)
		_ = msg.NakWithDelay(5 * time.Second)
		return
	}
	inserted, err := c.st.ParkCatalogEvent(ctx, store.ParkedCatalogEvent{
		Subject:     msg.Subject(),
		EventID:     env.ID,
		OrganizerID: organizerID,
		SlotID:      slotID,
		Schema:      env.Schema,
		Envelope:    append([]byte(nil), msg.Data()...),
		Deliveries:  int64(meta.NumDelivered),
		Reason:      cause.Error(),
	})
	if errors.Is(err, store.ErrCatalogParkedCollision) {
		// Two payloads under one id is a producer invariant break (ADR-009 §5). The first copy
		// stays parked, so the second is terminated and readiness is untouched.
		c.log.Error("catalog event id parked with different content; terminating", "subject", msg.Subject(), "event_id", env.ID, "schema", env.Schema)
		_ = msg.Term()
		return
	}
	if err != nil {
		c.log.Error("park catalog event; retrying", "subject", msg.Subject(), "event_id", env.ID, "err", err)
		_ = msg.NakWithDelay(5 * time.Second)
		return
	}
	if inserted {
		c.countParked(ctx, msg.Subject())
	}
	c.log.Error("catalog event parked after unusable catalog answers; terminating", "subject", msg.Subject(),
		"event_id", env.ID, "schema", env.Schema, "slot_id", slotID, "deliveries", meta.NumDelivered, "err", cause)
	_ = msg.Term()
}

// countParked counts one newly parked event. The counter is nil only for a Consumer built as a
// struct literal, and a count is then skipped rather than dereferenced.
func (c *Consumer) countParked(ctx context.Context, subject string) {
	if c.parked == nil {
		return
	}
	c.parked.Add(ctx, 1, metric.WithAttributes(attribute.String("subject", subject)))
}

// applyOffering shares the store-outcome disposition for archive/closure mutations. A missing
// pool is offered to the moot fallback first (TKT-317 D1). A publication record for the organizer
// and slot consumes the event (D7). A closure record does not, so without a publication record the
// event waits for publication to provision the pool. Other store errors retry, and success acks.
// Readiness is never touched, because none of these are version skew.
func (c *Consumer) applyOffering(ctx context.Context, msg delivery, eventID, organizerID, slotID, pool uuid.UUID, apply func() error) {
	switch err := apply(); {
	case errors.Is(err, store.ErrNotFound):
		moot, mootErr := c.st.ConsumeMootOffering(ctx, eventID, organizerID, slotID, pool)
		switch {
		case mootErr != nil:
			c.log.Error("consume offering event as moot", "event_id", eventID, "err", mootErr)
			_ = msg.NakWithDelay(5 * time.Second)
		case moot:
			c.log.Info("offering event for a moot slot with no pool; consumed as moot", "event_id", eventID, "slot_id", slotID)
			_ = msg.Ack()
		default:
			c.log.Warn("offering event precedes its pool; parking for redelivery", "event_id", eventID)
			_ = msg.NakWithDelay(5 * time.Second)
		}
	case err != nil:
		c.log.Error("apply offering event", "event_id", eventID, "err", err)
		_ = msg.Nak()
	default:
		_ = msg.Ack()
	}
}

// maxAckPending bounds the durable's outstanding deliveries. With future variants quarantined
// and acked (TKT-68), outstanding messages are just processing concurrency plus the rare
// quarantine-full NAKs — 64 is generous for both while keeping the stall bound explicit.
const maxAckPending = 64

// SupportsCatalogSchema reports whether this binary can read the given (subject, schema)
// variant. It is the reprocess-quarantine gate and derives from the same knownSchemas registry
// as live dispatch — two sources would let a binary re-inject variants it then cannot apply.
func SupportsCatalogSchema(subject string, schema int) bool {
	spec, ok := knownSchemas[subject]
	return ok && schema >= spec.min && schema <= spec.max
}

// consumerConfig is the durable's full configuration, extracted so a test can pin every field —
// most importantly the explicit MaxAckPending (TKT-68): the consumer's backpressure bound must
// be visible in code, not inherited from the nats-server default.
func (c *Consumer) consumerConfig() jetstream.ConsumerConfig {
	return jetstream.ConsumerConfig{
		Durable:        "inventory-catalog-offering",
		FilterSubjects: []string{subjectPublished, subjectArchived, subjectClosed, subjectReopened},
		DeliverPolicy:  jetstream.DeliverAllPolicy,
		AckPolicy:      jetstream.AckExplicitPolicy,
		MaxDeliver:     -1,
		MaxAckPending:  maxAckPending,
	}
}

// refreshStartupReadiness decides initial readiness from quarantine state: quarantined originals
// were acked, so a restart can no longer rediscover unresolved skew from JetStream — Postgres is
// the source of truth. Pending rows keep readiness latched false (known variants still flow);
// recovery is reprocess-quarantine + restart, never silent.
func (c *Consumer) refreshStartupReadiness(ctx context.Context) error {
	// The check-then-latch must be atomic against handle's skew latch (see
	// readinessMu): a skew event quarantined between the read and the Store
	// would otherwise be overwritten into silent readiness.
	c.readinessMu.Lock()
	defer c.readinessMu.Unlock()
	pending, err := c.st.HasPendingCatalogQuarantine(ctx)
	if err != nil {
		return fmt.Errorf("check pending catalog quarantine: %w", err)
	}
	if pending {
		c.log.Error("unresolved quarantined catalog events; staying unready until reprocess-quarantine + restart")
		return nil
	}
	// TKT-122: never latch true once termination has been observed, or under a
	// cancelled context. Both checked HERE while readinessMu is still held, so
	// they are atomic against handle's skew latch (TKT-90).
	//
	// The terminated flag is the load-bearing one and Ready() consults it too:
	// this check alone is a TOCTOU, because Wait's false latch does not take this
	// mutex and can land between the check and the Store below (ai-review). The
	// context check stays because it also covers an ordinary shutdown, where
	// there is no termination to flag.
	if c.terminated.Load() {
		return errors.New("startup readiness abandoned: consumer terminated")
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("startup readiness abandoned: %w", err)
	}
	c.ready.Store(true)
	return nil
}

func (c *Consumer) Run(ctx context.Context) error {
	stream, err := c.js.Stream(ctx, "PLATFORM")
	if err != nil {
		return err
	}
	// TKT-75 replaced the publish-only durable with the multi-subject one below; a new
	// durable replays retained archive/closure events the old filter skipped (safe through
	// consumed_events). Delete the orphan so it does not linger in stream reports.
	_ = stream.DeleteConsumer(ctx, "inventory-performance-provisioner")
	// TKT-327: BIND, never create. nats-init pre-provisions this durable under the admin
	// credential, and inventory holds no CREATE grant: its filters are plural, so a create request
	// carries them in the body, where no subject permission can constrain them (ADR-072 §5). A
	// missing or drifted durable stops the service before it consumes, reconciles or reports
	// ready (ADR-034 amendment). Nothing here recreates it.
	want := c.consumerConfig()
	cons, err := stream.Consumer(ctx, want.Durable)
	if err != nil {
		return fmt.Errorf("bind pre-provisioned durable %s on stream PLATFORM (nats-init creates it; inventory cannot): %w", want.Durable, err)
	}
	if err := verifyOfferingConfig(want, cons.CachedInfo()); err != nil {
		return err
	}
	defer c.ready.Store(false)
	// The broker's own account of why consuming stopped (TKT-123) — see access.
	var cause durableconsumer.TerminationCause
	cc, err := cons.Consume(c.receive(ctx),
		jetstream.ConsumeErrHandler(func(_ jetstream.ConsumeContext, err error) {
			if errors.Is(err, jetstream.ErrConsumerDeleted) {
				cause.MarkConsumerDeleted()
			}
		}))
	if err != nil {
		return err
	}
	defer cc.Stop()
	// TKT-122: observe termination from HERE, not after the pass below.
	//
	// Termination used to be observed only once startupConverge returned, and that
	// pass retries reconcileAttempts times with retryBackoff between them plus a
	// serial catalog call per published pool. A durable deleted inside that window
	// went unnoticed until the pass ended: honestly unready throughout (the true
	// latch is refreshStartupReadiness's last act), but alive, consuming nothing,
	// and compose does not restart an unhealthy container (ADR-017 §236-241) — so
	// the late process exit was the signal that mattered, and it was late.
	//
	// One observer goroutine, started before the pass and joined after it. Its
	// result cancels startupCtx, so a blocked catalog call unwinds promptly rather
	// than at the next retry boundary. startupConverge stays SYNCHRONOUS: running
	// it in a goroutine would let a reconciliation outlive Run and store readiness
	// true after termination, which is the failure this ticket exists to prevent.
	startupCtx, cancelStartup := context.WithCancel(ctx)
	defer cancelStartup()
	consumeDone := make(chan error, 1)
	go func() {
		err := durableconsumer.WaitWithCause(ctx, cc.Closed(), &c.ready, "inventory-catalog-offering", &cause)
		if err != nil {
			// BEFORE the cancellation, so a startup pass that is about to publish
			// readiness cannot observe "not cancelled yet" and then store true
			// over the false Wait has already latched.
			c.terminated.Store(true)
		}
		cancelStartup()
		consumeDone <- err
	}()
	// TKT-90: reconcile pool offering state against catalog before readiness —
	// dead-beyond-retention pools converge here; the quarantine latch still wins.
	// Consumption is already running: the durable's backlog drains in parallel
	// with the pass (ai-review finding 4 — the pass gates readiness, never
	// delivery). Interleaved writes are safe per pair: closure vs closure by the
	// per-slot version guard, and anything vs archive because archival is
	// terminal and offeringStatus collapses archived over closed — a post-archive
	// closure row changes nothing the read path can see.
	if err := c.startupConverge(startupCtx); err != nil {
		// Cancellation here is ambiguous by itself — it means either "the durable
		// died" or "we were asked to stop". WaitWithCause already knows which, and
		// its answer is the one main can act on: a termination carries the durable
		// diagnostic and does NOT wrap context.Canceled, so isShutdownConsumerError
		// cannot filter it away. Returning startupConverge's context.Canceled
		// instead would be filtered as a clean shutdown and the process would exit
		// 0 with nothing consuming.
		if startupCtx.Err() != nil {
			// Block, do not peek: startupCtx is cancelled, so either the observer
			// cancelled it (and has sent, or is about to) or the parent did (and
			// Wait's ctx.Done() arm returns promptly). Either way the send happens,
			// so this is bounded — and a non-blocking peek would take the default
			// branch in the window between cancelStartup and the send, losing the
			// verdict it exists to read.
			//
			// The observer's answer wins whenever it has one, WITHOUT consulting
			// ctx.Err() (ai-review): a durable that died and a SIGTERM that landed
			// a moment later both leave ctx cancelled, and gating on that returned
			// startupConverge's context.Canceled — which both mains classify as a
			// clean stop and neither logs. A real termination would have vanished
			// entirely, which is precisely what ADR-034 now promises cannot happen.
			if observed := <-consumeDone; observed != nil {
				return observed
			}
		}
		return err
	}
	// The observer has been running since consumption started. Its result now
	// decides whether this was a clean shutdown or a durable termination.
	if err := <-consumeDone; err != nil {
		return err
	}
	return fmt.Errorf("consumer stopped: %w", ctx.Err())
}
