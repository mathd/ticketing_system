package main

import (
	"context"
	"errors"
	"io"
	"testing"

	"github.com/google/uuid"

	"ticketing/services/catalog/internal/store"
)

func enabledSeatedRow() store.Performance {
	p := perfRow("single")
	mapID := uuid.New()
	p.SeatMapID = &mapID
	p.OrphanPreventionEnabled = true
	return p
}

// TestOrphanCorrectionPublishesEveryCandidate verifies that each listed row reaches
// the correction publisher with the fields needed to build the event.
func TestOrphanCorrectionPublishesEveryCandidate(t *testing.T) {
	rows := []store.Performance{enabledSeatedRow(), enabledSeatedRow()}
	f := &reemitFake{t: t, rows: rows}
	n, err := runReemitOrphanPrevention(context.Background(), io.Discard, f, f)
	if err != nil {
		t.Fatal(err)
	}
	if n != len(rows) || len(f.published) != len(rows) {
		t.Fatalf("corrected=%d published=%d, want %d", n, len(f.published), len(rows))
	}
	for i, p := range f.published {
		if p != rows[i] {
			t.Fatalf("corrected[%d]=%+v, want %+v", i, p, rows[i])
		}
	}
	if !publishedThrough(f, "PerformancePublishedOrphanCorrection") {
		t.Fatalf("trace %v: every publish must use the orphan correction port", f.calls)
	}
}

// TestOrphanCorrectionDrainsAcrossPagesAndCanRerun verifies pagination and that
// each invocation processes the full current candidate set.
func TestOrphanCorrectionDrainsAcrossPagesAndCanRerun(t *testing.T) {
	var rows []store.Performance
	for i := 0; i < reemitBatchSize+2; i++ {
		rows = append(rows, enabledSeatedRow())
	}
	f := &reemitFake{t: t, rows: rows}
	n, err := runReemitOrphanPrevention(context.Background(), io.Discard, f, f)
	if err != nil || n != len(rows) {
		t.Fatalf("corrected=%d err=%v, want the full candidate set %d", n, err, len(rows))
	}
	if listCalls(f) < 2 {
		t.Fatalf("expected keyset pagination across pages, got trace %v", f.calls)
	}
	f2 := &reemitFake{t: t, rows: rows}
	again, err := runReemitOrphanPrevention(context.Background(), io.Discard, f2, f2)
	if err != nil || again != len(rows) {
		t.Fatalf("rerun corrected=%d err=%v, want the same set re-emitted", again, err)
	}
}

// TestOrphanCorrectionPublishFailureAborts: the run must never report a repair it
// cannot prove. An operator reads that count and stops worrying.
func TestOrphanCorrectionPublishFailureAborts(t *testing.T) {
	f := &reemitFake{t: t, rows: []store.Performance{enabledSeatedRow()},
		onPublish: func(store.Performance) error { return errors.New("broker down") }}
	if _, err := runReemitOrphanPrevention(context.Background(), io.Discard, f, f); err == nil {
		t.Fatal("a failed publish must surface as an error")
	}
}

// TKT-617: the orphan correction runner, against the same contract.
func TestReemitOrphanPreventionRunner(t *testing.T) { testReemitRunner(t, orphanCommand) }
