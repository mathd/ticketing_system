// Package checkout sells a held reservation: it claims the order, finalizes the hold, charges the buyer and completes the
// order (ADR-011, ADR-016).
//
// It returns an Outcome and knows nothing about HTTP answers. The public and the partner route use it, after they
// decided that the caller may buy the reservation. A crash at any step leaves a state that recovery finishes, and
// recovery can move the order while a checkout runs. So each write names the statuses that it may replace, and a write
// that changes no row makes the durable state the answer.
package checkout

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	"github.com/google/uuid"

	"ticketing/services/commerce/internal/events"
	"ticketing/services/commerce/internal/peercred"
	"ticketing/services/commerce/internal/peerevidence"
	"ticketing/services/commerce/internal/store"
)

// Caller sends one request to another service. An error is never an answer of that service.
type Caller func(ctx context.Context, method, url, key string, in any, kind peercred.Kind) (int, []byte, error)

// Sale is the reservation that the buyer pays for. Amount is the GROSS total.
type Sale struct {
	ReservationID, OrganizerID, HoldID, BuyerID, SlotID, TicketTypeID uuid.UUID
	Quantity                                                          int32
	Amount                                                            int64
	Currency                                                          string
}

// Request is one attempt of the buyer.
type Request struct {
	Key          string
	Name, Email  string
	PaymentToken string // opaque: payments decides if a provider accepts it (ADR-069)
	// Customer is the verified attribution. It is not part of the fingerprint: an assertion expires, and a retry after a
	// new sign-in is the same request.
	Customer uuid.NullUUID
	// Settlement builds the settlement plan from the persisted fee snapshot. It is called only when there is a charge.
	Settlement func() (map[string]any, error)
}

func (r Request) fingerprint(reservation uuid.UUID) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(fmt.Sprintf("%s\n%s\n%s\n%s", reservation, strings.TrimSpace(r.Name), strings.ToLower(strings.TrimSpace(r.Email)), r.PaymentToken))))
}

// Answer says what the buyer must be told.
type Answer int

const (
	// Failed is an error of this service. Outcome.Step names what failed.
	Failed Answer = iota
	Completed
	// Pending means that the order can still move without the buyer. Outcome.Status is its state.
	Pending
	// Declined and TimedOut are final: no money moved, or it came back. Outcome.Status is the durable status.
	Declined
	TimedOut
	// AwaitingReconciliation means that a repeat of the checkout cannot advance the order: it is parked, it is in
	// `reconciliation_required`, or its charge can no longer be sent (TKT-703).
	AwaitingReconciliation
	// PaymentInProgress means that another attempt under this key holds the charge.
	PaymentInProgress
	HoldExpired
	Conflict
	// Recovering means that recovery holds the order under a live lease. It ends without the buyer.
	Recovering
	// InvalidPaymentToken is given only when no claim is left, because the storefront retires its reserve key on it
	// (ADR-024).
	InvalidPaymentToken
	JournalUnavailable
	// IssuancePending means that the order is complete and its reference could not be read.
	IssuancePending
)

// Outcome is the result of a checkout. OrderID is uuid.Nil when no order was claimed.
type Outcome struct {
	Answer         Answer
	OrderID        uuid.UUID
	Status         string
	GuestReference uuid.UUID
	Replay         *bool
	Step           string
}

// Service does checkouts.
type Service struct {
	db                        *sql.DB
	call                      Caller
	inventoryURL, paymentsURL string
	publisher                 events.Publisher
	// AfterClaim is a test seam (TKT-319). It runs after the claim committed and before the parked guard. Production
	// leaves it nil.
	AfterClaim func()
}

func New(db *sql.DB, call Caller, inventoryURL, paymentsURL string, publisher events.Publisher) *Service {
	return &Service{db: db, call: call, inventoryURL: inventoryURL, paymentsURL: paymentsURL, publisher: publisher}
}

