# ADR-032: Stripe behind a provider-agnostic PSP port

Date: 2026-07-22

## Status

Accepted

Completes the PSP-port, compensation and keyring surface deferred by ADR-016 §Decision 3/4/8
(TKT-56). ADR-016 fixed the recovery state machine and named the port's obligations; this ADR
fixes the port's *contract* and the Stripe-specific mappings behind it. It does not supersede
ADR-016 or ADR-011 — it satisfies preconditions they left open.

Amended by **TKT-168** (§Provider-neutral evidence reads): what a read-only evidence surface may and
may not publish, written down explicitly rather than left to be re-derived per endpoint.

Amended by **TKT-257** (§Provider-neutral evidence reads, the bounding paragraph): payments records
provider-confirmed amounts distinctly from requested ones and fails closed on a disagreement. This
lifts the bound TKT-168 wrote into this ADR — the one saying these fields must not be cited as proof
the *provider* moved that money.

Amended by **TKT-586** (§Provider-neutral evidence reads): the operation read names the owning order
on request.

Amended by **TKT-661** (§Decision, normalized outcomes): a refused payment token is a normalized outcome,
`invalid_instrument`.

Amended by **TKT-687** (§Amendment — a missing payment method, redirects and status calls): the Stripe
adapter reports one exact answer as a refused token and follows no redirect, and a status call counts as an
attempt.

Amended by **TKT-347** (§Refund rule 3, and §Amendment — a provider-failed refund is never
re-submitted): the platform never re-submits a refund that the provider marks `failed` or
`canceled`. This is the owner's decision D1 (2026-09-25).

Amended by **TKT-525** ([ADR-087](ADR-087-operator-outcomes-for-failed-post-purchase-refunds.md)):
post-purchase refunds get an operator route. `commerce record-refund-outcome … refunded_outside`
records an outside refund after a read-only Payments proof that the stamped provider refund failed.
`commerce record-refund-outcome … abandoned` records that nobody will refund the attempt: Commerce
first commits an exclusive reservation, Payments marks the leg after the same proof, and each service
releases only that refund's allowance. Neither form re-submits anything. Owner decision of 2026-10-12: after a recorded `abandoned` outcome, staff
can submit a new refund under a new key through the Back Office. The platform never re-submits
automatically, and no operator command re-submits.

## Context

TKT-43 shipped the checkout recovery state machine (ADR-016) against a **fake PSP** whose
authorize/capture/decline/timeout behaviour is an inline `switch` in the payments charge handler
(`services/payments/internal/api/server.go`). ADR-016 deferred everything that only makes sense
against a real processor, because "provider reference identity, status semantics, void-vs-refund
rules and the error taxonomy are all provider-specific, so an abstraction built over the fake PSP
would be rewritten on contact with a real one."

The processor was chosen on 2026-07-21: **Stripe, in test mode**, behind a provider-agnostic port,
with the fake PSP retained as a second implementation for the offline gate and local development.

The decision this ADR records is **the shape of the port contract** — the seam every provider
implements and that the money journal and recovery state machine are written against — plus the
concrete Stripe mappings. Constraints:

- **Money is integer minor units + ISO currency; floats are banned on money paths.**
- **The local gate (`make check`) must run offline and deterministically** — CI holds no Stripe
  key. The Stripe implementation is therefore tested against recorded response fixtures through an
  injected HTTP client, never live Stripe; live `sk_test_` verification is a manual, out-of-gate
  step.
- **The journal is the canonical money record** (ADR-011): HMAC-SHA256 canonical v1, per-organizer
  hash chain, sole-writer payments. Compensations are *appended facts*, never mutations (ADR-003 §1,
  ADR-016 §Decision 4).
- **Name the adversary** (ADR-021): the journal's integrity is honest-writer + rotation, not
  verify-without-sign-power. This ADR must not claim otherwise.

## Possible Solutions

- **Option 1 — Call Stripe directly from commerce recovery:**
    - Pros: fewer hops for the recovery runner.
    - Cons: commerce would hold PSP credentials and learn Stripe's status vocabulary; today commerce
      never persists the payment token and payments retains only a one-way fingerprint
      (`server.go:149`). This inverts the existing layering and spreads secrets.
- **Option 2 — A provider-agnostic port inside payments, exposed to commerce as provider-neutral
  `/internal` operations (chosen):**
    - Pros: payments stays the sole PSP + journal boundary; commerce receives only normalized states
      and replay metadata; the fake and Stripe implementations are swappable by config; the offline
      gate keeps working via the fake.
    - Cons: more endpoints; the port must be designed to hide Stripe semantics without erasing them
      (manual capture, PaymentIntent status, charge/refund identity still need explicit mappings).
- **Option 3 — Migrate journal signing to Ed25519 as part of this work:**
    - Pros: would give verify-without-sign-power.
    - Cons: `journal_entries.signature` is `bytea` fixed at 32 bytes (`0001_journal.sql`); Ed25519 is
      64 bytes → a schema + canonical-version migration, and a trust-model change ADR-011 reserves for
      a new canonical version. That is TKT-11's current-key-compromise territory, not this ticket's.

## Decision

**We adopt Option 2.** A single provider-agnostic `PSP` port
(`services/payments/internal/psp`) normalizes every provider into one vocabulary:

- **Operations:** `Authorize`, `Capture`, `Void`, `Refund`, `Status`.
- **Normalized outcomes:** `authorized`, `captured`, `declined`, `timeout` (a status-proven
  no-side-effect), and `unknown` (a transport failure whose side effect is genuinely undetermined).
  *Amended (TKT-114/S2):* two compensation outcomes added — `voided` (a successful void: the hold is
  released, nothing moved, terminal-no-side-effect) and `refunded` (a successful refund: money moved
  and came back — a real side effect, so **not** terminal-no-side-effect; recovery must never read a
  refund as "no side effect").
  *Amended (TKT-661):* `invalid_instrument` added — the provider does not accept the payment token, and
  Payments recorded that as the result of the operation (terminal-no-side-effect). No adapter returns it:
  `Authorize` reports `ErrInvalidToken`, and Payments records the outcome only when no earlier attempt can
  have had a side effect ([ADR-069](./ADR-069-opaque-payment-tokens-and-exchange-upgrade-instruments.md)).
  *Amended (TKT-687):* both adapters report `ErrInvalidToken`. The Stripe adapter does it only for the answer
  that §Amendment — a missing payment method, redirects and status calls defines.
  A `Result` additionally carries `Captured`, `Authorized`, `TerminalNoSideEffect` and an opaque
  `ProviderRef`. Recovery may release a claim on `TerminalNoSideEffect`; it must **never** release on
  `unknown` (ADR-016 §Decision 3).
