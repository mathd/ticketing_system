package store

import (
	"context"
	"database/sql"
	"errors"

	"github.com/google/uuid"
)

// The two live decision paths, redeemSingle and admitPass, share these steps
// (TKT-620). Reconciliation shares the ticket lock. Each caller keeps its own acquisition site, rollback and release,
// commit, and clock read, so the transaction boundary stays visible where the
// decision is made.

// lockTicketIdentity locks the ticket row and returns its identity. A ticket
// that does not exist, or whose order, organizer or slot differs from the signed
// credential, is ErrTicketCredential. Any other error is returned unchanged: the
// availability tests match this exact statement text, and a failure after
// handoff must stay an ordinary error (TKT-557).
//
// The row lock is what serializes a scan with the refund and exchange writers,
// which lock the same row before they append. Read every commercial fact after
// this call, never before it.
func lockTicketIdentity(ctx context.Context, tx *sql.Tx, in RedeemInput) (TicketIdentity, error) {
	var id TicketIdentity
	err := tx.QueryRowContext(ctx, `SELECT order_id,organizer_id,slot_id FROM tickets WHERE id=$1 FOR UPDATE`, in.TicketID).
		Scan(&id.OrderID, &id.OrganizerID, &id.SlotID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return TicketIdentity{}, ErrTicketCredential
		}
		return TicketIdentity{}, err
	}
	if id.OrderID != in.OrderID || id.OrganizerID != in.OrganizerID || id.SlotID != in.SlotID {
		return TicketIdentity{}, ErrTicketCredential
	}
	return id, nil
}

// liveCommercialRefusal returns DecisionRefunded or DecisionExchanged for a voided
// ticket, and the empty Decision otherwise. It reads on the caller's transaction,
// under the lock from lockTicketIdentity, and it never commits.
//
// The caller must refuse BEFORE it verifies the chain (TKT-157, TKT-166, ADR-038,
// ADR-039). A chain that does not verify takes the §D6 degraded posture and admits
// once. A later check would let a refunded ticket through once, and an exchanged
// ticket in beside its live replacement. Commercial validity is not a chain-health
// question.
//
// The refund is read first. A historical ticket can hold both facts, and the
// validity read gives the refund the same precedence.
func liveCommercialRefusal(ctx context.Context, tx *sql.Tx, ticketID uuid.UUID) (Decision, error) {
	refunded, err := ticketRefunded(ctx, tx, ticketID)
	if err != nil {
		return "", err
	}
	if refunded {
		return DecisionRefunded, nil
	}
	exchanged, err := ticketExchanged(ctx, tx, ticketID)
	if err != nil {
		return "", err
	}
	if exchanged {
		return DecisionExchanged, nil
	}
	return "", nil
}
