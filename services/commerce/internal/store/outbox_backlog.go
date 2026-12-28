package store

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/google/uuid"
)

// OutboxBacklog is the owed events that the broker does not have yet (ADR-016, amendment of 2026-12-28).
type OutboxBacklog struct {
	// Owed events are still retried. DeadLettered events are not: a person must act.
	Owed, DeadLettered int64
	// OldestAgeSeconds is the age of the oldest event of both groups, from the completion that owes it.
	OldestAgeSeconds int64
}

// ReadOutboxBacklog reads all three values in one statement, so they describe the same moment.
func ReadOutboxBacklog(ctx context.Context, db OutboxDB) (OutboxBacklog, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT count(*) FILTER (WHERE dead_lettered_at IS NULL),
		       count(*) FILTER (WHERE dead_lettered_at IS NOT NULL),
		       COALESCE(floor(extract(epoch FROM now()-min(created_at))),0)::bigint
		FROM completion_outbox WHERE published_at IS NULL`)
	if err != nil {
		return OutboxBacklog{}, fmt.Errorf("read outbox backlog: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var b OutboxBacklog
	for rows.Next() {
		if err := rows.Scan(&b.Owed, &b.DeadLettered, &b.OldestAgeSeconds); err != nil {
			return OutboxBacklog{}, err
		}
	}
	return b, rows.Err()
}

// RequeuedEvent is a dead-lettered event that is back in the queue.
type RequeuedEvent struct {
	EventID, OrderID uuid.UUID
	Subject          string
	// LastError is the cause of the quarantine. The row keeps it until the event is published.
	LastError sql.NullString
}

// RequeueDeadLettered returns every dead-lettered event to the queue, due now, with a new attempt count. The
// envelope does not change. A second publication is safe: Access removes duplicates by event id.
func RequeueDeadLettered(ctx context.Context, db OutboxDB) ([]RequeuedEvent, error) {
	rows, err := db.QueryContext(ctx, `
		UPDATE completion_outbox SET dead_lettered_at=NULL,attempts=0,next_attempt_at=now(),lease_until=NULL,claim_id=NULL
		WHERE published_at IS NULL AND dead_lettered_at IS NOT NULL
		RETURNING event_id,order_id,subject,last_error`)
	if err != nil {
		return nil, fmt.Errorf("requeue dead-lettered events: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []RequeuedEvent
	for rows.Next() {
		var e RequeuedEvent
		if err := rows.Scan(&e.EventID, &e.OrderID, &e.Subject, &e.LastError); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}
