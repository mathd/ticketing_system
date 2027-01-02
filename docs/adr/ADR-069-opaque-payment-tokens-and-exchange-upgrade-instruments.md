# ADR-069: The payment token is opaque to commerce, and an exchange upgrade needs a real one

Date: 2026-08-30

## Status

Accepted (TKT-301; decided under the autonomous gates of that run, recorded on the ticket).

Amended by **TKT-651** (2026-12-06, §Consequences) — the token refusal carries
`code: "invalid_payment_token"` and is sent only after a 200 Inventory release; a failed release
answers `202 release_pending`.

Amended by **TKT-661** (2026-12-22, §Amendment below) — Payments records the refusal of a first attempt as the
result of the operation, Commerce records it as the outcome of the order, and only a full charge result that
says `captured` completes a charge.

Amended by **TKT-687** (2026-12-22, §Amendment below) — a refused token gets a 400 only when Payments recorded the
refusal. Each other refusal is a 500, and Commerce keeps the hold. The Stripe adapter refuses a token too.

Amended by **TKT-702** (2026-12-26, §Amendment below) — a rollback of Payments alone with Stripe has a third rule, for
open operations with a stored Stripe key.

Amended by **TKT-703** (2026-12-26, §Amendment below) — a coded 409 says that a charge can no longer be sent. Commerce
releases and settles nothing on it, and an exchange upgrade answers a permanent 409. A rollback of Payments alone with
Stripe has a fourth rule, for old open operations.

Amended by **TKT-734** (2027-01-02, §the forms of a 409) — a 409 with a recorded refusal can start the next attempt of an
exchange upgrade.

Enforces [ADR-032](./ADR-032-stripe-behind-the-psp-port.md) rather than amending it: ADR-032 already
put provider semantics behind payments' port, and this records that a *different service* had
foreclosed it. Touches the exchange lifecycle governed by
[ADR-063](./ADR-063-exchange-reversal-reconciliation.md) and
[ADR-067](./ADR-067-wedged-exchange-operator-unwind.md), and neither changes.

## Context

