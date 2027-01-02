# ADR-040: A cancellation refund is a durable run with a per-order ledger, and the refund key does not know about the run

Date: 2026-08-01

## Status

Accepted (TKT-159; decision taken under the owner-waived gates of that run, recorded on the ticket
and on epic TKT-9). Fifth slice of TKT-9, and the one that closes its **COS 3**.

Builds on [ADR-037](./ADR-037-post-purchase-refund-money-protocol.md) (refund state is its own
dimension), [ADR-038](./ADR-038-refund-reversal-ticket-voiding.md) (the reversal is independent
obligations, void before capacity) and [ADR-039](./ADR-039-exchange-settles-the-difference.md)
(a multi-obligation operation is not complete until every obligation is).

**Amended by TKT-607 (2026-11-23)** — *the seated capacity-return consequence only.*

**Amended by TKT-734 (2027-01-02)** — *§5 and the amendment of TKT-498: a cancellation does not refund the replacement order of
an exchange.*

## Context

Refunding one order is solved. Refunding a **book** is a different problem, and the ticket named
why: it must be resumable, it must not double-refund, one bad order must not stop the run, and the
result has to be readable afterwards. An event cancellation is also the worst blast radius in the
product — every order on the event, at once, all owed money.

Three shapes were available: a synchronous batched call, a durable run driven by a background
runner, and an event-driven consumer of a catalog cancellation.

## Decision

### 1. A durable run row plus a per-order ledger, driven by a background runner

`POST /internal/slots/{id}/cancellation-refunds` creates a run and returns; the runner does the work
in bounded batches. The ledger (`cancellation_refund_orders`, PK `(organizer_id, run_id, order_id)`)
is **both the work queue and the final report**. That is the point: "exactly one outcome per order",
resumability and no-double-refund become **one** mechanism rather than three that can disagree.

Synchronous was rejected because safe resumption rebuilds this job table behind the façade anyway,
and a caller disconnect becomes ambiguous. Event-driven was rejected because the catalog-side
cancellation transition **does not exist yet** (TKT-2/ADR-018) and is out of this ticket's scope;
coupling to it would also make "refund this book on demand" unexpressible. The runner copies
`internal/recovery`'s lifecycle rather than merging into it — checkout recovery and cancellation
reporting have different eligibility, terminal states and retention.

Reverse this only if catalog gains a transactional cancellation outbox and the policy changes from
"refund on demand" to "every cancellation starts exactly one run". The event would then become the
trigger; the durable run and ledger stay either way.

### 2. The cutoff bounds the RESERVATION set, not order completion

`cutoff_at` is stamped in the same transaction as the run row, and it bounds the set of
**reservations** the run pages through. That is what makes the book finite and the run resumable: the
keyset cursor walks a set that cannot grow underneath it.

It deliberately does **not** bound order completion. Whether an order is `completed` is necessarily
sampled when its page is read, because there is no completion timestamp to filter on. Two consequences,
and both are the honest ones rather than accidents:

- an order still in flight at the cutoff but completed before its page is read **is** refunded — which
  is what an operator cancelling an event wants;
- an order completed *after* its page has been passed is **not** in this run. It is counted as
  `incomplete_at_enumeration` on the report — named for enumeration, not the cutoff, because that is
  when the decision was actually taken.

One `COUNT` is the difference between "a later run may owe somebody money" and a silent under-refund
on the flow where silence is most expensive. Membership is therefore reproducible only up to runner
timing; the count is what makes that visible instead of hidden.

### 3. The per-order refund idempotency key is derived from `(slot, order)` — never from the run

This is the load-bearing decision, and it is not obvious.

`BindOrderRefund`'s quantity ceiling counts **pending** refunds
(`SELECT sum(quantity) FROM order_refunds WHERE order_id=$1`, no status filter — deliberate, per
ADR-037). The order's `refunded_quantity` projection moves only in `CompleteOrderRefund`. So a run
that dies between the two leaves a `pending` row that **consumes the ceiling but is invisible to the
projection**. *Amended (TKT-525,
[ADR-087](ADR-087-operator-outcomes-for-failed-post-purchase-refunds.md) §12):* except a pending row
with a recorded `abandoned` operator outcome, which no longer consumes the ceiling. A run that finds
its own refund abandoned skips it with no Payments call (ADR-087 §15). A run also gets no FRESH bind
(a new `cancel:` key) on an order where any refund, staff or bulk, has an `abandoned` outcome, even
after staff completed a replacement: the run cannot tell which abandoned units a staff refund
replaced. At positive remaining quantity the verdict is `refund_refused`; at zero the existing
reversal precedence gives `already_refunded` or `reversal_outstanding`. Staff own any further refund
through the Back Office.

