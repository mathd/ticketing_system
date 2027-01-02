# ADR-067: A wedged exchange is unwound by an operator, and the refusal is decided by payments

Date: 2026-08-23

## Status

Accepted (TKT-255; decision taken under `config.gates: autonomous`, so gates 2–4 were the agent's —
the plan-review critique, the self-made decisions and any overridden objections are on the ticket).

**Amended by TKT-595 (2026-11-22)** — *the Operational paragraph only.* `unwind-exchange` requires
the dedicated Payments credential, validated as Payments validates it, before it opens the
database. The fallback to `INTERNAL_SERVICE_TOKEN` is removed.

**Amended by TKT-602 (2026-11-22)** — *§3, the testing note and the operational section only.* §3
limits the 404 rule to an exchange with a recorded nonzero delta. The testing note describes what
the unwind fixture proves. The operational section states when the command calls Payments.

**Amended by TKT-607 (2026-11-23)** — *§3 and the operational routing check only.* §3 records
the shipped client's evidence checks and their limits.

**Amended by TKT-694 (2026-12-22)** — *§3 and the operational section only.* The unwind reads both
evidence endpoints through the strict reader of
[ADR-090](./ADR-090-commerce-peer-calls-named-credential-direct-answer.md) rule 7. Only the
endpoint's exact 404 body is absence, and a redirect is refused. The command checks its three
settings before it opens the database.

**Amended on 2026-12-28 (owner decision)** — *§3, §7 and the operational section.* A charge that Payments recorded as
refused proves that no money moved, so it permits the unwind. The unwind now releases the target hold.

**Amended by TKT-728 (2027-01-01)** — *§5, §7 and new §8.* A failed bind releases no target hold. The bind and the unwind also
lock the exchange identity. The unwind locks the exchange row before it reads it, and it releases the hold that this read found.

**Amended by TKT-699 (2027-01-01)** — *§7, §8 and new §9.* Commerce never uses or releases a target claim that another
reservation names. The command says what it knows about a release that it could not confirm, and nobody returns that capacity by
hand.

**Amended by TKT-730 (2027-01-01)** — *§5, item 1, and one reference to its limits in the Consequences.* A settlement that cannot write its
marker moves no money. §5 says what the five minutes prove and what they do not prove.

**Amended by TKT-734 (2027-01-02)** — *§3 and §4.* Incomplete evidence permits a repeat and no unwind. A replacement order can stay
after an unwind, and it stays a replacement order.

Closes the gap [ADR-039](./ADR-039-exchange-settles-the-difference.md) leaves open and that
TKT-167's adversarial review found and pinned. Inherits ADR-039's exchange lifecycle,
[ADR-021](./ADR-021-ticket-lifecycle-trail-integrity.md)'s adversary language,
[ADR-022](./ADR-022-out-of-band-service-migrations.md)'s migration placement, and
[ADR-032](./ADR-032-stripe-behind-the-psp-port.md)'s provider-neutral evidence reads. Deliberately
does **not** extend [ADR-063](./ADR-063-exchange-reversal-reconciliation.md) — §2 says why.

## Context

An exchange records its basis, and its inventory target claim then goes terminal — `expired`, or an
explicit `finalizing -> released`, which `Postgres.Transition` accepts. Inventory refuses every
transition out of a terminal state, so `finalize` answers conflict and commerce answers
**409 "exchange target is unavailable"**, forever.

The durable `order_exchanges` row is what makes that permanent rather than merely annoying. Two
readers treat *any* row for a source order as a live exchange:

- `order_exchanges_one_per_source` (migration 0010) blocks a corrected attempt;
- `BindOrderRefund` counts `order_exchanges` rows for the source with **no state predicate at all**
  and answers `ErrOrderNotRefundable`.

So the source order is stuck in both directions, and nothing in the service can unstick it —
migration 0010 records the reason in its own comment: an exchange has no cancelled or inactive
state. When the terminal transition follows a successful capture, the buyer is **charged**, holds no
target inventory, and has no recovery.

