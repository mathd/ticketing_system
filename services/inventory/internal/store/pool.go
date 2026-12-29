package store

import (
	"context"
	"database/sql"
	"errors"

	"github.com/google/uuid"
)

// The steps that the claim writers share. Each writer keeps its own order of these steps: pool lock, replay, offering,
// expiry sweep, channel, capacity, writes (ADR-010, ADR-024, ADR-027).

// lockedPool is a pool row as of the lock that this transaction took on it.
type lockedPool struct {
	slot                     uuid.UUID
	capacity, confirmed      int32
	target                   sql.NullInt32
	lifecycle, closure, kind string
	allocationRevision       int64
	seatMap                  uuid.NullUUID
	orphanPrevention         bool
}

// lockPool takes the pool lock, which every claim writer takes first (ADR-010), and reads the pool. A slot of another
// organizer is ErrNotFound.
//
// closure_status stays the last column. The lock-handshake tests find this statement by its text
// (docs/learnings/2026-07-16-lock-handshakes-pin-the-exact-statement.md).
func lockPool(ctx context.Context, tx *sql.Tx, org, slot uuid.UUID) (lockedPool, error) {
	p := lockedPool{slot: slot}
	err := tx.QueryRowContext(ctx, `SELECT capacity,confirmed_quantity,target_capacity,lifecycle_status,allocation_revision,seat_map_id,orphan_prevention_enabled,inventory_kind,closure_status FROM inventory_pools WHERE slot_id=$1 AND organizer_id=$2 FOR UPDATE`, slot, org).
		Scan(&p.capacity, &p.confirmed, &p.target, &p.lifecycle, &p.allocationRevision, &p.seatMap, &p.orphanPrevention, &p.kind, &p.closure)
	if errors.Is(err, sql.ErrNoRows) {
		return lockedPool{}, ErrNotFound
	}
	return p, err
}

// lockPoolRow takes the same lock for a writer that already knows the pool of its claim.
func lockPoolRow(ctx context.Context, tx *sql.Tx, slot uuid.UUID) error {
	_, err := tx.ExecContext(ctx, `SELECT 1 FROM inventory_pools WHERE slot_id=$1 FOR UPDATE`, slot)
	return err
}

// limit is the most that new demand can reach. A pending cut (TKT-76) limits it to the requested target and not to the
// clamped capacity.
func (p lockedPool) limit() int32 {
	if p.target.Valid {
		return p.target.Int32
	}
	return p.capacity
}

// liveHeld is the quantity of the pool's live claims. Together with the confirmed quantity, it is the pool's demand.
func liveHeld(ctx context.Context, tx *sql.Tx, slot uuid.UUID) (int32, error) {
	var held int32
	err := tx.QueryRowContext(ctx, `SELECT COALESCE(sum(quantity),0) FROM claims WHERE pool_id=$1 AND `+liveClaims, slot).Scan(&held)
	return held, err
}

// headroom is how much more demand the pool can take. It is negative while a cut drains. Call it after sweepExpired.
//
// It uses the values from the lock, before the sweep. The sweep can settle a pending cut, but it cannot change this
// limit: it sets capacity to GREATEST(target, demand), and it clears the target only when demand is at or below it. The
// arithmetic is 64-bit, because three valid 32-bit counters can overflow a 32-bit sum.
func (p lockedPool) headroom(ctx context.Context, tx *sql.Tx) (int64, error) {
	held, err := liveHeld(ctx, tx, p.slot)
	return int64(p.limit()) - int64(p.confirmed) - int64(held), err
}

// channelAdmission is a channel that may sell now.
type channelAdmission struct {
	channel   string
	allocated bool  // the channel has an active allocation
	cap       int32 // of that allocation
	// presaleCode is the code to record on the claim. It is empty when the channel needs no code: a stored code that
	// nothing checked would let a caller write any text into a column that the reports read.
	presaleCode string
}

// admitChannel decides if a claim that makes NEW consumption may use the channel. It judges the sales window, then the
// seller, then the unlock code, and all of them before any capacity check:
//
//   - They are properties of the channel, and capacity is a property of the pool. With capacity first, a closed or bound
//     channel looks like a sellout exactly when the pool is busiest (TKT-238).
//   - The window is first. A closed channel sells to nobody, so "you are not the seller" would tell a prober that the
//     channel is bound (TKT-246).
//   - The code is last, because redeemPresaleCode writes. A refusal after it would use up a redemption for a caller who
//     could never buy (TKT-239, ADR-064).
//
// A wrong seller gets ErrUnavailable and no sentinel of its own, for the same reason: `sold_by` must not be discoverable.
// A channel without an active allocation is no error here. fitsChannel refuses it as a capacity shortage, because there is
// no channel that could be closed.
//
// The window is read under the pool lock at clock_timestamp(). The pool lock does not serialize a code, which spans
// slots, so redeemPresaleCode takes its own row lock and judges the window again after it (TKT-544).
func admitChannel(ctx context.Context, tx *sql.Tx, org, slot uuid.UUID, channel, presaleCode string, reseller uuid.UUID, quantity int32) (channelAdmission, error) {
	a := channelAdmission{channel: channel}
	if channel == "" {
		return a, nil
	}
	var requiresCode, open bool
	var soldBy uuid.NullUUID
	err := tx.QueryRowContext(ctx, `SELECT cap, requires_code, sold_by, (`+windowOpen+`) FROM channel_allocations WHERE pool_id=$1 AND channel_code=$2 AND `+activeAllocation, slot, channel).
		Scan(&a.cap, &requiresCode, &soldBy, &open)
	if errors.Is(err, sql.ErrNoRows) {
		return a, nil
	}
	if err != nil {
		return channelAdmission{}, err
	}
	a.allocated = true
	if !open {
		return channelAdmission{}, ErrChannelWindowClosed
	}
	if !sellerAdmits(soldBy, reseller) {
		return channelAdmission{}, ErrUnavailable
	}
	if requiresCode {
		if err = redeemPresaleCode(ctx, tx, org, slot, channel, presaleCode, quantity); err != nil {
			return channelAdmission{}, err
		}
		a.presaleCode = presaleCode
	}
	return a, nil
}

