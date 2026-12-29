package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
)

// OrderAdmission is the admission summary commerce needs before it accepts an exchange.
type OrderAdmission struct {
	Admitted    bool
	IssuedCount int32
}

// OrderAdmission reads the complete scoped ticket set and its admission state from one
// repeatable-read snapshot. It takes no row locks; SwitchExchange keeps the locked check
// that closes a scan arriving after this read.
func (p *Postgres) OrderAdmission(ctx context.Context, organizerID, orderID uuid.UUID) (OrderAdmission, error) {
	tx, err := p.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return OrderAdmission{}, err
	}
	defer func() { _ = tx.Rollback() }()

	rows, err := tx.QueryContext(ctx, `
		SELECT id FROM tickets WHERE order_id=$1 AND organizer_id=$2 ORDER BY id`, orderID, organizerID)
	if err != nil {
		return OrderAdmission{}, err
	}
	var ids []uuid.UUID
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return OrderAdmission{}, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return OrderAdmission{}, err
	}
	_ = rows.Close()
	result := OrderAdmission{IssuedCount: int32(len(ids))}
	for _, id := range ids {
		admitted, err := ticketAdmittedUnion(ctx, tx, id)
		if err != nil {
			return OrderAdmission{}, err
		}
		if admitted {
			result.Admitted = true
			break
		}
	}
	if err := tx.Commit(); err != nil {
		return OrderAdmission{}, err
	}
	return result, nil
}

// The admission union (ADR-025 §Decision 2).
//
// > authoritative admission history is the union of the lifecycle trace and the quarantine
// > record, and both readers *and admission decisions* must consult the union.
//
// A §D6 degraded admission is recorded ONLY on the quarantine side — appending onto an
// unverified predecessor would poison the chain — so a reader that consults the trace alone
// sees an unadmitted ticket where a person walked through a door.
//
// TWO QUESTIONS LIVE HERE, and conflating them is the mistake this file exists to prevent.
// They are keyed differently and they are not the same rule:
//
//   - **Ticket-level** — "has this ticket been admitted at all?" Keyed by ticket_id, joined
//     with quarantine rows carrying a non-null admitted_at. This is what an admission
//     DECISION asks (the exchange guard, the live scan's duplicate check).
//   - **Occurrence-level** — "is this specific occurrence already recorded?" Keyed by
//     occurrence_id. This is what a REPLAY asks, and its answer is a row, not a verdict:
//     each caller maps it onto its own result type and names the types that it accepts.
//
// TKT-299's defect was entirely in the first; the drift it also fixes was entirely in the
// second. Two callers share the ticket-level predicate below — the exchange guard and
// reconciliation's prior-admission check. `redeemSingle` deliberately does NOT: it asks the
// narrower "has this ticket taken its one §D6 degraded admission?", so it keys on
// `admitted_at` alone. Three questions, one storage shape. What is shared is the STORAGE SHAPE — which tables hold admission evidence, and
// which quarantine rows count as an admission rather than a recording. What is not shared
// is the verdict.
//
// Scope of the guarantee, per ADR-021: this is honest-writer consistency, not
// tamper-evidence. A writer with database access can insert or delete quarantine rows at
// will, and nothing here constrains that.

// admittingEventTypes are the trail vocabularies that mean a person went through a door.
//
// `redeemed` is the single-entry vocabulary and `entry` the pass one (ADR-005); both count.
// Two types deliberately do NOT:
//
//   - `exit` is the other half of the pass stream, and leaving is not entering.
//   - `duplicate_admit` marks an occurrence the record treats as a CONFLICT rather than as
//     this ticket's admission — reconciliation appends it for an offline occurrence that
//     arrived after the ticket was already admitted, and a live denial appends nothing at
//     all. Counting it would refuse an exchange to someone whose second scan was correctly
//     turned away, punishing them for our own denial.
//
// That second exclusion is narrower than it looks, and the narrowness is the point.
// `admissionFacts` (scan.go) deliberately DOES consume a `duplicate_admit` as a physical
// entry when deriving pass allowance, because the person did walk in. Two different
// questions: *was a decision already made about this ticket?* is not *how many entries has
// this pass used?* This predicate answers only the first.
var admittingEventTypes = []string{"redeemed", "entry"}

