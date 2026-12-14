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
  (TKT-627 decision 20).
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

**Limit: a reconcile beside a lagging `Transition`, in other sites.** This schedule comes from
the code and no test executes it. Take a seated pool with a pending target of 1 and two two-seat
buyer holds, A and B. A `Transition` that finalizes B starts before B lapses, then waits for the
pool lock. After B lapses, a `Transition` that expires A (A has lapsed too) or releases A gets
the pool lock first and reconciles with no sweep. Its `liveClaims` uses its own `now()`, so it
counts neither A nor B: it stores capacity 1 and clears the target. Then the finalizing
`Transition` gets the lock and admits B on its transaction-start time (ADR-024, on purpose), so
demand becomes 2 against a stored capacity of 1. The seated replay expiry no longer has this
schedule, because it keeps the cut while B is `held` and elapsed (the rule above). This class
existed before TKT-627.

Five other sites reconcile with no sweep. These lines are at `cc9bdb65`:

- the expiry branch of `Transition` (`services/inventory/internal/store/store.go:921`);
- the release branch of `Transition` (`store.go:973`);
- `ReleaseOperational` (`services/inventory/internal/store/operational.go:315`);
- `ReturnRefundedCapacity` (`services/inventory/internal/store/refund_returns.go:154`);
- the reservation expiry (`services/inventory/internal/store/reservations.go:300`).

A seated pool can reach three of them: the two `Transition` branches, and
`ReturnRefundedCapacity` through a full seated return (`refund_returns.go:113-135`). If A is
two confirmed seats instead of a hold, a full refund of A lowers confirmed demand to 0 and
stores capacity 1 in the same way. The other two sites are GA-only, because a seated pool
refuses operational holds (`operational.go:192-198`) and group reservations
(`reservations.go:59-63`). On a GA pool they have the same schedule: for example, the full
release of a two-unit operational hold. A follow-up ticket, filed when TKT-627 merges, owns
these sites. That ticket verifies its own scope; this ADR does not claim that one fix covers all
five.

What the schedule changes in those sites:

- **The stored invariant breaks.** The committed state can have confirmed demand above the
  stored capacity. With B confirmed, `confirmed_quantity` is 2 and `capacity` is 1. This
  breaks the stored invariant of this ADR and of ADR-026 (`reconcileCapacity` never sets
  capacity below demand). It also matches the oversell predicate of the load test
  (`smoke/internal/loadtest/loadtest.go:231-235`: confirmed plus live held above capacity). No
  CHECK ties `confirmed_quantity` to `capacity`, so B can still confirm. Fresh seated
  admission still refuses new holds: `checkSeatedHoldCapacity`
  (`services/inventory/internal/store/seat_claims.go:910-922`) compares demand plus the
  request with the target, or with the stored capacity when there is no target, and refuses
  every new hold at capacity 1 and demand 2. That limits the damage, but it does not restore
  the stored invariant.
- **Staff see a different number.** The staff availability read
  (`services/inventory/internal/store/operational.go:452-458`) shows `effectiveCapacity`, the
  larger of the target (or capacity) and demand. It shows capacity 2 and no target, while the
  stored capacity is 1. The draining cut is no longer visible as a target.
- **The next adjustment records the stored value.** A later `AdjustCapacity` reads the stored
  capacity after its sweep (`services/inventory/internal/store/capacity.go:60-66`). It returns
  `capacity_before` 1, not the 2 that staff saw, and records 1 in `claim_history.quantity`
  (`services/inventory/internal/store/capacity.go:76-85`).

TKT-627 adds no sweep to the replay, because a sweep would refuse the in-flight finalize that
ADR-024 protects. The lines in the list of effects above are at `5ce06308`. They are the same
at `cc9bdb65`, because no file they cite changed between the two revisions.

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
