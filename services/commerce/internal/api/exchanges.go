package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"ticketing/services/commerce/internal/accessadmission"
	"ticketing/services/commerce/internal/exchangeunwind"
	"ticketing/services/commerce/internal/peercred"
	"ticketing/services/commerce/internal/peerevidence"
	"ticketing/services/commerce/internal/refunds"
	commercestore "ticketing/services/commerce/internal/store"

	"ticketing/shared/httpx"
)

// ErrUpgradeNeedsInstrument reports an exchange whose delta the buyer owes, for which no
// payment instrument exists to charge (TKT-301, ADR-069).
//
// This is a PERMANENT refusal, and that is why it is its own error rather than one more
// settlement failure. The upgrade arm used to submit the local simulator's approve token,
// `"fake-ok"`, so the charge succeeded by construction of the fake and no buyer instrument
// was ever collected. Against a real provider that literal is not a token, so upgrades
// would have silently stopped charging anyone the moment one was configured.
//
// Collecting an instrument for an exchange is a product slice this ticket does not build.
// Refusing makes the gap visible and is the reversible choice: an upgrade that cannot be
// charged is not settled, rather than settled against money that never moved.
var ErrUpgradeNeedsInstrument = errors.New("exchange upgrade requires a payment instrument")

// ErrExchangeChargeExpired reports an upgrade whose charge Payments can no longer send (TKT-703). A repeat
// cannot help, and an earlier attempt can have moved money, so the exchange stays unsettled.
var ErrExchangeChargeExpired = errors.New("exchange charge can no longer be sent; manual reconciliation required")

// exchangeChargeRefused is an upgrade whose charge Payments recorded as refused. No money moved, and the exchange keeps its
// basis and its target. The same request with another payment token tries again (ADR-039 §3d).
type exchangeChargeRefused struct{ outcome string }

func (e exchangeChargeRefused) Error() string { return "exchange charge refused: " + e.outcome }

// code is the machine-readable reason, from the ExchangePaymentRefused schema.
func (e exchangeChargeRefused) code() string {
	switch e.outcome {
	case "declined":
		return "payment_declined"
	case "timeout":
		return "payment_timeout"
	default:
		return "payment_token_refused"
	}
}

// Exchanges (TKT-158, ADR-039). Staff-facing and internal, 404 on a bad token like every
// other commerce staff operation.
//
// The ordering below is the whole design. Every refusal that can happen must happen
// BEFORE any money moves, because an exchange — unlike a refund — has no safe partial
// state: a settled delta plus a half-done exchange leaves the buyer holding the wrong
// thing. That is why the seated and sold-out checks precede settlement, and it is the
// point on which this ticket deliberately differs from ADR-038 §9, where refusing a
// buyer's refund to protect a resale was the wrong trade.

type exchangeRequest struct {
	OrganizerID        uuid.UUID `json:"organizer_id"`
	TargetTicketTypeID uuid.UUID `json:"target_ticket_type_id"`
	Actor              string    `json:"actor"`
	Reason             string    `json:"reason"`
	// PaymentToken is the buyer's instrument, required only for an UPGRADE — the one
	// exchange shape where the buyer owes money (TKT-301, ADR-069). Opaque here exactly as
	// on checkout: forwarded verbatim, judged by payments.
	//
	// Absent is the common and correct case: a downgrade refunds against the original
	// charge and an equal exchange moves no money. An upgrade without one is refused, not
	// charged against a literal.
	PaymentToken string `json:"payment_token,omitempty"`
}

// exchangeProblem maps a store error onto a status the contract declares. Separate from
// the handler so the mapping is table-testable without a database, and so an undeclared
// status cannot slip in (ADR-028).
func exchangeProblem(err error) (int, string) {
	switch {
	case errors.Is(err, refunds.ErrProviderRefundFailed):
		return http.StatusUnprocessableEntity, "provider refund failed"
	case errors.Is(err, commercestore.ErrOrderNotExchangeable):
		return http.StatusConflict, "only a completed, unreversed order can be exchanged"
	case errors.Is(err, commercestore.ErrExchangeConflict):
		return http.StatusConflict, "exchange conflicts with an existing request"
	case errors.Is(err, commercestore.ErrExchangeUnwound):
		return http.StatusConflict, "exchange was unwound; a new exchange needs a new Idempotency-Key"
	case errors.Is(err, commercestore.ErrExchangeCurrencyMismatch):
		return http.StatusConflict, "exchange target is priced in a different currency"
	case errors.Is(err, sql.ErrNoRows):
		return http.StatusNotFound, "not found"
	default:
		return http.StatusInternalServerError, "persist exchange"
	}
}

