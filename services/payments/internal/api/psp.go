package api

// The provider-neutral PSP recovery surface (TKT-114/S2, ADR-032): status resolution and
// the void/refund compensation endpoints. Requests and responses carry ONLY the
// organizer-scoped operation identity — no Stripe identifiers, no payment-method
// reference, no secret material. Payments resolves provider references, validates that
// the requested compensation matches the stored durable evidence, and journals the
// compensating fact; commerce (S3) consumes this without ever learning Stripe's dialect.

import (
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"

	"ticketing/services/payments/internal/psp"
	"ticketing/services/payments/internal/store"
)

// operationParams parses the shared organizer/idempotency-key query identity.
func operationParams(w http.ResponseWriter, r *http.Request) (uuid.UUID, string, bool) {
	org, err := uuid.Parse(r.URL.Query().Get("organizer_id"))
	if err != nil {
		write(w, 400, map[string]string{"error": "valid organizer_id required"})
		return uuid.Nil, "", false
	}
	key := strings.TrimSpace(r.URL.Query().Get("idempotency_key"))
	if key == "" || len(key) > 200 {
		write(w, 400, map[string]string{"error": "idempotency_key required"})
		return uuid.Nil, "", false
	}
	return org, key, true
}

// statusBody is the provider-neutral status answer: the normalized outcome plus the
// amounts that evidence proves. It never contains provider references.
//
// authorized_amount/captured_amount/currency keep exactly the meaning they have had since
// TKT-114/S2 and stay unconditional. They are in this schema's `required` list and commerce's
// recovery runner decides whether to refund from captured_amount, so redefining or omitting
// them would change when money moves in another service (TKT-257 deliberately does not).
func statusBody(result psp.Result, authorized, captured int64, currency string, confirmed *store.ConfirmedCapture) map[string]any {
	body := map[string]any{
		"outcome":                 string(result.Outcome),
		"terminal_no_side_effect": result.TerminalNoSideEffect,
		"captured":                result.Captured,
		"authorized":              result.Authorized,
		"authorized_amount":       authorized,
		"captured_amount":         captured,
		"currency":                currency,
	}
	// The provider's own figure, ADDITIVE and optional (TKT-257). Omitted when the
	// operation carries no confirmation — a pre-0006 row, or one no provider ever
	// confirmed — so an absent key means "never confirmed", never "confirmed zero".
	//
	// The KEY depends on which movement was confirmed (TKT-298, ai-review [medium]). A
	// refunded answer's evidence is what the provider RETURNED, and publishing it under
	// `confirmed_captured_amount` would hand a consumer refund evidence under a
	// capture-evidence name — the schema defines that field as what the provider reported
	// CAPTURING, and nothing else in the payload would let a reconciliation consumer tell
	// the two apart. At most one is ever present: the refunded branch returns before the
	// resolved-operation branch can run.
	if confirmed != nil {
		key := "confirmed_captured_amount"
		if result.Outcome == psp.Refunded {
			key = "confirmed_refunded_amount"
		}
		body[key] = confirmed.Amount
		body["confirmed_currency"] = confirmed.Currency
	}
	return body
}

// confirmedCapture renders an operation's stored provider confirmation for a status body,
// or nil when it holds none.
func confirmedCapture(op store.Operation) *store.ConfirmedCapture {
	if op.ConfirmedCapturedAmount == nil {
		return nil
	}
	return &store.ConfirmedCapture{Amount: *op.ConfirmedCapturedAmount, Currency: op.ConfirmedCurrency}
}

// confirmedCompensation is the same projection for a completed compensation's stored
// provider figure (TKT-298). nil stays nil for the same reason it does above: a void moves
// no money and CompleteCompensation refuses a confirmation on one, and a refund completed
// before migration 0006 has none — so an absent key means "never confirmed", never
// "confirmed zero".
func confirmedCompensation(c store.Compensation) *store.ConfirmedCapture {
	if c.ConfirmedAmount == nil {
		return nil
	}
	return &store.ConfirmedCapture{Amount: *c.ConfirmedAmount, Currency: c.ConfirmedCurrency}
}