- **Two implementations:** the **fake PSP** (deterministic, offline, no `ProviderRef`) and the
  **Stripe test-mode adapter** (real HTTP behind an injected client/base URL). Payments selects the
  adapter by config: a configured test-mode `STRIPE_SECRET_KEY` selects Stripe, otherwise the fake —
  so the gate runs offline by default and a live-mode key is rejected at startup.
- **The port never touches the journal.** The payments handler derives the journal fact type, the
  operation status and the HTTP code from the normalized `Result`; the journal and its keyring remain
  the store's concern. This keeps the port provider-agnostic and the money journal provider-blind.

**Provider reference identity lives on the operation, not in the journal.** Stripe `pi_…`/`ch_…`/
`re_…` values, captured-vs-authorized amounts and the durable original request are stored by extending
`payment_operations` (and a `payment_compensations` child table keyed by source operation + kind);
the journal payload stays restricted to `order_id` (`store.go` payload guard). Provider IDs are
mutable operational evidence, not canonical business facts.

#### Provider-neutral evidence reads (amended, TKT-168)

**A read-only evidence surface MAY publish normalized money evidence payments already holds:** for
a captured operation, the **captured amount in integer minor units and its ISO currency**; for a
post-purchase refund leg, its **completion state, amount in integer minor units, and ISO currency**.
These are provider-neutral because they describe *the movement as payments recorded it* — how much
money it moved, in which currency, and whether the leg settled — and not the processor, the
instrument, or the provider object that carried it. (What that record is and is not evidence OF is
bounded below; read that paragraph before citing these fields.)

**The boundary MUST NOT publish** provider payment, charge or refund references (`pi_`/`ch_`/`re_`);
provider-specific state strings; **provider idempotency keys** (a leg's derived key is what makes it
replayable at the provider); payment-method references; credentials; or any secret material.
Application-owned lookup keys — an operation's idempotency key, a leg's refund key — are *request
identity*, not provider identity, and may be supplied as query parameters. Handlers assemble these
responses **field by field and never marshal the store row**, so publishing a new field is a
deliberate act rather than a consequence of adding a column.

**The order id of an operation is application identity, not provider identity (TKT-586).** Commerce
chose it and sent it with the charge. `GET /internal/operations` publishes it as `order_id` when the
request has `include_order_id=true`, and omits it when the row has no stored owner. Without the
parameter the answer has the same members as before, because an older Commerce refuses an unknown
member.

**This is not a new boundary; it is the existing one written down.** `PSPStatus`
(`/internal/psp/status`) has published `authorized_amount`, `captured_amount` and `currency` since
TKT-114/S2 under exactly this rule, and `PSPPartialRefundResult` returns a leg's `amount` and
`currency`. What TKT-168 adds is the same evidence on the **pure** reads. The distinction matters
and is the reason the existing surface was not simply reused: `/internal/psp/status` **resolves**
— for an unresolved operation it calls the provider (retrieve, or same-key replay) and can answer
502 or 409. `GET /internal/operations` and `GET /internal/refund-legs` answer from stored state
alone. A caller that must not cause provider traffic — a test, a reconciliation sweep — could
therefore prove *that* a charge ran but never *what it moved*, and had no read at all for a refund
leg, so a refund call replaced by a successful no-op was indistinguishable from one that moved
money.

**Bounded precisely: payments now records BOTH what it asked for and what the provider says it
moved, and refuses to settle when they disagree.** Say which you mean, the way ADR-021 insists on
naming the adversary before writing "tamper-evident". The two are separate fields with separate
meanings, and conflating them is the defect TKT-257 closed:

- **`captured_amount` / a refund leg's `amount`** — *payments' durable record of the movement*: what
  it asked the provider to move. Unchanged in meaning, and unchanged in its readers. This is what
  catches a **caller-side** defect — a wrong delta, a skipped call, a no-op'd refund.
- **`confirmed_captured_amount` / `confirmed_amount`** *(payments migration 0006)* — *the provider's
  own figure*, parsed from the response (`amount_received` on a PaymentIntent, `amount`/`currency` on
  a refund object) and compared against the request **before anything is written**. This is what
  catches a **provider-side** divergence.

**The comparison fails closed at all four money-moving write paths** — the charge handler, the
`/internal/psp/status` resolve path, a post-purchase refund leg, and the whole-refund compensation.
A disagreement writes no journal fact, no settlement and no completion; the operation or leg stays
bound and recoverable, never terminal, because a provider that moved the *wrong* amount still moved
money (ADR-016 §Dec3). Both predicates are checked — amount **and** currency — and **absence is not
agreement**: a provider that reports no figure has confirmed nothing, and settling on silence is the
same fail-open in a quieter form.

**The legacy-row rule.** A row written before migration 0006 has no provider confirmation and never
can. It answers **absent** — the evidence reads OMIT the field rather than falling back to the
recorded or requested figure. Promoting either would erase the distinction this amendment draws,
silently and permanently, and nothing downstream could afterwards tell a back-filled row from a
confirmed one. An absent key means *never confirmed*; it never means *confirmed zero*. (Zero is a
real value a provider can report — Stripe sends `amount_received: 0` on an uncaptured intent — which
is why the confirmation is nullable rather than defaulted.)

**Name the adversary.** This is **honest-provider detection**, not tamper-evidence. It catches a
processor that moves an amount other than the one requested, and a caller-side defect that asks for
the wrong one. It does **not** constrain a writer with access to the payments database, who can set
the confirmed column to whatever they like — that is the same bound ADR-021 draws, and it is
unchanged. What is now true, and was not before, is that these reads may be cited as evidence the
*provider* confirmed the movement, for any row that carries a confirmation.

**These are evidence reads, not ledger reads, and they change nothing about what is recorded.** They
bind no operation and no leg, call no provider, and append no fact. The journal payload stays
restricted to `order_id`; provider identity and payment-method data stay confined to payments-owned
rows. Money attribution — who was owed what — remains `GET /internal/orders/{orderId}/settlement`'s
job (ADR-048), which is a different question from how much the provider took.