func (s *Server) exchangeOrder(w http.ResponseWriter, r *http.Request) {
	if !httpx.HeaderCredentialMatches(r, httpx.InternalToken, s.token) {
		write(w, http.StatusNotFound, map[string]string{"error": "not found"})
		return
	}
	key := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	if key == "" || len(key) > 200 {
		write(w, 400, map[string]string{"error": "Idempotency-Key required"})
		return
	}
	order, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		write(w, 400, map[string]string{"error": "invalid order"})
		return
	}
	var in exchangeRequest
	if !decode(w, r, &in) {
		return
	}
	if in.OrganizerID == uuid.Nil || in.TargetTicketTypeID == uuid.Nil ||
		strings.TrimSpace(in.Actor) == "" || strings.TrimSpace(in.Reason) == "" {
		write(w, 400, map[string]string{"error": "invalid exchange"})
		return
	}

	// A settled replay answers before any external call. Its result is already durable,
	// so replay must not depend on catalog availability.
	exchangeID := commercestore.ExchangeID(in.OrganizerID, key)
	request := commercestore.ExchangeRequest{
		SourceOrderID: order, OrganizerID: in.OrganizerID, TargetTicketTypeID: in.TargetTicketTypeID,
		IdempotencyKey: key, Actor: in.Actor, Reason: in.Reason,
	}
	existing, found, err := commercestore.LookupExchangeFor(r.Context(), s.db, request)
	if err != nil {
		code, message := exchangeProblem(err)
		if code == http.StatusInternalServerError {
			slog.Default().ErrorContext(r.Context(), "look up exchange", "err", err)
		}
		write(w, code, map[string]string{"error": message})
		return
	}
	if found && existing.Settled {
		s.replaySettledExchange(w, r, existing)
		return
	}

	// AN UNSETTLED REPLAY WITH A PERSISTED BASIS RESUMES FROM IT (TKT-167).
	//
	// This is the window the basis was built for and the one TKT-158 did not use it on: the
	// delta CHARGED and a later step failed, so the buyer is out of pocket and the exchange
	// is unsettled. Falling through to the forward path re-prices through catalog and
	// re-submits the hold before ever loading the basis, and both of those fail in exactly
	// the situations recovery has to survive:
	//
	//   - catalog unreachable  -> 502 at the reprice, and the charged buyer stays stranded;
	//   - the target price moved -> inventory's claim fingerprint covers unit_amount
	//     (services/inventory/internal/store/store.go), so the SAME `exchange-target:` key
	//     with a new price is ErrIdempotency, not a replay.
	//
	// Neither is a real obstacle: nothing about finishing this exchange needs a new price or
	// a new claim. Both were resolved before the money moved and both are on the row.
	//
	// ADR-036 is satisfied, not bypassed. Catalog WAS the single authority for this price;
	// TargetUnitAmount/TargetTotal/TargetPriceSnapshot are that authority's result, persisted
	// at basis time. Re-resolving would not be more faithful to ADR-036 — it would settle
	// money against a price the buyer never agreed to and journal a provenance snapshot
	// describing a resolution that happened after the charge.
	if found && existing.BasisRecorded && !existing.Settled {
		// BindOrderExchange, not LoadExchangeSource, and the difference is the point.
		//
		// The resume needs five fields the exchange row does not carry — SourceReservation,
		// BuyerID, HoldID, SlotID, PaymentSourceKey — and BindOrderExchange's replay branch
		// returns exactly those, from a locked read of the source order, BEFORE it reaches
		// the `status != "completed"` check and the refund exclusion. So an exchange whose
		// source has since become ineligible still resumes, which is the only defensible
		// answer once the provider has moved money: refusing here strands a charge. It
		// binds nothing — the row already exists, so the INSERT is never reached.
		ex, err := commercestore.BindOrderExchange(r.Context(), s.db, request)
		if err != nil {
			code, message := exchangeProblem(err)
			if code == http.StatusInternalServerError {
				slog.Default().ErrorContext(r.Context(), "resume exchange", "exchange_id", existing.ID, "err", err)
			}
			write(w, code, map[string]string{"error": message})
			return
		}
		// Another request settled the exchange after the lookup above, and an abandonment may
		// have finished since (R3-5). The settled replay answers it from Commerce: nothing
		// forward is owed, and a terminal row answers `abandoned`.
		if ex.Settled {
			s.replaySettledExchange(w, r, ex)
			return
		}
		// settling_at is best-effort, so NULL alone does not prove the provider was never
		// called. Re-read admission only when payments proves that no money moved for this
		// basis. Present, Indeterminate, and errors must resume
		// as before because a refusal could strand a charged buyer.
		//
		// An upgrade asks also after an earlier attempt: its charge can have been refused, and the buyer
		// can have used a source ticket since. Money that moves now would buy a switch that Access
		// refuses. An even exchange must not ask, because its evidence is always Absent and an earlier
		// attempt can already have confirmed the target.
		//
		// After the bind, not before it: a downgrade's evidence is keyed on the source
		// order's PaymentSourceKey, which the looked-up row does not carry. Asked with an
		// empty key, payments answers 400, the unwind reads that as Indeterminate, and the
		// re-read could never run for a downgrade.
		if (!existing.Settling || ex.DeltaAmount > 0) && s.moneyEvidence != nil {
			evidence, evidenceErr := s.moneyEvidence.MoneyEvidence(r.Context(), ex)
			if evidenceErr == nil && evidence.NoMoneyMoved() &&
				!s.checkSourceAdmission(w, r, ex.SourceOrderID, ex.OrganizerID, ex.Quantity) {
				return
			}
		}
		s.completeExchangeFromBasis(w, r, ex, true, in.PaymentToken)
		return
	}

	// ELIGIBILITY, and nothing durable yet (ai-review F2). Binding before these checks left
	// a row behind on every refusal — a typo or a sold-out target then made the order
	// permanently unreversible, because the one-per-order index blocked a corrected attempt
	// and the refund path treats any exchange row as a live exchange. No money had moved;
	// the order was simply stuck.
	src, err := commercestore.LoadExchangeSource(r.Context(), s.db, in.OrganizerID, order)
	if err != nil {
		code, message := exchangeProblem(err)
		write(w, code, map[string]string{"error": message})
		return
	}

	// The SOURCE must not be seated: nothing associates an issued ticket with a seat, so
	// an exchange of a seated line cannot say which seat leaves (TKT-164).
	if seated, err := s.claimIsSeated(r, in.OrganizerID, src.HoldID); err != nil {
		write(w, http.StatusBadGateway, map[string]string{"error": "inventory unavailable"})
		return
	} else if seated {
		write(w, http.StatusConflict, map[string]string{"error": "a seated order cannot be exchanged yet (no ticket-to-seat association)"})
		return
	}

	// Admission belongs to access. The switch repeats this check under the source ticket
	// locks to cover a scan that commits after this read.
	if !s.checkSourceAdmission(w, r, order, in.OrganizerID, src.Quantity) {
		return
	}

	// Price the target through catalog's RULE RESOLUTION — never the raw column, never the
	// source's snapshot (ADR-036 §5/§6).
	//
	// The channel is taken from the source ONLY when the source had a reseller
	// (TKT-248, ai-review pass 2 [medium]). The reseller is the authority, exactly
	// as it is for the inventory forward below, and for a sharper reason here: this
	// prices a DIFFERENT ticket type (TargetTicketTypeID comes from the request)
	// against CURRENT rules. A pre-ADR-060 public row carries whatever channel an
	// unauthenticated caller once put in its body, so honouring it would let that
	// long-past choice pick the price basis for a brand-new sale — including rules
	// written after the original purchase. "Its own purchase was already priced that
	// way" does not justify the target's price, and keeping the stored attribution
	// does not require pricing on it: the row keeps its channel_code, this
	// resolution just stops trusting it.
	//
	// A source with no reseller therefore reprices PUBLICLY, which is what its
	// original hold already was.
	resolution, err := s.repriceExchangeTarget(r, in.TargetTicketTypeID, in.OrganizerID, src)
	if err != nil {
		if errors.Is(err, errResolveUnavailable) {
			write(w, http.StatusBadGateway, map[string]string{"error": "catalog unavailable"})
			return
		}
		write(w, 500, map[string]string{"error": "price resolution unusable"})
		return
	}
	targetTotal := resolution.total(src.Quantity)
	if resolution.ResolvedPrice.Currency != src.Currency {
		// SHADOWED TODAY, and kept deliberately (TKT-304). `resolution` has already been
		// through validate(), which refuses any resolved price that is not EUR
		// (catalog_pricing.go, "commerce sells in EUR only"), and every reservation's
		// currency is written from a validated resolution — so both sides are EUR by
		// construction and this comparison cannot currently be true. It is not dead code:
		// EUR-only is commerce's own limitation, tracked for removal by TKT-10, and this
		// is what stops an exchange from crossing currencies the day it lifts. Deleting a
		// money-path guard because another file's temporary limitation shadows it is how
		// the gap reopens unnoticed. TestAnExchangeRefusesATargetPricedInAnotherCurrency
		// exercises it by seeding the SOURCE in another currency — the one side validate()
		// does not police, and the state TKT-10 will make reachable through catalog.
		//
		// Through exchangeProblem rather than an inline literal, so
		// ErrExchangeCurrencyMismatch keeps a producer: TKT-304 deleted
		// store.ValidateExchangeTarget, which was the only other code that returned it,
		// and without this the mapping above would be unreachable while its table test
		// went on asserting a status nothing could produce.
		code, message := exchangeProblem(commercestore.ErrExchangeCurrencyMismatch)
		write(w, code, map[string]string{"error": message})
		return
	}
	// An upgrade with no instrument is refused HERE, where the delta first becomes known
	// and nothing durable exists yet (TKT-301, ADR-069) — the same principle the comment
	// below states for the target hold. The settlement arm refuses too, and that one is the
	// backstop rather than the primary: reaching it means the hold has been taken and
	// finalized, the exchange row bound, the basis recorded and `settling_at` set, so the
	// source order is blocked from another exchange or refund by a request that was always
	// going to be refused. A refusal that wedges the thing it refuses is not a refusal.
	//
	// This is the ONE refusal in this handler that can be decided from the request alone,
	// which is why it can come this early; every other one needs the target resolved.
	if commercestore.ExchangeDelta(src.Total, targetTotal) > 0 && strings.TrimSpace(in.PaymentToken) == "" {
		write(w, http.StatusConflict, map[string]string{"error": ErrUpgradeNeedsInstrument.Error()})
		return
	}

	// THE TARGET HOLD, still before anything durable (ai-review pass 2, P2-1). Taking it
	// after the bind meant a sold-out target left an exchange row behind and locked the
	// order exactly as a typo did. A hold that is never used simply expires; a durable row
	// does not.
	hold, err := s.holdExchangeTarget(r, exchangeID, in.OrganizerID, in.TargetTicketTypeID, src.Quantity, resolution, src)
	if err != nil {
		write(w, http.StatusConflict, map[string]string{"error": "exchange target is unavailable"})
		return
	}

	ex, err := commercestore.BindOrderExchange(r.Context(), s.db, request)
	if err != nil {
		// Release the hold THIS request took — but only when it is certainly ours
		// (ai-review pass 4). The hold is keyed on the exchange IDENTITY, and two
		// concurrent requests sharing an idempotency key and target share that identity,
		// so they share the hold. On ErrExchangeConflict the other request is the owner
		// and is about to finalize this very claim; releasing it would make the WINNER
		// fail, leaving a durable exchange bound to a released claim. Every other bind
		// error means no exchange under this identity bound at all, so the hold is ours.
		if shouldReleaseHoldOnBindError(err) {
			s.releaseExchangeHold(r, in.OrganizerID, hold)
		}
		code, message := exchangeProblem(err)
		if code == http.StatusInternalServerError {
			slog.Default().ErrorContext(r.Context(), "bind order exchange", "err", err)
		}
		write(w, code, map[string]string{"error": message})
		return
	}
	// A request with the same key bound and settled the exchange while this one held its
	// target, and an abandonment may have finished since (R4-1). Commerce has the answer, so
	// no forward step runs. The hold stays: it shares the exchange identity with the winner's.
	if ex.Settled {
		s.replaySettledExchange(w, r, ex)
		return
	}
	ex.BuyerID, ex.HoldID, ex.PaymentSourceKey = src.BuyerID, src.HoldID, src.PaymentSourceKey

	// THE BASIS, before any money (ai-review F3), and complete: hold, reservation, total,
	// signed delta, AND the unit price, slot and provenance snapshot. The replacement is
	// written from these, so a price change between the basis and the replacement cannot
	// produce a reservation whose total disagrees with quantity × unit, or whose
	// provenance describes a different basis from the money that moved (pass 2, P2-3).
	if !ex.BasisRecorded {
		basis := commercestore.ExchangeBasis{
			TargetHoldID:             hold,
			ReplacementReservationID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("exchange-reservation:"+ex.ID.String())),
			TargetSlotID:             resolution.PerformanceID,
			TargetTotal:              targetTotal,
			DeltaAmount:              commercestore.ExchangeDelta(ex.SourceTotal, targetTotal),
			TargetUnitAmount:         resolution.ResolvedPrice.Amount,
			PriceSnapshot:            []byte(resolution.raw),
		}
		// Record-or-LOAD (TKT-167). A losing writer used to be told only that it lost and
		// answered 409; now it receives the basis that actually persisted and continues on
		// THAT. `persisted` is the row's, whoever wrote it — which is the whole invariant:
		// the money's basis is the one in the database, never the one in this request's
		// hand, and the two can differ by a whole price change.
		persisted, _, err := commercestore.RecordExchangeBasis(r.Context(), s.db, ex.OrganizerID, ex.ID, basis)
		if err != nil {
			slog.Default().ErrorContext(r.Context(), "record exchange basis", "err", err)
			write(w, 500, map[string]string{"error": "persist exchange"})
			return
		}
		ex.TargetHoldID, ex.ReplacementReservationID = persisted.TargetHoldID, persisted.ReplacementReservationID
		ex.TargetSlotID, ex.TargetUnitAmount, ex.TargetPriceSnapshot = persisted.TargetSlotID, persisted.TargetUnitAmount, persisted.PriceSnapshot
		ex.TargetTotal, ex.DeltaAmount, ex.BasisRecorded = persisted.TargetTotal, persisted.DeltaAmount, true
	}

	s.completeExchangeFromBasis(w, r, ex, false, in.PaymentToken)
}