// resolvedResult reconstructs the normalized result from a locally-resolved operation's
// terminal status. Local durable evidence IS the answer for a completed operation — no
// provider call, so the endpoint works identically for the fake and Stripe.
func resolvedResult(op store.Operation) (psp.Result, bool) {
	switch op.Status {
	case "captured":
		return psp.Result{Outcome: psp.Captured, Captured: true, Authorized: true}, true
	case "declined":
		return psp.Result{Outcome: psp.Declined, TerminalNoSideEffect: true}, true
	case "timeout":
		return psp.Result{Outcome: psp.Timeout, TerminalNoSideEffect: true}, true
	case "invalid_instrument":
		return psp.Result{Outcome: psp.InvalidInstrument, TerminalNoSideEffect: true}, true
	default:
		return psp.Result{}, false
	}
}

// statusReplayDeadline reports the instant after which an operation can no longer be
// status-resolved, and whether such a bound exists at all. The bound exists exactly when
// resolution would REQUIRE replaying the creation request (unresolved, no persisted
// provider reference) and the configured provider retains idempotency keys for a limited
// window (Stripe ~24h; the fake retains forever, retention 0). After the deadline the
// same-key replay would mint a NEW PaymentIntent — the one thing the replay contract
// exists to prevent — so the status endpoint refuses with 409 and the operation becomes
// manual reconciliation (ADR-032 §Status/replay amendment, TKT-115).
func statusReplayDeadline(op store.Operation, retention time.Duration) (time.Time, bool) {
	if retention <= 0 || op.Resolved || op.ProviderPaymentRef != "" {
		return time.Time{}, false
	}
	return op.OccurredAt.Add(retention), true
}

// chargeExpired reports that it is too late to send the create of an operation bound at occurredAt. Only the
// bind time counts: a stored provider reference lets a status call read the payment, but a charge always
// sends the create. It reads the clock itself, so call it after each wait.
func (s *Server) chargeExpired(occurredAt time.Time) bool {
	deadline, bounded := statusReplayDeadline(store.Operation{OccurredAt: occurredAt}, s.statusReplayRetention)
	return bounded && time.Now().After(deadline)
}

// answerFromRecords answers a status call that the records decide: a missing operation, a completed
// refund or void, or a resolved operation. true means that it wrote the answer. Otherwise it returns
// the operation, whose state only the provider knows.
func (s *Server) answerFromRecords(w http.ResponseWriter, r *http.Request, org uuid.UUID, key string) (store.Operation, bool) {
	op, found, err := s.journal.LookupOperation(r.Context(), org, key)
	if err != nil {
		write(w, 500, map[string]string{"error": "lookup operation"})
		return store.Operation{}, true
	}
	if !found {
		write(w, 404, map[string]string{"error": "operation not found"})
		return store.Operation{}, true
	}
	// A completed compensation supersedes the operation's terminal status (ai-review B6):
	// after a refund/void, reporting "captured"/"authorized" with live amounts would tell
	// the caller money is still held that has already been returned or released.
	if comp, found, err := s.journal.LookupCompensation(r.Context(), org, key, "refund"); err == nil && found && comp.Completed {
		// The refund's OWN confirmed figure, not the operation's (TKT-298). This branch
		// used to pass nil unconditionally, so the one caller with no other way to see what
		// the provider returned for a recovery refund — commerce reads only this endpoint —
		// never saw TKT-257's evidence here, while every other answered state publishes it.
		//
		// The compensation's figure is the right one: `confirmed_amount` is what the
		// provider said it RETURNED, which is the money this answer is about. The
		// operation's confirmation describes the capture that has since been reversed.
		write(w, 200, statusBody(psp.Result{Outcome: psp.Refunded}, 0, 0, op.RequestCurrency, confirmedCompensation(comp)))
		return store.Operation{}, true
	} else if err != nil {
		write(w, 500, map[string]string{"error": "lookup compensation"})
		return store.Operation{}, true
	}
	if comp, found, err := s.journal.LookupCompensation(r.Context(), org, key, "void"); err == nil && found && comp.Completed {
		// nil here is deliberate and stays nil, unlike the refund branch above (TKT-298): a
		// void moves no money, so there is no provider figure to publish. It is not merely
		// absent by convention — CompleteCompensation REFUSES a confirmation on a void, so
		// the column is guaranteed NULL and reading one would be reporting a value the
		// store forbids writing.
		write(w, 200, statusBody(psp.Result{Outcome: psp.Voided, TerminalNoSideEffect: true}, 0, 0, op.RequestCurrency, nil))
		return store.Operation{}, true
	} else if err != nil {
		write(w, 500, map[string]string{"error": "lookup compensation"})
		return store.Operation{}, true
	}
	if result, ok := resolvedResult(op); ok {
		write(w, 200, statusBody(result, op.AuthorizedAmount, op.CapturedAmount, op.RequestCurrency, confirmedCapture(op)))
		return store.Operation{}, true
	}
	return op, false
}

