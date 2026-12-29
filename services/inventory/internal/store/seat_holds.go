package store

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"sort"

	"github.com/google/uuid"
)

// seatRequest is a hold of named seats, or of the best contiguous run of `quantity` seats when named is nil.
type seatRequest struct {
	org, slot, ticketType uuid.UUID
	named                 []string // canonical: sorted and unique
	quantity              int32
	unitAmount            int64
	currency              string
	key, fingerprint      string
}

// CreateSeatHold holds the given seats of a seated slot. Each seat is one row in claim_seats under one buyer claim, and
// a partial unique index makes a second live claim on a seat impossible (AC1). It never calls Catalog: the caller pins
// the returned Seats after the commit (hold-then-pin, ADR-031).
func (p *Postgres) CreateSeatHold(ctx context.Context, org, slot, ticketType uuid.UUID, seats []string, unitAmount int64, currency, key string) (SeatHold, error) {
	named, err := canonicalSeats(seats)
	if err != nil {
		return SeatHold{}, err
	}
	return p.holdSeats(ctx, seatRequest{org: org, slot: slot, ticketType: ticketType, named: named, quantity: int32(len(named)),
		unitAmount: unitAmount, currency: currency, key: key, fingerprint: seatFingerprint(org, slot, ticketType, named, unitAmount, currency)})
}

// CreateBestAvailableSeatHold selects a contiguous run of `count` seats and holds it in ONE transaction under the pool
// lock (TKT-81, ADR-061 AC1). A selection outside the lock is only advice: two buyers could select the same run, or runs
// that together strand a seat. There is no retry loop, because the lock queue already serializes the buyers (AC3).
func (p *Postgres) CreateBestAvailableSeatHold(ctx context.Context, org, slot, ticketType uuid.UUID, count int32, unitAmount int64, currency, key string) (SeatHold, error) {
	if count <= 0 || count > MaxSeatsPerHold {
		return SeatHold{}, ErrSeatSetInvalid
	}
	return p.holdSeats(ctx, seatRequest{org: org, slot: slot, ticketType: ticketType, quantity: count,
		unitAmount: unitAmount, currency: currency, key: key, fingerprint: bestAvailableFingerprint(org, slot, ticketType, count, unitAmount, currency)})
}

// holdSeats is the transaction of both seated holds. The order of its steps is the design:
//
//   - The replay comes before the offering guard: a replay is not a new hold (TKT-75).
//   - The sweep comes before the selection and the seat checks, so they see a seat whose hold lapsed as free.
//   - The capacity comes before the selection. A drained pool then refuses on capacity, and it never answers "no run"
//     for a map that is full of runs.
//   - Contention and the orphan rule are checked before any write, under the lock.
func (p *Postgres) holdSeats(ctx context.Context, r seatRequest) (SeatHold, error) {
	tx, err := p.db.BeginTx(ctx, nil)
	if err != nil {
		return SeatHold{}, err
	}
	defer func() { _ = tx.Rollback() }()

	pool, err := lockPool(ctx, tx, r.org, r.slot)
	if err != nil {
		return SeatHold{}, err
	}
	if pool.kind != "seated" || !pool.seatMap.Valid {
		return SeatHold{}, ErrPoolKindMismatch
	}
	if hold, found, err := p.replaySeatHold(ctx, tx, r, pool.seatMap.UUID); err != nil || found {
		return hold, err
	}
	if err = guardOffering(pool.lifecycle, pool.closure); err != nil {
		return SeatHold{}, err
	}
	// Read the pins of the claims that the sweep expires, so that the caller can remove them from Catalog.
	expiredPins, err := seatsAboutToExpire(ctx, tx, r.slot, pool.seatMap.UUID)
	if err != nil {
		return SeatHold{}, err
	}
	if err = sweepExpired(ctx, tx, r.slot); err != nil {
		return SeatHold{}, err
	}
	headroom, err := pool.headroom(ctx, tx)
	if err != nil {
		return SeatHold{}, err
	}
	if int64(r.quantity) > headroom {
		return SeatHold{}, ErrUnavailable
	}
	seats := r.named
	if seats == nil {
		if seats, err = p.selectBestRun(ctx, tx, pool, r.quantity); err != nil {
			return SeatHold{}, err
		}
	}
	if err = checkSeatsFree(ctx, tx, pool, seats); err != nil {
		return SeatHold{}, err
	}

	c, err := p.insertBuyerHold(ctx, tx, buyerClaim{org: r.org, slot: r.slot, ticketType: r.ticketType, quantity: r.quantity,
		unitAmount: r.unitAmount, currency: r.currency, key: r.key, fingerprint: r.fingerprint})
	if err != nil {
		return SeatHold{}, err
	}
	if err = insertSeats(ctx, tx, c.ID, r.slot, seats); err != nil {
		return SeatHold{}, err
	}
	if err = appendHistory(ctx, tx, r.org, c.ID, nil, "create", "buyer", "seat_hold", r.quantity, r.quantity, "held", nil, nil); err != nil {
		return SeatHold{}, err
	}
	if err = p.commitAvailability(tx, r.slot); err != nil {
		return SeatHold{}, err
	}
	// The seats of a selected run stay in the order of the row: a run is a sequence, and "9, 10, 11" sorted as text is
	// "10, 11, 9".
	return SeatHold{Claim: c, SeatMapID: pool.seatMap.UUID, Seats: seats, PinnedBy: pinnedBy(c.ID), ExpiredPins: expiredPins}, nil
}

