package exchanges

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	"github.com/google/uuid"

	"ticketing/services/commerce/internal/accessadmission"
	"ticketing/services/commerce/internal/exchangeunwind"
	"ticketing/services/commerce/internal/peercred"
	commercestore "ticketing/services/commerce/internal/store"
)

// The settlement of an exchange (TKT-158, ADR-039).
//
// The order of the steps is the design. An exchange, unlike a refund, has no safe partial state: a settled difference
// with half an exchange leaves the buyer with the wrong ticket. So every refusal that can happen comes BEFORE any money
// moves, and a refusal before the bind leaves nothing durable behind. The basis (target hold, totals, difference) is
// durable before the money, and a repeat settles from it.
//
// Each error below is one answer of the API. An error without a name is a failure of this service.
var (
	ErrSourceSeated         = errors.New("a seated order cannot be exchanged yet (no ticket-to-seat association)")
	ErrInventoryUnavailable = errors.New("inventory unavailable")
	ErrAdmissionUnavailable = errors.New("access admission unavailable")
	ErrNotIssued            = errors.New("source tickets are not issued yet")
	ErrAlreadyAdmitted      = errors.New("source order tickets have already been admitted")
	ErrCatalogUnavailable   = errors.New("catalog unavailable")
	ErrPriceUnusable        = errors.New("price resolution unusable")
	ErrTargetUnavailable    = errors.New("exchange target is unavailable")
	ErrTotalOutOfRange      = errors.New("exchange total out of range")
	// ErrTargetOwned reports a recorded basis whose target hold another reservation names (ADR-067 §9). Nothing moves, and
	// the exchange keeps its basis. A repeat cannot help.
	ErrTargetOwned = errors.New("exchange target belongs to another reservation; do not repeat the request, an operator must handle the exchange")
	// ErrNeedsInstrument reports an upgrade without a payment token (TKT-301, ADR-069). It is permanent for this
	// request, so it is not a settlement failure that a caller should repeat.
	ErrNeedsInstrument = errors.New("exchange upgrade requires a payment instrument")
	// ErrUnwoundWhileSettling reports that an operator removed the exchange before the money moved.
	ErrUnwoundWhileSettling = errors.New("exchange was unwound")
	// ErrChargeExpired reports an upgrade whose charge payments can no longer send (TKT-703). An earlier attempt can
	// have moved money, so the exchange stays unsettled.
	ErrChargeExpired = errors.New("exchange charge can no longer be sent; manual reconciliation required")
	// ErrSettlementNotStarted reports that Commerce could not confirm the write of the settling marker, so this attempt moved
	// no money (TKT-730). The marker can still be in the row. An earlier attempt can have moved money. The same request tries
	// again.
	ErrSettlementNotStarted = errors.New("exchange settlement could not start; this attempt moved no money, send the same request again")
	// ErrUnresolved means that nobody knows yet if the difference moved. The same request finds out.
	ErrUnresolved         = errors.New("exchange settlement unresolved")
	ErrJournalUnavailable = errors.New("journal unavailable")
)

// ChargeRefused is an upgrade whose charge payments recorded as refused. No money moved, and the exchange keeps its basis
// and its target. The same request with another payment token tries again (ADR-039 §3d).
type ChargeRefused struct{ Outcome string }

func (e ChargeRefused) Error() string { return "exchange charge refused: " + e.Outcome }

// Code is the machine-readable reason of the ExchangePaymentRefused schema.
func (e ChargeRefused) Code() string {
	switch e.Outcome {
	case "declined":
		return "payment_declined"
	case "timeout":
		return "payment_timeout"
	default:
		return "payment_token_refused"
	}
}

// TargetPrice is what the target costs now. Catalog is the one authority for it (ADR-036).
type TargetPrice struct {
	SlotID            uuid.UUID
	UnitAmount, Total int64
	Currency          string
	Snapshot          []byte // the exact answer of catalog, as provenance
}

// PriceTarget asks catalog. It returns ErrCatalogUnavailable or ErrPriceUnusable.
type PriceTarget func(ctx context.Context, ticketType, organizer uuid.UUID, src commercestore.ExchangeSource) (TargetPrice, error)

// Request is one exchange. PaymentToken is only for an upgrade. It is a credential of this request and not a state of the
// exchange, so it is never stored, and a repeat must bring it again.
type Request struct {
	commercestore.ExchangeRequest
	PaymentToken string
}

