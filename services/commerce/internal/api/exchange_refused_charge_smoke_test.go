//go:build smoke

package api

import (
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"ticketing/services/commerce/internal/exchangeunwind"
	commercestore "ticketing/services/commerce/internal/store"
)

// An exchange upgrade whose charge is refused (ADR-039 §3d). The buyer can pay with another card, an operator can close the
// exchange, and no sequence of requests charges twice.

const (
	goodCard      = "pm_good"
	otherGoodCard = "pm_other_good"
	badCard       = "pm_bad"
)

// chargeLedger answers charges and operation reads by the rules of Payments: the first card of a key decides its result
// for good, the same card gets that result again, and another card gets a 409.
type chargeLedger struct {
	// outcomes has the result of each card. A card that it does not name is captured.
	outcomes map[string]string

	// onConflict runs once, when a card finds the key of another one, before the answer.
	onConflict func(recorded map[string]chargeRecord)
	// failedReads is the number of the next operation reads that get a 500.
	failedReads int

	mu       sync.Mutex
	recorded map[string]chargeRecord
	// submissions and reads count every request for a charge and for an operation, also a replay and a conflict.
	submissions, reads int
}

// chargeRecord is one operation. Two outcomes are incomplete evidence: "unresolved" has no result yet, and
// "captured without an amount" is a capture from before Payments stored the amount.
type chargeRecord struct{ card, outcome, order string }

const (
	unresolvedCharge       = "unresolved"
	captureWithoutAnAmount = "captured without an amount"
)

func (l *chargeLedger) serve(w http.ResponseWriter, r *http.Request) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	const factID = "7f1c1f3e-8f53-4b0c-9a51-0f8f0b2f5e11"
	switch {
	case strings.HasSuffix(r.URL.Path, "/internal/charges"):
		l.submissions++
		key, card := r.Header.Get("Idempotency-Key"), bodyField(r, "payment_token")
		record, replay := l.recorded[key]
		if replay && record.card != card {
			if hook := l.onConflict; hook != nil {
				l.onConflict = nil
				hook(l.recorded)
			}
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"error":"idempotency key reused with different request"}`))
			return true
		}
		if !replay {
			outcome := l.outcomes[card]
			if outcome == "" {
				outcome = "captured"
			}
			record = chargeRecord{card, outcome, bodyField(r, "order_id")}
			l.recorded[key] = record
		}
		if record.outcome == "invalid_instrument" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"invalid payment token","code":"invalid_payment_token"}`))
			return true
		}
		if record.outcome == unresolvedCharge {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":"payment unresolved"}`))
			return true
		}
		status := strings.TrimSuffix(record.outcome, " without an amount")
		w.WriteHeader(map[string]int{"captured": 200, "declined": 402, "timeout": 408}[status])
		_, _ = fmt.Fprintf(w, `{"status":%q,"payment_id":%q,"replay":%t}`, status, factID, replay)
		return true
	case strings.HasSuffix(r.URL.Path, "/internal/operations"):
		l.reads++
		if l.failedReads > 0 {
			l.failedReads--
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":"lookup operation"}`))
			return true
		}
		record, found := l.recorded[r.URL.Query().Get("idempotency_key")]
		if !found {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":"operation not found"}`))
			return true
		}
		if record.outcome == unresolvedCharge {
			_, _ = fmt.Fprintf(w, `{"resolved":false,"order_id":%q,"occurred_at":"2026-12-28T10:00:00Z"}`, record.order)
			return true
		}
		captured := ""
		if record.outcome == "captured" {
			captured = `,"captured_amount":1000,"currency":"EUR"`
		}
		_, _ = fmt.Fprintf(w, `{"resolved":true,"order_id":%q,"status":%q,"fact_id":%q,"occurred_at":"2026-12-28T10:00:00Z"%s}`,
			record.order, strings.TrimSuffix(record.outcome, " without an amount"), factID, captured)
		return true
	}
	return false
}

// captures returns the keys that hold money.
func (l *chargeLedger) captures() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Sorted(maps.Keys(maps.Collect(func(yield func(string, bool) bool) {
		for key, record := range l.recorded {
			if strings.HasPrefix(record.outcome, "captured") && !yield(key, true) {
				return
			}
		}
	})))
}