// replaySeatHold answers a request whose key already has a claim. It commits when it finds a live claim, or when it
// expires a lapsed one.
//
// Only the public namespace is searched (TKT-246). Migration 0016 allows one key in several reseller scopes, and a
// reseller's claim must not refuse a public request. When a seated partner sale exists, this needs the predicate that
// CreateHold uses.
func (p *Postgres) replaySeatHold(ctx context.Context, tx *sql.Tx, r seatRequest, seatMap uuid.UUID) (SeatHold, bool, error) {
	var c Claim
	var fingerprint string
	err := tx.QueryRowContext(ctx, `SELECT id,organizer_id,pool_id,quantity,status,expires_at,clock_timestamp(),now(),request_fingerprint,COALESCE(ticket_type_id,'00000000-0000-0000-0000-000000000000'::uuid),COALESCE(unit_amount,0),COALESCE(currency,'')
		FROM claims WHERE organizer_id=$1 AND idempotency_key=$2 AND reseller_scope IS NULL AND staff_scope IS NULL`, r.org, r.key).
		Scan(&c.ID, &c.OrganizerID, &c.PoolID, &c.Quantity, &c.Status, &c.ExpiresAt, &c.ServerTime, &c.snapshotTime, &fingerprint, &c.TicketTypeID, &c.UnitAmount, &c.Currency)
	if errors.Is(err, sql.ErrNoRows) {
		return SeatHold{}, false, nil
	}
	if err != nil {
		return SeatHold{}, false, err
	}
	if fingerprint != r.fingerprint {
		return SeatHold{}, false, ErrIdempotency
	}
	if c.expired() {
		if err = expireSeatedReplay(ctx, tx, r.org, c); err != nil {
			return SeatHold{}, false, err
		}
		if err = p.commitAvailability(tx, r.slot); err != nil {
			return SeatHold{}, false, err
		}
		return SeatHold{}, false, ErrSeatClaimSpent
	}
	// A replay cannot revive a claim that ended: its seats are free again, and the key is spent (TKT-654).
	if c.Status == "released" || c.Status == "expired" {
		return SeatHold{}, false, ErrSeatClaimSpent
	}
	// The status does not prove that the claim still holds its seats (TKT-662). A full refund return leaves it confirmed
	// and releases every seat row (ADR-038), and the schema permits a partial release. The caller pins the seats of this
	// answer, and Catalog does not know who holds a seat, so a wrong answer would pin a seat of another buyer. Answer the
	// original allocation or nothing: every row is live, their number is the quantity, and named seats are the same ones.
	// The seats come from the rows. A second selection could give another run under the same key.
	seats, live, err := claimedSeats(ctx, tx, r.slot, c.ID)
	if err != nil {
		return SeatHold{}, false, err
	}
	if r.named != nil {
		sort.Strings(seats)
	}
	if live != len(seats) || int32(live) != c.Quantity || (r.named != nil && !slices.Equal(seats, r.named)) {
		return SeatHold{}, false, ErrConflict
	}
	c.Kind = "buyer"
	return SeatHold{Claim: c, SeatMapID: seatMap, Seats: seats, PinnedBy: pinnedBy(c.ID), Replay: true}, true, p.commitAvailability(tx, r.slot)
}

// selectBestRun chooses the seats. A pool without an order of its seats cannot be searched, and that is a different
// answer from "no run for your party": the first one needs a new publication, and the second one a smaller party.
func (p *Postgres) selectBestRun(ctx context.Context, tx *sql.Tx, pool lockedPool, count int32) ([]string, error) {
	var ordered bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM seat_claim_adjacency WHERE pool_id=$1 AND row_key IS NOT NULL)`, pool.slot).Scan(&ordered); err != nil {
		return nil, err
	}
	if !ordered {
		return nil, ErrBestAvailableUnsupported
	}
	return bestAvailableRun(ctx, tx, pool.slot, pool.orphanPrevention, count, p.bestAvailableScan())
}

// checkSeatsFree refuses seats that another live claim holds, and names all of them, so the buyer can change the
// selection at once. Then it applies the orphan rule, but only when the pool has it: a pool without the rule runs no
// extra statement (ADR-041 AC4).
//
// The pool lock serializes every writer, so the insert meets the state that this reads. It comes before the write,
// because a refused insert of many seats would do its work under the lock. A selected run passes both checks unless the
// selection query or the projection is wrong. They stay as the boundary: orphanedSeats also refuses an unsound projection.
func checkSeatsFree(ctx context.Context, tx *sql.Tx, pool lockedPool, seats []string) error {
	contended, err := contendedSeats(ctx, tx, pool.slot, seats)
	if err != nil {
		return err
	}
	if len(contended) > 0 {
		return &SeatTakenError{Seats: contended}
	}
	if !pool.orphanPrevention {
		return nil
	}
	stranded, err := orphanedSeats(ctx, tx, pool.slot, seats)
	if err != nil {
		return err
	}
	if len(stranded) > 0 {
		return &SeatOrphanedError{Seats: stranded}
	}
	return nil
}

// insertSeats writes the seat rows of a claim. The unique index is the real protection against a double sale. After
// checkSeatsFree it cannot refuse, unless a writer appears that does not take the pool lock, and then the answer must
// still be a 409. The violation does not name the seats.
func insertSeats(ctx context.Context, tx *sql.Tx, claimID, slot uuid.UUID, seats []string) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO claim_seats(claim_id,pool_id,seat_identity) SELECT $1, $2, s FROM unnest($3::text[]) AS s`, claimID, slot, seats)
	if isUniqueViolation(err, "claim_seats_one_live_per_seat") {
		return ErrSeatTaken
	}
	return err
}
