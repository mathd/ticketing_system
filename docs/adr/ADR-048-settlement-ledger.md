# ADR-048: The settlement ledger balances against the capture, in the capture's transaction

Date: 2026-08-05

## Status

Accepted (TKT-217; decision taken under the owner-waived gates of that run, recorded on the
ticket). Final deliverable of the TKT-6 epic. Amended by §3f (code review of 2026-12-28): status
resolution also writes the capture record.

*Consumes [ADR-047](./ADR-047-payees-and-split-schedules.md) and
[ADR-046](./ADR-046-fee-rules-representation.md); amends neither.*

## Context

TKT-6's second condition of success: *the settlement ledger attributes every fee cent to a payee;
splits sum exactly to totals.* ADR-002 puts the ledger in `payments`.

Three tickets already built everything except the ledger: catalog resolves fee rules and split
schedules, commerce composes the money and persists a verbatim snapshot of the whole resolution, and
`splits.Allocate` turns a share into whole cents exactly. What remained was to write down who is
owed what, once, at the moment the money moves.

## Decision

### 1. The identity

    (face − absorbed) + passed_on + absorbed  =  face + passed_on  =  captured

The organizer's line is face value **less the fees they absorbed**; the fee lines are **every** fee,
passed-on and absorbed alike.

**Absorbed fees are the case that gets built wrong**, and the identity shows why: absorbed appears on
both sides. It reduces the organizer's line and is still owed to a payee, out of money the buyer
already paid. A ledger that records only passed-on fees **still balances against the charge** — and
is wrong about who earned what. That is the failure this section exists to prevent, and it is
invisible to any check that only compares the total.

Worked: face 5000, passed-on 600, absorbed 400, captured 5600 → organizer 4600, fee lines 1000, sum
5600.

**A negative organizer line is allowed and recorded.** When absorbed fees exceed the face value the
organizer nets negative — a real, if misconfigured, sale — and the identity still holds. Refusing it
would make **payout configuration able to refuse a purchase**, which is the trade this epic already
declined once on TKT-216. A ledger's job is to be true; reporting (TKT-23) is where that surfaces.

### 2. Entries ride the capture's transaction

`Journal.AppendWithSettlement` writes the fact and its ledger lines in **one** transaction, so the
entries exist **if and only if** the captured fact does.

The alternative considered and rejected was a separate finalization step — a provider-neutral
`FinalizeCapture` endpoint, a PSP port change, and recovery-runner changes — to reconcile the two
afterwards. It was unnecessary: `payment.captured` is appended in exactly one place, the fact id is
deterministic (`uuid.NewSHA1("payment:"+org+":"+key+":"+type)`), and `Append` already returns
`replay=true` from its existing-fact branch **without writing**. So **replay idempotency is a
property of the fact id**, not of a new state machine — and the rejected design would have
restructured the most sensitive path in the system to buy something it already had.

### 3. Sum-exactness at two levels, deliberately

- **Application** (`BuildSettlementEntries`) refuses an invalid plan before the provider is called: a
  persisted split that does not balance, a currency mismatch, totals that disagree with the fees they
  claim to describe, or a captured amount that differs from the plan. A fee that resolved `unsplit` is
  accepted as collected-and-unattributed (one fee entry without a payee), while partner confirm
  (TKT-277) requires an explicit reseller commission payee.
- **Database**, two deferred constraint triggers: the entry set for a capture must sum to the
  journalled amount, **and** a `payment.captured` fact must have entries at all.

A per-row `CHECK` cannot see a set, and the application builder can be bypassed by direct SQL — so
neither level alone makes the invariant a property of the system. The second trigger also constrains
the generic `/internal/facts` endpoint, which allowlists `payment.captured`; that is **correct rather
than incidental**, because a captured fact with no settlement is exactly what is being forbidden,
wherever it comes from.

Aggregation is in `numeric`, not `bigint`: the organizer line is signed, and a sum that overflowed
while checking for imbalance would be the worst possible failure of this constraint.

**"Before the provider is called" is the load-bearing half of the first bullet, and the first
implementation did not honour it** — it validated the plan after the PSP had captured. Adversarial
review found it. The failure mode is the one this ADR exists to prevent, arrived at from the other
side: the buyer is charged, the plan is rejected, and no captured fact and no ledger exist to
account for the money. The deferred triggers cannot repair it, because they govern journal commits
and not the outside world. The plan is therefore **required on every charge, validated before the
provider call**, though only a capture ever writes entries. This costs nothing: the charge path's
only success outcome is a capture, so a plan-less charge could never have succeeded.