// checkSourceAdmission reads access's scoped ticket set and refuses unusable or admitted
// sources. A 200 with no tickets means issuance has not caught up; a 404 means access did
// not authenticate this internal request or otherwise failed to serve the dependency.
//
// The read and its strict decoder are accessadmission.Read, which the settled-exchange
// abandonment and the replacement refund dispatch guard share (TKT-498). The rule and the
// status mapping below are this check's own.
func (s *Server) checkSourceAdmission(w http.ResponseWriter, r *http.Request, order, organizer uuid.UUID, quantity int32) bool {
	admission, err := accessadmission.Read(r.Context(), s.accessAdmission, s.accessURL, order, organizer)
	if err != nil {
		write(w, http.StatusBadGateway, map[string]string{"error": "access admission unavailable"})
		return false
	}
	if admission.IssuedCount == 0 || admission.IssuedCount != quantity {
		write(w, http.StatusServiceUnavailable, map[string]string{"error": "source tickets are not issued yet"})
		return false
	}
	if admission.Admitted {
		write(w, http.StatusConflict, map[string]string{
			"error": "source order tickets have already been admitted",
			"code":  "source_tickets_already_admitted",
		})
		return false
	}
	return true
}

// completeExchangeFromBasis is everything after the basis is durable: the representability
// check, finalize, the single provider movement, confirm, both gross facts, the replacement,
// and settlement.
//
// It is one function called from two places — the forward path and TKT-167's resume — on
// purpose. Two copies of a money sequence acquire different retry semantics the first time
// one of them is edited, and the whole premise of the resume is that the second pass through
// these steps behaves exactly like the first. Every step here is already idempotent under
// the exchange identity, which is what makes calling it twice safe:
//
//   - finalize/confirm: inventory answers a transition to a state the claim already holds
//     as satisfied rather than as a conflict;
//   - the delta: keyed by the exchange and, for a charge, by its attempt, so payments converges
//     a repeat onto the one provider operation — and delta 0 calls nobody at all;
//   - the facts: deterministic ids + ON CONFLICT DO NOTHING, occurred_at from the row's
//     stored created_at rather than the clock (ADR-037 §5), so a replay rebuilds
//     byte-identical content;
//   - the replacement: deterministic ids + ON CONFLICT(id) DO NOTHING;
//   - settlement: guarded on settled_at IS NULL.
//
// `ex` must carry the persisted basis AND the source fields the exchange row does not hold
// (SourceReservation, BuyerID, HoldID, PaymentSourceKey) — both callers fill them before
// calling, from LoadExchangeSource and BindOrderExchange respectively.
//
// `replay` is what the caller knows and this function cannot infer: the forward path is
// driving these steps for the first time, the resume is driving them again. The row looks
// identical from here either way, which is exactly why it is a parameter rather than a
// derivation — a resume reporting `replay: false` would tell an operator reconciling a
// charged-but-unsettled exchange that they were looking at a fresh one.
// paymentToken is the buyer's instrument for an upgrade, carried in from the request. It
// travels as an argument rather than on the exchange row because it is a per-REQUEST
// credential, not durable exchange state: a resume must re-supply it, exactly as the
// original request did, and persisting a payment instrument alongside an exchange would be
// storing a credential this ticket has no mandate to store.
func (s *Server) completeExchangeFromBasis(w http.ResponseWriter, r *http.Request, ex commercestore.Exchange, replay bool, paymentToken string) {
	// Prove the whole exchange is REPRESENTABLE before ANYTHING becomes hard to
	// undo (ai-review passes 3 and 4). The carried fee is added to the target to
	// produce the replacement's gross, and an unrepresentable sum has no good
	// resting place later: after settlement the delta is charged and the fact
	// cannot be journalled, and after FINALIZE the claim is out of the expiry
	// predicate — so a permanently-refusing exchange would withhold that capacity
	// forever while every retry hit the same arithmetic. Refusing here costs a
	// 409 and nothing else.
	if _, err := replacementGross(ex, ex.TargetTotal); err != nil {
		write(w, http.StatusConflict, map[string]string{"error": "exchange total out of range"})
		return
	}

	// FINALIZE before the money and CONFIRM after — the sequence checkout uses, and the
	// steps the plan listed that the first implementation dropped (ai-review F1). Finalize
	// also takes the claim out of the expiry predicate, which only fires on `held`, so the
	// target cannot lapse between settlement and confirmation.
	if err := s.transitionExchangeHold(r, ex, "finalize"); err != nil {
		write(w, http.StatusConflict, map[string]string{"error": "exchange target is unavailable"})
		return
	}
	// The target is secured and the provider is next, which is the exact moment this
	// exchange stops being unwindable (TKT-255, ADR-067 §5). An operator's unwind takes the
	// SOURCE ORDER's lock, but this request released that lock when its bind committed — so
	// without a durable marker the unwind cannot see that money is about to move here, and
	// could delete the binding out from under the charge below.
	//
	// TWO OUTCOMES, and only one of them is best-effort (ai-review pass 3 [high]).
	//
	// An ordinary failure to mark — the UPDATE erroring — must not fail an exchange that is
	// otherwise fine. The marker protects against a concurrent operator command, not against
	// losing money, and refusing the buyer to protect a race that needs a human on a CLI at
	// this instant is the wrong trade. Logged, because a persistent failure means the
	// protection is off.
	//
	// ErrExchangeUnwound is NOT that. It means the row is already GONE — an operator unwound
	// this exchange while this request sat between finalize and the provider — and
	// continuing would charge the buyer against a binding that no longer exists, with no
	// exchange row, no replacement order and no `order.exchanged` event to record what the
	// money was for. That is the precise outcome this whole mechanism exists to prevent, so
	// it is a HARD STOP before the provider rather than a log line.
	//
	// 409, and this request does not release the target claim: the unwind does that itself, after
	// it removed the exchange (ADR-067 §7).
	if err := commercestore.MarkExchangeSettling(r.Context(), s.db, ex.OrganizerID, ex.ID); err != nil {
		if errors.Is(err, commercestore.ErrExchangeUnwound) {
			slog.Default().WarnContext(r.Context(), "exchange unwound while settling",
				"exchange_id", ex.ID)
			write(w, http.StatusConflict, map[string]string{"error": "exchange was unwound"})
			return
		}
		slog.Default().ErrorContext(r.Context(), "mark exchange settling",
			"exchange_id", ex.ID, "err", err)
	}
	if err := s.settleExchangeDelta(r, ex, ex.DeltaAmount, paymentToken); err != nil {
		// By TYPE, not by position. A permanent refusal and a transient provider failure
		// reach this line identically, and answering both 502 tells a caller to retry
		// something that can never succeed; answering both 409 hides a real outage behind
		// a permanent-refusal signal.
		if errors.Is(err, ErrUpgradeNeedsInstrument) {
			write(w, http.StatusConflict, map[string]string{"error": ErrUpgradeNeedsInstrument.Error()})
			return
		}
		var refused exchangeChargeRefused
		if errors.As(err, &refused) {
			write(w, http.StatusPaymentRequired, map[string]string{"error": "the exchange payment was refused; no money moved", "code": refused.code()})
			return
		}
		if errors.Is(err, commercestore.ErrExchangeUnwound) {
			write(w, http.StatusConflict, map[string]string{"error": "exchange was unwound"})
			return
		}
		if errors.Is(err, ErrExchangeChargeExpired) {
			write(w, http.StatusConflict, map[string]string{"error": ErrExchangeChargeExpired.Error()})
			return
		}
		if errors.Is(err, refunds.ErrProviderRefundFailed) {
			write(w, http.StatusUnprocessableEntity, map[string]string{"error": "provider refund failed", "code": "provider_refund_failed"})
			return
		}
		write(w, http.StatusBadGateway, map[string]string{"error": "exchange settlement unresolved"})
		return
	}
	if err := s.transitionExchangeHold(r, ex, "confirm"); err != nil {
		// Money moved, capacity did not confirm. The basis is durable and the claim is
		// finalizing (so it cannot expire), which is what makes the retry able to finish
		// against the same numbers rather than re-deriving them.
		write(w, http.StatusAccepted, map[string]any{"exchange_id": ex.ID, "status": "confirmation_pending"})
		return
	}

	// Both GROSS legs, whichever way the delta went (ADR-003, ADR-039 §1).
	if err := s.exchangeFacts(r, ex, ex.TargetTotal); err != nil {
		write(w, 503, map[string]string{"error": "journal unavailable"})
		return
	}
	replacement, err := s.persistExchangeReplacement(r, ex)
	if err != nil {
		slog.Default().ErrorContext(r.Context(), "persist exchange replacement", "err", err)
		write(w, 500, map[string]string{"error": "persist exchange"})
		return
	}
	err = commercestore.CompleteExchangeSettlement(r.Context(), s.db, ex.OrganizerID, ex.ID, replacement)
	ex.ReplacementOrderID, ex.Settled = replacement, true
	if errors.Is(err, commercestore.ErrExchangeAbandoned) {
		// Another request settled the exchange and its abandonment finished while this one ran
		// its forward steps (R3-5). The locked read refused the settlement and the outbox write,
		// so this answer is the terminal replay, not a failure.
		ex.Abandoned = true
		writeExchange(w, ex, true)
		return
	}
	if err != nil {
		slog.Default().ErrorContext(r.Context(), "complete exchange settlement", "err", err)
		write(w, 500, map[string]string{"error": "persist exchange"})
		return
	}
	writeExchange(w, ex, replay)
}