With a run-scoped key, a second run would read the projection, compute the full remaining quantity,
bind a *second* refund, and trip `ErrRefundExceedsOrder` — reporting that order failed forever while
the first attempt stays stranded. With a run-independent key the second run **replays** the first
attempt, which is exactly what the single-order path does for a retry that lost its response.

Two consequences follow, and both are requirements rather than style:

- Cancellation refunds bind under **fixed** `actor`/`reason` constants. `refundFingerprint` covers
  order, quantity, actor and reason, so a second run carrying a different operator's attribution
  would conflict with its own earlier attempt. The operator's attribution lives on the run row.
- The quantity is **fixed before the first external call** (`requested_quantity`, guarded on still
  being NULL) and never recomputed. Recomputing after money moved reads a different remainder, which
  changes the fingerprint and turns a resume into a 409 against itself.

### 4. A successful outcome means EVERY obligation is discharged, and the database enforces it

`refunded` and `already_refunded` both require money returned **and** tickets voided **and** capacity
returned. An order whose money came back with a reversal outstanding is **`failed`**, with
`money_refunded: true` and the truth about which half is missing.

This is ADR-039's rule, and it is a CHECK constraint (`cancellation_refund_orders_success_is_complete`)
rather than a runner convention: a bug in the runner cannot report an under-selling cancellation as
done. The temptation to round it up is real — it makes the double-run test simpler — and it is
exactly the defect TKT-166 shipped and had to fix.

### 5. A DEFINITE refusal is terminal at once; an AMBIGUOUS failure is retried, bounded

The two are not the same failure and must not share a verdict.

A **definite** refusal — the order is not refundable, there is no captured money — is terminal on
the first attempt. Retrying it only burns the book.

The **replacement order of an exchange** is such an order (TKT-734,
[ADR-039](./ADR-039-exchange-settles-the-difference.md) §6). The run writes no refund for it and reports `not_refundable`, and
the reason names the manual refund procedure, unless an earlier check refuses first (its exchange is being abandoned, or an older
version exchanged it again). Before, its row used all its attempts and ended as `unavailable`. Its tickets stay
valid and its seats stay taken. A refund that an older version bound keeps its retries.

A **moved ceiling** is not a refusal even though the ceiling raised it: a staff refund landed between
the runner reading the remainder and binding it, so the fixed quantity is stale. That quantity is
cleared and the row retried, which is the only way the remaining tickets are ever refunded. (The
first version of this fix cleared the quantity and then finalized anyway, so nothing recomputed it —
it stranded exactly the tickets it was meant to rescue.)

An **ambiguous** failure is one where the money may already have moved: a provider timeout, an
unavailable journal, a completion that did not persist. Finalizing those terminally is what leaves
money gone with the tickets still valid and *nothing* driving the reversal — the run then completes
over the top of it and only a new run would ever pick it up. So they are retried within the run, up
to `maxAttempts`, and the row's **lease is deliberately left in place** rather than released: the
lease is the backoff. Releasing it lets the very next claim in the same pass re-drive an unavailable
downstream and burn the whole budget in a tight loop. (Both halves of this were wrong in the first
implementation and were caught in review.)

An outstanding **reversal** is retryable when it belongs to **this run's own refund** — replaying that
refund re-drives the obligation, so a retry can genuinely discharge it. One belonging to a refund the
run does **not** own is terminal at once: repairing it would need that refund's own idempotency key,
which the ledger row does not carry, so retrying would only re-read the same state until the budget
ran out.

**Amended by TKT-521.** Claiming a row costs no attempt. A retryable failure that `record` handles
costs one attempt per pass, whether or not the refund unit was called: a commerce database failure
before the refund or void call is charged the same as a driven failure. Below the cap, the charge keeps
the lease, which stays the backoff. At the cap, the terminal write records the last failure and charges
the final attempt. When `RunOnce` or `record` observes cancellation before the drive, the row is handed
back at zero cost, because the interruption belongs to the worker and not to the row; otherwise a
rolling restart spends a row's budget on work that never happened. The `record` hand-back after a drive
costs one attempt. If `finalize` observes cancellation while handling a failed outcome, it hands the row
back and charges one attempt regardless of whether the refund unit ran.