// Checkout sells the reservation, or answers a repeat of the same request.
func (s *Service) Checkout(ctx context.Context, sale Sale, req Request) Outcome {
	claim, err := store.ClaimCheckout(ctx, s.db, store.CheckoutRequest{ReservationID: sale.ReservationID, OrganizerID: sale.OrganizerID,
		Amount: sale.Amount, Key: req.Key, Fingerprint: req.fingerprint(sale.ReservationID), Customer: req.Customer})
	if err != nil {
		return claimRefused(ctx, err)
	}
	if s.AfterClaim != nil {
		s.AfterClaim()
	}
	order := claim.OrderID
	if out, decided := s.stored(ctx, sale, order, store.CheckoutState{Status: claim.Status, Parked: claim.Parked}); decided {
		return out
	}
	// What is left would RESUME: it writes the buyer, the order.created fact, the finalize and the charge. A parked order
	// waits for a person, and nothing would reconcile what that charge does (TKT-292). This is a position and not a list
	// of statuses, so it also covers a future status. It comes before the first write: the journal records what happened,
	// and a refused resume did not create an order (ADR-003).
	if claim.Parked {
		return Outcome{Answer: AwaitingReconciliation, OrderID: order, Status: claim.Status}
	}
	// A zero-total order that this request did NOT create is recovery's job (TKT-285, D21). It may be an old order whose
	// zero charge bound a payment operation, and only recovery decides by that evidence. A new order cannot have an
	// operation, because payments binds one only after the order exists.
	if sale.Amount == 0 && !claim.Inserted {
		return Outcome{Answer: Pending, OrderID: order, Status: claim.Status}
	}
	if out, ok := s.prepare(ctx, sale, order, req); !ok {
		return out
	}
	// Nothing to charge, so there is no plan, no payment operation and no use of the token (TKT-285, D1). The total
	// decides and not the face value: a zero face value with a passed-on fee is charged.
	if sale.Amount == 0 {
		return s.complete(ctx, sale, order)
	}
	return s.charge(ctx, sale, order, req)
}

func claimRefused(ctx context.Context, err error) Outcome {
	switch {
	case errors.Is(err, store.ErrCheckoutConflict):
		return Outcome{Answer: Conflict}
	case errors.Is(err, store.ErrRecoveryInProgress):
		return Outcome{Answer: Recovering}
	}
	slog.Default().ErrorContext(ctx, "claim checkout order", "err", err)
	return Outcome{Step: "persist checkout"}
}

// prepare writes what recovery needs to finish the order, and then finalizes the hold.
func (s *Service) prepare(ctx context.Context, sale Sale, order uuid.UUID, req Request) (Outcome, bool) {
	if err := store.SaveBuyer(ctx, s.db, sale.BuyerID, req.Name, req.Email); err != nil {
		return Outcome{Step: "persist buyer"}, false
	}
	if err := s.fact(ctx, sale, order, "order.created"); err != nil {
		return Outcome{Answer: JournalUnavailable}, false
	}
	if code, err := s.hold(ctx, sale, "finalize"); err != nil || code != http.StatusOK {
		return Outcome{Answer: HoldExpired}, false
	}
	if err := store.MarkReservationFinalizing(ctx, s.db, sale.ReservationID); err != nil {
		return Outcome{Step: "persist checkout"}, false
	}
	return Outcome{}, true
}

// hold asks inventory to finalize, release or confirm the claim of the reservation.
func (s *Service) hold(ctx context.Context, sale Sale, action string) (int, error) {
	code, _, err := s.call(ctx, http.MethodPost, fmt.Sprintf("%s/internal/holds/%s/%s?organizer_id=%s", s.inventoryURL, sale.HoldID, action, sale.OrganizerID), "", nil, peercred.Internal)
	return code, err
}

