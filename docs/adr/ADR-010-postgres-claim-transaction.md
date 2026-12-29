# ADR-010: PostgreSQL claim transaction and hold lifecycle

## Status

Accepted (approved at the TKT-27 plan gate, 2026-07-12)

## Context

All dated-slot inventory models need one correctness boundary that prevents oversell under
contention. Holds also need retry-safe creation, deterministic expiry, and terminal transitions
without relying on an in-memory lock or cleanup worker.

## Decision

The inventory database is the sole write-side correctness boundary. Each mutation locks the
inventory pool row first, then its claim rows. Operations addressed by hold ID discover the
immutable pool ID with a non-locking read before taking locks, then re-read the claim after locking
the pool. This gives every path the same pool-to-claim lock order.

A claim is `held`, `confirmed`, `released`, or `expired`; the last three are terminal. PostgreSQL
time decides expiry. A transaction expires due holds before capacity accounting, so cleanup jobs
are optional optimizations rather than correctness machinery. Confirmed plus unexpired-held
quantity may never exceed pool capacity.

Hold creation requires an organizer-scoped idempotency key. Its canonical request fingerprint is
persisted: the same key and request replay the original result; the same key with different input
conflicts. A key is single-use across the claim's full lifecycle and never creates a second
reservation. For buyer holds (`CreateHold`, `CreateSeatHold` and `CreateBestAvailableSeatHold`),
replay after release or expiry differs across three shipped cases. All lines in this list are at
`cd9610b8`.

- **Seated holds (`CreateSeatHold`, `CreateBestAvailableSeatHold`).** A replay of an elapsed
  `held` claim, a released claim or an already-expired claim is refused with
  `ErrSeatClaimSpent`, which wraps `ErrConflict`
  (`services/inventory/internal/store/store.go:109`). The refusals are in `CreateSeatHold`
  (`services/inventory/internal/store/seat_claims.go:714`, `:721`, `:727`, `:728`) and in
  `CreateBestAvailableSeatHold` (`:1627`, `:1634`, `:1636`, `:1637`). The replay first moves an
  elapsed `held` claim to `expired` in its own transaction (`expireSeatedReplay`, `:866`). The
  reason for the refusal: returning the claim would re-pin seats that are free again and report
  a false success. Pinned by `TestSeatedExpiredReplay`, in both seated modes and with its
  `/released` subtests (`services/inventory/internal/store/seat_claims_smoke_test.go`), and by
  `TestBestAvailableReplayRefusesATerminalClaimWithLiveSeats`
  (`services/inventory/internal/store/best_available_smoke_test.go`), which asserts
  `ErrConflict`, not the sentinel.
  The best-available path also refuses a replay whose claim's seat rows are not all live, or
  whose live count differs from its quantity, with a bare `ErrConflict`
  (`services/inventory/internal/store/seat_claims.go:1663`, `:1664`). In practice this is a
  confirmed claim after a full refund return, or a skew that the schema permits; a partial
  return of a seated claim is refused
  (`services/inventory/internal/store/refund_returns.go:132`). Such a claim is spent in the
  [ADR-061](ADR-061-best-available-seat-selection.md) sense, but not `ErrSeatClaimSpent`.
  Pinned by `TestBestAvailableReplayRefusesAFullyReturnedClaim`,
  `TestBestAvailableReplayRefusesAPartiallyReleasedClaim`,
  `TestBestAvailableReplayRefusesASurplusReleasedRow` and
  `TestBestAvailableReplayRefusesAMissingRow`
  (`services/inventory/internal/store/best_available_smoke_test.go`), and by
  `TestBestAvailableFullyReturnedConfirmedClaimStaysBareConflict`
  (`services/inventory/internal/store/seat_claims_smoke_test.go`). Since TKT-662, the named-seat
  path refuses the same states with a bare `ErrConflict`
  (`services/inventory/internal/store/seat_claims.go:742`, `:747`; these two lines are at the
  TKT-662 commit). Under the pool lock it reads the claim's rows with `claimedSeats` and
  refuses unless every row is live, the live count equals the quantity, and the sorted row
  identities equal the request's canonical seat set. The third check is named-seat only,
  because that replay answers with the request's seats and not with the rows. The refusal
  returns before the commit, so the transaction writes nothing. Pinned by
  `TestNamedSeatFullyReturnedConfirmedClaimStaysBareConflict`, one test for each check
  (`TestNamedSeatReplayRefusesPartiallyReleasedRowWithMatchingQuantity`,
  `TestNamedSeatReplayRefusesQuantitySkewWithAllRowsLive`,
  `TestNamedSeatReplayRefusesSubstitutedSeatIdentity`),
  `TestNamedSeatReplayRefusesASurplusReleasedRow`, `TestNamedSeatReplayRefusesAMissingRow`, and
  the live control `TestNamedSeatReplayAllowsConfirmedClaimWithAllRowsLive` (same file).
  [ADR-031](ADR-031-seat-claim-pin-coordination.md) decision 3 states which
  seated replays reach the pin and how Inventory maps each refusal to HTTP.
  [ADR-024](ADR-024-channel-allocations.md) states the Commerce and storefront `hold_spent`
  contract.