Bulk refund also charges failed undriven passes beyond checkout recovery's failed-drive rule
([ADR-016](./ADR-016-checkout-recovery-state-machine.md)) because the bulk refund claim query has no
attempts predicate and a persistent pre-drive failure would otherwise recur after every lease. The
charge gives such a row a terminal, reported `failed/internal` verdict, and §3 makes a new run safe. The
pass that fails makes no refund or void call. The verdict does not establish whether an earlier pass
returned money: an earlier pass can have refunded and left a reversal outstanding before a later pass
failed before its drive. The `attempts` column comment in migration 0012 ("Charged per claim") is older than this
rule and stays as applied; this section governs.

Before TKT-300 this paragraph said attempts were charged at **claim** time and refunded when a claim
was released undriven. The TKT-331 "Correction to §5" below records that change.

The bound is what keeps §5 compatible with the report: a run only becomes readable (`200`) once every
row is terminal, so an unbounded retry would make the report unreachable. This is why the `attempts`
column exists; an earlier draft dropped it on the grounds that nothing read it, which was true only
while ambiguous failures were (wrongly) terminal.

Once attempts are spent the row is finalized `failed` with its last reason, and retrying then means
starting another run — which §3 makes safe.

## Consequences

### What this does not cover, deliberately

- **Zero-price (comped) orders get no reversal at all.** `BindOrderRefund` refuses `unit <= 0`
  (`ErrRefundNoMoney`) while `reservations.unit_amount` permits `0`. So a comped ticket on a
  cancelled event keeps admitting and keeps its seat. The run records it `failed/no_captured_money`
  so it is **visible**; closing it needs a reversal path with no money leg, which is a follow-up, not
  this ticket.
  **→ CLOSED by the TKT-171 amendment below (2026-08-27): a comped order is now VOIDED. This
  paragraph is retained as the record of what was accepted and for how long.**
- **A partial seated capacity return stays outstanding.** Inventory releases seats only when one
  return covers the entire seated claim and the claim has zero quantity already returned. An order
  refunded in parts keeps its seats unavailable. This includes a cancellation refund of the
  remainder after a partial staff refund. The run reports `failed/reversal_outstanding` while that
  capacity obligation remains. See [ADR-038](ADR-038-refund-reversal-ticket-voiding.md).
- **Outstanding obligations on refunds this run did not create are reported, not repaired.** Driving
  them would need their original idempotency keys, which the refund row does not carry.
  *Bounded to this runner by [ADR-062](./ADR-062-refund-reversal-reconciliation.md) (TKT-163): it is
  a limitation of a **cancellation run**, not a system-wide prohibition on repairing a foreign
  refund's reversal. The reason it holds here is that a ledger row cannot re-derive the refund it
  does not own; a dedicated reconciler claims the `order_refunds` row itself and calls
  `DriveReversal` with it, which needs no idempotency key at all. Such obligations are therefore now
  repaired — just not by this runner, and a run that reports `failed/reversal_outstanding` is still
  reporting the truth as of when it looked.*
- **`already_refunded` is decided from whether a PREVIOUS run had already refunded the order**, not
  from the refund unit's replay flag. Replay cannot tell a second run apart from this run resuming
  after a crash, and would mis-attribute both directions. The answer is recorded on the ledger row
  when the quantity is fixed, so a resumed attempt attributes the outcome the way the first one would
  have. **Two attribution residues remain, both accepted:** if run A moved provider money but ended
  ambiguously and run B completes it, B reports the refund as its own; and two runner instances that
  both read before either binds will both record "no prior run". In every case both reports agree the
  money came back and every obligation is discharged, which is the property that matters — the
  disagreement is only over which run gets the credit.
- **A verdict can still be committed microseconds after the context ends.** The check and the
  write are not atomic and no check-then-write can be. It is acceptable because of *which* failures
  survive both checks: one caused by the shutdown surfaces as a context error and is handled before
  the write is reached, so what gets through is a genuine failure that deserves committing.