func (s *Service) charge(ctx context.Context, sale Sale, order uuid.UUID, req Request) Outcome {
	// The plan comes from the PERSISTED snapshot (TKT-217, ADR-048). A schedule that changed after the sale must not
	// change who is paid for it.
	plan, err := req.Settlement()
	if err != nil {
		return Outcome{Step: "settlement plan unavailable"}
	}
	code, body, err := s.call(ctx, http.MethodPost, s.paymentsURL+"/internal/charges", req.Key, map[string]any{
		"order_id": order, "organizer_id": sale.OrganizerID, "buyer_id": sale.BuyerID, "amount": sale.Amount, "currency": sale.Currency,
		"payment_token": req.PaymentToken, "settlement": plan}, peercred.Payments)
	switch {
	case err != nil:
		return s.unknown(ctx, sale, order, Pending)
	// Payments can no longer send this charge, so the advice of the next case, to repeat, would be wrong (TKT-703).
	// Nobody knows if an earlier attempt moved money, so the hold stays.
	case code == http.StatusConflict && peerevidence.IsChargeWindowExpired(body):
		return s.unknown(ctx, sale, order, AwaitingReconciliation)
	case code == http.StatusConflict:
		return Outcome{Answer: PaymentInProgress, OrderID: order}
	case code == http.StatusBadRequest:
		return s.refuseToken(ctx, sale, order, peerevidence.IsChargeRefusal(body))
	case code == http.StatusPaymentRequired:
		return s.decline(ctx, sale, order, Declined, "declined", body)
	case code == http.StatusRequestTimeout:
		return s.decline(ctx, sale, order, TimedOut, "timeout", body)
	// Only a body that says captured is a payment (TKT-661, ADR-069).
	case code != http.StatusOK || !peerevidence.IsChargeCapture(body):
		return s.unknown(ctx, sale, order, Pending)
	}
	return s.complete(ctx, sale, order)
}

// unknown leaves an order whose charge has no known result to recovery. When recovery moved the order first, its state is
// the answer: "unknown" would be wrong for an order that recovery completed or refunds.
func (s *Service) unknown(ctx context.Context, sale Sale, order uuid.UUID, answer Answer) Outcome {
	if !store.MarkPaymentUnknown(ctx, s.db, sale.ReservationID, order) {
		if out, decided := s.Recovered(ctx, sale, order); decided {
			return out
		}
	}
	return Outcome{Answer: answer, OrderID: order, Status: "payment_unknown"}
}

// refuseToken ends a checkout whose request payments refused with 400 (TKT-301, ADR-069).
//
// `recorded` means that the refusal is the final result of the operation: no attempt under this key had an effect
// (TKT-661). The order of ADR-016 then applies: the outcome is durable before the release, and payments acknowledged
// order.failed before the terminal status. Each step that fails leaves a state that recovery finishes. Any other 400
// proves only that this attempt was refused, so the order keeps its state.
//
// InvalidPaymentToken is given only after inventory answered 200 to the release (TKT-651): the storefront retires its
// reserve key on it, and no claim may be left behind that key.
func (s *Service) refuseToken(ctx context.Context, sale Sale, order uuid.UUID, recorded bool) Outcome {
	if recorded {
		done, err := store.RecordInvalidInstrument(ctx, s.db, order)
		if err != nil {
			slog.Default().ErrorContext(ctx, "record invalid payment token", "order_id", order, "err", err)
		}
		if !done {
			return s.lostRefusal(ctx, sale, order, "payment_unknown")
		}
	}
	if code, err := s.hold(ctx, sale, "release"); err != nil || code != http.StatusOK {
		slog.Default().WarnContext(ctx, "release after invalid payment token", "order_id", order, "status", code, "err", err)
		return Outcome{Answer: Pending, OrderID: order, Status: "release_pending"}
	}
	if recorded {
		if err := s.fact(ctx, sale, order, "order.failed"); err != nil {
			return Outcome{Answer: JournalUnavailable}
		}
		done, err := store.FinishInvalidInstrument(ctx, s.db, sale.ReservationID, order)
		if err != nil {
			slog.Default().ErrorContext(ctx, "finish invalid payment token", "order_id", order, "err", err)
		}
		if !done {
			return s.lostRefusal(ctx, sale, order, "release_pending")
		}
	}
	return Outcome{Answer: InvalidPaymentToken}
}

// lostRefusal answers a refusal whose write changed no row or failed. A parked row waits for a person in every status
// that recovery resumes: no worker takes it, and the refusal shows that no charge is in flight. pending is the status to
// show when the row cannot be read, or when it can still be resumed.
func (s *Service) lostRefusal(ctx context.Context, sale Sale, order uuid.UUID, pending string) Outcome {
	if state, err := store.ReadCheckoutState(ctx, s.db, order); err == nil {
		if out, decided := s.stored(ctx, sale, order, state); decided {
			return out
		}
		if state.Parked {
			return Outcome{Answer: AwaitingReconciliation, OrderID: order, Status: state.Status}
		}
	}
	return Outcome{Answer: Pending, OrderID: order, Status: pending}
}

