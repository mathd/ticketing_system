package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
)

// Group/agency reservations (TKT-79 / ADR-027): staff-placed claims with an explicit
// expiry (not the cart TTL) and a named counterparty, drawn down into buyer holds
// partially and repeatedly. They reuse the ADR-023 mechanics wholesale: the claim_history
// idempotency registry, the quantity-neutral carve under the pool lock, and the ADR-010
// lock order (pool row first, then claim rows). Expiry rides the buyer lifecycle —
// liveClaims keys on expires_at alone — so unconverted quantity returns to sale lazily,
// by DB time, with no sweeper.

type GroupReservation struct {
	ID           uuid.UUID  `json:"hold_id"`
	OrganizerID  uuid.UUID  `json:"organizer_id"`
	PoolID       uuid.UUID  `json:"slot_id"`
	Quantity     int32      `json:"quantity"`
	Counterparty string     `json:"counterparty"`
	Channel      string     `json:"channel,omitempty"`
	Status       string     `json:"status"`
	ExpiresAt    *time.Time `json:"expires_at,omitempty"`
	ServerTime   time.Time  `json:"server_time"`
}

func (p *Postgres) PlaceGroupReservation(ctx context.Context, org, slot uuid.UUID, qty int32, counterparty string, expiresAt time.Time, channel, actor, reason, key string, opts ...HoldOption) (GroupReservation, bool, error) {
	var o holdOptions
	for _, opt := range opts {
		opt(&o)
	}
	presaleCode := o.presaleCode
	if qty <= 0 {
		return GroupReservation{}, false, fmt.Errorf("quantity must be positive")
	}
	fp := groupPlaceFingerprint(org, slot, qty, counterparty, expiresAt, channel, presaleCode)
	tx, err := p.db.BeginTx(ctx, nil)
	if err != nil {
		return GroupReservation{}, false, err
	}
	defer func() { _ = tx.Rollback() }()
	pool, err := lockPool(ctx, tx, org, slot)
	if err != nil {
		return GroupReservation{}, false, err
	}
	// A seated pool holds seat-by-seat only (TKT-80 AC2); draw-down acts on reservations
	// placed here, so this Place entry point is the guard.
	if pool.kind == "seated" {
		return GroupReservation{}, false, ErrPoolKindMismatch
	}
	prior, found, err := registryLookup(ctx, tx, org, key, fp)
	if err != nil {
		return GroupReservation{}, false, err
	}
	if found {
		h := GroupReservation{ID: prior.claimID, OrganizerID: org, PoolID: slot, Quantity: prior.quantity, Counterparty: counterparty, Channel: channel, Status: prior.statusAfter, ExpiresAt: &expiresAt, ServerTime: time.Now().UTC()}
		return h, true, p.commitAvailability(tx, slot)
	}
	// Same replay-then-guard order as every staff op (TKT-75 AC2).
	if err = guardOffering(pool.lifecycle, pool.closure); err != nil {
		return GroupReservation{}, false, err
	}
	// The explicit expiry must still be in the future at decision time
	// (clock_timestamp, not now()): a placement queued on the pool lock across its own
	// expiry would otherwise admit with stale transaction time — the TKT-78 lock-queue
	// cutoff rule. liveClaims itself deliberately stays on now() (ADR-024/ADR-027).
	var future bool
	if err = tx.QueryRowContext(ctx, `SELECT $1::timestamptz > clock_timestamp()`, expiresAt).Scan(&future); err != nil {
		return GroupReservation{}, false, err
	}
	if !future {
		return GroupReservation{}, false, ErrConflict
	}
	if err = sweepExpired(ctx, tx, slot); err != nil {
		return GroupReservation{}, false, err
	}
	// The channel is judged as in CreateHold, because a placement creates NEW consumption. A placement carries no
	// credential, so without the seller check it would consume a bound allocation freely (TKT-246).
	//
	// DrawDownGroupReservation is deliberately NOT gated (ADR-054, ADR-064): a draw-down is
	// quantity-neutral, so it consumes and redeems nothing new. A gate there would strand
	// capacity that an agency was granted inside the window.
	admission, err := admitChannel(ctx, tx, org, slot, channel, presaleCode, o.reseller, qty)
	if err != nil {
		return GroupReservation{}, false, err
	}
	// Reservations are new demand: a draining cut (TKT-76) bounds them by the target.
	headroom, err := pool.headroom(ctx, tx)
	if err != nil {
		return GroupReservation{}, false, err
	}
	if int64(qty) > headroom {
		return GroupReservation{}, false, ErrUnavailable
	}
	if channel != "" {
		// A channel reservation needs an active allocation with headroom (ADR-024).
		if err = admission.checkCap(ctx, tx, slot, qty); err != nil {
			return GroupReservation{}, false, err
		}
	} else {
		// An unchanneled reservation may not eat capacity reserved for active allocations.
		reserved, err := reservedForChannels(ctx, tx, slot)
		if err != nil {
			return GroupReservation{}, false, err
		}
		if int64(qty) > headroom-reserved {
			return GroupReservation{}, false, ErrUnavailable
		}
	}
	h := GroupReservation{ID: uuid.New(), OrganizerID: org, PoolID: slot, Quantity: qty, Counterparty: counterparty, Channel: channel, Status: "held"}
	// The SOURCE reservation cites the code, and every draw-down child INHERITS the
	// citation (ADR-064 §6; DrawDownGroupReservation below). That is not a double
	// count: a committed draw-down preserves the code's counted usage. A partial draw
	// decrements the held source by exactly the drawn quantity; a whole draw releases
	// the source, which keeps its quantity for the record but no longer counts, while
	// the child carries all of it. The redemption happened here, once; a draw-down
	// moves it and redeems nothing.
	err = tx.QueryRowContext(ctx, `INSERT INTO claims(id,organizer_id,pool_id,quantity,status,expires_at,idempotency_key,request_fingerprint,claim_kind,channel_code,reservation_counterparty,presale_code,staff_scope)
		VALUES($1,$2,$3,$4,'held',$5,$6,$7,'reservation',NULLIF($8,''),$9,NULLIF($10,''),true) RETURNING expires_at,now()`,
		h.ID, org, slot, qty, expiresAt, key, fp, channel, counterparty, admission.presaleCode).Scan(&h.ExpiresAt, &h.ServerTime)
	if err != nil {
		return GroupReservation{}, false, idempotencyConflict(err)
	}
	if err = appendHistory(ctx, tx, org, h.ID, nil, "reserve", actor, reason, qty, qty, "held", &key, &fp); err != nil {
		return GroupReservation{}, false, err
	}
	return h, false, p.commitAvailability(tx, slot)
}