// replaySettledExchange answers a replay of a settled exchange from Commerce, with no dependency
// call. Both settlement entry paths use it: the lookup that finds a settled row, and the basis
// resume whose bind reloads one (R3-5).
//
// Settlement is re-driven, which is idempotent. It is normally a locked read, and it also repairs
// a settled row whose outbox obligation is absent without relying on rollout history to make that
// state impossible. Under the same row lock that the abandonment's terminal write takes, it
// refuses a terminal row (TKT-498, RA2-2): the switch will never happen, so no switch obligation
// is repaired, and the replay answers `abandoned` with the original values. That lock decides,
// whether the abandonment finished before or after this request read the row.
func (s *Server) replaySettledExchange(w http.ResponseWriter, r *http.Request, ex commercestore.Exchange) {
	err := commercestore.CompleteExchangeSettlement(r.Context(), s.db, ex.OrganizerID, ex.ID, ex.ReplacementOrderID)
	if errors.Is(err, commercestore.ErrExchangeAbandoned) {
		ex.Abandoned = true
		writeExchange(w, ex, true)
		return
	}
	if err != nil {
		slog.Default().ErrorContext(r.Context(), "repair settled exchange on replay", "exchange_id", ex.ID, "err", err)
		write(w, 500, map[string]string{"error": "persist exchange"})
		return
	}
	writeExchange(w, ex, true)
}