// decline releases the hold and ends an order whose charge had no effect.
func (s *Service) decline(ctx context.Context, sale Sale, order uuid.UUID, answer Answer, status string, body []byte) Outcome {
	if code, err := s.hold(ctx, sale, "release"); err != nil || code != http.StatusOK {
		return Outcome{Answer: Pending, OrderID: order, Status: "release_pending"}
	}
	if err := store.FailCheckout(ctx, s.db, sale.ReservationID, order, status); err != nil {
		return Outcome{Step: "persist failure"}
	}
	if err := s.fact(ctx, sale, order, "order.failed"); err != nil {
		return Outcome{Answer: JournalUnavailable}
	}
	shown, replay := chargeAnswer(body, status)
	return Outcome{Answer: answer, OrderID: order, Status: shown, Replay: replay}
}

// chargeAnswer reads the only two fields of a refused charge that a buyer may see.
func chargeAnswer(body []byte, fallback string) (status string, replay *bool) {
	var fields map[string]any
	if json.Unmarshal(body, &fields) != nil {
		return fallback, nil
	}
	if replayed, ok := fields["replay"].(bool); ok {
		replay = &replayed
	}
	if shown, ok := fields["status"].(string); ok {
		return shown, replay
	}
	return fallback, replay
}

// complete confirms the claim and completes the order. A paid order comes here after the capture, and a zero-total order
// after the finalize. A confirm that fails leaves the order to recovery and must NOT record order.completed.
func (s *Service) complete(ctx context.Context, sale Sale, order uuid.UUID) Outcome {
	if code, err := s.hold(ctx, sale, "confirm"); err != nil || code != http.StatusOK {
		if marked, err := store.MarkConfirmationPending(ctx, s.db, order); err == nil && !marked {
			if out, decided := s.Recovered(ctx, sale, order); decided {
				return out
			}
		}
		return Outcome{Answer: Pending, OrderID: order, Status: "confirmation_pending"}
	}
	if err := s.fact(ctx, sale, order, "order.completed"); err != nil {
		return Outcome{Answer: JournalUnavailable}
	}
	reference, err := uuid.NewRandom()
	if err != nil {
		return Outcome{Step: "mint guest order reference"}
	}
	reference, err = store.CompleteOrder(ctx, s.db, store.Completion{ReservationID: sale.ReservationID, OrderID: order, OrganizerID: sale.OrganizerID,
		BuyerID: sale.BuyerID, SlotID: sale.SlotID, TicketTypeID: sale.TicketTypeID, Quantity: sale.Quantity}, reference)
	if err != nil {
		slog.Default().ErrorContext(ctx, "persist order completion", "err", err)
		return Outcome{Step: "persist completion"}
	}
	s.publishOwed(ctx, order)
	return Outcome{Answer: Completed, OrderID: order, GuestReference: reference, Status: "completed"}
}

// Recovered reads the order again after a guarded write changed no row, and answers from its durable state. decided is
// false when that state still permits the caller's own answer, or when it cannot be read.
//
// A parked order in a status that a checkout resumes is not decided here. The callers come after a charge that was sent,
// and "a charge was sent and its result is unknown" is then the honest answer.
func (s *Service) Recovered(ctx context.Context, sale Sale, order uuid.UUID) (out Outcome, decided bool) {
	state, err := store.ReadCheckoutState(ctx, s.db, order)
	if err != nil {
		return Outcome{}, false
	}
	return s.stored(ctx, sale, order, state)
}