- **A claimant whose lease lapsed can still be in flight while its successor works.** Both derive the
  same refund key (§3), so they converge on one refund and cannot double-refund; the loser's verdict
  is dropped by the claim fence. What is not guaranteed is which of the two verdicts is recorded.
- **The `cancel:` idempotency-key prefix is reserved.** The staff refund endpoint rejects it. A staff
  refund under a derived key would produce the same refund identity with a different request
  fingerprint, and every cancellation run would then report that order failed forever — including one
  whose staff refund had fully succeeded.
- **No catalog coupling and no RBAC.** The slot's lifecycle state is never read, and the existing
  internal-token convention stands (a wrong token answers `404`, like every other commerce internal
  route).

### Integrity language — name the adversary (ADR-021)

Everything above is **honest-writer consistency**: it holds against concurrency, crashes and retries.
It is **not tamper-evidence**. Anyone with commerce database write access can alter a run, a ledger
row or a reported outcome. The signed, append-only payments journal remains the evidence that money
moved, and ADR-021's limits on it are unchanged by this decision.

## Amendment (2026-08-27, TKT-171) — a comped order is voided, not failed

The consequence above accepted that a **zero-price (comped) order got no reversal at all**: its
tickets kept admitting and its seat stayed sold on a cancelled event, reported as
`failed/no_captured_money`. That acceptance is withdrawn. Comped orders are now reversed by a
**void**, and the run drives it.

