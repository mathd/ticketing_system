//go:build smoke

package api

import (
	"context"
	"errors"
	"math"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"ticketing/services/commerce/internal/exchanges"
	"ticketing/services/commerce/internal/exchangeunwind"
	"ticketing/services/commerce/internal/peercred"
	commercestore "ticketing/services/commerce/internal/store"
)

// peerCall is one request of the exchange service to another service.
type peerCall struct {
	path, key string
	body      map[string]any
}

type peerCalls struct {
	mu   sync.Mutex
	list []peerCall
}

func (c *peerCalls) to(suffix string) []peerCall {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []peerCall
	for _, call := range c.list {
		if strings.HasSuffix(call.path, suffix) {
			out = append(out, call)
		}
	}
	return out
}

// watchPeers records each request of the exchange service. After the first request to a path that ends with `after`, it
// runs then, before the service sees the answer.
func watchPeers(s *exchangeStack, after string, then func()) *peerCalls {
	calls, real := &peerCalls{}, s.server.exchanges.Call
	var acted atomic.Bool
	s.server.exchanges.Call = func(ctx context.Context, method, url, key string, in any, kind peercred.Kind) (int, []byte, error) {
		path, _, _ := strings.Cut(url, "?")
		body, _ := in.(map[string]any)
		calls.mu.Lock()
		calls.list = append(calls.list, peerCall{path, key, body})
		calls.mu.Unlock()
		code, out, err := real(ctx, method, url, key, in, kind)
		if after != "" && strings.HasSuffix(path, after) && acted.CompareAndSwap(false, true) {
			then()
		}
		return code, out, err
	}
	return calls
}

func exchangeOf(f exchangeFixture, key, card string) exchanges.Request {
	return exchanges.Request{PaymentToken: card, ExchangeRequest: commercestore.ExchangeRequest{SourceOrderID: f.order, OrganizerID: f.organizer,
		TargetTicketTypeID: f.targetType, IdempotencyKey: key, Actor: "staff:amy", Reason: "buyer request"}}
}

// The target hold comes before the bind. When the bind fails, the hold is returned, except when another request has this
// exchange: then it is that request's hold too.
func TestAFailedBindReturnsOnlyItsOwnTargetHold(t *testing.T) {
	for _, tc := range []struct {
		name         string
		meanwhile    func(*testing.T, *exchangeStack, exchangeFixture, string)
		message      string
		wantReleases int
	}{
		{"the order was refunded", func(t *testing.T, s *exchangeStack, f exchangeFixture, _ string) {
			if _, err := s.db.Exec(`UPDATE orders SET status='refunded' WHERE id=$1`, f.order); err != nil {
				t.Error(err)
			}
		}, "only a completed, unreversed order can be exchanged", 1},
		{"another request has the key", func(t *testing.T, s *exchangeStack, f exchangeFixture, key string) {
			f.targetType = uuid.New()
			if _, err := s.server.exchanges.Exchange(t.Context(), exchangeOf(f, key, "")); err != nil {
				t.Error(err)
			}
		}, "exchange conflicts with an existing request", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, ctx := exchangeAPIDB(t)
			key := "bind-fails-" + uuid.NewString()
			f := seedExchangeSource(t, db, ctx, key, 2, 2500)
			policy := &stubPolicy{}
			policy.catalogUnit.Store(2500)
			s := exchangeStackFor(t, db, f, policy)
			calls := watchPeers(s, "/holds", func() { tc.meanwhile(t, s, f, key) })
			code, body := s.exchange(t, f, key)
			if code != http.StatusConflict || body["error"] != tc.message {
				t.Errorf("exchange = %d %v, want 409 %s", code, body, tc.message)
			}
			if got := len(calls.to("/release")); got != tc.wantReleases {
				t.Errorf("%d release(s) of the target, want %d", got, tc.wantReleases)
			}
		})
	}
}