- **GA `CreateHold`, claim already persisted as `released` or `expired`.** The replay returns
  that claim (`services/inventory/internal/store/store.go:651`). No test pins this branch at
  `cd9610b8`. This text records it as shipped and does not decide it.
- **GA `CreateHold`, `held` claim past `expires_at` at transaction start.** `Claim.expired`
  (`services/inventory/internal/store/store.go:256`) is true, so the replay expires the claim
  (`:639`) and is refused with `ErrConflict` (`:649`). Pinned by
  `TestADifferentRequestUnderAnExpiredClaimsKeyIsAKeyReuse`
  (`services/inventory/internal/store/fingerprint_replay_smoke_test.go`), where the owner's own
  retry gets `ErrConflict`.

Staff-scope holds (operational holds, [ADR-023](ADR-023-operational-holds-and-conversion.md);
group reservations, [ADR-027](ADR-027-group-agency-reservations.md)) are not in these cases. Their
replay reads the `claim_history` idempotency registry (`registryLookup`,
`services/inventory/internal/store/operational.go:142`) and returns the recorded creation
outcome. This text does not change or judge that path.

Catalog publication provisions a generic dated-slot `capacity` snapshot over JetStream;
the durable inventory consumer records event IDs and never reads the catalog database.

## Consequences

- One hot pool serializes its writes, deliberately trading per-slot throughput for a simple proof.
- Expired capacity is reclaimed on the next mutation even if no sweeper runs.
- Capacity adjustments after publication require a new explicit event and policy; they cannot
  silently overwrite a pool that already has claims.
- Quantity pools are the first adapter. Reserved seats, date ranges, and entitlements reuse the
  lifecycle and lock ordering but add their own resource constraints.

## Amendment — replay after release or expiry (TKT-652, 2026-12-06)

The Decision section said that a replay after release or expiry "returns that terminal claim".
The shipped code does that only for a GA claim already persisted as `released` or `expired`. It
refuses a seated replay of a spent claim with `ErrSeatClaimSpent`, refuses a best-available
replay whose seat rows are not all live, or whose live count differs from its quantity, with a
bare `ErrConflict`, and expires and refuses a GA replay of an elapsed `held` claim with
`ErrConflict`. The ADR text was wrong and the code is right: returning a spent seated claim
would re-pin seats that are free again and report a false success. TKT-652 replaced the sentence
in place with these three buyer-hold cases and names the test that pins each case; the GA
persisted-terminal case has no pinning test. The amended text also says that staff-scope holds
replay from the idempotency registry. The cited lines are at `cd9610b8`. TKT-652 changes no
code, test or contract behavior.

## Amendment — named-seat replay seat-row guard (TKT-662, 2026-12-14)

The seated bullet in the Decision said that the named-seat path has no seat-row check. A full
seated refund return leaves the claim `confirmed` and releases every seat row
([ADR-038](ADR-038-refund-reversal-ticket-voiding.md)), so a same-key replay of the original
named-seat request answered success, and the caller re-pinned a seat that another buyer could
hold. `TestSeatedRefundedKeyReplayCannotTakeAnotherBuyersSeat` (`smoke/seated_refund_replay_test.go`)
reproduced this through the gateway on unmodified `b889a629`: the retry answered `201` with the
refunded claim's `hold_id`, and Catalog got a second pin row on the seat, for the refunded claim,
beside the pin of the buyer who held the seat.