// pspStatus resolves an operation's provider state. A resolved operation answers from
// its recorded terminal status; an unresolved one asks the provider — retrieve when the
// provider reference was persisted, replay under the SAME provider key as the first create
// (Operation.ProviderKey) when it was not (ADR-032 §Status/replay) — and persists what it
// learned as durable evidence for the void/refund state checks. A proven capture also gets its
// journal facts and its ledger lines, and resolves the operation (ADR-048 §3f).
func (s *Server) pspStatus(w http.ResponseWriter, r *http.Request) {
	if !s.authorized(r) {
		write(w, 401, map[string]string{"error": "unauthorized"})
		return
	}
	org, key, ok := operationParams(w, r)
	if !ok {
		return
	}
	op, answered := s.answerFromRecords(w, r, org, key)
	if answered {
		return
	}
	// The provider call below can send the create again, so it counts as an attempt before it starts:
	// a charge that is still open can then no longer record a refusal (ADR-032).
	marked, err := s.journal.MarkStatusAttempt(r.Context(), org, key)
	if err != nil {
		write(w, 500, map[string]string{"error": "lookup operation"})
		return
	}
	if !marked {
		// The operation got its result after the first read. A status that no record check knows, for
		// example after a rollback, is still a result: it has no mark, so the provider gets no call.
		if _, answered := s.answerFromRecords(w, r, org, key); !answered {
			write(w, 500, map[string]string{"error": "provider evidence inconsistent"})
		}
		return
	}
	// Deadline guard — deliberately AFTER the completed-compensation and resolved-
	// operation short-circuits: an old-but-answerable operation keeps answering from its
	// stored truth forever; only the replay-dependent path is bounded. AFTER the mark too: the
	// mark can wait for a row lock, and nothing may wait between this check and the provider call.
	if deadline, bounded := statusReplayDeadline(op, s.statusReplayRetention); bounded && time.Now().After(deadline) {
		write(w, 409, map[string]string{"error": "status replay window expired; manual reconciliation required"})
		return
	}
	result, err := s.psp.Status(r.Context(), psp.StatusRequest{
		ProviderRef:    op.ProviderPaymentRef,
		IdempotencyKey: op.ProviderKey,
		Amount:         op.RequestAmount,
		Currency:       op.RequestCurrency,
		PaymentToken:   op.PaymentMethodRef,
	})
	if err != nil {
		// Still ambiguous (transport failure, unsettled provider state): 502, and the
		// operation stays exactly as recoverable as before. Never invented as terminal.
		write(w, 502, map[string]string{"error": "provider status unresolved"})
		return
	}
	if err := result.Validate(); err != nil {
		write(w, 500, map[string]string{"error": "invalid provider status"})
		return
	}
	// Translate the outcome into the amounts it proves for THIS operation, then persist
	// the learned evidence (refs + state + amounts). Only a capture also sets the terminal status.
	var authorized, captured int64
	var state string
	// A resolution that PROVES a capture must agree with the operation's own durable
	// request before it is recorded as evidence (TKT-257). This is the second write sink,
	// and it is the worse of the two: it has a live provider answer in hand and used to
	// write op.RequestAmount over it. A disagreement leaves the operation exactly as
	// unresolved as it was — recoverable, never terminal (ADR-016 §Dec3).
	if result.Outcome == psp.Captured && !result.Confirmed.Agrees(op.RequestAmount, op.RequestCurrency) {
		write(w, 502, map[string]string{"error": "provider confirmed a different amount than requested"})
		return
	}
	switch result.Outcome {
	case psp.Authorized:
		state, authorized = "authorized", op.RequestAmount
	case psp.Captured:
		state, authorized, captured = "captured", op.RequestAmount, op.RequestAmount
	case psp.Voided:
		state = "voided"
	case psp.Declined:
		state = "declined"
	case psp.Timeout:
		state = "timeout"
	default:
		// Unknown, Refunded (only reachable through a re_ ref this endpoint never holds),
		// or any future outcome: nothing this operation's evidence columns can safely
		// record — answer honestly, persist nothing (fail-safe, ai-review A3).
		write(w, 200, statusBody(result, 0, 0, op.RequestCurrency, nil))
		return
	}
	learned := store.ProviderResult{
		PaymentRef: result.ProviderRef, ChargeRef: result.ProviderChargeRef,
		State: state, AuthorizedAmount: authorized, CapturedAmount: captured,
	}
	// Only a proven capture carries a confirmation. Every other resolved state moved no
	// money, and RecordProviderState COALESCEs a nil through, so a later authorized/voided
	// observation cannot erase a capture's confirmation (TKT-257).
	if result.Outcome == psp.Captured && result.Confirmed != nil {
		learned.ConfirmedCapturedAmount = &result.Confirmed.Amount
		learned.ConfirmedCurrency = result.Confirmed.Currency
	}
	recorded, err := s.recordStatus(r, org, key, op, learned)
	if err != nil {
		write(w, 500, map[string]string{"error": "persist provider state"})
		return
	}
	if !recorded {
		// The monotonic guard blocked a STALE observation (second-pass P2-2): the store
		// holds stronger evidence than what the provider just answered — report the
		// stored truth, not the answer we refused to record.
		fresh, found, err := s.journal.LookupOperation(r.Context(), org, key)
		if err != nil || !found {
			write(w, 500, map[string]string{"error": "lookup operation"})
			return
		}
		storedResult, storedOK := providerStateResult(fresh)
		if !storedOK {
			// The guard blocked the write but the stored state is not reconstructable
			// (a state this switch does not know): reporting the refused observation
			// would present blocked-as-stale data as truth — fail loud instead
			// (third-pass P3-1).
			write(w, 500, map[string]string{"error": "provider evidence inconsistent"})
			return
		}
		write(w, 200, statusBody(storedResult, fresh.AuthorizedAmount, fresh.CapturedAmount, fresh.RequestCurrency, confirmedCapture(fresh)))
		return
	}
	// The freshly-learned confirmation, when this resolution proved a capture. Built from
	// `learned` rather than re-reading, so the body reports exactly what was persisted.
	var freshConfirmed *store.ConfirmedCapture
	if learned.ConfirmedCapturedAmount != nil {
		freshConfirmed = &store.ConfirmedCapture{Amount: *learned.ConfirmedCapturedAmount, Currency: learned.ConfirmedCurrency}
	}
	write(w, 200, statusBody(result, authorized, captured, op.RequestCurrency, freshConfirmed))
}