// A repeat settles from the basis and skips the checks of a first request, so settle must ask for the card itself.
func TestARepeatedUpgradeStillNeedsACard(t *testing.T) {
	db, ctx := exchangeAPIDB(t)
	key := "card-" + uuid.NewString()
	f := seedExchangeSource(t, db, ctx, key, 2, 2500)
	policy := &stubPolicy{}
	policy.catalogUnit.Store(3000)
	policy.finalizeFails.Store(true)
	s := exchangeStackFor(t, db, f, policy)
	if _, err := s.server.exchanges.Exchange(ctx, exchangeOf(f, key, "fake-ok")); !errors.Is(err, exchanges.ErrTargetUnavailable) {
		t.Fatalf("first request = %v, want ErrTargetUnavailable after the basis", err)
	}
	policy.finalizeFails.Store(false)
	if _, err := s.server.exchanges.Exchange(ctx, exchangeOf(f, key, "  ")); !errors.Is(err, exchanges.ErrNeedsInstrument) {
		t.Errorf("repeat without a card = %v, want ErrNeedsInstrument", err)
	}
	if n := s.payments.count("charge-submissions"); n != 0 {
		t.Errorf("%d charge(s) without a card", n)
	}
}

func TestAnExchangeTotalThatCannotBeStoredStopsBeforeTheTargetIsFinalized(t *testing.T) {
	db, ctx := exchangeAPIDB(t)
	key := "range-" + uuid.NewString()
	f := seedExchangeSource(t, db, ctx, key, 2, 2500)
	if _, err := db.ExecContext(ctx, `UPDATE reservations SET total_amount=$2 WHERE id=$1`, f.reservation, int64(math.MaxInt64)); err != nil {
		t.Fatal(err)
	}
	policy := &stubPolicy{}
	policy.catalogUnit.Store(2600)
	s := exchangeStackFor(t, db, f, policy)
	if _, err := s.server.exchanges.Exchange(ctx, exchangeOf(f, key, "fake-ok")); !errors.Is(err, exchanges.ErrTotalOutOfRange) {
		t.Errorf("exchange = %v, want ErrTotalOutOfRange", err)
	}
	if f, c := s.inventory.count("finalize"), s.payments.count("charge-submissions"); f != 0 || c != 0 {
		t.Errorf("finalize calls = %d, charges = %d, want none", f, c)
	}
}

// An operator can unwind the exchange until the settling marker. The money must not move for a row that is gone.
func TestAnExchangeUnwoundBeforeTheMoneyMovesNoMoney(t *testing.T) {
	db, ctx := exchangeAPIDB(t)
	key := "unwound-" + uuid.NewString()
	f := seedExchangeSource(t, db, ctx, key, 2, 2500)
	policy := &stubPolicy{}
	policy.catalogUnit.Store(3000)
	s := exchangeStackFor(t, db, f, policy)
	watchPeers(s, "/finalize", func() {
		if err := commercestore.UnwindWedgedExchange(ctx, db, f.organizer, commercestore.ExchangeID(f.organizer, key), "operator"); err != nil {
			t.Error(err)
		}
	})
	if _, err := s.server.exchanges.Exchange(ctx, exchangeOf(f, key, "fake-ok")); !errors.Is(err, exchanges.ErrUnwoundWhileSettling) {
		t.Errorf("exchange = %v, want ErrUnwoundWhileSettling", err)
	}
	if n := s.payments.count("charge-submissions"); n != 0 {
		t.Errorf("%d charge(s) for an exchange that no longer exists", n)
	}
}

// A downgrade refunds exactly the difference against the charge of the SOURCE order. A refund that ended without money is
// final, and the caller must learn it.
func TestADowngradeRefundsTheDifferenceAgainstTheSourceCharge(t *testing.T) {
	for _, terminal := range []bool{false, true} {
		db, ctx := exchangeAPIDB(t)
		key, sourceKey := "down-"+uuid.NewString(), "source-"+uuid.NewString()
		f := seedExchangeSource(t, db, ctx, sourceKey, 2, 2500)
		policy := &stubPolicy{}
		policy.catalogUnit.Store(2000)
		policy.terminalRefund.Store(terminal)
		s := exchangeStackFor(t, db, f, policy)
		calls := watchPeers(s, "", nil)
		code, body := s.exchange(t, f, key)
		if !terminal && code != http.StatusOK {
			t.Errorf("downgrade = %d %v, want 200", code, body)
		}
		if terminal && (code != http.StatusUnprocessableEntity || body["code"] != "provider_refund_failed") {
			t.Errorf("downgrade with a failed refund = %d %v, want 422 provider_refund_failed", code, body)
		}
		refunds := calls.to("/internal/psp/partial-refund")
		want := "exchange-refund:" + commercestore.ExchangeID(f.organizer, key).String()
		if len(refunds) != 1 || refunds[0].body["idempotency_key"] != sourceKey || refunds[0].body["refund_key"] != want || refunds[0].body["amount"] != int64(1000) {
			t.Errorf("refunds = %+v, want one of 1000 against %s under %s", refunds, sourceKey, want)
		}
	}
}

