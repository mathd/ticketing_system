//go:build smoke

package api

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"

	"ticketing/services/commerce/internal/exchanges"
	"ticketing/services/commerce/internal/exchangeunwind"
	commercestore "ticketing/services/commerce/internal/store"
)

// A claim that a reservation names belongs to that reservation (TKT-699, ADR-067 §9). No request can make such a claim
// with the key of an exchange target any more, so these tests insert the other reservation with SQL.

// ownerCheck is the start of the query of commercestore.ReservationOwnsHold.
const ownerCheck = "SELECT EXISTS(SELECT 1 FROM reservations WHERE hold_id"

// targetCase is one exchange and its target hold.
type targetCase struct {
	*exchangeStack
	policy *stubPolicy
	f      exchangeFixture
	key    string
	id     uuid.UUID
	hold   string
}

func newTargetCase(t *testing.T, s *exchangeStack, f exchangeFixture, policy *stubPolicy) *targetCase {
	t.Helper()
	forgetUnwinds(t, s.db, f.organizer)
	policy.replayHolds.Store(true)
	key := "target-owner-" + uuid.NewString()
	return &targetCase{s, policy, f, key, commercestore.ExchangeID(f.organizer, key), replayedTarget(f.organizer, key)}
}

// pricedCase is an exchange of two tickets of 1000 for two tickets of unit, with the default evidence stub.
func pricedCase(t *testing.T, name string, unit int64) *targetCase {
	t.Helper()
	db, ctx := exchangeAPIDB(t)
	f := seedExchangeSource(t, db, ctx, name+"-"+uuid.NewString(), 2, 1000)
	policy := &stubPolicy{}
	policy.catalogUnit.Store(unit)
	return newTargetCase(t, exchangeStackFor(t, db, f, policy), f, policy)
}

// ledgerCase is an upgrade whose payments follow the ledger, with the production evidence reader. badCard is declined.
func ledgerCase(t *testing.T, name string) *targetCase {
	t.Helper()
	s, f, policy, _ := upgradeStack(t, name, map[string]string{badCard: "declined"})
	return newTargetCase(t, s, f, policy)
}

func (h *heldTargets) has(hold string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	_, found := h.terms[uuid.MustParse(hold)]
	return found
}

// seedClaim makes the claim of the target before the exchange, with the terms that HoldTarget sends.
func (c *targetCase) seedClaim(t *testing.T) {
	t.Helper()
	body, err := json.Marshal(map[string]any{"organizer_id": c.f.organizer, "slot_id": c.f.slot, "ticket_type_id": c.f.targetType,
		"quantity": c.f.quantity, "unit_amount": c.policy.catalogUnit.Load(), "currency": "EUR"})
	if err != nil {
		t.Fatal(err)
	}
	if status, hold := c.policy.heldTargets.take("exchange-target:"+c.id.String(), body); status != http.StatusCreated || hold.String() != c.hold {
		t.Fatalf("seeded claim = %d %s, want 201 %s", status, hold, c.hold)
	}
}

func insertReservation(t *testing.T, db *sql.DB, id, org uuid.UUID, hold string) {
	t.Helper()
	if _, err := db.Exec(`
		INSERT INTO reservations(id,organizer_id,hold_id,slot_id,ticket_type_id,buyer_id,quantity,
		                         unit_amount,total_amount,face_value_amount,currency,status)
		VALUES($1,$2,$3,$4,$5,$6,2,1000,2000,2000,'EUR','held')`,
		id, org, hold, uuid.New(), uuid.New(), uuid.New()); err != nil {
		t.Fatalf("insert reservation: %v", err)
	}
	t.Cleanup(func() { _, _ = db.Exec(`DELETE FROM reservations WHERE id=$1`, id) })
}

