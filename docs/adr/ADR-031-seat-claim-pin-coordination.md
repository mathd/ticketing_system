# ADR-031: Seat-claim ↔ catalog pin coordination (hold-then-pin)

Date: 2026-07-21

## Status

Accepted (TKT-80 / US-017)

## Context

Reserved seating enters the claim core (TKT-80): a buyer holds a specific set of seats on
a seated slot, with per-seat oversell impossible. Two facts constrain how this is built:

- **Inventory is the sole write-side correctness boundary and never reads or writes the
  catalog database** (ADR-010, ADR-002). Seat identities and the pin table
  (`seat_map_pins`) live in **catalog**; inventory owns the claim.
- **ADR-029** already defined the pin contract catalog exposes — `PinSeat`/`UnpinSeat`
  under a family advisory lock, keyed on `(map_family_id, seat_identity, pinned_by)`,
  `pinned_by` free-form so a hold writes `"hold:<claim_id>"`. It left *how* an inventory
  hold reaches that contract to this ticket.

Per-seat "at most one live claim" (AC1) cannot be catalog's job: `seat_map_pins` UNIQUE
includes `pinned_by`, so two different holds pin the same seat without conflict. And the
map-edit safety (AC3) *is* catalog's job: `EditSeatMap` hard-rejects an edit that would
orphan a pinned identity, so a held seat must have a pin. So the design must split the two
guarantees across the two services and coordinate them across two databases with no
distributed transaction.

## Possible Solutions

- **Option 1 — hold-then-pin (chosen).** Inventory commits the hold first (per-seat
  uniqueness enforced by an inventory-side partial unique index), then the API-layer
  caller pins the seats in catalog over an internal HTTP batch endpoint. Only the winning
  claimant reaches catalog.
- **Option 2 — pin-first with a durable intent/outbox and a recovery worker.** Pin in
  catalog before committing the hold; a durable `seat_hold_intents` + `seat_unpin_outbox`
  and a background worker reconcile crashes.
- **Option 3 — event-driven pinning.** Inventory emits a seat-held event; catalog consumes
  it and pins. Requires inventory's first event producer and an outbox.

## Decision

**Option 1, hold-then-pin**, with these rules:

1. **Inventory owns per-seat uniqueness.** A `claim_seats` child table (one row per held
   seat under one buyer claim, `quantity = len(seats)`) with a partial unique index
   `(pool_id, seat_identity) WHERE released_at IS NULL`. `released_at IS NULL` covers
   held, finalizing **and** confirmed — the finalizing window is exactly where a
   status-based predicate leaks a double-hold. `released_at` is set **in the same
   transaction** as the claim's terminal (expired/released) flip: an already-expired claim
   is never revisited, so a decoupled update would block the seat forever.

2. **Seated pools are a distinct inventory kind.** `inventory_pools.inventory_kind ∈
   {ga, seated}` + a `seat_map_id`; the GA quantity path and the four staff claim-insert
   entry points reject a seated pool (else fungible tickets sell over reserved seats). The
   pool is provisioned from the **existing catalog schema-4 seated publication** — no event
   schema bump, no access-service change. Its `capacity` is the venue GA snapshot used as a
   **coarse ceiling**; the tight per-seat oversell boundary is the unique index plus
   `PinSeats` existence-validation.