// Result is a settled exchange, or one that waits for the confirmation of its target.
type Result struct {
	Exchange            commercestore.Exchange
	Replay              bool
	ConfirmationPending bool
}

// Exchange settles the exchange of an order, or answers a repeat of the same request.
func (s *Service) Exchange(ctx context.Context, req Request) (Result, error) {
	existing, found, err := commercestore.LookupExchangeFor(ctx, s.DB, req.ExchangeRequest)
	if err != nil {
		return Result{}, err
	}
	switch {
	case found && existing.Settled:
		// The result is durable, so it does not depend on another service.
		return s.replaySettled(ctx, existing)
	case found && existing.BasisRecorded:
		return s.resume(ctx, req)
	}

	// Nothing durable until the bind (ai-review F2). A row that stayed after a refusal blocked every correction: the
	// source order then counts as exchanged.
	src, err := commercestore.LoadExchangeSource(ctx, s.DB, req.OrganizerID, req.SourceOrderID)
	if err != nil {
		return Result{}, err
	}
	price, err := s.eligible(ctx, req, src)
	if err != nil {
		return Result{}, err
	}
	exchangeID := commercestore.ExchangeID(req.OrganizerID, req.IdempotencyKey)
	// The target hold comes before the bind too: a hold that nobody uses expires, and a row does not.
	hold, err := s.HoldTarget(ctx, exchangeID, req.OrganizerID, req.TargetTicketTypeID, src, price)
	if err != nil {
		slog.Default().WarnContext(ctx, "hold exchange target", "exchange_id", exchangeID, "err", err)
		return Result{}, ErrTargetUnavailable
	}
	owned, err := s.targetOwned(ctx, req.OrganizerID, exchangeID, hold)
	if err != nil {
		return Result{}, err
	}
	if owned {
		return Result{}, ErrTargetUnavailable
	}
	ex, err := commercestore.BindOrderExchange(ctx, s.DB, req.ExchangeRequest)
	if err != nil {
		// The hold stays. It has the identity of the exchange and not of this request, so another request can use it
		// now. A hold that nobody uses expires (ADR-067 §8).
		return Result{}, err
	}
	// Another request with this key settled the exchange while this one held the target (R4-1). The hold stays: it has
	// the identity of the exchange, so it is the winner's hold too.
	if ex.Settled {
		return s.replaySettled(ctx, ex)
	}
	ex.BuyerID, ex.HoldID, ex.PaymentSourceKey = src.BuyerID, src.HoldID, src.PaymentSourceKey
	if !ex.BasisRecorded {
		var wrote bool
		if ex, wrote, err = s.recordBasis(ctx, ex, hold, price); err != nil {
			return Result{}, err
		}
		if wrote {
			return s.settle(ctx, ex, false, req.PaymentToken)
		}
	}
	// Another request wrote the basis, and its charge can already be refused. So the admission answer of this request can be
	// older than a scan, and resume asks again (TKT-734).
	return s.resume(ctx, req)
}

// eligible makes every check that needs no durable state, and prices the target.
func (s *Service) eligible(ctx context.Context, req Request, src commercestore.ExchangeSource) (TargetPrice, error) {
	// Nothing associates an issued ticket with a seat, so an exchange of a seated line cannot say which seat leaves
	// (TKT-164).
	seated, err := s.claimIsSeated(ctx, req.OrganizerID, src.HoldID)
	if err != nil {
		return TargetPrice{}, ErrInventoryUnavailable
	}
	if seated {
		return TargetPrice{}, ErrSourceSeated
	}
	// The switch repeats this check under the ticket locks, for a scan that commits after this read.
	if err := s.CheckSource(ctx, req.SourceOrderID, req.OrganizerID, src.Quantity); err != nil {
		return TargetPrice{}, err
	}
	price, err := s.Price(ctx, req.TargetTicketTypeID, req.OrganizerID, src)
	if err != nil {
		return TargetPrice{}, err
	}
	// Commerce sells in EUR only today, so the price check of catalog's answer hides this one (TKT-304). It stays: it is
	// what stops an exchange between currencies on the day when that limit ends (TKT-10).
	if price.Currency != src.Currency {
		return TargetPrice{}, commercestore.ErrExchangeCurrencyMismatch
	}
	// Here the difference is known and nothing is durable yet. settle refuses this too, but by then the source order would
	// be blocked by a request that could never succeed.
	if commercestore.ExchangeDelta(src.Total, price.Total) > 0 && strings.TrimSpace(req.PaymentToken) == "" {
		return TargetPrice{}, ErrNeedsInstrument
	}
	return price, nil
}