// shouldReleaseHoldOnBindError decides whether the hold this request took belongs to it.
//
// ErrExchangeConflict is the one case where it does not: the same exchange identity is
// already bound by another request, which therefore shares this hold and is about to
// finalize it. Releasing then breaks the winner rather than tidying after the loser.
func shouldReleaseHoldOnBindError(err error) bool {
	return !errors.Is(err, commercestore.ErrExchangeConflict)
}

// releaseExchangeHold returns a hold this request created and will not use. Best-effort:
// an unreleased hold expires on its own, so a failure here costs a TTL of capacity rather
// than correctness — which is why it must not turn a refusal into a 500.
//
// It runs on a DETACHED context (ai-review pass 4). The commonest reason a bind fails is
// the client giving up, and r.Context() is already cancelled by then — so cleanup keyed to
// it cannot run at exactly the moment it is most needed, during the contention that made
// the client give up. Bounded, because best-effort work must not outlive its usefulness.
func (s *Server) releaseExchangeHold(r *http.Request, org, hold uuid.UUID) {
	if hold == uuid.Nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 5*time.Second)
	defer cancel()
	code, _, err := s.call(ctx, http.MethodPost,
		fmt.Sprintf("%s/internal/holds/%s/release?organizer_id=%s", s.inventoryURL, hold, org), "", nil, peercred.Internal)
	if err != nil || code != http.StatusOK {
		slog.Default().WarnContext(ctx, "exchange target hold not released; it will expire",
			"hold_id", hold, "status", code, "err", err)
	}
}

// transitionExchangeHold drives the target claim through the same finalize/confirm steps
// checkout uses. Idempotent on inventory's side: a replayed transition to a state the
// claim already holds is satisfied, not a conflict.
func (s *Server) transitionExchangeHold(r *http.Request, ex commercestore.Exchange, step string) error {
	code, _, err := s.call(r.Context(), http.MethodPost,
		fmt.Sprintf("%s/internal/holds/%s/%s?organizer_id=%s", s.inventoryURL, ex.TargetHoldID, step, ex.OrganizerID), "", nil, peercred.Internal)
	if err != nil || code != http.StatusOK {
		return fmt.Errorf("target hold %s: status %d: %w", step, code, err)
	}
	return nil
}

// writeExchange reports the exchange, including what has NOT happened yet. `switch_pending`
// is a real state and the response says so: the delta is settled and the replacement is
// confirmed, and the buyer still holds valid old tickets until TKT-166 switches them.
func writeExchange(w http.ResponseWriter, ex commercestore.Exchange, replay bool) {
	// Three states, not two (ai-review pass 3). `completed` used to mean only that the
	// tickets had switched, which reported an exchange as done while the old capacity was
	// still withheld — hiding the very substate migration 0011 exists to expose.
	status := "switch_pending"
	switch {
	case ex.Abandoned:
		// Terminal (TKT-498): the money and target were settled by the abandonment instead.
		status = "abandoned"
	case ex.TicketsExchanged && ex.CapacityReturned:
		status = "completed"
	case ex.TicketsExchanged:
		status = "capacity_pending"
	}
	write(w, 200, map[string]any{
		"exchange_id": ex.ID, "source_order_id": ex.SourceOrderID,
		"replacement_order_id": ex.ReplacementOrderID, "quantity": ex.Quantity,
		"source_total": ex.SourceTotal, "target_total": ex.TargetTotal,
		"delta_amount": ex.DeltaAmount, "currency": ex.Currency,
		"status": status, "tickets_exchanged": ex.TicketsExchanged,
		"capacity_returned": ex.CapacityReturned, "replay": replay,
	})
}

// claimIsSeated asks inventory whether the source claim holds seats. Seatedness is a
// property of the claim, and inventory is the only service that knows it.
func (s *Server) claimIsSeated(r *http.Request, org, hold uuid.UUID) (bool, error) {
	code, body, err := s.call(r.Context(), http.MethodGet,
		fmt.Sprintf("%s/internal/holds/%s/seating?organizer_id=%s", s.inventoryURL, hold, org), "", nil, peercred.Internal)
	if err != nil || code != http.StatusOK {
		return false, fmt.Errorf("inventory seating lookup: status %d: %w", code, err)
	}
	var out struct {
		Seated bool `json:"seated"`
	}
	if json.Unmarshal(body, &out) != nil {
		return false, errors.New("invalid inventory seating response")
	}
	return out.Seated, nil
}

func (s *Server) holdExchangeTarget(r *http.Request, exchangeID, org, ticketType uuid.UUID, quantity int32, res priceResolution, src commercestore.ExchangeSource) (uuid.UUID, error) {
	body := map[string]any{
		"organizer_id": org, "slot_id": res.PerformanceID,
		"ticket_type_id": ticketType, "quantity": quantity,
		"unit_amount": res.ResolvedPrice.Amount, "currency": res.ResolvedPrice.Currency,
	}
	// The target hold consumes the SOURCE's channel and presents its reseller
	// (TKT-246). The second of the two sibling paths TKT-240 missed.
	//
	// Before this, the exchange target sent no channel at all while the target was
	// REPRICED on the source's channel (TKT-237) -- so a channelled exchange took
	// that channel's prices out of PUBLIC stock, and the channel's own allocation
	// never moved. The two facts have to travel together or the money and the
	// inventory describe different sales.
	//
	// Both come from the PERSISTED source reservation, not from a request or a
	// session: an exchange is a staff or buyer action on an existing order, and the
	// reseller that sold it is a historical fact of that row. That also makes the
	// hold's authorization reproducible on a retry, which a caller-supplied identity
	// would not be.
	// BOTH or NEITHER, gated on the RESELLER (ai-review [high] F2).
	//
	// Forwarding the channel whenever the source had one re-opens the bypass this
	// ticket exists to close, one step removed in time. Until TKT-248, a PUBLIC
	// reserve persisted whatever channel_code its unauthenticated body named -- used
	// for fee resolution and reporting, with only the inventory forward withheld. So
	// a public buyer could name a reseller's channel, and a later exchange of that
	// order would present the channel to inventory with no reseller identity,
	// consuming an unbound allocation nobody authorized them to touch. Every
	// allocation is unbound today, so it was reachable on day one.
	//
	// TKT-248 / ADR-060 removed that field, so no NEW public reservation can carry a
	// channel. Rows written before it still can, which is exactly why this gate
	// stays: it is now belt-and-braces for new rows and load-bearing for historical
	// ones.
	//
	// The reseller is the authority, not the channel: a source with no reseller was
	// never an authorized channelled sale, whatever its channel_code says. Gating on
	// src.ResellerID means the exchange inherits authorization only where
	// authorization actually existed, and a public source's target stays public --
	// which is exactly what its ORIGINAL hold did.
	if src.ResellerID != nil && src.ChannelCode != nil {
		body["channel"] = *src.ChannelCode
		body["reseller_id"] = *src.ResellerID
	}
	// Keyed on the EXCHANGE identity, which is derivable from (organizer, idempotency key)
	// before the exchange row exists — that is what lets the hold precede the bind (P2-1)
	// without two different exchanges sharing a hold. Keying it on organizer+ticket type
	// did exactly that: a second exchange onto the same type replayed the first one's hold
	// and then collided persisting its replacement.
	// Through holdEndpoint like the other two GA paths (ai-review pass 4). A
	// reseller-bearing body must go to /internal/holds with the service token: the
	// public HoldCreate schema now REFUSES reseller_id as an additional property, so
	// posting it here failed the validator before reaching the store — and had it got
	// through, the public handler passes uuid.Nil and a bound allocation would have
	// refused it anyway.
	//
	// This is the THIRD time this ticket left the exchange target behind, which is what
	// the comment above holdEndpoint is about: the fix belongs in the shared helper, and
	// every caller has to use it rather than spelling the URL out.
	targetURL, targetKind := holdEndpoint(s.inventoryURL, body)
	code, out, err := s.call(r.Context(), http.MethodPost, targetURL,
		"exchange-target:"+exchangeID.String(), body, targetKind)
	if err != nil || (code != 200 && code != 201) {
		return uuid.Nil, fmt.Errorf("target hold: status %d: %w", code, err)
	}
	var hold struct {
		ID uuid.UUID `json:"hold_id"`
	}
	if json.Unmarshal(out, &hold) != nil || hold.ID == uuid.Nil {
		return uuid.Nil, errors.New("invalid inventory hold response")
	}
	return hold.ID, nil
}