func (l *chargeLedger) charges() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.recorded)
}

// requests returns the number of charge submissions and of operation reads.
func (l *chargeLedger) requests() (submissions, reads int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.submissions, l.reads
}

// upgradeStack is an upgrade of 1000 whose payments follow the ledger. The evidence reads use the production client.
func upgradeStack(t *testing.T, name string, outcomes map[string]string) (*exchangeStack, exchangeFixture, *stubPolicy, *chargeLedger) {
	t.Helper()
	db, ctx := exchangeAPIDB(t)
	f := seedExchangeSource(t, db, ctx, name+"-"+uuid.NewString(), 2, 1000)
	ledger := &chargeLedger{outcomes: outcomes, recorded: map[string]chargeRecord{}}
	policy := &stubPolicy{ledger: ledger}
	policy.catalogUnit.Store(1500)
	s := exchangeStackFor(t, db, f, policy)
	s.server.exchanges.Money = NewMoneyEvidence(exchangeunwind.NewHTTPPayments(s.payments.server.URL, s.token, 5*time.Second))
	return s, f, policy, ledger
}

func chargeAttempt(t *testing.T, db *sql.DB, f exchangeFixture, key string) int32 {
	t.Helper()
	var attempt int32
	if err := db.QueryRow(`SELECT charge_attempt FROM order_exchanges WHERE organizer_id=$1 AND id=$2`,
		f.organizer, commercestore.ExchangeID(f.organizer, key)).Scan(&attempt); err != nil {
		t.Fatal(err)
	}
	return attempt
}

func TestARefusedUpgradeCanBePaidWithAnotherCard(t *testing.T) {
	for outcome, code := range map[string]string{
		"declined": "payment_declined", "timeout": "payment_timeout", "invalid_instrument": "payment_token_refused",
	} {
		t.Run(outcome, func(t *testing.T) {
			s, f, _, ledger := upgradeStack(t, "refused", map[string]string{badCard: outcome})
			key := "refused-1"
			// The same refused card again is a new attempt, and its refusal is the same answer.
			for range 2 {
				status, out := s.exchangeWith(t, f, key, badCard)
				if status != http.StatusPaymentRequired || out["code"] != code || out["error"] == nil || len(out) != 2 {
					t.Fatalf("refused charge = %d %v, want 402 %s", status, out, code)
				}
			}
			if n := s.inventory.count("confirm"); n != 0 {
				t.Errorf("the target was confirmed %d time(s) without money", n)
			}
			holds, prices := s.inventory.count("holds"), s.catalog.count("price-resolution")

			if status, out := s.exchangeWith(t, f, key, goodCard); status != http.StatusOK {
				t.Fatalf("another card = %d %v, want 200", status, out)
			}
			id := commercestore.ExchangeID(f.organizer, key)
			if got, want := ledger.captures(), []string{commercestore.ExchangeChargeKey(id, 2)}; !slices.Equal(got, want) {
				t.Errorf("captures = %v, want %v", got, want)
			}
			if got := chargeAttempt(t, s.db, f, key); got != 2 {
				t.Errorf("charge attempt = %d, want 2, the one that captured", got)
			}
			if s.inventory.count("holds") != holds || s.catalog.count("price-resolution") != prices {
				t.Error("the second card took another hold or another price")
			}
			// A replay after the settlement calls nobody.
			if status, _ := s.exchangeWith(t, f, key, otherGoodCard); status != http.StatusOK || len(ledger.captures()) != 1 {
				t.Errorf("replay = %d with %d captures, want 200 and 1", status, len(ledger.captures()))
			}
		})
	}
}

