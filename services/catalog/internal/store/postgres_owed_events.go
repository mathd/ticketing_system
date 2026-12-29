package store

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
)

// OwedEvents says which domain events of a performance the stream does not have yet.
type OwedEvents struct {
	Publication, Closure, Archive bool
}

// OwedPerformance is a performance with the events that it owes.
type OwedPerformance struct {
	Performance Performance
	Owed        OwedEvents
}

// closureOwedScanner reads one more column after the performanceColumns that scanPerformance reads.
type closureOwedScanner struct {
	rowScanner
	owed *bool
}

func (s closureOwedScanner) Scan(dest ...any) error {
	return s.rowScanner.Scan(append(dest, s.owed)...)
}

// ListOwedPerformances returns the performances that owe an event since before the grace period, in id order after
// `after`. It covers every organizer: the relay is not a request. A row that is listed for one old event also reports a
// newer one, so the caller can keep their order.
//
// There is no index for it. Almost no row owes an event, so an index would be small, but the table has one row per
// performance and a pass reads it four times a minute.
func (p *Postgres) ListOwedPerformances(ctx context.Context, grace time.Duration, after uuid.UUID, limit int) ([]OwedPerformance, error) {
	rows, err := p.db.QueryContext(ctx, `SELECT `+performanceColumns+`, p.closure_emitted_version < p.closure_version `+performanceFrom+`
		WHERE p.id > $1 AND p.status <> 'draft' AND (
		      (p.event_emitted_at IS NULL AND p.published_at < now() - $2::interval)
		   OR (p.closure_emitted_version < p.closure_version AND p.closure_changed_at < now() - $2::interval)
		   OR (p.status = 'archived' AND p.archive_emitted_at IS NULL AND p.archived_at < now() - $2::interval))
		ORDER BY p.id LIMIT $3`, after, grace.String(), limit)
	if err != nil {
		return nil, fmt.Errorf("list owed performance events: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []OwedPerformance
	for rows.Next() {
		var closureOwed bool
		perf, published, archived, err := scanPerformance(closureOwedScanner{rows, &closureOwed})
		if err != nil {
			return nil, fmt.Errorf("scan owed performance: %w", err)
		}
		out = append(out, OwedPerformance{Performance: perf, Owed: OwedEvents{
			Publication: published == nil, Closure: closureOwed, Archive: perf.Status == "archived" && archived == nil}})
	}
	return out, rows.Err()
}

// ListOwedSeatMaps is ListOwedPerformances for the publication event of a seat-map version.
func (p *Postgres) ListOwedSeatMaps(ctx context.Context, grace time.Duration, after uuid.UUID, limit int) ([]SeatMap, error) {
	rows, err := p.db.QueryContext(ctx, `SELECT `+seatMapEventColumns+` FROM seat_maps
		WHERE id > $1 AND status = 'published' AND event_emitted_at IS NULL AND published_at < now() - $2::interval
		ORDER BY id LIMIT $3`, after, grace.String(), limit)
	if err != nil {
		return nil, fmt.Errorf("list owed seat map events: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []SeatMap
	for rows.Next() {
		m, _, err := scanSeatMapEvent(rows)
		if err != nil {
			return nil, fmt.Errorf("scan owed seat map: %w", err)
		}
		out = append(out, m)
	}
	return out, rows.Err()
}