**Compensation is journalled as facts.** Void appends `payment.voided`; refund appends
`payment.refunded` — appended entries reversing an authorize/capture, never mutations (ADR-016
§Decision 4). These fact types are added to the allowlist in Slice 1; nothing emits them until the
compensation slice.

**Journal key rotation uses a keyring over the existing HMAC-SHA256**, not Ed25519: sign with the
active key, verify against historical keys, validate at startup, and retire a key only when no
retained entry references it. This satisfies ADR-016 §Decision 8 (rotation) with zero schema change.
The integrity claim is bounded precisely: **modification and insertion by a database writer who does
not hold the HMAC keys are evident; a holder of any historical key can forge history under it, and
targeted rollback and current-key compromise remain out of scope (TKT-11).**

#### Keyring configuration, rotation and retirement (amended, Slice 4 / TKT-56)

The active key stays in the variables it has always used — `JOURNAL_KEY_ID` and
`JOURNAL_SIGNING_KEY` — and retired keys are carried by an optional `JOURNAL_HISTORICAL_KEYS`, a
comma-separated list of `kid=<secret>` where the secret is encoded with **`base64.RawStdEncoding`**
(unpadded standard alphabet; the same encoding the access lifecycle keyring uses). Unset historical
keys reproduce the single-key behaviour exactly, so no deployed configuration has to change. The
active key is always a member of its own ring. A key id is a bounded printable token; it needs no
namespace prefix, because — unlike the access lifecycle kid — it is **not** part of the canonical
form, so it cannot create canonical ambiguity. `,` and `=` are excluded because they delimit the
list.

The ring is validated at startup and a malformed one refuses to boot: missing active material, a
secret under 16 bytes, an unparseable or padded base64 value, a stray or doubled comma, a duplicate
key id, or **two key ids that resolve to the same HMAC key**. That last rule is not tidiness.

Note what "the same HMAC key" has to mean, because the obvious reading is wrong. HMAC does not sign
with the key as configured: RFC 2104 zero-pads a key shorter than the hash block size and replaces
one longer than it with its digest. So `"…abcdef"` and `"…abcdef\0"` are **byte-distinct
configuration that signs identically**, as is a 65-byte key and its SHA-256. Comparing raw bytes
would therefore miss precisely the aliases this rule exists to reject; the comparison is on the
*effective* (preprocessed) key. Because the key id is written unsigned
and is not inside the canonical form, two ids over one secret would let a database writer **holding
no secret at all** relabel an entry's key id between them with verification still passing. The
damage depends on which kind of alias it is, and the two are not equally bad. For ids over
*byte-distinct but unrelated* secrets the answer is **era misattribution** — corrupted retirement
accounting and a broken unknown-key contract — **not** content forgery, and it should not be
described as if it were. For ids that resolve to the **same effective HMAC key**, it is worse and
worth stating plainly: **the rotation never happened.** Retiring the alias does not make its era
unverifiable, and a compromised "retired" secret still forges entries that verify under the active
id. That is the reason this is enforced at construction rather than deferred to a
canonical-version change. Binding the key id into the
signature would be the stronger fix; that is a canonical-version change and stays outside this
slice.

**Rotation** promotes a new active key and moves the outgoing key into `JOURNAL_HISTORICAL_KEYS` in
the same deployment, before anything is signed under the new key. **Retirement:** a key may be
dropped only once no retained entry references it — including any backup or archive expected to stay
auditable. Removing a still-referenced key deliberately makes that era unverifiable, and
`verify-journal` fails naming the unknown key id.

Enforcement is by **detection, not prevention**, and the honest statement of where that detection
happens matters: startup validates the ring's *structure*, not the journal's *contents* — it does
not scan for referenced key ids, because that would put a full-table scan on every boot. So an
operator **can** start a service after dropping a still-referenced key. It surfaces at the next
`verify-journal` run **against that environment's own journal**, and nothing schedules that
automatically in a deployed environment. The gate proves the *mechanism* (a retired key makes
verification fail), never a real environment's retirement mistake — the gate's journal is signed
under its own keys.

Operator runbook: `docs/development.md` §Journal signing key rotation.

**Stripe mappings** (pinned so the adapter is not re-derived per reader):

