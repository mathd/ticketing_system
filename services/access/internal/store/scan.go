package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/google/uuid"
)

// ErrExitNotApplicable is an exit occurrence against a single-policy slot:
// single tickets have no entry/exit vocabulary (ADR-025 §D1), so the
// occurrence is refused rather than recorded — a scanner fleet bug to
// surface, not history to mint.
var ErrExitNotApplicable = errors.New("exit is not applicable to a single-entry slot")

// ScanInput is one live gate decision. Direction defaults to entry; exit is
// meaningful only for pass (multi/count_limited) slots.
type ScanInput struct {
	RedeemInput
	Direction AdmissionEventType
}

// Scan is the policy-aware live gate entry point (TKT-87). It resolves the
// slot's projected re_entry policy and dispatches: single (and unknown)
// slots run the unchanged redemption path; pass slots run the entry/exit
// path, which never appends `redeemed` (ADR-025 §D1). Redeem delegates here,
// so EVERY caller is policy-correct — there is no path that redeems a pass
// ticket by picking the wrong method.
func (p *Postgres) Scan(ctx context.Context, in ScanInput) (RedeemResult, error) {
	direction := in.Direction
	if direction == "" {
		direction = AdmissionEntry
	}
	if direction != AdmissionEntry && direction != AdmissionExit {
		return RedeemResult{}, fmt.Errorf("direction %q is not an admission direction", direction)
	}
	policy, err := p.livePolicy(ctx, in.SlotID)
	if err != nil {
		return RedeemResult{}, err
	}
	if !policy.IsPass() {
		if direction == AdmissionExit {
			return RedeemResult{Decision: DecisionExitNotApplicable, OccurredAt: p.now()}, nil
		}
		return p.redeemSingle(ctx, in.RedeemInput)
	}
	return p.admitPass(ctx, in.RedeemInput, direction, policy)
}

// admitPass decides one live pass admission FROM the trace (ADR-003 §D2),
// under the ticket lock, and appends the factual entry/exit through the
// chained append path. Live denials append nothing and owe no alarm: a denied
// scan is not an admission, and keeping denials off the trail is what lets a
// late cross-device fact revise the derived picture (ADR-025 §D2).
func (p *Postgres) admitPass(ctx context.Context, in RedeemInput, direction AdmissionEventType, policy ReEntryPolicy) (RedeemResult, error) {
	// No occurrence id, no pass admission (§D3): a server-minted id voids
	// retry idempotency; a derived deterministic id forges a lost-response
	// retry into evidence of a second admission. Denied distinguishably —
	// the fixable cause is the scanner's protocol version.
	if in.OccurrenceID == uuid.Nil {
		return RedeemResult{Decision: DecisionOccurrenceRequired, OccurredAt: p.now()}, nil
	}
	if err := checkOccurrence(in.OccurrenceID, in.OccurredAt); err != nil {
		return RedeemResult{}, err
	}

	// Same pre-decision acquisition as the single path (TKT-557).
	tx, release, err := p.beginLive(ctx, SitePassBegin)
	if err != nil {
		return RedeemResult{}, err
	}
	defer func() {
		_ = tx.Rollback()
		release()
	}()

	id, err := lockTicketIdentity(ctx, tx, in)
	if err != nil {
		return RedeemResult{}, err
	}

	// Refused before the chain is verified, for the same reason as the single-entry
	// path: the §D6 degraded posture admits once, and a voided ticket must not be the
	// one it admits (TKT-157, TKT-166).
	refusal, err := liveCommercialRefusal(ctx, tx, in.TicketID)
	if err != nil {
		return RedeemResult{}, err
	}
	if refusal != "" {
		if err = tx.Commit(); err != nil {
			return RedeemResult{}, err
		}
		return RedeemResult{Decision: refusal, OccurredAt: p.now()}, nil
	}

	// A chain that does not verify takes the unchanged §D6 posture for
	// ENTRIES — admit once, alarm, deny later distinct occurrences. Policy
	// evaluation needs a verified trace (count and inside-state are
	// trace-derived), so degraded pass scans are not policy-evaluated.
	// degradedScan commits itself.
	if chainErr := p.verifyTicketChain(ctx, tx, in.TicketID, id); chainErr != nil {
		if direction == AdmissionExit {
			return p.unverifiedExit(ctx, tx, in, id, chainErr)
		}
		return p.degradedScan(ctx, tx, in.TicketID, id, in.OccurrenceID, direction, chainErr)
	}

	// Occurrence replay before any denial (§D3 binding order), bound to the
	// requested direction.
	recorded, err := findOccurrence(ctx, tx, in.TicketID, in.OccurrenceID, direction, recordedEntryTypes)
	if err != nil {
		return RedeemResult{}, err
	}
	if recorded != nil {
		if err = tx.Commit(); err != nil {
			return RedeemResult{}, err
		}
		return recorded.liveResult(), nil
	}

	refused, err := p.quarantineRefusal(ctx, tx, in.TicketID, id.OrganizerID)
	if err != nil {
		return RedeemResult{}, err
	}
	if refused.Decision != "" {
		if err = tx.Commit(); err != nil {
			return RedeemResult{}, err
		}
		return refused, nil
	}

	facts, err := p.admissionFacts(ctx, tx, in.TicketID)
	if err != nil {
		return RedeemResult{}, err
	}
	if verdict := EvaluateLiveAdmission(policy, facts, direction); verdict != DecisionAccepted {
		if err = tx.Commit(); err != nil {
			return RedeemResult{}, err
		}
		return RedeemResult{Decision: verdict, OccurredAt: p.now()}, nil
	}

	occurredAt, err := p.appendOccurrence(ctx, tx, in.TicketID, id, in.OccurrenceID, string(direction), in.OccurredAt)
	if err != nil {
		return RedeemResult{}, err
	}
	// Re-evaluate the derived conflict projection with the new fact included:
	// a live exit is what withdraws a reconciliation-raised exit_required.
	if err = p.evaluatePolicyAlarms(ctx, tx, in.TicketID, id, policy); err != nil {
		return RedeemResult{}, err
	}
	if err = tx.Commit(); err != nil {
		return RedeemResult{}, err
	}
	return RedeemResult{Accepted: true, Decision: DecisionAccepted, OccurredAt: occurredAt}, nil
}

