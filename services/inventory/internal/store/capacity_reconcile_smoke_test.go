//go:build smoke

package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
)

// The tests in this file cover the lapsed-hold guard of reconcileCapacity (ADR-010 TKT-674
// amendment, ADR-026) at the five sites that TKT-674 newly guarded (not the seated replay).

// lagKey marks the context of the one Transition call that lagTracer pauses.
type lagKey struct{}

// lagTracer pauses one Transition after its BEGIN and before its pool-lock statement. It
// matches the exact text of that statement (convertLock) and only in a context that
// carries lagKey (docs/learnings/2026-07-16-lock-handshakes-pin-the-exact-statement.md).
// It closes reached once, then waits for release or the end of the context.
type lagTracer struct {
	once             sync.Once
	reached, release chan struct{}
}

func (l *lagTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if ctx.Value(lagKey{}) == nil || data.SQL != convertLock {
		return ctx
	}
	l.once.Do(func() {
		close(l.reached)
		select {
		case <-l.release:
		case <-ctx.Done():
		}
	})
	return ctx
}

func (*lagTracer) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// laggingStore opens a second store on the schema of db, through a pgx connection that
// has a lagTracer. The test closes the second *sql.DB in cleanup.
func laggingStore(t *testing.T, ctx context.Context, db *sql.DB, ttl time.Duration) (*Postgres, *lagTracer) {
	t.Helper()
	var schema string
	if err := db.QueryRowContext(ctx, `SELECT current_schema()`).Scan(&schema); err != nil {
		t.Fatalf("fixture: read the schema: %v", err)
	}
	cfg, err := pgx.ParseConfig(os.Getenv("INVENTORY_MIGRATION_TEST_DATABASE_URL") + "?search_path=" + schema)
	if err != nil {
		t.Fatalf("fixture: parse the second connection config: %v", err)
	}
	tr := &lagTracer{reached: make(chan struct{}), release: make(chan struct{})}
	cfg.Tracer = tr
	fdb := stdlib.OpenDB(*cfg)
	t.Cleanup(func() { _ = fdb.Close() })
	return New(fdb, ttl), tr
}

// reconcileSite is one call R that lowers demand and reconciles a pending cut in its own
// transaction. seedA creates the 2-unit demand A and returns its claim id. When lapseA is
// true, the schedule sets the expiry of A to the current time before R runs. run returns
// an error when R did not take the intended branch.
type reconcileSite struct {
	name   string
	seedA  func(t *testing.T, fx reconcileState) uuid.UUID
	lapseA bool
	run    func(fx reconcileState) error
}

// reconcileState is the fixture of one subtest: a GA pool of capacity 4 with demand A
// (2 units) and buyer hold B (2 units), cut to 1, so capacity 4 and target 1 are stored.
type reconcileState struct {
	ctx       context.Context
	st        *Postgres
	db        *sql.DB
	org, slot uuid.UUID
	a, b      uuid.UUID
}

func buyerHold(t *testing.T, fx reconcileState, slot uuid.UUID, qty int32) uuid.UUID {
	t.Helper()
	c, _, err := fx.st.CreateHold(fx.ctx, fx.org, slot, uuid.New(), qty, 1000, "EUR", "", uuid.NewString())
	if err != nil {
		t.Fatalf("fixture: buyer hold of %d: %v", qty, err)
	}
	return c.ID
}

func releaseA(want string) func(fx reconcileState) error {
	return func(fx reconcileState) error {
		c, err := fx.st.Transition(fx.ctx, fx.org, fx.a, "released")
		if err != nil {
			return fmt.Errorf("release of A: %w", err)
		}
		if c.Status != want {
			return fmt.Errorf("release of A returned status %q, want %q", c.Status, want)
		}
		return nil
	}
}

