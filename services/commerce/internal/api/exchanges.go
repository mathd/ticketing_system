package api

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"ticketing/services/commerce/internal/exchanges"
	"ticketing/services/commerce/internal/refunds"
	commercestore "ticketing/services/commerce/internal/store"
	"ticketing/shared/httpx"
)

// Exchanges (TKT-158, ADR-039). Staff-facing and internal, 404 on a bad token like every
// other commerce staff operation. internal/exchanges has the steps, and this file has the answers.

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

// exchangeProblem maps an error of an exchange onto a status that the contract declares (ADR-028), and onto a code when the
// contract has one. The named errors of internal/exchanges are written for the caller and never wrap a cause, so their
// text is the message. Any other error is a cause of this service, and the caller does not see it.
func exchangeProblem(err error) (status int, message, code string) {
	var refused exchanges.ChargeRefused
	switch {
	case errors.As(err, &refused):
		return http.StatusPaymentRequired, "the exchange payment was refused; no money moved", refused.Code()
	case errors.Is(err, refunds.ErrProviderRefundFailed):
		return http.StatusUnprocessableEntity, "provider refund failed", "provider_refund_failed"
	case errors.Is(err, commercestore.ErrOrderNotExchangeable):
		return http.StatusConflict, "only a completed, unreversed order can be exchanged", ""
	case errors.Is(err, commercestore.ErrReplacementNotExchangeable):
		return http.StatusConflict, commercestore.ErrReplacementNotExchangeable.Error(), ""
	case errors.Is(err, commercestore.ErrExchangeConflict):
		return http.StatusConflict, "exchange conflicts with an existing request", ""
	case errors.Is(err, commercestore.ErrExchangeUnwound):
		return http.StatusConflict, "exchange was unwound; a new exchange needs a new Idempotency-Key", ""
	case errors.Is(err, commercestore.ErrExchangeCurrencyMismatch):
		return http.StatusConflict, "exchange target is priced in a different currency", ""
	case errors.Is(err, sql.ErrNoRows):
		return http.StatusNotFound, "not found", ""
	case errors.Is(err, exchanges.ErrAlreadyAdmitted):
		return http.StatusConflict, err.Error(), "source_tickets_already_admitted"
	case errors.Is(err, exchanges.ErrTargetOwned):
		return http.StatusConflict, err.Error(), "exchange_target_owned"
	case errors.Is(err, exchanges.ErrSourceSeated), errors.Is(err, exchanges.ErrTargetUnavailable), errors.Is(err, exchanges.ErrTotalOutOfRange),
		errors.Is(err, exchanges.ErrNeedsInstrument), errors.Is(err, exchanges.ErrUnwoundWhileSettling), errors.Is(err, exchanges.ErrChargeExpired):
		return http.StatusConflict, err.Error(), ""
	case errors.Is(err, exchanges.ErrInventoryUnavailable), errors.Is(err, exchanges.ErrAdmissionUnavailable),
		errors.Is(err, exchanges.ErrCatalogUnavailable), errors.Is(err, exchanges.ErrUnresolved):
		return http.StatusBadGateway, err.Error(), ""
	case errors.Is(err, exchanges.ErrNotIssued), errors.Is(err, exchanges.ErrJournalUnavailable), errors.Is(err, exchanges.ErrSettlementNotStarted):
		return http.StatusServiceUnavailable, err.Error(), ""
	case errors.Is(err, exchanges.ErrPriceUnusable):
		return http.StatusInternalServerError, err.Error(), ""
	}
	return http.StatusInternalServerError, "persist exchange", ""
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

	result, err := s.exchanges.Exchange(r.Context(), exchanges.Request{
		ExchangeRequest: commercestore.ExchangeRequest{SourceOrderID: order, OrganizerID: in.OrganizerID,
			TargetTicketTypeID: in.TargetTicketTypeID, IdempotencyKey: key, Actor: in.Actor, Reason: in.Reason},
		PaymentToken: in.PaymentToken,
	})
	if err != nil {
		status, message, code := exchangeProblem(err)
		if status == http.StatusInternalServerError {
			slog.Default().ErrorContext(r.Context(), "exchange order", "order_id", order, "err", err)
		}
		body := map[string]string{"error": message}
		if code != "" {
			body["code"] = code
		}
		write(w, status, body)
		return
	}
	ex := result.Exchange
	if result.ConfirmationPending {
		write(w, http.StatusAccepted, map[string]any{"exchange_id": ex.ID, "status": "confirmation_pending"})
		return
	}
	write(w, 200, map[string]any{
		"exchange_id": ex.ID, "source_order_id": ex.SourceOrderID,
		"replacement_order_id": ex.ReplacementOrderID, "quantity": ex.Quantity,
		"source_total": ex.SourceTotal, "target_total": ex.TargetTotal,
		"delta_amount": ex.DeltaAmount, "currency": ex.Currency,
		"status": ex.SettledState(), "tickets_exchanged": ex.TicketsExchanged,
		"capacity_returned": ex.CapacityReturned, "replay": result.Replay,
	})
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
// The reseller is the authority, not the channel — the same rule exchanges.HoldTarget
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
func (s *Server) repriceExchangeTarget(ctx context.Context, targetTicketType, organizer uuid.UUID,
	src commercestore.ExchangeSource) (exchanges.TargetPrice, error) {
	resolution, err := s.resolveTicketTypePrice(ctx, targetTicketType, organizer, src.Quantity, repricingChannel(src))
	if errors.Is(err, errResolveUnavailable) {
		return exchanges.TargetPrice{}, exchanges.ErrCatalogUnavailable
	}
	if err != nil {
		slog.Default().ErrorContext(ctx, "resolve exchange target price", "err", err)
		return exchanges.TargetPrice{}, exchanges.ErrPriceUnusable
	}
	return exchanges.TargetPrice{SlotID: resolution.PerformanceID, UnitAmount: resolution.ResolvedPrice.Amount,
		Total: resolution.total(src.Quantity), Currency: resolution.ResolvedPrice.Currency, Snapshot: resolution.raw}, nil
}