// settleExchangeDelta moves exactly the difference, once. Upgrade charges it, downgrade
// refunds it through the partial-refund leg against the ORIGINAL charge, and an equal
// exchange calls nobody.
func (s *Server) settleExchangeDelta(r *http.Request, ex commercestore.Exchange, delta int64, paymentToken string) error {
	switch {
	case delta == 0:
		return nil
	case delta > 0:
		// The delta charge settles FEE-FREE, and that follows from a decision this
		// epic already took rather than from convenience: TKT-215 made the fee
		// travel WITH the order on an exchange, so no fee money moves here — the
		// delta is a pure price difference and the organizer is owed all of it.
		//
		// A settlement plan is required because payments refuses a captured fact
		// with no attribution (ADR-048); "no fees" is an attribution, not an
		// absence of one.
		// An upgrade is the one exchange shape the buyer owes money on, so it is the one
		// that needs an instrument. Without one there is nothing to charge, and this arm
		// used to supply the local simulator's approve token as a literal — so no buyer
		// instrument was ever collected and the charge succeeded only because the fake
		// accepts what it is handed. Against a real provider that literal is not a token
		// and upgrades would silently stop charging anyone.
		//
		// Refused rather than invented, at the point the instrument is needed.
		if strings.TrimSpace(paymentToken) == "" {
			return fmt.Errorf("%w (exchange %s, delta %d %s)",
				ErrUpgradeNeedsInstrument, ex.ID, delta, ex.Currency)
		}
		return s.chargeExchangeDelta(r.Context(), ex, delta, paymentToken)
	default:
		code, body, err := s.call(r.Context(), http.MethodPost, s.paymentsURL+"/internal/psp/partial-refund", "",
			map[string]any{
				"organizer_id": ex.OrganizerID, "idempotency_key": ex.PaymentSourceKey,
				"refund_key": "exchange-refund:" + ex.ID.String(), "amount": -delta, "currency": ex.Currency,
			}, peercred.Payments)
		if err == nil {
			if terminal := providerRefundFailure(code, body); terminal != nil {
				return terminal
			}
		}
		if err != nil || code != http.StatusOK {
			return fmt.Errorf("exchange refund leg: status %d: %w", code, err)
		}
		return nil
	}
}

// chargeExchangeDelta charges the difference of an upgrade under the key of the current attempt.
//
// A refusal ends that key for good, so it starts the next attempt and the next request can bring another card. Money can
// move only once: the next key is used only after Payments recorded a final refusal of the previous one, and all requests
// for one attempt share one key.
func (s *Server) chargeExchangeDelta(ctx context.Context, ex commercestore.Exchange, delta int64, paymentToken string) error {
	for retried := false; ; retried = true {
		code, body, err := s.call(ctx, http.MethodPost, s.paymentsURL+"/internal/charges",
			exchangeunwind.ChargeKey(ex.ID, ex.ChargeAttempt), map[string]any{
				"order_id": ex.SourceOrderID, "organizer_id": ex.OrganizerID, "buyer_id": ex.BuyerID,
				"amount": delta, "currency": ex.Currency, "payment_token": paymentToken,
				"settlement": map[string]any{
					"face_value": delta, "passed_on": 0, "absorbed": 0,
					"total_amount": delta, "currency": ex.Currency, "fees": []any{},
				},
			}, peercred.Payments)
		if err != nil {
			return fmt.Errorf("exchange charge: status %d: %w", code, err)
		}
		if code == http.StatusOK && peerevidence.IsChargeCapture(body) {
			return nil
		}
		if code == http.StatusConflict && peerevidence.IsChargeWindowExpired(body) {
			return ErrExchangeChargeExpired
		}
		if outcome := peerevidence.RefusedCharge(code, body); outcome != "" {
			// Best effort: when this write fails, the next request finds the refusal below.
			if _, err := commercestore.AdvanceExchangeCharge(ctx, s.db, ex.OrganizerID, ex.ID, ex.ChargeAttempt); err != nil {
				slog.Default().WarnContext(ctx, "start the next exchange charge attempt", "exchange_id", ex.ID, "err", err)
			}
			return exchangeChargeRefused{outcome}
		}
		// ex.ChargeAttempt is always the attempt that this pass charged, so the evidence is about that key and not
		// about an earlier one. An old refusal must not start an attempt after a key that captured.
		//
		// Payments answers 409 when this key belongs to another card. If that card was refused, an earlier request
		// stopped before it started the next attempt, or another request has started it since.
		if code != http.StatusConflict || retried || s.moneyEvidence == nil {
			return fmt.Errorf("exchange charge: status %d without a capture", code)
		}
		evidence, err := s.moneyEvidence.MoneyEvidence(ctx, ex)
		if err != nil {
			return fmt.Errorf("exchange charge: status %d without a capture: %w", code, err)
		}
		if evidence != exchangeunwind.Refused {
			return fmt.Errorf("exchange charge: status %d without a capture (evidence %s)", code, evidence)
		}
		if ex.ChargeAttempt, err = commercestore.AdvanceExchangeCharge(ctx, s.db, ex.OrganizerID, ex.ID, ex.ChargeAttempt); err != nil {
			return err
		}
	}
}