// checkCap refuses a quantity that the channel's allocation cannot take. Every capacity refusal of a channel is
// ErrUnavailable and never ErrSoldOut: a distinct answer would tell a prober which channels exist (ADR-082).
func (a channelAdmission) checkCap(ctx context.Context, tx *sql.Tx, slot uuid.UUID, quantity int32) error {
	if !a.allocated {
		return ErrUnavailable
	}
	var consumed int64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(sum(`+consumedQuantity+`),0) FROM claims WHERE pool_id=$1 AND channel_code=$2 AND `+consumingClaims, slot, a.channel).Scan(&consumed); err != nil {
		return err
	}
	if consumed+int64(quantity) > int64(a.cap) {
		return ErrUnavailable
	}
	return nil
}

// reservedForChannels is the capacity that active allocations keep from demand without a channel.
func reservedForChannels(ctx context.Context, tx *sql.Tx, slot uuid.UUID) (int64, error) {
	var reserved int64
	err := tx.QueryRowContext(ctx, reservedForChannelsSQL, slot).Scan(&reserved)
	return reserved, err
}

// buyerClaim is a new buyer claim and the columns that only the claims table has.
type buyerClaim struct {
	org, slot, ticketType uuid.UUID
	quantity              int32
	unitAmount            int64
	currency, channel     string
	presaleCode           string
	key, fingerprint      string
	reseller              uuid.UUID
	staff                 bool // staff made the hold, so its key is in the staff namespace
}

// insertBuyerHold writes the claim with the store's TTL.
//
// The expiry uses clock_timestamp() and not now(). The TTL is time that the buyer gets, and now() is the start of the
// transaction, so the wait for the pool lock would be taken from it: under contention a hold could be returned already
// expired (TKT-148). server_time is the buyer's reference for the countdown, so it uses the same clock. The capacity
// reads stay on now(). ADR-024 records why the two clocks cannot oversell.
func (p *Postgres) insertBuyerHold(ctx context.Context, tx *sql.Tx, h buyerClaim) (Claim, error) {
	c := Claim{ID: uuid.New(), OrganizerID: h.org, PoolID: h.slot, TicketTypeID: h.ticketType, Quantity: h.quantity, UnitAmount: h.unitAmount, Currency: h.currency, Status: "held", Channel: h.channel, Kind: "buyer"}
	err := tx.QueryRowContext(ctx, `INSERT INTO claims(id,organizer_id,pool_id,ticket_type_id,quantity,unit_amount,currency,status,expires_at,idempotency_key,request_fingerprint,claim_kind,channel_code,presale_code,reseller_scope,staff_scope)
		VALUES($1,$2,$3,$4,$5,$6,$7,'held',clock_timestamp()+$8::interval,$9,$10,'buyer',NULLIF($11,''),NULLIF($12,''),$13,NULLIF($14,false)) RETURNING expires_at,clock_timestamp()`,
		c.ID, h.org, h.slot, h.ticketType, h.quantity, h.unitAmount, h.currency, p.ttl.String(), h.key, h.fingerprint, h.channel, h.presaleCode, resellerScope(h.reseller), h.staff).
		Scan(&c.ExpiresAt, &c.ServerTime)
	if err != nil {
		return Claim{}, idempotencyConflict(err)
	}
	return c, nil
}

// carve takes quantity out of a held claim that the caller locked, and returns the state that it leaves. A claim that
// is taken whole is released and keeps its quantity for the record. It no longer counts against capacity.
func carve(ctx context.Context, tx *sql.Tx, c Claim, quantity int32) (status string, remaining int32, err error) {
	if c.Status != "held" || quantity > c.Quantity {
		return "", 0, ErrConflict
	}
	if quantity == c.Quantity {
		_, err = tx.ExecContext(ctx, `UPDATE claims SET status='released',updated_at=now() WHERE id=$1`, c.ID)
		return "released", 0, err
	}
	_, err = tx.ExecContext(ctx, `UPDATE claims SET quantity=quantity-$1,updated_at=now() WHERE id=$2`, quantity, c.ID)
	return "held", c.Quantity - quantity, err
}