// unverifiedExit answers an exit on a chain that does not verify, and commits.
//
// An EXIT admits nobody, so it must never consume the ticket's one
// degraded admission (ai-review K1): replay resolves first (§D3's binding
// identity-before-denial order), then the exit is denied distinguishably,
// records nothing, and still owes the integrity alarm — the operator
// learns the chain is corrupt either way.
func (p *Postgres) unverifiedExit(ctx context.Context, tx *sql.Tx, in RedeemInput, id TicketIdentity, chainErr error) (RedeemResult, error) {
	recorded, findErr := findOccurrence(ctx, tx, in.TicketID, in.OccurrenceID, AdmissionExit, recordedEntryTypes)
	if findErr != nil {
		return RedeemResult{}, findErr
	}
	var result RedeemResult
	if recorded != nil {
		result = recorded.liveResult()
	} else {
		mode, modeErr := organizerMode(ctx, tx, id.OrganizerID)
		if modeErr != nil {
			return RedeemResult{}, modeErr
		}
		if alarmErr := p.oweAlarm(ctx, tx, id.OrganizerID, in.TicketID, alarmReasonFor(chainErr), chainErr.Error(), DecisionExitUnverified, mode); alarmErr != nil {
			return RedeemResult{}, alarmErr
		}
		result = RedeemResult{Decision: DecisionExitUnverified, OccurredAt: p.now()}
	}
	if err := tx.Commit(); err != nil {
		return RedeemResult{}, err
	}
	return result, nil
}