// The journal compares the whole fact with a repeat. So its time comes from the exchange and not from the clock.
func TestTheFactsOfAnExchangeKeepTheirTimeOnARepeat(t *testing.T) {
	db, ctx := exchangeAPIDB(t)
	key := "facts-" + uuid.NewString()
	f := seedExchangeSource(t, db, ctx, key, 2, 2500)
	policy := &stubPolicy{}
	policy.catalogUnit.Store(2500)
	policy.factsFail.Store(true)
	s := exchangeStackFor(t, db, f, policy)
	calls := watchPeers(s, "", nil)
	if code, body := s.exchange(t, f, key); code != http.StatusServiceUnavailable {
		t.Fatalf("exchange without a journal = %d %v, want 503", code, body)
	}
	policy.factsFail.Store(false)
	if code, body := s.exchange(t, f, key); code != http.StatusOK {
		t.Fatalf("repeat = %d %v, want 200", code, body)
	}
	var created time.Time
	if err := db.QueryRowContext(ctx, `SELECT created_at FROM order_exchanges WHERE organizer_id=$1`, f.organizer).Scan(&created); err != nil {
		t.Fatal(err)
	}
	facts := calls.to("/internal/facts")
	if len(facts) != 3 {
		t.Fatalf("%d fact submissions, want the refused one and both of the repeat", len(facts))
	}
	for _, fact := range facts {
		if at, err := time.Parse(time.RFC3339Nano, fact.body["occurred_at"].(string)); err != nil || !at.Equal(created) {
			t.Errorf("%v at %v, want %v (err %v)", fact.body["fact_type"], fact.body["occurred_at"], created, err)
		}
	}
}