- `Authorize`: confirm a PaymentIntent with **manual capture**, integer minor-unit amount, ISO
  currency (EUR-pinned for now, per ADR-011's immutable-EUR snapshot); retain the PaymentIntent
  reference and any resulting charge id as `ProviderRef`.
- `Capture`: capture that authorization under a stable, operation-derived idempotency key.
- `Void`: cancel an uncaptured authorization; append `payment.voided` only after the provider result
  is durable.
- `Refund`: refund the captured charge under a stable **compensation** idempotency key; the refund
  amount/currency come from the **durable stored operation**, never from a caller-supplied value
  — *amended on this clause only by [ADR-037](./ADR-037-post-purchase-refund-money-protocol.md) §3
  (TKT-156)*: the **post-purchase partial-refund leg** (`/internal/psp/partial-refund`) does take a
  caller-supplied amount, because only commerce knows that two of three tickets are being returned.
  It is admissible because payments validates that amount against the operation's own durable
  captured evidence under the operation row lock before any provider call, so a caller can only ever
  name a *subset* of money payments already knows moved. **This clause stands verbatim for the
  whole-refund compensation path described here**, which is recovery's and is unchanged;
  append `payment.refunded`. *Amended (TKT-116):* the refund path **resolves before it submits**.
  Idempotency alone does not survive the retention bound above: a refund Stripe settled whose
  response was lost leaves **no `re_` reference to retrieve**, so the recorded-ref dispatch cannot
  help, and past ~24h the same key submits a *second* refund that fails as already-fully-refunded —
  payments 502s forever while the buyer already has their money. So `Refund` first lists
  `GET /v1/refunds?payment_intent=…` and adopts its own refund if one is there.
  Three rules make that safe, and they are the reason this is a resolution and not a guess:
  1. **Identity is a stamp we wrote, not a shape we recognize.** Stripe does not echo the
     `Idempotency-Key` header on the refund object, so refund creation sets
     `metadata[compensation_key]` and resolution matches on it (corroborated by PaymentIntent,
     amount and currency). A refund without the stamp is somebody else's action — a dashboard
     refund — and adopting it would fabricate a payments-owned fact for money we did not move, the
     same rule this ADR already applies to an externally released hold.
  2. **Only a conclusive listing licenses a submit.** A transport failure, a provider error, a
     malformed page or unterminated pagination proves nothing about whether a refund exists, and
     submitting on that is how you refund twice. Fail closed: the compensation stays bound and
     recoverable (502), which is what the caller already does with an unresolved refund.
  3. **A matched refund whose status is `failed` or `canceled` does not license a resubmit.** The
     money did not come back, so re-submitting is a fresh money movement chosen by a heuristic.
     Payments reports this terminal refusal as `psp.ErrRefundFailed` and a declared 422 with its
     usable `re_` reference. On the recovery path, commerce parks the order on the first answer
     and keeps the reference in `recovery_last_error` for reconciliation. *Amended (TKT-589,
     2026-12-21):* a 422 above 64 KiB is the one exception
     ([ADR-090](./ADR-090-commerce-peer-calls-named-credential-direct-answer.md) §Limits).
     *Amended (TKT-347):*
     the platform **never** re-submits such a refund, automatically or by an operator command, on
     any of the three refund paths. An operator resolves it outside the platform. §Amendment — a
     provider-failed refund is never re-submitted (TKT-347) records the reason, what each path
     does today, the operator route and the limits. *Amended (TKT-525, ADR-087):* the same listing,
     match rule and status mapping also serve a read-only proof (`psp.RefundFailureProver`) that
     never submits; an operator command uses it to record an outside refund, not to re-submit.
     *Amended (TKT-525 S2, owner decision of 2026-10-12):* after a recorded `abandoned` outcome,
     staff can submit a new refund under a new key through the Back Office. The platform never
     re-submits automatically, and no operator command re-submits. The failed leg stays bound and
     carries an abandonment marker; dispatch refuses it with 409 before any provider call. A
     dispatch admitted before the marker committed can still POST once under the stored key, and
     its Refunded answer is never recorded (ADR-087 §13). *Amended (TKT-525, ADR-087 §13):* a POST
     that answers `succeeded` is not accepted from its body, which a same-key replay can return
     after the refund failed. The adapter re-reads that refund by its id, and the current refund
     decides the result and the confirmed money.
  Bound: refunds created before this amendment carry no stamp and therefore do not resolve. That is
  the pre-existing behaviour, not a regression — and not a fix.
- `Status`: retrieve the known provider object. If the process timed out **before** persisting the
  provider reference, replay the identical creation request under the **same** Stripe idempotency key
  and the persisted request body — not a freshly generated key. *Amended (TKT-114/S2 review):* this
  replay contract is bounded by **Stripe's idempotency-key retention (~24h)** — after expiry the same
  key creates a *new* PaymentIntent, so an operation without a persisted `pi_` must be resolved
  within that window; older unresolved operations are a manual-reconciliation case, and S3's
  recovery must treat the retention window as a hard deadline, not a retry budget. *Amended
  (TKT-115/S3):* the deadline is **enforced inside payments** — `/internal/psp/status` answers
  **409** for an expired ref-less unresolved operation (after the completed-compensation and
  resolved-operation short-circuits, which keep answering forever), so no caller can replay an
  expired key; `/internal/operations` exposes `occurred_at` and `status_replay_deadline_at` so
  commerce parks before ever calling. Retention is a property of the configured adapter (Stripe
  ~24h; the fake retains forever). A transport timeout is `unknown`;
  only a retrieved/replayed provider result proving no authorization or capture maps to
  `terminal_no_side_effect`.
- Unknown or future Stripe statuses **fail closed** as `unknown`/error — never silently interpreted
  as a decline.

**A distinct terminal-outcome vocabulary for "PSP status proved no side effect."** Commerce's
`terminal_outcome` today is `declined | timeout | not_attempted`. A Stripe-status-proven no-side-effect
resolution is none of these; recording it as `declined`/`timeout` would make the column lie to its
reader. The commerce compensation slice adds a distinct value (`no_side_effect`) to the
`terminal_outcome` CHECK, alongside adding `refunded` to `orders_status_check`.
*Amended (TKT-115/S3):* the boundary runs the other way too — a provider decline or timeout that
happens to **arrive via the status path** records its **exact** outcome (`declined`/`timeout`),
never `no_side_effect`: blurring them would stop the audit column distinguishing a decline from a
timeout, the exact distinction it exists to keep. `no_side_effect` is reserved for
released-without-a-provider-decision: a void, an external cancellation, or a replay proving the
charge was never created.

***Amended (TKT-115/S3) — the externally-released hold.*** A PaymentIntent canceled outside this
system (dashboard, authorization expiry) surfaces as a `voided` status with no compensation ever
driven by us. It resolves as `terminal_outcome='no_side_effect'` + inventory release +
`order.failed`; **no `payment.voided` fact is fabricated**. The journal stays consistent by
symmetry: on this path no money fact was ever appended for the payment (the operation is
unresolved; the charge handler journals only terminal outcomes), so there is no dangling
authorization entry needing a compensating fact — fact-less-ness on both sides. This is
honest-writer bookkeeping (ADR-021 discipline): our journal records **our actions**; provider-side
state discovered by a read is operational evidence on `payment_operations`, not a canonical money
fact. If the product ever needs canonical evidence of an external cancellation, that is a **new,
distinctly named** payments-owned fact with its own idempotency decision — never an overloaded
`payment.voided`.

## Consequences

- **Positive:**
    - Payments remains the single PSP + journal boundary; commerce never learns Stripe's dialect and
      never holds Stripe credentials.
    - The offline gate is preserved: the fake PSP is the default, and the Stripe adapter is tested
      against hand-written literal fixtures through an injected client.
    - The journal format and 32-byte signature are untouched; rotation is additive.
    - Compensation is audit-clean by construction (appended facts, DB trigger already forbids
      mutation).
- **Negative:**
    - More `/internal` endpoints and a durable operation/compensation schema to maintain.
    - Recorded Stripe fixtures prove we parse Stripe's *format*, not that Stripe still returns it — a
      real API change is invisible to the gate until a human re-verifies with a live key.
    - HMAC historical keys are effectively non-retirable while their journal era is retained — an
      operational burden, and removing one intentionally makes that era unverifiable.
    - Longer recovery call chains (status + capture + refund) exceed the current three-call bound, so
      `MaxCallsPerOrder` and `LeaseFor` (`services/commerce/internal/recovery/runner.go`) must grow
      together or a lease can lapse mid-external-action.

### Amendment — key-shape refusal at startup (TKT-253)

The provider-selection clause above says a configured test-mode `STRIPE_SECRET_KEY` selects Stripe
and anything unrecognised is refused. Until TKT-253 the `sk_test_` arm validated **nothing after the
prefix**: the literal `sk_test_`, or `sk_test_ `, constructed a real adapter pointed at
`api.stripe.com` and the service started cleanly, with the configuration error surfacing only when a
money-path request reached Stripe and failed.

Two refusals now guard that arm, and the value is read through `runtimecfg.OptionalCredential`
rather than a bare `os.Getenv`:

- the body after `sk_test_` is **empty**;
- the body after `sk_test_` **contains whitespace**, interior included.

Unchanged and still load-bearing: `""` and `fake` remain legal and select the offline fake, which is
how every local run and the whole gate work. `OptionalCredential` exists precisely because
`RequiredCredential` refuses an empty value and would therefore refuse every non-Stripe deployment;
it applies the transport hygiene (the secret becomes an `Authorization` header value via
`SetBasicAuth`) and deliberately applies **no length floor**.

**Name the adversary, and keep the claim small (ADR-021).** This is **not** validation of a Stripe
key. The service asserts nothing about Stripe's alphabet, length, checksum or future format — a
bound invented for a credential Stripe issues and we do not control could refuse a *working*
deployment, which is worse than the failure it prevents. What these refusals catch is a **typo or a
quoting mistake in a deploy config**. Nothing in this repository may describe `STRIPE_SECRET_KEY`
as validated.

**The residual, stated plainly** (TKT-253 ai-review, [high], accepted as a scope boundary rather
than a defect): `sk_test_x` satisfies the prefix and both body predicates, constructs a real adapter
and is sent to `api.stripe.com` on the first PSP operation — where the charge handler has already
bound a durable payment operation, so an authentication failure surfaces as an unresolved operation
rather than a refused deployment. That was true before these refusals and remains true after them;
this change strictly narrows what is accepted and closes none of it.

Closing it would require **authenticating the key against Stripe at startup**, which §Constraints
forbids: the gate must run offline and deterministically, CI holds no Stripe key, and live
verification is manual and out-of-gate. A startup call to Stripe would also make every deployment's
boot depend on Stripe's availability. If that trade is ever worth making it is a new decision with
its own ADR, not an amendment here.

Live `sk_test_` verification remains manual and out-of-gate, per §Constraints.

### Amendment — a provider-failed refund is never re-submitted (TKT-347)

**The decision (owner, D1, 2026-09-25).** When the provider marks a refund `failed` or `canceled`,
the platform does not re-submit it. No code path re-submits it automatically, and no operator
command re-submits it. The rule is the same for the three callers below. *Amended (TKT-525,
[ADR-087](ADR-087-operator-outcomes-for-failed-post-purchase-refunds.md), owner decision of
2026-10-12):* after a recorded `abandoned` outcome, staff can submit a new refund under a new key
through the Back Office. The platform never re-submits automatically, and no operator command
re-submits. TKT-144 made this state
legible: the adapter returns `psp.ErrRefundFailed` (a `*psp.RefundFailedError` that carries the
`re_` reference), and payments answers a declared 422 with code `provider_refund_failed` and the
`re_` reference (`services/payments/api/openapi.yaml`, schema `ProviderRefundFailed`). Only the
Stripe adapter produces this error; the fake PSP's `Refund` always answers `refunded`.

**Why.** A re-submission is, by construction, a new money movement for one obligation:

- On the whole-refund path, the `payment_compensations` PRIMARY KEY
  `(organizer_id, source_idempotency_key, kind)` makes every duplicate converge onto one provider
  key (`store.CompensationKey`). The request to `/internal/psp/refund` carries only `organizer_id`
  and `idempotency_key`, so a caller cannot name a second key. A re-submission needs a new key, and
  a new key is a new compensation.
- On the leg path (`payment_refund_legs`, ADR-037 §2), the provider key comes from
  `(organizer_id, source key, refund key)` (`store.RefundLegKey`), and the caller makes the refund
  key. A re-submission needs a new refund key, and a new refund key is a new leg and a new provider
  refund. *Amended (TKT-525 S2):* that is why a replacement after `abandoned` is a staff decision
  under a new key, never an automatic step: the new key is a new leg, and the platform does not
  choose it. The abandoned leg keeps its key and stays bound; only its marker releases its
  allowance.

On both paths the platform would choose, by a heuristic, to move money a second time for one
obligation. The platform does not have the evidence to make that choice. The cause of the failure
(for example a closed card or a disputed charge) is outside the platform, and the buyer can already
have received the money by a different route. "Never" is the smallest policy and the easiest to
reverse.

**ADR-003.** The failed attempt stays as it is. Payments appends `payment.refunded` only on a
`refunded` outcome, so no money fact exists for the failed attempt. Its `payment_compensations` row
or `payment_refund_legs` row stays bound, and the failed answer does not change it. If a later
decision allows a remedy, that remedy is a new fact with its own identity. It is never an update
to the failed attempt.

**What each caller does today** (verified at `1d29b4e2`):

1. **Recovery compensation (whole refund).** `HTTPClients.compensate`
   (`services/commerce/internal/recovery/clients.go`) decodes the 422 into a
   `ProviderRefundFailedError` only when the `re_` reference is usable. `resolveReconciliation`
   (`services/commerce/internal/recovery/runner.go`) then calls `ParkForReconciliation` with the
   reason `provider_refund_failed: provider refused the refund (re_…); manual reconciliation
   required`. `ParkForReconciliation` (`services/commerce/internal/store/recovery.go`) sets
   `status='reconciliation_required'` and `recovery_parked_at`, and writes the reason to
   `recovery_last_error`. The `re_` reference is kept there, in `orders.recovery_last_error`. In
   payments, the compensation row stays bound. Whether it also stores the `re_` reference depends
   on the history, because `compensate` (`services/payments/internal/api/psp.go`) records a
   provider reference only for `ErrRefundPending`:
   - A refund that is `failed` or `canceled` on its first answer leaves `provider_ref` empty.
   - A refund that answers `pending` first has its `re_` reference stored
     (`RecordCompensationProviderRef`). The next attempt does not call `psp.Refund`: `compensate`
     retrieves the stored reference with `psp.Status`, and the adapter's `Status` reads
     `GET /v1/refunds/{re_}` and maps it with `mapRefundStatus`. If the provider now reports
     `failed` or `canceled`, the result is `psp.ErrRefundFailed`, and `compensate` answers the same
     422. The stored reference stays: only `CompleteCompensation` writes `provider_ref` again, and
     the 422 returns before it. Each later attempt retrieves that same reference again.
2. **Post-purchase refunds (ADR-037).** Two entry points use `refunds.Service.Refund`
   (`services/commerce/internal/refunds/service.go`): the staff endpoint
   `POST /internal/orders/{id}/refunds` and the event-cancellation bulk runner (TKT-159).
   `refundPayment` changes the 422 into `refunds.ErrProviderRefundFailed` and drops the `re_`
   reference. The staff handler (`refundOrder`, `services/commerce/internal/api/refunds.go`)
   answers 422 with `provider_refund_failed`; commerce's `ProviderRefundFailed` schema
   (`services/commerce/api/openapi.yaml`) has no `provider_ref`. The bulk runner records a terminal
   `failed` outcome with code `refund_refused` on the first terminal answer (`refundFailureCode`,
   `services/commerce/internal/bulkrefund/runner.go`). `retryable` treats `unavailable` as worth
   another attempt and `refund_refused` as definite, so earlier `unavailable` answers can come
   before the terminal one and keep their attempts. `FinalizeCancellationOrder`
   (`services/commerce/internal/store/cancellation_refunds.go`) adds one more attempt for the
   `refund_refused` verdict. The `order_refunds` row stays `pending`, and
   the `payment_refund_legs` row stays `bound` with no `provider_ref`. No platform table keeps the
   `re_` reference for this caller. It exists only at the provider, where the next resolution pass
   finds it again by its `metadata[compensation_key]` stamp.
3. **Exchange downgrades.** `settleExchangeDelta` (`services/commerce/internal/api/exchanges.go`)
   calls `/internal/psp/partial-refund` with the refund key `exchange-refund:<exchange id>`.
   `providerRefundFailure` changes the 422 into `refunds.ErrProviderRefundFailed`, with the `re_`
   reference in the error text. `completeExchangeFromBasis` answers 422 with
   `provider_refund_failed` and does not include the reference. The `order_exchanges` row keeps its
   basis and stays unsettled (`settled_at IS NULL`). The settling marker that `MarkExchangeSettling`
   wrote before the provider call stays (that write is best-effort). The leg stays `bound`. As for
   caller 2, no platform table keeps the `re_` reference.

**A retry with the same key converges. It does not re-submit.** Each existing retry uses the same
key again. A recovery re-drive after `unpark-order` sends the same operation key, and payments
resumes the same bound compensation with its stored provider key (`BindCompensation` loads the
existing row). A staff refund sent again with the same `Idempotency-Key` gets the same refund id
(`store.RefundID`), so the same refund key. The bulk runner's key does not contain the run
(`store.CancellationRefundKey`, `cancel:<slot>:<order>`). An exchange sent again with the same
`Idempotency-Key` gets the same exchange id (`store.ExchangeID`), and the refund key comes from that
id. The provider call then takes one of two routes:

- **No stored reference** (every leg, and a whole refund whose first answer was not `pending`):
  the Stripe adapter lists the refunds first. When the listing contains the stamped `failed`
  refund, the adapter matches it and returns `psp.ErrRefundFailed` without a POST (rule 3,
  `resolveRefund`). That Stripe keeps a failed refund in the listing is Stripe's behaviour; the
  recorded fixtures assume it, and the gate cannot prove it (§Consequences). The leg path never
  stores a reference on a bound leg (`pspPartialRefund`,
  `services/payments/internal/api/partial_refund.go`).
- **Stored reference** (a whole refund that answered `pending` first, caller 1 above): there is no
  listing and no POST. `compensate` retrieves the stored `re_` with `psp.Status`, and a `failed` or
  `canceled` refund gives `psp.ErrRefundFailed` again.

**Existing constraints limit a new key. No check is specific to this case.** A staff refund under
a *new* `Idempotency-Key` is a new refund. ADR-037 §4 counts bound attempts against both ceilings:
`BindOrderRefund` sums `order_refunds.quantity` with no status filter, and `BindRefundLeg` sums
`payment_refund_legs.amount` with no status filter. So the failed refund keeps its quantity and its
amount reserved. The verified guarantee is about quantity: the cumulative bound refund quantity of
an order cannot exceed its sold quantity, and the cumulative bound leg amount cannot exceed the
captured amount. `order_refunds` records a quantity and no ticket identities. Access chooses the
ticket identities only when the reversal runs (`RefundOrderTickets`,
`services/access/internal/store/refunds.go`), and `refunds.Service.Refund` drives the reversal only
after the money leg completes. So this ADR makes no claim about which tickets a new refund takes.
The orders of the other two callers cannot get a staff refund at all. A
`reconciliation_required` order is not `completed`, so `BindOrderRefund` refuses it, and
`BindRefundLeg` refuses every leg while a whole-refund compensation exists (`ErrWholeRefundBound`).
An order with an exchange row cannot be refunded (`BindOrderRefund` counts `order_exchanges`), and
it cannot get a second exchange under a new key (unique index `order_exchanges_one_per_source`).

**The operator route.** An operator resolves the money with the PSP or with the buyer, outside the
platform. For a staff or bulk post-purchase refund, follow
[the checks before an outside transfer](../runbooks/order-recovery.md#before-an-outside-transfer).
Then the operator uses the existing surfaces. This is what each one does to such an order:

- **Recovery.** `commerce list-parked` shows the order with `status=reconciliation_required` and
  `last_error=provider_refund_failed: … (re_…)`. It is read-only. `commerce unpark-order <order-id>
  <reason>` (`UnparkOrder`, `services/commerce/internal/store/recovery.go`) writes an
  `order_recovery_unparks` row with the reason and the state before the unpark. It clears
  `recovery_parked_at`, sets `recovery_attempts` to 0, keeps `recovery_last_error`, and does not
  change `status`. The runner then claims the order, calls the refund again with the same key, gets
  the same terminal answer, and parks the order again with the same reason in one pass. A refund
  that the operator makes in the provider dashboard does not change this result. With no stored
  reference, that refund has no `compensation_key` stamp, so resolution ignores it (rule 1) and
  still matches the failed one. With a stored reference, the re-drive does not list refunds at all:
  it retrieves the failed refund by its reference.
- **Exchange downgrade.** `commerce list-wedged-exchanges` shows the exchange (it selects
  `settled_at IS NULL`) with `money="possible: downgrade, …"`, and with `settling="YES since …"` if
  the marker was written. `commerce unwind-exchange` refuses and changes nothing. Payments holds a
  bound leg for `exchange-refund:<id>` that is not completed, `LookupRefundLeg`
  (`services/commerce/internal/exchangeunwind/client.go`) reports it as `Indeterminate`, and the
  unwind returns `ErrMoneyIndeterminate`.
- **Post-purchase refund.** The staff order read (`GET /internal/orders/{id}`) shows the refund
  row with `status=pending`. The bulk cancellation report (`GET /internal/cancellation-refunds/{id}`)
  shows the order with the failure code `refund_refused`. *Amended (TKT-525, ADR-087):* when the
  buyer received the full amount outside the platform, `commerce record-refund-outcome <organizer-id>
  <refund-id> refunded_outside <operator> <external-ref> <reason>` asks Payments for a read-only
  proof that the stamped provider refund failed, appends an append-only `refund_outcomes` row, and
  completes the refund with that outcome as its evidence. Both allowances stay consumed, no money
  fact is written, and the reversal reconciler voids the tickets and then returns the capacity.
  When nobody will refund the attempt, `commerce record-refund-outcome <organizer-id> <refund-id>
  abandoned <operator> <reason>` reserves the disposition in Commerce, has Payments prove the failure
  and mark the leg, then appends an `abandoned` outcome. The refund stays pending, and each service
  releases only its allowance. A later bulk run gets no fresh bind on that order; staff own any
  further refund.

**The limit, stated plainly.** *Amended (TKT-525):* for staff and bulk post-purchase refunds,
`record-refund-outcome … refunded_outside` now records "refunded outside the platform", and
`record-refund-outcome … abandoned` records that nobody will refund the attempt (ADR-087).
The paragraph below still describes recovery and exchange downgrades (TKT-532, TKT-533), and the
case where no proof is possible (a leg whose provider refund has no stamp).
No existing surface can record "refunded outside the platform".
`unpark-order` records a reason, and the order parks again: it does not close the order. No command
marks an `order_refunds` row, a `payment_refund_legs` row or an exchange as resolved by an operator.
So the failed attempt stays bound with no end. On the leg path it also keeps its allowance reserved
against both ceilings. ADR-037 §4 accepted that cost for an attempt that "may still settle"; a
failed attempt will not settle. This amendment adds no command. Two later changes are possible, and
each one is additive and needs its own ADR decision: a surface that records an outcome reached
outside the platform, and an operator-triggered re-submit. Neither one changes a path that exists
today.

**What the tests pin, and what they do not.**

- `TestStripeRefundResolutionFailsClosedOnAFailedRefund`
  (`services/payments/internal/psp/stripe_test.go`): a listing that holds a stamped `failed` refund
  gives `psp: refund failed` with the `re_` reference, exactly one GET, and no POST.
  `TestStripeRefundPostSurfacesFailedAndCanceledAsTerminal` pins that a POST answered `failed` or
  `canceled` gives `psp.ErrRefundFailed` after exactly one POST. `TestStripeStatusResolvesRefundRef`
  pins that `Status` on a `canceled` refund reference gives the typed `psp.ErrRefundFailed`. These
  are adapter tests, so they hold for each caller that reaches `Refund` or `Status` with the same
  key or reference.
- Recovery: `TestRunnerReparksAnUnparkedTerminalRefundInOnePass`
  (`services/commerce/internal/store/recovery_runner_smoke_test.go`) pins that a re-drive after an
  unpark calls payments one more time with the same operation key, parks again, and makes no call
  while parked. `TestTerminalRefundParksOnFirstAnswer`
  (`services/commerce/internal/recovery/runner_test.go`) pins one refund call and one park.
- Post-purchase: `TestRefundOrderProviderTerminalFailureAnswers422AndStaysPending` pins the 422 and
  the `pending` row for one request. `TestProviderTerminalRefundIsImmediateCancellationFailure` pins
  that, in the bulk runner, a terminal first answer ends the order at once with one attempt counted.
- Exchange: `TestDowngradeProviderTerminalRefundIsReported` pins one refund submission per request
  and an unsettled exchange.
- Payments: `TestWholeRefundTerminalFailureIsDeclared422` and
  `TestPartialRefundTerminalFailureIsDeclared422` pin the 422 and a row that stays bound.

*Amended (TKT-525):* the first two gaps below are closed.
`TestStaffRefundRepeatAfterTerminal422ReusesTheOriginalKeys` and
`TestDowngradeRepeatAfterTerminal422ReusesTheOriginalKeys` (`services/commerce/internal/api/`) send
the original request again after the 422 and assert both charge and refund keys at payments.
`TestPartialRefundRepeatAfterTerminal422ReusesTheStoredProviderKey`
(`services/payments/internal/api/partial_refund_smoke_test.go`) asserts two adapter calls under the
one leg's stored provider key and no journal entry.

**Gaps.** For the post-purchase and exchange callers, no test sends the request again after a
failed refund and asserts that the same refund key reaches payments. The key derivation in the code
holds that property, and no test pins it for this case. No payments test sends a second call after
the 422 and asserts that the adapter receives the same stored provider key. No payments handler
test drives the `pending`-then-`failed` path of a whole refund (a stored reference that a later
`Status` call finds failed); the adapter test above covers only the retrieve. The recovery caller is
the only one with a connected test that repeats the call after a failed refund.

### Amendment — a missing payment method, redirects and status calls (TKT-687)

**One exact answer is a refused token.** `Authorize` returns `ErrInvalidToken` only when the answer to its
create-intent request satisfies all seven predicates. The result is `unknown` with this error, and there is no
capture. The error text is fixed, because Stripe's message names the token.

| Predicate | What a miss can mean |
|---|---|
| The create was sent once: the HTTP transport did not rewind its body | The first send can have made an intent. |
| The error envelope decodes without an error | The decoder keeps the members that it read before the error, so matching values can come from an envelope that it rejected. |
| HTTP status 400 | Another status has another meaning in Stripe's reference, for example 409 for a conflict with another request. |
| `error.type` is `invalid_request_error` | Another class of problem. |
| `error.code` is `resource_missing` | Another problem with the parameter. |
| `error.param` is `payment_method` | Another object is missing. |
| `error.payment_intent` is absent or null | An intent exists. |

Each other answer keeps the mapping from before: `card_error` is a decline, and everything else is `unknown`. The
decline reads only that type, not the HTTP status or a decoding error, so the predicates above do not protect it. Without
that type, these stay `unknown`: 401, 403, 409, 429 and 5xx, a body that is lost, cut, too large or not JSON, and the
other token problems (a method that was used before, is detached, belongs to another customer or has the wrong mode).
Only the seven members decide. When one of these problems gives the same seven, it is refused too.

Only `Authorize` maps the answer. A status replay, a void and a refund listing that get the same envelope stay
`unknown`, because an earlier create can have worked.

**The limits of the mapping.** Nothing here was executed against Stripe.

- Stripe's reference does not confirm HTTP 400 for this code. If the status is another one, the mapping never
  matches, and the order parks as before.
- The mapping believes Stripe: the answer is true, each member name is canonical and occurs once, and the account
  is the one that got the request. A key for a wrong account gives the same answer as a missing method. On a first
  charge attempt no money moved in that case.

**No request follows a redirect, and no 3xx is an answer.** This is one rule for every call of the adapter. The
client is a copy of the caller's client that stops at the first response, and `do` refuses each status from 300 to
399 before it reads the body. The second check is necessary: the Go client returns a 3xx without a `Location` to
its caller, and that body could hold a `card_error`. The result is `unknown`, or an inconclusive proof for
`ProveRefundFailure`. The error does not name the target. There is one exception: the Go client quotes a `Location`
that it cannot parse. Payments writes no provider error to a log or to an answer.

**The transport can resend a create.** The create has an `Idempotency-Key`, so the Go transport sends it again when
a reused connection fails before the first response byte. That resend stays: without it, a connection that Stripe
closed while it was idle would turn a good payment into an unknown one. The adapter sees the rewind of the body and
then does not map the answer. The rewind can also occur when no byte left the process, so a real refusal can stay
`unknown`.

**A status call is an attempt.** Without a provider reference, `Status` sends the create again. So
`GET /internal/psp/status` first marks an unresolved operation: `MarkStatusAttempt` moves the first lease one
microsecond earlier, once. `RefuseOperation` requires the first lease value, so it records no refusal after that.

- The mark never delays a charge, because it does not make a lease longer.
- The mark and the refusal take the same row lock. When the refusal is first, the mark matches no row, and the
  endpoint answers from the records: a completed refund or void first, then the operation. The provider gets no
  call.
- A mark that fails, and a status that this build does not know, answer 500, and the provider gets no call.
- The replay deadline is checked after the mark, because the mark can wait for the lock. A call that waited past
  the deadline answers 409 and sends nothing.

**What a recorded refusal excludes.** It excludes each other create and capture that Payments can send for the same
charge operation:

| Other request | What excludes it |
|---|---|
| A second charge attempt | The lease: each later charge attempt moves it. |
| A status replay, before or after | The mark. |
| A resend by the transport | The first predicate. |
| A followed redirect | The redirect rule. |
| A request of an older Payments process that still runs | Only one Payments process runs at a time ([ADR-069](./ADR-069-opaque-payment-tokens-and-exchange-upgrade-instruments.md)). |
| A status replay by an older Payments build after a rollback | The rollback rule for Stripe in ADR-069. |

These are not excluded: an operation history that is incomplete or was changed by hand, a proxy that repeats
requests, another deployment on the same Stripe account, and an action in the Stripe dashboard. The raw Stripe key is
not the operation either. Another organizer can send the same key, and so can a derived key of the same organizer
(`capture:…`, `psp-comp-v1:…`, `psp-refund-leg-v1:…`), because Payments accepts each charge key.

**The verification stacks never call Stripe.** `scripts/stack-env.sh` pins the fake provider and a 24h replay
retention, and each adapter test uses a loopback server.

### Delivery slices (TKT-56)

This ADR governs the whole ticket; the code lands in dependency-ordered slices:

1. **Slice 1 (this ADR + the port seam):** `psp` port contract + fake adapter refactored out of the
   inline charge switch + `payment.voided`/`payment.refunded` fact types. No Stripe, no keyring, no
   recovery change yet.
2. **Slice 2:** Stripe test-mode adapter + `/internal/psp/*` endpoints + OpenAPI + durable
   operation/compensation schema.
3. **Slice 3:** commerce recovery — resolve `payment_unknown` via PSP status, refund
   `reconciliation_required` (re-deriving from evidence: refund only when the operation proves
   captured money), the CHECK-constraint migration, and lease sizing.
4. **Slice 4:** HMAC journal keyring + PostgreSQL fault-injection matrix (concurrent appends,
   conflicting replay, tampering, head consistency, rotation, restarts, crash boundaries).

## References

- TKT-56, TKT-168, TKT-257 (§Provider-neutral evidence reads)
- TKT-687: `services/payments/internal/psp/stripe.go` (`missingPaymentMethod`, `do`, `NewStripe`),
  `stripe_test.go`, `stripe_redirect_test.go`, and `services/payments/internal/store/store.go`
  (`MarkStatusAttempt`)
- [ADR-016: Checkout recovery state machine](ADR-016-checkout-recovery-state-machine.md) — §Decision
  3 (normalized terminal-no-side-effect, lookup-vs-status split), §Decision 4 (compensation as facts),
  §Decision 8 (keyring)
- [ADR-011: Checkout finalization and canonical money journal](ADR-011-checkout-journal-protocol.md)
- [ADR-003: Append-only audit trail](ADR-003-append-only-audit-trail.md) — §1 compensating entries
- [ADR-021: Ticket lifecycle trail integrity](ADR-021-ticket-lifecycle-trail-integrity.md) — naming
  the adversary; the ACCESS keyring (`services/access/internal/lifecycle/keys.go`) is the precedent
  for Slice 4
- [ADR-022: Out-of-band service migrations](ADR-022-out-of-band-service-migrations.md) — the Slice
  2/3 migrations run via the `migrate` subcommand, not at server startup
