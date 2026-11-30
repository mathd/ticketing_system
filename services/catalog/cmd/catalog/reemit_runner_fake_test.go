package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"testing"

	"github.com/google/uuid"

	"ticketing/services/catalog/internal/store"
)

// portCall is one call a re-emission runner made on its ports.
type portCall struct {
	method string
	after  string // "nil" or the cursor id; list calls only
	limit  int    // list calls only
	row    uuid.UUID
}

func (c portCall) String() string {
	if c.row != uuid.Nil {
		return fmt.Sprintf("%s(%s)", c.method, c.row)
	}
	return fmt.Sprintf("%s(after=%s, limit=%d)", c.method, c.after, c.limit)
}

func listCall(method string, after *uuid.UUID) portCall {
	a := "nil"
	if after != nil {
		a = after.String()
	}
	return portCall{method: method, after: a, limit: reemitBatchSize}
}

func publishCall(method string, row store.Performance) portCall {
	return portCall{method: method, row: row.ID}
}

// fakePage is one scripted list result.
type fakePage struct {
	rows []store.Performance
	err  error
}

// reemitFake implements both runner ports with distinguishable methods. It
// records the method name, cursor, limit and row of every call, so a runner
// that uses another command's list or publish method fails on its trace.
//
// It serves either a keyset over rows (rows != nil) or the scripted pages in
// call order. A list call after the last scripted page fails the test at
// once, so a bad cursor or a missing stop cannot hang it.
//
// Like the real JetStream publisher, publish returns ctx.Err() when the
// context is done: nats.go refuses to send on a done context.
type reemitFake struct {
	t         *testing.T
	rows      []store.Performance
	pages     []fakePage
	onPublish func(store.Performance) error
	calls     []portCall
	published []store.Performance
}

func (f *reemitFake) list(method string, after *uuid.UUID, limit int) ([]store.Performance, error) {
	f.calls = append(f.calls, portCall{method: method, after: listCall(method, after).after, limit: limit})
	if len(f.calls) > 10*reemitBatchSize {
		f.t.Fatalf("runaway runner: %d calls", len(f.calls))
	}
	if f.rows != nil {
		start := 0
		if after != nil {
			for i, r := range f.rows {
				if r.ID == *after {
					start = i + 1
				}
			}
		}
		return f.rows[start:min(start+limit, len(f.rows))], nil
	}
	if len(f.pages) == 0 {
		f.t.Fatalf("unexpected list call %s after the scripted pages; trace %v", f.calls[len(f.calls)-1], f.calls)
	}
	p := f.pages[0]
	f.pages = f.pages[1:]
	return p.rows, p.err
}

func (f *reemitFake) publish(ctx context.Context, method string, perf store.Performance) error {
	f.calls = append(f.calls, publishCall(method, perf))
	if err := ctx.Err(); err != nil {
		return err
	}
	if f.onPublish != nil {
		if err := f.onPublish(perf); err != nil {
			return err
		}
	}
	f.published = append(f.published, perf)
	return nil
}

func (f *reemitFake) ListPublishedUngroupedPerformances(_ context.Context, after *uuid.UUID, limit int) ([]store.Performance, error) {
	return f.list("ListPublishedUngroupedPerformances", after, limit)
}

func (f *reemitFake) ListOrphanPreventionCandidates(_ context.Context, after *uuid.UUID, limit int) ([]store.Performance, error) {
	return f.list("ListOrphanPreventionCandidates", after, limit)
}

func (f *reemitFake) ListBestAvailableOrderingCandidates(_ context.Context, after *uuid.UUID, limit int) ([]store.Performance, error) {
	return f.list("ListBestAvailableOrderingCandidates", after, limit)
}

func (f *reemitFake) PerformancePublishedBackfill(ctx context.Context, p store.Performance) error {
	return f.publish(ctx, "PerformancePublishedBackfill", p)
}

func (f *reemitFake) PerformancePublishedOrphanCorrection(ctx context.Context, p store.Performance) error {
	return f.publish(ctx, "PerformancePublishedOrphanCorrection", p)
}

func (f *reemitFake) PerformancePublishedBestAvailableOrderingCorrection(ctx context.Context, p store.Performance) error {
	return f.publish(ctx, "PerformancePublishedBestAvailableOrderingCorrection", p)
}