ADR-032 decided that provider semantics live behind payments' PSP port. Payments implements that
faithfully: `AuthorizeRequest.PaymentToken` is documented as an opaque provider reference ("for the
fake PSP it is one of the fakepsp tokens; for Stripe it is a PaymentMethod/PaymentIntent reference"),
the fake wraps an unrecognised token in the **port-level** `psp.ErrInvalidToken`, and the charge
handler answers a provider-neutral `400 {"error": "invalid payment token"}` — with a comment saying
the wording is deliberate so a Stripe adapter can map "no such payment method" onto it. Payments
builds a real Stripe adapter when a test key is configured. (This paragraph describes the behaviour of
2026-08-30. The amendments of TKT-661 and TKT-687 below give the current answers.)

Two things in **commerce** made that unreachable.

**1. Public checkout judged the token itself.** `POST /reservations/{id}/checkout` called
`fakepsp.ValidToken`, importing `shared/go/fakepsp` — the local simulator's package — and refusing
anything outside its four values (`fake-ok`, `fake-decline`, `fake-timeout`, `fake-auth-hold`) with
its own `400 "invalid checkout"`. No Stripe PaymentMethod reference could survive it. Notably this
made commerce **stricter than commerce's own published contract**, which declares
`payment_token: {type: string, minLength: 1}` and no vocabulary at all.

**2. Exchange upgrades charged a literal.** `settleExchangeDelta`'s `delta > 0` arm submitted
`"payment_token": "fake-ok"`. The consequence is worth stating plainly rather than as a coupling
problem: **no buyer payment instrument was collected for an upgrade anywhere in the flow.** The
charge "succeeded" because the simulator accepts what it is handed. Against a real provider the
literal is not a token, so upgrades would have silently stopped charging anyone the moment one was
configured — and unlike the mail fake's equivalent gap, which is loudly logged and ADR-recorded,
this one was written down nowhere.

Both are one decision applied at two call sites. The checkout half also answers the question the
upgrade half raises: if the token is opaque and buyer-supplied, where does an upgrade's instrument
come from?

## Possible Solutions

- **Option 1 — Leave it; treat the fake vocabulary as the system's token vocabulary.**
    - Pros: no work; every existing test and smoke flow untouched.
    - Cons: ADR-032 is decided and this contradicts it. The failure is silent and arrives at the
      worst moment — the day a real key is configured, checkout refuses every real token and upgrades
      charge nobody. Neither failure is visible before then.
- **Option 2 — Commerce validates "real" tokens too (a prefix or shape rule).**
    - Pros: keeps a local guard; superficially provider-aware.
    - Cons: provider semantics under a different name. Every provider spells its references
      differently and they change; commerce would encode a second, drifting copy of a rule payments
      already owns. It also re-breaks the same boundary it is meant to fix.
- **Option 3 (chosen) — Commerce forwards the token opaquely; an upgrade carries its own
  instrument, and is refused without one.**
    - Pros: restores ADR-032's boundary exactly. Payments already refuses unknown tokens in
      provider-neutral terms, so the judge exists and simply stops being pre-empted. The upgrade gap
      becomes visible and refused instead of silently uncharged.
    - Cons: an upgrade now needs a caller to supply an instrument, and no UI collects one — so in
      practice upgrades are refused until a product slice builds that. The refusal is the honest form
      of a gap that already existed.

## Decision

**Commerce treats `payment_token` as opaque.** Checkout validates only that one is present and
non-empty — presence is not a provider question — and forwards it verbatim. Payments alone decides
whether a provider will accept it. No `shared/go/fakepsp` import remains anywhere in commerce, and no
payment-token literal remains in its production code.

**An exchange upgrade carries its own instrument.** `ExchangeCreate` gains an optional
`payment_token`, required in exactly one case: a positive delta, the only exchange shape where the
buyer owes money. Absent it, the upgrade is **refused** with `409` and
`ErrUpgradeNeedsInstrument` — never charged against a token commerce invented.

Three details of that refusal are load-bearing:

- **It is mapped by error type, not by position.** `settleExchangeDelta`'s failures otherwise answer
  `502 "exchange settlement unresolved"`, which is correct for transient provider trouble and wrong
  here: a permanent refusal answered as "unresolved" invites a retry loop against something that can
  never succeed. Equally, answering every settlement failure `409` would hide a real outage behind a
  permanent-refusal signal.
- **It happens BEFORE anything durable exists** — as soon as the target price resolves and the delta
  is known, ahead of the target hold, the exchange bind, the basis and `settling_at`. The settlement
  arm refuses too, and that copy is the backstop rather than the primary. An earlier draft of this
  ADR had it the other way round, arguing that refusing early would make ADR-067's charged-then-wedged
  state unreachable; that argument was wrong twice over. A request carrying a token still traverses
  the whole settlement path, so the state stays reachable — and refusing only at settlement meant the
  hold was taken and finalized, the row bound and the source order blocked from another exchange or
  refund, inside ADR-067's own grace window, by a request that was always going to be refused. A
  refusal that wedges the thing it refuses is not a refusal.
- **The token travels as a per-request argument, never on the exchange row.** A resume re-supplies it
  exactly as the original request did. Persisting a payment instrument beside an exchange would be
  storing a credential, which is a different decision with a different adversary.

Downgrades and equal exchanges are untouched: a downgrade refunds against the **original** charge by
its idempotency key and needs no new instrument, and an equal exchange moves no money.

## Consequences

- **Positive:**
    - ADR-032's provider neutrality is reachable again. A Stripe PaymentMethod reference now survives
      checkout, and the refusal a bad token gets is payments' provider-neutral one.
    - Commerce no longer contradicts its own contract, which always declared the token opaque.
    - The upgrade gap is visible. An upgrade that cannot be charged is refused, not settled against
      money that never moved.
    - `shared/go/fakepsp` is once again a payments-only detail.
- **Negative:**
    - **Exchange upgrades are refused in practice**, because nothing collects a buyer instrument for
      one. This ADR does not close that gap; it stops the gap from being silent. Collecting an
      instrument is a product slice and needs its own ticket.
    - **An invalid token spends the reservation.** It fails later — in payments, after commerce has
      claimed the order and finalized the hold — and by then the order's request fingerprint includes
      the token, so a retry carrying a corrected one is a different fingerprint and is refused as a
      conflict. After a 200 release, the capacity returns, and the buyer starts a clean checkout. Before this ticket a caller could retry the same reservation with a different token
      and succeed; that was only possible because commerce refused the token itself before claiming
      anything, and against a real provider it could never have held. The gateway smoke suite
      asserted the old behaviour and now asserts the new one.
    - **The order carries no terminal outcome for this case, deliberately.** (Since TKT-661 this is true
      only for a refusal without the code, and only a Payments build from before TKT-687 sends that one: see the
      amendments below.) Every value
      `terminal_outcome` admits would be false: `declined` and `timeout` are provider answers and no
      provider saw the token, while `not_attempted` means payments bound no charge — payments binds
      the operation *before* it validates. Recording `declined` would also make the idempotent replay
      answer 402 to a request that first answered 400, and would tell every consumer of that status
      that a payment was refused by a provider that never received one. On a real stack, after the
      release answered 200, a same-key replay fails the Inventory `finalize` and answers
      `409 "hold expired"` (TKT-651). **This is a gap, not a resolution:** an invalid instrument has no
      status of its own, so an operator reading the order sees `created` with a released hold. Giving
      it one is a migration plus a contract change and belongs to its own ticket. (TKT-661 is that
      ticket. An order whose refusal Payments did not record shows `payment_unknown` and keeps its hold. With
      a Payments build from before TKT-687 it can show `created` with a released hold.)
    - **The coded 400 is gated on a 200 Inventory release (TKT-651).** (Since TKT-661 this describes a
      refusal without the code, which only a Payments build from before TKT-687 sends. For a recorded refusal,
      see the amendments below.) `POST /orders` and
      `POST /partners/orders` share this arm. Commerce writes
      `400 {"error":"invalid payment token","code":"invalid_payment_token"}` only after the
      Inventory release returns HTTP 200 with no error. If the release fails with a transport error,
      a truncated body, or any status other than 200, Commerce answers
      `202 {"order_id":..., "status":"release_pending"}`, like the 402/408 arm. The storefront can
      therefore retire its reserve key on the coded 400 (ADR-024) with no risk that a live claim
      remains. A same-key replay inside the Payments operation lease (30 s) answers
      `409 payment_in_progress` and does not release. After the lease lapses, a replay reaches
      Payments again, gets the token refusal, and Commerce re-drives the release. Without a replay,
      the `finalizing` claim stays until recovery parks the order and an operator acts.
    - **Pre-existing residuals (not closed by TKT-651).** TKT-661 closed the first one for the refusal of
      a first attempt. TKT-687 closed the second one for the exact answer that ADR-032 defines.
      - *Unresolved payments operation and recovery parking:* Payments binds an operation before
        it validates the token. When it does not record the refusal, the operation has no result, and
        the fake PSP answers `Unknown` on `Status`. Commerce does not finish the order, so the
        recovery runner claims the order, retries `Unknown` until it exhausts its attempt budget, and
        parks the row.
      - *Stripe adapter mapping gap (closed by TKT-687):* the Stripe adapter maps "no such payment method" to
        `ErrInvalidToken`. An `invalid_request_error` that misses one of the predicates of ADR-032 stays
        `Unknown`, for example for a method that was used before or belongs to another customer. Payments
        then answers 500, and Commerce answers `202 payment_unknown`.

## What this does NOT decide

Stated explicitly, because a reader could otherwise take "upgrades are handled" from the above:

- **Buyer instrument collection for exchanges.** No UI, API surface or stored-instrument mechanism is
  introduced. Until one exists, every upgrade is refused.
- **Real-PSP upgrade charging end to end.** Never exercised; the fake remains the offline provider
  and only the *judge* moved.
- **Compensation for exchanges charged against the old literal.** Rows settled before this change
  moved real money in the fake's terms only; if a deployment carries such rows, ADR-067 governs
  operator handling and this ADR adds nothing.
- **Payments' behaviour on an invalid token.** It already answers 400 and binds an operation; that
  operation's terminal state is payments' question, not commerce's, and is out of scope here. TKT-661
  answered the question, and since TKT-687 a refused token gets a 400 only when it is recorded: see the
  amendments below.

Per [ADR-021](./ADR-021-ticket-lifecycle-trail-integrity.md)'s discipline: nothing here is a
tamper-evidence claim. This is a boundary and a refusal, both enforced by ordinary code that a writer
with database or deployment access can change.

## Amendment (2026-10-04, TKT-285) — a zero-total checkout still requires a token and does not forward it

Commerce forwards `payment_token` to payments **only when a charge is made**. A checkout whose
persisted gross total is zero calls no charge (ADR-011, TKT-285 amendment), so the token goes nowhere.

The token is still **required** on both checkout surfaces (public and partner), because both contracts
declare `minLength: 1`, and the token is part of the request fingerprint that makes a replay
idempotent. Making it optional for a free order is a public and partner contract change that this
ticket does not need, so it is left for a separate change. The storefront keeps sending a token for a
free order.

## Amendment (2026-12-22, TKT-661) — a refused first attempt is a recorded result, and only a capture completes a charge

**Payments records a refusal only when it proves the result of the operation.** A refusal proves that its own
attempt had no side effect. It says nothing about an earlier attempt. So Payments resolves the operation as
`invalid_instrument` only when the operation has no result, no provider state and no second attempt. The lease shows
the last one: at the bind it ends exactly 30 seconds after `occurred_at`. Each later charge attempt moves it later, and
a status call moves this first value one microsecond earlier (TKT-687, [ADR-032](./ADR-032-stripe-behind-the-psp-port.md)). The status
and one `payment.invalid_instrument` fact, with the attempted amount, are one transaction. Then:

- The first answer and each replay are the same coded 400, and a replay does not call the provider.
- `GET /internal/operations` and `GET /internal/psp/status` answer `invalid_instrument` from the record.
- When the three conditions do not hold, Payments writes nothing and answers 500 (TKT-687). Before TKT-687 it
  answered a 400 without a code.
- When the write fails, Payments answers 500. That is an ambiguous answer, not a refusal.

**A 400 has two forms, and Commerce reads the body to tell them apart.** Since TKT-687, Payments sends only the first
one for a refused token. The second one comes from a Payments build from before TKT-687, or is another invalid request.

| Body of the 400 | What it proves | What Commerce does |
|---|---|---|
| Exactly `{"error":"invalid payment token","code":"invalid_payment_token"}` | Payments resolved the operation as refused. No attempt under this key had a side effect. | Records `invalid_instrument`, releases, journals `order.failed` and finishes the order ([ADR-016](./ADR-016-checkout-recovery-state-machine.md), TKT-661 amendment). |
| Any other body | This attempt was refused. An earlier attempt can have an unknown result. | Releases the hold. The order and the reservation keep their state, and recovery treats the operation as before. |

**A 409 has two forms too (TKT-703).** Exactly
`{"error":"charge window expired; manual reconciliation required","code":"charge_window_expired"}` means that Payments can
no longer send this charge: the provider can have forgotten its key, and a new create could take the money twice
([ADR-032](./ADR-032-stripe-behind-the-psp-port.md)). It is not a result, and an earlier attempt can have moved money, so
nothing is released or settled. Checkout marks the payment unknown and answers 409 `order awaiting payment reconciliation`.
An exchange upgrade answers 409 `exchange charge can no longer be sent; manual reconciliation required`, stays unsettled and
keeps its basis. Any other 409 keeps its answer: checkout says that the payment is in progress and advises a repeat. An
upgrade reads the evidence of the key. A recorded refusal starts the next attempt, after Access says that the source is not
admitted ([ADR-039](./ADR-039-exchange-settles-the-difference.md) §3d). Any other evidence answers 502. One request does this
one time: a second such 409 answers 502 without another read, and a repeat of the request reads the evidence again.

The buyer gets 202 `release_pending` after a failed release in both cases of a 400. After a 200 release, a 400 without the
code gives the coded 400 at once. A recorded refusal gives it after Payments acknowledged `order.failed` and the
terminal write committed. If one of these two fails, the answer is 503 or the durable state of the order. A replay
always answers from that state: the table is in ADR-016. So a buyer can also get the coded 400 when recovery finished
the order, and recovery can prove the claim absent without a 200.

**The gap is closed for the refusal of a first attempt.** The order ends without an operator, unless recovery has to
park it. An operation with no result still ends in a parked order, so the residual above stays for each refusal that
Payments does not record. Since TKT-687, the fake PSP and the Stripe adapter both refuse a token in this form.

**Only a full charge result that says `captured` completes a charge.** A Payments build that does not know a
recorded status answers 200 with that status in the body. So a 200 is not proof of a payment. Checkout and the exchange
upgrade require one `ChargeResult` object: `status` is `captured`, `payment_id` is a UUID, `replay` is present, and
there is no other member than the optional `sequence`. Any other 200 is an ambiguous answer: checkout answers
202 `payment_unknown`, and the exchange stays unsettled.

**Deployment order.** Deploy the Commerce build of this amendment, and let the old Commerce process end, before a
Payments build that records refused tokens. During an overlap of two Payments builds, or after a Payments rollback,
an older Payments answers 200 for a refusal that a newer one recorded. An older Commerce takes that 200 as a payment.
The Payments runbook has [the table of the build pairs and the rollback rule](../runbooks/payments.md#deployment-and-rollback-with-refused-payment-tokens-tkt-661).
This order does not permit a change between a build with TKT-699 and one without it on
kept data: recreate the stack ([ADR-067](./ADR-067-wedged-exchange-operator-unwind.md) § 9).

These checks constrain an honest Payments that is older or has a defect. They prove nothing against a writer who holds the
Payments credential or the database (ADR-021).

## Amendment (2026-12-22, TKT-687) — a 400 for a refused token means a recorded refusal

**Payments answers a refused token with a 400 only when the refusal is the recorded result of the operation.** In every
other case it answers 500. It writes one warning with the organizer and the order, except after a resend by the
transport: ADR-032 does not read that answer as a refusal. A refusal that does not qualify leaves the operation as it is.
A write or commit error does not prove that: when only the answer of the commit was lost, the refusal is recorded. Read
the operation again before you conclude that it is not.
The rule is the same for the fake PSP and for Stripe. ADR-032 gives the one answer of Stripe that is a refused token.

This replaces the TKT-661 rule "write nothing and answer the 400 without a code". Commerce releases the hold on each
400. But an earlier attempt can have moved money: its answer was lost, its key expired at Stripe, or the Stripe account
changed. No clock and no retention value can prove that it did not, so the hold must stay.

| Case | Payments | Commerce and the hold |
|---|---|---|
| The first charge attempt is refused | Records it, coded 400 | Releases the hold and ends the order |
| A later attempt is refused, at any age | 500, no record | 202 `payment_unknown`, hold kept |
| A status call reached the provider step before the refusal | 500, no record | 202 `payment_unknown`, hold kept |
| Another attempt completed the operation during the call | 500; the next replay answers that result | 202 `payment_unknown`, hold kept |
| The transport sent the create again | 500, no record | 202 `payment_unknown`, hold kept |
| The write of the refusal fails | 500, one warning, and the result can be unknown | 202 `payment_unknown`, hold kept |

The cost: when nothing was charged, a hold can stay until an operator reconciles the parked order.

**An exchange upgrade ends in the same way as after a decline.** A recorded refusal ends its charge key, so the
exchange stays unsettled on each repeat, and `unwind-exchange` answers `indeterminate`. TKT-704 is the resolution.
**Resolved on 2026-12-28:** the caller gets a 402 and can send another token ([ADR-039](./ADR-039-exchange-settles-the-difference.md) §3d).

**Only one Payments process runs at a time, in a deployment and in a rollback.** An older process sends a status replay
without the mark of ADR-032, so its create could follow a recorded refusal. `compose up -d --wait payments` stops the old
container before it starts the new one. Do not scale Payments, and do not start a second copy by hand. A deployment with
an overlap would need the mark in every process before the mapping.

**With Stripe, a rollback of Payments alone has four more rules.**

- Stop Payments first, and start the target only when the Payments database has no session of a service. The refusal of
  a process that just stopped can still commit, and a target without the mark could read the operation before that and
  send the create after it.
- Do not start a build from before TKT-661 while a refused operation exists. It does not know `invalid_instrument`, so
  its status call sends the create again, after Commerce released the seats. A refused operation is a permanent record,
  so after the first one this rollback is not possible.
- Do not start a build without Payments migration 0008 while an open operation has a stored Stripe key (TKT-702). That
  build sends the raw key, so its create could make a second PaymentIntent for the same charge. Roll forward instead.
  [ADR-032](./ADR-032-stripe-behind-the-psp-port.md) has the reason.
- A build without the age limit of a charge (TKT-703) sends the create of an operation at any age, so a repeat of an old
  charge can take the money twice. While an open operation is older than 23 hours, Commerce stays stopped, because only
  Commerce sends charges. A deadline applies from the start: an operation that is still open reaches that age later.

The first three rules have no exception. The owner can accept the exposure of the fourth one, in writing. That
acceptance covers the age only, and never one of the first three.

The [Payments runbook](../runbooks/payments.md#stripe-refusals-tkt-687) has the procedure.

## References

- TKT-301 (architecture finding R1, code finding R9 of the 2026-08-28 review)
- [ADR-032](./ADR-032-stripe-behind-the-psp-port.md) — the port and the opaque-token rule this enforces; [each payment outcome, its readers and their tests](./ADR-032-stripe-behind-the-psp-port.md#payment-outcomes-and-their-readers-tkt-717)
- [ADR-039](./ADR-039-exchange-settles-the-difference.md) — exchange settlement, whose upgrade arm changes
- [ADR-063](./ADR-063-exchange-reversal-reconciliation.md), [ADR-067](./ADR-067-wedged-exchange-operator-unwind.md) — the exchange lifecycle, unchanged
- [ADR-048](./ADR-048-settlement-ledger.md) — why the delta charge still carries a settlement plan