// DrawDownGroupReservation atomically carves qty out of a group reservation into a normal
// buyer hold (TTL, ticket type, price), exactly like ConvertOperational: the swap is
// quantity-neutral under the pool lock, so the remainder is never publicly claimable in
// between (AC2). The child inherits the source's channel — commerce cannot reattribute
// consumption across allocations. The source's own expiry is decided at decision time
// (clock_timestamp): a draw-down queued on the pool lock across the cutoff rejects, and
// settles the lazy expiry in the same transaction.
func (p *Postgres) DrawDownGroupReservation(ctx context.Context, org, id, ticketType, expectedSlot uuid.UUID, qty int32, unitAmount int64, currency, actor, reason, key string) (ConvertResult, bool, error) {
	if qty <= 0 {
		return ConvertResult{}, false, fmt.Errorf("quantity must be positive")
	}
	fingerprint := func(unitAmount int64, currency string) string {
		return groupDrawFingerprint(org, id, ticketType, expectedSlot, qty, unitAmount, currency)
	}
	pool, err := p.poolOf(ctx, org, id)
	if err != nil {
		return ConvertResult{}, false, err
	}
	tx, err := p.db.BeginTx(ctx, nil)
	if err != nil {
		return ConvertResult{}, false, err
	}
	defer func() { _ = tx.Rollback() }()
	// The comment marks this exact statement for the contention handshake
	// (docs/learnings/2026-07-16-lock-handshakes-pin-the-exact-statement.md).
	if _, err = tx.ExecContext(ctx, `SELECT 1 /* grp-draw pool lock */ FROM inventory_pools WHERE slot_id=$1 FOR UPDATE`, pool); err != nil {
		return ConvertResult{}, false, err
	}
	res, fp, found, err := convertReplay(ctx, tx, org, id, key, unitAmount, currency, fingerprint)
	if err != nil {
		return ConvertResult{}, false, err
	}
	if found {
		return res, true, p.commitAvailability(tx, pool)
	}
	var c Claim
	var channel string
	var decision time.Time
	// sourcePresaleCode is read under the SAME row lock as the rest of the source,
	// so the citation the child inherits cannot be a different code than the one
	// whose units are being moved.
	//
	// `decision` is clock_timestamp() in the target list of a FOR UPDATE. If this
	// statement WAITED on the row lock, that value would be stale: PostgreSQL
	// computes the target list before the wait, and does not compute it again
	// when the holder ends without updating the row (TKT-380 probe 1 schedule W,
	// which TKT-544 fixed in redeemPresaleCode). Here the statement cannot wait in
	// a shipped schedule, and only because of today's writers:
	//
	//   - every application writer of a claims row takes that claim's pool lock
	//     first, and this transaction already holds it;
	//   - every insert that takes FOR KEY SHARE on a claims row through a foreign
	//     key (claim_history.claim_id and related_claim_id; claim_seats) cites a
	//     claim of the pool its own transaction has locked.
	//
	// That is a property of the writers at TKT-544, found by inspection, not of
	// this statement. A new writer that locks a claims row without its pool lock
	// makes this decision stale: then read the time in a separate statement after
	// the lock, as redeemPresaleCode does.
	var sourcePresaleCode string
	err = tx.QueryRowContext(ctx, `SELECT id,organizer_id,pool_id,quantity,status,COALESCE(channel_code,''),COALESCE(presale_code,''),expires_at,clock_timestamp(),claim_kind FROM claims WHERE id=$1 AND organizer_id=$2 FOR UPDATE`, id, org).
		Scan(&c.ID, &c.OrganizerID, &c.PoolID, &c.Quantity, &c.Status, &channel, &sourcePresaleCode, &c.ExpiresAt, &decision, &c.Kind)
	if errors.Is(err, sql.ErrNoRows) {
		return ConvertResult{}, false, ErrNotFound
	}
	if err != nil {
		return ConvertResult{}, false, err
	}
	if c.Kind != "reservation" {
		return ConvertResult{}, false, ErrNotFound
	}
	// Lazy expiry, decided at decision time: commit the settlement (like CreateHold's
	// expired-replay path), then reject the draw.
	if c.Status == "held" && c.ExpiresAt != nil && !c.ExpiresAt.After(decision) {
		if _, err = tx.ExecContext(ctx, `UPDATE claims SET status='expired',updated_at=now() WHERE id=$1`, id); err != nil {
			return ConvertResult{}, false, err
		}
		if err = appendHistory(ctx, tx, org, id, nil, "expire", "system", "ttl_elapsed", c.Quantity, 0, "expired", nil, nil); err != nil {
			return ConvertResult{}, false, err
		}
		if err = reconcileCapacity(ctx, tx, pool); err != nil {
			return ConvertResult{}, false, err
		}
		if err = p.commitAvailability(tx, pool); err != nil {
			return ConvertResult{}, false, err
		}
		return ConvertResult{}, false, ErrConflict
	}
	// Precondition, not post-check: a wrong ticket type rejects with the source intact.
	if c.PoolID != expectedSlot {
		return ConvertResult{}, false, ErrConflict
	}
	status, remaining, err := carve(ctx, tx, c, qty)
	if err != nil {
		return ConvertResult{}, false, err
	}
	// The child INHERITS the source's channel and presale code (ADR-064 §6). That counts nothing twice: a draw-down
	// takes exactly qty from the source, or releases it whole. Without the code, the units stay consumed while the
	// redemption count forgets them, and a code capped at 10 could grant 20.
	child, err := p.insertBuyerHold(ctx, tx, buyerClaim{org: org, slot: pool, ticketType: ticketType, quantity: qty, unitAmount: unitAmount, currency: currency,
		channel: channel, presaleCode: sourcePresaleCode, key: key, fingerprint: fp, staff: true})
	if err != nil {
		return ConvertResult{}, false, err
	}
	if err = appendHistory(ctx, tx, org, id, &child.ID, "draw_down", actor, reason, qty, remaining, status, &key, &fp); err != nil {
		return ConvertResult{}, false, err
	}
	res = ConvertResult{Child: child, SourceID: id, SourceRemaining: remaining, SourceStatus: status}
	return res, false, p.commitAvailability(tx, pool)
}