**The ordering the charge path settled on, after three passes:** fingerprint → *decided-operation
lookup* → plan validation → `BindOperation` → provider. Each step moved earlier for a reason the
previous ordering got wrong. Validation after the provider loses money; validation after `Bind`
leaves a recoverable operation with no usable ledger; validation *before* the operation lookup makes
**idempotency depend on the plan** — the plan is not part of the request fingerprint, so a replay
that arrives without one, or with a stale one, would get a plan error instead of the capture it
already has. A decided operation is therefore answered from the record before the plan is looked at,
and the reused-key `409` with it.

### 3b. A sum cannot see shape

The balance trigger checks a total. A total is blind to how the total was reached, so a **balanced
but structurally wrong** set passes it: two `face_value` lines that add to the organizer's share,
or two unattributed lines for one fee code. Both misstate who earned what while summing perfectly.

Uniqueness is what excludes them — but ordinary `UNIQUE` does not, because PostgreSQL treats NULLs
as distinct and these rows are **exactly the ones with NULLs** (a face-value line has no payee and
no fee code; an unattributed fee line has no payee). Hence `UNIQUE NULLS NOT DISTINCT`. It is
load-bearing, not a tidiness constraint.

### 3c. The ledger must be about the fact it names

A foreign key to `journal_entries` says the fact **exists**. It does not say the fact is a capture,
nor that the ledger concerns the same money. Without more, a balanced set can hang off a
`payment.authorized` fact — attributing money that never moved — or name a different organizer,
order, or currency and balance against a different unit entirely.

"Settlement iff capture" is the claim, so the balance trigger checks the claim: it joins the
referenced journal row and requires `fact_type = 'payment.captured'` and matching organizer, order
and currency. Named after review pointed out that the guarantee and the constraint were not the
same statement.

### 3d. The invariant is a property of the table, not of future writes

The triggers govern `INSERT`. Applied to a database already holding captures, they would make the
invariant true of every future capture and **false of the table** — and "every captured cent is
attributed" would be a claim about the code rather than about the data.

The first attempt made `0004` **refuse to apply** when such captures existed. That was wrong, and
the second review pass caught it: any database that has ever completed a checkout holds captured
facts, so the refusal bricked every real upgrade. Trading availability for a true claim is not a
trade this ADR gets to make silently.

The composition of an old capture genuinely is unrecoverable — the journal records the amount, not
which part was face value and which was owed to whom. So the migration **backfills what is true**:
one `legacy_unattributed` line per pre-existing capture, for the full captured amount, owed to
nobody. The ledger balances, the upgrade works, and the captures whose split is unknown are
**queryable** rather than absent. Guessing a split would be worse than admitting there isn't one.

Those rows are validated by the same deferred balance trigger as everything else, so the backfill
cannot quietly produce an unbalanced ledger.

### 3e. A plan's identity is bound to the operation

The request fingerprint covers order, buyer, amount, currency and payment token. It deliberately
does **not** cover the settlement plan — the plan is not part of what the buyer is being charged.
That left a hole the fourth review pass found:

1. A charge binds, the PSP captures, the process dies before the journal append.
2. The 30-second lease expires.
3. A retry arrives under the same key with the same fingerprint but a **different valid plan**.
4. The PSP replays its capture idempotently, and the ledger records that money under the new
   attribution.

No current caller could reach it — commerce derives the plan from the reservation's immutable fee
snapshot — but that made the ledger's correctness a property of the *caller*, not of this service.

So the operation now carries a **canonical digest of the plan it bound with** (`settlement_digest`,
migration `0005`), and a lease retry whose digest differs is refused with the same disposition as a
reused key with a different request, because that is what it is. The digest is taken over the
**resolved entries**, sorted — two callers that serialize the same attribution differently must
agree, or an identical retry would be refused — and it moves for payee, split, fee code and
incidence.

Two boundaries worth stating. A **NULL** digest is a row bound before the column existed; there is
nothing to compare and nothing to recover it from, so such a retry is adopted rather than refused —
the behaviour that preceded the check, and no worse. And an expired lease carrying the **same** plan
still succeeds: the rule must not turn a recoverable operation into a stuck one.

### 3f. One writer records a capture, and the plan is stored with the operation

*Added 2026-12-28, after the code review of that day. It corrects one premise of §2.*

**The gap.** §2 says that `payment.captured` is appended in exactly one place, and concludes that the
ledger is complete. The first part was true. The conclusion was not. When a provider captures and the
answer is lost, `GET /internal/psp/status` proves the capture, and Commerce completes the order from
it ([ADR-016](./ADR-016-checkout-recovery-state-machine.md) §Decision 3). That path stored provider
evidence on the operation and nothing else. The buyer paid and got tickets, and the journal and the
ledger had no line for the money. The deferred triggers cannot see this state: they constrain a
captured fact, and here no fact exists. Payments also could not repair it later, because the operation
kept a digest of the plan and not the plan.

**Decision.**