// Commerce can stop after Payments recorded a refusal and before it starts the next attempt. The next card then finds the
// key of the refused one, and the evidence of the refusal starts the next attempt in the same request. Several requests can
// see that state at the same time, each with its own card. One of them pays.
func TestALostRefusalDoesNotBlockTheNextCardAndChargesOnce(t *testing.T) {
	const key, requests = "lost-refusal-1", 6
	s, f, _, ledger := upgradeStack(t, "lost-refusal", map[string]string{badCard: "declined"})
	if status, _ := s.exchangeWith(t, f, key, badCard); status != http.StatusPaymentRequired {
		t.Fatalf("refused charge = %d, want 402", status)
	}
	if _, err := s.db.Exec(`UPDATE order_exchanges SET charge_attempt=0 WHERE organizer_id=$1`, f.organizer); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	statuses := make([]int, requests)
	for i := range requests {
		wg.Go(func() { statuses[i], _ = s.exchangeWith(t, f, key, fmt.Sprintf("pm_%d", i)) })
	}
	wg.Wait()
	if !slices.Contains(statuses, http.StatusOK) {
		t.Errorf("answers = %v, want one 200", statuses)
	}
	id := commercestore.ExchangeID(f.organizer, key)
	if got, want := ledger.captures(), []string{commercestore.ExchangeChargeKey(id, 1)}; !slices.Equal(got, want) {
		t.Errorf("captures = %v, want %v: the buyer pays once", got, want)
	}
	if got := chargeAttempt(t, s.db, f, key); got != 1 {
		t.Errorf("charge attempt = %d, want 1", got)
	}
}

// A slow request still has attempt 0, which was refused. While it waits, another card pays under attempt 1. The slow request
// moves to attempt 1 and finds the money there. It must stop: the refusal of attempt 0 says nothing about attempt 1.
func TestASlowRequestDoesNotChargeAfterTheAttemptThatCaptured(t *testing.T) {
	const key = "slow-1"
	s, f, _, ledger := upgradeStack(t, "slow", map[string]string{badCard: "declined"})
	if status, _ := s.exchangeWith(t, f, key, badCard); status != http.StatusPaymentRequired {
		t.Fatalf("refused charge = %d, want 402", status)
	}
	if _, err := s.db.Exec(`UPDATE order_exchanges SET charge_attempt=0 WHERE organizer_id=$1`, f.organizer); err != nil {
		t.Fatal(err)
	}
	paid := commercestore.ExchangeChargeKey(commercestore.ExchangeID(f.organizer, key), 1)
	ledger.onConflict = func(recorded map[string]chargeRecord) {
		recorded[paid] = chargeRecord{goodCard, "captured", f.order.String()}
		if _, err := s.db.Exec(`UPDATE order_exchanges SET charge_attempt=1 WHERE organizer_id=$1`, f.organizer); err != nil {
			t.Error(err)
		}
	}
	if status, out := s.exchangeWith(t, f, key, otherGoodCard); status != http.StatusBadGateway {
		t.Errorf("slow request = %d %v, want 502", status, out)
	}
	if got := ledger.captures(); !slices.Equal(got, []string{paid}) {
		t.Errorf("captures = %v, want only %s", got, paid)
	}
	if got := chargeAttempt(t, s.db, f, key); got != 1 {
		t.Errorf("charge attempt = %d, want 1, the one that captured", got)
	}
}

// A 409 from Payments starts a new attempt only when the key has a refusal. Here it has the buyer's money.
func TestAnotherCardAfterACaptureDoesNotChargeAgain(t *testing.T) {
	const key = "captured-1"
	s, f, policy, ledger := upgradeStack(t, "captured", nil)
	policy.factsFail.Store(true)
	if status, _ := s.exchangeWith(t, f, key, goodCard); status != http.StatusServiceUnavailable {
		t.Fatalf("interrupted exchange = %d, want 503", status)
	}
	policy.factsFail.Store(false)
	if status, out := s.exchangeWith(t, f, key, otherGoodCard); status != http.StatusBadGateway {
		t.Errorf("another card after the capture = %d %v, want 502", status, out)
	}
	if got := ledger.charges(); got != 1 {
		t.Errorf("payments has %d charges, want 1", got)
	}
	if status, _ := s.exchangeWith(t, f, key, goodCard); status != http.StatusOK || len(ledger.captures()) != 1 {
		t.Errorf("the first card again = %d with %d captures, want 200 and 1", status, len(ledger.captures()))
	}
}

