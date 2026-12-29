package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
)

// SubjectAdmissionConflictAlarm carries admission-conflict alarms (ADR-025
// §D6): reconciliation found an offline admit the authoritative trace would
// have rejected. Deliberately a separate operational class from the integrity
// alarms — the chain is valid; the world disagreed with it. Its own schema-1
// contract, following ADR-017 thereafter.
const SubjectAdmissionConflictAlarm = "platform.access.admission-conflict.alarm"

// AdmissionSkewBound is how far a device-claimed admission time may sit from
// the server clock before reconciliation flags it. Validation records and
// flags, never rejects (ADR-025 §D5): device time is claimed, not attested,
// and dropping a physical admission from the record is the worse failure.
const AdmissionSkewBound = 24 * time.Hour

// ReconcileOccurrence is one offline gate decision being synced after
// reconnect. Identity fields come from the verified QR credential; OccurredAt
// is the device's persisted admission time (ADR-025 §D6).
type ReconcileOccurrence struct {
	TicketID, OrderID, OrganizerID, SlotID uuid.UUID
	OccurrenceID                           uuid.UUID
	OccurredAt                             time.Time
	// Type is the factual admission direction the device recorded (TKT-87).
	// Zero value means entry — an old scanner's occurrence keeps today's
	// semantics exactly. Exit is meaningful only against pass slots; on a
	// single slot it is refused per occurrence (ErrExitNotApplicable), never
	// recorded (ADR-025 §D1).
	Type AdmissionEventType
}

// ReconcileOutcome says what reconciliation did with one occurrence.
type ReconcileOutcome string

const (
	// ReconcileRecorded — the occurrence entered the record: as the ticket's
	// redemption, or as a quarantine-side record when the chain is broken.
	ReconcileRecorded ReconcileOutcome = "recorded"
	// ReconcileConflict — the trace already held a different admission;
	// duplicate_admit was appended and a conflict alarm owed (ADR-025 §D6).
	ReconcileConflict ReconcileOutcome = "conflict"
	// ReconcileSynced — this occurrence was already recorded; a replay, never
	// a second event or alarm.
	ReconcileSynced ReconcileOutcome = "synced"
)

// ReconcileResult reports one occurrence's reconciliation.
type ReconcileResult struct {
	OccurrenceID uuid.UUID
	Outcome      ReconcileOutcome
	// OccurredAt is the stored admission time for this occurrence.
	OccurredAt time.Time
	// SkewFlagged marks a device time outside AdmissionSkewBound. Recorded and
	// flagged, never rejected (§D5).
	SkewFlagged bool
}

// RecordRevocationRefusal records a local scanner denial without writing an
// admission, quarantine, or alarm row.
func (p *Postgres) RecordRevocationRefusal(ctx context.Context, ticketID, orderID, organizerID, slotID, occurrenceID uuid.UUID, occurredAt time.Time, decision string) (ReconcileResult, error) {
	if decision != "revocation_refused" || occurrenceID == uuid.Nil || occurrenceID.Version() != 4 || occurrenceID.Variant() != uuid.RFC4122 || occurredAt.IsZero() {
		return ReconcileResult{}, ErrOccurrenceCollision
	}
	tx, err := p.db.BeginTx(ctx, nil)
	if err != nil {
		return ReconcileResult{}, err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err = lockTicketIdentity(ctx, tx, RedeemInput{TicketID: ticketID, OrderID: orderID, OrganizerID: organizerID, SlotID: slotID}); err != nil {
		return ReconcileResult{}, err
	}
	var storedTicket, storedOwner uuid.UUID
	var storedAt time.Time
	var storedDecision string
	err = tx.QueryRowContext(ctx, `SELECT ticket_id,organizer_id,occurred_at,decision FROM scanner_local_decisions WHERE occurrence_id=$1`, occurrenceID).
		Scan(&storedTicket, &storedOwner, &storedAt, &storedDecision)
	if err == nil {
		if storedTicket != ticketID || storedOwner != organizerID || !storedAt.Equal(occurredAt) || storedDecision != decision {
			return ReconcileResult{}, ErrOccurrenceCollision
		}
		if err = tx.Commit(); err != nil {
			return ReconcileResult{}, err
		}
		return ReconcileResult{OccurrenceID: occurrenceID, Outcome: ReconcileSynced, OccurredAt: storedAt}, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return ReconcileResult{}, err
	}
	var used bool
	if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM lifecycle_events WHERE id=$1) OR EXISTS(SELECT 1 FROM lifecycle_integrity_quarantine WHERE occurrence_id=$1)`, occurrenceID).Scan(&used); err != nil {
		return ReconcileResult{}, err
	}
	if used {
		return ReconcileResult{}, ErrOccurrenceCollision
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO scanner_local_decisions(occurrence_id,ticket_id,organizer_id,occurred_at,decision) VALUES($1,$2,$3,$4,$5)`, occurrenceID, ticketID, organizerID, occurredAt, decision)
	if err != nil {
		return ReconcileResult{}, revocationRefusalInsertError(err, occurrenceID)
	}
	if err = tx.Commit(); err != nil {
		return ReconcileResult{}, err
	}
	return ReconcileResult{OccurrenceID: occurrenceID, Outcome: ReconcileRecorded, OccurredAt: occurredAt}, nil
}