// Two requests with one key can both have a new price. The basis in the database decides, or the buyer would pay one
// price and get an order with the other.
func TestTheBasisThatWasStoredFirstDecidesTheMoney(t *testing.T) {
	db, ctx := exchangeAPIDB(t)
	key := "basis-" + uuid.NewString()
	f := seedExchangeSource(t, db, ctx, key, 2, 2500)
	policy := &stubPolicy{}
	policy.catalogUnit.Store(2600)
	s := exchangeStackFor(t, db, f, policy)
	calls := watchPeers(s, "", nil)
	slow := *s.server.exchanges
	gated, arrived, release := pausingDB(t, "SET target_hold_id")
	slow.DB = gated
	done := make(chan error, 1)
	go func() { _, err := slow.Exchange(ctx, exchangeOf(f, key, "fake-ok")); done <- err }()
	select {
	case <-arrived:
	case err := <-done:
		t.Fatalf("the first request ended before its basis: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("the first request never reached its basis")
	}
	policy.catalogUnit.Store(3000)
	if result, err := s.server.exchanges.Exchange(ctx, exchangeOf(f, key, "fake-ok")); err != nil || result.Exchange.DeltaAmount != 1000 {
		t.Fatalf("second request = %+v err=%v, want a difference of 1000", result, err)
	}
	release()
	if err := <-done; err != nil {
		t.Errorf("first request = %v", err)
	}
	for _, charge := range calls.to("/internal/charges") {
		if charge.body["amount"] != int64(1000) {
			t.Errorf("charge of %v, want only 1000: the stored basis", charge.body["amount"])
		}
	}
}

// Nothing associates a ticket with a seat, so an exchange cannot say which seat leaves (TKT-164).
func TestASeatedSourceIsRefusedBeforeAnythingIsHeld(t *testing.T) {
	db, ctx := exchangeAPIDB(t)
	key := "seated-" + uuid.NewString()
	f := seedExchangeSource(t, db, ctx, key, 2, 2500)
	policy := &stubPolicy{}
	policy.catalogUnit.Store(2500)
	s := exchangeStackFor(t, db, f, policy)
	real := s.server.exchanges.Call
	s.server.exchanges.Call = func(ctx context.Context, method, url, key string, in any, kind peercred.Kind) (int, []byte, error) {
		if strings.Contains(url, "/seating") {
			return http.StatusOK, []byte(`{"seated":true}`), nil
		}
		return real(ctx, method, url, key, in, kind)
	}
	if _, err := s.server.exchanges.Exchange(ctx, exchangeOf(f, key, "")); !errors.Is(err, exchanges.ErrSourceSeated) {
		t.Errorf("exchange = %v, want ErrSourceSeated", err)
	}
	if n := s.inventory.count("holds"); n != 0 {
		t.Errorf("%d target hold(s) for a refused source", n)
	}
}

// Payments can keep answering that the key belongs to another card. One request starts one new attempt at most.
func TestOneRequestChargesTwoAttemptsAtMost(t *testing.T) {
	db, ctx := exchangeAPIDB(t)
	key := "attempts-" + uuid.NewString()
	f := seedExchangeSource(t, db, ctx, key, 2, 2500)
	policy := &stubPolicy{}
	policy.catalogUnit.Store(3000)
	policy.chargeAnswer.Store(answerCharge(http.StatusConflict, `{"error":"idempotency key reused with different request"}`))
	s := exchangeStackFor(t, db, f, policy)
	s.moneyEvidence.evidence = exchangeunwind.Refused
	calls := watchPeers(s, "", nil)
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if _, err := s.server.exchanges.Exchange(ctx, exchangeOf(f, key, "fake-ok")); !errors.Is(err, exchanges.ErrUnresolved) {
		t.Errorf("exchange = %v, want ErrUnresolved", err)
	}
	charges := calls.to("/internal/charges")
	if len(charges) != 2 || charges[0].key == charges[1].key {
		t.Errorf("charges = %+v, want two with different keys", charges)
	}
}

// The replacement is the same purchase in another seat, so who bought it and who sold it do not change (TKT-221, TKT-246).
func TestTheReplacementKeepsTheBuyerAndTheSeller(t *testing.T) {
	db, ctx := exchangeAPIDB(t)
	key, reseller := "attribution-"+uuid.NewString(), uuid.New()
	f := seedExchangeSource(t, db, ctx, key, 2, 2500)
	customer, err := commercestore.RegisterCustomer(ctx, db, uuid.NewString()+"@example.test", "correct horse battery")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE reservations SET channel_code='agency', reseller_id=$2 WHERE id=$1`, f.reservation, reseller); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE orders SET channel_code='agency', reseller_id=$2, customer_id=$3 WHERE id=$1`, f.order, reseller, customer.ID); err != nil {
		t.Fatal(err)
	}
	policy := &stubPolicy{}
	policy.catalogUnit.Store(2500)
	s := exchangeStackFor(t, db, f, policy)
	s.server.exchanges.Price = func(context.Context, uuid.UUID, uuid.UUID, commercestore.ExchangeSource) (exchanges.TargetPrice, error) {
		return exchanges.TargetPrice{SlotID: f.slot, UnitAmount: 2500, Total: 5000, Currency: "EUR", Snapshot: []byte(priceBody(f, 2500, "EUR"))}, nil
	}
	result, err := s.server.exchanges.Exchange(ctx, exchangeOf(f, key, ""))
	if err != nil {
		t.Fatal(err)
	}
	var same bool
	if err := db.QueryRowContext(ctx, `SELECT o.channel_code='agency' AND o.reseller_id=$2 AND o.customer_id=$3 AND r.channel_code='agency' AND r.reseller_id=$2
		FROM orders o JOIN reservations r ON r.id=o.reservation_id WHERE o.id=$1`, result.Exchange.ReplacementOrderID, reseller, customer.ID).Scan(&same); err != nil || !same {
		t.Errorf("the replacement keeps the buyer and the seller = %t, err=%v", same, err)
	}
}
