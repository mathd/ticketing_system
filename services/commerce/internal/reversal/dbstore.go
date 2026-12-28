package reversal

import (
	"context"
	"database/sql"
	"time"

	"github.com/google/uuid"

	"ticketing/services/commerce/internal/store"
)

// DBStore binds Store to the commerce store package. A pass-through on purpose — every
// decision lives either in the store's SQL (under the claim's row lock) or in the runner
// (against this port), and a layer doing anything of its own here would be a third place to
// look for behaviour.
type DBStore struct{ DB *sql.DB }

func (d DBStore) Claim(ctx context.Context, limit int, lease time.Duration) ([]store.ClaimedReversal, error) {
	return store.ClaimOutstandingReversals(ctx, d.DB, limit, lease)
}

func (d DBStore) Release(ctx context.Context, org, refundID, claimID uuid.UUID, voidedAtClaim, capacityAtClaim, refused bool, cause string) error {
	return store.ReleaseReversalClaim(ctx, d.DB, org, refundID, claimID, voidedAtClaim, capacityAtClaim, refused, cause)
}

func (d DBStore) Finish(ctx context.Context, org, refundID, claimID uuid.UUID) error {
	return store.FinishReversalClaim(ctx, d.DB, org, refundID, claimID)
}

func (d DBStore) Abandon(ctx context.Context, org, refundID, claimID uuid.UUID) error {
	return store.AbandonReversalClaim(ctx, d.DB, org, refundID, claimID)
}

func (d DBStore) Backlog(ctx context.Context) (store.ReversalBacklog, error) {
	return store.ReadReversalBacklog(ctx, d.DB)
}

func (d DBStore) ClaimVoids(ctx context.Context, limit int, lease time.Duration) ([]store.ClaimedVoid, error) {
	return store.ClaimOutstandingVoids(ctx, d.DB, limit, lease)
}

func (d DBStore) ReleaseVoid(ctx context.Context, org, voidID, claimID uuid.UUID, voidedAtClaim, capacityAtClaim, refused bool, cause string) error {
	return store.ReleaseVoidClaim(ctx, d.DB, org, voidID, claimID, voidedAtClaim, capacityAtClaim, refused, cause)
}

func (d DBStore) FinishVoid(ctx context.Context, org, voidID, claimID uuid.UUID) error {
	return store.FinishVoidClaim(ctx, d.DB, org, voidID, claimID)
}

func (d DBStore) AbandonVoid(ctx context.Context, org, voidID, claimID uuid.UUID) error {
	return store.AbandonVoidClaim(ctx, d.DB, org, voidID, claimID)
}