// reemitCommand is what one re-emission command must do, written from the
// TKT-617 plan's command table rather than read from the code.
type reemitCommand struct {
	name          string
	run           func(context.Context, io.Writer, performanceCandidateStore, performancePublisher) (int, error)
	entry         func([]string) error
	listMethod    string
	publishMethod string
	listPrefix    string // before ": %w"
	publishVerb   string // before " <id>: %w"
	countKey      string
}

var (
	policiesCommand = reemitCommand{
		name: "reemit-policies", run: runReemitPolicies, entry: reemitPolicies,
		listMethod: "ListPublishedUngroupedPerformances", publishMethod: "PerformancePublishedBackfill",
		listPrefix: "list published performances", publishVerb: "re-emit", countKey: "reemitted",
	}
	orphanCommand = reemitCommand{
		name: "reemit-orphan-prevention", run: runReemitOrphanPrevention, entry: reemitOrphanPrevention,
		listMethod: "ListOrphanPreventionCandidates", publishMethod: "PerformancePublishedOrphanCorrection",
		listPrefix: "list orphan prevention candidates", publishVerb: "correct", countKey: "corrected",
	}
	orderingCommand = reemitCommand{
		name: "reemit-best-available-ordering", run: runReemitBestAvailableOrdering, entry: reemitBestAvailableOrdering,
		listMethod: "ListBestAvailableOrderingCandidates", publishMethod: "PerformancePublishedBestAvailableOrderingCorrection",
		listPrefix: "list best-available ordering candidates", publishVerb: "correct", countKey: "corrected",
	}
)

func (c reemitCommand) countLine(n int) string {
	return fmt.Sprintf("catalog %s: %s=%d\n", c.name, c.countKey, n)
}

func perfRows(n int) []store.Performance {
	rows := make([]store.Performance, n)
	for i := range rows {
		rows[i] = perfRow("single")
	}
	return rows
}

// runScripted runs the command's runner once and checks the parts every case
// shares: the exact call trace, the returned count, and exactly one count line
// written to the runner's writer before it returned.
func runScripted(t *testing.T, ctx context.Context, c reemitCommand, f *reemitFake,
	wantTrace []portCall, wantCount int) error {
	t.Helper()
	var out bytes.Buffer
	n, err := c.run(ctx, &out, f, f)
	if n != wantCount {
		t.Errorf("count = %d, want %d", n, wantCount)
	}
	if got, want := out.String(), c.countLine(wantCount); got != want {
		t.Errorf("output = %q, want exactly one count line %q", got, want)
	}
	if fmt.Sprint(f.calls) != fmt.Sprint(wantTrace) {
		t.Errorf("trace:\n got  %v\n want %v", f.calls, wantTrace)
	}
	return err
}

