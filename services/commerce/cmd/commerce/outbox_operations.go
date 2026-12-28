package main

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"os"

	store "ticketing/services/commerce/internal/store"
)

// requeueDeadLetteredEvents returns every dead-lettered completion or exchange event to the queue (ADR-016,
// amendment of 2026-12-28). The running service then publishes the original bytes.
//
// Usage: commerce requeue-dead-lettered-events
//
// It needs no reason and no order id: a requeue decides nothing about an order, and a second publication
// issues no second ticket. The exit code is zero when there is nothing to requeue.
func requeueDeadLetteredEvents() error {
	dsn, err := requiredDatabaseURL()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), operatorDBTimeout)
	defer cancel()
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		return fmt.Errorf("open db: %w", err)
	}
	defer func() { _ = db.Close() }()
	events, err := store.RequeueDeadLettered(ctx, db)
	if err != nil {
		return err
	}
	printRequeued(os.Stdout, os.Stderr, events)
	return nil
}

func printRequeued(out, info io.Writer, events []store.RequeuedEvent) {
	if len(events) == 0 {
		_, _ = fmt.Fprintln(out, "no dead-lettered events")
		return
	}
	for _, e := range events {
		_, _ = fmt.Fprintf(out, "event=%s order=%s subject=%s last_error=%s\n", e.EventID, e.OrderID, e.Subject, nullableField(e.LastError))
	}
	_, _ = fmt.Fprintf(info, "\n%d event(s) are in the queue again. The running service publishes them. An event that the broker "+
		"rejects again returns to the dead letters: correct the cause in last_error first. See docs/runbooks/order-recovery.md.\n", len(events))
}