// own gives the target hold to another reservation of the same organizer. The claim must exist, and when the exchange
// has a basis, it must be the claim of that basis: claimStates.state says "held" for an unknown claim too.
func (c *targetCase) own(t *testing.T) {
	t.Helper()
	if !c.policy.heldTargets.has(c.hold) {
		t.Fatalf("the stub has no claim %s, so no reservation can name it", c.hold)
	}
	var basis uuid.NullUUID
	if err := c.db.QueryRow(`SELECT target_hold_id FROM order_exchanges WHERE organizer_id=$1 AND id=$2`,
		c.f.organizer, c.id).Scan(&basis); err != nil && !errors.Is(err, sql.ErrNoRows) {
		t.Fatal(err)
	}
	if basis.Valid && basis.UUID.String() != c.hold {
		t.Fatalf("the basis names hold %s, want %s", basis.UUID, c.hold)
	}
	insertReservation(t, c.db, uuid.New(), c.f.organizer, c.hold)
}

// age moves both settling times out of the grace window of the unwind.
func (c *targetCase) age(t *testing.T) {
	t.Helper()
	res, err := c.db.Exec(`UPDATE order_exchanges SET settling_at=now()-interval '1 hour', settling_attempted_at=now()-interval '1 hour'
		WHERE organizer_id=$1 AND id=$2`, c.f.organizer, c.id)
	if err != nil {
		t.Fatal(err)
	}
	if n, _ := res.RowsAffected(); n != 1 {
		t.Fatalf("%d exchange(s) aged, want 1", n)
	}
}

// targetState is everything that a refused request must leave as it is.
type targetState struct {
	claim                                                            string
	charges, submissions, finalizes, refunds, confirms, facts, frees int
	row                                                              string
}

func (c *targetCase) snapshot(t *testing.T) targetState {
	t.Helper()
	var row string
	if err := c.db.QueryRow(`SELECT COALESCE((SELECT row_to_json(x)::text FROM order_exchanges x WHERE organizer_id=$1 AND id=$2),'')`,
		c.f.organizer, c.id).Scan(&row); err != nil {
		t.Fatal(err)
	}
	s := targetState{row: row, claim: c.policy.claims.state(c.hold),
		charges: c.payments.count("charge-movements"), submissions: c.payments.count("charge-submissions"),
		finalizes: c.inventory.count("finalize"), refunds: c.payments.count("refund-submissions"),
		confirms: c.inventory.count("confirm"), facts: c.payments.count("facts"), frees: c.inventory.count("release")}
	if l := c.policy.ledger; l != nil {
		s.charges = l.charges()
		s.submissions, _ = l.requests()
	}
	return s
}

// evidenceReads counts the reads of the money evidence, in the stub, in the payments stub and in the ledger.
func (c *targetCase) evidenceReads() int {
	n := c.moneyEvidence.calls + c.payments.count("operations-reads") + c.payments.count("refund-leg-reads")
	if l := c.policy.ledger; l != nil {
		_, reads := l.requests()
		n += reads
	}
	return n
}

// wantRequests asserts the charge submissions and evidence reads so far. A counter that never moves would make each later
// "no new call" true.
func (c *targetCase) wantRequests(t *testing.T, submissions, evidence int) {
	t.Helper()
	if got := c.snapshot(t).submissions; got != submissions {
		t.Fatalf("%d charge submission(s) before the test, want %d", got, submissions)
	}
	if got := c.evidenceReads(); got != evidence {
		t.Fatalf("%d evidence read(s) before the test, want %d", got, evidence)
	}
}

// unchanged runs one request. It must make exactly these reads, and change nothing.
func (c *targetCase) unchanged(t *testing.T, name string, evidence, admission int, request func()) {
	t.Helper()
	before, evidenceBefore, admissionBefore := c.snapshot(t), c.evidenceReads(), c.access.count("admission")
	request()
	if after := c.snapshot(t); after != before {
		t.Errorf("%s changed the exchange from\n%+v to\n%+v", name, before, after)
	}
	if got := c.evidenceReads() - evidenceBefore; got != evidence {
		t.Errorf("%s made %d evidence read(s), want %d", name, got, evidence)
	}
	if got := c.access.count("admission") - admissionBefore; got != admission {
		t.Errorf("%s made %d admission read(s), want %d", name, got, admission)
	}
}

// answers asserts one refusal of the HTTP route, with its exact body.
func answers(t *testing.T, name string, status int, out map[string]any, want int, message, code string) {
	t.Helper()
	fields := 1
	if code != "" {
		fields = 2
	}
	got, _ := out["code"].(string)
	if status != want || out["error"] != message || got != code || len(out) != fields {
		t.Errorf("%s = %d %v, want %d %q %q", name, status, out, want, message, code)
	}
}

