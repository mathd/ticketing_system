//go:build smoke

package api

import (
	"errors"
	"net/http"
	"slices"
	"testing"

	"github.com/google/uuid"

	"ticketing/services/commerce/internal/exchanges"
	"ticketing/services/commerce/internal/exchangeunwind"
	"ticketing/services/commerce/internal/peerevidence"
	commercestore "ticketing/services/commerce/internal/store"
)

// No request sends the charge of a new attempt without an admission answer that comes after the proof for that attempt
// (TKT-734, ADR-039 §3d). Each test here counts the charges, the evidence reads and the admission reads, so that an earlier
// stop cannot make it pass.

const admittedSource = `{"admitted":true,"issued_count":2}`

// wantCalls asserts the charge submissions and the evidence reads in total, and the admission reads since the last reset.
func (s *exchangeStack) wantCalls(t *testing.T, ledger *chargeLedger, name string, submissions, evidence, admissions int) {
	t.Helper()
	gotSubmissions, gotEvidence := ledger.requests()
	if got := s.access.count("admission"); gotSubmissions != submissions || gotEvidence != evidence || got != admissions {
		t.Errorf("%s: %d charge submission(s), %d evidence read(s) and %d admission read(s), want %d, %d and %d",
			name, gotSubmissions, gotEvidence, got, submissions, evidence, admissions)
	}
}

func (s *exchangeStack) setChargeAttempt(t *testing.T, f exchangeFixture, attempt int32) {
	t.Helper()
	if _, err := s.db.Exec(`UPDATE order_exchanges SET charge_attempt=$2 WHERE organizer_id=$1`, f.organizer, attempt); err != nil {
		t.Error(err)
	}
}

// lastSettlingAttempt reads the marker that each settlement writes again before its charge.
func (s *exchangeStack) lastSettlingAttempt(t *testing.T, f exchangeFixture) (at string) {
	t.Helper()
	if err := s.db.QueryRow(`SELECT coalesce(settling_attempted_at::text,'none') FROM order_exchanges WHERE organizer_id=$1`, f.organizer).Scan(&at); err != nil {
		t.Fatal(err)
	}
	return at
}

// refusedUpgrade is an upgrade whose first card was declined. The counter is at attempt.
func refusedUpgrade(t *testing.T, key string, attempt int32) (*exchangeStack, exchangeFixture, *stubPolicy, *chargeLedger) {
	t.Helper()
	s, f, policy, ledger := upgradeStack(t, key, map[string]string{badCard: "declined"})
	if status, out := s.exchangeWith(t, f, key, badCard); status != http.StatusPaymentRequired {
		t.Fatalf("refused charge = %d %v, want 402", status, out)
	}
	s.setChargeAttempt(t, f, attempt)
	s.access.reset()
	return s, f, policy, ledger
}

