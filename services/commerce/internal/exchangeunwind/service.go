// Package exchangeunwind decides whether a wedged exchange may be unwound, and unwinds it.
//
// It is its own package rather than an arm of `internal/recovery`, and that follows the
// decision ADR-062 §1 and ADR-063 §1 each took for their own runner: different eligibility,
// different terminal states, and one state machine serving several lifecycles would be
// readable by nobody. `recovery`'s Payments port carries Void and Refund — compensation
// verbs this must never reach for — so borrowing it would hand the unwind the ability to
// move money in order to ask whether money moved.
//
// THE PAYMENTS PORT IS TWO READ METHODS AND THE NARROWNESS IS THE GUARANTEE. Both bind nothing, call
// no provider, and append no fact; payments documents them as safe for exactly this use. The other
// port releases an inventory hold and moves no money. A
// unit that cannot express a money movement cannot perform one by accident, which is the same
// structural argument ADR-063 §2 makes for `DriveExchange` refusing an unswitched row.
package exchangeunwind

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/google/uuid"

	"ticketing/services/commerce/internal/store"
)

// MoneyEvidence is what payments answered about one deterministic key.
//
// FOUR OUTCOMES, and collapsing them is the defect this type exists to prevent.
// "Absent" is a positive proof that no provider operation was ever bound. "Refused" is a charge
// that Payments recorded as refused for good. "Present" is proof that money moved.
// "Indeterminate" is everything else — a transport failure, a 5xx, a malformed
// body, or an operation bound but not resolved. Only Absent and Refused prove that no money
// moved, and only they permit an unwind; the other two refuse. But they refuse for opposite reasons and an operator needs to know which: Present
// means a charged buyer and a compensation decision nobody has taken, Indeterminate means
// payments could not be asked and the answer is simply not known yet.
type MoneyEvidence int

const (
	// Indeterminate is the ZERO VALUE on purpose. A caller that forgets to set the
	// evidence, or a future branch that falls through without deciding, refuses the unwind
	// rather than permitting it. The guard fails closed by construction, not by discipline.
	Indeterminate MoneyEvidence = iota
	Absent
	Present
	Refused
)

// NoMoneyMoved reports that m proves that no money moved.
func (m MoneyEvidence) NoMoneyMoved() bool { return m == Absent || m == Refused }

func (m MoneyEvidence) String() string {
	switch m {
	case Absent:
		return "absent"
	case Present:
		return "present"
	case Refused:
		return "refused"
	default:
		return "indeterminate"
	}
}

// Payments is the read-only evidence surface. Two methods, deliberately.
//
// The DELTA'S SIGN selects which one to call, because an upgrade and a downgrade record
// their money in different payments tables reached by different endpoints. A check that
// consulted only the operation read would find nothing for every downgrade and unwind a
// buyer who had already been refunded — the failure this split exists to make impossible.
type Payments interface {
	// LookupChargeOperation answers for an upgrade's charge, keyed
	// `exchange-charge:<exchange id>`. The settlement charges the delta to the source order.
	LookupChargeOperation(ctx context.Context, org, sourceOrder uuid.UUID, key string) (MoneyEvidence, error)
	// LookupRefundLeg answers for a downgrade's partial-refund leg, addressed by the SOURCE
	// order's checkout key together with `exchange-refund:<exchange id>`. All three
	// parameters are required by payments: (organizer, source key) identifies a charge that
	// may carry many legs, and only the refund key distinguishes them.
	LookupRefundLeg(ctx context.Context, org uuid.UUID, sourceKey, refundKey string) (MoneyEvidence, error)
}

// Inventory returns the capacity of a target hold. The release is safe to repeat.
type Inventory interface {
	ReleaseHold(ctx context.Context, org, hold uuid.UUID) error
}

// Service is the operator path. It holds no lease, runs on no timer, and is driven only by
// a human running a command.
type Service struct {
	db        *sql.DB
	payments  Payments
	inventory Inventory
}

// New builds the service. Evidence needs only the payments port.
func New(db *sql.DB, p Payments, i Inventory) *Service {
	return &Service{db: db, payments: p, inventory: i}
}

// ChargeKey and RefundKey derive the deterministic payments keys the exchange path used.
// They are the same expressions `exchanges.moveDifference` builds, and they are here rather than
// inlined so the unwind and the settlement cannot drift: if these ever disagree with the
// handler, the unwind asks payments about an operation that does not exist and reads its
// absence as proof of safety.
//
// The charge key also holds the attempt, which the exchange's row has.
func ChargeKey(exchangeID uuid.UUID, attempt int32) string {
	return store.ExchangeChargeKey(exchangeID, attempt)
}
func RefundKey(exchangeID uuid.UUID) string { return store.ExchangeRefundKey(exchangeID) }

// Evidence asks payments whether this exchange's delta moved any money.
//
// The three branches mirror `exchanges.moveDifference` exactly, and that correspondence is the
// correctness argument — the unwind asks about precisely the call the settlement would have
// made:
//
//   - no basis recorded → NOTHING was called. The basis is persisted before the provider
//     (ADR-039 §3c), so an exchange that never recorded one never reached payments. This is
//     proof from ordering, not from a read, and it is the only branch that answers Absent
//     without asking.
//   - delta > 0 → an upgrade charged the key of its current attempt. Earlier attempts were refused.
//   - delta < 0 → a downgrade refunded through `exchange-refund:<id>`.
//   - delta == 0 → an even exchange calls nobody at all.
func (s *Service) Evidence(ctx context.Context, w store.WedgedExchange) (MoneyEvidence, error) {
	if !w.BasisRecorded {
		return Absent, nil
	}
	switch {
	case w.DeltaAmount > 0:
		return s.payments.LookupChargeOperation(ctx, w.OrganizerID, w.SourceOrderID, ChargeKey(w.ID, w.ChargeAttempt))
	case w.DeltaAmount < 0:
		return s.payments.LookupRefundLeg(ctx, w.OrganizerID, w.PaymentSourceKey, RefundKey(w.ID))
	default:
		return Absent, nil
	}
}