// The buyer can use a source ticket between the refusal and the next card. The money must not move then, because Access
// would refuse the switch.
func TestTheNextCardIsNotChargedForAnAdmittedSource(t *testing.T) {
	const key = "admitted-after-refusal-1"
	s, f, policy, ledger := upgradeStack(t, "admitted-after-refusal", map[string]string{badCard: "declined"})
	if status, _ := s.exchangeWith(t, f, key, badCard); status != http.StatusPaymentRequired {
		t.Fatalf("refused charge = %d, want 402", status)
	}
	policy.admissionBody.Store(`{"admitted":true,"issued_count":2}`)
	status, out := s.exchangeWith(t, f, key, goodCard)
	if status != http.StatusConflict || out["code"] != "source_tickets_already_admitted" {
		t.Errorf("next card = %d %v, want 409 source_tickets_already_admitted", status, out)
	}
	if got := ledger.charges(); got != 1 {
		t.Errorf("payments has %d charges, want only the refused one", got)
	}
}

// An operator closes the exchange of a buyer who does not pay with another card. The source order is free again and the
// target's capacity comes back, also when inventory is down at first. That holds for the refusal that Commerce recorded and
// for the one that only Payments has.
func TestARefusedUpgradeCanBeUnwound(t *testing.T) {
	for name, tc := range map[string]struct {
		attempt  int32
		evidence exchangeunwind.MoneyEvidence
	}{
		"recorded refusal": {1, exchangeunwind.Absent},
		"lost refusal":     {0, exchangeunwind.Refused},
	} {
		t.Run(name, func(t *testing.T) {
			const key = "unwind-refused-1"
			s, f, policy, _ := upgradeStack(t, "unwind-refused", map[string]string{badCard: "declined"})
			if status, _ := s.exchangeWith(t, f, key, badCard); status != http.StatusPaymentRequired {
				t.Fatalf("refused charge = %d, want 402", status)
			}
			if _, err := s.db.Exec(`UPDATE order_exchanges SET charge_attempt=$2, settling_at=now()-interval '1 hour',
				settling_attempted_at=now()-interval '1 hour' WHERE organizer_id=$1`, f.organizer, tc.attempt); err != nil {
				t.Fatal(err)
			}
			ctx, id := t.Context(), commercestore.ExchangeID(f.organizer, key)
			hold := uuid.NewSHA1(uuid.NameSpaceOID, fmt.Appendf(nil, "stub-hold:%s:%d", f.organizer, 1)).String()
			unwind := func() (exchangeunwind.MoneyEvidence, error) {
				_, evidence, err := exchangeunwind.New(s.db,
					exchangeunwind.NewHTTPPayments(s.payments.server.URL, s.token, 5*time.Second),
					exchangeunwind.NewHTTPInventory(s.inventory.server.URL, s.token, 5*time.Second)).
					Unwind(ctx, f.organizer, id, "the buyer has no other card")
				return evidence, err
			}

			policy.releaseFails.Store(true)
			evidence, err := unwind()
			if evidence != tc.evidence || !errors.Is(err, exchangeunwind.ErrTargetNotReleased) {
				t.Fatalf("unwind without inventory: evidence %s, err %v; want %s and ErrTargetNotReleased", evidence, err, tc.evidence)
			}
			if s.exchangeRowExists(t, ctx, f.organizer, key) || policy.claims.state(hold) != "finalizing" {
				t.Fatalf("the exchange must be gone and its hold still taken; hold is %s", policy.claims.state(hold))
			}
			policy.releaseFails.Store(false)
			for range 2 { // the second repeat finds a released hold
				if _, err := unwind(); err != nil {
					t.Fatalf("the repeat: %v", err)
				}
			}
			if got := policy.claims.state(hold); got != "released" {
				t.Errorf("target hold = %s, want released", got)
			}
			var recorded int32
			if err := s.db.QueryRow(`SELECT pre_charge_attempt FROM order_exchange_unwinds WHERE exchange_id=$1`, id).Scan(&recorded); err != nil || recorded != tc.attempt {
				t.Errorf("recorded attempt = %d (%v), want %d in one record", recorded, err, tc.attempt)
			}
			if _, err := commercestore.BindOrderRefund(ctx, s.db, commercestore.RefundRequest{
				OrderID: f.order, OrganizerID: f.organizer, Quantity: 1, IdempotencyKey: "refund-" + key, Actor: "a", Reason: "r",
			}); err != nil {
				t.Errorf("the source order cannot be refunded: %v", err)
			}
			_, _ = s.db.Exec(`DELETE FROM order_refunds WHERE order_id=$1`, f.order)
			_, _ = s.db.Exec(`DELETE FROM order_exchange_unwinds WHERE exchange_id=$1`, id)
		})
	}
}
