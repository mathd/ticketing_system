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

// reemitOrphanPrevention is the operator subcommand (TKT-183). One-shot, idempotent,
// out-of-band (ADR-022) — never wired into server startup, and carrying no deadline: it
// is data repair, not schema.
//
// Run it only after TKT-181's inventory and TKT-182's rule are deployed, and re-run it
// once every schema-4-producing catalog replica has drained. The second run is the
// stopping condition, not a correctness precondition — see docs/development.md.
func reemitOrphanPrevention(args []string) error {
	if len(args) != 0 {
		return fmt.Errorf("usage: %s reemit-orphan-prevention (no arguments)", serviceName)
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

	_, err = runReemitOrphanPrevention(ctx, os.Stdout, store.NewPostgres(db), pub)
	return err
}

// runReemitOrphanPrevention is the injectable core of reemit-orphan-prevention
// (TKT-183); the outer command owns environment, Postgres, NATS and signal wiring.
// Same shape as runReemitPolicies (TKT-96) on purpose — a second wave should not
// invent a second pattern.
//
// It re-emits every published slot bound to a rule-enabled seat-map version under the
// correction identity. TKT-179 shipped the setting before TKT-183 shipped the transport,
// so such slots exist: catalog emitted them at schema 4, set event_emitted_at, and will
// never emit them again — re-POSTing publish is idempotent. Inventory has an ordinary
// seated pool with no flag and no adjacency, and nothing else repairs it.
//
// Any publish failure aborts: the run must never claim a repair it cannot prove. It is
// safe to re-run — and re-running is the point, not merely a tolerance. Every run
// reconciles the full current candidate set, so a slot published at schema 4 by an
// undrained old catalog replica is corrected by the next run (ADR-041's rolling-
// deployment race). Repeats converge rather than multiply because the identity is
// deterministic per publication.
//
// It writes the count line to w before it returns, on success and on failure.
func runReemitOrphanPrevention(ctx context.Context, w io.Writer, st performanceCandidateStore, pub performancePublisher) (int, error) {
	corrected, err := publishPerformancePages(ctx, st.ListOrphanPreventionCandidates,
		pub.PerformancePublishedOrphanCorrection, "list orphan prevention candidates", "correct")
	_, _ = fmt.Fprintf(w, "%s reemit-orphan-prevention: corrected=%d\n", serviceName, corrected)
	return corrected, err
}