// stored is the one answer for each durable status, for a repeat of the request and for a checkout that lost its write to
// recovery. Two copies of it once disagreed about a parked order (TKT-280).
func (s *Service) stored(ctx context.Context, sale Sale, order uuid.UUID, state store.CheckoutState) (out Outcome, decided bool) {
	switch classify(state.Status) {
	case statusCompleted:
		reference, err := store.GuestReference(ctx, s.db, order)
		if err != nil {
			return Outcome{Answer: IssuancePending}, true
		}
		s.publishOwed(ctx, order)
		return Outcome{Answer: Completed, OrderID: order, GuestReference: reference, Status: "completed"}, true
	case statusTerminal:
		// The status can be durable while the journal does not have order.failed yet: FailCheckout commits first. The fact
		// is sent again before the final answer, because that answer ends the retries that could repair it. A fact that
		// payments has is a replay.
		if err := s.fact(ctx, sale, order, "order.failed"); err != nil {
			return Outcome{Answer: JournalUnavailable}, true
		}
		answer, replay := Declined, true
		if state.Status == "timeout" {
			answer = TimedOut
		}
		return Outcome{Answer: answer, OrderID: order, Status: state.Status, Replay: &replay}, true
	case statusReleasing:
		// The outcome is durable and only the release is outstanding (TKT-116). It is not final for the buyer: the release
		// can still find a confirmed claim. When recovery parked the row, no worker will take it again, so "pending" would
		// promise something that cannot happen.
		if !state.Parked {
			return Outcome{Answer: Pending, OrderID: order, Status: state.Status}, true
		}
		return Outcome{Answer: AwaitingReconciliation, OrderID: order, Status: state.Status}, true
	case statusReconciling:
		return Outcome{Answer: AwaitingReconciliation, OrderID: order, Status: state.Status}, true
	case statusInvalidInstrument:
		// Finished: the claim is gone, and each writer of this status had the order.failed fact acknowledged first.
		return Outcome{Answer: InvalidPaymentToken}, true
	}
	return Outcome{}, false
}

type statusClass int

const (
	statusOpen statusClass = iota // a checkout can still resume the order
	statusCompleted
	statusTerminal
	statusReleasing
	statusReconciling
	statusInvalidInstrument
)

// classify maps each status of the orders CHECK constraint. A new status needs a decision here, or a buyer is told that
// the payment is unknown for an order that ended.
func classify(status string) statusClass {
	switch status {
	case "completed":
		return statusCompleted
	case "declined", "timeout", "refunded":
		return statusTerminal
	case "release_pending":
		return statusReleasing
	case "reconciliation_required":
		return statusReconciling
	case "invalid_instrument":
		return statusInvalidInstrument
	}
	return statusOpen
}

// fact records an order fact and submits it to the journal of payments. The first stored time is the time of the fact, so
// a repeat submits the same bytes.
func (s *Service) fact(ctx context.Context, sale Sale, order uuid.UUID, kind string) error {
	id, occurred, err := store.RecordOrderFact(ctx, s.db, store.StuckOrder{OrderID: order, OrganizerID: sale.OrganizerID, BuyerID: sale.BuyerID,
		Amount: sale.Amount, Currency: sale.Currency}, kind)
	if err != nil {
		return err
	}
	code, _, err := s.call(ctx, http.MethodPost, s.paymentsURL+"/internal/facts", "", map[string]any{
		"fact_id": id, "organizer_id": sale.OrganizerID, "fact_type": kind, "buyer_id": sale.BuyerID, "amount": sale.Amount,
		"currency": sale.Currency, "occurred_at": occurred, "payload": map[string]string{"order_id": order.String()}}, peercred.Payments)
	if err != nil || code != http.StatusOK {
		return errors.New("journal unavailable")
	}
	return nil
}

// publishOwed sends the completion event at once, so that the buyer does not wait for the outbox drainer. The completion
// already owes the event, so a failure here is only a delay and never fails the checkout.
//
// It sends the FROZEN bytes. An envelope that is built again has another time under the same event id.
func (s *Service) publishOwed(ctx context.Context, order uuid.UUID) {
	if s.publisher == nil {
		return
	}
	warn := func(message string, err error) {
		slog.Default().WarnContext(ctx, message, "order_id", order, "err", err)
	}
	eventID, subject, envelope, owed, err := store.FrozenEnvelope(ctx, s.db, order)
	if err != nil {
		warn("read owed completion envelope; left to the outbox drainer", err)
		return
	}
	if !owed {
		return
	}
	if err := s.publisher.PublishRaw(ctx, subject, eventID, envelope); err != nil {
		warn("inline publish of owed completion event failed; left to the outbox drainer", err)
		return
	}
	// This retires only a row that no drainer holds.
	if err := store.MarkPublishedByOrder(ctx, s.db, order); err != nil {
		warn("retire owed completion event after inline publish", err)
	}
}