// admissionFacts loads the union the policy evaluates over (ADR-025 §D2):
// trail entry/exit rows plus quarantine-side facts — reconciliation-learned
// typed entry/exit, and the live degraded admission as an un-directioned
// entry-equivalent (it consumed a real admission).
func (p *Postgres) admissionFacts(ctx context.Context, tx *sql.Tx, ticketID uuid.UUID) ([]AdmissionFact, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT e.id, e.event_type, e.occurred_at, COALESCE(i.sequence, 0), false
		FROM lifecycle_events e LEFT JOIN lifecycle_event_integrity i
		  ON i.event_id = e.id AND i.ticket_id = e.ticket_id
		WHERE e.ticket_id=$1 AND e.event_type IN ('entry','exit','redeemed','duplicate_admit')
		UNION ALL
		SELECT COALESCE(q.occurrence_id, q.quarantine_id), q.event_type,
		       COALESCE(q.admitted_at, q.occurred_at), 0, (q.admitted_at IS NOT NULL)
		FROM lifecycle_integrity_quarantine q
		WHERE q.ticket_id=$1 AND (q.admitted_at IS NOT NULL OR q.event_type IN ('entry','exit','redeemed'))`, ticketID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []AdmissionFact
	for rows.Next() {
		var f AdmissionFact
		var eventType string
		if err := rows.Scan(&f.OccurrenceID, &eventType, &f.OccurredAt, &f.Sequence, &f.Undirected); err != nil {
			return nil, err
		}
		// A redemption or duplicate_admit recorded under the single
		// vocabulary is a physical admission (ai-review G3, second-pass S5):
		// the replay path already honors those occurrences, so the state
		// derivation must consume their allowance too — un-directioned
		// entry-equivalents, exactly like a live degraded admission.
		if eventType == "redeemed" || eventType == string(AdmissionDuplicateAdmit) {
			f.Type = AdmissionEntry
			f.Undirected = true
		} else {
			f.Type = AdmissionEventType(eventType)
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// policyConflictID is the stable identity consumers upsert on: one id per
// (ticket, rule, occurrence) conflict, shared by its raise and withdrawal.
func policyConflictID(ticketID uuid.UUID, c PolicyConflict) uuid.UUID {
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte(SubjectAdmissionPolicyConflictAlarm+":"+ticketID.String()+":"+string(c.Rule)+":"+c.OccurrenceID.String()))
}

// policyConflictAlarmData is the derived-conflict alarm payload. Bounded
// bounded identifiers, enums and operational scalars; no free text, no nested
// objects (ADR-025 §D9, amended TKT-119). Revisable is always true: this
// class is a projection that can be withdrawn, never trail evidence.
type policyConflictAlarmData struct {
	AlarmID      uuid.UUID `json:"alarm_id"`
	ConflictID   uuid.UUID `json:"conflict_id"`
	OrganizerID  uuid.UUID `json:"organizer_id"`
	TicketID     uuid.UUID `json:"ticket_id"`
	SlotID       uuid.UUID `json:"slot_id"`
	Rule         string    `json:"rule"`
	OccurrenceID uuid.UUID `json:"occurrence_id"`
	Status       string    `json:"status"`
	Version      int       `json:"version"`
	Revisable    bool      `json:"revisable"`
}

// evaluatePolicyAlarms recomputes the ticket's derived conflict set from the
// union and owes one raise/withdraw alarm per transition (ADR-025 §D2:
// alarmed conservatively, revisable — an alarm can be withdrawn, an appended
// event cannot). The pass_policy_conflicts rows exist only so this diff
// survives the outbox drain; they are rebuildable and never consulted by an
// admission decision (ADR-003 §D2). Caller holds the ticket lock, which
// serializes same-ticket evaluation.
func (p *Postgres) evaluatePolicyAlarms(ctx context.Context, tx *sql.Tx, ticketID uuid.UUID, id TicketIdentity, policy ReEntryPolicy) error {
	facts, err := p.admissionFacts(ctx, tx, ticketID)
	if err != nil {
		return err
	}
	voidedAt, err := ticketVoidedAt(ctx, tx, ticketID)
	if err != nil {
		return err
	}
	derived := DerivePolicyConflicts(policy, facts, voidedAt)

	rows, err := tx.QueryContext(ctx, `SELECT rule,occurrence_id,status,version FROM pass_policy_conflicts WHERE ticket_id=$1 FOR UPDATE`, ticketID)
	if err != nil {
		return err
	}
	current := map[PolicyConflict]string{}
	versions := map[PolicyConflict]int{}
	for rows.Next() {
		var rule, status string
		var occ uuid.UUID
		var version int
		if err := rows.Scan(&rule, &occ, &status, &version); err != nil {
			_ = rows.Close()
			return err
		}
		c := PolicyConflict{Rule: PolicyConflictRule(rule), OccurrenceID: occ}
		current[c] = status
		versions[c] = version
	}
	if err := rows.Close(); err != nil {
		return err
	}
	// Close reports the driver's close error, never the iteration error (that is Err's
	// job). A truncated read here is not a smaller answer, it is a WRONG one: the diff
	// below treats every conflict it did not see as absent, so an already-raised
	// conflict is re-raised at a stale version and lands in the alarm outbox (TKT-184).
	if err := rows.Err(); err != nil {
		return err
	}

	raises, withdraws := DiffPolicyConflicts(current, derived)
	transition := func(c PolicyConflict, status string) error {
		version := versions[c] + 1
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO pass_policy_conflicts(ticket_id,organizer_id,slot_id,rule,occurrence_id,status,version)
			VALUES($1,$2,$3,$4,$5,$6,$7)
			ON CONFLICT(ticket_id,rule,occurrence_id) DO UPDATE SET status=EXCLUDED.status,version=EXCLUDED.version,updated_at=now()`,
			ticketID, id.OrganizerID, id.SlotID, string(c.Rule), c.OccurrenceID, status, version); err != nil {
			return err
		}
		conflictID := policyConflictID(ticketID, c)
		alarmID := uuid.NewSHA1(uuid.NameSpaceOID, []byte(conflictID.String()+":"+fmt.Sprint(version)))
		envelope, err := policyConflictAlarmEnvelope(alarmID, p.now(), policyConflictAlarmData{
			AlarmID: alarmID, ConflictID: conflictID, OrganizerID: id.OrganizerID, TicketID: ticketID,
			SlotID: id.SlotID, Rule: string(c.Rule), OccurrenceID: c.OccurrenceID,
			Status: status, Version: version, Revisable: true,
		})
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO lifecycle_integrity_alarm_outbox(event_id,subject,envelope) VALUES($1,$2,$3)`,
			alarmID, SubjectAdmissionPolicyConflictAlarm, envelope)
		return err
	}
	for _, c := range raises {
		if err := transition(c, "raised"); err != nil {
			return err
		}
	}
	for _, c := range withdraws {
		if err := transition(c, "withdrawn"); err != nil {
			return err
		}
	}
	return nil
}