// The source was used. A repeated upgrade whose evidence is not known must not go on, because its charge could be a new one.
// It stops before the finalize, the marker and the charge.
func TestAnUpgradeNeedsKnownEvidence(t *testing.T) {
	const unresolved = "exchange settlement unresolved"
	for _, tc := range []struct {
		name    string
		attempt int32
	}{{"lost refusal", 0}, {"advanced counter", 1}} {
		t.Run(tc.name, func(t *testing.T) {
			const key = "known-evidence"
			s, f, policy, ledger := refusedUpgrade(t, key, tc.attempt)
			policy.admissionBody.Store(admittedSource)
			ledger.failedReads = 1
			finalized, marker := s.inventory.count("finalize"), s.lastSettlingAttempt(t, f)

			status, out := s.exchangeWith(t, f, key, goodCard)
			answers(t, "after a failed read", status, out, http.StatusBadGateway, unresolved, "")
			s.wantCalls(t, ledger, "after a failed read", 1, 1, 0)
			if got := s.inventory.count("finalize"); got != finalized {
				t.Errorf("%d finalize call(s) after a failed read, want %d", got, finalized)
			}
			if got := s.lastSettlingAttempt(t, f); got != marker {
				t.Errorf("the settling marker changed from %s to %s", marker, got)
			}

			status, out = s.exchangeWith(t, f, key, goodCard)
			answers(t, "the repeat", status, out, http.StatusConflict, alreadyAdmitted, "source_tickets_already_admitted")
			s.wantCalls(t, ledger, "the repeat", 1, 2, 1)
			if got := ledger.captures(); len(got) != 0 {
				t.Errorf("captures = %v, want none", got)
			}
		})
	}

	// These two stop before the first charge, so the basis comes from a request whose target was not finalized.
	basisOnly := func(t *testing.T, key string) (*exchangeStack, exchangeFixture, *chargeLedger) {
		t.Helper()
		s, f, policy, ledger := upgradeStack(t, key, nil)
		policy.finalizeFails.Store(true)
		if status, out := s.exchangeWith(t, f, key, goodCard); status != http.StatusConflict {
			t.Fatalf("first request = %d %v, want 409 before the charge", status, out)
		}
		policy.finalizeFails.Store(false)
		policy.admissionBody.Store(admittedSource)
		s.access.reset()
		s.inventory.reset()
		return s, f, ledger
	}
	stopped := func(t *testing.T, s *exchangeStack, f exchangeFixture) {
		t.Helper()
		if n, marker := s.inventory.count("finalize"), s.lastSettlingAttempt(t, f); n != 0 || marker != "none" {
			t.Errorf("%d finalize call(s) and the settling marker %s, want 0 and none", n, marker)
		}
	}
	// TKT-586. Payments holds a capture under this exchange's charge key that belongs to another order. It does not prove a
	// movement here, and it does not prove none.
	t.Run("another order's capture", func(t *testing.T) {
		const key = "other-owner"
		s, f, ledger := basisOnly(t, key)
		exchange := commercestore.ExchangeID(f.organizer, key)
		chargeKey := exchangeunwind.ChargeKey(exchange, 0)
		ask := func(owner uuid.UUID) (exchangeunwind.MoneyEvidence, error) {
			ledger.recorded[chargeKey] = chargeRecord{otherGoodCard, "captured", owner.String()}
			return s.server.exchanges.Money.MoneyEvidence(t.Context(), commercestore.Exchange{
				OrganizerID: f.organizer, SourceOrderID: f.order, ID: exchange, DeltaAmount: 1000})
		}
		if got, err := ask(f.order); got != exchangeunwind.Present || err != nil {
			t.Errorf("evidence for the source order = %v, want %v; err = %v", got, exchangeunwind.Present, err)
		}
		if got, err := ask(uuid.New()); got != exchangeunwind.Indeterminate || !errors.Is(err, peerevidence.ErrOtherOrder) {
			t.Errorf("evidence for another order's capture = %v, want %v; err = %v", got, exchangeunwind.Indeterminate, err)
		}
		status, out := s.exchangeWith(t, f, key, goodCard)
		answers(t, "with another owner", status, out, http.StatusBadGateway, unresolved, "")
		s.wantCalls(t, ledger, "with another owner", 0, 3, 0)
		stopped(t, s, f)
	})
	t.Run("nil reader", func(t *testing.T) {
		const key = "nil-reader"
		s, f, ledger := basisOnly(t, key)
		s.server.exchanges.Money = nil
		status, out := s.exchangeWith(t, f, key, goodCard)
		answers(t, "without a reader", status, out, http.StatusBadGateway, unresolved, "")
		s.wantCalls(t, ledger, "without a reader", 0, 0, 0)
		stopped(t, s, f)
	})
}