// groupPlaceFingerprint is the grp-place request identity.
//
// FRAMED, kind "grp-place/v2" (TKT-313). counterparty and channel are free text that sit
// BETWEEN fixed-format parts, and opFingerprint joins its parts with spaces, unframed: a
// counterparty ending " 2027-01-01T00:00:00Z" plus a channel of "<an expiry> " gave the same
// bytes as a different counterparty, expiry and channel, so a reused key REPLAYED the first
// placement instead of answering ErrIdempotency — executed, not theorised. Each free-text part
// is length-prefixed, the way fingerprint() frames its optional parts.
//
// The kind tag is bumped so no framed input can ever equal a LEGACY grp-place input (a legacy
// counterparty "4:Acme" with channel "0:" would otherwise match a framed "Acme" with no
// channel). Consequence, accepted at shaping: a grp-place retry spanning the deploy answers
// ErrIdempotency — it fails closed, never re-executes — and a group placement is a staff hold
// with an explicit expiry, not on ADR-023's crash-repair path. The kinds that ARE on it
// (op-convert, grp-draw) keep their exact bytes, pinned by golden literals.
//
// The presale code enters the fingerprint (ai-review finding 2): without it, reusing an
// idempotency key with a DIFFERENT, absent, exhausted or wrong-channel code replays the
// original reservation as a success instead of refusing. It stays appended only when
// non-empty, and framed.
func groupPlaceFingerprint(org, slot uuid.UUID, qty int32, counterparty string, expiresAt time.Time, channel, presaleCode string) string {
	fpParts := []any{"grp-place/v2", org, slot, qty,
		fmt.Sprintf("%d:%s", len(counterparty), counterparty),
		expiresAt.UTC().Format(time.RFC3339Nano),
		fmt.Sprintf("%d:%s", len(channel), channel)}
	if presaleCode != "" {
		fpParts = append(fpParts, fmt.Sprintf("c%d:%s:p%d:%s", len(channel), channel, len(presaleCode), presaleCode))
	}
	return opFingerprint(fpParts...)
}