var reconcileSites = []reconcileSite{
	{
		// store.go, the expiry branch of Transition.
		name:   "transition-expiry",
		seedA:  func(t *testing.T, fx reconcileState) uuid.UUID { return buyerHold(t, fx, fx.slot, 2) },
		lapseA: true,
		run:    releaseA("expired"),
	},
	{
		// store.go, the release branch of Transition.
		name:  "transition-release",
		seedA: func(t *testing.T, fx reconcileState) uuid.UUID { return buyerHold(t, fx, fx.slot, 2) },
		run:   releaseA("released"),
	},
	{
		// refund_returns.go, a full refund return of a confirmed claim (ADR-038).
		name: "refund-return",
		seedA: func(t *testing.T, fx reconcileState) uuid.UUID {
			return confirmedClaim(t, fx.ctx, fx.st, fx.org, fx.slot, 2, "", uuid.NewString()).ID
		},
		run: func(fx reconcileState) error {
			out, err := fx.st.ReturnRefundedCapacity(fx.ctx, fx.org, fx.a, uuid.New(), 2)
			if err != nil {
				return fmt.Errorf("refund return of A: %w", err)
			}
			if out.UnreturnedQuantity != 0 {
				return fmt.Errorf("refund return of A left %d unreturned, want 0", out.UnreturnedQuantity)
			}
			return nil
		},
	},
	{
		// operational.go, a whole release of an operational hold (ADR-023).
		name: "operational-release",
		seedA: func(t *testing.T, fx reconcileState) uuid.UUID {
			h, _, err := fx.st.PlaceOperationalHold(fx.ctx, fx.org, fx.slot, 2, "house", "front-of-house", "staff:amy", "fixture", uuid.NewString())
			if err != nil {
				t.Fatalf("fixture: operational hold: %v", err)
			}
			return h.ID
		},
		run: func(fx reconcileState) error {
			h, _, err := fx.st.ReleaseOperational(fx.ctx, fx.org, fx.a, 2, "staff:amy", "release", uuid.NewString())
			if err != nil {
				return fmt.Errorf("operational release of A: %w", err)
			}
			if h.Status != "released" {
				return fmt.Errorf("operational release of A returned status %q, want released", h.Status)
			}
			return nil
		},
	},
	{
		// reservations.go, the lazy expiry of a group reservation in DrawDownGroupReservation
		// (ADR-027).
		name: "reservation-expiry",
		seedA: func(t *testing.T, fx reconcileState) uuid.UUID {
			r, _, err := fx.st.PlaceGroupReservation(fx.ctx, fx.org, fx.slot, 2, "Acme Travel", dbNow(t, fx.ctx, fx.db).Add(time.Hour), "", "staff:amy", "fixture", uuid.NewString())
			if err != nil {
				t.Fatalf("fixture: group reservation: %v", err)
			}
			return r.ID
		},
		lapseA: true,
		run: func(fx reconcileState) error {
			_, _, err := fx.st.DrawDownGroupReservation(fx.ctx, fx.org, fx.a, uuid.New(), fx.slot, 1, 1000, "EUR", "staff:amy", "draw", uuid.NewString())
			if !errors.Is(err, ErrConflict) {
				return fmt.Errorf("draw-down of the lapsed reservation A: err = %v, want ErrConflict", err)
			}
			var status string
			if err = fx.db.QueryRowContext(fx.ctx, `SELECT status FROM claims WHERE id=$1`, fx.a).Scan(&status); err != nil {
				return fmt.Errorf("read A: %w", err)
			}
			if status != "expired" {
				return fmt.Errorf("A after the draw-down is %q, want expired", status)
			}
			return nil
		},
	},
}

func siteNamed(t *testing.T, name string) reconcileSite {
	t.Helper()
	for _, s := range reconcileSites {
		if s.name == name {
			return s
		}
	}
	t.Fatalf("no reconcile site %q", name)
	return reconcileSite{}
}

// reconcileFixture builds the fixture of one subtest; see reconcileState.
func reconcileFixture(t *testing.T, site reconcileSite) reconcileState {
	t.Helper()
	ctx, st, db := storeForTest(t, 10*time.Minute)
	org, slot := provisioned(t, ctx, st, 4)
	fx := reconcileState{ctx: ctx, st: st, db: db, org: org, slot: slot}
	fx.a = site.seedA(t, fx)
	fx.b = buyerHold(t, fx, slot, 2)
	requirePendingCut(t, ctx, st, db, org, slot, 1, 4)
	return fx
}

