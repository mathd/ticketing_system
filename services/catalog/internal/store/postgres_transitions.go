package store

// Grouped publish/archive transitions for series and festivals. Members refuse
// their own publish/archive; the group is the only transition point (ADR-018).

import (
	"context"
	"database/sql"
	"errors"

	"github.com/google/uuid"
)

// memberGroup is what a series and a festival do differently in a transition. The organizer is a PREDICATE of lock, not
// a comparison after it (TKT-251): a group of another organizer is ErrNotFound under the same lock that gates the
// transition, so no answer distinguishes "not yours" from "no such group".
type memberGroup struct {
	lock, members string
	// setStatus stores the group's own status. A series has none (ADR-015 §1).
	setStatus string
	empty     error
}

var (
	seriesGroup = memberGroup{
		lock: `SELECT id FROM series WHERE id=$1 AND organizer_id=$2 FOR UPDATE`,
		members: `SELECT p.id,p.status,p.closure_version,p.closure_emitted_version
			FROM series_performances sp JOIN performances p ON p.id=sp.performance_id
			WHERE sp.series_id=$1 ORDER BY p.id FOR UPDATE OF p`,
		empty: ErrEmptySeries,
	}
	festivalGroup = memberGroup{
		lock: `SELECT id FROM festivals WHERE id=$1 AND organizer_id=$2 FOR UPDATE`,
		members: `SELECT p.id,p.status,p.closure_version,p.closure_emitted_version
			FROM performances p WHERE p.capacity_group_id=$1 ORDER BY p.id FOR UPDATE OF p`,
		setStatus: `UPDATE festivals SET status=$2 WHERE id=$1 AND status<>$2`,
		empty:     ErrEmptyFestival,
	}
)

func (p *Postgres) PublishSeries(ctx context.Context, organizerID, id uuid.UUID) ([]OwedPerformance, error) {
	return p.transitionGroup(ctx, seriesGroup, organizerID, id, "published")
}

func (p *Postgres) ArchiveSeries(ctx context.Context, organizerID, id uuid.UUID) ([]OwedPerformance, error) {
	return p.transitionGroup(ctx, seriesGroup, organizerID, id, "archived")
}

func (p *Postgres) PublishFestival(ctx context.Context, organizerID, id uuid.UUID) ([]OwedPerformance, error) {
	return p.transitionGroup(ctx, festivalGroup, organizerID, id, "published")
}

func (p *Postgres) ArchiveFestival(ctx context.Context, organizerID, id uuid.UUID) ([]OwedPerformance, error) {
	return p.transitionGroup(ctx, festivalGroup, organizerID, id, "archived")
}

type groupMember struct {
	id               uuid.UUID
	status           string
	version, emitted int32
}

// transitionGroup keeps the group status, every member transition and the
// owed-event snapshots in one row-locked decision: all members move, or none.
// Emission happens only after this transaction commits.
func (p *Postgres) transitionGroup(ctx context.Context, group memberGroup, organizerID, id uuid.UUID, target string) ([]OwedPerformance, error) {
	tx, err := p.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	var lockedID uuid.UUID
	if err = tx.QueryRowContext(ctx, group.lock, id, organizerID).Scan(&lockedID); errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	} else if err != nil {
		return nil, err
	}
	members, err := lockMembers(ctx, tx, group, id)
	if err != nil {
		return nil, err
	}
	if len(members) == 0 {
		return nil, group.empty
	}
	for _, m := range members {
		if err = checkMember(ctx, tx, m, target); err != nil {
			return nil, err
		}
	}
	for _, m := range members {
		if target == "published" && m.status == "draft" {
			if _, err = tx.ExecContext(ctx, `UPDATE performances SET status='published',published_at=now() WHERE id=$1`, m.id); err != nil {
				return nil, err
			}
		}
		if target == "archived" && m.status == "published" {
			if _, err = tx.ExecContext(ctx, `UPDATE performances SET status='archived',archived_at=now() WHERE id=$1`, m.id); err != nil {
				return nil, err
			}
		}
	}
	if group.setStatus != "" {
		if _, err = tx.ExecContext(ctx, group.setStatus, id, target); err != nil {
			return nil, err
		}
	}
	out := make([]OwedPerformance, 0, len(members))
	for _, m := range members {
		perf, published, archived, err := p.getPerformanceTx(ctx, tx, m.id)
		if err != nil {
			return nil, err
		}
		out = append(out, OwedPerformance{Performance: perf, Owed: OwedEvents{Publication: published == nil, Archive: target == "archived" && archived == nil}})
	}
	if err = p.commitPublicRead(tx, PublicReadAll); err != nil {
		return nil, err
	}
	return out, nil
}

func lockMembers(ctx context.Context, tx *sql.Tx, group memberGroup, id uuid.UUID) ([]groupMember, error) {
	rows, err := tx.QueryContext(ctx, group.members, id)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var members []groupMember
	for rows.Next() {
		var m groupMember
		if err = rows.Scan(&m.id, &m.status, &m.version, &m.emitted); err != nil {
			return nil, err
		}
		members = append(members, m)
	}
	// Without this check, a connection that died during the read looks like a short group, and the members that
	// arrived would transition and COMMIT (TKT-184).
	return members, rows.Err()
}

// checkMember refuses the whole transition when m cannot take part in it.
func checkMember(ctx context.Context, tx *sql.Tx, m groupMember, target string) error {
	conflict := func(reason string, cause error) error {
		return &GroupTransitionConflict{PerformanceID: m.id, Reason: reason, Cause: cause}
	}
	if target == "archived" {
		if m.status == "draft" {
			return conflict("draft member cannot be archived", ErrIllegalTransition)
		}
		if m.status == "published" && m.emitted < m.version {
			return conflict("member has an owed closure event", ErrClosurePending)
		}
		return nil
	}
	if m.status == "archived" {
		return conflict("archived member cannot be published", ErrIllegalTransition)
	}
	if m.status == "draft" {
		var sellable bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM ticket_types WHERE performance_id=$1)`, m.id).Scan(&sellable); err != nil {
			return err
		}
		if !sellable {
			return conflict("member has no ticket type", ErrNotSellable)
		}
	}
	return nil
}