// A first request asked Access before its bind. Meanwhile another request with the same key is refused, so the current
// attempt is a new one, and somebody uses a source ticket. The late request must ask again.
func TestALateFirstRequestAsksAgain(t *testing.T) {
	for name, statement := range map[string]string{
		"late bind":  "SELECT o.status, o.idempotency_key, r.id, r.buyer_id, r.hold_id, r.slot_id, r.quantity",
		"late basis": "SET target_hold_id",
	} {
		t.Run(name, func(t *testing.T) {
			const key = "late-first-request"
			s, f, policy, ledger := upgradeStack(t, key, map[string]string{badCard: "declined"})
			policy.replayHolds.Store(true)
			gated, points := pausingDBAt(t, "", statement)
			slow := *s.server.exchanges
			slow.DB = gated
			late := start(func() error { _, err := slow.Exchange(t.Context(), exchangeOf(f, key, goodCard)); return err })
			points[0].await(t, late)

			var refused exchanges.ChargeRefused
			if _, err := s.server.exchanges.Exchange(t.Context(), exchangeOf(f, key, badCard)); !errors.As(err, &refused) {
				t.Fatalf("the other request = %v, want a refused charge", err)
			}
			if got := chargeAttempt(t, s.db, f, key); got != 1 {
				t.Fatalf("charge attempt = %d, want 1", got)
			}
			policy.admissionBody.Store(admittedSource)
			points[0].release()
			if err := late.wait(t, "the late request"); !errors.Is(err, exchanges.ErrAlreadyAdmitted) {
				t.Errorf("the late request = %v, want ErrAlreadyAdmitted", err)
			}
			if got := ledger.captures(); len(got) != 0 {
				t.Errorf("captures = %v, want none", got)
			}
			// One submission is the refused one. Each request asks Access first, and the late one asks again.
			s.wantCalls(t, ledger, "both requests", 1, 1, 3)
		})
	}
}

// Payments can record the refusal of an attempt while a repeat is in flight. The repeat finds it at the 409, and that
// refusal starts the next attempt only after Access answers.
func TestTheNextAttemptNeedsAnAdmissionAnswer(t *testing.T) {
	for _, tc := range []struct {
		name           string
		status         int64
		body           string
		code           int
		message, coded string
	}{
		{"admitted", 200, admittedSource, 409, alreadyAdmitted, "source_tickets_already_admitted"},
		{"not issued", 200, `{"admitted":false,"issued_count":1}`, 503, "source tickets are not issued yet", ""},
		{"failed", 500, `{"error":"read admission"}`, 502, "access admission unavailable", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const key = "refused-at-the-409"
			s, f, policy, ledger := upgradeStack(t, key, map[string]string{badCard: unresolvedCharge})
			if status, out := s.exchangeWith(t, f, key, badCard); status != http.StatusBadGateway {
				t.Fatalf("charge without a result = %d %v, want 502", status, out)
			}
			s.access.reset()
			policy.admissionStatus.Store(tc.status)
			policy.admissionBody.Store(tc.body)
			ledger.onConflict = func(recorded map[string]chargeRecord) {
				for charge, record := range recorded {
					recorded[charge] = chargeRecord{record.card, "declined", record.order}
				}
			}
			status, out := s.exchangeWith(t, f, key, goodCard)
			answers(t, "the next card", status, out, tc.code, tc.message, tc.coded)
			// The first evidence read is incomplete, and the second one comes after the 409.
			s.wantCalls(t, ledger, "the next card", 2, 2, 1)
			if got := ledger.captures(); len(got) != 0 {
				t.Errorf("captures = %v, want none", got)
			}
			if got := chargeAttempt(t, s.db, f, key); got != 0 {
				t.Errorf("charge attempt = %d, want 0: nobody permitted the next one", got)
			}
		})
	}

	// The request proved that attempt 0 was refused. While it starts attempt 1, two other requests go past that attempt. It has
	// no proof about attempt 2, so it does not charge it.
	t.Run("skipped attempt", func(t *testing.T) {
		const key = "skipped-attempt"
		s, f, policy, ledger := refusedUpgrade(t, key, 0)
		gated, points := pausingDBAt(t, "", "SET charge_attempt=charge_attempt+1")
		slow := *s.server.exchanges
		slow.DB = gated
		request := exchangeOf(f, key, goodCard)
		request.Actor, request.Reason = "support@example.test", "wrong ticket type" // the terms of exchangeWith
		late := start(func() error { _, err := slow.Exchange(t.Context(), request); return err })
		points[0].await(t, late)
		id := commercestore.ExchangeID(f.organizer, key)
		ledger.mu.Lock()
		ledger.recorded[commercestore.ExchangeChargeKey(id, 1)] = chargeRecord{badCard, "declined", f.order.String()}
		ledger.mu.Unlock()
		s.setChargeAttempt(t, f, 2)
		policy.admissionBody.Store(admittedSource)
		points[0].release()
		if err := late.wait(t, "the late request"); !errors.Is(err, exchanges.ErrUnresolved) {
			t.Errorf("the late request = %v, want ErrUnresolved", err)
		}
		if got := ledger.captures(); len(got) != 0 {
			t.Errorf("captures = %v, want none", got)
		}
		// The refused charge, and the charge of attempt 0 with another card. Access answers the repeat and the refusal.
		s.wantCalls(t, ledger, "all requests", 2, 2, 2)
		if got := chargeAttempt(t, s.db, f, key); got != 2 {
			t.Errorf("charge attempt = %d, want 2", got)
		}
	})
}