// CheckSource refuses a source whose tickets Access did not issue completely, or that already admitted somebody.
func (s *Service) CheckSource(ctx context.Context, order, organizer uuid.UUID, quantity int32) error {
	admission, err := accessadmission.Read(ctx, s.Admission, s.AccessURL, order, organizer)
	switch {
	case err != nil:
		return ErrAdmissionUnavailable
	case admission.IssuedCount == 0 || admission.IssuedCount != quantity:
		return ErrNotIssued
	case admission.Admitted:
		return ErrAlreadyAdmitted
	}
	return nil
}

// resume finishes an exchange whose basis is durable and whose settlement is not (TKT-167). The difference can already be
// charged. So it takes no new price and no new hold: both can fail in exactly the cases that this must survive, and a new
// price is not what the buyer agreed to. The basis on the row is catalog's answer from before the money.
//
// The order of the answers is part of the contract (ADR-039 §2): first the bind, then the admission when payments proves
// that no money moved, and only then the owner of the target, which is the first step of settle.
func (s *Service) resume(ctx context.Context, req Request) (Result, error) {
	// The bind and not LoadExchangeSource: for an existing row it returns the fields of the source before it checks that
	// the source is still eligible. A source that changed since must not strand a charge.
	ex, err := commercestore.BindOrderExchange(ctx, s.DB, req.ExchangeRequest)
	if err != nil {
		return Result{}, err
	}
	if ex.Settled {
		return s.replaySettled(ctx, ex) // another request settled it since the lookup (R3-5)
	}
	// Ask Access again only when payments proves that no money moved. A capture resumes, because a refusal would strand a
	// charged buyer. The settling marker says that a settlement could start to move money, and not that it did.
	//
	// An upgrade also asks after an earlier attempt: its charge can have been refused, and a ticket used since. An even
	// exchange must not ask then, because its evidence is always "absent" and the target can already be confirmed.
	//
	// An upgrade stops when its evidence is unknown, because its next step could be a new charge that nobody permitted
	// (TKT-734). Incomplete evidence is not unknown: payments has the operation, so this request repeats the same key. A
	// downgrade goes on in both cases, because its one refund key pays the buyer at most once.
	if !ex.Settling || ex.DeltaAmount > 0 {
		evidence, err := s.readEvidence(ctx, ex)
		known := err == nil && evidence != exchangeunwind.Indeterminate
		switch {
		case known && evidence.NoMoneyMoved():
			if err := s.CheckSource(ctx, ex.SourceOrderID, ex.OrganizerID, ex.Quantity); err != nil {
				return Result{}, err
			}
		case ex.DeltaAmount > 0 && !known && !errors.Is(err, exchangeunwind.ErrIncompleteEvidence):
			return Result{}, unresolved(ctx, ex, fmt.Errorf("payment evidence %s: %v", evidence, err))
		}
	}
	return s.settle(ctx, ex, true, req.PaymentToken)
}

// readEvidence asks payments about the money of ex. Without a reader the answer is a failed read.
func (s *Service) readEvidence(ctx context.Context, ex commercestore.Exchange) (exchangeunwind.MoneyEvidence, error) {
	if s.Money == nil {
		return exchangeunwind.Indeterminate, errors.New("no reader of the payment evidence")
	}
	return s.Money.MoneyEvidence(ctx, ex)
}