TKT-662 adds the seat-row guard to `CreateSeatHold`, inside the pool-locked transaction and
before `commitAvailability`, as the seated bullet now states. It refuses with a bare
`ErrConflict`, not `ErrSeatClaimSpent`, which is the answer the best-available path gives for
the same state. The claim status on refund does not change (ADR-038), and the best-available
guard does not change. [ADR-031](ADR-031-seat-claim-pin-coordination.md) records the HTTP
mapping, the tests at each tier, and the residual pin race that the guard does not close.

## Amendment — seated replay expiry settles the cut and checks its claim row (TKT-627, 2026-12-14)

Both seated writers expire an elapsed replayed `held` claim through one helper,
`expireSeatedReplay` (`services/inventory/internal/store/seat_claims.go`). Before TKT-627 the
helper had two gaps. It did not call `reconcileCapacity`, so a pending capacity target stayed
stored after the replay lowered demand. It also did not check the row count of its claim
UPDATE, so it appended an `expire` history row and released the claim's live seat rows also
when the claim was not `held`. All lines in this amendment are at `5ce06308`.

TKT-627 sets these rules:

- **The replay expiry settles a pending target in its own transaction.**
  [ADR-026](ADR-026-inventory-capacity-adjustment-clamp.md) requires a reconcile in every
  release and expiry transaction. The helper does up to four writes in this order, under the
  pool lock that the caller took: the claim UPDATE from `held` to `expired`, one `expire`
  history row, the release of the claim's live seat rows, and `reconcileCapacity`. This is the
  order of the expiry branch of `Transition`. The caller commits the writes together through
  `commitAvailability`, and invalidation follows the commit
  ([ADR-044](ADR-044-inventory-availability-cache.md)).
