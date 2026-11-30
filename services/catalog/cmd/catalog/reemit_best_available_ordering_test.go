package main

import (
	"context"
	"errors"
	"io"
	"testing"

	"github.com/google/uuid"

	"ticketing/services/catalog/internal/events"
	"ticketing/services/catalog/internal/store"
)

func TestBestAvailableOrderingCorrectionPaginatesAndReruns(t *testing.T) {
	f := &reemitFake{t: t, rows: []store.Performance{}}
	for range reemitBatchSize + 2 {
		row := perfRow("single")
		row.SeatMapID = new(uuid.UUID)
		*row.SeatMapID = uuid.New()
		f.rows = append(f.rows, row)
	}
	emittedIDs := func() []string {
		ids := make([]string, 0, len(f.published))
		for _, perf := range f.published {
			ids = append(ids, events.BestAvailableOrderingCorrectionEventID(perf))
		}
		return ids
	}

	n, err := runReemitBestAvailableOrdering(context.Background(), io.Discard, f, f)
	if err != nil || n != len(f.rows) || len(f.published) != len(f.rows) {
		t.Fatalf("corrected=%d emitted=%d err=%v, want %d", n, len(f.published), err, len(f.rows))
	}
	if listCalls(f) < 2 {
		t.Fatalf("trace = %v, want keyset pagination", f.calls)
	}
	if !publishedThrough(f, "PerformancePublishedBestAvailableOrderingCorrection") {
		t.Fatalf("trace %v: every publish must use the ordering correction port", f.calls)
	}
	firstRunIDs := emittedIDs()
	secondCount, err := runReemitBestAvailableOrdering(context.Background(), io.Discard, f, f)
	if err != nil || secondCount != len(f.rows) {
		t.Fatalf("second run corrected=%d err=%v, want %d", secondCount, err, len(f.rows))
	}
	allIDs := emittedIDs()
	if len(allIDs) != 2*len(firstRunIDs) {
		t.Fatalf("total emitted ids = %d, want %d", len(allIDs), 2*len(firstRunIDs))
	}
	for i, id := range firstRunIDs {
		if got := allIDs[len(firstRunIDs)+i]; got != id {
			t.Fatalf("second run id[%d] = %s, want deterministic id %s", i, got, id)
		}
	}
}

func TestBestAvailableOrderingCorrectionStopsOnPublishFailure(t *testing.T) {
	f := &reemitFake{t: t, rows: []store.Performance{perfRow("single")},
		onPublish: func(store.Performance) error { return errors.New("publish failed") }}
	if _, err := runReemitBestAvailableOrdering(context.Background(), io.Discard, f, f); err == nil {
		t.Fatal("publish failure must stop the wave")
	}
}

func TestReemitBestAvailableOrderingRejectsArguments(t *testing.T) {
	if err := reemitBestAvailableOrdering([]string{"--all"}); err == nil {
		t.Fatal("unexpected arguments must return a usage error")
	}
}

// TKT-617: the ordering correction runner, against the same contract.
func TestReemitBestAvailableOrderingRunner(t *testing.T) { testReemitRunner(t, orderingCommand) }