func revocationRefusalInsertError(err error, occurrenceID uuid.UUID) error {
	if isUniqueViolation(err) {
		return fmt.Errorf("occurrence %s: %w", occurrenceID, ErrOccurrenceCollision)
	}
	return err
}

func refusedOccurrence(ctx context.Context, tx *sql.Tx, occurrenceID uuid.UUID) error {
	var refused bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM scanner_local_decisions WHERE occurrence_id=$1)`, occurrenceID).Scan(&refused); err != nil {
		return err
	}
	if refused {
		return fmt.Errorf("occurrence %s: %w", occurrenceID, ErrOccurrenceCollision)
	}
	return nil
}

// offlineState is what reconciliation knows about a ticket, under its row lock, before it records
// a new occurrence.
type offlineState struct {
	pass       bool // the slot has a pass policy
	chainValid bool
	// The facts below matter, and are read, only for a single-entry ticket whose chain verifies.
	admitted            bool // the union already holds an admission
	refunded, exchanged bool
}

// offlineRecord is how one occurrence enters the record.
type offlineRecord struct {
	eventType string
	// quarantine records beside the trail. Appending onto an unverified predecessor would poison
	// the chain (ADR-021 §D6).
	quarantine bool
	// conflictAlarm owes one admission-conflict alarm, in the transaction of the record.
	conflictAlarm bool
	// policyAlarms evaluates the derived, revisable conflicts of a pass again.
	policyAlarms bool
	outcome      ReconcileOutcome
}

// recordOffline chooses the record for one new occurrence. It never refuses: the person already
// went through the door, so reconciliation records and does not decide (ADR-025 §D2/§D6).
//
//   - A pass records its factual direction, and never `redeemed` or `duplicate_admit`. Its
//     conflicts are derived and can be withdrawn. That includes the entry of a voided pass.
//   - A broken chain gets no conflict alarm. The integrity alarm class owns broken chains, and
//     every live scan of the ticket raises it.
//   - A second admission of a single-entry ticket is a `duplicate_admit` with an alarm:
//     visibility, not a judgment on which admission was "real". The prior one may be a degraded
//     admission with no lifecycle event at all (TKT-299).
//   - The first admission is the redemption, also of a voided ticket, which then owes the alarm.
//
// A COMMERCIALLY VOIDED ticket that got in offline — refunded (TKT-269) or
// exchanged (TKT-270). Both are refused at a LIVE gate; an offline scanner
// cannot know, so it admits the holder and this is where we learn of it.
// The occurrence is still recorded exactly as an unvoided one would be —
// reconciliation is recording, not deciding, and the person is already
// inside, so dropping it would falsify the trail rather than protect a
// gate. What is owed is VISIBILITY: an alarm on the admission-conflict
// class, which means "the chain is valid and the world disagreed with it"
// — never the integrity class, which means "the chain is suspect".
//
// Two facts, ONE alarm, and that is a requirement rather than a
// convenience: one physical offline admission owes exactly one
// admission-conflict alarm, however many voiding facts apply. A ticket can
// have both in its history: older Access writers could append a refund after
// an exchange through a direct internal call. Access now excludes exchanged
// tickets from new refunds (TKT-527), but those histories remain. Two
// independent alarm-owning branches would owe two alarms for one person
// walking through one door. Hence one disjunction over two lookups, not two
// blocks. Pinned by TestReconcileRefundedAndExchangedTicketOwesExactlyOneAlarm.
//
// They stay SEPARATE verdicts rather than collapsing into
// ticketCommerciallyVoid: that predicate is
// SwitchExchange's source-eligibility check, and reusing it here would make
// the both-voided case indistinguishable from either fact alone.
//
// The two reasons differ, which is why this is not one fact with two names.
// A refunded ticket's holder has been paid back. An EXCHANGED ticket has a
// LIVE REPLACEMENT somewhere (ADR-039), so admitting the original admits
// the exchange twice — and the replacement can be admitted legitimately at
// another gate on the same night. The pattern to recognise if a third
// voiding fact ever appears: the live paths refuse it, reconciliation
// cannot, so reconciliation owes the alarm.
//
// Which ADR governs, since the two cases do not share one. ADR-025 §D2/§D6
// covers both. ADR-038 §4 covers the REFUND case only — its Consequences
// narrow the fail-open exception to "tickets a refund has voided", so it
// must not be cited for exchanges. ADR-039 explains the live refusal of an
// exchanged ticket and says nothing about reconciliation. Per ADR-021 this
// is honest-writer consistency, not tamper-evidence: a writer with database
// access can delete the voiding fact and the alarm never fires.
func recordOffline(s offlineState, direction AdmissionEventType) offlineRecord {
	record := offlineRecord{eventType: "redeemed", quarantine: !s.chainValid, outcome: ReconcileRecorded}
	switch {
	case s.pass:
		record.eventType, record.policyAlarms = string(direction), true
	case !s.chainValid:
	case s.admitted:
		record.eventType, record.conflictAlarm, record.outcome = string(AdmissionDuplicateAdmit), true, ReconcileConflict
	default:
		record.conflictAlarm = s.refunded || s.exchanged
	}
	return record
}

// ReconcileAdmission records one offline occurrence (ADR-025 §D2/§D6). Every occurrence lands
// somewhere: the trail when the chain verifies, the quarantine side when it does not. Idempotent
// by occurrence id. Each call is its own transaction, so one bad occurrence never rolls back a batch.
func (p *Postgres) ReconcileAdmission(ctx context.Context, in ReconcileOccurrence) (ReconcileResult, error) {
	if err := checkOccurrence(in.OccurrenceID, in.OccurredAt); err != nil {
		return ReconcileResult{}, err
	}
	direction := in.Type
	if direction == "" {
		direction = AdmissionEntry
	}
	if direction != AdmissionEntry && direction != AdmissionExit {
		return ReconcileResult{}, fmt.Errorf("event type %q is not a reconcilable admission direction", direction)
	}
	result := ReconcileResult{OccurrenceID: in.OccurrenceID, SkewFlagged: in.OccurredAt.Sub(p.now()).Abs() > AdmissionSkewBound}

	tx, err := p.db.BeginTx(ctx, nil)
	if err != nil {
		return ReconcileResult{}, err
	}
	defer func() { _ = tx.Rollback() }()

	id, err := lockTicketIdentity(ctx, tx, RedeemInput{TicketID: in.TicketID, OrderID: in.OrderID, OrganizerID: in.OrganizerID, SlotID: in.SlotID})
	if err != nil {
		return ReconcileResult{}, err
	}
	policy, err := p.slotPolicy(ctx, tx, id.SlotID)
	if err != nil {
		return ReconcileResult{}, err
	}
	if !policy.IsPass() && direction == AdmissionExit {
		// Single tickets have no exit vocabulary (ADR-025 §D1): refuse this
		// occurrence — its own per-item rejection, never a recorded fact and
		// never a failed batch.
		return ReconcileResult{}, ErrExitNotApplicable
	}

	// Replay before anything else (ADR-025 §D4): an occurrence already in the
	// record — trail or quarantine side — is synced, never re-recorded.
	recorded, err := findOccurrence(ctx, tx, in.TicketID, in.OccurrenceID, direction, recordedEntryTypes)
	if err != nil {
		return ReconcileResult{}, err
	}
	if recorded != nil {
		if err = tx.Commit(); err != nil {
			return ReconcileResult{}, err
		}
		result.Outcome, result.OccurredAt = ReconcileSynced, recorded.At
		return result, nil
	}

	chainErr := p.verifyTicketChain(ctx, tx, in.TicketID, id)
	state := offlineState{pass: policy.IsPass(), chainValid: chainErr == nil}
	if !state.pass && state.chainValid {
		if state.admitted, err = ticketAdmittedUnion(ctx, tx, in.TicketID); err != nil {
			return ReconcileResult{}, err
		}
		if state.refunded, err = ticketRefunded(ctx, tx, in.TicketID); err != nil {
			return ReconcileResult{}, err
		}
		if state.exchanged, err = ticketExchanged(ctx, tx, in.TicketID); err != nil {
			return ReconcileResult{}, err
		}
	}
	record := recordOffline(state, direction)
	result.Outcome = record.outcome

	if record.quarantine {
		result.OccurredAt = in.OccurredAt
		err = quarantineOccurrence(ctx, tx, in, id.OrganizerID, record.eventType, chainErr)
	} else {
		result.OccurredAt, err = p.appendOccurrence(ctx, tx, in.TicketID, id, in.OccurrenceID, record.eventType, in.OccurredAt)
	}
	if err != nil {
		return ReconcileResult{}, err
	}
	// The record and its alarms commit together, so no crash can leave an admission that nobody
	// was told about. The policy evaluation includes the new fact, also a quarantined one: a
	// ticket that is only ever reconciled must not keep its conflicts silent.
	if record.conflictAlarm {
		if err = p.oweConflictAlarm(ctx, tx, id.OrganizerID, in.TicketID, in.OccurrenceID, in.OccurredAt, result.SkewFlagged); err != nil {
			return ReconcileResult{}, err
		}
	}
	if record.policyAlarms {
		if err = p.evaluatePolicyAlarms(ctx, tx, in.TicketID, id, policy); err != nil {
			return ReconcileResult{}, err
		}
	}
	if err = tx.Commit(); err != nil {
		return ReconcileResult{}, err
	}
	return result, nil
}

// quarantineOccurrence records an occurrence beside a chain that does not verify: repeatable per
// ticket, keyed by occurrence, device time preserved, admitted_at NULL — a recording, not a live
// admission. The factual direction is preserved (TKT-87): without it a quarantined entry and exit
// are indistinguishable, and the derived projection could never evaluate them again.
func quarantineOccurrence(ctx context.Context, tx *sql.Tx, in ReconcileOccurrence, organizerID uuid.UUID, eventType string, chainErr error) error {
	reasonCode := alarmReasonFor(chainErr)
	slog.Default().Error("lifecycle integrity verification failed during reconciliation", "ticket_id", in.TicketID, "reason_code", reasonCode, "error", chainErr)
	_, err := tx.ExecContext(ctx, `INSERT INTO lifecycle_integrity_quarantine(ticket_id,organizer_id,reason,reason_code,occurrence_id,occurred_at,event_type) VALUES($1,$2,$3,$4,$5,$6,$7)`,
		in.TicketID, organizerID, chainErr.Error(), string(reasonCode), in.OccurrenceID, in.OccurredAt, eventType)
	return err
}

// conflictAlarmData is the admission-conflict alarm payload. Bounded
// bounded identifiers plus operational scalars — the device-claimed time §D5 requires
// and a skew boolean; no free text, no nested objects (ADR-025 §D9, amended TKT-119).
type conflictAlarmData struct {
	AlarmID          uuid.UUID `json:"alarm_id"`
	OrganizerID      uuid.UUID `json:"organizer_id"`
	TicketID         uuid.UUID `json:"ticket_id"`
	OccurrenceID     uuid.UUID `json:"occurrence_id"`
	DeviceOccurredAt time.Time `json:"device_occurred_at"`
	SkewFlagged      bool      `json:"skew_flagged"`
}

// oweConflictAlarm commits an admission-conflict alarm into the shared alarm
// outbox — same durable-owing shape as the integrity class (0003): the append
// and the owed alarm land in one transaction.
//
// Two callers, both meaning "the chain is valid and the world disagreed with
// it": a duplicate_admit on a single-entry ticket (ADR-025 §D6), and an offline
// admission of a refunded ticket (TKT-269). The payload is the same schema-1
// contract for both — it names the ticket and the occurrence, and a consumer
// that needs to tell the two causes apart is a payload change under ADR-017,
// not a field to add here.
func (p *Postgres) oweConflictAlarm(ctx context.Context, tx *sql.Tx, organizerID, ticketID, occurrenceID uuid.UUID, deviceOccurredAt time.Time, skewFlagged bool) error {
	id := uuid.New()
	envelope, err := admissionConflictAlarmEnvelope(id, p.now(), conflictAlarmData{
		AlarmID: id, OrganizerID: organizerID, TicketID: ticketID,
		OccurrenceID: occurrenceID, DeviceOccurredAt: deviceOccurredAt, SkewFlagged: skewFlagged,
	})
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO lifecycle_integrity_alarm_outbox(event_id,subject,envelope) VALUES($1,$2,$3)`,
		id, SubjectAdmissionConflictAlarm, envelope)
	return err
}