// recordBasis writes everything that the money and the replacement depend on, before the money. When another request
// wrote it first, that basis is the one that counts (TKT-167), and wrote is false.
func (s *Service) recordBasis(ctx context.Context, ex commercestore.Exchange, hold uuid.UUID, price TargetPrice) (_ commercestore.Exchange, wrote bool, _ error) {
	b, wrote, err := commercestore.RecordExchangeBasis(ctx, s.DB, ex.OrganizerID, ex.ID, commercestore.ExchangeBasis{
		TargetHoldID:             hold,
		ReplacementReservationID: commercestore.ReplacementReservationID(ex.ID),
		TargetSlotID:             price.SlotID,
		TargetTotal:              price.Total,
		DeltaAmount:              commercestore.ExchangeDelta(ex.SourceTotal, price.Total),
		TargetUnitAmount:         price.UnitAmount,
		PriceSnapshot:            price.Snapshot,
	})
	if err != nil {
		return ex, false, failed("record exchange basis", err)
	}
	ex.TargetHoldID, ex.ReplacementReservationID, ex.TargetSlotID = b.TargetHoldID, b.ReplacementReservationID, b.TargetSlotID
	ex.TargetUnitAmount, ex.TargetPriceSnapshot = b.TargetUnitAmount, b.PriceSnapshot
	ex.TargetTotal, ex.DeltaAmount, ex.BasisRecorded = b.TargetTotal, b.DeltaAmount, true
	return ex, wrote, nil
}

// failed hides the kind of a cause on purpose: after the bind, a store error such as "no rows" is a failure here and not
// an answer about the request.
func failed(step string, cause error) error { return fmt.Errorf("%s: %v", step, cause) }

// targetOwned reports that another reservation names the target hold. That reservation owns the claim, so the exchange must
// not use it (ADR-067 §9). A failed read stops the caller: it says nothing about the owner.
func (s *Service) targetOwned(ctx context.Context, organizer, exchangeID, hold uuid.UUID) (bool, error) {
	owned, err := commercestore.ReservationOwnsHold(ctx, s.DB, organizer, exchangeID, hold)
	if err != nil {
		slog.Default().WarnContext(ctx, "read the owner of the exchange target", "exchange_id", exchangeID, "hold_id", hold, "err", err)
		return false, fmt.Errorf("read the owner of the exchange target: %w", err)
	}
	if owned {
		slog.Default().WarnContext(ctx, "another reservation owns the exchange target", "exchange_id", exchangeID, "hold_id", hold)
	}
	return owned, nil
}

// settle does everything after the basis: the check of the target's owner, finalize, the one money movement, confirm, the
// facts, the replacement and the settlement. The first request and a repeat both use it, because two copies of a money
// sequence would get different retry rules. Each step is idempotent under the identity of the exchange:
//
//   - inventory answers a transition to the current state as done;
//   - payments joins a repeat to the one provider operation, by the key of the attempt;
//   - the facts and the replacement have derived ids, and the facts take their time from the row;
//   - the settlement applies only to an unsettled row.
//
// ex must have the basis and the source fields that the row does not have. replay is only for the answer: the row looks
// the same in both cases.
func (s *Service) settle(ctx context.Context, ex commercestore.Exchange, replay bool, paymentToken string) (Result, error) {
	// The owner of the claim comes first, so that a claim of somebody else is never finalized, paid for or confirmed.
	owned, err := s.targetOwned(ctx, ex.OrganizerID, ex.ID, ex.TargetHoldID)
	if err != nil {
		return Result{}, failed("check the exchange target", err)
	}
	if owned {
		return Result{}, ErrTargetOwned
	}
	// Before anything that is hard to undo: a total that cannot be stored would otherwise refuse each repeat with the
	// target claim out of the expiry sweep.
	gross, err := replacementGross(ex, ex.TargetTotal)
	if err != nil {
		return Result{}, ErrTotalOutOfRange
	}
	// Finalize also stops the expiry of the target, so it cannot lapse between the money and the confirm.
	if err := s.moveTarget(ctx, ex, "finalize"); err != nil {
		return Result{}, ErrTargetUnavailable
	}
	// From here an operator must not unwind the exchange (TKT-255, ADR-067 §5). Their command cannot see that money is
	// about to move, so the marker says it. Without the marker no money moves, because an unwind that read "no payment"
	// before could remove the exchange during the charge (TKT-730). The target stays for the repeat or for the unwind. When
	// the row is GONE, no repeat can help, and the unwind releases the target itself (§7).
	switch err := commercestore.MarkExchangeSettling(ctx, s.DB, ex.OrganizerID, ex.ID); {
	case errors.Is(err, commercestore.ErrExchangeUnwound):
		slog.Default().WarnContext(ctx, "exchange unwound while settling", "exchange_id", ex.ID)
		return Result{}, ErrUnwoundWhileSettling
	case err != nil:
		slog.Default().ErrorContext(ctx, "mark exchange settling", "exchange_id", ex.ID, "err", err)
		return Result{}, ErrSettlementNotStarted
	}
	if err := s.moveDifference(ctx, ex, paymentToken); err != nil {
		return Result{}, err
	}
	if err := s.moveTarget(ctx, ex, "confirm"); err != nil {
		// The money moved. The basis is durable and the claim cannot expire, so a repeat finishes with the same numbers.
		return Result{Exchange: ex, ConfirmationPending: true}, nil
	}
	if err := s.recordFacts(ctx, ex, gross); err != nil {
		return Result{}, err
	}
	replacement, err := commercestore.CreateExchangeReplacement(ctx, s.DB, ex, gross)
	if err != nil {
		return Result{}, failed("persist exchange replacement", err)
	}
	ex.ReplacementOrderID, ex.Settled = replacement, true
	return s.finish(ctx, ex, replay)
}

