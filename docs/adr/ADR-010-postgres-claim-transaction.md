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