// poolRow is the stored pool row and the live demand that liveClaims counts.
type poolRow struct {
	capacity, confirmed, live int32
	target                    sql.NullInt32
}

func (p poolRow) String() string {
	target := "NULL"
	if p.target.Valid {
		target = fmt.Sprint(p.target.Int32)
	}
	return fmt.Sprintf("capacity %d, target %s, confirmed %d, live %d", p.capacity, target, p.confirmed, p.live)
}

func (p poolRow) is(capacity, target int32) bool {
	return p.capacity == capacity && p.target.Valid && p.target.Int32 == target
}

func readPoolRow(ctx context.Context, db *sql.DB, slot uuid.UUID) (poolRow, error) {
	var p poolRow
	err := db.QueryRowContext(ctx, `SELECT capacity, target_capacity, confirmed_quantity,
		(SELECT COALESCE(sum(quantity),0)::int FROM claims WHERE pool_id=$1 AND `+liveClaims+`)
		FROM inventory_pools WHERE slot_id=$1`, slot).Scan(&p.capacity, &p.target, &p.confirmed, &p.live)
	return p, err
}

func readPool(t *testing.T, ctx context.Context, db *sql.DB, slot uuid.UUID) poolRow {
	t.Helper()
	p, err := readPoolRow(ctx, db, slot)
	if err != nil {
		t.Fatalf("read pool: %v", err)
	}
	return p
}