// recordStatus stores what a status resolution proved. false means that the stored evidence is stronger and
// nothing was written.
//
// A capture writes the complete record: the facts, the ledger lines and the resolved operation (ADR-048
// §3f). An operation that an older build bound can have no plan. Commerce still needs the answer to give
// the buyer tickets or a refund, so the evidence is stored without a fact and an error names the order.
func (s *Server) recordStatus(r *http.Request, org uuid.UUID, key string, op store.Operation, learned store.ProviderResult) (bool, error) {
	if learned.State == "captured" {
		_, _, err := s.journal.CompleteCapture(r.Context(), org, key, learned)
		if errors.Is(err, store.ErrOperationNotCompleted) {
			// The provider says that it has the money, and the record says that it does not.
			slog.ErrorContext(r.Context(), "payments: the provider reports a capture that the stored evidence contradicts; nothing recorded",
				"organizer_id", org, "order_id", op.OrderID, "err", err)
			return false, nil
		}
		if !errors.Is(err, store.ErrNoSettlementPlan) {
			return err == nil, err
		}
		slog.ErrorContext(r.Context(), "payments: captured money has no journal fact and no settlement: the operation has no stored plan",
			"organizer_id", org, "order_id", op.OrderID)
	}
	return s.journal.RecordProviderState(r.Context(), org, key, learned)
}

