package main

import (
	"context"
	"fmt"

	"github.com/google/uuid"

	"ticketing/services/catalog/internal/store"
)

// performanceCandidateStore is the store port of the three re-emission
// commands. *store.Postgres implements it. Each command's runner names its own
// list method, so a test fake that records method names can tell which query a
// runner used.
type performanceCandidateStore interface {
	ListPublishedUngroupedPerformances(ctx context.Context, after *uuid.UUID, limit int) ([]store.Performance, error)
	ListOrphanPreventionCandidates(ctx context.Context, after *uuid.UUID, limit int) ([]store.Performance, error)
	ListBestAvailableOrderingCandidates(ctx context.Context, after *uuid.UUID, limit int) ([]store.Performance, error)
}

// performancePublisher is the publisher port of the three re-emission commands.
// *events.JetStream implements it. Each method keeps its own deterministic
// message id and envelope builder (ADR-017, ADR-041).
type performancePublisher interface {
	PerformancePublishedBackfill(context.Context, store.Performance) error
	PerformancePublishedOrphanCorrection(context.Context, store.Performance) error
	PerformancePublishedBestAvailableOrderingCorrection(context.Context, store.Performance) error
}

// publishPerformancePages is the page loop of the three re-emission commands.
// It lists up to reemitBatchSize rows after the cursor, publishes them one by
// one in order, and moves the cursor to the last row only after the whole page
// is published. It stops on an empty page or on the first error, and it
// returns the number of successful publishes, including those on a page that
// later failed.
//
// Each invocation starts at a nil cursor, so an operator retry revisits the
// current candidate set through the same publisher. Retries and cursor
// persistence are the operator's, not this loop's.
//
// It checks ctx before each list and again when a list returns an empty page,
// so a cancellation that arrives during the terminal list is still reported
// with the count (TKT-634). A cancellation in the middle of a page stops at the
// next publish, because the publisher refuses a done context.
// List and publish errors get one wrap, with listErrorPrefix or with
// publishVerb and the row id. The caller's command name is added by main.go.
func publishPerformancePages(
	ctx context.Context,
	list func(context.Context, *uuid.UUID, int) ([]store.Performance, error),
	publish func(context.Context, store.Performance) error,
	listErrorPrefix, publishVerb string,
) (int, error) {
	published := 0
	var cursor *uuid.UUID
	for {
		if err := ctx.Err(); err != nil {
			return published, err
		}
		batch, err := list(ctx, cursor, reemitBatchSize)
		if err != nil {
			return published, fmt.Errorf("%s: %w", listErrorPrefix, err)
		}
		if len(batch) == 0 {
			return published, ctx.Err()
		}
		for i := range batch {
			perf := batch[i]
			if err := publish(ctx, perf); err != nil {
				return published, fmt.Errorf("%s %s: %w", publishVerb, perf.ID, err)
			}
			published++
		}
		last := batch[len(batch)-1].ID
		cursor = &last
	}
}