// A first charge can also get a 409. Only a recorded refusal of this exchange starts the next attempt.
func TestAFirstChargeConflictNeedsARefusal(t *testing.T) {
	for _, tc := range []struct {
		name, outcome string
		owner         func(exchangeFixture) uuid.UUID
		failedReads   int
	}{
		{"another owner", "captured", func(exchangeFixture) uuid.UUID { return uuid.New() }, 0},
		{"a failed read", "declined", func(f exchangeFixture) uuid.UUID { return f.order }, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const key = "first-conflict"
			s, f, _, ledger := upgradeStack(t, key, nil)
			charge := commercestore.ExchangeChargeKey(commercestore.ExchangeID(f.organizer, key), 0)
			ledger.recorded[charge] = chargeRecord{badCard, tc.outcome, tc.owner(f).String()}
			ledger.failedReads = tc.failedReads
			status, out := s.exchangeWith(t, f, key, goodCard)
			answers(t, "the first charge", status, out, http.StatusBadGateway, "exchange settlement unresolved", "")
			s.wantCalls(t, ledger, "the first charge", 1, 1, 1)
			if got := chargeAttempt(t, s.db, f, key); got != 0 {
				t.Errorf("charge attempt = %d, want 0", got)
			}
			if got := ledger.charges(); got != 1 {
				t.Errorf("payments has %d charges, want only the one that was there", got)
			}
		})
	}
}

// The buyer paid, and somebody used a source ticket before the exchange settled. The original card finishes the exchange
// without an admission read, because that charge is not a new one.
func TestACaptureSettlesForAUsedSource(t *testing.T) {
	for _, tc := range []struct {
		name, outcome string
		failedReads   int
	}{
		{"present", "captured", 0},
		{"captured without an amount", captureWithoutAnAmount, 0},
		{"after one failed read", "captured", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const key = "used-source"
			s, f, policy, ledger := upgradeStack(t, key, map[string]string{goodCard: tc.outcome})
			policy.factsFail.Store(true)
			if status, out := s.exchangeWith(t, f, key, goodCard); status != http.StatusServiceUnavailable {
				t.Fatalf("interrupted exchange = %d %v, want 503", status, out)
			}
			policy.factsFail.Store(false)
			policy.admissionBody.Store(admittedSource)
			s.access.reset()
			ledger.failedReads = tc.failedReads
			for range tc.failedReads {
				status, out := s.exchangeWith(t, f, key, goodCard)
				answers(t, "after a failed read", status, out, http.StatusBadGateway, "exchange settlement unresolved", "")
			}
			if status, out := s.exchangeWith(t, f, key, goodCard); status != http.StatusOK {
				t.Errorf("the original card again = %d %v, want 200", status, out)
			}
			s.wantCalls(t, ledger, "the original card", 2, 1+tc.failedReads, 0)
			id := commercestore.ExchangeID(f.organizer, key)
			if got, want := ledger.captures(), []string{commercestore.ExchangeChargeKey(id, 0)}; !slices.Equal(got, want) {
				t.Errorf("captures = %v, want %v", got, want)
			}
		})
	}
}
