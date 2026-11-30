package main

import (
	"context"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/google/uuid"

	"ticketing/services/catalog/internal/store"
)

func TestCommandRegistryInvokesEveryCatalogCallback(t *testing.T) {
	var invoked string
	var capturedArgs []string
	withoutArgs := func(name string) func() error {
		return func() error { invoked = name; return nil }
	}
	withArgs := func(name string) func([]string) error {
		return func(args []string) error {
			invoked = name
			capturedArgs = append([]string(nil), args...)
			return nil
		}
	}
	callbacks := commandCallbacks{
		migrate: withoutArgs("migrate"), healthcheck: func() int { invoked = "healthcheck"; return 7 },
		reemitPolicies: withArgs("reemit-policies"), reemitOrphanPrevention: withArgs("reemit-orphan-prevention"),
		reemitBestAvailableOrdering: withArgs("reemit-best-available-ordering"),
		provisionStaff:              withArgs("provision-staff"), validateRules: withArgs("validate-rules"),
	}
	registry := commandRegistry(callbacks)
	names := []string{
		"migrate", "healthcheck", "reemit-policies", "reemit-orphan-prevention", "reemit-best-available-ordering",
		"provision-staff", "validate-rules",
	}
	withArgsCommands := map[string]bool{
		"reemit-policies": true, "reemit-orphan-prevention": true, "reemit-best-available-ordering": true,
		"provision-staff": true, "validate-rules": true,
	}
	if len(registry) != len(names) {
		t.Fatalf("registry has %d commands, test names %d", len(registry), len(names))
	}
	for _, name := range names {
		t.Run(name, func(t *testing.T) {
			invoked = ""
			capturedArgs = nil
			var args []string
			if withArgsCommands[name] {
				args = []string{name, "tail-arg-1", "tail-arg-2"}
			} else {
				args = []string{name}
			}
			got := execute(args, callbacks, func() error {
				t.Fatal("server ran after a command was selected")
				return nil
			})
			wantExit := 0
			if name == "healthcheck" {
				wantExit = 7
			}
			if got.Name != name || got.Err != nil || got.ExitCode != wantExit {
				t.Fatalf("dispatch result = %+v, want %s with exit %d", got, name, wantExit)
			}
			if invoked != name {
				t.Fatalf("invoked %q, want %q", invoked, name)
			}
			if withArgsCommands[name] {
				if len(capturedArgs) != 2 || capturedArgs[0] != "tail-arg-1" || capturedArgs[1] != "tail-arg-2" {
					t.Fatalf("captured args = %v, want [tail-arg-1 tail-arg-2]", capturedArgs)
				}
			}
		})
	}
}

func TestReemitPoliciesRejectsArguments(t *testing.T) {
	if err := reemitPolicies([]string{"--all"}); err == nil {
		t.Fatal("unexpected arguments must be a usage error, not silently ignored")
	}
}

func perfRow(mode string) store.Performance {
	pubAt := time.Date(2026, 9, 1, 20, 0, 0, 0, time.UTC)
	return store.Performance{
		ID: uuid.New(), EventID: uuid.New(), OrganizerID: uuid.New(),
		Kind: store.KindPerformance, Capacity: 250, PublishedAt: &pubAt,
		ReEntry: store.ReEntryPolicy{Mode: mode},
	}
}

// publishedThrough reports whether every publish in the trace used method.
func publishedThrough(f *reemitFake, method string) bool {
	for _, c := range f.calls {
		if c.row != uuid.Nil && c.method != method {
			return false
		}
	}
	return true
}

// listCalls counts the list calls in the trace.
func listCalls(f *reemitFake) int {
	n := 0
	for _, c := range f.calls {
		if c.row == uuid.Nil {
			n++
		}
	}
	return n
}

// TestReemitPublishesEachListedSlot: every published ungrouped slot the list
// returns is re-emitted exactly once, through the backfill publish port.
func TestReemitPublishesEachListedSlot(t *testing.T) {
	rows := []store.Performance{perfRow("multi"), perfRow("count_limited"), perfRow("single")}
	f := &reemitFake{t: t, rows: rows}
	n, err := runReemitPolicies(context.Background(), io.Discard, f, f)
	if err != nil {
		t.Fatal(err)
	}
	if n != len(rows) || len(f.published) != len(rows) {
		t.Fatalf("reemitted=%d backfilled=%d, want %d", n, len(f.published), len(rows))
	}
	for i, p := range f.published {
		if p != rows[i] {
			t.Fatalf("backfilled[%d]=%+v, want %+v", i, p, rows[i])
		}
	}
	if !publishedThrough(f, "PerformancePublishedBackfill") {
		t.Fatalf("trace %v: every publish must use the backfill port", f.calls)
	}
}

// TestReemitDrainsAcrossPagesAndReruns: a backlog larger than one page fully
// drains via the id keyset, and a re-run publishes the same set again (source is
// stateless; downstream consumed_events dedup makes the second run a no-op).
func TestReemitDrainsAcrossPagesAndReruns(t *testing.T) {
	var rows []store.Performance
	for i := 0; i < reemitBatchSize+3; i++ {
		rows = append(rows, perfRow("multi"))
	}
	f := &reemitFake{t: t, rows: rows}
	n, err := runReemitPolicies(context.Background(), io.Discard, f, f)
	if err != nil || n != len(rows) {
		t.Fatalf("reemitted=%d err=%v, want the full backlog %d", n, err, len(rows))
	}
	if listCalls(f) < 2 {
		t.Fatalf("expected multiple pages, got trace %v", f.calls)
	}
	f2 := &reemitFake{t: t, rows: rows}
	again, err := runReemitPolicies(context.Background(), io.Discard, f2, f2)
	if err != nil || again != len(rows) {
		t.Fatalf("rerun reemitted=%d err=%v, want the same backlog re-emitted (downstream dedups)", again, err)
	}
}

// TestReemitPublishFailureAborts: a publish error surfaces and halts the run;
// the backfill must never claim a success it cannot prove.
func TestReemitPublishFailureAborts(t *testing.T) {
	f := &reemitFake{t: t, rows: []store.Performance{perfRow("multi")},
		onPublish: func(store.Performance) error { return errors.New("broker down") }}
	if _, err := runReemitPolicies(context.Background(), io.Discard, f, f); err == nil {
		t.Fatal("a failed publish must surface as an error")
	}
}

// TKT-617: the policy runner's list query, publisher, cursor, stop, count,
// output, error wrapping and cancellation, through the runner the CLI calls.
func TestReemitPoliciesRunner(t *testing.T) { testReemitRunner(t, policiesCommand) }