1. `BindOperation` stores the resolved settlement entries in `payment_operations.settlement_plan`
   (migration `0009`), beside their digest. The first stored plan wins. A retry fills an empty column
   only, after the digest check of §3e. The digest does not cover a payee's name, so the ledger keeps
   the name of the first bind.
2. `Journal.CompleteCapture` is the only writer of a capture. In one transaction it locks the operation,
   appends `payment.authorized` and `payment.captured`, writes the ledger lines and resolves the
   operation. The charge path and status resolution both call it.
3. It takes the identity, the money, the time and the plan from the locked row, never from its caller.
   So both paths build the same facts, and the second one is a replay by fact id (§2).
4. It changes nothing when the operation is missing, has another result, or holds provider evidence that
   a capture must not replace (`declined`, `timeout` or `voided`). The charge path answers 500, and
   status resolution answers from the stored evidence and writes one error to the log.
5. `BuildSettlementEntries` refuses a plan with two lines of one fee for one payee, before the provider is
   called. The ledger's unique key would refuse it after the capture (§3b), and no retry could then succeed.

Status resolution of a capture therefore resolves the operation. A later status call and a later charge
answer from the record and do not call the provider.

**An operation with no stored plan.** An operation that an older build bound has no plan. Payments then
cannot attribute the money, and it does not guess. Status resolution stores the evidence and answers
`captured`, as before, because Commerce needs that answer to give the buyer tickets or a refund. It also
writes one error to the log. `payments list-unjournaled-captures` lists each such operation, including
those from before this amendment. If a charge with the same plan is repeated within the charge window
([ADR-032](./ADR-032-stripe-behind-the-psp-port.md)), it stores the plan and writes the full record.

**A rollback.** An older build ignores the stored plan and stores only the evidence. After the next
deployment, such a row has its plan and the provider's confirmation, and nobody asks for its status again.
`payments settle-recovered-captures` writes the full record of these rows. It calls no provider.

**Rejected:**

- *Write a `legacy_unattributed` line for these operations.* §3d permits it for captures from before the
  ledger, whose composition nobody knows. Here Commerce still has the fee snapshot. The line would be
  permanent, and would then stop the correct one.
- *Let Commerce send the plan with the status call.* Two services would then decide the attribution, and
  each caller that forgets the plan brings the gap back.
- *A separate finalization endpoint.* §2 rejected it, and that stays. The status call already has the proof.

**Limits.** This is honest-writer consistency (§5). A capture that nobody resolves, because no charge
retry and no status call ever comes, stays unknown to Payments and is not in the report. Status
resolution of a decline or a timeout still writes no fact: no money moved.

### 4. Payee identity is snapshotted

Each entry carries the payee's id, kind, display name and external reference **as they were**, with
no foreign key — catalog is a different service and a different database. A settlement row must keep
saying who was paid at the time they were paid, and a display name is editable. Same discipline as
the price and fee snapshots.

### 5. The integrity claim, in ADR-021's words

**Honest-writer consistency. Not tamper-evidence.**

Settlement entries are append-only — `BEFORE UPDATE OR DELETE` per row and `BEFORE TRUNCATE` per
statement, copied verbatim from `journal_entries` rather than written afresh, because TKT-216 wrote
one from first principles in this same repo and shipped a TRUNCATE hole that review had to find.

But they are **not** in the journal's hash chain. A writer with payments database access can drop
these triggers and rewrite any row. What the schema stops is an application bug and an operator
mistake — which is the realistic way a misattribution would otherwise appear.

**Joining the chain is a real option and is deliberately not taken here.** It would mean canonicalising
entries into the signed payload and deciding what a chain over two tables means for verification.
That is a decision worth taking on its own evidence, not as a side effect of building the ledger.
Until then, do not describe these entries as tamper-evident.

### 5. Reseller commission on merchant-of-record terms (TKT-277)

Partner sales operate on merchant-of-record terms. The platform PSP charges the buyer, which creates
a standard `payment.captured` fact. The partner commission is a fee line with a payee in the
settlement plan. Partner confirm (`POST /partners/orders`) checks the fee resolution snapshot before
the charge and separates two cases, because they carry opposite costs.

An **absent** commission — no snapshot, the code missing from the breakdown or the resolution, or a
fee resolved unsplit — **completes the sale**. Catalog's channel registry is a lookup and not a
constraint (`0018_channels.sql:10-17`, ADR-024), so refusing a paid-for sale because a payout is
unconfigured would rebuild that constraint one layer up, after the buyer has paid. The ledger records the fee as
collected-and-unattributed, which is a state generic settlement already permits and an operator can
query.

A **misattributed** commission — a split whose winning entry names a payee that is not this reseller,
two entries for the code, a mode that disagrees with its winner, or a snapshot that cannot be read —
**refuses with 409 before the charge**. `settlementPlanFromSnapshot` forwards whatever payee the
snapshot names and `settlement_must_balance()` only compares sums, so a set crediting the wrong
partner balances perfectly and commits. Refusing an unsold hold costs a retry; settling to the wrong
payee writes an append-only obligation this system cannot reverse, since reversal is left undecided
below. Unknown is therefore classified as misattributed, not absent.