// providerStateResult reconstructs the normalized result from the operation's recorded
// provider evidence — the answer of record when a fresher observation was refused by the
// monotonic guard.
func providerStateResult(op store.Operation) (psp.Result, bool) {
	switch op.ProviderState {
	case "authorized":
		return psp.Result{Outcome: psp.Authorized, Authorized: true}, true
	case "captured":
		return psp.Result{Outcome: psp.Captured, Captured: true, Authorized: true}, true
	case "declined":
		return psp.Result{Outcome: psp.Declined, TerminalNoSideEffect: true}, true
	case "timeout":
		return psp.Result{Outcome: psp.Timeout, TerminalNoSideEffect: true}, true
	case "voided":
		return psp.Result{Outcome: psp.Voided, TerminalNoSideEffect: true}, true
	default:
		return psp.Result{}, false
	}
}

// compensationAllowed validates that the requested compensation is the correct one for
// the stored durable evidence (plan §void-vs-refund): void releases an authorized,
// uncaptured hold; refund returns captured money. The caller's claimed state is never
// trusted, and a row without evidence (bound before migration 0002, or never resolved
// against the provider) supports no compensation at all.
func compensationAllowed(op store.Operation, kind string) error {
	if op.OrderID == uuid.Nil || op.BuyerID == uuid.Nil || op.RequestCurrency == "" {
		return errors.New("operation carries no compensation evidence")
	}
	switch kind {
	case "void":
		if op.ProviderState != "authorized" || op.CapturedAmount != 0 || op.AuthorizedAmount <= 0 {
			return errors.New("void requires an authorized, uncaptured operation")
		}
	case "refund":
		if op.ProviderState != "captured" || op.CapturedAmount <= 0 {
			return errors.New("refund requires captured money")
		}
	default:
		return errors.New("unknown compensation kind")
	}
	return nil
}

// compensationBasis is the money the compensation acts on, from the STORED row only: a
// void releases the authorized amount, a refund returns the captured amount (plan-final
// A5). Caller-supplied amounts do not exist in this API.
func compensationBasis(op store.Operation, kind string) (int64, string) {
	if kind == "void" {
		return op.AuthorizedAmount, op.RequestCurrency
	}
	return op.CapturedAmount, op.RequestCurrency
}

// compensationFactID derives the deterministic compensating-fact ID (plan-final A3),
// mirroring the charge handler's derivation: exactly-once across the append/complete
// crash boundary rests on the journal's fact-id replay dedupe, which needs the SAME ID
// on every retry.
func compensationFactID(org uuid.UUID, sourceKey, factType string) uuid.UUID {
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte("payment:"+org.String()+":"+sourceKey+":"+factType))
}

type compensationRequest struct {
	OrganizerID    uuid.UUID `json:"organizer_id"`
	IdempotencyKey string    `json:"idempotency_key"`
}

func (s *Server) pspVoid(w http.ResponseWriter, r *http.Request) { s.compensate(w, r, "void") }

func (s *Server) pspRefund(w http.ResponseWriter, r *http.Request) { s.compensate(w, r, "refund") }

