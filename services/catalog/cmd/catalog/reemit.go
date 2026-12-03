package main

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/nats-io/nats.go"

	"ticketing/services/catalog/internal/events"
	"ticketing/services/catalog/internal/store"
)

const reemitBatchSize = 100

// reemitPolicies is the operator subcommand (TKT-96). It is a one-shot,
// idempotent re-emission run out-of-band (ADR-022) — never wired into the server
// startup path and, unlike migrate, carrying no 30s deadline: it is data repair,
// not schema, and may traverse the whole published set. Safe to re-run.
func reemitPolicies(args []string) error {
	if len(args) != 0 {
		return fmt.Errorf("usage: %s reemit-policies (no arguments)", serviceName)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	db, err := sql.Open("pgx", os.Getenv("DATABASE_URL"))
	if err != nil {
		return fmt.Errorf("open db: %w", err)
	}
	defer func() { _ = db.Close() }()

	nc, err := nats.Connect(os.Getenv("NATS_URL"))
	if err != nil {
		return fmt.Errorf("nats connect: %w", err)
	}
	defer nc.Close()
	pub, err := events.NewJetStream(nc)
	if err != nil {
		return fmt.Errorf("jetstream: %w", err)
	}

	_, err = runReemitPolicies(ctx, os.Stdout, store.NewPostgres(db), pub)
	return err
}

// runReemitPolicies is the injectable core of reemit-policies (TKT-96); the outer
// command owns environment, Postgres, NATS and signal wiring. It re-emits the
// publication of every already-published ungrouped slot under a DISTINCT
// deterministic id (events.PerformancePublishedBackfill), so access re-projects
// the current re_entry policy for slots published before the field existed.
//
// It drains the published ungrouped slots oldest-id first and re-emits each. Any
// publish failure aborts: the run must never claim success it cannot prove.
// Idempotency is downstream, not here — a re-run publishes the same deterministic
// ids, which access's consumed_events and JetStream's dedup window absorb as
// no-ops (COS-2). It is safe to re-run after a crash.
//
// It writes the count line to w before it returns, on success and on failure.
func runReemitPolicies(ctx context.Context, w io.Writer, st performanceCandidateStore, pub performancePublisher) (int, error) {
	reemitted, err := publishPerformancePages(ctx, st.ListPublishedUngroupedPerformances,
		pub.PerformancePublishedBackfill, "list published performances", "re-emit")
	_, _ = fmt.Fprintf(w, "%s reemit-policies: reemitted=%d\n", serviceName, reemitted)
	return reemitted, err
}
