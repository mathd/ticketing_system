package exchanges

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"

	"ticketing/services/commerce/internal/exchangeunwind"
	"ticketing/services/commerce/internal/peercred"
	"ticketing/services/commerce/internal/peerevidence"
	"ticketing/services/commerce/internal/refunds"
	commercestore "ticketing/services/commerce/internal/store"
)

// MoneyEvidence is the read-only check in payments of the money of an exchange whose basis is recorded.
type MoneyEvidence interface {
	MoneyEvidence(ctx context.Context, ex commercestore.Exchange) (exchangeunwind.MoneyEvidence, error)
}

// moveDifference moves exactly the difference, once: an upgrade charges it, a downgrade refunds it against the ORIGINAL
// charge, and an even exchange calls nobody.
func (s *Service) moveDifference(ctx context.Context, ex commercestore.Exchange, paymentToken string) error {
	switch {
	case ex.DeltaAmount == 0:
		return nil
	case ex.DeltaAmount > 0:
		if strings.TrimSpace(paymentToken) == "" {
			return ErrNeedsInstrument
		}
		return s.charge(ctx, ex, paymentToken)
	}
	code, body, err := s.Call(ctx, http.MethodPost, s.PaymentsURL+"/internal/psp/partial-refund", "", map[string]any{
		"organizer_id": ex.OrganizerID, "idempotency_key": ex.PaymentSourceKey,
		"refund_key": commercestore.ExchangeRefundKey(ex.ID), "amount": -ex.DeltaAmount, "currency": ex.Currency}, peercred.Payments)
	if err == nil {
		if terminal := providerRefundFailure(code, body); terminal != nil {
			return terminal
		}
	}
	if err != nil || code != http.StatusOK {
		return unresolved(ctx, ex, fmt.Errorf("exchange refund leg: status %d: %w", code, err))
	}
	return nil
}

func unresolved(ctx context.Context, ex commercestore.Exchange, cause error) error {
	slog.Default().WarnContext(ctx, "exchange settlement unresolved", "exchange_id", ex.ID, "err", cause)
	return ErrUnresolved
}

// charge charges the difference of an upgrade under the key of the current attempt.
//
// A refusal ends that key for good, so it starts the next attempt, and the next request can bring another card. Money can
// move only once: the next key is used only after payments recorded a final refusal of the previous one, and all requests
// for one attempt share one key.
//
// Each attempt needs its own answer of Access, because a ticket can be used after a refusal (TKT-734). resume has that
// answer for the first key of this pass, and this function asks before the next one.
//
// The charge has no fees. The fee of the source travels with the order (TKT-215), so the difference is a price difference
// and the organizer gets all of it. Payments needs a plan that says so (ADR-048).
func (s *Service) charge(ctx context.Context, ex commercestore.Exchange, paymentToken string) error {
	for retried := false; ; retried = true {
		code, body, err := s.Call(ctx, http.MethodPost, s.PaymentsURL+"/internal/charges", exchangeunwind.ChargeKey(ex.ID, ex.ChargeAttempt), map[string]any{
			"order_id": ex.SourceOrderID, "organizer_id": ex.OrganizerID, "buyer_id": ex.BuyerID,
			"amount": ex.DeltaAmount, "currency": ex.Currency, "payment_token": paymentToken,
			"settlement": map[string]any{"face_value": ex.DeltaAmount, "passed_on": 0, "absorbed": 0,
				"total_amount": ex.DeltaAmount, "currency": ex.Currency, "fees": []any{}},
		}, peercred.Payments)
		if err != nil {
			return unresolved(ctx, ex, fmt.Errorf("exchange charge: status %d: %w", code, err))
		}
		if code == http.StatusOK && peerevidence.IsChargeCapture(body) {
			return nil
		}
		if code == http.StatusConflict && peerevidence.IsChargeWindowExpired(body) {
			return ErrChargeExpired
		}
		if outcome := peerevidence.RefusedCharge(code, body); outcome != "" {
			// Best effort: when this write fails, the next request finds the refusal below.
			if _, err := commercestore.AdvanceExchangeCharge(ctx, s.DB, ex.OrganizerID, ex.ID, ex.ChargeAttempt); err != nil {
				slog.Default().WarnContext(ctx, "start the next exchange charge attempt", "exchange_id", ex.ID, "err", err)
			}
			return ChargeRefused{outcome}
		}
		// ex.ChargeAttempt is always the attempt that this pass charged, so the evidence is about that key and not about an
		// earlier one. An old refusal must not start an attempt after a key that captured.
		//
		// Payments answers 409 when this key belongs to another card. If that card was refused, an earlier request stopped
		// before it started the next attempt, or another request has started it since.
		if code != http.StatusConflict || retried {
			return unresolved(ctx, ex, fmt.Errorf("exchange charge: status %d without a capture", code))
		}
		evidence, err := s.readEvidence(ctx, ex)
		if err != nil || evidence != exchangeunwind.Refused {
			return unresolved(ctx, ex, fmt.Errorf("exchange charge: status %d without a capture (evidence %s, err %v)", code, evidence, err))
		}
		if err := s.CheckSource(ctx, ex.SourceOrderID, ex.OrganizerID, ex.Quantity); err != nil {
			return err
		}
		next, err := commercestore.AdvanceExchangeCharge(ctx, s.DB, ex.OrganizerID, ex.ID, ex.ChargeAttempt)
		if errors.Is(err, commercestore.ErrExchangeUnwound) {
			return ErrUnwoundWhileSettling
		}
		if err != nil {
			return unresolved(ctx, ex, err)
		}
		// The answer of Access above permits the attempt after this refusal and no other one. A higher attempt says that
		// another request went further, so its refusal and the use of the tickets are not known here.
		if next != ex.ChargeAttempt+1 {
			return unresolved(ctx, ex, fmt.Errorf("another request started charge attempt %d", next))
		}
		ex.ChargeAttempt = next
	}
}