const (
	targetUnavailable = "exchange target is unavailable"
	targetOwned       = "exchange target belongs to another reservation; do not repeat the request, an operator must handle the exchange"
	alreadyAdmitted   = "source order tickets have already been admitted"
)

func (c *targetCase) wantMarker(t *testing.T, want bool) {
	t.Helper()
	settled, basis, _, _, _ := c.exchangeRow(t, t.Context(), c.f.organizer, c.key)
	if settled || !basis {
		t.Fatalf("settled=%t basis=%t, want an unsettled exchange with a basis", settled, basis)
	}
	if got := exchangeIsSettling(t, t.Context(), c.db, c.f.organizer, c.key); got != want {
		t.Fatalf("settling marker = %t, want %t", got, want)
	}
}

func (c *targetCase) wantClaim(t *testing.T, want string) {
	t.Helper()
	if got := c.policy.claims.state(c.hold); got != want {
		t.Fatalf("the target is %s, want %s", got, want)
	}
}

func (c *targetCase) unwind(t *testing.T) (exchangeunwind.MoneyEvidence, error) {
	t.Helper()
	return c.operatorUnwind(t.Context(), c.db, c.f.organizer, c.id)
}

// keptTwice unwinds two times. Both runs leave the claim of the other reservation alone.
func (c *targetCase) keptTwice(t *testing.T, claim string) {
	t.Helper()
	submissions := c.snapshot(t).submissions
	for run := 1; run <= 2; run++ {
		released := c.inventory.count("release")
		_, err := c.unwind(t)
		if want := fmt.Sprintf("%s (hold %s)", exchangeunwind.ErrTargetKept, c.hold); !errors.Is(err, exchangeunwind.ErrTargetKept) || errors.Is(err, exchangeunwind.ErrTargetNotReleased) || err.Error() != want {
			t.Errorf("unwind %d = %v, want %s", run, err, want)
		}
		if c.exchangeRowExists(t, t.Context(), c.f.organizer, c.key) {
			t.Errorf("unwind %d left the exchange", run)
		}
		if n := c.inventory.count("release") - released; n != 0 {
			t.Errorf("unwind %d asked inventory for %d release(s), want 0", run, n)
		}
		if got := c.policy.claims.state(c.hold); got != claim {
			t.Errorf("after unwind %d the claim of the other reservation is %s, want %s", run, got, claim)
		}
		if got := c.snapshot(t).submissions; got != submissions {
			t.Errorf("unwind %d submitted %d charge(s)", run, got-submissions)
		}
	}
}

// moneyMoved unwinds one time. Payments has the movement, so the exchange stays.
func (c *targetCase) moneyMoved(t *testing.T) {
	t.Helper()
	c.unchanged(t, "the unwind", 1, 0, func() {
		if evidence, err := c.unwind(t); evidence != exchangeunwind.Present || !errors.Is(err, commercestore.ErrExchangeMoneyMoved) {
			t.Errorf("unwind = %s, %v; want present and ErrExchangeMoneyMoved", evidence, err)
		}
	})
}

// wantEvidence asks the production reader for the charge of the source order under the current attempt.
func (c *targetCase) wantEvidence(t *testing.T, want exchangeunwind.MoneyEvidence) {
	t.Helper()
	reader := NewMoneyEvidence(exchangeunwind.NewHTTPPayments(c.payments.server.URL, c.token, 5*time.Second))
	got, err := reader.MoneyEvidence(t.Context(), commercestore.Exchange{OrganizerID: c.f.organizer, SourceOrderID: c.f.order,
		ID: c.id, DeltaAmount: 1000, ChargeAttempt: chargeAttempt(t, c.db, c.f, c.key)})
	if got != want || err != nil {
		t.Fatalf("evidence of the charge = %s (%v), want %s", got, err, want)
	}
}