// ErrMoneyIndeterminate reports that payments could not be asked, or answered something
// other than a clean absence or a clean presence. Distinct from
// store.ErrExchangeMoneyMoved: that one means the buyer WAS charged, this one means nobody
// knows yet. Retrying later may resolve it; unwinding must not.
var ErrMoneyIndeterminate = errors.New("payments evidence is indeterminate")

// The exchange IS unwound in each case below. Only the first two are results of a command. The other two are causes inside
// ErrTargetNotReleased.
var (
	// ErrTargetNotReleased reports that Commerce could not confirm the release of the target hold. It says nothing about
	// the capacity: inventory can have released the hold before the answer was lost.
	ErrTargetNotReleased = errors.New("the exchange is unwound, but Commerce could not confirm the release of its target hold")
	// ErrTargetKept reports a target hold that another reservation names. The command did not ask inventory to release it
	// (ADR-067 §9). It does not wrap ErrTargetNotReleased, because a repeat cannot help.
	ErrTargetKept = errors.New("the exchange is unwound, but its target hold belongs to another reservation, so it was not released")
	// ErrTargetOwnerUnread is a failed read of the owner. A repeat of the command reads it again.
	ErrTargetOwnerUnread = errors.New("commerce could not read which reservation owns the hold")
	// ErrReleaseRefused is the 409 of inventory, which a confirmed claim gets. The capacity did not change.
	ErrReleaseRefused = errors.New("inventory refused (409) the release")
)

// Unwind is the whole operator act: read the exchange, establish the money fact against
// payments, remove the binding if and only if the answer proves that no money moved, and return
// the target's capacity.
//
// The release comes AFTER the removal. Before it, a settlement that is in flight could still need
// the hold, and only the store's locked check excludes that one. A command that stops between the
// two leaves the hold taken, so a repeat finds the record of the unwind and releases it. Each run first reads which
// reservation owns the hold, and never releases the hold of another reservation.
//
// The read happens BEFORE the transaction and the state is re-checked INSIDE it. Neither
// half is redundant. The payments call cannot happen under a database lock — it is another
// service, and holding the source order's row lock across a network round trip would block
// every checkout for that order on payments' latency. So the honest guarantee is the one
// stated in the store: the evidence was true when it was read, and the write window is one
// transaction wide.
func (s *Service) Unwind(ctx context.Context, org, exchangeID uuid.UUID, reason string) (store.WedgedExchange, MoneyEvidence, error) {
	w, err := store.LoadWedgedExchange(ctx, s.db, org, exchangeID)
	if errors.Is(err, store.ErrExchangeNotFound) {
		hold, unwoundErr := store.UnwoundTargetHold(ctx, s.db, org, exchangeID)
		if unwoundErr != nil {
			return store.WedgedExchange{}, Indeterminate, unwoundErr
		}
		w = store.WedgedExchange{OrganizerID: org, ID: exchangeID, TargetHoldID: hold}
		return w, Indeterminate, s.releaseTarget(ctx, w)
	}
	if err != nil {
		return store.WedgedExchange{}, Indeterminate, err
	}
	evidence, err := s.Evidence(ctx, w)
	if err != nil {
		return w, Indeterminate, fmt.Errorf("%w: %v", ErrMoneyIndeterminate, err)
	}
	switch evidence {
	case Present:
		return w, evidence, fmt.Errorf("%w: %s", store.ErrExchangeMoneyMoved, exchangeID)
	case Absent, Refused:
		// The only branch that proceeds. Written as an explicit case rather than as the
		// default so that a MoneyEvidence value added later refuses until somebody decides
		// what it means.
	default:
		return w, evidence, fmt.Errorf("%w for %s", ErrMoneyIndeterminate, exchangeID)
	}
	hold, err := store.UnwindWedgedExchange(ctx, s.db, org, exchangeID, reason)
	if err != nil {
		return w, evidence, err
	}
	// w is from before the lock. A settlement can have recorded its hold since then, so release the one in the record.
	w.TargetHoldID = hold
	return w, evidence, s.releaseTarget(ctx, w)
}

func (s *Service) releaseTarget(ctx context.Context, w store.WedgedExchange) error {
	if w.TargetHoldID == uuid.Nil {
		return nil
	}
	owned, err := store.ReservationOwnsHold(ctx, s.db, w.OrganizerID, w.ID, w.TargetHoldID)
	if err != nil {
		return fmt.Errorf("%w (hold %s): %w: %w", ErrTargetNotReleased, w.TargetHoldID, ErrTargetOwnerUnread, err)
	}
	if owned {
		return fmt.Errorf("%w (hold %s)", ErrTargetKept, w.TargetHoldID)
	}
	if err := s.inventory.ReleaseHold(ctx, w.OrganizerID, w.TargetHoldID); err != nil {
		return fmt.Errorf("%w (hold %s): %w", ErrTargetNotReleased, w.TargetHoldID, err)
	}
	return nil
}