func providerRefundFailure(status int, body []byte) error {
	if status != http.StatusUnprocessableEntity {
		return nil
	}
	var failed struct {
		Code        string `json:"code"`
		ProviderRef string `json:"provider_ref"`
	}
	if json.Unmarshal(body, &failed) != nil || failed.Code != "provider_refund_failed" ||
		!strings.HasPrefix(failed.ProviderRef, "re_") || len(failed.ProviderRef) <= len("re_") {
		return nil
	}
	return fmt.Errorf("%w: %s", refunds.ErrProviderRefundFailed, failed.ProviderRef)
}

// exchangeFacts journals both GROSS legs. Deterministic ids and the exchange row's stable
// created_at, never the clock — the journal compares the whole canonical fact on replay.
// exchangeFactLeg is one money fact an exchange publishes.
type exchangeFactLeg struct {
	id     uuid.UUID
	typ    string
	amount int64
}

// exchangeFactLegs decides WHICH amount each leg carries, and is a named
// function so that decision is testable without a database (ai-review pass 2).
//
// The reversal leg carries the GROSS — what was actually captured — while the
// exchange DELTA is computed from face values. Repointing the delta at the face
// value was correct and silently made this fact wrong: a fee-carrying order
// reversed the face value against a gross capture, and the payments journal
// stopped agreeing with the original charge. The delta is a price comparison;
// the reversal is a money movement. They need different numbers.
// replacementGross is what the buyer has paid for the order they end up holding:
// the new face value plus the fee carried over from the old one.
//
// It returns an error rather than wrapping, and that is not defensive
// decoration — the first version added the two unchecked, and with a source
// gross near int64's ceiling the sum wrapped NEGATIVE. Worse, the balance test
// accepted it, because `sold - reversed` wraps back to the right answer: two
// wrapped numbers whose difference is correct. Go's arithmetic is consistent
// even when it is nonsense.
//
// The check must run BEFORE the provider moves money. After settlement there is
// no good answer left: the delta has been charged, and commerce would be trying
// to journal a fact it cannot represent.
func replacementGross(ex commercestore.Exchange, targetTotal int64) (int64, error) {
	retained, err := checkedSub(ex.SourceGrossTotal, ex.SourceTotal)
	if err != nil {
		return 0, err
	}
	return checkedAdd(targetTotal, retained)
}

func exchangeFactLegs(ex commercestore.Exchange, targetTotal int64) ([]exchangeFactLeg, error) {
	// The retained fee travels with the order. targetTotal is a rule-resolved
	// price carrying no fee, so selling it bare against a GROSS reversal records
	// a refund the provider never made:
	//
	//	face 9100, gross 9400, target 9100  ->  provider delta 0
	//	reversed 9400, sold 9100            ->  journal net -300
	//
	// Carrying the fee is also the only reading that needs no money to move, and
	// this ticket deliberately does not decide fee-on-exchange policy — that is
	// the product question carved out of TKT-6. Carrying preserves the status quo:
	// the buyer paid 9400, still holds a ticket, and nothing is refunded or
	// recharged.
	sold, err := replacementGross(ex, targetTotal)
	if err != nil {
		return nil, err
	}
	return []exchangeFactLeg{
		{commercestore.ExchangeReversedFactID(ex.ID), "order.exchange.reversed", ex.SourceGrossTotal},
		{commercestore.ExchangeSoldFactID(ex.ID), "order.exchange.sold", sold},
	}, nil
}

func (s *Server) exchangeFacts(r *http.Request, ex commercestore.Exchange, targetTotal int64) error {
	occurred := ex.CreatedAt.UTC()
	legs, err := exchangeFactLegs(ex, targetTotal)
	if err != nil {
		return err
	}
	for _, leg := range legs {
		if _, err := s.db.ExecContext(r.Context(), `
			INSERT INTO order_facts(fact_id,order_id,organizer_id,buyer_id,fact_type,amount,currency,occurred_at)
			VALUES($1,$2,$3,$4,$5,$6,$7,$8) ON CONFLICT DO NOTHING`,
			leg.id, ex.SourceOrderID, ex.OrganizerID, ex.BuyerID, leg.typ, leg.amount, ex.Currency, occurred); err != nil {
			return err
		}
		code, _, err := s.call(r.Context(), http.MethodPost, s.paymentsURL+"/internal/facts", "", map[string]any{
			"fact_id": leg.id, "organizer_id": ex.OrganizerID, "fact_type": leg.typ,
			"buyer_id": ex.BuyerID, "amount": leg.amount, "currency": ex.Currency,
			"occurred_at": occurred.Format(time.RFC3339Nano),
			"payload":     map[string]string{"order_id": ex.SourceOrderID.String()},
		}, peercred.Payments)
		if err != nil || code != 200 {
			return errors.New("journal unavailable")
		}
	}
	return nil
}

// persistExchangeReplacement writes the replacement reservation and order. It deliberately
// does NOT owe an `order.completed` event: that would make access issue the new tickets
// while the old ones still admit — a both-admit window, which is exactly what the chosen
// failure mode forbids. TKT-166 publishes the exchange event that switches them atomically.
// persistExchangeReplacement writes the replacement from the PERSISTED basis only — never
// from a freshly resolved price (ai-review pass 2, P2-3). Mixing a stored total with a
// fresh unit amount is how a reservation ends up claiming a total that is not its quantity
// times its unit price, with provenance describing a basis the money never used.
//
// It deliberately does NOT owe an `order.completed` event: that would make access issue the
// new tickets while the old ones still admit — the both-admit window ADR-039 §3 rejects.
// TKT-166 publishes the exchange event that switches them atomically.
func (s *Server) persistExchangeReplacement(r *http.Request, ex commercestore.Exchange) (uuid.UUID, error) {
	// The replacement must record what the buyer actually paid for it, or
	// commerce and the payments journal disagree about the same sale
	// (ai-review pass 3). Storing the bare target as both total and face made the
	// carried fee vanish from the order the buyer now holds — and a SECOND
	// exchange of that order would then reverse a gross that had silently lost
	// the fee.
	gross, err := replacementGross(ex, ex.TargetTotal)
	if err != nil {
		return uuid.Nil, err
	}
	reservation := ex.ReplacementReservationID
	replacement := uuid.NewSHA1(uuid.NameSpaceOID, []byte("exchange-order:"+ex.ID.String()))
	// The replacement inherits the source's SALES ATTRIBUTION -- channel_code and
	// reseller_id -- copied in the INSERT from the source reservation (TKT-246).
	//
	// Without this, exchanging a reseller-attributed order produced a public,
	// unattributed one. Irreversible in the strict sense: nothing else records who
	// sold a ticket, so once the replacement is written the fact is gone, and
	// settlement (TKT-23) would pay the wrong party or nobody. The source row is the
	// authority rather than any request field, so a retry reproduces it exactly.
	//
	// The same reasoning the customer_id copy below already applies, extended to the
	// two columns it did not cover. That comment says an exchange is "the same
	// purchase in a different seat" -- who sold that purchase does not change either.
	//
	// ATTRIBUTION AND PRICING ARE DELIBERATELY ALLOWED TO DISAGREE (TKT-248). For a
	// legacy PUBLIC source that carries a channel, this copies that channel_code
	// while repricingChannel() resolved the target's price with no channel at all --
	// so the replacement's price_resolution_snapshot names no channel and its
	// channel_code does. That is not drift to be tidied away: the columns say WHO
	// the sale is attributed to, which must survive unchanged (ADR-024), and the
	// snapshot says HOW this particular price was reached, which is now public
	// because no credential ever vouched for that channel. Making either follow the
	// other would falsify one of them.
	if _, err := s.db.ExecContext(r.Context(), `
		INSERT INTO reservations(id,organizer_id,hold_id,slot_id,ticket_type_id,buyer_id,quantity,unit_amount,total_amount,face_value_amount,currency,status,price_resolution_snapshot,channel_code,reseller_id)
		SELECT $1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,'completed',$12,src.channel_code,src.reseller_id
		FROM reservations src WHERE src.id=$13
		ON CONFLICT(id) DO NOTHING`,
		reservation, ex.OrganizerID, ex.TargetHoldID, ex.TargetSlotID, ex.TargetTicketTypeID, ex.BuyerID,
		ex.Quantity, ex.TargetUnitAmount, gross, ex.TargetTotal, ex.Currency, ex.TargetPriceSnapshot,
		ex.SourceReservation); err != nil {
		return uuid.Nil, err
	}
	// The replacement INHERITS the source order's attribution (TKT-221). An
	// exchange is the same purchase in a different seat, so a signed-in buyer's
	// exchanged order has to stay theirs — otherwise it silently disappears from
	// the account, and the buyer has no way to tell that from a lost order.
	//
	// Copied inside the INSERT rather than read first: there is no window where
	// the source could change (an exchange holds its own order), and a second
	// round trip to fetch one column is work for nothing. A guest source selects
	// NULL, which is exactly right.
	// The order inherits customer_id from the SOURCE ORDER and its sales attribution
	// from the REPLACEMENT RESERVATION written just above (TKT-246).
	//
	// Two sources, deliberately, because the columns mean different things and live
	// in different places: customer_id is a property of the order (who bought), while
	// channel_code and reseller_id were just copied onto the replacement reservation
	// (who sold). Reading the attribution back from the row this function authored
	// keeps the order and its reservation in agreement by construction -- the normal
	// checkout path does the same thing (server.go: SELECT r.channel_code,
	// r.reseller_id FROM reservations r), so both writers of an order derive
	// attribution the same way rather than two ways that must be kept in step.
	if _, err := s.db.ExecContext(r.Context(), `
		INSERT INTO orders(id,reservation_id,status,idempotency_key,request_fingerprint,customer_id,channel_code,reseller_id)
		SELECT $1,$2,'completed',$3,'exchange',src.customer_id,rep.channel_code,rep.reseller_id
		FROM orders src, reservations rep WHERE src.id=$4 AND rep.id=$2
		ON CONFLICT(id) DO NOTHING`,
		replacement, reservation, commercestore.ReplacementOrderKey(ex.ID), ex.SourceOrderID); err != nil {
		return uuid.Nil, err
	}
	return replacement, nil
}