3. **Pin coordination = hold-then-pin + a replay-re-pin invariant.** After the hold
   commits, the caller batch-pins the seats. **A success response is returned only after
   the pins exist, and an idempotent replay re-asserts the batch pin before returning the
   claim** — so commerce can never hold a claim id whose seats were not pinned. Both seated
   entry points use one caller, `finishSeatHold`
   (`services/inventory/internal/api/server.go:468`; all lines in decisions 3 and 4 are at
   `cd9610b8`). It pins at `:529` for a fresh hold and for a replay. Pinned by
   `TestCreateSeatHoldReplayRepins`
   (`services/inventory/internal/api/seat_handler_smoke_test.go`) and
   `TestBestAvailableHandlerReplayRePinsTheOriginalSeats`
   (`services/inventory/internal/api/best_available_handler_smoke_test.go`).

   **Which replays reach the pin (TKT-652).** The store decides this for each entry point,
   before `finishSeatHold` pins:
   - Named-seat `CreateSeatHold` refuses a replay of an elapsed `held` claim, a released claim
     or an already-expired claim with `ErrSeatClaimSpent`, which wraps `ErrConflict`
     (`services/inventory/internal/store/seat_claims.go:714`, `:721`, `:727`, `:728`).
     Returning such a claim would re-pin seats that are free again and report a false
     success. Since TKT-662, it replays an unexpired `held`, a `finalizing` or a `confirmed`
     claim only when the claim's seat rows are exactly live: every row is live, the live count
     equals the quantity, and the sorted row identities equal the request's canonical seat set.
     Otherwise it refuses with a bare `ErrConflict`
     (`services/inventory/internal/store/seat_claims.go:742`, `:747`; these lines are at the
     TKT-662 commit). The main case is a confirmed claim whose seat rows a full refund return
     released (`services/inventory/internal/store/refund_returns.go:134`). The third check is
     named-seat only: this replay answers with the request's seats, not with the rows. Catalog
     does not arbitrate holders, so this guard is the only check that keeps a replay from
     pinning a seat that another buyer holds. A replay that passes the guard answers with the
     request's seats, and `finishSeatHold` re-pins them. The guarantee holds at the locked
     check; the TKT-662 amendment below records the race that remains after it.
   - Best-available `CreateBestAvailableSeatHold` refuses the same three cases with
     `ErrSeatClaimSpent` (`services/inventory/internal/store/seat_claims.go:1627`, `:1634`,
     `:1636`, `:1637`), for the same reason. It also refuses a replay whose claim's seat rows
     are not all live, or whose live count differs from its quantity, with a bare
     `ErrConflict` (`:1663`, `:1664`). Such a claim is spent in the
     [ADR-061](ADR-061-best-available-seat-selection.md) sense, but not `ErrSeatClaimSpent`.
     Otherwise it replays the claim's own seat rows (`:1667`).

   `finishSeatHold` answers `ErrSeatClaimSpent` with `409` and `code: "hold_spent"`
   (`services/inventory/internal/api/server.go:516`, `:517`), and a bare `ErrConflict` with the
   code-less `409` of `problem` (`:520`). Both return before `PinSeats` (`:529`).
   [ADR-024](ADR-024-channel-allocations.md) states the Commerce and storefront `hold_spent`
   contract.

   **What each test pins.** At `cd9610b8`, the Inventory handler test pins `hold_spent` only for
   a named-seat released replay (`TestCreateSeatHoldDeterministicRejectReleasesAndBlocksReplay`,
   `services/inventory/internal/api/seat_handler_smoke_test.go`). The elapsed, already-expired
   and best-available cases reach the same `finishSeatHold` branch through the store sentinel
   that `TestSeatedExpiredReplay` pins in both seated modes
   (`services/inventory/internal/store/seat_claims_smoke_test.go`). No handler test sends a
   best-available spent replay. `TestOfferingStateProblemsAreDistinguishable`
   (`services/inventory/internal/api/server_test.go`) pins that `problem` answers both
   `ErrConflict` and `ErrSeatClaimSpent` with a code-less `409`; it does not cover the
   `hold_spent` mapping in `finishSeatHold`.
   `TestBestAvailableReplayRefusesATerminalClaimWithLiveSeats`
   (`services/inventory/internal/store/best_available_smoke_test.go`) pins the terminal-status
   refusal as `ErrConflict`, not the sentinel. The best-available seat-row guard (`:1663`,
   `:1664`) is pinned as `ErrConflict` by `TestBestAvailableReplayRefusesAFullyReturnedClaim`,
   `TestBestAvailableReplayRefusesAPartiallyReleasedClaim`,
   `TestBestAvailableReplayRefusesASurplusReleasedRow` and
   `TestBestAvailableReplayRefusesAMissingRow` (same file), and
   `TestBestAvailableFullyReturnedConfirmedClaimStaysBareConflict` (same file as
   `TestSeatedExpiredReplay`) pins that a fully returned best-available claim stays a bare
   `ErrConflict`, not `ErrSeatClaimSpent`. Since TKT-662, the named-seat seat-row guard is
   pinned as a bare `ErrConflict` by seven store tests in the same file as
   `TestSeatedExpiredReplay`: one test for each check
   (`TestNamedSeatReplayRefusesPartiallyReleasedRowWithMatchingQuantity`,
   `TestNamedSeatReplayRefusesQuantitySkewWithAllRowsLive`,
   `TestNamedSeatReplayRefusesSubstitutedSeatIdentity`), the surplus-row and missing-row input
   classes (`TestNamedSeatReplayRefusesASurplusReleasedRow`,
   `TestNamedSeatReplayRefusesAMissingRow`), the full return through the real refund write
   (`TestNamedSeatFullyReturnedConfirmedClaimStaysBareConflict`), and a live control whose
   projected row order differs from the canonical order
   (`TestNamedSeatReplayAllowsConfirmedClaimWithAllRowsLive`).
   `TestCreateSeatHoldFullyReturnedConfirmedReplayReturnsCodeless409WithoutPinning`
   (`services/inventory/internal/api/seat_handler_smoke_test.go`) pins the code-less `409` and
   zero `PinSeats` calls at the handler. `TestSeatedRefundedKeyReplayCannotTakeAnotherBuyersSeat`
   (`smoke/seated_refund_replay_test.go`) pins the public `409 {"error":"inventory unavailable"}`
   through the gateway, and that the claims, the live seat rows and the Catalog pin rows do not
   change. `TestPinSeatsAllowsMultipleHoldersOnOneSeat`
   (`services/catalog/internal/store/seat_batch_pin_smoke_test.go`) pins that Catalog accepts a
   second holder on one seat.

   **Pin failure.** A *deterministic* pin rejection (`consumer.ErrSeatPinRejected`: a seat
   absent from the current published map) releases the hold and answers `409` with
   `code: "seat_unavailable"` (`services/inventory/internal/api/server.go:530`, `:534`,
   `:535`). `TestCreateSeatHoldDeterministicRejectReleasesAndBlocksReplay` pins the `409`
   status, the hold release and the blocked replay. No Inventory test asserts the
   `seat_unavailable` code at `cd9610b8`. A
   *transient* pin failure keeps the hold live and answers `503` with
   `code: "pin_unavailable"` (`:542`). A same-key retry replays the live claim and re-pins it,
   and the TTL reclaims the hold if the buyer abandons it. Releasing the hold would break that
   retry. Under a concurrent same-key request that pinned successfully, it would also free
   seats under a request that returned success. Pinned by
   `TestCreateSeatHoldTransientFailKeepsHoldForRetry`
   (`services/inventory/internal/api/seat_handler_smoke_test.go`). Confirm/finalize keep the
   pins (the seat is still held/sold); release/expiry unpin, within the limit that decision 4
   states.

