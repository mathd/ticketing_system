package reversal

import (
	"context"
	"time"

	"github.com/google/uuid"

	"ticketing/services/commerce/internal/store"
)

type (
	claimFunc[T any] func(ctx context.Context, db store.OutboxDB, limit int, lease time.Duration) ([]T, error)
	releaseFunc      func(ctx context.Context, db store.OutboxDB, org, id, claimID uuid.UUID, ticketsAtClaim, capacityAtClaim, refused bool, cause string) error
	endFunc          func(ctx context.Context, db store.OutboxDB, org, id, claimID uuid.UUID) error
)

// dbQueue binds a Queue to the store functions of one table. It decides nothing itself.
type dbQueue[T any] struct {
	db              store.OutboxDB
	claim           claimFunc[T]
	release         releaseFunc
	finish, abandon endFunc
}

// RefundQueue is the completed refunds of order_refunds.
func RefundQueue(db store.OutboxDB) Queue[store.ClaimedReversal] {
	return dbQueue[store.ClaimedReversal]{db, store.ClaimOutstandingReversals, store.ReleaseReversalClaim, store.FinishReversalClaim, store.AbandonReversalClaim}
}

// VoidQueue is the comped-order voids of order_voids.
func VoidQueue(db store.OutboxDB) Queue[store.ClaimedVoid] {
	return dbQueue[store.ClaimedVoid]{db, store.ClaimOutstandingVoids, store.ReleaseVoidClaim, store.FinishVoidClaim, store.AbandonVoidClaim}
}

// ExchangeQueue is the settled exchanges of order_exchanges.
func ExchangeQueue(db store.OutboxDB) Queue[store.ClaimedExchangeReversal] {
	return dbQueue[store.ClaimedExchangeReversal]{db, store.ClaimOutstandingExchangeReversals, store.ReleaseExchangeReversalClaim, store.FinishExchangeReversalClaim, store.AbandonExchangeReversalClaim}
}

func (q dbQueue[T]) Claim(ctx context.Context, limit int, lease time.Duration) ([]T, error) {
	return q.claim(ctx, q.db, limit, lease)
}

func (q dbQueue[T]) Release(ctx context.Context, org, id, claimID uuid.UUID, ticketsAtClaim, capacityAtClaim, refused bool, cause string) error {
	return q.release(ctx, q.db, org, id, claimID, ticketsAtClaim, capacityAtClaim, refused, cause)
}

func (q dbQueue[T]) Finish(ctx context.Context, org, id, claimID uuid.UUID) error {
	return q.finish(ctx, q.db, org, id, claimID)
}

func (q dbQueue[T]) Abandon(ctx context.Context, org, id, claimID uuid.UUID) error {
	return q.abandon(ctx, q.db, org, id, claimID)
}
