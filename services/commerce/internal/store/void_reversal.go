package store

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/google/uuid"
)

// ClaimedVoid is one leased comped-order void whose tickets or capacity are still owed.
type ClaimedVoid struct {
	Void    OrderVoid
	ClaimID uuid.UUID
}

// ClaimOutstandingVoids leases voids whose reversal is still owed, oldest due first. It is the void half of
// ClaimOutstandingReversals, and the lease works the same way.
//
// The claim joins the source reservation of the same organizer BEFORE it takes the lease. A lease on a row that a
// later join drops is never released (TKT-267). The refund claim reads a derived column instead of the join, so
// that a long run of malformed rows cannot make it slow (ADR-070). Voids do not need that: BindOrderVoid is the
// only writer, it checks the organizer, and comped orders that wait for a void are few.
func ClaimOutstandingVoids(ctx context.Context, db OutboxDB, limit int, lease time.Duration) ([]ClaimedVoid, error) {
	rows, err := db.QueryContext(ctx, `
		WITH claimable AS (
			SELECT v.organizer_id, v.id, r.hold_id
			FROM order_voids v
			JOIN orders o ON o.id=v.order_id
			JOIN reservations r ON r.id=o.reservation_id AND r.organizer_id=v.organizer_id
			WHERE (v.tickets_voided_at IS NULL OR v.capacity_returned_at IS NULL)
			  AND v.reversal_parked_at IS NULL
			  AND v.reversal_next_attempt_at<=now()
			  AND (v.reversal_lease_until IS NULL OR v.reversal_lease_until<=now())
			ORDER BY v.reversal_next_attempt_at
			FOR UPDATE OF v SKIP LOCKED
			LIMIT $1
		)
		UPDATE order_voids v
		SET reversal_lease_until=now()+make_interval(secs => $2), reversal_claim_id=$3
		FROM claimable c
		WHERE v.organizer_id=c.organizer_id AND v.id=c.id
		RETURNING v.organizer_id, v.id, v.order_id, v.quantity, v.actor, v.reason,
		          v.tickets_voided_at, v.capacity_returned_at, c.hold_id, v.reversal_claim_id`,
		limit, lease.Seconds(), uuid.New())
	if err != nil {
		return nil, fmt.Errorf("claim outstanding voids: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []ClaimedVoid
	for rows.Next() {
		var c ClaimedVoid
		var voided, returned sql.NullTime
		if err := rows.Scan(&c.Void.OrganizerID, &c.Void.ID, &c.Void.OrderID, &c.Void.Quantity, &c.Void.Actor, &c.Void.Reason,
			&voided, &returned, &c.Void.HoldID, &c.ClaimID); err != nil {
			return nil, err
		}
		c.Void.TicketsVoided, c.Void.CapacityReturned = voided.Valid, returned.Valid
		out = append(out, c)
	}
	return out, rows.Err()
}

func ReleaseVoidClaim(ctx context.Context, db OutboxDB, org, voidID, claimID uuid.UUID, voidedAtClaim, capacityAtClaim, refused bool, cause string) error {
	return voidReversals.release(ctx, db, org, voidID, claimID, voidedAtClaim, capacityAtClaim, refused, cause)
}

func FinishVoidClaim(ctx context.Context, db OutboxDB, org, voidID, claimID uuid.UUID) error {
	return voidReversals.finish(ctx, db, org, voidID, claimID)
}

func AbandonVoidClaim(ctx context.Context, db OutboxDB, org, voidID, claimID uuid.UUID) error {
	return voidReversals.abandon(ctx, db, org, voidID, claimID)
}