Both states were executed and pinned as tests by TKT-167 rather than argued, and that history is the
reason this ADR is careful about what it claims. Three successive attempts to bound the hazard were
each refuted by the next review pass: *"expiry cannot strand money"* (false — an explicit release
can), *"no in-system caller can reach it"* (false — a shared-`ExchangeID` bind race could, and was
closed inside TKT-167), and finally the current bound, which is that the remaining producers are
outside this system's callers. That third bound is executed, and should still be treated as a bound
that could fall.

## Decision

### 1. An operator CLI command pair, not a sweep and not part of the resume

`commerce list-wedged-exchanges` and `commerce unwind-exchange <organizer> <exchange> <reason>`,
following commerce's own `list-parked` / `unpark-order` shape (TKT-146) down to the durable-evidence
table. Three alternatives were considered and each is wrong for a reason this codebase already
recorded:

- **Not a background sweep.** ADR-063 §2's load-bearing lesson is that a runner must never assert a
  fact it cannot establish. *"This exchange should be abandoned"* is a judgement, not an
  observation, and the wedge is not self-healing, so there is nothing for a runner to wait for.
- **Not part of the resume.** ADR-039 §3c makes the resume's contract *"drive the same persisted
  basis to completion"*. Abandoning is the opposite of that contract, not an extension of it.
- **Not an HTTP endpoint.** `recovery_operations.go` states the rule this repo follows: a command
  that must work during an incident should not depend on the service being up. It also avoids three
  separate route audits (`staff_credential_test.go`'s router walk, `smoke/coverage_test.go`'s
  empty-allowlist 2xx coverage gate, and the cachetier `Cache-Control` audit in another module).

### 2. The refusal is decided by PAYMENTS, and the delta's SIGN selects which record to read

This is the part that is easy to get wrong, and getting it wrong deletes a refunded buyer's binding.

A commerce flag cannot answer *"did money move?"* — the wedge exists **precisely because** the
charge succeeded and the row was never updated to say so. So the unwind asks payments, and which
question it asks depends on the sign of the delta, because an upgrade and a downgrade record their
money in **different tables reached by different endpoints**:

| Delta | What settlement did | Where the evidence lives |
|---|---|---|
| `> 0` | charged `exchange-charge:<id>`, with the attempt (ADR-039 §3d) | `GET /internal/operations` |
| `< 0` | refunded through `exchange-refund:<id>` | `GET /internal/refund-legs` |
| `= 0` | called nobody at all | nothing to read |
| no basis | never reached payments (the basis precedes the provider call) | nothing to read |

A check consulting only `/internal/operations` finds nothing for **every downgrade** — the
operations endpoint answers 404 for a key it never bound — and 404 is the one answer that permits an
unwind. The defect would present as a clean success. It is pinned at two tiers: against a fake port
in `internal/exchangeunwind`, and against the real HTTP shapes in the api smoke suite, where the
fixture answers 404 on one endpoint and 200 on the other for the same exchange.

Both reads are strictly read-only — they bind nothing, call no provider and append no fact — which
is what makes them safe for this use. The port the unwind holds exposes exactly those two methods:
it is structurally incapable of moving money, the same guarantee ADR-063 §2 builds for
`DriveExchange`.

<a name="3-404-is-the-only-proof-of-absence"></a>

### 3. Only a Payments 404 proves absence for a recorded nonzero delta

For a recorded nonzero delta, the rule requires a 404 from the correct Payments evidence endpoint
to establish absence. Every other result refuses the unwind. Commerce reports confirmed money
movement and inconclusive evidence separately. If the basis is missing or the delta is zero,
Commerce uses local evidence after the configuration checks.