// compensate drives the durable compensation sequence: bind (deterministic provider key)
// → replay short-circuit → provider call → journal the compensating fact → complete. A
// provider failure or an unsettled result (refund pending — plan-final A7) leaves the
// compensation BOUND and answers 502: recoverable, never terminal, no fact appended
// (plan-final A1). A crash between provider success and completion is absorbed by the
// deterministic provider idempotency key + the deterministic fact ID.
func (s *Server) compensate(w http.ResponseWriter, r *http.Request, kind string) {
	if !s.authorized(r) {
		write(w, 401, map[string]string{"error": "unauthorized"})
		return
	}
	var in compensationRequest
	if !decode(w, r, &in) {
		return
	}
	key := strings.TrimSpace(in.IdempotencyKey)
	if in.OrganizerID == uuid.Nil || key == "" || len(key) > 200 {
		write(w, 400, map[string]string{"error": "organizer_id and idempotency_key required"})
		return
	}
	op, found, err := s.journal.LookupOperation(r.Context(), in.OrganizerID, key)
	if err != nil {
		write(w, 500, map[string]string{"error": "lookup operation"})
		return
	}
	if !found {
		write(w, 404, map[string]string{"error": "operation not found"})
		return
	}
	// Replay/resume check FIRST, read-only (ai-review B5, second-pass P2-1): a completed
	// compensation answers as a replay, and a BOUND-but-incomplete one RESUMES on the
	// basis recorded at bind time. Eligibility is derived once, when the compensation is
	// first bound — re-deriving it on a resume would 409 the compensation's own progress
	// (a crash between the provider call and completion legitimately moves the evidence
	// to voided/refunded, which no longer looks eligible), wedging it permanently.
	existing, resuming, err := s.journal.LookupCompensation(r.Context(), in.OrganizerID, key, kind)
	if err != nil {
		write(w, 500, map[string]string{"error": "lookup compensation"})
		return
	}
	if resuming && existing.Completed {
		write(w, 200, map[string]any{"status": existing.Status, "fact_id": existing.FactID, "replay": true})
		return
	}
	var amount int64
	var currency string
	if resuming {
		// The bind recorded the money basis durably; evidence columns may since have been
		// zeroed by the very progress we are resuming (e.g. voided => authorized_amount 0).
		amount, currency = existing.Amount, existing.Currency
	} else {
		if err := compensationAllowed(op, kind); err != nil {
			write(w, 409, map[string]string{"error": err.Error()})
			return
		}
		amount, currency = compensationBasis(op, kind)
	}
	comp, err := s.journal.BindCompensation(r.Context(), in.OrganizerID, key, kind, amount, currency)
	if errors.Is(err, store.ErrRefundLegsBound) {
		// Post-purchase legs already have a claim on this charge, and the whole-refund
		// basis is the ENTIRE captured amount — part of which those legs have spent. The
		// exclusion is decided inside BindCompensation under the payment_operations row
		// lock, not by a check out here: a check and an insert as separate statements
		// leave a window a concurrent leg binds in (TKT-156 ai-review, critical).
		write(w, 409, map[string]string{"error": err.Error()})
		return
	}
	if err != nil {
		write(w, 500, map[string]string{"error": "bind compensation"})
		return
	}
	if comp.Completed {
		write(w, 200, map[string]any{"status": comp.Status, "fact_id": comp.FactID, "replay": true})
		return
	}
	var result psp.Result
	var wantOutcome psp.Outcome
	var status, factType string
	switch {
	case kind == "void":
		wantOutcome, status, factType = psp.Voided, "voided", "payment.voided"
		result, err = s.psp.Void(r.Context(), op.ProviderPaymentRef, comp.ProviderKey)
	case comp.ProviderRef != "":
		// A refund the provider accepted but left pending on an earlier attempt: RESOLVE
		// the recorded re_ reference — re-submitting under the same idempotency key would
		// replay the original "pending" snapshot forever (ai-review B3).
		wantOutcome, status, factType = psp.Refunded, "refunded", "payment.refunded"
		result, err = s.psp.Status(r.Context(), psp.StatusRequest{ProviderRef: comp.ProviderRef})
	default:
		wantOutcome, status, factType = psp.Refunded, "refunded", "payment.refunded"
		result, err = s.psp.Refund(r.Context(), op.ProviderPaymentRef, comp.ProviderKey, amount, currency)
	}
	if err != nil {
		if failedRefund422(w, err) {
			return
		}
		// A pending refund is recoverable, but its provider reference is durable progress:
		// persist it so the next attempt resolves instead of re-submitting (ai-review B3).
		if errors.Is(err, psp.ErrRefundPending) && result.ProviderRef != "" && comp.ProviderRef == "" {
			if recErr := s.journal.RecordCompensationProviderRef(r.Context(), in.OrganizerID, key, kind, result.ProviderRef); recErr != nil {
				write(w, 500, map[string]string{"error": "persist compensation reference"})
				return
			}
		}
		write(w, 502, map[string]string{"error": "provider compensation unresolved"})
		return
	}
	if err := result.Validate(); err != nil {
		write(w, 500, map[string]string{"error": "invalid provider result"})
		return
	}
	if result.Outcome != wantOutcome {
		// A structurally valid but unexpected outcome (e.g. Unknown without error) is
		// still not proof the compensation happened: stay bound, stay recoverable.
		write(w, 502, map[string]string{"error": "provider compensation unresolved"})
		return
	}
	// The fourth write sink (TKT-257), and the one with no human in the loop: this path is
	// RECOVERY's, driven by commerce's runner. A refund must return what the durable
	// evidence says was captured, and the fact appended below carries `amount` — so an
	// unchecked disagreement journals a returned figure the provider never returned.
	//
	// Voids are exempt by construction: nothing moved on the ledger, so there is no money
	// for a provider to confirm and Validate refuses a Voided result that carries any.
	if wantOutcome == psp.Refunded && !result.Confirmed.Agrees(amount, currency) {
		write(w, 502, map[string]string{"error": "provider confirmed a different refund amount than requested"})
		return
	}
	factID := compensationFactID(in.OrganizerID, key, factType)
	// OccurredAt is the compensation row's stable bound_at, NEVER the clock: the fact ID is
	// deterministic and the journal's replay dedupe compares the full canonical fact, so a
	// retry across the append/complete crash boundary must rebuild byte-identical content —
	// a fresh timestamp would fail "fact id reused with different content" and wedge the
	// compensation permanently (ai-review B1).
	if _, _, err := s.journal.Append(r.Context(), store.Fact{
		ID: factID, OrganizerID: in.OrganizerID, Type: factType, OccurredAt: comp.BoundAt,
		BuyerID: op.BuyerID, Amount: amount, Currency: currency,
		Payload: map[string]string{"order_id": op.OrderID.String()},
	}); err != nil {
		write(w, 500, map[string]string{"error": "journal append failed"})
		return
	}
	// A refund records the provider's own returned figure; a void records none, because
	// nothing moved on the ledger for a provider to confirm (TKT-257).
	//
	// Keyed on the OUTCOME rather than on `result.Confirmed != nil`. Validate already refuses
	// a Voided result carrying money, so the two are equivalent today — but that makes this
	// site depend on a guard three files away, and CompleteCompensation now refuses a void
	// that arrives with a confirmation. Saying which kind carries money here keeps the two
	// ends of the rule readable together.
	var confirmed store.ConfirmedRefund
	if wantOutcome == psp.Refunded && result.Confirmed != nil {
		confirmed = store.ConfirmedRefund{Amount: result.Confirmed.Amount, Currency: result.Confirmed.Currency}
	}
	if err := s.journal.CompleteCompensation(r.Context(), in.OrganizerID, key, kind, status, result.ProviderRef, factID, confirmed); err != nil {
		write(w, 500, map[string]string{"error": "persist compensation result"})
		return
	}
	write(w, 200, map[string]any{"status": status, "fact_id": factID, "replay": false})
}

func failedRefund422(w http.ResponseWriter, err error) bool {
	var failed *psp.RefundFailedError
	if !errors.As(err, &failed) || len(failed.ProviderRef) <= len("re_") || !strings.HasPrefix(failed.ProviderRef, "re_") {
		return false
	}
	write(w, http.StatusUnprocessableEntity, map[string]string{
		"error": "provider refund failed", "code": "provider_refund_failed", "provider_ref": failed.ProviderRef,
	})
	return true
}