4. **No worktree/outbox/worker.** Catalog unpins for released/expired holds are fired
   best-effort by the post-commit caller from the swept set the store returns. This fits
   ADR-010's sweeper-free grain (expired capacity is reclaimed on the next mutation). A claim
   that a seated replay expires in its own transaction (`expireSeatedReplay`,
   `services/inventory/internal/store/seat_claims.go:866`) gives no swept set, because both
   replay-expiry branches return an empty `SeatHold` (`:721`, `:1634`) and only the fresh-hold
   paths fill the `ExpiredPins` (`:741`, `:851`, `:1676`, `:1787`) that `finishSeatHold` unpins
   (`services/inventory/internal/api/server.go:525`); so that request does not unpin, and the
   pin, if it landed, waits for the operator `reconcile-pins` command (TKT-112 amendment) and
   fails safe ("Leaked pins fail safe" below).

## Consequences

- **Positive:**
    - Under a high-contention on-sale (a first-class concern), only *winning* claimants
      touch catalog's per-family advisory lock; losers are rejected by the inventory index
      with no catalog round-trip. Pin-first would serialize *every* claimant through catalog
      (pins are per-`pinned_by`, so it cannot even reject losers) — a compensation storm at
      peak load, which is why it was rejected.
    - No new event schema, no access-service coupling, no durable coordination tables, no
      background worker — the smallest surface that satisfies all four ACs.
    - The catalog pin endpoint is a **hand-mounted internal route** (like the existing
      `/internal/*` reads), not part of the public OpenAPI contract — matching convention;
      the response validator skips undeclared internal paths.