A 404 is absence only with the exact body of its endpoint: `{"error":"operation not found"}` for a
charge and `{"error":"refund leg not found"}` for a refund leg. The client does not follow a
redirect, so the target gets no request and no credential. A 404 with any other body, a redirect,
an incomplete answer and an answer that Payments cannot write are inconclusive. An unresolved charge without
capture evidence and a bound refund leg are also inconclusive. These two name an operation of this exchange, so the exchange
request can repeat the same key (ADR-039 §2). They still refuse an unwind.

`unwind-exchange` refuses a `PAYMENTS_URL` that is not an absolute base URL, a Payments credential
that is not valid, and an empty `DATABASE_URL`. The exact body does not prove which service
answered. A `PAYMENTS_URL` that names another Payments instance gives a valid absence. Use the
[routing check in the runbook](../runbooks/order-recovery.md#wedged-exchange-operator-unwind)
before an unwind that calls Payments.

The `MoneyEvidence` zero value is `Indeterminate` deliberately: a caller that forgets to decide, or
a future branch that falls through, refuses rather than permits. The guard fails closed by
construction rather than by discipline.

**Amended on 2026-12-28: a recorded refusal permits the unwind.** This section first refused a declined operation, because a
wrong conclusion deletes a charged buyer's binding. But that made each refused upgrade permanent
([ADR-039](./ADR-039-exchange-settles-the-difference.md) §3d), and the conclusion is not new: on `declined`, `timeout` and
`invalid_instrument`, checkout already releases the buyer's seats, and Payments never replaces them with a capture
(ADR-048 §3f). The evidence has its own value, `Refused`. A resolved operation with any other status and no capture evidence
stays inconclusive. Commerce reads the key of the current charge attempt. Each earlier attempt was refused.

### 4. A delete, not a tombstone column

A nullable `unwound_at` would have to be excluded by every reader of `order_exchanges`, and the two
that matter are exactly the two whose purpose is to treat any row as live: the unique index (which
cannot be made partial without changing what *"one exchange per order"* means) and the refund count.
A tombstone turns one invariant into two predicates that must agree forever.

**Nothing is orphaned, and the schema guarantees it rather than the application.** No table anywhere
references `order_exchanges`. An unsettled row — the only kind that can be unwound — necessarily has
`replacement_order_id IS NULL` (`order_exchanges_settlement_shape`) and `tickets_exchanged_at IS NULL`
(`order_exchanges_switch_after_settlement`). It owns no order, no switch and no capacity obligation,
and it is invisible to ADR-063's sweep, whose every claim conjunct and gauge filters
`settled_at IS NOT NULL`.

Migration `0024` records the pre-state — the money shape, whether a basis existed, the target hold,
the buyer's idempotency key and the actor — because the row it describes is about to be destroyed.
Its Down fails closed once evidence exists, and that guard is stronger than 0023's for a reason: an
unpark row describes an order that still exists, while an unwind row is the **only** account of an
exchange that does not.

**Correction (TKT-734): a replacement order can stay.** The row does not own an order, but the order can exist. An exchange can stop
after Commerce wrote the replacement order and before the settlement wrote its id on the row. For an even exchange no money
blocks the unwind, and the row goes. The replacement order stays `completed`, without tickets, and Inventory keeps its confirmed
claim. Its key and its reservation still name the exchange, so Commerce refuses to refund it or to exchange it
([ADR-039](./ADR-039-exchange-settles-the-difference.md) §6).

An exchange of a replacement order that an older version bound without a basis also needs this command. Its repeat gets the 409
of ADR-039 §6, and the row blocks nothing else than a void of that order.

**Cross-reference (TKT-498).** `unwind-exchange` still refuses a settled exchange. A settled exchange
whose switch Access refused because a source ticket was already admitted has a separate path,
`commerce abandon-exchange` ([ADR-039 §2](./ADR-039-exchange-settles-the-difference.md), amended by
TKT-498). That path keeps the row and sets `abandoned_at` instead of deleting it, because the
abandoned exchange must go on blocking a second reversal of its used source (ADR-039 §6).

### 5. The lock is the SOURCE ORDER's, and the residual is stated rather than claimed away

`UnwindWedgedExchange` takes `FOR UPDATE` on `orders` — the lock `BindOrderExchange` and
`BindOrderRefund` both take, and which `refunds.go` calls *"what makes the check meaningful rather
than advisory"*. A resume cannot reach `completeExchangeFromBasis` without passing
`BindOrderExchange` first, so it queues behind the same lock. Locking the `order_exchanges` row
instead would lock the artefact rather than the identity that arbitrates access to it — the mistake
[ADR-029](./ADR-029-seat-identity-pinning-contract.md) documents for seat maps, where a blocked
writer rechecked a stale row.

The unwind also locks the exchange identity (§8), because two source orders can send one key. Then it reads the exchange row with
`FOR UPDATE` and keeps that lock until the commit. The source order does not stop the writers of the basis and of the settling
marker. Without the row lock, a settlement could record its basis and finalize its hold between that read and the `DELETE`. The
record would then have no hold, and no repeat of the command could release it.

**What that does not buy, and what had to be added because of it.** The first implementation stopped
at the lock, and an adversarial review pass called that **[critical]** — correctly. A resume
*releases* the source-order lock when `BindOrderExchange` commits, and everything that moves money
happens afterwards. So an unwind holding that lock cannot see an in-flight resume: it could observe
an unsettled row, get a clean payments answer, and delete the binding out from under a charge about
to happen. `CompleteExchangeSettlement` then treated the missing row as *"no basis yet"* and returned
**nil**, so the buyer would be charged with no exchange, no replacement order and no
`order.exchanged` event — silently, and strictly worse than the wedge.

Two changes close it, and the ordering argument explains why neither alone was enough:

1. **A durable `settling_at` marker, bounding a WINDOW rather than granting a veto.** The resume and
   the forward path write it once inventory's `finalize` has **succeeded** — the exact instant an
   exchange stops being wedged and becomes able to move money. The unwind reads it under the lock.

   The window (`SettlingGraceWindow`, five minutes) is the correction a second review pass forced,
   and the defect it fixes is worth recording because the guard had recreated the bug it was added
   to prevent. `settling_at` is write-once and nothing clears it, so in the first version a
   settlement that failed **definitively** — payments refusing, or unreachable long enough that the
   caller gave up — left the marker set forever and the source order **permanently un-unwindable**.
   That is exactly the wedge this ticket exists to remove, reintroduced, and worse than the original
   because it also blocked the operator command.

   So inside the window the unwind refuses, which is correct for the race the marker was
   added for; outside it the marker stops deciding and the authoritative check takes over — payments'
   own records, which is what §2 says must decide this and what a commerce flag can never answer. A
   movement that the command finds at payments still refuses the unwind, ageing or not. The HTTP calls from
   a marker through the last charge take at most 70 seconds, but the database waits and a paused process
   have no limit (TKT-730, below). Five minutes is short enough not to block an operator working an incident. It
   is still not a lease: nothing reclaims the marker, and the age of the first attempt stays visible in
   the listing, so a long-stale one remains a state a human should look at.

   `MarkExchangeSettling` also reports the case where its update matched no row **because the row is
   gone** — an unwind won the race — rather than reporting a successful mark. Its caller cannot undo
   the finalize. It stops before the money, and the request gets 409 `exchange was unwound`.
   **Amended 2026-12-28: the window starts at the last attempt.** `settling_at` was write-once, so it dated the
   *first* attempt. A retry more than five minutes later had no protection: an unwind could delete the exchange while
   that retry charged the buyer. `MarkExchangeSettling` now also writes `settling_attempted_at` (migration 0032) on
   every attempt, and the unwind uses the later of the two times, in its read and in its `DELETE`. `settling_at` keeps
   the first attempt, which is what the listing shows. During a rolling deployment, a late retry of an older binary
   still has no protection, because that binary writes `settling_at` only.

   **Amended by TKT-730: no marker, no money.** When the marker cannot be written, for any reason, the settlement stops
   before the charge, the refund and the confirm, also for an even exchange. The caller gets 503 `exchange settlement could not
   start; this attempt moved no money, send the same request again`. An earlier attempt can have moved money, so the message
   speaks about this attempt only. The result of a commit can be unknown, so the marker can be in the row after this answer. The
   unwind then refuses for up to five minutes, although no money moved. That is the safe direction.

   *Why the earlier choice was wrong.* The settlement logged a failed write and continued. But the unwind reads Payments before
   its transaction. An operator who read "no payment" could then remove the exchange and release its seats, while Payments
   captured the charge. Without the marker, nothing under the lock showed it.

   *What the five minutes prove.* The unwind refuses when the later one of the two stored marker times is greater than the start
   of its transaction minus five minutes. `now()` in PostgreSQL is the start of a transaction, and a delayed marker write can
   replace a newer attempt time with an older one. So the limit holds only for the times that are stored. With a stable database
   clock, a marker that the stored maximum represents, and a command inside its 30 seconds, more than 4 min 30 s must pass between
   that marker time and a later payment operation that the command missed.

   *What they do not prove.* They do not prove that no charge can follow.

   - One request can send two charges under one marker: a charge that gets 409, the evidence read that proves the refusal,
     `AdvanceExchangeCharge`, and the second charge. Their HTTP limits are 30, 10 and 30 seconds. The database waits on that
     path and a paused process have no limit, so the code does not bound the time between the marker and the last charge.
   - The evidence belongs to one attempt. It can be old from the moment when the command loaded the exchange and chose the
     attempt. The read under the lock does not compare the attempt. So a refusal of an older attempt does not exclude a charge of
     a later one. The 30 seconds of the command contain this time.

   *Rejected:* a marker write that never goes back (`GREATEST`). It removes one cause only, and it needs its own decision and
   concurrency test. A lease, a lock or a check before each charge is a larger design, and this amendment does not add one.
2. **`CompleteExchangeSettlement` distinguishes the two meanings of a missing row.** *"No basis yet"*
   stays a no-op — that is TKT-158's contract, and settlement cannot precede the basis. *"No row"*
   now consults the unwind evidence and returns `ErrExchangeUnwound`, which is the second reason
   that evidence is durable: it is what makes this question answerable after the row is gone.

The ordering is what makes the residual small rather than routine: `completeExchangeFromBasis` calls
finalize **before** the provider, and a genuinely wedged exchange cannot pass finalize — that refusal
*is* the definition of wedged. The reachable exposure was therefore an operator unwinding a
**healthy** exchange that happened to be mid-flight, which the CLI cannot rule out because commerce
holds no copy of inventory's claim state.

**The residual that remains, stated rather than claimed away:** the payments read still cannot be
atomic with the delete, because payments is another service and no lock here reaches it. Holding the
order's row lock across a network round trip would block every checkout for that order on payments'
latency. The honest guarantee is *"the evidence was true when it was read, and the write window is
one transaction wide"* — never *"impossible"*, which the acceptance criteria's wording invites and
which nothing here can deliver.

### 6. Six refusals, in this order

1. **Blank reason.** The command refuses it before it reads its settings or opens the database. The store refuses it again
   before its transaction.
2. **Not found, then settled.** The command reads both without a lock. An exchange that already has an unwind record is not
   refused (§7).
3. **`indeterminate` or `money moved`.** Payments decides. The command sends no request to Payments when the exchange has no
   basis or a zero delta.
4. **Not found and settled again, then `settlement in flight`.** The store reads them under the lock. The `DELETE` carries
   `settled_at IS NULL` and the same window. Zero rows abort the transaction, so no evidence is stored for an intervention
   that did not happen.

Existence comes before money, because *"money moved"* for an exchange that does not exist sends an operator to look for a
charge that was never made. Payments comes before the window, because the command holds no lock during a call to another
service (§5). So inside the window the command normally answers `indeterminate` when the operation has no result, and
`money moved` when Payments has a capture. `settlement in flight` appears only when the Payments answer permits the unwind,
or when the command sends no request to Payments, as for an even exchange.

Thus `money moved` alone does not prove that the settlement ended, and it does not alone call for compensation. A repeat of
the request can still complete the exchange.

### 7. The unwind releases the target hold (2026-12-28)

A wedged exchange has a terminal target claim, so the first version did not touch inventory. The claim of a refused upgrade is
`finalizing`. It does not expire, so without a release its capacity stays taken for good.

The release comes after the transaction that removes the exchange, not before it. Only that transaction excludes a settlement
in flight, which still needs the hold. If inventory does not answer, the command reports that the exchange is unwound and that
Commerce could not confirm the release. The same command, run again, finds the record of the unwind and only releases the hold.
It does not release a hold that another reservation names (§9). Inventory accepts a repeated release, also of an expired hold. It
refuses a confirmed hold: an even exchange can have confirmed its target before it stopped, and the command then changes no
capacity. It does not say how much capacity is left. Nobody returns it by hand: a reservation that names the claim could sell it
again. The platform owner decides what happens. The first release uses the hold that the locked read found, which is also the
hold in the record. An earlier version used a read from before the transaction. It could report success and release nothing.

**The key of an unwound exchange is spent.** The exchange id comes from the idempotency key, so the same key would create the same
exchange again, and inventory would replay the same hold. That exchange could never settle, because its hold is released, and a second
unwind is refused, because one exchange has one unwind record. The source order would be blocked for good. Without §8, the pending
release could also take the hold of a new exchange after its buyer paid. So Commerce refuses an id that has an unwind record, with a
409 that asks for a new key: before it takes a target hold, and again in the bind, under the lock of the exchange identity (§8). A
request that passed the first check before the unwind can already have a target hold. An older Commerce in a rolling deployment does
not have this check.

### 8. A failed bind keeps the hold, and one lock covers the exchange identity (TKT-728)

The exchange id, and with it the key of the target hold, comes from the organizer and the idempotency key. So two requests with one
key, one reseller scope and the same terms share one claim in Inventory, also when they name two source orders.

**A failed bind releases nothing.** A refusal says something about one source order. It does not say that no other request uses the
claim. Commerce released the claim after most refusals, and a slow release could take the finalized claim of another request after
its buyer paid. An error of the database proves even less.

**The cost.** A refused request keeps its seats until the original expiry of the hold: `HOLD_TTL` after the hold was made, 10 minutes
by default. This is also true without a race, for example when the order was already exchanged. Inventory stops counting the hold for
each transaction that starts after the expiry, and it needs no sweep. A repeat with the same terms and scope does not extend the hold
and takes no second one. Another reseller scope has its own claim, so the limit is one claim for each organizer, key and reseller
scope. A `finalizing` claim does not expire, and this limit does not apply to it.

**The lock.** The bind and the unwind take a transaction advisory lock on the organizer and the exchange id. The order is: source
order, exchange identity, exchange row. The bind reads the unwind record after it has the lock. Before this, a bind for source B could
read "no record", wait while source A used the same key and was unwound, and then create the unwound exchange again. The lock uses
PostgreSQL's two-integer form. Checkout takes a one-bigint lock before an order, and in the same space equal values could make a
deadlock.

**What the unwind record and the lock do not prove.** They guarantee one thing: no later exchange bind uses the identity. §9 decides
who owns the claim.

**Rejected:**

- *A release after a failed bind with a proof of ownership.* The proof must hold in Inventory after the transaction of Commerce
  ended, and that needs a new Inventory contract.
- *The source order in the exchange id.* The charge and refund keys and the facts of existing exchanges come from that id.
- *A reservation table.* The lock needs no migration, and the unwind record is already durable.

**Limits.** The lock binds only callers of these two functions (ADR-021): a writer with the Commerce database can skip it. An older
Commerce that runs at the same time does not take it. Two different identities with equal hash values wait for each other. In a rare
combination with a settlement, PostgreSQL can abort one of the transactions, and it can run again.

### 9. A claim that another reservation names is not the exchange's (TKT-699)

**The defect.** Two requests with the same key and terms share one claim. The public routes accepted the key of an exchange
target, so a buyer's reservation could name the claim of an exchange. The unwind then released that claim, and its seats could
be sold again (TKT-728 R3:P1).

**First rule: nobody else can make or replay the claim.** Only a caller with the service credential can use the key of a target
([ADR-024](./ADR-024-channel-allocations.md) §Decision (10)).

**Second rule: a claim belongs to the reservation that names it.** Inventory cannot tell who created a claim. Commerce can tell
who owns it, because `reservations.hold_id` is unique. "Another reservation" is one that is not the exchange's own replacement.
One query, `ReservationOwnsHold`, serves three checks:

| Check | Answer when another reservation names the claim |
|---|---|
| Before the bind | 409 `exchange target is unavailable`, without a code. No exchange row is written. |
| The first step of the settlement, before finalize | 409 `exchange_target_owned`, when the attempt reaches this step ([ADR-039](./ADR-039-exchange-settles-the-difference.md) §2). The basis stays, and nothing moves. |
| Before the release, in the first run of `unwind-exchange` and in a repeat | The unwind stays committed. Commerce does not call Inventory. The command reports `KEPT` and fails. |

A claim that no other reservation names has no other owner: the exchange uses it, and the unwind asks Inventory to release it. When
the read fails, no step continues. The first two answer 500. The command reports `INCOMPLETE`, and a repeat reads the owner again.

**Why three checks are enough.** Each production caller of finalize, confirm, release and `refund-capacity` uses the hold of a
reservation, or it is the exchange, its unwind or its abandonment for its own target, or it is Inventory for the claim of the same
seat request. So each path that can sell a claim with the prefix needs a reservation that names it, or it is the exchange itself. The
checks take no lock. After the first rule, no target gets another owner later: only a reservation with the reserved key could do that.

**A new stack only.** The owner decided in TKT-699 that local data cannot be carried between a build with TKT-699 and a build
without it, in either direction. An older build writes reservations that the first rule forbids, and nothing in the data tells
which builds used it. The rule and the procedure are in
[Commerce and Inventory on kept data](../development.md#commerce-and-inventory-on-kept-data-tkt-699). **This section wins over each
deployment or rollback order for Commerce or Inventory in another ADR.**

**Rejected:**

- *A column in Inventory that names the creator of a claim.* It needs a migration and says nothing about the claims that exist.
- *A new lock between the owner check and the next step.* No request can give the target another owner after the first rule.
- *A check of old data, or a guard for returned capacity in Inventory.* The owner removed the support for old data instead.

**Limits.**

- The support rule is a procedure and not code. If somebody starts a build with TKT-699 on data of a build without it, nothing
  stops it, and an old reservation in that data can sell a claim again.
- A confirmed target claim without an owner can keep its capacity. This is a cost and not a second sale. The platform owner decides.
- The guarantee is against callers without the service credential, partners included. It is not against a holder of that credential,
  a writer with the database, or a coordinated rollback of the database (ADR-021).

## Consequences

### What this does not cover, deliberately

- **Compensating a charged buyer.** Out of scope, and the refusal in §2 is what enforces it.
  Choosing between refunding them and re-selling them a target is a product decision nobody has
  taken, and ADR-039 §2's *"an exchange has no safe partial state"* is why it cannot be settled by
  default. `TestAnExchangeChargedThenReleasedIsWedgedWithTheBuyerPaid` still asserts zero refund
  submissions — an outcome this ADR states rather than an assertion left stale.
- **Resurrecting the exchange onto a fresh target claim.** That is a new sale at a price the buyer
  never agreed to.
- **Verifying that the target claim is actually terminal.** Commerce holds no copy of inventory's
  claim state, so the listing reports **candidates** and the CLI says so: an exchange in flight right
  now is unsettled for a few hundred milliseconds and looks identical. The operator establishes
  terminality in inventory before acting. The listing returns `created_at` so a second-old row is
  distinguishable from a week-old one.
- **Unparking.** TKT-146 owns that surface for parked recovery orders, and ADR-063 deferred the
  refund side to it for the same reason: a third bespoke unpark surface would guarantee three.

### What an operator can do wrong, named rather than discovered at review

The command will unwind a **healthy** exchange whose target claim is fine, because it cannot check.
Two things make that acceptable and both are present: within the limits of §5, the money guard means the worst case is losing
an unsettled, unpaid binding the buyer can simply re-request with a new idempotency key, and the
reason is mandatory and durable.

### Integrity language — name the adversary (ADR-021)

Everything above is **honest-operator consistency**. It holds against concurrency, crashes and
retries between commerce's own callers. It is **not tamper-evidence**: anyone holding commerce's
database credentials can delete an `order_exchanges` row directly and leave no evidence, or forge or
delete rows in `order_exchange_unwinds`. The signed, append-only payments journal remains the
evidence that money moved — which is exactly why §2 decides the refusal on payments' answer and
never on a commerce flag.

### Testing note for the terminal-target unwind fixture

COS 1 asks for a proof against *"a real terminal claim, not a stubbed conflict"*. The previous
fixture used a boolean that made `finalize` refuse unconditionally, which could not distinguish *"the
claim is terminal"* from *"the stub was told to say no"* and would have stayed green against a
perfectly healthy claim. The stub now carries inventory's **transition table, transcribed from
`Postgres.Transition`** including its three already-satisfied cases, and the tests drive a claim
terminal by releasing it, as the threat model's service-token holder would.

The wedged-unwind API fixture runs Commerce with PostgreSQL and uses a transcribed Inventory
transition table. It checks the unwind's Payments evidence request against an HTTP stub, which must
receive exactly one operations read. The proof uses no real Inventory service and no real Payments
service. Gateway smoke tests separately cover exchange admission and abandonment with the running
services.

### Operational

Migration `0024` runs out-of-band via commerce's `migrate` subcommand (ADR-022). `unwind-exchange`
needs `DATABASE_URL`, `PAYMENTS_URL` and the dedicated `PAYMENTS_INTERNAL_TOKEN`. It reads the token
with `runtimecfg.PaymentsTokenFromEnv`, the validator payments uses: at least 32 bytes, different
from `INTERNAL_SERVICE_TOKEN`, and no fallback to the shared token. Payments refuses the shared
token, so the fallback could only send a credential that payments rejects. The command checks
`PAYMENTS_URL` (an absolute `http` or `https` base URL, with no query and no fragment), the token
(since 2026-12-28 also `INVENTORY_URL` and `INTERNAL_SERVICE_TOKEN`, for the release of §7) and `DATABASE_URL` (not empty) at startup, before it opens the database, because its no-basis and
zero-delta branches change Commerce without a payments request. The command calls
Payments only for an exchange with a recorded nonzero delta. For a missing basis or a zero delta, it
uses local evidence (`Service.Evidence` in `services/commerce/internal/exchangeunwind/service.go`),
so a Payments outage does not block those two cases.

> **Amended by TKT-595.** The original text was: "`unwind-exchange` needs `DATABASE_URL`,
> `PAYMENTS_URL` and `PAYMENTS_INTERNAL_TOKEN` (falling back to `INTERNAL_SERVICE_TOKEN`, as
> `internalTokenFor` does); it refuses up front when payments is not configured, because a command
> that cannot ask payments cannot do its job."

No index was added for the
listing — 0023 declined the same thing for the same ADR-019 reason, and that decision is recorded in
the migration rather than left implicit. Operator surface and the meaning of each state:
`docs/development.md` § Wedged exchange operator unwind.
