//go:build smoke

package api

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"ticketing/services/commerce/internal/exchanges"
	"ticketing/services/commerce/internal/exchangeunwind"
	commercestore "ticketing/services/commerce/internal/store"
)

// One organizer and one Idempotency-Key make one exchange identity, also for two source orders (ADR-067 §8). These tests
// force the order of a bind, an unwind and a settlement of one identity. Each test stops a session before the statement
// that takes a lock, so it knows which session waits and which session it waits for.

// unwindInStore removes an exchange as an operator does, without the evidence and without the release of the hold.
func unwindInStore(ctx context.Context, db *sql.DB, org, id uuid.UUID) error {
	_, err := commercestore.UnwindWedgedExchange(ctx, db, org, id, "operator")
	return err
}

// bindInStore binds an exchange while another session can be paused. The limit stops a bind that waits for that session,
// because the test opens the pause only after this call.
func bindInStore(ctx context.Context, db *sql.DB, f exchangeFixture, key string) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	_, err := commercestore.BindOrderExchange(ctx, db, exchangeOf(f, key, "").ExchangeRequest)
	return err
}

// bindAndUnwind has the limit of bindInStore for each of its two steps.
func bindAndUnwind(t *testing.T, db *sql.DB, f exchangeFixture, key string) {
	t.Helper()
	if err := bindInStore(t.Context(), db, f, key); err != nil {
		t.Fatalf("bind: %v", err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if err := unwindInStore(ctx, db, f.organizer, commercestore.ExchangeID(f.organizer, key)); err != nil {
		t.Fatalf("unwind: %v", err)
	}
}

// forgetUnwinds removes the records of a test. Call it after the source is seeded, because a record names its order.
func forgetUnwinds(t *testing.T, db *sql.DB, org uuid.UUID) {
	t.Cleanup(func() { _, _ = db.Exec(`DELETE FROM order_exchange_unwinds WHERE organizer_id=$1`, org) })
}

// sameOrganizerSource seeds another source that can send the same exchange request as f. The cleanup of f removes it.
func sameOrganizerSource(t *testing.T, db *sql.DB, ctx context.Context, f exchangeFixture, key string) exchangeFixture {
	t.Helper()
	other := seedExchangeSource(t, db, ctx, key, f.quantity, f.unit)
	if _, err := db.ExecContext(ctx, `UPDATE reservations SET organizer_id=$2 WHERE id=$1`, other.reservation, f.organizer); err != nil {
		t.Fatal(err)
	}
	other.organizer, other.targetType = f.organizer, f.targetType
	return other
}

// replayedTarget is the target hold of an exchange when stubPolicy.replayHolds is on.
func replayedTarget(org uuid.UUID, key string) string {
	return heldTargetID(org.String(), "", "exchange-target:"+commercestore.ExchangeID(org, key).String()).String()
}

// identityStack has two sources of one organizer, and an upgrade, so that a wrong settlement moves money.
func identityStack(t *testing.T, name string) (s *exchangeStack, policy *stubPolicy, a, b exchangeFixture, key string) {
	t.Helper()
	db, ctx := exchangeAPIDB(t)
	key = name + "-" + uuid.NewString()
	a = seedExchangeSource(t, db, ctx, key+"-a", 2, 2500)
	b = sameOrganizerSource(t, db, ctx, a, key+"-b")
	forgetUnwinds(t, db, a.organizer)
	policy = &stubPolicy{}
	policy.replayHolds.Store(true)
	policy.catalogUnit.Store(3000)
	return exchangeStackFor(t, db, a, policy), policy, a, b, key
}

// exchangeOn runs an exchange with its own database pool.
func (s *exchangeStack) exchangeOn(ctx context.Context, db *sql.DB, f exchangeFixture, key string) *running {
	service := *s.server.exchanges
	service.DB = db
	return start(func() error { _, err := service.Exchange(ctx, exchangeOf(f, key, "fake-ok")); return err })
}

// operatorUnwind runs the command of the operator with its own database pool.
func (s *exchangeStack) operatorUnwind(ctx context.Context, db *sql.DB, org, id uuid.UUID) (exchangeunwind.MoneyEvidence, error) {
	_, evidence, err := exchangeunwind.New(db,
		exchangeunwind.NewHTTPPayments(s.payments.server.URL, s.token, 5*time.Second),
		exchangeunwind.NewHTTPInventory(s.inventory.server.URL, s.token, 5*time.Second)).
		Unwind(ctx, org, id, "the exchange is stuck")
	return evidence, err
}

// wantOnlyTheUnwind asserts that the identity is spent: no exchange, one record of the unwind of source, and no charge.
func (s *exchangeStack) wantOnlyTheUnwind(t *testing.T, ctx context.Context, source exchangeFixture, key string) {
	t.Helper()
	id := commercestore.ExchangeID(source.organizer, key)
	if n := countCommerceRows(t, ctx, s.db, `SELECT count(*) FROM order_exchanges WHERE organizer_id=$1 AND id=$2`, source.organizer, id); n != 0 {
		t.Errorf("%d exchange(s) with the unwound identity, want 0", n)
	}
	all := countCommerceRows(t, ctx, s.db, `SELECT count(*) FROM order_exchange_unwinds WHERE organizer_id=$1 AND exchange_id=$2`, source.organizer, id)
	own := countCommerceRows(t, ctx, s.db, `SELECT count(*) FROM order_exchange_unwinds WHERE organizer_id=$1 AND exchange_id=$2 AND source_order_id=$3`, source.organizer, id, source.order)
	if all != 1 || own != 1 {
		t.Errorf("%d unwind record(s), %d of the unwound source; want 1 and 1", all, own)
	}
	if n := s.payments.count("charge-submissions"); n != 0 {
		t.Errorf("%d charge(s), want 0", n)
	}
}

// A bind for source B read "no unwind" and then stopped. Meanwhile source A used the same key and was unwound. B must
// not bring that exchange back.
func TestABindCannotUseAnIdentityThatWasUnwoundMeanwhile(t *testing.T) {
	const refundCount = "SELECT count(*) FROM order_refunds"
	t.Run("the unwind committed", func(t *testing.T) {
		s, _, a, b, key := identityStack(t, "unwind-committed")
		ctx := t.Context()
		gated, points := pausingDBAt(t, "", refundCount)
		bind := s.exchangeOn(ctx, gated, b, key)
		points[0].await(t, bind)
		bindAndUnwind(t, s.db, a, key)
		points[0].release()
		if err := bind.wait(t, "the bind of B"); !errors.Is(err, commercestore.ErrExchangeUnwound) {
			t.Errorf("B = %v, want ErrExchangeUnwound", err)
		}
		s.wantOnlyTheUnwind(t, ctx, a, key)
	})
	// The sessions of B have repeatable read as their default here. With it, the read after the wait would use the
	// snapshot from before the wait.
	t.Run("the unwind holds the identity", func(t *testing.T) {
		s, _, a, b, key := identityStack(t, "unwind-holds")
		ctx := t.Context()
		gated, points := pausingDBAt(t, "repeatable read", refundCount)
		bind := s.exchangeOn(ctx, gated, b, key)
		points[0].await(t, bind)
		if err := bindInStore(ctx, s.db, a, key); err != nil {
			t.Fatalf("the bind of A: %v", err)
		}
		operator, stops := pausingDBAt(t, "", "FOR UPDATE OF o", "DELETE FROM order_exchanges")
		unwind := start(func() error {
			return unwindInStore(ctx, operator, a.organizer, commercestore.ExchangeID(a.organizer, key))
		})
		stops[0].await(t, unwind)
		stops[0].release()
		stops[1].await(t, unwind)
		points[0].release()
		if !waitsFor(t, ctx, s.db, points[0].pid, stops[0].pid, "advisory", bind.done) {
			t.Error("the bind of B did not wait for the unwind")
		}
		stops[1].release()
		if err := unwind.wait(t, "the unwind"); err != nil {
			t.Errorf("unwind = %v", err)
		}
		if err := bind.wait(t, "the bind of B"); !errors.Is(err, commercestore.ErrExchangeUnwound) {
			t.Errorf("B = %v, want ErrExchangeUnwound", err)
		}
		s.wantOnlyTheUnwind(t, ctx, a, key)
	})
}

// The other direction: B read "no unwind" and is about to insert. The unwind of A must wait for it, or B would insert
// the identity after A's row is gone.
func TestAnUnwindWaitsForABindOfTheSameIdentity(t *testing.T) {
	s, _, a, b, key := identityStack(t, "bind-holds")
	ctx := t.Context()
	gated, points := pausingDBAt(t, "", "SELECT count(*) FROM order_refunds", "INSERT INTO order_exchanges(")
	bind := s.exchangeOn(ctx, gated, b, key)
	points[0].await(t, bind)
	if err := bindInStore(ctx, s.db, a, key); err != nil {
		t.Fatalf("the bind of A: %v", err)
	}
	points[0].release()
	points[1].await(t, bind)

	// The lock covers one identity only. Each part of it has its own case: the organizer, and the exchange.
	stranger := seedExchangeSource(t, s.db, ctx, key+"-stranger", 2, 2500)
	sibling := sameOrganizerSource(t, s.db, ctx, a, key+"-sibling")
	for name, f := range map[string]exchangeFixture{"another organizer": stranger, "another exchange of the organizer": sibling} {
		limited, cancel := context.WithTimeout(ctx, 5*time.Second)
		if _, err := commercestore.BindOrderExchange(limited, s.db, exchangeOf(f, key+"-free", "").ExchangeRequest); err != nil {
			t.Errorf("a bind of %s waited for this identity: %v", name, err)
		}
		cancel()
	}

	operator, stops := pausingDBAt(t, "", "FOR UPDATE OF o")
	unwind := start(func() error {
		return unwindInStore(ctx, operator, a.organizer, commercestore.ExchangeID(a.organizer, key))
	})
	stops[0].await(t, unwind)
	stops[0].release()
	if !waitsFor(t, ctx, s.db, stops[0].pid, points[0].pid, "advisory", unwind.done) {
		t.Error("the unwind did not wait for the bind of B")
	}
	// Checkout takes a one-bigint lock before an order, and this lock comes after one. The two-integer form (objsubid 2)
	// keeps them apart.
	var locks, twoIntegers int
	if err := s.db.QueryRowContext(ctx, `SELECT count(*), count(*) FILTER (WHERE objsubid=2) FROM pg_locks
		WHERE locktype='advisory' AND pid IN ($1::int,$2::int)`, points[0].pid, stops[0].pid).Scan(&locks, &twoIntegers); err != nil {
		t.Errorf("read the advisory locks: %v", err)
	}
	if locks != 2 || twoIntegers != 2 {
		t.Errorf("%d advisory lock(s), %d in the two-integer form; want 2 and 2", locks, twoIntegers)
	}

	points[1].release()
	if err := bind.wait(t, "the bind of B"); !errors.Is(err, commercestore.ErrExchangeConflict) {
		t.Errorf("B = %v, want ErrExchangeConflict: A still has the identity", err)
	}
	if err := unwind.wait(t, "the unwind"); err != nil {
		t.Errorf("unwind = %v", err)
	}
	s.wantOnlyTheUnwind(t, ctx, a, key)
}

// settlingPool stops a request before it records its basis, and again after it finalized its target.
func settlingPool(t *testing.T) (*sql.DB, *pausePoint, *pausePoint) {
	t.Helper()
	db, points := pausingDBAt(t, "", "SET target_hold_id", "SET settling_at=COALESCE")
	return db, points[0], points[1]
}

// unwindRecord reads what the record of an unwind says about the basis.
func (s *exchangeStack) unwindRecord(t *testing.T, ctx context.Context, org, id uuid.UUID) (basis bool, hold uuid.NullUUID) {
	t.Helper()
	if err := s.db.QueryRowContext(ctx, `SELECT pre_basis_recorded, pre_target_hold_id FROM order_exchange_unwinds
		WHERE organizer_id=$1 AND exchange_id=$2`, org, id).Scan(&basis, &hold); err != nil {
		t.Errorf("read the record of the unwind: %v", err)
	}
	return basis, hold
}

// A settlement must not record its basis between the unwind's read of the exchange and its delete. The record would then
// have no hold, and nobody could release the hold that the settlement finalized.
func TestABasisCannotEnterDuringTheUnwind(t *testing.T) {
	s, policy, a, _, key := identityStack(t, "late-basis")
	ctx, id, hold := t.Context(), commercestore.ExchangeID(a.organizer, key), replayedTarget(a.organizer, key)
	gated, basis, marker := settlingPool(t)
	request := s.exchangeOn(ctx, gated, a, key)
	basis.await(t, request)

	operator, stops := pausingDBAt(t, "", "FOR UPDATE OF o", "INSERT INTO order_exchange_unwinds")
	unwind := start(func() error { _, err := s.operatorUnwind(ctx, operator, a.organizer, id); return err })
	stops[0].await(t, unwind)
	stops[0].release()
	stops[1].await(t, unwind) // it read the exchange and deleted nothing

	basis.release()
	if !waitsFor(t, ctx, s.db, basis.pid, stops[0].pid, "transactionid", request.done, marker.arrived) {
		t.Error("the writer of the basis did not wait for the unwind")
	}
	stops[1].release()
	if err := unwind.wait(t, "the unwind"); err != nil {
		t.Errorf("unwind = %v", err)
	}
	marker.release()
	if err := request.wait(t, "the request"); err == nil {
		t.Error("the request settled an exchange that was unwound")
	}
	recorded, named := s.unwindRecord(t, ctx, a.organizer, id)
	if n, state := s.inventory.count("finalize"), policy.claims.state(hold); n != 0 || state != "held" {
		t.Errorf("%d finalize call(s), the target is %s, and the record names hold %q; want 0 and held, so that it expires",
			n, state, named.UUID)
	}
	if recorded || named.Valid {
		t.Errorf("the record has basis %t and hold %v, want none", recorded, named)
	}
	s.wantOnlyTheUnwind(t, ctx, a, key)
	if _, err := s.operatorUnwind(ctx, s.db, a.organizer, id); err != nil {
		t.Errorf("the repeat of the command = %v", err)
	}
	if n := s.inventory.count("release"); n != 0 {
		t.Errorf("%d release(s), want 0: the record names no hold", n)
	}
}

// The command reads the exchange before its transaction, and a settlement can record its basis after that read. The
// first release must use the hold that the locked read found.
func TestTheFirstReleaseUsesTheHoldOfTheLockedUnwind(t *testing.T) {
	s, policy, a, _, key := identityStack(t, "first-release")
	ctx, id, hold := t.Context(), commercestore.ExchangeID(a.organizer, key), replayedTarget(a.organizer, key)
	gated, basis, marker := settlingPool(t)
	request := s.exchangeOn(ctx, gated, a, key)
	basis.await(t, request)

	operator, stops := pausingDBAt(t, "", "FOR UPDATE OF o")
	var evidence exchangeunwind.MoneyEvidence
	unwind := start(func() (err error) { evidence, err = s.operatorUnwind(ctx, operator, a.organizer, id); return err })
	stops[0].await(t, unwind) // its first read found no basis

	basis.release()
	marker.await(t, request)
	if got := policy.claims.state(hold); got != "finalizing" {
		t.Fatalf("the target is %s, want finalizing: the settlement did not get that far", got)
	}
	stops[0].release()
	if err := unwind.wait(t, "the unwind"); err != nil || evidence != exchangeunwind.Absent {
		t.Errorf("unwind = %s, %v; want absent and no error", evidence, err)
	}
	if n, state := s.inventory.count("release"), policy.claims.state(hold); n != 1 || state != "released" {
		t.Errorf("%d release(s), and the target is %s; want 1 and released", n, state)
	}
	if recorded, named := s.unwindRecord(t, ctx, a.organizer, id); !recorded || named.UUID.String() != hold {
		t.Errorf("the record has basis %t and hold %v, want hold %s", recorded, named, hold)
	}
	marker.release()
	if err := request.wait(t, "the request"); !errors.Is(err, exchanges.ErrUnwoundWhileSettling) {
		t.Errorf("request = %v, want ErrUnwoundWhileSettling", err)
	}
	s.wantOnlyTheUnwind(t, ctx, a, key)
}