**Why a void and not a zero-amount refund.** This was the ticket's one open decision and the owner
took it: a comped reversal is **not a refund**. The alternative — relaxing `BindOrderRefund` to accept
`unit == 0` — is the least new code and the wrong shape, because it would record a money fact that did
not occur ([ADR-003](./ADR-003-append-only-audit-trail.md): the journal records what happened, not
what didn't). The database already agreed: `order_refunds` carries `CHECK (unit_amount > 0)` and
`CHECK (amount > 0)`, so a void could not have been written there without relaxing a money constraint.
`ErrRefundNoMoney` is unchanged, and a test pins that it still refuses, so a later ticket cannot take
the shortcut quietly.

**What a void is.** A row in `order_voids` (commerce migration 0025) carrying the order, a quantity
taken from the reservation, staff attribution, and the two progress markers. There is deliberately no
`unit_amount`, no `amount`, no `currency` and no `payment_fact_id` — the invariant *a void moves
tickets and capacity and never money* is enforced by the absence of columns that could record one,
rather than by a convention someone has to remember.

**Identity: derived from the ORDER, not from the request key.** Both downstream legs are keyed on the
field they call `refund_id`, which is their idempotency/correlation key and not a claim that money
moved — access derives a deterministic ticket selection and event id from it, inventory its claim
history, and neither writes a money fact. `store.VoidID(organizer, order)` is therefore stable across a
staff retry, a cancellation-run retry and a process restart, all of which arrive with **different**
request keys. Deriving from the key would have given each its own downstream operation and reversed the
order more than once. Its namespace is distinct from `RefundID`'s, so a void can never replay as a
refund.

**The ordering is unchanged and now has ONE implementation.** `refunds.Service.DriveReversal` was
generalized into `driveOrderedReversal`, with the refund and the void as two adapters over it. Tickets
are voided **before** capacity is returned ([ADR-038](./ADR-038-refund-reversal-ticket-voiding.md) §1):
freeing the seat while the original ticket still admits is the one sequence that can oversell. Copying
the driver for the void would have copied that guarantee into a second place that can drift. The
capacity leg waits on the **recorded** marker, not on the call's success — so a voiding that happened
but was not recorded still blocks the seat's return, and a replay resumes it.

**Outcome vocabulary.** A comped reversal is reported `voided`, with `MoneyRefunded:false` and the
other two flags true. It is **not** reported `refunded`: that would tell an operator money went back to
a buyer when none did. This is what the three independent flags on `CancellationOutcome` were for.

**Eligibility is NOTHING WAS CAPTURED, not "the face was zero".** `reservations.unit_amount` is the
FACE value, and `total = face + passed_on` (commerce migration 0014) — so a ticket priced at 0 carrying
a fixed **passed-on fee** has `unit_amount = 0` and a real, captured `total_amount`. A void that tested
the face alone would return that order's tickets and seat and **keep the buyer's fee**. Both numbers are
therefore read under the order row lock, and a void requires both to be zero.

**What such an order does instead — the owner's decision of 2026-08-27.** It is **refused**: by the
void (money was captured) and by the refund (`ErrRefundNoMoney`, since its unit is 0). It therefore
reports `failed/no_captured_money` and stays visible. Option 1 of three, and the most reversible: a
void that returned fees would be a money path, which is precisely what a void exists to avoid, and
keeping the fees would leave the buyer paying for an event that will not happen. **What a
comped-with-fees sale should do on cancellation is a real open question and is deliberately not
answered here** — a narrower, honestly-reported gap is better than reversing it wrongly.

**`no_captured_money` still exists, and now means something narrower.** The branch condition was
`UnitAmount <= 0`; it is now `UnitAmount == 0 && TotalAmount == 0` for the void, with everything else
falling through. Three shapes reach the failure: a zero face with captured fees (above), a negative
unit amount (corrupt data, unreachable through any supported write), and a genuine no-money order that
is not comped. Each is asserted, so the split is a decision rather than an accident of a comparison
operator.

**Access keeps its `refunded` lifecycle event, deliberately.** A void does not introduce a `voided`
event type. `refunded` is a lifecycle event **type** with a golden canonical form — changing the
vocabulary is a canonical-version migration, and the token is load-bearing elsewhere (the exchange path
treats `refunded` and `exchanged` as the entitlement-revocation set). Its meaning in access is *this
ticket's entitlement was revoked*, which is exactly true of a comped void. **The money distinction
lives in commerce, where the money is.** The naming mismatch is accepted and recorded here so it reads
as a decision rather than an oversight.

**A void and an exchange exclude each other, in BOTH directions.** `BindOrderVoid` refuses an order
that already has an exchange, and `BindOrderExchange` refuses one that already has a void. The second
half is not a restatement of the first: a void leaves the order `completed` and writes no
`order_refunds` row, so the exchange path's existing refund-count guard cannot see it. Without it,
void-then-exchange binds cleanly and the order carries two independent reversals with different
downstream operation ids — duplicate capacity returns, and an exchange of tickets whose source was
already voided. Both directions take the same order row lock, so exactly one can win a race.

**A second caller ADOPTS an existing void rather than conflicting with it.** Unlike a refund, a void has
no parameters to disagree about: its identity is the order and its quantity comes from the reservation.
Actor and reason are a label on the operation, not part of it. So when staff void an order by hand and
the event is then cancelled, the run reaches the same id and drives the same operation, keeping the
first binder's attribution — they are the one who decided to reverse it. Conflicting on attribution
would defeat the deterministic id entirely: it made a staff-bound void unrepairable by the run that
held the correct id for its outstanding capacity leg.

**Not covered by this amendment:** a back-office UI for the void (the staff surface is the credentialed
`/internal/` API), and partial reversal of a comped order — a void is whole-order by construction.

### Integrity language, unchanged (ADR-021)

A void is **honest-writer consistency**, exactly like the refund path it sits beside. The `order_voids`
row, its markers and its reported outcome are all commerce database state, and anyone with write access
to that database can alter them. Nothing here is tamper-evidence.

## Amendment (2026-10-11, TKT-331) — one drive per pass, and a bounded pass

§5 makes the retained lease the backoff of an ambiguous failure. That is true **between** passes and
was not true **inside** one. The lease is sized for one batch (`bulkrefund.LeaseFor`) and expires at a
fixed time, while `RunOnce` kept claiming until the book was empty. When later batches took longer than
that lease, an earlier failed row became claimable again in the same pass and was driven again before
its backoff elapsed. A row could spend much of its `maxAttempts = 5` budget in one pass, and those are
the failures where the money may already have moved. The pass was also unbounded: a book that refilled
at or above the processing rate kept one `RunOnce` running and the ticker never fired again.

**The rule.**

- **One drive per ledger row per pass, per runner process.** `RunOnce` records each row it submits to
  the refund unit, by the ledger primary key `(organizer, run, order)`. Not the claim id, which changes
  on every reclaim; not the order alone, because two runs over one slot each own a row for the same
  order and each needs its own verdict. A row that comes back in a later batch of the same pass is
  skipped.
- **A skipped duplicate gets no store call.** It is not abandoned and not charged. Its claim has already
  renewed its lease, so it keeps a full lease of backoff from that claim. The check runs before the
  shutdown branch, so a duplicate is not handed back at shutdown either: a hand-back would clear the
  lease and a successor would re-drive the row at once. At shutdown the claim loop hands back only the
  rows of the batch it has not yet driven. A row whose drive or classification is in flight when the
  shutdown lands is a different case: `record` releases it with `abandon(w, drove)`, as before.
- **A pass makes at most 64 claims** (`bulkrefund.MaxBatchesPerPass`, the same number the reversal and
  exchange-sweep runners use). At the bound it logs and stops; it does not make a 65th claim to find out
  whether work remains. The bound covers the claim loop only, not the enumeration prelude. The
  `CompleteRuns` postlude and the return value are unchanged.
- **There is no "no fresh row in this batch" exit**, unlike `worklease.Drain`. The 64-batch bound
  already guarantees that a pass ends, so the exit would be a second stopping rule that is not
  necessary. Without it, a pass whose leases expire between claims can claim only duplicates until the
  bound; the bound makes that safe, and each skipped duplicate costs no drive and no attempt. The exit
  does not change retry cadence either way: the claim renews a reclaimed duplicate's lease whether the
  pass then stops or continues, so the next drive becomes possible at the same time in both variants.

**Retry behaviour changes, on purpose.** A second drive inside one pass is suppressed. Across passes
the retry is still lease-based, with the same lease, ticker and `maxAttempts`, with one difference: a
skipped duplicate keeps the lease its reclaim renewed, so the next cross-pass drive comes **later,
never sooner**, than the first lease alone would allow. So a runner process never drives a row more
often than before this change. The set is per process and per pass; behaviour across replicas is
unchanged, and each replica is still fenced by the lease and the claim token (see "A claimant whose
lease lapsed" above).

**The cost is throughput under a large book.** Before, a fast pass drained the whole book. Now a pass
stops after 64 batches (512 rows at the default batch of 8), and the next pass starts at the next tick,
up to the runner interval (10 s by default) later. That is when the next pass starts, not when a given
row is reached: each pass takes at most 512 rows, so a row late in claim order can wait several ticks.
For example, a book of 1,025 rows at batch 8 needs three passes, and its last row waits two ticks.

**Why a local loop and not `worklease.Drain`.** `Drain` abandons a duplicate, which would clear the
backoff lease, and hands back the rest of a batch at shutdown before it checks identity. Making it serve
both would change a helper the two draining runners share. The bulk-refund loop stays local; the
detached hand-back (`worklease.HandBackUndriven`) is still shared.

**Correction to §5.** §5 said attempts are charged at **claim** time and refunded when a claim is
released undriven. TKT-300 ended claim-time charging. **Amended by TKT-521:** amended §5 states what a
failed pass and an undriven hand-back cost. In short, a retryable failed pass costs one attempt whether
or not the refund unit ran, and an undriven hand-back at the `RunOnce` or `record` cancellation check
costs nothing. The rules of this section are unchanged: a ledger row is driven at most once per pass,
and a duplicate skipped in a pass keeps the lease its claim renewed.
[ADR-063](./ADR-063-exchange-reversal-reconciliation.md) leaves the cost of each outcome to each runner
("each store still decides in SQL what an outcome costs"). `bulkrefund/runner.go` (`record`,
`chargeDriven`, `finalize`) implements the rule.

**Evidence.** `bulkrefund/runner_test.go` lapses one row's lease in the middle of a pass (the fake's
`beforeClaim` hook), which the old between-passes `expireLeases` could not express. The tests pin: one
drive of the reclaimed row in the pass, its lease kept and never abandoned; exactly 64 claims against a
book that never empties, with a claim-65 tripwire; the budget of 5 spent over exactly 5 passes; a
duplicate kept leased at shutdown while fresh work is handed back at zero cost; and two runs' rows for
one order each driven. Each was mutation-checked against the change it guards.

### Integrity language, unchanged (ADR-021)

The per-pass set is process memory and the lease is database state. This is honest-writer
consistency, not a guarantee against a writer with access to the commerce database.

## Amendment (2026-10-11, TKT-332) — the detached charge's bound is recorded, not tightened

A retryable outcome below the budget is charged by `bulkrefund/runner.go` `chargeDriven`, without
releasing the lease (TKT-300). **Amended by TKT-521:** §5 has the accounting rule, and the TKT-331
"Correction to §5" above has its history. The charge runs on `context.WithoutCancel` of the caller's
context, with two tries of 5 s each. `record`'s cancellation check and this call are not atomic, so a cancellation that lands
between them reaches the charge and not the abandon path, and the detached context is the only reason
that charge lands. TKT-300 recorded the cost of that context and did not act on it. This amendment
decides it.

**Decision (D1): record the bound; keep two tries of 5 s.** The detached context is what makes an
attempt land after a cancellation, and the retry recovers a transient write failure. A lost charge is
not self-correcting: nothing else bounds re-drives of an ambiguous failure. No measured database
latency and no shutdown requirement supports a shorter timeout, so a shorter one would be a guess.

**The numbers.**

- **Charge time per row:** up to 10 s (2 × 5 s). It is reachable only while the database refuses this
  write. `record`'s retryable branch charges **any** retryable outcome below the budget, whether or not
  the refund unit was called. **Amended by TKT-521:** this is the settled rule of §5, not an open
  question. Six failure returns before the drive give a retryable `internal` outcome through
  `record(..., false)`, across four commerce database methods: the reads `LookupRefund` and
  `OrderState`, and the writes `FixQuantity` and `ClearQuantity`. Each such pass is charged, so its
  charge can also take this time.
- **Charge time per batch:** up to 80 s at the default batch of 8. That is the charge cost of a full
  batch in which every row ends with a retryable outcome and every charge write times out twice. It is **not** the
  delay after a cancellation (see the corrections below).
- **Lease:** `LeaseFor` sizes the lease from the calls, not the charge: `batch × 4 calls × 30 s + 60 s`,
  which is 1,020 s at the default batch of 8. The 80 s charge cost is counted only by the 60 s margin,
  so a batch whose calls also run to their timeouts can outlive its lease.
  **Amended by TKT-498:** the longest path is now five calls, so the lease is 1,260 s at the default
  batch. See the TKT-498 amendment below.
- **Per pass:** at most 64 batches (TKT-331), so at most 512 drives at the default batch. The charge
  component alone can then reach 5,120 s. That is a bound on one component, not on the elapsed time
  of a pass; the enumeration prelude is outside it.

**Corrections (D1, D2).** TKT-300, the ticket text and the `chargeDriven` comment stated two things
that are false:

1. *"Up to 80 s of shutdown delay at the default batch of 8."* False. `RunOnce` checks the context
   before each new drive, so after a cancellation only the row in flight keeps charging. Of the other
   rows remaining in the batch, only those NOT already driven in this pass are handed back undriven
   with `abandon(w, false)`. A row already driven in this pass is skipped as a duplicate BEFORE the
   cancellation check (TKT-331), gets no store call, and keeps the lease its claim renewed. Each
   hand-back is a separate `worklease.HandBackUndriven` call with its own 5 s context, and they run one
   after the other. The
   **charge and hand-back component** of the post-cancel tail is therefore up to
   **10 s + (batch − 1) × 5 s**: 45 s at the default batch of 8. That formula is not the whole tail.
   When `Refund` returns `ErrRefundExceedsOrder`, `process` calls
   `ClearQuantity(context.WithoutCancel(ctx), w)` with **no deadline**, so a cancellation that lands
   while that write waits for a lock cannot interrupt it. That write is **unbounded**, and it comes
   before the row's charge or hand-back.
2. *"A pass that outlives its lease writes nothing."* False as stated. Every write is fenced on the
   **claim id** (`ChargeCancellationAttempt` in `store/cancellation_refunds.go`), not on lease expiry.
   An expired lease alone blocks nothing: the old claimant can still charge, finalize or abandon until
   a successor **reclaims** the row and replaces the claim id. After that, the stale writer matches
   nothing. The fence protects the successor's claim. It does not make a shutdown prompt.

**What a shutdown actually does (D2).** The 5 s stop grace in `cmd/commerce` `start` is a **wait
limit, not a cutoff**. When it lapses, the stop function logs a warning and stops waiting. It does not
terminate the runner, whose goroutine keeps running. Shutdown stops the cancellation runner first, then
the other workers one after another, each with its own 5 s wait. The cutoff is the **process exit**,
when shutdown returns. So a charge can finish at 7 s and still land while shutdown waits for another
worker. Work that is still running at the exit is cut off. Cut-off work behaves like a crash, which the
lease already exists to survive:

- a lost charge means the row comes back after its lease with its old count, so it gets **one extra
  attempt** beyond its budget;
- a hand-back that does not happen means the row **waits out its lease** instead of being claimable at
  once.

Neither commits a wrong verdict, and neither is new: both are what a crash at the same instant does.

**Evidence.** `bulkrefund/runner_test.go`
`TestChargeAttemptSurvivesCallerCancellationAfterRecordCheck` puts a cancellation between `record`'s
check and the charge write. A store wrapper cancels the caller as the first statement of
`ChargeAttempt` and then delegates to the fake, which refuses a Done context as a driver does. The test
asserts that the attempt lands, the row stays leased and nothing is abandoned. Replacing
`context.WithoutCancel(ctx)` with `ctx` in `chargeDriven` turns it red. The abandon-path case
(cancellation before `record` starts) stays with
`TestADrivenAttemptIsChargedOnAContextThatOutlivesTheCaller`, which that mutation does not reach.
No database cancellation latency or deployment termination behaviour was measured for this decision.

### Integrity language, unchanged (ADR-021)

The attempt count, the lease and the claim id are commerce database state. This is honest-writer
consistency, not a guarantee against a writer with access to the commerce database.

## Amendment (2026-11-21, TKT-498) — five calls per order

**Context.** TKT-498 adds one call before the money for one kind of order: a refund of an exchange
replacement whose switch Commerce has not recorded. The refund unit asks Access for the replacement's
admission summary first (TKT-498). That order has the longest path: the Access admission read,
the partial refund, the refund fact, ticket voiding and the capacity return. `MaxCallsPerOrder = 4`
did not include the first call. At the default batch of 8 and the 30 s call timeout, a batch of such
orders whose calls all ran to their timeouts took 1,200 s of HTTP against a 1,020 s lease.

**Decision.**

- **Call budget:** `MaxCallsPerOrder = 5`. `LeaseFor` is `batch × 5 calls × call timeout + 60 s`:
  **1,260 s** at the default batch of 8 and the 30 s timeout (was 1,020 s). Other orders make at most
  four calls (a recorded switch needs no Access read) and comped voids two, but every order gets the
  lease of the longest path.
- **The margin is unchanged.** The TKT-332 charge bound (up to 80 s per batch) is still counted only
  by the 60 s margin. A batch of five-call orders that all run to their timeouts and also charge for
  80 s takes 1,280 s against a 1,260 s lease. This is the same overlap that TKT-332 recorded, with
  the same consequence (next point). TKT-498 does not change it.
- **Fencing limit:** the claim id fences every write, not the lease expiry (TKT-332 correction 2).
  A pass that outlives its lease can still write until a successor reclaims the row. After the
  reclaim, the stale writer's charge, verdict or hand-back matches nothing. The successor drives the
  order again under the same `(slot, order)` refund key, so payments converges on one refund (§3),
  and the Access void and the inventory return replay on the refund id. The fence protects the
  verdict. It does not limit the calls: a reclaimed order can make its five calls again.
- **Retry cadence:** a retryable failure keeps the lease as its backoff (§5, TKT-331). The next
  drive of that order comes **no sooner than one lease later**: 1,260 s at the defaults (was
  1,020 s). The 10 s ticker does not shorten it. At `maxAttempts = 5`, an order that stays
  unresolved gets its terminal verdict after five charged attempts, so no sooner than about
  4 × 1,260 s = 84 minutes after its first drive (was 68 minutes). The main such order is a
  replacement for which Access reports no issued ticket: TKT-498 sends nothing to payments and
  returns the retryable `unavailable`.
- **Since TKT-734 this path is only for refund rows that an older version wrote.** A new refund of a replacement makes no call.
  The budget stays at five, because those rows can still run.

**Evidence.** `bulkrefund/runner_replacement_smoke_test.go`
`TestTheLongestBulkRefundPathFitsTheCallBudget` drives the existing refund of an issued replacement with no Commerce switch
marker through the real refund unit and a real Commerce database, and asserts the five calls in
order and `refunded`. `cmd/commerce` `TestProductionWorkerConstructionPassesEachClaimItsBatchAndLease`
asserts the lease at `Store.Claim`: 225 s at batch 3 and an 11 s timeout. Setting
`MaxCallsPerOrder = 4` turns both red. No call latency was measured for this decision.