// replaySettled answers a repeat of a settled exchange. It settles again, which normally only reads under the lock, and
// which repairs a settled row without its event.
func (s *Service) replaySettled(ctx context.Context, ex commercestore.Exchange) (Result, error) {
	return s.finish(ctx, ex, true)
}

func (s *Service) finish(ctx context.Context, ex commercestore.Exchange, replay bool) (Result, error) {
	err := commercestore.CompleteExchangeSettlement(ctx, s.DB, ex.OrganizerID, ex.ID, ex.ReplacementOrderID)
	if errors.Is(err, commercestore.ErrExchangeAbandoned) {
		// The abandonment finished, before or during this request (TKT-498). Its lock decides, and the switch is not owed.
		ex.Abandoned = true
		return Result{Exchange: ex, Replay: true}, nil
	}
	if err != nil {
		return Result{}, failed("complete exchange settlement", err)
	}
	return Result{Exchange: ex, Replay: replay}, nil
}

func (s *Service) moveTarget(ctx context.Context, ex commercestore.Exchange, step string) error {
	code, _, err := s.Call(ctx, http.MethodPost, fmt.Sprintf("%s/internal/holds/%s/%s?organizer_id=%s", s.InventoryURL, ex.TargetHoldID, step, ex.OrganizerID), "", nil, peercred.Internal)
	if err != nil || code != http.StatusOK {
		return fmt.Errorf("target hold %s: status %d: %w", step, code, err)
	}
	return nil
}

func (s *Service) claimIsSeated(ctx context.Context, organizer, hold uuid.UUID) (bool, error) {
	code, body, err := s.Call(ctx, http.MethodGet, fmt.Sprintf("%s/internal/holds/%s/seating?organizer_id=%s", s.InventoryURL, hold, organizer), "", nil, peercred.Internal)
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

// HoldTarget holds the target under the identity of the exchange. That identity exists before the row, so the hold can
// come before the bind. Two requests with one key, one reseller scope and the same terms share one hold, also when they
// name different source orders.
//
// The channel and the reseller of the source go together or not at all, and the RESELLER decides (TKT-246, TKT-248). An
// old public row can have a channel that an anonymous buyer typed. Without a reseller nobody proved a right to it, and
// the target stays public, as the source's own hold did.
//
// The route is always the internal one, with or without a reseller. Inventory refuses the key of a target on its public
// routes, because a buyer can compute it (ADR-024 §Decision 10).
func (s *Service) HoldTarget(ctx context.Context, exchangeID, organizer, ticketType uuid.UUID, src commercestore.ExchangeSource, price TargetPrice) (uuid.UUID, error) {
	body := map[string]any{"organizer_id": organizer, "slot_id": price.SlotID, "ticket_type_id": ticketType, "quantity": src.Quantity,
		"unit_amount": price.UnitAmount, "currency": price.Currency}
	if src.ResellerID != nil && src.ChannelCode != nil {
		body["channel"] = *src.ChannelCode
		body["reseller_id"] = *src.ResellerID
	}
	code, out, err := s.Call(ctx, http.MethodPost, s.InventoryURL+"/internal/holds", commercestore.ExchangeTargetKey(exchangeID), body, peercred.Internal)
	if err != nil || (code != http.StatusOK && code != http.StatusCreated) {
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