// testReemitRunner is the TKT-617 command contract, run against one command's
// runner: the runner the CLI entry point calls.
func testReemitRunner(t *testing.T, c reemitCommand) {
	l := func(after *uuid.UUID) portCall { return listCall(c.listMethod, after) }
	p := func(row store.Performance) portCall { return publishCall(c.publishMethod, row) }
	id := func(row store.Performance) *uuid.UUID { v := row.ID; return &v }

	t.Run("two pages, the first short, then an empty page", func(t *testing.T) {
		rows := perfRows(5)
		f := &reemitFake{t: t, pages: []fakePage{{rows: rows[:2]}, {rows: rows[2:]}, {}}}
		err := runScripted(t, context.Background(), c, f, []portCall{
			l(nil), p(rows[0]), p(rows[1]),
			l(id(rows[1])), p(rows[2]), p(rows[3]), p(rows[4]),
			l(id(rows[4])),
		}, 5)
		if err != nil {
			t.Fatalf("err = %v, want nil", err)
		}
		if fmt.Sprint(f.published) != fmt.Sprint(rows) {
			t.Errorf("published %v, want every row once, in order", f.published)
		}
	})

	t.Run("a list failure after a successful page", func(t *testing.T) {
		rows := perfRows(3)
		cause := errors.New("database gone")
		// The failing list also returns a row: the runner must publish none of it.
		f := &reemitFake{t: t, pages: []fakePage{{rows: rows[:2]}, {rows: rows[2:], err: cause}}}
		err := runScripted(t, context.Background(), c, f, []portCall{
			l(nil), p(rows[0]), p(rows[1]), l(id(rows[1])),
		}, 2)
		if !errors.Is(err, cause) || err.Error() != c.listPrefix+": database gone" {
			t.Fatalf("err = %v, want %q wrapping the cause", err, c.listPrefix+": database gone")
		}
	})

	t.Run("a publish failure partway through a later page, then a fresh run", func(t *testing.T) {
		rows := perfRows(5)
		cause := errors.New("broker down")
		f := &reemitFake{t: t, pages: []fakePage{{rows: rows[:2]}, {rows: rows[2:]}},
			onPublish: func(perf store.Performance) error {
				if perf.ID == rows[3].ID {
					return cause
				}
				return nil
			}}
		err := runScripted(t, context.Background(), c, f, []portCall{
			l(nil), p(rows[0]), p(rows[1]), l(id(rows[1])), p(rows[2]), p(rows[3]),
		}, 3)
		want := fmt.Sprintf("%s %s: broker down", c.publishVerb, rows[3].ID)
		if !errors.Is(err, cause) || err.Error() != want {
			t.Fatalf("err = %v, want %q wrapping the cause", err, want)
		}

		// A fresh run starts at nil and resubmits the same rows through the same
		// publisher: retries are the operator's, and no cursor survives a run.
		again := &reemitFake{t: t, pages: []fakePage{{rows: rows[:2]}, {rows: rows[2:]}, {}}}
		if err := runScripted(t, context.Background(), c, again, []portCall{
			l(nil), p(rows[0]), p(rows[1]),
			l(id(rows[1])), p(rows[2]), p(rows[3]), p(rows[4]),
			l(id(rows[4])),
		}, 5); err != nil {
			t.Fatalf("fresh run err = %v", err)
		}
	})

	t.Run("cancellation before the first list", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		f := &reemitFake{t: t}
		err := runScripted(t, ctx, c, f, nil, 0)
		if !errors.Is(err, context.Canceled) || err.Error() != context.Canceled.Error() {
			t.Fatalf("err = %v, want context.Canceled unwrapped at the page boundary", err)
		}
	})

	t.Run("cancellation after a complete page", func(t *testing.T) {
		rows := perfRows(2)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		// The signal arrives after the last row of the page is published. No
		// second page is scripted: a list call after the cancellation fails.
		f := &reemitFake{t: t, pages: []fakePage{{rows: rows}},
			onPublish: func(perf store.Performance) error {
				if perf.ID == rows[1].ID {
					cancel()
				}
				return nil
			}}
		err := runScripted(t, ctx, c, f, []portCall{l(nil), p(rows[0]), p(rows[1])}, 2)
		if !errors.Is(err, context.Canceled) || err.Error() != context.Canceled.Error() {
			t.Fatalf("err = %v, want context.Canceled unwrapped at the page boundary", err)
		}
	})

	// Plan-review A1 and A9: mid-page cancellation stops at the next row
	// because the publisher refuses a done context. The runner reports that
	// row with the command's publish verb; it adds no "catalog <cmd>: "
	// prefix, which main.go adds when it prints the error.
	t.Run("cancellation in the middle of a page", func(t *testing.T) {
		rows := perfRows(3)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		f := &reemitFake{t: t, pages: []fakePage{{rows: rows}},
			onPublish: func(perf store.Performance) error {
				if perf.ID == rows[0].ID {
					cancel()
				}
				return nil
			}}
		err := runScripted(t, ctx, c, f, []portCall{l(nil), p(rows[0]), p(rows[1])}, 1)
		wantPrefix := fmt.Sprintf("%s %s: ", c.publishVerb, rows[1].ID)
		if !errors.Is(err, context.Canceled) || err.Error() != wantPrefix+context.Canceled.Error() {
			t.Fatalf("err = %v, want %q wrapping context.Canceled", err, wantPrefix+context.Canceled.Error())
		}
	})

	t.Run("the entry point refuses arguments with the exact usage", func(t *testing.T) {
		err := c.entry([]string{"--all"})
		if want := "usage: catalog " + c.name + " (no arguments)"; err == nil || err.Error() != want {
			t.Fatalf("err = %v, want %q", err, want)
		}
	})
}