The ledger enforces honest-writer consistency through database triggers; it is not tamper-evident,
and records an obligation rather than a payout.

**Merchant-of-record is the only reseller model (TKT-294, owner decision 2026-09-25).** Agency
terms (the partner collects from the buyer and remits face value less commission) and net-rate terms
(the partner collects at a wholesale price and keeps the margin) are **not supported**. Under both,
the platform never captures, and settlement is bound to a capture in the database: the balance
trigger refuses any settlement whose fact is not `payment.captured`
(`0004_settlement_ledger.sql:132`, "attaches to a % fact, which moved no money"), and
`capture_must_settle()` (:162-177) refuses a capture with no settlement. So the ledger has no way to
record that a partner owes the platform money for a sale the platform did not capture, and that is
deliberate.

The distinction that must survive any future design: a `payment.captured` fact records money the
platform's own PSP charged. On the current charge path payments appends it only after the provider
confirms the charge; captures written before migration `0006_provider_confirmed_amounts.sql` carry
no recorded confirmation, and that migration deliberately leaves them so.
A receivable would record an **obligation** a partner has not yet paid. What evidence would back it,
and who is authoritative when it disagrees with the partner's remittance, are for the PRD below; this
ADR does not presume them. The risk to name (ADR-021) is not a forger but **category confusion**: an
operator, a report or a later writer reading an outstanding obligation as money received. Today
nothing in the ledger can produce that confusion, because nothing but a capture can carry
settlement.

**The rejected shape, recorded so it is not proposed again:** relaxing the trigger to
`f_type IN ('payment.captured', …)`. It is a one-line change and it is wrong, though not because of
the sums: `settlement_must_balance()` would still compare each set's total with its fact's amount.
It is wrong because it would let a fact that moved no money carry settlement entries **in the same
vocabulary** as one that did. `capture_must_settle()` requires completeness for captures only, and
the existing settlement read (`ReadOrderSettlement`, `services/payments/internal/store/settlement.go`,
and the API response built on it) does not report which fact type a set hangs off, so through that
path a receivable would read as settled money. The database itself keeps the provenance
(`settlement_entries.capture_fact_id` joins to the journal's `fact_type`), so a purpose-built report
could tell them apart; the one-line change ships without one. Completeness and the read would both
need changing as well, which is why the shape below keeps the two apart instead.

**What reopening this would need:** a PRD section on partner receivables (who reports a sale, when,
on what evidence, and which side is authoritative when the partner's remittance disagrees with the
receivable), and a **parallel** fact type (for example `partner.sold`) with its own balance rule, so
that a receivable and a capture stay distinguishable in the ledger instead of sharing one
vocabulary.

## Consequences

- **Positive:** a capture and its attribution commit together, so "captured but unattributed" is not
  a state the database can hold · the absorbed-fee case is proved by an identity rather than by
  inspection · replay writes nothing new, by construction · the allocator is reused, not
  reimplemented · reseller commission leg settles seamlessly in the existing ledger.
- **Negative:** every captured charge must now carry a settlement plan, so a caller that omits one is
  refused (including direct `/internal/charges` fixtures, which had to be updated) · the ledger is
  not tamper-evident, and says so · there is no settlement read surface for operators yet (TKT-23) ·
  an unsplit fee in generic checkout is recorded as collected-and-unattributed so that payout
  configuration does not stop a purchase, but partner confirm (TKT-277) enforces a valid reseller
  commission split before charge.
- **Not decided here:** reversal. Nothing un-attributes a settled fee on refund, exchange or
  cancellation. TKT-215 left a refund returning face value only, and ADR-046 records that; this
  ledger now makes the other half concrete: the payee attribution of a refunded fee stands. That is
  the epic's largest remaining open question and it is named, not hidden.

## References

- TKT-217 (this ticket) · TKT-277 (partner confirm and settlement leg) · TKT-6 (epic) · TKT-214, TKT-215, TKT-216
- [ADR-047](./ADR-047-payees-and-split-schedules.md) — the allocator, and §5's two integrity escapes
- [ADR-046](./ADR-046-fee-rules-representation.md) — §2 zero-amount fees, §3 incidence
- [ADR-003](./ADR-003-append-only-audit-trail.md) · [ADR-011](./ADR-011-checkout-journal-protocol.md)
- [ADR-016](./ADR-016-checkout-recovery-state-machine.md) · [ADR-021](./ADR-021-ticket-lifecycle-trail-integrity.md)
- [ADR-002](./ADR-002-services-from-day-one.md) · [ADR-032](./ADR-032-stripe-behind-the-psp-port.md)