// exchangeTicketsSwitched is access reporting that its switch transaction COMMITTED
// (TKT-166, ADR-038 §1).
//
// The whole endpoint exists to make one ordering checkable across a service boundary.
// Commerce cannot see access's transaction, and access has no authority over the source
// hold — so without an explicit callback, either capacity comes back on a timer that
// cannot know whether the old tickets still admit, or access acquires hold authority it
// should not have. Both are worse than one call.
//
// The marker is recorded BEFORE inventory is asked. That order is deliberate and it is
// the reason `capacity_returned_at` exists (migration 0011): marking after would mean a
// crash could free capacity while the row still claimed the switch never happened, and
// the ordering this endpoint enforces would be unauditable. Marking first leaves the
// opposite substate — switched, capacity outstanding — which under-sells until the retry
// lands, and is visible.
//
// This is an HONEST-CALLER guarantee, not tamper-evidence (ADR-021): anyone holding the
// internal token can call inventory's refund-capacity directly and skip all of this. The
// adversary being defended against here is a crash, not a writer.
func (s *Server) exchangeTicketsSwitched(w http.ResponseWriter, r *http.Request) {
	if !httpx.HeaderCredentialMatches(r, httpx.InternalToken, s.token) {
		write(w, http.StatusNotFound, map[string]string{"error": "not found"})
		return
	}
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		write(w, 400, map[string]string{"error": "invalid exchange"})
		return
	}
	var body struct {
		OrganizerID uuid.UUID `json:"organizer_id"`
	}
	if !decode(w, r, &body) {
		return
	}
	if body.OrganizerID == uuid.Nil {
		write(w, http.StatusBadRequest, map[string]string{"error": "invalid switch notification"})
		return
	}
	ex, err := commercestore.LoadExchangeSwitch(r.Context(), s.db, body.OrganizerID, id)
	if err != nil {
		if errors.Is(err, commercestore.ErrExchangeNotSettled) {
			write(w, http.StatusNotFound, map[string]string{"error": "no settled exchange"})
			return
		}
		slog.Default().ErrorContext(r.Context(), "load exchange switch", "exchange_id", id, "err", err)
		write(w, 500, map[string]string{"error": "load exchange"})
		return
	}
	if !ex.TicketsExchanged {
		if err := commercestore.MarkExchangeTicketsSwitched(r.Context(), s.db, ex.OrganizerID, ex.ID); err != nil {
			slog.Default().ErrorContext(r.Context(), "record exchange switch", "exchange_id", id, "err", err)
			write(w, 500, map[string]string{"error": "record switch"})
			return
		}
		ex.TicketsExchanged = true
	}
	ex = s.exchanges.DriveExchange(r.Context(), ex)
	if !ex.CapacityReturned {
		// The switch is committed and recorded either way — that is the half that had to
		// happen first. Answering 502 keeps the caller's message unacknowledged so the
		// return is retried; a replay finds the marker set and drives only the remainder.
		write(w, http.StatusBadGateway, map[string]string{"error": "capacity return unresolved"})
		return
	}
	write(w, http.StatusOK, map[string]any{"exchange_id": ex.ID, "tickets_exchanged": true, "capacity_returned": true})
}

// repricingChannel decides which channel, if any, prices an exchange TARGET.
//
// The reseller is the authority, not the channel — the same rule holdExchangeTarget
// applies to the inventory forward, and for a sharper reason here (TKT-248,
// ai-review pass 2). This prices a DIFFERENT ticket type against CURRENT rules, so
// honouring a channel that no credential ever vouched for lets a long-past,
// unauthenticated choice pick the price basis for a brand-new sale.
//
// Before ADR-060 a public reserve persisted whatever channel its body named, so
// `channel_code != NULL, reseller_id == NULL` is a legal and routine historical
// row. Those rows KEEP their attribution; this function only stops that attribution
// from deciding money. A source with no reseller reprices publicly, which is what
// its original hold already was.
func repricingChannel(src commercestore.ExchangeSource) *string {
	if src.ResellerID == nil {
		return nil
	}
	return src.ChannelCode
}

// repriceExchangeTarget is the one place an exchange's target price is resolved,
// and the only caller of repricingChannel.
//
// It exists so the DECISION and the CALL are one testable unit. A test that only
// exercised repricingChannel would restate that function and stay green if this
// call site were changed back to passing src.ChannelCode directly -- which is
// exactly the revert the guard exists to prevent (ai-review pass 3).
func (s *Server) repriceExchangeTarget(r *http.Request, targetTicketType, organizer uuid.UUID,
	src commercestore.ExchangeSource) (priceResolution, error) {
	return s.resolveTicketTypePrice(r.Context(), targetTicketType, organizer,
		src.Quantity, repricingChannel(src))
}