// providerRefundFailure recognizes the one body that proves a refund that ended without money.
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

// replacementGross is what the buyer paid for the order that they get: the target's face value and the fee that they
// already paid. It refuses a sum that int64 cannot hold. An unchecked sum wraps, and two wrapped numbers can still have
// the right difference, so a balance check does not find it.
func replacementGross(ex commercestore.Exchange, targetTotal int64) (int64, error) {
	fee := ex.SourceGrossTotal - ex.SourceTotal
	if ex.SourceTotal < 0 || ex.SourceGrossTotal < 0 || targetTotal < 0 || fee < 0 || targetTotal > math.MaxInt64-fee {
		return 0, ErrTotalOutOfRange
	}
	return targetTotal + fee, nil
}

type factLeg struct {
	id     uuid.UUID
	kind   string
	amount int64
}

// factLegs are the two GROSS facts of an exchange, for each direction of the difference (ADR-003, ADR-039 §1). The
// reversal is what was really captured. The sale is the replacement's gross and carries the fee, so the net of the journal
// is exactly what the provider moved. The difference itself compares face values.
func factLegs(ex commercestore.Exchange, gross int64) []factLeg {
	return []factLeg{
		{commercestore.ExchangeReversedFactID(ex.ID), "order.exchange.reversed", ex.SourceGrossTotal},
		{commercestore.ExchangeSoldFactID(ex.ID), "order.exchange.sold", gross},
	}
}

// recordFacts writes both facts and submits them to the journal of payments. Their time is the creation of the exchange
// and never the clock: the journal compares the whole fact with a repeat.
func (s *Service) recordFacts(ctx context.Context, ex commercestore.Exchange, gross int64) error {
	occurred := ex.CreatedAt.UTC()
	for _, leg := range factLegs(ex, gross) {
		if err := commercestore.RecordExchangeFact(ctx, s.DB, ex, leg.id, leg.kind, leg.amount); err != nil {
			slog.Default().ErrorContext(ctx, "record exchange fact", "exchange_id", ex.ID, "err", err)
			return ErrJournalUnavailable
		}
		code, _, err := s.Call(ctx, http.MethodPost, s.PaymentsURL+"/internal/facts", "", map[string]any{
			"fact_id": leg.id, "organizer_id": ex.OrganizerID, "fact_type": leg.kind,
			"buyer_id": ex.BuyerID, "amount": leg.amount, "currency": ex.Currency,
			"occurred_at": occurred.Format(time.RFC3339Nano),
			"payload":     map[string]string{"order_id": ex.SourceOrderID.String()},
		}, peercred.Payments)
		if err != nil || code != http.StatusOK {
			return ErrJournalUnavailable
		}
	}
	return nil
}
