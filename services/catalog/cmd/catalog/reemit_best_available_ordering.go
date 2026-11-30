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

func reemitBestAvailableOrdering(args []string) error {
	if len(args) != 0 {
		return fmt.Errorf("usage: %s reemit-best-available-ordering (no arguments)", serviceName)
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

	_, err = runReemitBestAvailableOrdering(ctx, os.Stdout, store.NewPostgres(db), pub)
	return err
}

// runReemitBestAvailableOrdering is the injectable core of
// reemit-best-available-ordering; the outer command owns environment, Postgres,
// NATS and signal wiring. It writes the count line to w before it returns, on
// success and on failure.
func runReemitBestAvailableOrdering(ctx context.Context, w io.Writer, st performanceCandidateStore, pub performancePublisher) (int, error) {
	corrected, err := publishPerformancePages(ctx, st.ListBestAvailableOrderingCandidates,
		pub.PerformancePublishedBestAvailableOrderingCorrection, "list best-available ordering candidates", "correct")
	_, _ = fmt.Fprintf(w, "%s reemit-best-available-ordering: corrected=%d\n", serviceName, corrected)
	return corrected, err
}