func TestAnExchangeNeverTakesTheClaimOfAReservation(t *testing.T) {
	t.Run("owned_before_the_bind", func(t *testing.T) {
		c := pricedCase(t, "owned-before", 1500)
		c.seedClaim(t)
		c.own(t)
		c.wantRequests(t, 0, 0)
		c.unchanged(t, "the exchange", 0, 1, func() {
			status, out := c.exchange(t, c.f, c.key)
			answers(t, "the exchange", status, out, http.StatusConflict, targetUnavailable, "")
		})
		if n := c.inventory.count("hold:200:" + c.hold); n != 1 {
			t.Errorf("%d replay(s) of the seeded claim, want 1", n)
		}
		if c.exchangeRowExists(t, t.Context(), c.f.organizer, c.key) {
			t.Error("the refusal left an exchange")
		}
	})

	t.Run("owned_after_the_basis", func(t *testing.T) {
		c := pricedCase(t, "owned-after", 1500)
		c.policy.finalizeFails.Store(true)
		status, out := c.exchange(t, c.f, c.key)
		answers(t, "the first request", status, out, http.StatusConflict, targetUnavailable, "")
		c.wantMarker(t, false)
		c.policy.finalizeFails.Store(false)
		c.own(t)
		c.wantRequests(t, 0, 0)
		c.unchanged(t, "the repeat", 1, 1, func() {
			status, out := c.exchange(t, c.f, c.key)
			answers(t, "the repeat", status, out, http.StatusConflict, targetOwned, "exchange_target_owned")
		})
	})

	t.Run("owned_finalizing_unwind", func(t *testing.T) {
		c := ledgerCase(t, "owned-finalizing")
		if status, out := c.exchangeWith(t, c.f, c.key, badCard); status != http.StatusPaymentRequired {
			t.Fatalf("refused charge = %d %v, want 402", status, out)
		}
		c.wantClaim(t, "finalizing")
		c.wantMarker(t, true)
		c.wantRequests(t, 1, 0)
		c.own(t)
		c.age(t)
		c.keptTwice(t, "finalizing")
	})

	// A claim that exists before the exchange, and that no reservation names, has no other owner.
	t.Run("unowned_target", func(t *testing.T) {
		replayed := func(t *testing.T, c *targetCase) {
			t.Helper()
			if replays, created := c.inventory.count("hold:200:"+c.hold), c.inventory.count("hold:201:"+c.hold); replays != 1 || created != 0 {
				t.Errorf("the exchange got %d replay(s) of the seeded claim and %d new one(s), want 1 and 0", replays, created)
			}
		}
		t.Run("settles", func(t *testing.T) {
			c := pricedCase(t, "unowned-settles", 1500)
			c.seedClaim(t)
			if status, out := c.exchange(t, c.f, c.key); status != http.StatusOK {
				t.Fatalf("exchange = %d %v, want 200", status, out)
			}
			replayed(t, c)
			c.wantClaim(t, "confirmed")
			if n := countCommerceRows(t, t.Context(), c.db, `SELECT count(*) FROM order_exchanges x JOIN reservations r ON r.id=x.replacement_reservation_id
				WHERE x.organizer_id=$1 AND x.id=$2 AND x.settled_at IS NOT NULL AND x.target_hold_id=$3 AND r.hold_id=$3`,
				c.f.organizer, c.id, c.hold); n != 1 {
				t.Errorf("%d settled exchange(s) whose basis and replacement name the seeded claim, want 1", n)
			}
		})
		t.Run("unwinds", func(t *testing.T) {
			c := ledgerCase(t, "unowned-unwinds")
			c.seedClaim(t)
			if status, out := c.exchangeWith(t, c.f, c.key, badCard); status != http.StatusPaymentRequired {
				t.Fatalf("refused charge = %d %v, want 402", status, out)
			}
			replayed(t, c)
			c.wantClaim(t, "finalizing")
			c.age(t)
			if _, err := c.unwind(t); err != nil {
				t.Errorf("unwind = %v", err)
			}
			if basis, hold := c.unwindRecord(t, t.Context(), c.f.organizer, c.id); !basis || hold.UUID.String() != c.hold {
				t.Errorf("the record has basis %t and hold %s, want %s", basis, hold.UUID, c.hold)
			}
			if n := c.inventory.count("release"); n != 1 {
				t.Errorf("%d release(s), want 1", n)
			}
			c.wantClaim(t, "released")
		})
	})

	// A build from before TKT-730 could stop between the two inserts of the replacement, and leave its reservation without an
	// order. That reservation names the hold of the exchange, and it is not another owner.
	t.Run("own_replacement_exists", func(t *testing.T) {
		stopped := func(t *testing.T, name string) *targetCase {
			t.Helper()
			c := pricedCase(t, name, 1000)
			gated, points := pausingDBAt(t, "", "SELECT settled_at, replacement_order_id, abandoned_at FROM order_exchanges")
			points[0].fail = errors.New("injected settlement failure")
			request := c.exchangeOn(t.Context(), gated, c.f, c.key)
			points[0].await(t, request)
			points[0].release()
			if err := request.wait(t, "the first request"); err == nil {
				t.Fatal("the first request settled, want a stop after the replacement")
			}
			res, err := c.db.Exec(`DELETE FROM orders WHERE idempotency_key=$1`, commercestore.ReplacementOrderKey(c.id))
			if err != nil {
				t.Fatal(err)
			}
			if n, _ := res.RowsAffected(); n != 1 {
				t.Fatalf("%d replacement order(s) deleted, want 1", n)
			}
			if n := countCommerceRows(t, t.Context(), c.db, `SELECT count(*) FROM reservations r LEFT JOIN orders o ON o.reservation_id=r.id
				WHERE r.id=$1 AND r.hold_id=$2 AND o.id IS NULL`, commercestore.ReplacementReservationID(c.id), c.hold); n != 1 {
				t.Fatalf("%d own reservation(s) without an order, want 1", n)
			}
			c.wantClaim(t, "confirmed")
			c.wantMarker(t, true)
			return c
		}
		t.Run("settles", func(t *testing.T) {
			c := stopped(t, "own-settles")
			result, err := c.server.exchanges.Exchange(t.Context(), exchangeOf(c.f, c.key, "fake-ok"))
			if err != nil || !result.Exchange.Settled || result.Exchange.TargetHoldID.String() != c.hold {
				t.Errorf("the repeat: settled %t with hold %s, err %v; want a settled exchange with hold %s",
					result.Exchange.Settled, result.Exchange.TargetHoldID, err, c.hold)
			}
		})
		t.Run("unwinds", func(t *testing.T) {
			c := stopped(t, "own-unwinds")
			c.age(t)
			for run := 1; run <= 2; run++ {
				released := c.inventory.count("release")
				_, err := c.unwind(t)
				want := fmt.Sprintf("the exchange is unwound, but Commerce could not confirm the release of its target hold (hold %s): "+
					"inventory refused (409) the release of hold %s", c.hold, c.hold)
				if !errors.Is(err, exchangeunwind.ErrTargetNotReleased) || !errors.Is(err, exchangeunwind.ErrReleaseRefused) || err.Error() != want {
					t.Errorf("unwind %d = %v, want %s", run, err, want)
				}
				if n := c.inventory.count("release") - released; n != 1 {
					t.Errorf("unwind %d asked inventory for %d release(s), want 1", run, n)
				}
				c.wantClaim(t, "confirmed")
			}
		})
	})

	t.Run("query", func(t *testing.T) {
		db, ctx := exchangeAPIDB(t)
		for name, tc := range map[string]struct {
			// insert makes the reservations. hold is the one that the query asks about.
			insert func(t *testing.T, org, exchange uuid.UUID, hold string)
			want   bool
		}{
			"another_reservation": {func(t *testing.T, org, _ uuid.UUID, hold string) { insertReservation(t, db, uuid.New(), org, hold) }, true},
			"own_replacement": {func(t *testing.T, org, exchange uuid.UUID, hold string) {
				insertReservation(t, db, commercestore.ReplacementReservationID(exchange), org, hold)
			}, false},
			"no_reservation": {func(*testing.T, uuid.UUID, uuid.UUID, string) {}, false},
			"another_hold": {func(t *testing.T, org, _ uuid.UUID, _ string) {
				insertReservation(t, db, uuid.New(), org, uuid.NewString())
			}, false},
			"another_organizer": {func(t *testing.T, _, _ uuid.UUID, hold string) {
				insertReservation(t, db, uuid.New(), uuid.New(), hold)
			}, false},
		} {
			t.Run(name, func(t *testing.T) {
				org, exchange, hold := uuid.New(), uuid.New(), uuid.New()
				tc.insert(t, org, exchange, hold.String())
				if got, err := commercestore.ReservationOwnsHold(ctx, db, org, exchange, hold); err != nil || got != tc.want {
					t.Errorf("owned = %t, %v; want %t", got, err, tc.want)
				}
			})
		}
	})

	// An even exchange moves no money, so nothing but the owner check protects the confirmed claim.
	t.Run("even_exchange", func(t *testing.T) {
		c := pricedCase(t, "owned-even", 1000)
		c.policy.factsFail.Store(true)
		if status, out := c.exchange(t, c.f, c.key); status != http.StatusServiceUnavailable {
			t.Fatalf("interrupted exchange = %d %v, want 503", status, out)
		}
		c.policy.factsFail.Store(false)
		c.wantClaim(t, "confirmed")
		c.wantMarker(t, true)
		c.wantRequests(t, 0, 0)
		c.own(t)
		c.age(t)
		c.keptTwice(t, "confirmed")
	})

	t.Run("money_moved", func(t *testing.T) {
		t.Run("captured_upgrade", func(t *testing.T) {
			c := pricedCase(t, "owned-captured", 1500)
			c.server.exchanges.Money = NewMoneyEvidence(exchangeunwind.NewHTTPPayments(c.payments.server.URL, c.token, 5*time.Second))
			c.policy.confirmFails.Store(true)
			if status, out := c.exchange(t, c.f, c.key); status != http.StatusAccepted {
				t.Fatalf("unconfirmed exchange = %d %v, want 202", status, out)
			}
			c.policy.confirmFails.Store(false)
			c.wantClaim(t, "finalizing")
			c.wantMarker(t, true)
			if n, owner := c.payments.count("charge-movements"), c.payments.chargeOwner(commercestore.ExchangeChargeKey(c.id, 0)); n != 1 || owner != c.f.order.String() {
				t.Fatalf("%d charge movement(s) for order %s, want 1 for %s", n, owner, c.f.order)
			}
			c.wantEvidence(t, exchangeunwind.Present)
			c.wantRequests(t, 1, 1)
			c.policy.admissionBody.Store(`{"admitted":true,"issued_count":2}`)
			c.own(t)
			// The evidence says that the money moved, so nobody asks Access.
			c.unchanged(t, "the repeat", 1, 0, func() {
				status, out := c.exchange(t, c.f, c.key)
				answers(t, "the repeat", status, out, http.StatusConflict, targetOwned, "exchange_target_owned")
			})
			if n := countCommerceRows(t, t.Context(), c.db, `SELECT count(*) FROM orders WHERE idempotency_key=$1`, commercestore.ReplacementOrderKey(c.id)); n != 0 {
				t.Errorf("%d replacement order(s), want 0", n)
			}
			c.moneyMoved(t)
		})
		t.Run("completed_downgrade", func(t *testing.T) {
			c := pricedCase(t, "owned-downgrade", 600)
			c.server.exchanges.Money = NewMoneyEvidence(exchangeunwind.NewHTTPPayments(c.payments.server.URL, c.token, 5*time.Second))
			c.policy.factsFail.Store(true)
			if status, out := c.exchange(t, c.f, c.key); status != http.StatusServiceUnavailable {
				t.Fatalf("interrupted exchange = %d %v, want 503", status, out)
			}
			c.policy.factsFail.Store(false)
			if n := c.payments.count("refund-key:" + commercestore.ExchangeRefundKey(c.id)); n != 1 {
				t.Fatalf("%d refund leg(s) of the exchange, want 1", n)
			}
			c.wantClaim(t, "confirmed")
			c.wantMarker(t, true)
			c.wantRequests(t, 0, 0)
			c.own(t)
			// The marker of a downgrade skips both reads.
			c.unchanged(t, "the repeat", 0, 0, func() {
				status, out := c.exchange(t, c.f, c.key)
				answers(t, "the repeat", status, out, http.StatusConflict, targetOwned, "exchange_target_owned")
			})
			c.moneyMoved(t)
		})
	})

	// A read that fails says nothing about the owner, so no step continues.
	t.Run("failed_read", func(t *testing.T) {
		injected := errors.New("injected read failure")
		failing := func(t *testing.T) (*sql.DB, *pausePoint) {
			t.Helper()
			gated, points := pausingDBAt(t, "", ownerCheck)
			points[0].fail = injected
			return gated, points[0]
		}
		wantInternalError := func(t *testing.T, err error) {
			t.Helper()
			if status, message, code := exchangeProblem(err); err == nil || status != http.StatusInternalServerError || message != "persist exchange" || code != "" {
				t.Errorf("the request = %v, which answers %d %q %q; want 500", err, status, message, code)
			}
		}
		t.Run("before_the_bind", func(t *testing.T) {
			c := pricedCase(t, "unread-bind", 1500)
			gated, point := failing(t)
			c.wantRequests(t, 0, 0)
			c.unchanged(t, "the exchange", 0, 1, func() {
				request := c.exchangeOn(t.Context(), gated, c.f, c.key)
				point.await(t, request)
				point.release()
				wantInternalError(t, request.wait(t, "the exchange"))
			})
			if c.exchangeRowExists(t, t.Context(), c.f.organizer, c.key) {
				t.Error("the failed read left an exchange")
			}
		})
		t.Run("at_settle", func(t *testing.T) {
			c := pricedCase(t, "unread-settle", 1500)
			c.policy.finalizeFails.Store(true)
			if _, err := c.server.exchanges.Exchange(t.Context(), exchangeOf(c.f, c.key, "fake-ok")); !errors.Is(err, exchanges.ErrTargetUnavailable) {
				t.Fatalf("the first request = %v, want ErrTargetUnavailable", err)
			}
			c.policy.finalizeFails.Store(false)
			c.wantMarker(t, false)
			c.wantRequests(t, 0, 0)
			gated, point := failing(t)
			c.unchanged(t, "the repeat", 1, 1, func() {
				request := c.exchangeOn(t.Context(), gated, c.f, c.key)
				point.await(t, request)
				point.release()
				wantInternalError(t, request.wait(t, "the repeat"))
			})
		})
		t.Run("before_the_release", func(t *testing.T) {
			unread := func(t *testing.T, name string) *targetCase {
				t.Helper()
				c := ledgerCase(t, name)
				if status, out := c.exchangeWith(t, c.f, c.key, badCard); status != http.StatusPaymentRequired {
					t.Fatalf("refused charge = %d %v, want 402", status, out)
				}
				c.age(t)
				gated, point := failing(t)
				command := start(func() error { _, err := c.operatorUnwind(t.Context(), gated, c.f.organizer, c.id); return err })
				point.await(t, command)
				point.release()
				err := command.wait(t, "the command")
				want := fmt.Sprintf("the exchange is unwound, but Commerce could not confirm the release of its target hold (hold %s): "+
					"commerce could not read which reservation owns the hold: injected read failure", c.hold)
				if !errors.Is(err, exchangeunwind.ErrTargetNotReleased) || !errors.Is(err, exchangeunwind.ErrTargetOwnerUnread) ||
					!errors.Is(err, injected) || err.Error() != want {
					t.Errorf("the command = %v, want %s", err, want)
				}
				if n := c.inventory.count("release"); n != 0 {
					t.Errorf("%d release(s) after a failed read, want 0", n)
				}
				if basis, hold := c.unwindRecord(t, t.Context(), c.f.organizer, c.id); !basis || hold.UUID.String() != c.hold {
					t.Errorf("the record has basis %t and hold %s, want %s", basis, hold.UUID, c.hold)
				}
				return c
			}
			c := unread(t, "unread-release")
			if _, err := c.unwind(t); err != nil {
				t.Errorf("the repeat = %v", err)
			}
			if n, claim := c.inventory.count("release"), c.policy.claims.state(c.hold); n != 1 || claim != "released" {
				t.Errorf("the repeat made %d release(s), and the target is %s; want 1 and released", n, claim)
			}

			c = unread(t, "unread-then-owned")
			c.own(t)
			if _, err := c.unwind(t); !errors.Is(err, exchangeunwind.ErrTargetKept) {
				t.Errorf("the repeat for an owned hold = %v, want ErrTargetKept", err)
			}
			if n := c.inventory.count("release"); n != 0 {
				t.Errorf("%d release(s) of an owned hold, want 0", n)
			}
		})
	})

	// The admission answers come before the ownership answer, and each one keeps its own instruction (ADR-039 §2).
	t.Run("admission_answers_first", func(t *testing.T) {
		declined := func(t *testing.T, c *targetCase) {
			t.Helper()
			if status, out := c.exchangeWith(t, c.f, c.key, badCard); status != http.StatusPaymentRequired {
				t.Fatalf("refused charge = %d %v, want 402", status, out)
			}
			c.wantRequests(t, 1, 0)
			// Commerce can stop before it starts the next attempt.
			if _, err := c.db.Exec(`UPDATE order_exchanges SET charge_attempt=0 WHERE organizer_id=$1`, c.f.organizer); err != nil {
				t.Fatal(err)
			}
		}
		uncharged := func(t *testing.T, c *targetCase) {
			t.Helper()
			c.policy.finalizeFails.Store(true)
			status, out := c.exchangeWith(t, c.f, c.key, goodCard)
			answers(t, "the first request", status, out, http.StatusConflict, targetUnavailable, "")
			c.policy.finalizeFails.Store(false)
			c.wantMarker(t, false)
		}
		for _, tc := range []struct {
			name, card    string
			prepare       func(*testing.T, *targetCase)
			submissions   int
			evidence      exchangeunwind.MoneyEvidence
			accessStatus  int64
			status        int
			message, code string
		}{
			{"refused_charge", badCard, declined, 1, exchangeunwind.Refused, http.StatusOK, http.StatusConflict, alreadyAdmitted, "source_tickets_already_admitted"},
			{"no_charge", goodCard, uncharged, 0, exchangeunwind.Absent, http.StatusOK, http.StatusConflict, alreadyAdmitted, "source_tickets_already_admitted"},
			{"access_unavailable", goodCard, uncharged, 0, exchangeunwind.Absent, http.StatusServiceUnavailable, http.StatusBadGateway, "access admission unavailable", ""},
		} {
			t.Run(tc.name, func(t *testing.T) {
				c := ledgerCase(t, "admission-"+tc.name)
				tc.prepare(t, c)
				c.wantEvidence(t, tc.evidence)
				c.wantRequests(t, tc.submissions, 1)
				c.own(t)

				c.policy.admissionStatus.Store(tc.accessStatus)
				c.policy.admissionBody.Store(`{"admitted":true,"issued_count":2}`)
				c.unchanged(t, "the first repeat", 1, 1, func() {
					status, out := c.exchangeWith(t, c.f, c.key, tc.card)
					answers(t, "the first repeat", status, out, tc.status, tc.message, tc.code)
				})
				if owned, err := commercestore.ReservationOwnsHold(t.Context(), c.db, c.f.organizer, c.id, uuid.MustParse(c.hold)); err != nil || !owned {
					t.Errorf("owned = %t, %v; want true", owned, err)
				}

				c.policy.admissionStatus.Store(http.StatusOK)
				c.policy.admissionBody.Store(`{"admitted":false,"issued_count":2}`)
				c.unchanged(t, "the second repeat", 1, 1, func() {
					status, out := c.exchangeWith(t, c.f, c.key, tc.card)
					answers(t, "the second repeat", status, out, http.StatusConflict, targetOwned, "exchange_target_owned")
				})
				if tc.evidence == exchangeunwind.Refused {
					c.age(t)
					evidence, err := c.unwind(t)
					if evidence != exchangeunwind.Refused {
						t.Errorf("the unwind found %s, want refused", evidence)
					}
					if !errors.Is(err, exchangeunwind.ErrTargetKept) {
						t.Errorf("unwind = %v, want ErrTargetKept", err)
					}
					if n := c.inventory.count("release"); n != 0 {
						t.Errorf("%d release(s) of an owned hold, want 0 (err %v)", n, err)
					}
				}
			})
		}
	})
}