// TestReconcileKeepsCutBesideALaggingFinalize executes the schedule that the lapsed-hold
// guard of reconcileCapacity exists for, at each of the five sites (ADR-010 TKT-674
// amendment).
//
// F = Transition(B, "finalizing") runs on a second connection. Its tracer pauses F after
// BEGIN and before the pool-lock statement. While F waits, B lapses (and A too at the two
// expiry sites), then R, the site call on A, runs and commits. R sees B as 'held' with an
// elapsed expiry, so B is not live demand. Then the test releases F. Transition decides
// expiry on transaction-start time (ADR-024), so F still finalizes B, and B is confirmed.
// If R had settled the cut (capacity 1, target cleared), confirmed demand 2 would be above
// the stored capacity. The guard keeps capacity 4 and target 1.
//
// The premise is read from what F returns: status 'finalizing', the expiry that the test
// wrote, and a server time before that expiry.
func TestReconcileKeepsCutBesideALaggingFinalize(t *testing.T) {
	for _, site := range reconcileSites {
		t.Run(site.name, func(t *testing.T) {
			fx := reconcileFixture(t, site)
			ctx, st, db := fx.ctx, fx.st, fx.db
			fst, tr := laggingStore(t, ctx, db, 10*time.Minute)

			type result struct {
				c   Claim
				err error
			}
			done := make(chan result, 1)
			go func() {
				c, err := fst.Transition(context.WithValue(ctx, lagKey{}, true), fx.org, fx.b, "finalizing")
				done <- result{c, err}
			}()
			// The result of F has one owner: f, filled once from done.
			var (
				f           result
				consumed    bool
				releaseOnce sync.Once
			)
			releaseF := func() { releaseOnce.Do(func() { close(tr.release) }) }
			awaitF := func() (result, error) {
				if consumed {
					return f, nil
				}
				select {
				case f = <-done:
					consumed = true
					return f, nil
				case <-ctx.Done():
					return result{}, ctx.Err()
				}
			}
			defer func() {
				releaseF()
				res, werr := awaitF()
				if !t.Failed() {
					return
				}
				pctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				p, perr := readPoolRow(pctx, db, fx.slot)
				t.Logf("probe: pool %v (err %v)", p, perr)
				for _, c := range []struct {
					name string
					id   uuid.UUID
				}{{"A", fx.a}, {"B", fx.b}} {
					var status string
					var expires sql.NullTime
					err := db.QueryRowContext(pctx, `SELECT status, expires_at FROM claims WHERE id=$1`, c.id).Scan(&status, &expires)
					t.Logf("probe: claim %s status %q, expires_at %v (err %v)", c.name, status, expires, err)
				}
				t.Logf("probe: finalize F status %q, expires_at %v, server time %v, err %v (wait err %v)",
					res.c.Status, res.c.ExpiresAt, res.c.ServerTime, res.err, werr)
			}()

			select {
			case <-tr.reached:
			case f = <-done:
				consumed = true
				t.Fatalf("the finalize returned before the pause: err=%v status=%q", f.err, f.c.Status)
			case <-ctx.Done():
				t.Fatal("timed out: the finalize neither paused nor returned")
			}

			second := fx.b
			if site.lapseA {
				second = fx.a
			}
			if _, err := db.ExecContext(ctx, `UPDATE claims SET expires_at=clock_timestamp() WHERE id IN ($1,$2)`, fx.b, second); err != nil {
				t.Fatalf("lapse: %v", err)
			}
			var lapsedAt time.Time
			var elapsed bool
			if err := db.QueryRowContext(ctx, `SELECT expires_at, expires_at <= clock_timestamp() FROM claims WHERE id=$1`, fx.b).Scan(&lapsedAt, &elapsed); err != nil {
				t.Fatalf("read the lapse of B: %v", err)
			}
			if !elapsed {
				t.Fatalf("premise: B is not elapsed after the lapse (expires_at %v)", lapsedAt)
			}

			if err := site.run(fx); err != nil {
				t.Fatalf("R: %v", err)
			}
			if p := readPool(t, ctx, db, fx.slot); !p.is(4, 1) {
				t.Errorf("pool after R = %v; want capacity 4, target 1 (the cut kept beside the lapsed hold B)", p)
			}
			if s := claimStatus(t, ctx, db, fx.b); s != "held" {
				t.Fatalf("premise: B after R is %q, want held (not swept)", s)
			}

			releaseF()
			got, err := awaitF()
			if err != nil {
				t.Fatalf("timed out waiting for the finalize: %v", err)
			}
			if got.err != nil || got.c.Status != "finalizing" {
				t.Fatalf("premise: the lagging finalize returned status %q, err %v; want finalizing", got.c.Status, got.err)
			}
			if got.c.ExpiresAt == nil || !got.c.ExpiresAt.Equal(lapsedAt) {
				t.Fatalf("premise: the finalize read expires_at %v, want the lapse %v", got.c.ExpiresAt, lapsedAt)
			}
			if !got.c.ServerTime.Before(lapsedAt) {
				t.Fatalf("premise: the finalize began at %v, not before B lapsed at %v", got.c.ServerTime, lapsedAt)
			}

			if _, err = st.Transition(ctx, fx.org, fx.b, "confirmed"); err != nil {
				t.Fatalf("confirm B: %v", err)
			}
			if s := claimStatus(t, ctx, db, fx.b); s != "confirmed" {
				t.Fatalf("premise: B after the confirm is %q, want confirmed", s)
			}
			final := readPool(t, ctx, db, fx.slot)
			if !final.is(4, 1) || final.confirmed != 2 {
				t.Errorf("final pool = %v; want capacity 4, target 1, confirmed 2", final)
			}
			if final.confirmed+final.live > final.capacity {
				t.Errorf("final pool = %v: confirmed + live demand is above the stored capacity", final)
			}
		})
	}
}