// ticketAdmittedUnion answers the ticket-level question over the whole union: has this
// ticket been used to go through a door, by any route the system records?
//
// This is the single definition every ADMISSION DECISION consults. Deleting either arm
// below is a live defect, and both arms are pinned by tests that fail without them.
// The quarantine arm keys on WHAT WAS RECORDED, not on who decided it. Both kinds of
// quarantine row are evidence that a person went through a door:
//
//   - `admitted_at` SET — Access itself let them through, under §D6, on a chain that did
//     not verify. `event_type` may be absent on these rows; the admission is the fact.
//   - `admitted_at` NULL with an admitting `event_type` — an OFFLINE gate let them
//     through and Access learned of it later, while the chain happened to be broken.
//     ADR-025 §D2: "reconciliation of admissions that already physically happened is
//     recording, not deciding" — the person is already inside either way.
//
// An earlier version of this predicate keyed on `admitted_at IS NOT NULL`, reading the
// second kind as "nothing was admitted". That is the same defect this file exists to fix,
// one step further out: the exchange guard was still blind, just to offline admissions
// instead of degraded ones. Confirmed by running it — a ticket someone entered on at an
// offline gate was exchanged into a fresh unredeemed replacement (TKT-299 ai-review).
//
// A quarantined `exit` is still excluded, by the same `admittingEventTypes` filter the
// trail arm uses: leaving is not entering.
func ticketAdmittedUnion(ctx context.Context, tx *sql.Tx, ticketID uuid.UUID) (bool, error) {
	var admitted bool
	err := tx.QueryRowContext(ctx, `
		SELECT EXISTS(
			SELECT 1 FROM lifecycle_events
			WHERE ticket_id=$1 AND event_type = ANY($2)
			UNION ALL
			SELECT 1 FROM lifecycle_integrity_quarantine
			WHERE ticket_id=$1 AND (admitted_at IS NOT NULL OR event_type = ANY($2))
		)`, ticketID, admittingEventTypes).Scan(&admitted)
	return admitted, err
}

// Which recorded event types answer an entry-direction retry. An exit retry accepts only an exit.
//
// The two lists differ because the two questions differ. A replay of a single-entry scan is handed
// back as the GATE'S DECISION. A `duplicate_admit` was a refused entry there, so replaying it as
// accepted opened the gate (TKT-299 ai-review, second pass). The pass path and reconciliation ask
// whether the physical occurrence is RECORDED, and a `duplicate_admit` is: it consumed allowance.
// `redeemed` is in both, for a ticket that was admitted before its pass policy existed.
var (
	decidedEntryTypes  = []string{string(AdmissionEntry), "redeemed"}
	recordedEntryTypes = []string{string(AdmissionEntry), "redeemed", string(AdmissionDuplicateAdmit)}
)

// recordedOccurrence is one occurrence that the union already holds.
type recordedOccurrence struct {
	At time.Time
	// Degraded marks a live §D6 admission: someone was let through on a chain that did not verify.
	Degraded bool
}

// liveResult replays the original answer of a live scan.
func (r recordedOccurrence) liveResult() RedeemResult {
	decision := DecisionAccepted
	if r.Degraded {
		decision = DecisionAdmittedDegraded
	}
	return RedeemResult{Accepted: true, Decision: decision, OccurredAt: r.At, Replayed: true}
}