- **Negative / limits (name the adversary — ADR-021):**
    - **This is honest-writer consistency, not tamper-evidence.** A writer with catalog DB
      access can insert/delete `seat_map_pins` at will; a writer with inventory DB access can
      forge `claim_seats`. The coordination guards our own bugs and concurrent honest
      writers, not an attacker.
    - **Crash window (bounded, self-healing).** A crash between hold-commit and pin leaves a
      *zombie held* claim with no pin for ≤ `HOLD_TTL` (default 10m); it expires unconfirmed,
      and a later re-hold of that seat fails closed at `PinSeat`. The replay-re-pin invariant
      is what keeps this from ever becoming a *confirmed* orphaned seat.
    - **Leaked pins fail safe.** A pin whose hold expired on a pool that is never touched
      again lingers; it *blocks a now-safe map edit* (409), it never orphans or oversells.
      Operator remedy: the internal batch-unpin endpoint is manually callable; a one-shot
      `reconcile-pins` subcommand is deferred to a follow-up ticket. Losing the *ability* to
      clean up would not be acceptable; deferring the automation is.
      **Closed by TKT-112** — see §Amendment below. §4's refusal of a worker still stands: the
      remedy is a command an operator runs, not a process that runs itself.
    - **Undersell if seat count > GA snapshot.** The coarse ceiling assumes a seated seat
      count ≤ the venue standing capacity (physically true, not schema-enforced). A pathological
      config would cap seated sales early — fail-closed (`ErrUnavailable`), never oversell.
      Escape hatch: an exact seat count can later ride the existing `CatalogResolver` HTTP
      contract (the schema-1 provisioning precedent) with no event bump.
    - **Open question — performance-to-map-version binding.** The pool binds to its
      publish-time `seat_map_id`, but `PinSeat` validates against the *current* published
      version (ADR-029's proven contract). Whether a performance should follow the current
      version or stay pinned to its publish version is undecided; TKT-80 keeps the
      current-version-only check (the shipped, most reversible behavior). If a v2-added seat
      must not be sellable against a v1 performance, add an exact-version membership check to
      `PinSeats` under the same lock — one guarded SELECT.

## Amendment — leaked-pin reconciliation (TKT-112, 2026-07-30)

The deferred remedy shipped as `inventory reconcile-pins`, a one-shot operator subcommand
(ADR-022 placement, alongside `migrate` and `reprocess-quarantine`). §4 is unchanged: still no
worker, outbox or scheduler. Four decisions are worth recording because each rules out an
implementation that looks obviously right.

1. **Inventory hosts it, not catalog.** A liveness verdict cannot be a pure read. Deciding that
   an expired hold is dead requires *making* it dead — taking the pool lock and running the
   ordinary `sweepExpired` — because `now()` is frozen at transaction start
   (`docs/learnings/2026-07-16-lock-queue-time-cutoffs.md`), so a finalize that BEGAN before the
   TTL elapsed and is queued behind the reconciler would otherwise still succeed after the pin
   was removed. Flipping the status makes the verdict a fact the waiter re-reads and refuses.
   Only inventory can do that, so only inventory can own the verdict.

2. **Neither service reads the other's database** (ADR-010, ADR-002), so catalog exposes the
   *read* side of the pin contract — `GET /internal/seat-map-pins`, keyset-paged over the
   primary key. It was hand-mounted and outside the contract; TKT-143 declared it, with its
   pin/unpin siblings, in catalog's OpenAPI under `security: []` (see the amendment below).
   It stays internal and token-guarded either way. It returns every `pinned_by` namespace;
   the classification belongs to the caller,
   because a catalog-side filter would define which pins are reclaimable in the service that
   has no way to know.

3. **A pin naming an unknown claim is reported, never reclaimed.** Tempting to unpin — claims
   are never deleted, and hold-then-pin commits the claim first, so "unknown" should be
   impossible. But `hold:` pins cover **confirmed** claims too (§3: confirm/finalize keep the
   pin), so an unknown reference is exactly what an inventory database restored *behind* catalog
   looks like, and unpinning there strips the protection from a sold seat — the one outcome
   ADR-029 exists to prevent. Unpinning is also irreversible (catalog keeps no pin history and
   inventory cannot re-pin what it does not know), while leaving the pin costs one blocked edit
   and stays fixable by hand. Same for a malformed `hold:<not-a-uuid>`; `pinned_by` is free-form
   text, so that is reachable.

4. **Fail-safe residue exits zero.** `unknown` and `malformed` counts are the expected state, not
   a failure; a non-zero exit is reserved for a store, transport or unpin failure, so an operator
   can distinguish "nothing more to do" from "it broke". Reclaims are keyed to a specific dead
   `pinned_by`, and a claim id is unique to its hold — so a reclaim can never delete the pin a
   *newer* hold wrote for the same seat identity, which is also why paging without a snapshot is
   safe (a pin inserted behind the cursor is picked up by a later run, never wrongly deleted).

Scope is unchanged from §Negative: this is **honest-writer consistency, not tamper-evidence**
(ADR-021). The reconciler derives its verdict from inventory's own tables and acts on catalog's;
a writer with access to either can defeat it, and it is not built to notice.

## Amendment — pin bounds and declared internal contract (TKT-143, 2026-09-06)

Catalog now enforces field bounds and declares the pin operations in OpenAPI:

1. **Explicit field bounds.** `seat_identity` is bounded to 1..200 characters and `pinned_by`
   to 1..45 characters in catalog's database schema (CHECK constraints via migration 0023) and OpenAPI
   spec (`SeatPinRequest` and `SeatMapPin`).
2. **Declared internal routes.** `POST /internal/seat-maps/{id}/pins`,
   `POST /internal/seat-maps/{id}/unpins`, and `GET /internal/seat-map-pins` are now declared in
   catalog's OpenAPI specification (with `security: []` and runtime `X-Internal-Token` enforcement).
   This moves 3 internal operations from hand-mounted to declared.
3. **Response byte cap.** Inventory bounds a pin page at `maxSeatPinPageBytes = 828511`, computed
   from catalog's documented bounds: 186 fixed bytes plus 1470 worst-case bounded-string bytes give
   a 1656-byte row, and 500 of those plus the page envelope give 828511. The per-term arithmetic is
   in the constant's comment; a test re-derives the field bounds from the committed spec.
   Adaptive page halving is retained as defence in depth against deployment skew.

## Amendment — transient pin failure and replay-re-pin scope (TKT-652, 2026-12-06)

Decision 3 said that a *transient* pin failure releases the hold and returns 503. The shipped
code keeps the hold live and answers `503` with `code: "pin_unavailable"`, so that a same-key
retry replays the live claim and re-pins it; only a deterministic rejection releases the hold.
Decision 3 also stated the replay-re-pin invariant without saying which replays reach the pin.
TKT-652 rewrote decision 3 in place. It now states, for each seated entry point, which replays
the store refuses before the pin (`hold_spent`, or a code-less `409` when a best-available claim
has seat rows that are not all live or a live count that differs from its quantity), which
replays it accepts and re-pins, and which test pins each case. This includes the named-seat
replay of a fully returned confirmed claim, which answers success and re-pins seats that are
free again; TKT-662 owns that gap, and this amendment records it as shipped without a judgement.
(The TKT-662 amendment below supersedes this sentence.)
Decision 4 got one sentence: a replay that expires its own claim does not unpin, and the
operator `reconcile-pins` command covers that pin. In each divergence that TKT-652 amends, the
ADR text was wrong and the code is right. The cited lines are at `cd9610b8`. TKT-652 changes no
code, test or contract behavior.

## Amendment — named-seat replay guard and residual pin race (TKT-662, 2026-12-14)

Decision 3 recorded a known gap: the named-seat `CreateSeatHold` replayed a confirmed claim
whose seat rows a full refund return had released, and `finishSeatHold` re-pinned the
request's seats. Catalog `PinSeats` checks only that each seat exists in the current published
version, and its insert is idempotent per `(map_family_id, seat_identity, pinned_by)`
([ADR-029](ADR-029-seat-identity-pinning-contract.md)). So the replay added a second holder row
beside the pin of the buyer who held the seat now. `TestSeatedRefundedKeyReplayCannotTakeAnotherBuyersSeat`
executed this on unmodified `b889a629`: the gateway retry answered `201` with the refunded
claim's `hold_id`, the claims and the live seat rows did not change, and Catalog got the row
`(Stalls/A/1, hold:<refunded claim>)` beside `(Stalls/A/1, hold:<second buyer's claim>)`.

TKT-662 closes the gap in Inventory only. Under the pool lock, the named-seat replay reads the
claim's rows with `claimedSeats` and refuses with a bare `ErrConflict` unless every row is live,
the live count equals the quantity, and the sorted row identities equal the request's canonical
seats (decision 3). The refusal returns before `commitAvailability`, so the transaction writes
nothing and invalidates nothing. `finishSeatHold` answers it with the code-less `409` of
`problem` before `PinSeats`, and Commerce answers `409 {"error":"inventory unavailable"}`, not
`hold_spent` ([ADR-024](ADR-024-channel-allocations.md)). Commerce and Catalog code do not
change.

**What the guard guarantees.** The guarantee holds at the locked replay check: a replay that the
guard refuses makes no pin call. It does not say that a stale pin can never appear.

**Residual race (accepted).** The pool lock ends when `commitAvailability` commits, before
`finishSeatHold` calls Catalog `PinSeats` (`services/inventory/internal/api/server.go:529`). A
replay that passes the guard can therefore pin after a full refund return that commits and
unpins in that window. Then a `hold:<claim>` pin row stays for a claim whose seats are released.
It fails safe: a pin blocks a seat-map edit, not a sale, because the Inventory unique index
decides which claim holds a seat. The operator `inventory reconcile-pins` command reclaims it
(TKT-112 amendment). The window is a property of the hold-then-pin protocol that this ADR
chose (Option 1): Inventory commits before it calls Catalog. This amendment accepts the window
and does not change that protocol. Automatic pin cleanup stays out of scope (decision 4). No test
covers this window.

The TKT-652 amendment above records the gap as shipped and says that TKT-662 owns it. This
amendment supersedes that sentence; the TKT-652 text stays as history. The Inventory store lines
that decision 3 cites for TKT-662 are at the TKT-662 commit.

## References

- [ADR-029](ADR-029-seat-identity-pinning-contract.md) — the pin contract this consumes.
- [ADR-010](ADR-010-postgres-claim-transaction.md) — claim core; inventory never reads catalog DB.
- [ADR-005](ADR-005-unified-dated-slot-admission.md) — seated is an adapter, not a fork.
- [ADR-026](ADR-026-inventory-capacity-adjustment-clamp.md) — never-strand-a-confirmed-claim spirit.
- [ADR-021](ADR-021-ticket-lifecycle-trail-integrity.md) — name-the-adversary discipline.
- [ADR-009](ADR-009-contract-first-apis.md) — contract-first APIs. Catalog declares some
  internal service-to-service routes and hand-mounts others; the pin routes are declared
  (TKT-143), and ADR-046 section 6 records why declaring an internal route is permitted.
- TKT-80 (US-017: seat-level claims).
- TKT-143 (Seat map pin length bounds and response cap).