// TestReconcileSettlesCutAtEverySite shows that each of the five sites still settles a
// pending cut when the pool has no lapsed 'held' claim. B is live, so demand after R is
// 0 + 2 = 2, above the target 1: capacity follows demand down to GREATEST(1, 2) = 2 and the
// target stays. At the two expiry sites A is 'expired' with an elapsed expiry when the
// reconcile runs, so this test also covers the status predicate of the guard. The pool row
// and claim A must have the same xmin: R wrote A and reconciled the pool in one
// transaction.
func TestReconcileSettlesCutAtEverySite(t *testing.T) {
	for _, site := range reconcileSites {
		t.Run(site.name, func(t *testing.T) {
			fx := reconcileFixture(t, site)
			ctx, db := fx.ctx, fx.db
			if site.lapseA {
				if _, err := db.ExecContext(ctx, `UPDATE claims SET expires_at=clock_timestamp() WHERE id=$1`, fx.a); err != nil {
					t.Fatalf("lapse A: %v", err)
				}
			}
			var bStatus string
			var bLive bool
			if err := db.QueryRowContext(ctx, `SELECT status, expires_at > clock_timestamp() FROM claims WHERE id=$1`, fx.b).Scan(&bStatus, &bLive); err != nil {
				t.Fatalf("read B: %v", err)
			}
			if bStatus != "held" || !bLive {
				t.Fatalf("premise: B is %q, live %v; want held with a future expiry", bStatus, bLive)
			}

			if err := site.run(fx); err != nil {
				t.Fatalf("R: %v", err)
			}
			if p := readPool(t, ctx, db, fx.slot); !p.is(2, 1) {
				t.Errorf("pool after R = %v; want capacity 2, target 1", p)
			}
			var poolXmin, claimXmin string
			if err := errors.Join(
				db.QueryRowContext(ctx, `SELECT xmin::text FROM inventory_pools WHERE slot_id=$1`, fx.slot).Scan(&poolXmin),
				db.QueryRowContext(ctx, `SELECT xmin::text FROM claims WHERE id=$1`, fx.a).Scan(&claimXmin),
			); err != nil {
				t.Fatalf("read xmin: %v", err)
			}
			if poolXmin != claimXmin {
				t.Errorf("the pool row and claim A committed in different transactions: xmin of pool %s, of A %s", poolXmin, claimXmin)
			}
		})
	}
}

// TestReconcileGuardCountsOnlyLapsedHoldsOfThePool gives the pool predicate one GA case and
// pins the guard's NULL-expiry behaviour. In "other-pool", a lapsed, unswept hold C in
// another pool of the organizer does not keep the cut of pool P. In "no-expiry", an
// operational hold (expires_at NULL, ADR-023) is live demand and does not keep the cut.
func TestReconcileGuardCountsOnlyLapsedHoldsOfThePool(t *testing.T) {
	t.Run("other-pool", func(t *testing.T) {
		site := siteNamed(t, "transition-release")
		fx := reconcileFixture(t, site)
		ctx, st, db := fx.ctx, fx.st, fx.db
		otherSlot := uuid.New()
		if err := st.Provision(ctx, uuid.New(), otherSlot, fx.org, 4); err != nil {
			t.Fatalf("fixture: provision pool Q: %v", err)
		}
		c := buyerHold(t, fx, otherSlot, 1)
		if _, err := db.ExecContext(ctx, `UPDATE claims SET expires_at=clock_timestamp() WHERE id=$1`, c); err != nil {
			t.Fatalf("lapse C: %v", err)
		}

		if err := site.run(fx); err != nil {
			t.Fatalf("R: %v", err)
		}
		if p := readPool(t, ctx, db, fx.slot); !p.is(2, 1) {
			t.Errorf("pool P after R = %v; want capacity 2, target 1", p)
		}
		var status string
		var elapsed bool
		if err := db.QueryRowContext(ctx, `SELECT status, expires_at <= clock_timestamp() FROM claims WHERE id=$1`, c).Scan(&status, &elapsed); err != nil {
			t.Fatalf("read C: %v", err)
		}
		if status != "held" || !elapsed {
			t.Errorf("C is %q, elapsed %v; want held and elapsed", status, elapsed)
		}
	})

	t.Run("no-expiry", func(t *testing.T) {
		fx := reconcileFixture(t, siteNamed(t, "operational-release"))
		ctx, st, db := fx.ctx, fx.st, fx.db
		c, err := st.Transition(ctx, fx.org, fx.b, "released")
		if err != nil || c.Status != "released" {
			t.Fatalf("release of B: status %q, err %v; want released", c.Status, err)
		}
		if p := readPool(t, ctx, db, fx.slot); !p.is(2, 1) {
			t.Errorf("pool after the release of B = %v; want capacity 2, target 1", p)
		}
		var status string
		var noExpiry bool
		if err = db.QueryRowContext(ctx, `SELECT status, expires_at IS NULL FROM claims WHERE id=$1`, fx.a).Scan(&status, &noExpiry); err != nil {
			t.Fatalf("read A: %v", err)
		}
		if status != "held" || !noExpiry {
			t.Errorf("operational hold A is %q, NULL expiry %v; want held with a NULL expiry", status, noExpiry)
		}
	})
}