// findOccurrence looks one occurrence id up in the whole admission record: the trail first, then
// the quarantine side (ADR-025 §D2). It gives nil when the id is new. It is identity equality and
// never a decision from the trace, so it is safe on the degraded path too.
//
// An id that another ticket holds is ErrOccurrenceCollision, never a replay. So is one that is
// recorded in another direction: without that, an entry with the id of an exit opened the gate
// (TKT-299 ai-review). So is one that the device refused.
//
// The two kinds of quarantine row differ. With admitted_at SET it is a live degraded admission,
// which has no direction, and its retry replays whatever the chain state is now (§D3). With
// admitted_at NULL it is reconciliation RECORDING something that happened offline. Nothing was
// decided, so its retry is bound to the stored type and is not labelled degraded.
func findOccurrence(ctx context.Context, tx *sql.Tx, ticketID, occ uuid.UUID, direction AdmissionEventType, entryTypes []string) (*recordedOccurrence, error) {
	collision := fmt.Errorf("occurrence %s: %w", occ, ErrOccurrenceCollision)
	matches := func(stored string) bool {
		if direction == AdmissionExit {
			return stored == string(AdmissionExit)
		}
		return slices.Contains(entryTypes, stored)
	}

	var storedTicket uuid.UUID
	var storedType string
	var storedAt time.Time
	err := tx.QueryRowContext(ctx, `SELECT ticket_id,event_type,occurred_at FROM lifecycle_events WHERE id=$1`, occ).
		Scan(&storedTicket, &storedType, &storedAt)
	if err == nil {
		if storedTicket != ticketID || !matches(storedType) {
			return nil, collision
		}
		return &recordedOccurrence{At: storedAt}, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}

	var quarantinedType sql.NullString
	var admittedAt, occurredAt sql.NullTime
	err = tx.QueryRowContext(ctx, `SELECT ticket_id,event_type,admitted_at,occurred_at FROM lifecycle_integrity_quarantine WHERE occurrence_id=$1`, occ).
		Scan(&storedTicket, &quarantinedType, &admittedAt, &occurredAt)
	if err == nil {
		switch {
		case storedTicket != ticketID:
			return nil, collision
		case admittedAt.Valid:
			return &recordedOccurrence{At: admittedAt.Time, Degraded: true}, nil
		case !matches(quarantinedType.String):
			return nil, collision
		}
		return &recordedOccurrence{At: occurredAt.Time}, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	return nil, refusedOccurrence(ctx, tx, occ)
}

// checkOccurrence refuses an occurrence that a scanner must not send (ADR-025 §D3).
func checkOccurrence(id uuid.UUID, occurredAt time.Time) error {
	if id.Version() != 4 || id.Variant() != uuid.RFC4122 {
		return fmt.Errorf("occurrence id %s is not a UUIDv4 (ADR-025 §D3)", id)
	}
	if occurredAt.IsZero() {
		return errors.New("a gate occurrence carries its claimed admission time")
	}
	return nil
}

// appendOccurrence appends one gate occurrence to the trail under its own id. The ticket lock
// serializes the callers of one ticket, so an id that is taken here landed on another ticket
// at the same time.
func (p *Postgres) appendOccurrence(ctx context.Context, tx *sql.Tx, ticketID uuid.UUID, id TicketIdentity, occ uuid.UUID, eventType string, at time.Time) (time.Time, error) {
	occurredAt, err := p.appendLifecycle(ctx, tx, appendInput{
		TicketID: ticketID, OrderID: id.OrderID, OrganizerID: id.OrganizerID, SlotID: id.SlotID,
		EventID: occ, Type: eventType, OccurredAt: at,
	})
	if errors.Is(err, errEventIDTaken) {
		return time.Time{}, fmt.Errorf("occurrence %s: %w", occ, ErrOccurrenceCollision)
	}
	return occurredAt, err
}

// quarantineRefusal refuses a verified ticket that already took its one degraded admission
// (ADR-021 §D6), and owes the escalation alarm. The caller checked first that this is not the
// retry of that admission. The empty Decision means that the ticket took none.
//
// Live degraded admissions only (admitted_at set): reconciliation-learned records are recordings
// of admissions that already happened elsewhere and never turn a verified scan into a denial.
func (p *Postgres) quarantineRefusal(ctx context.Context, tx *sql.Tx, ticketID, organizerID uuid.UUID) (RedeemResult, error) {
	var reason string
	var code sql.NullString
	var at time.Time
	err := tx.QueryRowContext(ctx, `SELECT reason,reason_code,admitted_at FROM lifecycle_integrity_quarantine WHERE ticket_id=$1 AND admitted_at IS NOT NULL`, ticketID).
		Scan(&reason, &code, &at)
	if errors.Is(err, sql.ErrNoRows) {
		return RedeemResult{}, nil
	}
	if err != nil {
		return RedeemResult{}, err
	}
	mode, err := organizerMode(ctx, tx, organizerID)
	if err != nil {
		return RedeemResult{}, err
	}
	reasonCode := AlarmReasonLegacyQuarantine
	if code.Valid {
		reasonCode = AlarmReason(code.String)
	}
	if err := p.oweAlarm(ctx, tx, organizerID, ticketID, reasonCode, reason, DecisionIntegrityQuarantined, mode); err != nil {
		return RedeemResult{}, err
	}
	return RedeemResult{Decision: DecisionIntegrityQuarantined, OccurredAt: at}, nil
}