- **The replay keeps the cut while another elapsed hold of the pool is not swept.** Before the
  reconcile, the helper looks for another claim of the same pool that is `held` with an elapsed
  `expires_at` (`status='held' AND expires_at IS NOT NULL AND expires_at <= now()`). If one
  exists, the helper does not reconcile, and the pending cut stays stored. The reason:
  `reconcileCapacity` counts only live claims, so it does not count that claim as demand. But a
  `Transition` that finalizes that claim can have started before the TTL elapsed and wait for
  the pool lock. It decides expiry on its transaction-start time
  ([ADR-024](ADR-024-channel-allocations.md), on purpose), so it can still finalize and then
  confirm the claim. A reconcile before it could set the stored capacity below the confirmed
  demand, which the ADR-026 clamp forbids. The helper cannot know whether such a `Transition`
  waits, so it keeps the cut. The query does not exclude the replayed claim by id, because the
  first write already moved that claim to `expired` in the same transaction
  (TKT-627 decision 20). Since TKT-674 the check is inside `reconcileCapacity`, so the helper
  always calls it and the call leaves the pool row unchanged while such a claim exists (the
  [TKT-674 amendment](#amendment--the-lapsed-hold-guard-lives-in-reconcilecapacity-tkt-674-2026-12-19)).
- **A kept cut settles only in a transaction that reconciles and commits.** The criterion is the
  outcome of the transaction, not the answer that the caller gets. The cut settles only when a
  transaction runs `reconcileCapacity`, directly or through `sweepExpired` (which decides expiry
  on the start time of that transaction), and then commits. A rollback leaves the stored cut
  unchanged. Two examples. A later seated replay that expires the last elapsed `held` claim of
  the pool reconciles, commits, and then returns `ErrSeatClaimSpent`: the caller gets a refusal,
  but the cut settles. A fresh seated hold that sweeps and then returns `ErrUnavailable` rolls
  back, so it settles nothing. This text replaces the settlement wording of TKT-627 decision 20.
- **Reads while the cut is kept.** Effective capacity and admission stay correct, because they
  derive from `liveClaims`. The staff availability read does not hide the kept cut: it returns
  the stored `target_capacity` until the cut settles
  (`services/inventory/internal/store/operational.go:438-458`, served by
  `services/inventory/internal/api/operational.go:260-265`, both at `cc9bdb65`). A committed
  reconcile clears that target only when demand is at or below it
  (`services/inventory/internal/store/capacity.go:110-115` at `cc9bdb65`). Above the target, the
  reconcile lowers capacity to the demand, and the target stays.
- **The helper writes only when its claim UPDATE changed exactly one row.** If the count is
  not 1, the helper returns an error that wraps `ErrConflict` and does not wrap
  `ErrSeatClaimSpent`. It returns before the history row, the seat release and the reconcile.
  The caller returns the error, the transaction rolls back, and nothing is invalidated. The
  HTTP answer is a 409 with no `hold_spent` code, so the storefront keeps its key
  ([ADR-024](ADR-024-channel-allocations.md)).
- **The answer of a successful replay expiry does not change.** It is `ErrSeatClaimSpent`, a
  zero `SeatHold`, no pins, and no Catalog call.
- **The replay expiry does not unpin.** [ADR-031](ADR-031-seat-claim-pin-coordination.md)
  decision 4 stands: the operator `reconcile-pins` command reclaims the pin of a claim that a
  replay expired. Immediate unpinning needs a separate decision.

**Limit of the row-count guard.** Today the guard cannot fire from either writer. The pool
lock and `Claim.expired` make sure that the claim is `held` when the helper runs. That comes
from policy, not from structure: every in-repo claim status writer locks the pool row first,
and the replay lookup does not lock the claim row. So the guard protects only against an
honest in-repo writer that skips the pool lock. It does not protect against a writer with
database access, which can bypass the guard. `claim_history` has no hash chain, so such a
writer can rewrite, delete or roll back history rows, and nothing detects it
([ADR-021](ADR-021-ticket-lifecycle-trail-integrity.md)). The ADR-021 rollback limit does not
change.

**Limit: a reconcile beside a lagging `Transition`, in other sites.** When TKT-627 merged, five
other sites reconciled with no sweep and without the check above: the expiry and the release
branches of `Transition`, `ReturnRefundedCapacity`, `ReleaseOperational` and the reservation
expiry in `DrawDownGroupReservation`. A GA pool can reach all five. A seated pool can reach
three: the two `Transition` branches, and `ReturnRefundedCapacity` through a full seated
return, because a seated pool refuses operational holds and group reservations. TKT-674 closed
this limit for every caller; the [TKT-674 amendment](#amendment--the-lapsed-hold-guard-lives-in-reconcilecapacity-tkt-674-2026-12-19) records the schedule, the
executed evidence and the effects that the schedule had before the fix.

**Exclusion.** The GA replay expiry in `CreateHold`
(`services/inventory/internal/store/store.go:639-650`) keeps both gaps: it does not reconcile,
and it does not check its row count. TKT-627 does not change GA replay.

**Tests.** All are smoke tests on real PostgreSQL in
`services/inventory/internal/store/seat_claims_smoke_test.go`, unless the text names another
file.

- `TestSeatedExpiredReplaySettlesPendingCut`, in both seated modes, with the remaining demand
  above and equal to the target after the expiry: the committed capacity and target at invalidation,
  and the xmin of the pool row equal to the xmin of the expired claim row (one transaction).
- `TestSeatedExpiredReplayRollsBackOnCommitFailure`: with a pending cut, a failed commit keeps
  capacity 4 and target 1, the claim `held`, its seats live, and no invalidation.
- `TestExpireSeatedReplayLeavesANonHeldClaimAlone`: a direct call with no pool lock on a
  `finalizing`, a `confirmed` and an `expired` claim. Each call gets a bare `ErrConflict`, and
  the status, the `expire` history rows, the pool's live seat set, the capacity and the target
  do not change in the transaction. Each pool has a pending cut and a hold that the fixture
  moves to `expired` after the cut with no reconcile, so a reconcile before the guard changes
  the capacity. That hold is not a lapsed `held` claim, because a lapsed `held` claim would
  stop the reconcile.
- `TestSeatedExpiredReplayKeepsCutBesideALapsedHold`, in both seated modes: another claim of
  the pool is `held`, elapsed and not swept. The replay expires its own claim and keeps
  capacity 4 and target 1. The other claim stays `held` with its live seats. Then
  `ReconcileSeatClaimStates` sweeps the pool, and the cut settles at capacity 1 with no target.
- `TestSeatedExpiredReplayIgnoresALapsedHoldInAnotherPool`, in both seated modes: a lapsed,
  unswept `held` claim in another pool of the same organizer does not stop the reconcile. The
  replayed pool settles at capacity 2 and target 1.
- `TestSeatedExpiredReplay`: the replay of an elapsed hold returns `ErrSeatClaimSpent` with a
  zero `SeatHold`.
- `TestOfferingStateProblemsAreDistinguishable`
  (`services/inventory/internal/api/server_test.go`, a unit test): a wrapped `ErrConflict`
  maps to a 409 with no code.

## Amendment — the lapsed-hold guard lives in reconcileCapacity (TKT-674, 2026-12-19)

TKT-674 moves the lapsed-hold check of the TKT-627 amendment from `expireSeatedReplay` into
`reconcileCapacity` (`services/inventory/internal/store/capacity.go`).

**Rule.** `reconcileCapacity` leaves the pool row unchanged while the pool has a `held` claim
whose expiry has elapsed and that no sweep has marked `expired`. Its `UPDATE` has one more
predicate:

```sql
AND NOT EXISTS (SELECT 1 FROM claims WHERE pool_id=$1 AND status='held'
                AND expires_at <= now())
```

The check uses `now()`, the same clock as `liveClaims` in the same statement. A claim with no
expiry (an operational hold, [ADR-023](ADR-023-operational-holds-and-conversion.md)) never
matches: it is live demand. The check runs under the pool lock that each caller already holds.

**Every caller gets it.** The seven callers are: the expiry branch and the release branch of
`Transition`, `ReturnRefundedCapacity`, `ReleaseOperational`, the reservation expiry in
`DrawDownGroupReservation`, `expireSeatedReplay` (both seated writers), and `sweepExpired`. In
`sweepExpired` the predicate matches nothing, because the sweep expired those claims on the same
`now()` just before. `expireSeatedReplay` no longer runs its own query; its replayed claim does
not match, because its first write moved that claim to `expired`.

**The schedule.** If the `Transition` F that finalizes buyer claim B gets the pool lock before
the reconciler R, the schedule is safe: F moves B to `finalizing`, and R then counts B as live.
The defect needs three things: F begins before B's expiry, R begins at or after B's expiry, and
R gets the pool lock before F. The order in which F and R request the lock does not decide this,
because a third transaction can hold the lock while both wait. R then sees B `held` and elapsed,
so `liveClaims` does not count it. Before TKT-674 the reconcile stored the lower capacity and
cleared the target. The `Transition` then took the pool lock and admitted B on its
transaction-start time ([ADR-024](ADR-024-channel-allocations.md), on purpose), so B was
finalized and confirmed above the stored capacity.

**Executed evidence.** Smoke tests on real PostgreSQL in
`services/inventory/internal/store/capacity_reconcile_smoke_test.go`, one subtest per site:

- `TestReconcileKeepsCutBesideALaggingFinalize` runs the schedule at the five sites on a GA
  pool of capacity 4, with demand A (2 units), buyer hold B (2 units) and a cut to 1 (capacity
  4, target 1). A pgx `QueryTracer` on a second connection pauses the finalize of B after its
  BEGIN and before its pool-lock statement. B (and A at the two expiry sites) lapses, the site
  call on A commits, then the finalize resumes and B is confirmed. The premise is read from
  what the finalize returns: status `finalizing`, and a server time before B's expiry. Before
  the fix (at `d9151f0e`) all five sites ended with the same values: capacity 1 and target NULL
  after the site call, and capacity 1, target NULL and `confirmed_quantity` 2 at the end. With
  the guard, capacity 4 and target 1 stay, and confirmed 2 is within capacity.
- `TestReconcileSettlesCutAtEverySite`: with B live, each site still settles the cut in the
  transaction that writes A (capacity 2, target 1; the xmin of the pool row is the xmin of A).
- `TestReconcileGuardCountsOnlyLapsedHoldsOfThePool`: a lapsed hold in another pool does not keep
  the cut, and an operational hold with no expiry does not keep it.

**What the result before the fix changed.**

- **The stored invariant broke.** The committed pool had `confirmed_quantity` 2 and `capacity`
  1, against this ADR and [ADR-026](ADR-026-inventory-capacity-adjustment-clamp.md)
  (`reconcileCapacity` never sets capacity below demand). The state matched the oversell
  predicate of the load test (`smoke/internal/loadtest/loadtest.go`: confirmed plus live held
  above capacity). No CHECK ties `confirmed_quantity` to `capacity`, so B could still confirm.
  Fresh admission still refused new holds at capacity 1 and demand 2, which limited the damage
  but did not restore the stored invariant.
- **Staff saw a different number.** The staff availability read shows `effectiveCapacity`, the
  larger of the target (or capacity) and demand: capacity 2 and no target, while the stored
  capacity was 1.
- **The next adjustment recorded the stored value.** A later `AdjustCapacity` reads the stored
  capacity after its sweep, so it returned `capacity_before` 1, not the 2 that staff saw, and
  recorded 1 in `claim_history.quantity`.

**Settle rule.** A kept cut settles in a later transaction that reconciles while the pool has no
lapsed `held` claim and then commits: after a sweep, or after the last lapsed claim was expired on
its own (for example a group reservation that `DrawDownGroupReservation` expires). A rollback settles nothing: a fresh hold
that sweeps and is then refused rolls back its sweep. This replaces the "every fresh hold
settles a kept cut" consequence that the TKT-674 shaping recorded.

**Consequences.**

- A lapsed group reservation, or a lapsed hold that no checkout will ever finalize, also keeps
  the cut until a committed transaction reconciles with no lapsed `held` claim left. Only a buyer
  claim can enter the finalize path of `Transition`, so the guard keeps the cut for a lapsed
  reservation conservatively: it does not check the claim kind, and it cannot know whether a
  lagging finalize exists.
- A kept cut can stay stored for a long time while a cut drains, because a refused fresh hold
  rolls back its sweep. The stored capacity then stays above demand, which is the safe side:
  admission and effective capacity derive from `liveClaims`. Before TKT-674 a release or a
  refund settled the row at once.
- While the cut is kept, the staff availability read returns the stored `target_capacity`.
- Each reconcile runs one more existence check. It can use the existing
  `claims_pool_status_expiry` index. Its cost is not measured.

**Rejected options.**

- Copy the check at each site, as TKT-627 did in `expireSeatedReplay`: five more copies, and a
  new caller can forget it.
- Call `sweepExpired` at each site: it refuses the in-flight finalize that ADR-024 protects.
- Count lapsed `held` claims as demand in `reconcileCapacity`: capacity would follow demand
  partly down, but it adds a second demand predicate beside `liveClaims`, changes the value that
  `TestSeatedExpiredReplayKeepsCutBesideALapsedHold` pins (capacity 4 to 2), and buys only
  bookkeeping precision, because reads and admission already derive from `liveClaims`.

**Unchanged exclusion.** The GA replay expiry in `CreateHold` still does not reconcile and does
not check its row count, as the TKT-627 amendment states.

## Amendment — one copy of the claim steps (2026-12-29)

The pool lock, the capacity check, the channel check, the buyer insert and the carve of a hold were copied in each writer.
A correction reached one copy and not the others: TKT-662 repaired the named-seat replay long after the best-available
one had the same guard. These steps now exist once, in `services/inventory/internal/store/pool.go`:

| Step | Function | Used by |
|---|---|---|
| Lock the pool, read it, and refuse another organizer | `lockPool` | every writer that receives a slot from a caller. Seated provisioning and the offering events keep their own lock statements. |
| Lock the pool of a known claim | `lockPoolRow` | release, conversion, transition, refund return, provisioning, reconciliation |
| Limit and demand | `lockedPool.headroom` | every writer that adds demand |
| Window, seller, code | `admitChannel` | `CreateHold`, `PlaceGroupReservation` |
| Buyer claim with its TTL | `insertBuyerHold` | all five buyer grants |
| Take quantity out of a hold | `carve` | release, conversion, draw-down |

`CreateSeatHold` and `CreateBestAvailableSeatHold` are now one transaction, `holdSeats` in `seat_holds.go`. They differ
only in how the seats are chosen and in the comparison of a replay with the named seats.

- The decision of this ADR does not change: the pool lock is first, the replay is before the offering guard, and capacity
  is last. Each writer still has its own sequence of the steps. There is no generic claim engine.
- The draw-down keeps its own lock statement, because a contention test must tell it from the other waiters.
- Function and line references in the earlier amendments, and in ADR-031, name the code of their date.
