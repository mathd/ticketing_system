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

Amended by **TKT-717** (§Payment outcomes and their readers): one table names each reader of a payment outcome
and its test, and a new outcome or reader adds its failing cases first.

Amended by **TKT-702** (§Amendment — the Stripe key of a charge): each new payment operation stores a Stripe key
that names its organizer, and each create for the operation sends the stored key.

Amended by **TKT-703** (§Amendment — the age limit of a charge): a charge and a status replay share one time limit,
one hour below the key retention of the provider, and an older unresolved charge gets a coded 409 and sends nothing.

Amended by **TKT-734** (§Amendment — the age limit of a charge, and the reader table): a recorded refusal behind a 409 starts
the next attempt of an exchange upgrade only after an admission answer.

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
  *Amended (2026-12-29):* `Capture` is not on the port. Nothing outside the Stripe adapter called it, because `Authorize`
  captures in the same call.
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
  ~24h; the fake retains forever). *Amended (TKT-703):* the deadline is one hour earlier than the
  full retention, 23h with Stripe, and it also stops a repeated charge (§Amendment — the age limit
  of a charge). A transport timeout is `unknown`;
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
   wrote before the provider call stays (without it there is no provider call, TKT-730). The leg stays `bound`. As for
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
requests, another deployment on the same Stripe account, and an action in the Stripe dashboard. For an operation with
no stored Stripe key (bound before migration 0008, or by an older build), the raw key is not the operation either.
Another organizer can have sent the same raw key, and it can be equal to a derived key (`capture:…`, `psp-comp-v1:…`,
`psp-refund-leg-v1:…`, `psp-charge-v1:…`), because Payments accepts each charge key. The next amendment has the
remaining gap.

**The verification stacks never call Stripe.** `scripts/stack-env.sh` pins the fake provider and a 24h replay
retention, and each adapter test uses a loopback server.

### Amendment — the Stripe key of a charge (TKT-702)

Payments stores a charge under the pair (organizer, key). But it sent Stripe the key alone, and all organizers share
one Stripe account. Two organizers with the same key, amount, currency and token could thus get one PaymentIntent for
two captured operations.

**The form.** `store.ChargeKey` gives `psp-charge-v1:` and the hexadecimal SHA-256 of the organizer ID, a NUL byte and
the operation key.

**The rule.** The Stripe key of an operation is fixed when `BindOperation` inserts the row.

- A new operation stores its derived key in `payment_operations.provider_idempotency_key` (migration 0008).
- Each create for that operation sends the stored value as it is: the first charge, a charge after the lease ends and a
  status replay. Each `BindOperation` call computes a candidate key for its `INSERT`, but a call that finds an existing
  operation discards it and reads the stored key, or the raw fallback below. Thus a later change of the form does not
  change an operation that exists.
- `NULL` means that the operation was bound before migration 0008, or by an older build. Stripe can already have a
  create under the raw key, so each later create sends the raw key too.
- Nothing fills a `NULL`: no backfill, no default and no later write.

The fact IDs, the request fingerprint, and the compensation and refund-leg keys still use the operation key. The stored
key is a provider idempotency key, so no answer publishes it (§Provider-neutral evidence reads).

**The remaining gap.** Two derived keys differ when the organizer or the operation differs. A raw key does not have that
property. The raw key of an operation with no stored key can be equal to another raw key, or to a derived
`psp-charge-v1:` key, because Commerce does not reserve that prefix and Payments accepts each key of up to 200 bytes.
Stripe keeps the first create for its retention window, also after the local operation gets its result. So the risk
lasts for that window, and it does not end when the old operations close. A rollback to an older build starts it again.
It cannot be closed for a request that Stripe may already have. **Close or accept this risk before live keys are
enabled.**

**The rollback rule.** A build without migration 0008 sends the raw key for each operation. For an open operation with a
stored key, that is a second create under another key, and it can take the money twice. Do not start such a build with
Stripe while one exists. The [Payments runbook](../runbooks/payments.md#roll-back) has the count. The Down of 0008
refuses while a stored key exists, also for an operation with a result.

**No order ID in the Stripe metadata.** Nothing reads it. It would also change the body of the create, and Stripe
refuses a replay with the same key and another body. A replay of an old operation would then never get its result.

### Amendment — the age limit of a charge (TKT-703)

Stripe can remove an idempotency key when it is 24 hours old. The same create then makes a second PaymentIntent, and the
buyer pays twice. The status replay had a deadline for this. A charge had none: each later attempt of an unresolved
operation sent the create again, at any age.

**One budget.** A charge and a status replay have the same limit: the lower of the configured window
(`PAYMENTS_STATUS_REPLAY_RETENTION`) and the key retention of the provider minus one hour. With Stripe, that is 23 hours
or a shorter setting. With the fake provider, there is no limit unless the setting gives one. The hour is a cap and not an
error: Compose sets 24h, so a refusal of that value would stop each start with Stripe. A setting above the retention, or
`0`, still stops a start with Stripe.

**The clocks.** `occurred_at` is the time of the bind, from the clock of the database. The comparison uses the clock of the
application. Stripe starts its own clock at the first create, which is never before the bind. A database clock that is
ahead of the application clock makes the limit late by that difference. At about one hour, the margin is used up. The hour
also covers the transport.

**A provider reference exempts a status call, and never a charge.** With a reference, a status call only reads the payment,
so it works at any age. A charge always sends the create.

**Three checks in the charge handler.** Each one reads the clock itself:

| Check | When | What it covers |
|---|---|---|
| Before the bind | After a good lookup, the comparison of the request and the replay of a result | Each ordinary repeat, also while another attempt has the lease. It comes before the settlement plan, so an unusable plan does not hide a permanent stop. |
| After the bind | Directly before the provider call | **This one protects the money.** It covers a lookup that failed or found no row, and a bind that waited for a row lock past the limit. Nothing waits between it and the call. |
| After a refused lease | Before the ordinary 409 `payment operation in progress` | An attempt that takes the lease after the lookup, and a failed lookup during a live lease. It only gives the correct answer. |

A refused lease has two causes: another attempt has the lease, or a result arrived during the bind. `BindOperation` reads
the operation again to separate them. Only the first one can be too old. The second one keeps the ordinary 409, and the
next request replays the result.

**The refusal.** Payments answers 409 with exactly
`{"error":"charge window expired; manual reconciliation required","code":"charge_window_expired"}`. It is not a payment
result, and it does not prove that no money moved: an earlier attempt can have captured, and an attempt that is still at
the provider can record a result later. A recorded result has no age limit and is always replayed.

**What it writes.** The checks before the bind and after a refused lease write nothing. A stop directly before the provider
call follows a bind that committed. That bind renewed the lease. When the stored settlement digest was `NULL`, it also
adopted the digest of the request ([ADR-048](./ADR-048-settlement-ledger.md)). Both stay, because
`RefuseOperation` reads a second attempt from the lease. No status, fact, journal entry, provider evidence or provider call
follows.

**How Commerce reads it.** Commerce requires the status 409 and this exact body. It has its own comparison, apart from the
one for a refused token, which decides if a hold is released. Checkout and partner orders keep the hold, mark the payment
unknown and answer 409 `order awaiting payment reconciliation`. [ADR-069](./ADR-069-opaque-payment-tokens-and-exchange-upgrade-instruments.md)
has the exchange upgrade: on any other 409, a recorded refusal of the same key starts the next attempt after an admission
answer of Access, and any other evidence answers 502. Every other 409 of a checkout keeps its meaning.

**Deployment.** Each build of Commerce can read each build of Payments, but only a Payments build with these checks protects
the money. The [Payments runbook](../runbooks/payments.md#deployment-and-rollback-with-the-charge-window-tkt-703) has the
order and the rollback rule.

### Payment outcomes and their readers (TKT-717)

A payment value is one of three kinds of input:

- a **normalized outcome**: authorized, captured, declined, timeout, unknown, voided, refunded or invalid_instrument, also as a stored status, a provider state or a journal fact type;
- an **evidence state**, such as absent, unresolved, another order, a bound refund, an abandoned refund, or an answer with a wrong shape. A recorded refund, void or exchange is also an evidence state, with its quantity, its obligations and its attempt count;
- a **typed failure**, such as a failed refund or a refused token.

**What a reader is.** A reader is a function that does one of these things with a payment value:

- it validates the value;
- it separates its cases;
- it gives the value another payment meaning, or keeps the meaning of an earlier movement, such as "an earlier run refunded this order";
- it uses the value to choose a write, a call, a retry, a release, a settlement, a refusal or an answer.

One row is one function and one independent decision. A function with two decisions has two rows, with the decision in parentheses. A SQL function has its own row. One test for two decisions does not join them.

- **Helper and caller.** A helper classifies a value. What its caller does with the answer is a row of the caller if the caller chooses something: a write, a stored answer, a refusal, a provider call, a retry, an attempt charge or a response. For example, `resolveRefund` finds an earlier refund (P51), and `Stripe.Refund` decides if it sends a new one (P69). A caller has no row only when it passes the answer on with no change.
- **Guards.** Guards in sequence that end in one result are one decision: one write or its refusal, with the exact repeat of that write. Each guard then has an entry in that row. A guard that answers from a stored record in place of a call is its own row.
- **Exchange markers.** The settled, settling, unwound and abandoned markers record how far an exchange and its money are. Most follow a payment outcome. But the settling marker is written before the provider call, and an exchange with no difference settles without one. A function that uses a marker to choose a charge, a refund, an unwind, an abandonment or a settlement is a reader. The seeds find only the abandoned marker, so also search `settled_at`, `settling_at`, `order_exchange_unwinds` and the errors for them. The ticket switch, the capacity return, the lists and the display use a marker as exchange state only, and are order logic.
- **Recorded refunds and attempts.** Commerce records what a refund did: the refunded quantity, the attribution to an earlier run, the open obligations, the attempt count and the parking. A function that uses one of these values to choose a refund, a void, a retry, a parking or a final result is a reader. The seeds do not find these names, so also search `prior_run`, `refund_status`, `refunded_quantity`, `money_refunded`, `attempts`, `parked_at`, `order_voids`, `tickets_voided_at`, `capacity_returned_at` and `cancellation_refund_orders`.

**How to find the readers.** The search is closed:

1. Scope: tracked Go and SQL in `services/payments` and `services/commerce`, with `cmd/`. No `_test.go` and no `_gen.go`.
2. Seeds, for `git grep -nE`:
   - the eight outcomes, as a quoted string or as a port constant: `"captured"`, `'captured'`, `\bCaptured\b`, and the same for the other seven;
   - the fact types: `payment\.(authorized|captured|declined|timeout|invalid_instrument|voided|refunded)`;
   - stored evidence: `provider_state|ProviderState|\bResolved\b|terminal_outcome|TerminalOutcome|payment_operations|payment_compensations|payment_refund_leg|order_refunds`;
   - completion and abandonment: `abandon|Abandon|Completed\b|refund_outcome|RefundOutcome`;
   - the Payments routes: `/internal/(psp|charges|operations|refund-legs|facts|orders/\{orderId\}/settlement)`;
   - typed errors and proofs: `Err[A-Z][A-Za-z]*(Refund|Provider|Payment|Capture|Compensation|Proof|Money|Abandon|Operation|Replay|Token|Delta|OtherOrder|Unresolved)[A-Za-z]*|RefundFailedError|MoneyEvidence|FailureProof`.
3. Follow each value to the functions that call the reader and that the reader calls. Stop when the value is discarded, or when only a generic error, a display value, or an order state that chooses no payment step remains.
4. Read each branch of each function that has a seed hit or a row, and of each followed function: `if`, `case`, `select`, a compared result, and SQL `CASE` and `WHERE`. Give each branch one row or one reason. A branch that uses a payment value to choose a call, a write, a dispatch, a retry, a release, a settlement, a refusal or an answer is its own decision, unless an existing row has the same decision.
5. Give each hit and each followed function a row, or one reason from this list:
   - historical migration text, constraints and backfills;
   - raw mapping of a provider value to a port result, only when the value selects no further provider action. `mapPIStatus` is raw mapping. `Stripe.Authorize` is a reader, because it chooses whether to call the capture (P70). `missingPaymentMethod` is a reader, because it decides which error proves a token refusal (P74);
   - forwarding or storage of a value that does not change, and declarations. A copy of an optional value stays a copy when absent stays absent;
   - generic transport, logging and setup;
   - order or display logic that no longer separates payment evidence. An order status is a reader only when it is turned back into a payment answer (C10, C32, C33), or when it decides if a refund, a void, an exchange or a recovery step can start (C110, C152, C170, C172, C180, C182). A status guard on a write that only applies the choice of its caller is not a reader. The answer to an `order.*` fact on `/internal/facts` is an acknowledgment and no payment value;
   - the same word with another meaning, such as an abandoned worker lease.

No hit and no branch may stay without a row or a reason. "It uses the answer of a helper" is not a reason by itself.

**Rule.** A change that adds an outcome, a stored payment value, a typed failure or a reader, or that changes a branch of a listed function:

1. first adds a failing case for each affected cell: operation read, status, owner, money flags, storage and recovery;
2. repeats this search and the branch reading, with a new seed for each new name;
3. reads each SQL statement and trigger that it touches line by line;
4. for each changed branch, asks what the function chooses from the value, and gives each choice a row;
5. confirms each new citation: break the decision, and the named case must go red. If it stays green, the cell is `none`;
6. updates these tables in the same change.

**Limit of this table.** The search and the branch reading prove that each listed branch has a verdict. They do not prove that each verdict is right: a person decided which branches choose something. They also do not find a SQL line that nobody listed: Go branches are listed by a program, but the lines of triggers and of SQL constants are listed by hand. The cases that need a database were checked by reading them, and no broken decision was tried on them. The exceptions are the rows of two tickets and of ADR-048 §3f, whose decisions were broken until the named case went red: P78 and P79 (TKT-702), P85 to P88 with the new cases of P24 and P36 (ADR-048 §3f), and P80 to P84, C195 to C198 and the new cases of P24, P41, P73, C11 and C35 (TKT-703). If a reader is missing here, that is a defect of this table and not proof that the code has no such decision.

**How to read a cell.**

- A test name is a case: it goes red when that reader makes the wrong decision for that input. It asserts the returned value, or an effect that a wrong decision changes. A test that checks only the error is a case only for the refusal. A test that gives the same value to both sources is not a case for the choice between them. The text after it names the row, subtest or input of a table-driven test, also for a loop without subtests. A generated name is given as its pattern and its values.
- A case for an accepted answer sends the complete answer that Payments writes. A test that sends less is not a case. TKT-721 lists those tests.
- Each input is given one time in a row: by a case, a gap or `n/a`.
- `none` means that no case was found. `none (shared with X)` means that X tests the same condition, or has the same gap. It is still a gap.
- "Code gap" means that the code gives a wrong result for that input: it accepts a wrong answer, or it refuses or ends a correct one. The ticket in the cell holds it. A gap without that mark is a missing test only, and TKT-723 holds it.
- `n/a` means that the value cannot reach the decision, or that the decision ignores it. The reason follows. `all eight: n/a` stands alone in its cell.
- "A regression control" is a test that a reader still ignores a value. It is not a case for that value.
- `–` means that the reader has no input of that kind.

At `e3b028eb`, with the rows of TKT-702 and TKT-703, the C35 corrections of TKT-725 and TKT-735, the rows of [ADR-048](./ADR-048-settlement-ledger.md) §3f, the two rows that TKT-728 removed, the rows of TKT-699, the C127 tests of TKT-730 and the rows of TKT-734: **296 readers, 117 with a gap, 299 gaps**. By ticket: 32 in TKT-721, 3 in TKT-722 and 5 in TKT-724 (code gaps), and 259 in TKT-723 (missing tests).

TKT-702 repeated the search with the seeds `provider_idempotency_key`, `ProviderKey`, `ChargeKey` and `sentProviderKey`. It found no other new decision: `charge` and `pspStatus` send the key that the store gives them.

TKT-703 repeated it with the seeds `chargeExpired`, `ChargeWindowExpired`, `charge_window_expired`, `OperationInProgress` and `ErrExchangeChargeExpired`. It found no decision beyond the changed rows and P80 to P84 and C195 to C198.

ADR-048 §3f (2026-12-28) repeated it in `services/payments` with the seeds `CompleteCapture`, `settlement_plan`, `SettlementPlan`, `ErrNoSettlementPlan` and `UnjournaledCapture`. It found the changed rows and P85 to P89. A capture that status resolution proves now also resolves its operation, so the next read answers through P3 and P60, which Commerce already reads.

ADR-039 §3d (2026-12-28) repeated it in `services/commerce` with the seeds `charge_attempt`, `ChargeAttempt`, `RefusedCharge`, `NoMoneyMoved` and `exchangeChargeRefused`. It found the changed rows C11, C14, C19, C37 and C38, and C199 to C205. Their new decisions were broken until the named case went red.

TKT-699 (2027-01-01) repeated it in `services/commerce` with the seeds `ReservationOwnsHold`, `ErrTargetOwned`, `ErrTargetKept`, `ErrTargetOwnerUnread`, `ErrReleaseRefused` and `unwindRefusal`. It found the changed rows C19, C36 and C51, and C206 to C209. Their decisions were broken until the named case went red. C51 moved from `unwindExchange` to `unwindRefusal`, because that function now has the decision. The caller `unwindExchange` has no row: it prints the text and returns the error with no change, and its branch for an exchange that is already unwound selects a display text only. `HTTPInventory.ReleaseHold` separates the 409 of Inventory from the other failures. That answer is about a claim and is no payment value.

TKT-734 (2027-01-02) repeated it in `services/commerce` with the seeds `ErrIncompleteEvidence`, `readEvidence`, `isReplacementOrder`, `ErrReplacementNotExchangeable` and `ErrReplacementNotRefundable`. It found no new reader. The changed rows are C14, C18, C19, C36, C46, C50, C110, C159, C164, C167, C170, C192 and C200. Each new decision was broken until the named case went red. It filled the gap of C200 for a failed read, and the gap of C164 for a basis that another request recorded.

TKT-728 (2027-01-01) removed C185 and C186: a failed bind releases nothing, so no reader chooses a release. It repeated the search with the seeds `lockExchangeIdentity` and `UnwindWedgedExchange` and found no new decision. It also corrected C77: since 2026-12-29 the store function does not read if money moved, and `Service.Unwind` refuses before it calls that function.

#### Payments

Paths are under `services/payments/internal/`.

| Reader | Normalized outcomes | Evidence states | Typed failures |
|---|---|---|---|
| P1 `writeResolvedCharge` `api/server.go` | captured, declined, timeout, invalid_instrument: `TestAResolvedChargeReplaysTheSameAnswerAtTheLookupAndAtTheBind` (rows "captured", "declined", "timeout", "invalid_instrument"; it also proves both calls in charge)<br>authorized, unknown, voided, refunded: n/a, never a stored status | a stored status that it does not know: none (code gap: it answers 200, TKT-722) | – |
| P2 `operation` (stored status and owner) `api/server.go` | captured: `TestDocumentedOperationHappyPathDrivers` (the charge of the upgrade exchange)<br>invalid_instrument: `TestARefusedOperationAnswersFromTheRecord`<br>declined: none (shared with invalid_instrument)<br>timeout: none (shared with invalid_instrument)<br>authorized, unknown, voided, refunded: n/a, never a stored status | unresolved: `TestUnresolvedOperationReportsNoAmountEvidence`<br>owner, no owner: `TestOperationEvidenceNamesTheOrderOnlyOnRequest` (rows "asked", "asked, row without an owner")<br>absent, another organizer: `TestOperationEvidenceIsScopedByOrganizerAndKey` (inputs "this organizer's read of a key that does not", "another organizer's read of a key that exists") | – |
| P3 `resolvedResult` `api/psp.go` | captured: `TestPSPCompensationFlow` (first status call)<br>declined: none<br>timeout: none<br>invalid_instrument: `TestARefusedOperationAnswersFromTheRecord`<br>authorized, unknown, voided, refunded: n/a, never a stored status | unresolved: `TestStatusResolvesAnUnresolvedFakeOKCharge`<br>a stored status that it does not know: `TestAStatusCallOnAnUnknownStatusStopsBeforeTheProvider` | – |
| P4 `pspStatus` (provider answer) `api/psp.go` | captured: `TestStatusResolvesAnUnresolvedFakeOKCharge`<br>authorized: `TestPSPCompensationFlow` (status of the auth-hold charge)<br>declined: none<br>timeout: none<br>voided: none<br>unknown: none<br>refunded: n/a, only a refund reference gives it and this endpoint never sends one<br>invalid_instrument: n/a, no adapter returns it | other or no confirmed money: `TestStatusStillFailsClosedOnAnUnconfirmedCapture` (rows "no confirmation at all", "a different amount", "a different currency")<br>a contradictory result: none (shared with P11) | provider error: `TestAStatusCallDoesNotDelayTheNextCharge` |
| P5 `providerStateResult` `api/psp.go` | authorized, captured, declined, timeout, voided: `TestProviderStateResult` (keys "authorized", "captured", "declined", "timeout", "voided")<br>unknown, refunded, invalid_instrument: n/a, never a provider state | no state, a state that it does not know: `TestProviderStateResult` (the empty key and "garbage") | – |
| P6 `compensationAllowed` `api/psp.go` | captured: `TestCompensationAllowed` (rows "refund captured money", "void captured money rejected")<br>authorized: `TestCompensationAllowed` (rows "void authorized-uncaptured", "refund authorized-uncaptured rejected")<br>declined: `TestPSPCompensationFlow` (refund of the declined charge)<br>timeout: none (shared with declined)<br>voided: none (shared with declined)<br>invalid_instrument: none (shared with no evidence)<br>unknown, refunded: n/a, never a provider state | no evidence: `TestCompensationAllowed` (rows "refund without evidence rejected", "void without evidence rejected")<br>a row without request data: `TestCompensationAllowed` (row "refund legacy row without request data rejected")<br>captured with amount 0: none<br>another kind: n/a, each caller passes a void or a refund | – |
| P7 `BindRefundLeg` (capture evidence and ceiling) `store/refund_legs.go` | captured: `TestBindRefundLegConvergesOnOneProviderKey`<br>authorized: none<br>declined: none (shared with authorized)<br>timeout: none (shared with authorized)<br>voided: none (shared with authorized)<br>invalid_instrument: none (shared with authorized)<br>unknown, refunded: n/a, never a provider state | captured with amount 0: none<br>another currency: none<br>absent operation: none<br>completed legs in the sum: `TestCompletedRefundLegsCountAgainstTheCeiling`<br>abandoned legs in the sum: `TestAbandonedLegReleasesOnlyItsCapturedMoney`, `TestAbandonedLegDoesNotReleaseACompletedLeg`, `TestAbandonmentMarkerIsScopedToItsExactLeg` | more than the capture: `TestBindRefundLegRejectsOverCapture`, `TestConcurrentRefundLegBindingsCannotExceedCapture` (inputs "race-a", "race-b"), `TestRefundLegCeilingHoldsAgainstOverflow` (amounts 11, 12, 1250, half the int64 limit, the limit less 1, and the limit)<br>a bound whole refund: `TestRefundLegAndWholeRefundAreMutuallyExclusive`, `TestBindRefundLegDecidesUnderTheOperationRowLock` |
| P8 `RecordProviderState` `store/store.go` | captured: `TestStatusResolvesAnUnresolvedFakeOKCharge` (no stored state; only an operation without a plan comes here, P85 has the others)<br>authorized: `TestPSPCompensationFlow` (no stored state)<br>declined: none (shared with captured)<br>timeout: none (shared with captured)<br>voided: none (shared with captured)<br>unknown, refunded, invalid_instrument: n/a, its caller never gives it one | authorized after captured: none<br>authorized after declined: none (shared with authorized after captured)<br>authorized after timeout: none (shared with authorized after captured)<br>authorized after voided: none (shared with authorized after captured)<br>captured after authorized: none | – |
| P9 `RefuseOperation` `store/store.go` | declined: `TestRefuseOperation` (row "already declined")<br>authorized: `TestRefuseOperation` (row "provider state recorded")<br>captured: `TestACompletionDuringARefusedCallKeepsItsResult`<br>timeout: none (shared with declined)<br>invalid_instrument: none (shared with declined)<br>voided: none (shared with authorized)<br>unknown, refunded: n/a, never a stored status or provider state | first attempt, second attempt: `TestRefuseOperation` (rows "first attempt", "second attempt")<br>a status call during the charge: `TestAStatusCallDuringAChargeStopsTheRefusal` | – |
| P10 `CompleteOperation` `store/store.go` | all eight: n/a, the status is a value to store and no decision uses it | the same fact, another fact, absent: `TestCompleteOperationDistinguishesTheDuplicateFromTheUnrecordedFact` (rows "duplicate under the same fact converges", "completion under a different fact is an error", "a missing operation is an error") | – |
| P11 `Result.Validate` `psp/port.go` | captured: `TestResultValidateRejectsContradictions` (rows "captured outcome but Captured=false", "captured outcome but Authorized=false")<br>declined: `TestResultValidateRejectsContradictions` (rows "declined but claims capture", "declined but claims authorization", "declined but not terminal-no-side-effect")<br>timeout: `TestResultValidateRejectsContradictions` (rows "timeout but claims authorization", "timeout but not terminal-no-side-effect")<br>authorized: `TestResultValidateRejectsContradictions` (row "authorized-only but also captured")<br>unknown: `TestResultValidateRejectsContradictions` (row "unknown but terminal-no-side-effect")<br>voided: `TestResultValidateRejectsContradictions` (rows "voided but claims capture", "voided but claims authorization", "voided but not terminal-no-side-effect")<br>refunded: `TestResultValidateRejectsContradictions` (rows "refunded but claims capture", "refunded but claims authorization", "refunded but claims terminal-no-side-effect")<br>invalid_instrument: `TestResultValidateRejectsContradictions` (rows "invalid instrument but claims capture", "invalid instrument but claims authorization", "invalid instrument but not terminal-no-side-effect") | captured and terminal: none<br>authorized without its flag: none<br>authorized and terminal: none<br>timeout and captured: none (shared with declined)<br>unknown and captured: none<br>unknown and authorized: none<br>no outcome: `TestResultValidateRejectsContradictions` (row "empty/zero outcome")<br>an outcome that it does not know: none (shared with no outcome) | – |
| P12 `validate` `store/store.go` | authorized, captured, voided, refunded: `TestValidateRefusesUnsupportedCurrencyAndZeroMoney` (inputs "payment.authorized", "payment.captured", "payment.voided", "payment.refunded"; zero is refused)<br>declined, timeout, invalid_instrument: `TestValidateRefusesUnsupportedCurrencyAndZeroMoney` (inputs "payment.declined", "payment.timeout", "payment.invalid_instrument"; zero is accepted)<br>unknown: n/a, it has no fact type | a fact type that it does not know: `TestCompensatingFactTypesAreAccepted` (input "payment.reversed") | – |
| P13 `charge` (provider answer) `api/server.go` | captured: `TestChargeSettlesAndRecordsTheProvidersOwnFigure`<br>declined, timeout: `TestAResolvedChargeReplaysTheSameAnswerAtTheLookupAndAtTheBind` (first call of rows "declined", "timeout")<br>authorized: `TestPSPCompensationFlow` (the auth-hold charge)<br>voided: none (shared with authorized)<br>unknown: n/a, each adapter returns an error with it on a charge<br>refunded: n/a, no adapter returns it to a charge<br>invalid_instrument: n/a, it arrives as the refused-token failure | other or no confirmed money: `TestChargeFailsClosedWhenTheProviderCapturesADifferentAmount`, `TestChargeFailsClosedWhenTheProviderCapturesADifferentCurrency`, `TestChargeFailsClosedWhenTheProviderConfirmsNothing`<br>a contradictory result: none (shared with P11) | other provider error: `TestALaterStripeRefusalIsNotRecorded` |
| P14 `compensate` (provider answer) `api/psp.go` | voided, refunded: `TestPSPCompensationFlow` (void of the auth-hold charge, refund of the captured charge)<br>declined for a void: none<br>declined for a refund: none (shared with declined for a void)<br>unknown: n/a, each adapter returns an error with it on a void or a refund<br>authorized, captured, timeout, invalid_instrument: n/a, no adapter returns it to a void or a refund | refunded with other money: `TestWholeRefundFailsClosedWhenTheProviderReturnsADifferentAmount`, `TestWholeRefundFailsClosedWhenTheProviderReturnsADifferentCurrency`<br>refunded without confirmed money: none (shared with refunded with other money)<br>a contradictory result: none (shared with P11) | – |
| P15 `pspPartialRefund` (provider answer) `api/partial_refund.go` | refunded: `TestRefundLegRecordsTheProvidersOwnReturnedFigure`<br>declined: none<br>unknown: n/a, each adapter returns an error with it on a refund<br>authorized, captured, timeout, voided, invalid_instrument: n/a, no adapter returns it to a refund | refunded with other or no money: `TestRefundLegFailsClosedWhenTheProviderReturnsADifferentAmount`, `TestRefundLegFailsClosedWhenTheProviderReturnsADifferentCurrency`, `TestRefundLegFailsClosedWhenTheProviderConfirmsNothing`<br>an invalid refunded result: `TestPartialRefundRefusesAnInvalidConfirmationWithoutAMarker`<br>another contradictory result: none (shared with P11) | failed refund: `TestPartialRefundTerminalFailureIsDeclared422`, `TestPartialRefundDispatchRecordsNothingWhenTheCachedSuccessIsStale`<br>pending refund: none (shared with other provider error)<br>other provider error: `TestPartialRefundReplaySendsTheStoredKeyAsHeaderAndStamp` |
| P16 `refundLeg` `api/refund_leg.go` | all eight: n/a, it reads the refund leg and no outcome | completed, bound: `TestRefundLegEvidenceReportsAmountCurrencyAndCompletion` (inputs "settled", "in-flight")<br>confirmed, before confirmations: `TestConfirmedRefundLegEvidenceReportsTheProvidersOwnFigure`, `TestLegacyRefundLegEvidenceOmitsProviderConfirmation`<br>absent: `TestRefundLegEvidenceIsScopedByAllThreeKeys` (input "another organizer, both keys correct") | – |
| P17 `pspPartialRefundFailureProof` (compare before and after) `api/partial_refund_failure_proof.go` | all eight: n/a, it compares the refund leg and reads no outcome | an unchanged leg: `TestFailureProofReturnsTheMatchingTerminalRefund` (rows "failed", "canceled")<br>a leg that changed: `TestFailureProofRechecksTheLegAfterTheProvider` (rows "the leg completes", "a marker commits", "the charge reference changes", "the leg's provider key changes") | – |
| P18 `failedRefund422` `api/psp.go` | all eight: n/a, it reads a typed failure only | – | failed refund: `TestWholeRefundTerminalFailureIsDeclared422`, `TestPartialRefundTerminalFailureIsDeclared422`<br>a failed refund with an unusable reference: none |
| P19 `statusBody` `api/psp.go` | captured: `TestStatusResolvesAnUnresolvedFakeOKCharge`<br>refunded: `TestRefundSupersededStatusPublishesTheStoredRefundConfirmation`<br>voided: `TestVoidSupersededStatusPublishesNoConfirmation`<br>authorized, declined, timeout, unknown, invalid_instrument: n/a, its decision is where to put confirmed money and these have none | refunded without a confirmation: `TestRefundSupersededStatusOmitsAMissingLegacyConfirmation` | – |
| P20 `statusReplayDeadline` `api/psp.go` | all eight: n/a, it reads the resolution and the reference and no outcome | unresolved, no retention, resolved, with a reference: `TestStatusReplayDeadline` (rows "ref-less unresolved with retention is bounded", "zero retention (fake PSP) never expires", "resolved operation answers from its record", "persisted provider ref resolves by retrieval") | – |
| P21 `Stripe.Refund` (answer to the POST) `psp/stripe.go` | refunded: `TestStripeRefundPostSuccessIsReReadFromTheCurrentRefund` (rows "the current refund failed", "the current refund carries other money", "the posted body has no currency and the current one has")<br>declined: none<br>unknown: n/a, the refund mapping returns an error with it<br>authorized, captured, timeout, voided, invalid_instrument: n/a, the refund mapping never returns it | – | failed refund: `TestStripeRefundPostSurfacesFailedAndCanceledAsTerminal` (rows "failed", "canceled")<br>pending refund: `TestStripeRefundPendingIsNotDone`<br>another refund status: none (shared with pending refund)<br>no complete answer: `TestStripeNeverFollowsARedirect` (row "refund submission")<br>other provider error: none<br>an unreadable answer: none |
| P22 `Stripe.ProveRefundFailure` `psp/stripe.go` | refunded: `TestStripeProveRefundFailureRefusesEverythingElse` (row "a matching refund that succeeded")<br>unknown: n/a, the refund mapping returns an error with it<br>authorized, captured, declined, timeout, voided, invalid_instrument: n/a, the refund mapping never returns it | absent, two refunds: `TestStripeProveRefundFailureRefusesEverythingElse` (rows "no refund carries the key", "two refunds carry the key")<br>a stamped refund that does not agree: `TestStripeProveRefundFailureRefusesEverythingElse` (rows "a corroborated match beside an uncorroborated one", "a different amount", "a different currency", "a different PaymentIntent")<br>no charge or key: `TestStripeProveRefundFailureNeedsAChargeAndAKey` (inputs: no charge reference, no key)<br>an unreadable listing: `TestStripeProveRefundFailureRefusesEverythingElse` (rows "an incomplete page", "a malformed page", "the provider is unavailable") | failed refund: `TestStripeProveRefundFailureAcceptsAMatchingTerminalRefund` (rows "failed", "canceled"), `TestStripeProveRefundFailureFindsTheMatchOnALaterPage`<br>pending refund: `TestStripeProveRefundFailureRefusesEverythingElse` (rows "the matching refund is pending", "the matching refund needs action")<br>a failed refund with an unusable reference: none |
| P23 `Agrees` `psp/port.go` | all eight: n/a, it compares confirmed money and reads no outcome | the same money, other money, no money: `TestConfirmedMoneyAgrees` (rows "exact agreement", "amount differs, currency matches", "currency differs, amount matches", "both differ", "absent does not agree") | – |
| P24 `BindOperation` `store/store.go` | all eight: n/a, it reads whether a status exists and not which one | resolved: `TestAResolvedChargeReplaysTheSameAnswerAtTheLookupAndAtTheBind` (rows "captured", "declined", "timeout", "invalid_instrument", at the replay through the bind)<br>unresolved with another settlement plan: `TestALeaseRetryCannotSwapTheSettlementPlan`<br>unresolved with the same plan and other payee names: `TestARetryKeepsThePayeeNamesOfTheFirstBind`<br>unresolved with no stored plan or request: `TestARepeatedChargeFillsAnOldRow`<br>unresolved with a live lease: `TestAnAgedChargeNeverReachesTheProvider` (row "inside the window, live lease")<br>resolved between the read and the new lease: `TestAResultThatArrivesDuringTheBindIsNotAnExpiredWindow`<br>another request under the key: `TestAnAgedOperationKeepsItsOtherAnswers` (row "another amount at the bind") | – |
| P25 `MarkStatusAttempt` `store/store.go` | all eight: n/a, it reads whether a status exists and not which one | unresolved: `TestMarkStatusAttemptChangesOnlyItsOperation` (one case; the loop binds three operations), `TestAMarkActsOnce` (rows "first lease", "lease above the first value")<br>resolved: `TestAStatusCallOnAnUnknownStatusStopsBeforeTheProvider`, `TestARefusalBeforeTheMarkStopsTheStatusCall` (rows "refused", "captured and refunded") | – |
| P26 `BindCompensation` (existing compensation) `store/store.go` | all eight: n/a, P6 reads the evidence before it | an existing compensation: none<br>absent operation: none<br>no compensation: `TestPSPCompensationFlow` (first void and first refund) | – |
| P27 `CompleteCompensation` `store/store.go` | refunded, voided: `TestCompleteCompensationEnforcesTheConfirmationRule` (rows "no confirmation at all", "amount without currency", "currency without amount", "negative amount", "currency the schema would reject"; a later step gives money to a void)<br>authorized, captured, declined, timeout, unknown, invalid_instrument: n/a, a compensation is a void or a refund | the same fact, another fact, absent: `TestCompleteCompensationEnforcesTheConfirmationRule` (after the rows: the same fact again, a different fact, the key "no-such-key")<br>another kind: n/a, each caller passes a void or a refund | – |
| P28 `RecordCompensationProviderRef` `store/store.go` | all eight: n/a, it reads whether a status exists and not which one | bound: none<br>completed: none | – |
| P29 `CompleteRefundLeg` `store/refund_legs.go` | refunded: `TestCompleteRefundLegIsOnceOnly`<br>authorized, captured, declined, timeout, unknown, voided, invalid_instrument: n/a, a refund leg is only bound or refunded | bound: `TestCompleteRefundLegIsOnceOnly`<br>abandoned: `TestCompleteRefundLegRefusesAMarkedLeg` (leg "refund-a"; the loop binds two legs)<br>no confirmed money: `TestCompleteRefundLegRequiresProviderConfirmation` (rows "no amount", "no currency", "nothing at all")<br>completed under the same or another fact: `TestCompleteRefundLegIsOnceOnly` | – |
| P30 `AbandonRefundLeg` `store/refund_legs.go` | refunded: `TestAbandonRechecksTheLegAfterTheProvider` (row "the leg completes")<br>authorized, captured, declined, timeout, unknown, voided, invalid_instrument: n/a, a refund leg is only bound or refunded | bound: `TestAbandonMarksTheLegAfterAProof` (rows "failed", "canceled", "255-byte reference")<br>changed: `TestAbandonRechecksTheLegAfterTheProvider` (rows "the charge reference changes", "the leg's provider key changes")<br>abandoned under the same or another reference: `TestAbandonRechecksTheLegAfterTheProvider` (rows "a matching marker commits", "a contradictory marker commits")<br>absent: `TestAbandonRefundLegIsScopedToTheOrganizer` (the organizer with no leg; the loop binds the other two) | – |
| P31 `pspPartialRefundAbandon` (leg before the proof) `api/partial_refund_abandon.go` | all eight: n/a, it reads the stored leg and no outcome | completed: `TestAbandonRefusesACompletedLegAndScopesTheReplay` (row "completed"), `TestAbandonIsRefusedWhenDispatchCommitsFirst`<br>abandoned: `TestAbandonRefusesACompletedLegAndScopesTheReplay` (row "replay scope"), `TestAbandonMarksTheLegAfterAProof` (the replay step of rows "failed", "canceled", "255-byte reference")<br>absent: `TestAbandonRefusesBeforeAskingTheProvider` (rows "another organizer", "another charge", "another leg")<br>other money: `TestAbandonRefusesBeforeAskingTheProvider` (rows "another amount", "another currency") | – |
| P32 `capture_must_settle` (SQL trigger) `store/migrations/0004_settlement_ledger.sql` | captured: `TestCapturedFactWithoutSettlementCannotCommit`, `TestCaptureAndSettlementCommitTogether`<br>authorized, declined, voided, refunded: `TestPSPCompensationFlow` (each of these facts commits with no settlement)<br>timeout, invalid_instrument: `TestAResolvedChargeReplaysTheSameAnswerAtTheLookupAndAtTheBind` (first call of rows "timeout", "invalid_instrument")<br>unknown: n/a, it has no fact type | – | – |
| P33 `operation` (capture evidence and deadline) `api/server.go` | captured: `TestCapturedOperationEvidenceReportsWhatMoved` (the capture is 1250 and the request is 2000)<br>authorized: none<br>declined: none (shared with authorized)<br>timeout: none (shared with authorized)<br>voided: none (shared with authorized)<br>invalid_instrument: `TestARefusedOperationAnswersFromTheRecord`<br>unknown, refunded: n/a, never a provider state | captured before confirmations: `TestLegacyOperationEvidenceOmitsProviderConfirmation`<br>unresolved with a captured provider state: none<br>the replay deadline of an unresolved operation: `TestStatusReplayWindowExpiryAnswers409`<br>a confirmation: `TestCapturedOperationEvidenceReportsTheProvidersOwnFigure`<br>a confirmation that differs from the capture: none | – |
| P34 `answerFromRecords` (which record answers) `api/psp.go` | refunded: `TestRefundSupersededStatusPublishesTheStoredRefundConfirmation`<br>voided: `TestVoidSupersededStatusPublishesNoConfirmation`<br>authorized, captured, declined, timeout, unknown, invalid_instrument: n/a, P3 reads the stored status | absent: `TestPSPCompensationFlow` (404 for a missing key)<br>a bound refund: none<br>a bound void: none (shared with a bound refund) | – |
| P35 `pspStatus` (before the provider call) `api/psp.go` | all eight: n/a, P3 and P34 read the outcome | a result before the mark: `TestARefusalBeforeTheMarkStopsTheStatusCall` (rows "refused", "captured and refunded")<br>no mark and no known result: `TestAStatusCallOnAnUnknownStatusStopsBeforeTheProvider`<br>the replay deadline passed: `TestAStatusCallThatWaitsPastTheDeadlineSendsNothing`<br>a record that answers at the first read: `TestARefusedOperationAnswersFromTheRecord` | a failed mark: `TestAFailedMarkStopsTheStatusCall` |
| P36 `pspStatus` (stored state after a refused write) `api/psp.go` | all eight: n/a, P5 reads the stored state | a stale answer that the store refuses: `TestALateCaptureAnswerDoesNotReplaceAStoredState`<br>a stored state that it does not know: none<br>an absent operation at the second read: none | – |
| P37 `BindRefundLeg` (existing leg) `store/refund_legs.go` | all eight: n/a, it returns the stored leg and reads no outcome | a bound leg: `TestBindRefundLegConvergesOnOneProviderKey`<br>a completed leg: `TestPartialRefundReplayCallsProviderOnce`<br>an abandoned leg: `TestPartialRefundDispatchRefusesAnAbandonedLeg`<br>a bound leg with other money: none | – |
| P38 `Result.validateConfirmed` `psp/port.go` | captured, refunded: `TestResultValidateRejectsMalformedConfirmedMoney` (rows "captured but confirmed zero", "refunded but confirmed zero")<br>authorized, declined, timeout, unknown, voided: `TestResultValidateRejectsMalformedConfirmedMoney` (rows "authorized-only carries confirmed money", "declined carries confirmed money", "timeout carries confirmed money", "unknown carries confirmed money", "voided carries confirmed money")<br>invalid_instrument: `TestResultValidateRejectsContradictions` (row "invalid instrument but confirms money") | no confirmation: `TestResultValidateRejectsMalformedConfirmedMoney` (accepted inputs "captured without confirmed money (reconstructed from stored columns)", "refunded without confirmed money") | – |
| P39 `ConfirmedMoney.validate` `psp/port.go` | all eight: n/a, it reads confirmed money and no outcome | valid money: `TestResultValidateRejectsMalformedConfirmedMoney` (accepted inputs "captured with confirmed money", "refunded with confirmed money")<br>invalid money: `TestResultValidateRejectsMalformedConfirmedMoney` (rows "confirmed amount negative", "confirmed currency empty", "confirmed currency not ISO-4217 shaped") | – |
| P40 `validateExchangeAbandoned` (refund fact id) `store/store.go` | all eight: n/a, it reads the exchange difference and the refund fact id | with a refund fact, without one: `TestExchangeAbandonedFactAcceptsEachDeltaSign` (inputs "upgrade", "downgrade", "even")<br>a missing or wrong refund fact: `TestExchangeAbandonedFactRefusesEachBrokenPredicate` (rows "upgrade without refund_fact_id", "malformed refund_fact_id", "nil refund_fact_id", "downgrade with refund_fact_id", "even with refund_fact_id") | – |
| P41 `charge` (stored operation) `api/server.go` | captured, declined, timeout, invalid_instrument: `TestAResolvedChargeReplaysTheSameAnswerAtTheLookupAndAtTheBind` (rows "captured", "declined", "timeout", "invalid_instrument")<br>authorized, unknown, voided, refunded: n/a, never a stored status | unresolved: `TestASecondAttemptRefusalStaysUnresolved`<br>another request under the key: `TestAReusedKeyWithADifferentRequestStillConflicts`<br>a failed read: `TestAnAgedChargeNeverReachesTheProvider` (row "failed lookup") | – |
| P42 `charge` (refused token) `api/server.go` | all eight: n/a, it reads a typed failure only | – | refused token: `TestAnInvalidTokenChargeResolvesTheOperation`, `TestAStripeMissingPaymentMethodResolvesTheOperation`<br>a refusal that is not recorded: `TestASecondAttemptRefusalStaysUnresolved`, `TestACompletionDuringARefusedCallKeepsItsResult`<br>a failed refusal write: `TestAFailedRefusalWriteIsNotAnAnswer` |
| P43 `compensate` (operation and stored compensation) `api/psp.go` | voided, refunded: `TestPSPCompensationFlow` (the replay steps)<br>authorized, captured, declined, timeout, unknown, invalid_instrument: n/a, P6 reads the provider state | absent, wrong evidence: `TestPSPCompensationFlow` (the 404 and 409 steps)<br>a bound compensation: none<br>a compensation that completes before the bind: none | a bound refund leg: none |
| P44 `compensate` (which provider call) `api/psp.go` | all eight: n/a, it reads the kind and the stored reference | a void, a refund with no reference: `TestPSPCompensationFlow` (void of the auth-hold charge, refund of the captured charge)<br>a refund with a stored reference: none | – |
| P45 `compensate` (provider error) `api/psp.go` | all eight: n/a, it reads a typed failure only | – | failed refund: `TestWholeRefundTerminalFailureIsDeclared422`<br>pending refund: none<br>pending refund with a stored reference: none (shared with pending refund)<br>a reference that is not stored: none (shared with pending refund)<br>other provider error: none |
| P46 `pspPartialRefund` (operation and leg before the call) `api/partial_refund.go` | all eight: n/a, P7 reads the provider state | absent operation: none<br>an operation without captured money: none<br>a completed leg: `TestPartialRefundReplayCallsProviderOnce` | more than the capture: `TestTwoPartialRefundLegsAgainstOneCharge` (the third leg, "refund-3", after the loop), `TestPartialRefundOverflowIsRefusedNotAccepted` (amounts 9223372036854775807, 9223372036854775806 and 9223372036854774557)<br>a bound whole refund: none |
| P47 `pspPartialRefund` (abandonment marker) `api/partial_refund.go` | all eight: n/a, P15 reads the provider outcome | before the call: `TestPartialRefundDispatchRefusesAnAbandonedLeg`<br>during the call: `TestPartialRefundDispatchRecordsNothingWhenTheMarkerCommitsDuringTheProviderCall`, `TestPartialRefundDispatchRecordsNothingWhenTheMarkerCommitsAfterTheProviderAnswer` (one case; the loop runs the marker statements)<br>with a wrong confirmation: `TestPartialRefundLateMarkerWinsOverAConfirmedMoneyMismatch` (rows "a different confirmed amount", "no confirmed money", "an amount without a currency") | a failed marker read before the call: `TestPartialRefundDispatchFailsClosedWhenTheMarkerReadFails`<br>a failed marker read after the call: none |
| P48 `proofState` `api/partial_refund_failure_proof.go` | all eight: n/a, it reads the stored leg and no outcome | bound: `TestFailureProofReturnsTheMatchingTerminalRefund` (rows "failed", "canceled")<br>completed, abandoned: `TestFailureProofRefusesACompletedOrMarkedLeg` (rows "completed", "marked")<br>absent: `TestFailureProofRefusesBeforeAskingTheProvider` (rows "another organizer", "another charge", "another leg") | – |
| P49 `proveTerminalFailure` `api/partial_refund_failure_proof.go` | all eight: n/a, it reads a refund proof and no outcome | no charge reference, no proof capability: `TestFailureProofRefusesProviderEvidenceThatIsNotAProof` (rows "the charge has no provider reference", "the provider has no proof capability")<br>a proof with an unusable reference: none | failed refund: `TestFailureProofReturnsTheMatchingTerminalRefund` (rows "failed", "canceled"), `TestAbandonMarksTheLegAfterAProof` (rows "failed", "canceled", "255-byte reference")<br>contradicted proof: `TestFailureProofRefusesProviderEvidenceThatIsNotAProof` (rows "the stamped refund succeeded", "two refunds carry the stamp"), `TestAbandonRefusesProviderEvidenceThatIsNotAProof` (row "the stamped refund succeeded")<br>inconclusive proof: `TestFailureProofRefusesProviderEvidenceThatIsNotAProof` (rows "the stamped refund is pending", "no refund carries the stamp", "a different PaymentIntent", "a different amount", "a malformed listing", "an incomplete listing", "the provider is unavailable") |
| P50 `currentRefund` `psp/stripe.go` | refunded: `TestStripeRefundPostSuccessIsReReadFromTheCurrentRefund` (rows "the posted body has no currency and the current one has", "the current refund carries other money")<br>unknown: n/a, the refund mapping returns an error with it<br>authorized, captured, declined, timeout, voided, invalid_instrument: n/a, the re-read never returns it | a re-read that is not the refund: `TestStripeRefundPostSuccessIsReReadFromTheCurrentRefund` (rows "the re-read names another refund", "the re-read is not a refund object", "the re-read has no object type")<br>no refund id: `TestStripeRefundPostSuccessIsReReadFromTheCurrentRefund` (row "the posted success has no id")<br>an inconclusive re-read: `TestStripeRefundPostSuccessIsReReadFromTheCurrentRefund` (rows "the re-read fails", "the re-read answers a card error") | failed refund: `TestStripeRefundPostSuccessIsReReadFromTheCurrentRefund` (rows "the current refund failed", "the current refund was canceled")<br>pending refund: `TestStripeRefundPostSuccessIsReReadFromTheCurrentRefund` (row "the current refund is pending") |
| P51 `resolveRefund` `psp/stripe.go` | refunded: `TestStripeRefundResolvesExistingRefundInsteadOfResubmitting`, `TestStripeRefundResolvesAMatchOnALaterPage`<br>declined: none<br>unknown: n/a, the refund mapping returns an error with it<br>authorized, captured, timeout, voided, invalid_instrument: n/a, the refund mapping never returns it | absent: `TestStripeRefundResolutionIgnoresForeignRefunds`, `TestStripeRefundSucceeded`<br>our key on another PaymentIntent: `TestStripeRefundTreatsMismatchedEvidenceAsInconclusive`<br>our key with another amount: none<br>our key with another currency: none (shared with our key with another amount)<br>an unreadable listing: `TestStripeRefundDoesNotSubmitWhenTheListingFails`, `TestStripeDispatchDoesNotAdoptAMatchBeforeTheListingIsValid` | failed refund: `TestStripeRefundResolutionFailsClosedOnAFailedRefund`<br>pending refund: `TestStripeRefundResolutionSurfacesPendingWithoutResubmitting` |
| P52 `stripeRefund.classify` `psp/stripe.go` | all eight: n/a, it reads the identity and the money of a refund | a match: `TestStripeProveRefundFailureAcceptsAMatchingTerminalRefund` (rows "failed", "canceled")<br>another key, no key: `TestStripeProveRefundFailureRefusesEverythingElse` (rows "no refund carries the key", "the refund is unstamped")<br>other evidence under our key: `TestStripeProveRefundFailureRefusesEverythingElse` (rows "a different PaymentIntent", "a different amount", "a different currency")<br>no amount to compare: none | – |
| P53 `listRefunds` `psp/stripe.go` | all eight: n/a, it reads the listing and no refund status | a valid listing: `TestStripeListingAcceptsAnEmptyFirstAndFinalPage`, `TestStripeListingAcceptsAnUnstampedRefundWithEmptyMetadata`<br>a wrong entry: `TestStripeListingRefusesAMalformedListingForProofAndDispatch` (names "proof: " or "dispatch: ", then "a null stamp (beside a valid failed match for the proof, alone for dispatch)", "an entry whose object is a charge"), `TestStripeRefundTreatsIncompleteListPagesAsInconclusive` (rows "a null entry", "an entry with no metadata")<br>a repeated refund: `TestStripeListingRefusesAMalformedListingForProofAndDispatch` (names "proof: " or "dispatch: ", then "an older cursor repeated on the final page", "a repeated non-cursor id on the final page"), `TestStripeProveRefundFailureRefusesACursorThatDoesNotAdvance` (rows "the repeated page says more follow", "the repeated page is the last one")<br>a wrong empty page: `TestStripeListingRefusesAMalformedListingForProofAndDispatch` (names "proof: " or "dispatch: ", then "an empty final page after a page that promised more", "an empty continuation page that promises more", "an empty first page that promises more")<br>a listing that does not end: none<br>an incomplete page: `TestStripeRefundTreatsIncompleteListPagesAsInconclusive` (rows "missing has_more", "missing data", "not a list"), `TestStripeProveRefundFailureRefusesEverythingElse` (row "an incomplete page") | a failed read: `TestStripeRefundDoesNotSubmitWhenTheListingFails`<br>an unreadable page: `TestStripeProveRefundFailureRefusesEverythingElse` (row "a malformed page") |
| P54 `stripeRefundList.complete` `psp/stripe.go` | all eight: n/a, it reads the shape of a page | a complete page: `TestStripeListingAcceptsAnEmptyFirstAndFinalPage`<br>an incomplete page: `TestStripeRefundTreatsIncompleteListPagesAsInconclusive` (rows "missing has_more", "missing data", "not a list") | – |
| P55 `pspPartialRefundAbandon` (store answer after the proof) `api/partial_refund_abandon.go` | all eight: n/a, P30 reads the stored leg | the same marker: `TestAbandonRechecksTheLegAfterTheProvider` (row "a matching marker commits") | completed, changed, abandoned otherwise: `TestAbandonRechecksTheLegAfterTheProvider` (rows "the leg completes", "the charge reference changes", "the leg's provider key changes", "a contradictory marker commits")<br>absent: none |
| P56 `settlement_must_balance` (SQL trigger) `store/migrations/0004_settlement_ledger.sql` | captured: `TestCaptureAndSettlementCommitTogether`<br>authorized: `TestSettlementCannotAttachToANonCaptureFact`<br>declined: none (shared with authorized)<br>timeout: none (shared with authorized)<br>voided: none (shared with authorized)<br>refunded: none (shared with authorized)<br>invalid_instrument: none (shared with authorized)<br>unknown: n/a, it has no fact type | another total: `TestUnbalancedSettlementSetIsRefusedAtCommit`<br>another currency: `TestSettlementCurrencyMustMatchTheCapturedFact`<br>another organizer: none<br>another order: none (shared with another organizer)<br>an unknown fact: n/a, the foreign key refuses it first<br>an empty set: n/a, the trigger runs only after an insert | – |
| P57 `Fake.ProveRefundFailure` `psp/fake.go` | refunded: `TestFakeProveRefundFailureRefusesASucceededRefund`<br>authorized, captured, declined, timeout, unknown, voided, invalid_instrument: n/a, a recorded fake refund only succeeds or fails | absent, other money: `TestFakeProveRefundFailureRefusesEverythingElse` (rows "no charge reference", "no stamp", "a different charge reference", "no refund carries the stamp", "a different amount", "a different currency", "a non-positive amount") | failed refund: `TestFakeProveRefundFailureAcceptsItsOwnFailedRefund` |
| P58 `Fake.Refund` (which refund answers) `psp/fake.go` | all eight: n/a, P59 gives the outcome | an ordinary charge: `TestFakeOrdinaryChargeRefundStaysStatelessAndUnprovable`<br>a first refund, a second refund, a replay: `TestFakeFailOnceFailsTheFirstRefundAndReplaysIt`<br>a replay with other money: none | – |
| P59 `fakeRefund.result` `psp/fake.go` | refunded: `TestFakeProveRefundFailureRefusesASucceededRefund`<br>authorized, captured, declined, timeout, unknown, voided, invalid_instrument: n/a, a recorded fake refund only succeeds or fails | – | failed refund: `TestFakeFailOnceFailsTheFirstRefundAndReplaysIt` |
| P60 `LookupOperation` `store/store.go` | captured, declined, timeout, invalid_instrument: `TestAResolvedChargeReplaysTheSameAnswerAtTheLookupAndAtTheBind` (rows "captured", "declined", "timeout", "invalid_instrument")<br>authorized, unknown, voided, refunded: n/a, never a stored status | unresolved: `TestUnresolvedOperationReportsNoAmountEvidence`<br>absent: `TestOperationEvidenceIsScopedByOrganizerAndKey` (input "this organizer's read of a key that does not") | – |
| P61 `lookupCompensationTx` `store/store.go` | refunded: `TestRefundSupersededStatusPublishesTheStoredRefundConfirmation`<br>voided: `TestVoidSupersededStatusPublishesNoConfirmation`<br>authorized, captured, declined, timeout, unknown, invalid_instrument: n/a, a compensation is only a void or a refund | bound: `TestCompleteCompensationEnforcesTheConfirmationRule` (the lookup after the refused rows)<br>absent: `TestPSPCompensationFlow` (first status call)<br>completed before confirmations: `TestRefundSupersededStatusOmitsAMissingLegacyConfirmation` | – |
| P62 `lookupRefundLegTx` `store/refund_legs.go` | refunded: `TestCompleteRefundLegIsOnceOnly`, `TestLegacyCompletedRefundLegSurvivesMigration`<br>authorized, captured, declined, timeout, unknown, voided, invalid_instrument: n/a, a refund leg is only bound or refunded | bound: `TestRefundLegEvidenceReportsAmountCurrencyAndCompletion` (input "in-flight")<br>absent: `TestRefundLegEvidenceIsScopedByAllThreeKeys` (input "another organizer, both keys correct") | – |
| P63 `LookupRefundLegProofState` `store/refund_legs.go` | refunded: `TestFailureProofRefusesACompletedOrMarkedLeg` (row "completed")<br>authorized, captured, declined, timeout, unknown, voided, invalid_instrument: n/a, a refund leg is only bound or refunded | bound: `TestFailureProofReturnsTheMatchingTerminalRefund` (rows "failed", "canceled")<br>abandoned: `TestFailureProofRefusesACompletedOrMarkedLeg` (row "marked")<br>absent: `TestFailureProofRefusesBeforeAskingTheProvider` (row "another leg") | – |
| P64 `lockRefundLegForResult` `store/refund_legs.go` | all eight: n/a, it returns the stored leg status and does not read it | a stored leg: `TestCompleteRefundLegIsOnceOnly`<br>absent operation: none<br>absent leg: none (shared with absent operation) | – |
| P65 `Stripe.Status` (which object answers) `psp/stripe.go` | all eight: n/a, the raw mapping gives the outcome | a refund reference: `TestStripeStatusResolvesRefundRef`<br>a payment reference: `TestStripeStatusMapsState`<br>no reference: `TestStripeStatusReplaysUnderSameKey`<br>an answer for another refund: none (code gap: it accepts the answer, TKT-722)<br>an answer for another payment: none (code gap: it accepts the answer, TKT-722) | – |
| P66 `compensationBasis` `api/psp.go` | all eight: n/a, P6 reads the provider state | a void, a refund: `TestCompensationBasisFromStoredRow` | – |
| P67 `getOrderSettlement` `api/settlement.go` | all eight: n/a, it reads the settlement lines and no outcome | an order with lines: `TestFeeIncidenceChangesTheChargedTotalButNotTheFee` (the settlement read)<br>no lines: none<br>lines of another organizer: none (shared with no lines) | – |
| P68 `findFakeRefund` `psp/fake.go` | all eight: n/a, it selects a recorded refund by its key | a refund under the key: `TestFakeFailOnceFailsTheFirstRefundAndReplaysIt`<br>no refund under the key: `TestFakeProveRefundFailureRefusesEverythingElse` (row "no refund carries the stamp") | – |
| P69 `Stripe.Refund` (before the POST) `psp/stripe.go` | refunded: `TestStripeRefundResolvesExistingRefundInsteadOfResubmitting`<br>declined: none (shared with P51)<br>unknown: n/a, the refund mapping returns an error with it<br>authorized, captured, timeout, voided, invalid_instrument: n/a, the refund mapping never returns it | absent: `TestStripeRefundSucceeded`<br>a refund that is not ours: `TestStripeRefundResolutionIgnoresForeignRefunds`<br>our key on another PaymentIntent: `TestStripeRefundTreatsMismatchedEvidenceAsInconclusive`<br>an unreadable listing: `TestStripeRefundDoesNotSubmitWhenTheListingFails`, `TestStripeRefundTreatsIncompleteListPagesAsInconclusive` (rows "missing has_more", "missing data", "not a list", "more pages but empty", "a null entry", "an entry with no metadata"), `TestStripeNeverFollowsARedirect` (row "refund listing") | failed refund: `TestStripeRefundResolutionFailsClosedOnAFailedRefund`<br>pending refund: `TestStripeRefundResolutionSurfacesPendingWithoutResubmitting` |
| P70 `Stripe.Authorize` (which call after the confirmation) `psp/stripe.go` | authorized: `TestStripeAuthorizeConfirmsThenCaptures`<br>captured: `TestStripeAcceptsAResponseOfExactlyTheLimit` (the stub refuses a capture call)<br>declined: `TestStripeAuthorizeDeclineIsTerminal`<br>unknown: none<br>voided: none (shared with unknown)<br>timeout, refunded: n/a, a PaymentIntent never maps to it<br>invalid_instrument: n/a, it arrives as the refused-token failure | – | refused token: `TestStripeAuthorizeMapsAMissingPaymentMethod` (rows "payment_intent absent", "payment_intent null")<br>an error that is almost the refused token: `TestStripeAuthorizeMapsAMissingPaymentMethod` (rows "another status", "another type", "another code", "another param", "payment_intent present", "message is an object")<br>other provider error: `TestStripeRateLimitAndServerErrorsAreUnknown` (rows "rate limited", "server error", "bad gateway no envelope")<br>no complete answer: `TestStripeAuthorizeTransportFailureIsUnknown`, `TestStripeRefusesAnOversizeErrorEnvelopeAsUnknown`, `TestStripeNeverFollowsARedirect` (row "authorize 302 to a capture") |
| P71 `BindCompensation` (partial refund legs) `store/store.go` | all eight: n/a, it counts the refund legs and reads no outcome | no leg: `TestPSPCompensationFlow` (first refund)<br>a bound leg: `TestRefundLegAndWholeRefundAreMutuallyExclusive`, `TestBindCompensationDecidesUnderTheOperationRowLock`<br>an abandoned leg: `TestMarkedLegStillExcludesAWholeRefund`<br>a void beside a leg: `TestRefundLegAndWholeRefundAreMutuallyExclusive` | – |
| P72 `answerFromRecords` (resolved operation) `api/psp.go` | all eight: n/a, P3 reads the stored status | an answer from the record: `TestARefusedOperationAnswersFromTheRecord`<br>unresolved: `TestStatusResolvesAnUnresolvedFakeOKCharge`<br>a stored status that it does not know: `TestAStatusCallOnAnUnknownStatusStopsBeforeTheProvider` | – |
| P73 `charge` (refused bind) `api/server.go` | all eight: n/a, P24 reads the stored operation and P41 its status | another settlement plan: `TestALeaseRetryCannotSwapTheSettlementPlan`<br>a live lease: `TestAnAgedChargeNeverReachesTheProvider` (row "inside the window, live lease")<br>another request that bound the key first: `TestAnAgedOperationKeepsItsOtherAnswers` (row "another amount at the bind") | another store error: `TestAnAgedOperationKeepsItsOtherAnswers` (row "failed bind read") |
| P74 `missingPaymentMethod` `psp/stripe.go` | all eight: n/a, it reads a provider error only | – | a proven token refusal: `TestStripeAuthorizeMapsAMissingPaymentMethod` (rows "payment_intent absent", "payment_intent null")<br>an error that is almost that refusal: `TestStripeAuthorizeMapsAMissingPaymentMethod` (rows "another status", "another type", "another code", "another param", "payment_intent present", "message is an object")<br>a refusal after a second send: `TestStripeMissingPaymentMethodAfterAResendStaysUnknown` |
| P75 `pspPartialRefundAbandon` (marker after the proof) `api/partial_refund_abandon.go` | all eight: n/a, it reads the answer of P49 | – | a proven failed refund: `TestAbandonMarksTheLegAfterAProof` (rows "failed", "canceled", "255-byte reference")<br>a refused proof: `TestAbandonRefusesProviderEvidenceThatIsNotAProof` (rows "the stamped refund succeeded", "the stamped refund is pending", "no refund carries the stamp", "a malformed listing", "the provider is unavailable", "the provider has no proof capability"; a store call after the refusal adds a second answer to the body) |
| P76 `pspPartialRefundFailureProof` (provider call after the first read) `api/partial_refund_failure_proof.go` | all eight: n/a, it reads the answer of P48 | bound: `TestFailureProofReturnsTheMatchingTerminalRefund` (rows "failed", "canceled")<br>completed, abandoned: `TestFailureProofRefusesACompletedOrMarkedLeg` (rows "completed", "marked"; no provider call)<br>absent: `TestFailureProofRefusesBeforeAskingTheProvider` (rows "another organizer", "another charge", "another leg"; a proof after the refusal adds a second answer to the body) | – |
| P77 `pspPartialRefundFailureProof` (second read after the proof) `api/partial_refund_failure_proof.go` | all eight: n/a, it reads the answer of P49 | – | a proven failed refund: `TestFailureProofRechecksTheLegAfterTheProvider` (rows "the leg completes", "a marker commits", "the charge reference changes", "the leg's provider key changes")<br>a refused proof: `TestFailureProofRefusesProviderEvidenceThatIsNotAProof` (rows "the stamped refund succeeded", "two refunds carry the stamp", "the stamped refund is pending", "no refund carries the stamp", "a different PaymentIntent", "a different amount", "a malformed listing", "an incomplete listing", "the provider is unavailable", "the provider has no proof capability", "the charge has no provider reference"; a second read after the refusal adds a second answer to the body) |
| P78 `BindOperation` (provider key) `store/store.go` | all eight: n/a, it reads the stored key and no outcome | a stored key: `TestEachCreateSendsTheKeyOfItsFirstRequest` (rows "new operation, charge after the lease ends", "stored key of another form, charge after the lease ends")<br>no stored key: `TestEachCreateSendsTheKeyOfItsFirstRequest` (row "old operation, charge after the lease ends") | – |
| P79 `LookupOperation` (provider key) `store/store.go` | all eight: n/a, it reads the stored key and no outcome | a stored key: `TestEachCreateSendsTheKeyOfItsFirstRequest` (rows "new operation, status replay", "stored key of another form, status replay")<br>no stored key: `TestEachCreateSendsTheKeyOfItsFirstRequest` (row "old operation, status replay") | – |
| P80 `BindOperation` (reason of a refused lease) `store/store.go` | all eight: n/a, it reads whether a status exists and not which one | still unresolved: `TestAnAgedChargeNeverReachesTheProvider` (row "failed lookup, live lease")<br>a result that arrived during the bind: `TestAResultThatArrivesDuringTheBindIsNotAnExpiredWindow`<br>the same key in another organizer: `TestARefusedLeaseReadsOnlyItsOwnOperation` (rows "live lease, captured key of another organizer", "new capture, unresolved key of another organizer")<br>another key in the same organizer: `TestARefusedLeaseReadsOnlyItsOwnOperation` (rows "live lease, another captured key of the organizer", "new capture, another unresolved key of the organizer") | a failed read: `TestAnAgedOperationKeepsItsOtherAnswers` (row "failed read of a refused lease") |
| P81 `chargeExpired` `api/psp.go` | all eight: n/a, it reads the bind time and no outcome | inside the window: `TestAnAgedChargeNeverReachesTheProvider` (row "inside the window")<br>past the window: `TestAnAgedChargeNeverReachesTheProvider` (row "stored key")<br>no window: `TestAnAgedChargeNeverReachesTheProvider` (row "no window")<br>past the window with a provider reference: `TestAnAgedChargeNeverReachesTheProvider` (rows "reference", "live lease and reference") | – |
| P82 `charge` (age before the bind) `api/server.go` | all eight: n/a, P41 reads the stored status first | too old: `TestAnAgedChargeNeverReachesTheProvider` (rows "stored key", "no stored key and no digest", "reference", "live lease", "live lease and reference"; no bind read)<br>an old result: `TestAnAgedOperationKeepsItsOtherAnswers` (row "captured")<br>another request under the key: `TestAnAgedOperationKeepsItsOtherAnswers` (row "another amount") | – |
| P83 `charge` (age after the bind) `api/server.go` | all eight: n/a, P24 reads the stored status first | too old: `TestAnAgedChargeNeverReachesTheProvider` (rows "failed lookup", "failed lookup, no stored key", "failed lookup, reference", "failed lookup, no stored key and no digest")<br>too old after a wait: `TestAChargeThatWaitsForTheBindReadsTheClockAfterIt` (row "the bind takes the lease")<br>an old result: `TestAnAgedOperationKeepsItsOtherAnswers` (row "captured, failed lookup") | – |
| P84 `charge` (age after a refused lease) `api/server.go` | all eight: n/a, P80 reads if a status exists | too old: `TestAnAgedChargeNeverReachesTheProvider` (row "failed lookup, live lease")<br>too old after a wait: `TestAChargeThatWaitsForTheBindReadsTheClockAfterIt` (row "another attempt takes the lease")<br>inside the window: `TestAnAgedChargeNeverReachesTheProvider` (rows "inside the window, live lease", "inside the window, failed lookup and live lease")<br>another refusal: `TestAnAgedOperationKeepsItsOtherAnswers` (rows "another amount at the bind", "another settlement plan") | another store error: `TestAnAgedOperationKeepsItsOtherAnswers` (row "failed bind read") |
| P85 `CompleteCapture` `store/capture.go` | captured, authorized: `TestCompleteCaptureAcceptsEarlierEvidence` (names "captured", "authorized", as the stored state)<br>declined, timeout, voided: `TestCompleteCaptureRefusesAnOperationThatIsNotAnOpenCharge` (rows "a declined state", "a timeout state", "a voided state")<br>unknown, refunded, invalid_instrument: n/a, never a provider state | the same capture already recorded: `TestCompleteCaptureWritesTheWholeRecordOnce`<br>another result: `TestCompleteCaptureRefusesAnOperationThatIsNotAnOpenCharge` (row "another result")<br>another result that commits during the wait: `TestCompleteCaptureWaitsForAResultInProgress`<br>absent: `TestCompleteCaptureRefusesAnOperationThatIsNotAnOpenCharge` (row "no operation")<br>no plan or no request data: `TestCompleteCaptureRefusesAnOperationThatIsNotAnOpenCharge` (rows "no plan", "no order", "no buyer", "no amount", "no currency")<br>no plan, but the fact exists: `TestCompleteCaptureResolvesAnOperationThatIsAlreadyJournaled` | – |
| P86 `recordStatus` `api/psp.go` | captured: `TestACaptureThatStatusResolvesIsJournaledAndSettled`<br>authorized: `TestPSPCompensationFlow` (status of the auth-hold charge)<br>declined, timeout, voided: none (shared with P8)<br>unknown, refunded, invalid_instrument: n/a, its caller never gives it one | a stored state that a capture must not replace: `TestALateCaptureAnswerDoesNotReplaceAStoredState`<br>no stored plan: `TestACaptureWithoutAStoredPlanIsReportedAndCanStillSettle` | a failed write: `TestAFailedCaptureWriteLeavesNoPartOfTheRecord` (name "status") |
| P87 `recordCapture` `api/server.go` | all eight: n/a, P13 selects the capture | a capture that a status call recorded first: `TestAStatusDuringAChargeRecordsTheCaptureOnce` | a failed write: `TestAFailedCaptureWriteLeavesNoPartOfTheRecord` (name "charge") |
| P88 `ListUnjournaledCaptures` `store/capture.go` | captured: `TestACaptureWithoutAStoredPlanIsReportedAndCanStillSettle` (the report after the status call)<br>all others: n/a, it reads the captured amount and no outcome | no captured amount: `TestACaptureWithoutAStoredPlanIsReportedAndCanStillSettle` (the report before the status call)<br>resolved: `TestACaptureWithoutAStoredPlanIsReportedAndCanStillSettle` (the report after the repeated charge)<br>unresolved with a journal fact: `TestCompleteCaptureResolvesAnOperationThatIsAlreadyJournaled`<br>a row that can or cannot be repaired: `TestTheReportOffersARepairOnlyForACompleteRow` (all rows) | – |
| P89 `settleRecoveredCaptures` `cmd/payments/main.go` | all eight: n/a, P88 reads the evidence and P85 writes the capture | a row that can be repaired: `TestRecoveredCaptureCommands` (in `smoke/`)<br>a row that cannot: none | a failed write: none |

#### Commerce

Paths are under `services/commerce/internal/`, and `cmd/` paths are under `services/commerce/`.

| Reader | Normalized outcomes | Evidence states | Typed failures |
|---|---|---|---|
| C1 `Reader.Operation` (owner and kind) `peerevidence/reader.go` | captured, declined, timeout, invalid_instrument: `TestOperationReadsOnlyProducerAnswers` (inputs "captured and confirmed", "declined", "timeout", "refused token")<br>authorized, unknown, voided, refunded: n/a, C55 refuses it | absent: `TestOperationReadsOnlyProducerAnswers` (inputs "absent")<br>unresolved: `TestOperationReadsOnlyProducerAnswers` (inputs "unresolved", "unresolved with a deadline", "unresolved with a capture")<br>an answer that breaks a rule: `TestOperationReadsOnlyProducerAnswers` (inputs "unknown status", "declined with a capture") | another order: `TestOperationReadsOnlyProducerAnswers` (inputs "another order") |
| C2 `HTTPClients.Status` (answer) `recovery/clients.go` | captured: `TestPSPStatusDecodesEvidence`<br>invalid_instrument: `TestRecoveryFinishesAnInvalidInstrumentOrder` (rows "created, refused after the operation read", "reconciliation_required")<br>authorized: none<br>declined: none (shared with authorized)<br>timeout: none (shared with authorized)<br>unknown: none (shared with authorized)<br>voided: none (shared with authorized)<br>refunded: none (shared with authorized) | a wrong shape: `TestPSPStatusMalformed200IsAnError` (rows "cut object", "duplicate member", "undeclared member")<br>an answer without outcome: none (code gap: it accepts the answer, TKT-721)<br>an answer without authorized_amount: none (code gap: it accepts the answer, TKT-721)<br>an answer without captured_amount: none (code gap: it accepts the answer, TKT-721)<br>an answer without currency: none (code gap: it accepts the answer, TKT-721)<br>a missing or null flag: `TestAnIncompleteStatusAnswerChangesNothing` (names order status "created" or "reconciliation_required", "/", each of the eight outcomes, "/", flag "terminal_no_side_effect", "captured" or "authorized", then " " and "missing" or "null")<br>a contradiction: `TestStatusRejectsContradictoryEvidence` (rows "declined but captured", "authorized but captured", "authorized without authorized money") | 404, 409, 502: `TestPSPStatusMapping` (rows "missing operation is inconsistent state", "expired replay window parks", "still ambiguous retries")<br>another HTTP status: none |
| C3 `resolveCreated` (operation status) `recovery/runner.go` | captured: `TestCreatedResolvedCapturedConfirmsAndCompletes`<br>declined, timeout, invalid_instrument: `TestCreatedResolvedTerminalFailureRecordsOutcomeThenReleases` (rows "declined", "timeout", "invalid_instrument")<br>authorized, unknown, voided, refunded: n/a, C55 refuses it | absent: `TestCreatedWithNoOperationIsNotAttemptedThenReleased`<br>unresolved: `TestUnresolvedOperationStatusDecisionTable` (names "created" or "payment_unknown", then "/unknown retries without acting")<br>no owner: `TestAMissingOwnerIsRetried` (row "created")<br>a status that it does not know: `TestAPaymentsValueStaysOutOfTheStoredCause` (row "unrecognized operation status") | another order: `TestAnotherOrdersOperationIsParkedAndNeverActedOn` (rows "created", "payment_unknown", "zero-total created", "zero-total confirmation_pending"), `TestRecoveryNeverActsOnAnotherOrdersPayment` (rows "a: captured, hold confirmable", "c: authorized")<br>a failed read: `TestLookupFailureIsNotTreatedAsNoOperation` |
| C4 `actOnProviderStatus` `recovery/runner.go` | captured, authorized, voided, refunded, unknown: `TestUnresolvedOperationStatusDecisionTable` (names "created" or "payment_unknown", then "/captured confirms and completes", "/authorized voids before releasing", "/voided records no_side_effect without compensating", "/refunded finishes as a refunded order" or "/unknown retries without acting")<br>declined, timeout, invalid_instrument: `TestUnresolvedOperationStatusDecisionTable` (names "created" or "payment_unknown", then "/", then "declined", "timeout" or "invalid_instrument", then " records the exact outcome") | an outcome that it does not know: `TestAPaymentsValueStaysOutOfTheStoredCause` (row "unrecognized outcome from created") | a failed void: none |
| C5 `resolveReconciliation` (outcome and captured amount) `recovery/runner.go` | captured: `TestReconciliationRequiredRefundsCapturedMoney`, `TestCapturedOrderWithGoneClaimIsRefundedSamePass`<br>invalid_instrument: `TestTheReconciliationEntryLookupDecidesBeforeStatus` (row "own operation, refused token")<br>authorized: none (shared with C4)<br>declined: none (shared with C4)<br>timeout: none (shared with C4)<br>voided: none (shared with C4)<br>refunded: none (shared with C4)<br>unknown: none (shared with C4) | captured with amount 0: `TestAnOwnedOperationWithoutACaptureAmountParksInOnePass`<br>an outcome that it does not know: `TestAPaymentsValueStaysOutOfTheStoredCause` (row "unrecognized outcome from reconciliation_required") | – |
| C6 `HTTPClients.compensate` (200 answer) `recovery/clients.go` | voided, refunded: `TestCompensationMapping` (rows "void", "refund")<br>authorized, captured, declined, timeout, unknown, invalid_instrument: n/a, Payments never writes it in this answer | another status or none: `TestCompensationMapping` (after the rows: an empty object, "pending" and "voided" to a refund, then an unknown status to a void and a refund)<br>a 200 without a fact id: none (code gap: it accepts the answer, TKT-721)<br>a 200 without replay: none (code gap: it accepts the answer, TKT-721)<br>an undeclared or duplicate member: none (code gap: it accepts the answer, TKT-721)<br>content after the answer: `TestCompensationRejectsTrailingContent` (the subtest name is the body: a refunded answer, then the text garbage, a second value, a closing brace, a closing bracket, or a closing brace and a second value)<br>a cut answer: `TestRecoveryRefusesACutAnswer` (names "Void" or "Refund", a space, then 200)<br>a redirect: `TestRecoveryNeverFollowsARedirect` (names "Void" or "Refund", then " to a " and 200) | – |
| C7 `resumeRelease` (recorded outcome) `recovery/runner.go` | declined, timeout, invalid_instrument: `TestAnotherOrdersOperationIsParkedAndNeverActedOn` (rows "release_pending, declined", "release_pending, timeout", "release_pending, invalid_instrument")<br>authorized, captured, unknown, voided, refunded: n/a, C64 refuses to record it | no side effect: `TestAnotherOrdersOperationIsParkedAndNeverActedOn` (row "release_pending, no_side_effect")<br>not attempted: `TestAReleaseResumesOnOwnOrAbsentEvidenceOnly` (row "not_attempted") | – |
| C8 `RecordTerminalOutcome` `store/recovery.go` | all eight: n/a, C64 reads the outcome | an outcome that is already recorded: `TestOutcomeWriteThatChangesNothingIsAConflict`<br>an outcome that is already recorded, reconciliation_required: `TestAnUnparkedOrderWithAnOutcomeCanFinish`<br>a stale claim: `TestStaleClaimantCannotRecordAnOutcome`<br>reconciliation_required: `TestTerminalOutcomeIsRecordableFromReconciliationRequired`<br>an order in another status: none<br>an outcome that cannot be recorded: `TestOnlyProvenOutcomesAreRecordable` (inputs "unknown", "captured", "network_error") | – |
| C9 `Service.charge` (200, 402 and 408 answers) `checkout/service.go` | captured, declined, timeout: `TestCheckoutSuccessDeclineAndRecovery` (steps "order-success", "order-decline", "order-timeout")<br>invalid_instrument: n/a, C65 reads it<br>authorized, unknown, voided, refunded: n/a, Payments answers 500 for it | a 200 without a capture: `TestA200WithoutACaptureIsPaymentUnknown` (rows "the status of a refused token", "an empty object")<br>a 402 whose body does not say declined: none (code gap: it releases the hold, TKT-721)<br>a 402 without a payment id or replay: none (code gap: it releases the hold, TKT-721)<br>a 408 whose body does not say timeout: none (code gap: it releases the hold, TKT-721)<br>a 408 without a payment id or replay: none (code gap: it releases the hold, TKT-721) | – |
| C10 `classify` `checkout/service.go` | captured: `TestClassifyCoversTheStatusVocabulary` (key "completed")<br>declined, timeout, refunded, invalid_instrument: `TestClassifyCoversTheStatusVocabulary` (keys "declined", "timeout", "refunded", "invalid_instrument")<br>authorized, unknown, voided: n/a, not an order status | each other order status: `TestClassifyCoversTheStatusVocabulary` (the other keys) | – |
| C11 `Service.charge` (answer to the charge) `exchanges/money.go` | captured: `TestAnExchangeUpgradeChargesTheSuppliedInstrument`<br>declined, timeout, invalid_instrument: `TestARefusedUpgradeCanBePaidWithAnotherCard` (names "declined", "timeout", "invalid_instrument")<br>authorized, unknown, voided, refunded: n/a, Payments answers 500 for it | a 200 without a capture: `TestAnUpgradeIsNotSettledByA200WithoutACapture` (row "200 without a capture") | a 409: `TestAnUpgradeIsNotSettledByA200WithoutACapture` (row "plain 409")<br>a 500: `TestAnUpgradeIsNotSettledByA200WithoutACapture` (row "plain 500")<br>no complete answer: none (shared with a 500) |
| C12 `Service.moveDifference` (downgrade refund) `exchanges/money.go` | refunded: `TestDocumentedOperationHappyPathDrivers` (the downgrade exchange, with the real Payments)<br>authorized, captured, declined, timeout, unknown, voided, invalid_instrument: n/a, Payments never writes it in this answer | a 200 with another status or none: none (code gap: it settles the exchange, TKT-721)<br>a 200 with another amount or currency: none (code gap: it settles the exchange, TKT-721)<br>a 200 without a fact id: none (code gap: it settles the exchange, TKT-721)<br>a 200 without replay: none (code gap: it settles the exchange, TKT-721)<br>a 200 with an undeclared or duplicate member: none (code gap: it settles the exchange, TKT-721) | failed refund: `TestDowngradeProviderTerminalRefundIsReported`, `TestDowngradeRepeatAfterTerminal422ReusesTheOriginalKeys`<br>a 409: none<br>a 502: none<br>no complete answer: none (shared with a 502) |
| C13 `refundPayment` (200 answer) `refunds/service.go` | refunded: `TestBackofficeRefundMovesMoneyAndReportsCommercesResult` (one case; the loops compare the page text)<br>authorized, captured, declined, timeout, unknown, voided, invalid_instrument: n/a, Payments never writes it in this answer | a 200 with another status or none: none (code gap: it completes the refund, TKT-721)<br>a 200 with another amount or currency: none (code gap: it completes the refund, TKT-721)<br>a 200 without replay: none (code gap: it completes the refund, TKT-721)<br>a 200 with an undeclared or duplicate member: none (code gap: it completes the refund, TKT-721)<br>a 200 without a fact id: none<br>a 200 that is not readable: none (shared with a 200 without a fact id) | – |
| C14 `HTTPPayments.LookupChargeOperation` `exchangeunwind/client.go` | captured: `TestACapturedOperationIsPresence` (rows "resolved", "unresolved with a capture")<br>declined, timeout, invalid_instrument: `TestARecordedRefusalIsRefused` (inputs "declined", "timeout", "invalid_instrument")<br>authorized, unknown, voided, refunded: n/a, C55 refuses it | unresolved, captured without money (both with the mark of incomplete evidence), another status: `TestA200WithoutCaptureEvidenceIsIndeterminate` (rows "bound but unresolved", "captured without its amount", "resolved without a known status")<br>absent: `TestA404IsTheProofOfAbsenceForACharge`<br>other 404: `TestAnyOther404IsIndeterminate` (names "charge operation", then " ", then "generic", "without a body" or "of the other endpoint") | another order: `TestA200WithoutCaptureEvidenceIsIndeterminate` (row "another order's capture")<br>a failed read: `TestAServerErrorIsIndeterminate`, `TestATransportFailureIsIndeterminate`, `TestARedirectIsIndeterminateAndIsNotFollowed` (names "charge operation", a space, then 302 or 307) |
| C15 `verifyDeltaEvidence` (upgrade charge) `exchangeabandon/service.go` | captured: `TestAbandonAnUpgradeRefundsTheDeltaReturnsTheTargetAndJournals` (one case; the loop compares the call order)<br>declined: `TestDeltaEvidenceThatDisagreesStopsBeforeTheReservation` (row "upgrade capture declined")<br>timeout: none (shared with declined)<br>invalid_instrument: none (shared with declined)<br>authorized, unknown, voided, refunded: n/a, C55 refuses it | unresolved: `TestDeltaEvidenceThatDisagreesStopsBeforeTheReservation` (row "upgrade capture unresolved")<br>an absent charge, a regression control: `TestDeltaEvidenceThatDisagreesStopsBeforeTheReservation` (row "upgrade capture under another key")<br>the absence condition alone: n/a, an absent answer is also unresolved and has no status and no money, so the other conditions already refuse it<br>other captured money or none: `TestDeltaEvidenceThatDisagreesStopsBeforeTheReservation` (rows "upgrade capture of another amount", "upgrade capture in another currency", "upgrade capture without captured amount")<br>an unreadable answer: `TestContradictoryEvidenceStopsBeforeTheReservation` (rows "delta capture with a duplicate field", "delta capture with a case variant", "delta capture with a null confirmation pair") | another order: none |
| C16 `HTTPPayments.ProveRefundFailure` `refundoutcome/client.go` | all eight: n/a, it reads a refund proof and no outcome | – | failed refund: `TestEvidenceAcceptsWhatPaymentsWrites` (row "control")<br>refused proof: `TestHTTPPaymentsClassifiesEveryOtherAnswer` (rows "no such leg", "conclusive refusal")<br>unavailable proof: `TestHTTPPaymentsClassifiesEveryOtherAnswer` (rows "inconclusive provider", "payments fault", "bad request", "bad credential", "transport failure"), `TestProofClientRefusesARedirect` (names 301, 302, 303, 307 or 308, a space, then "constructor" or "injected client") |
| C17 `Reader.RefundLeg` (kind) `peerevidence/reader.go` | all eight: n/a, it reads the refund leg and no outcome | completed, bound, absent: `TestRefundLegReadsTheScopedLeg` (the steps before the loop)<br>an answer that breaks a rule: `TestAnImpossibleRefundLegIsIndeterminate` (rows "no completed", "no amount", "no currency", "bound with a confirmed amount", "confirmed with another amount") | – |
| C18 `HTTPPayments.LookupRefundLeg` `exchangeunwind/client.go` | all eight: n/a, it reads the refund leg and no outcome | completed: `TestACompletedRefundLegIsPresence` (rows "confirmed", "completed before payments recorded confirmations")<br>bound (with the mark of incomplete evidence): `TestAnUncompletedRefundLegIsIndeterminateNotAbsent`<br>absent: `TestTheRefundLegReadSendsBothKeysToTheRefundLegEndpoint`<br>other 404: `TestAnyOther404IsIndeterminate` (names "refund leg", then " ", then "generic", "without a body" or "of the other endpoint") | a failed read: `TestARedirectIsIndeterminateAndIsNotFollowed` (names "refund leg", a space, then 302 or 307) |
| C19 `Service.resume` `exchanges/settlement.go` | all eight: n/a, C14 and C18 read it first | absent: `TestPreProviderBasisResumeRechecksAdmission` (one case; the loop counts the calls), `TestPreProviderDowngradeResumeAsksEvidenceWithTheSourceKey`<br>a downgrade with present, indeterminate or a generic 404: `TestBasisResumeSkipsAdmissionUnlessPaymentsProvesNoMovement` (rows "present", "indeterminate", "generic 404")<br>an upgrade with a capture, or with one without an amount: `TestACaptureSettlesForAUsedSource` (rows "present", "captured without an amount")<br>an upgrade of another order: `TestAnUpgradeNeedsKnownEvidence` (row "another order's capture")<br>settlement started: `TestBasisResumeWithSettlingMarkerSkipsEvidenceAndAdmission`<br>an upgrade after a refused charge: `TestTheNextCardIsNotChargedForAnAdmittedSource`<br>a recorded refusal before the next attempt: `TestAnExchangeNeverTakesTheClaimOfAReservation` (row "admission_answers_first/refused_charge") | a failed read for an upgrade: `TestAnUpgradeNeedsKnownEvidence` (rows "lost refusal", "advanced counter")<br>no reader: `TestAnUpgradeNeedsKnownEvidence` (row "nil reader") |
| C20 `inspectReplacementRefunds` (refund status) `exchangeabandon/service.go` | all eight: n/a, it reads the local refund and no outcome | completed: `TestReplacementRefundsDecideTheReservation` (row "a completed refund refuses")<br>pending: `TestReplacementRefundsDecideTheReservation` (row "a pending refund with a conclusive 404 proceeds and stays pending") | – |
| C21 `refundDelta` (stored leg) `exchangeabandon/service.go` | all eight: n/a, it reads the refund leg and no outcome | absent: `TestAbandonAnUpgradeRefundsTheDeltaReturnsTheTargetAndJournals` (one case; the loop compares the call order)<br>a stored leg with the same money: `TestAnInterruptedAbandonmentResumesFromItsRecordedProgress` (rows "after the payments bind", "after payments completed the refund, before Commerce recorded it")<br>a stored leg with other money: `TestAnAbandonmentLegOfAnotherAmountStopsBeforeThePost` (rows "another amount", "another currency")<br>a stored leg with another confirmation: none (shared with a stored leg with other money) | – |
| C22 `IsChargeRefusal` `peerevidence/charge.go` | invalid_instrument: `TestChargeRefusal` (row "coded")<br>authorized, captured, declined, timeout, unknown, voided, refunded: n/a, Payments never writes it with a 400 | a body that is not the refusal: `TestChargeRefusal` (rows "missing error", "null error", "other error", "missing code", "other code", "duplicate code", "case alias", "unknown member", "trailing content") | – |
| C23 `IsChargeCapture` `peerevidence/charge.go` | captured: `TestChargeCapture` (rows "fresh capture", "replayed capture")<br>invalid_instrument: `TestChargeCapture` (row "older build, refused token")<br>declined: none (shared with invalid_instrument)<br>timeout: none (shared with invalid_instrument)<br>authorized, unknown, voided, refunded: n/a, Payments never writes it with a 200 | a body without its evidence: `TestChargeCapture` (rows "missing status", "null status", "missing payment id", "null payment id", "malformed payment id", "missing replay", "null replay", "null sequence", "unknown member", "trailing content", "empty body") | – |
| C24 `HTTPClients.LookupOperation` `recovery/clients.go` | captured, invalid_instrument: `TestLookupOperationDistinguishesAbsenceFromFailure` (rows "a captured operation is found", "a refused token is found")<br>declined: none (shared with captured)<br>timeout: none (shared with captured)<br>authorized, unknown, voided, refunded: n/a, C55 refuses it | absent, other 404: `TestLookupOperationDistinguishesAbsenceFromFailure` (rows "the endpoint's own 404 is absence", "generic 404", "404 without a body", "404 of another endpoint")<br>unresolved: `TestLookupOperationParsesDeadline` | a failed read: `TestLookupOperationDistinguishesAbsenceFromFailure` (rows "500", "declined with a capture", "a body without order_id") |
| C25 `Runner.drive` `recovery/runner.go` | all eight: n/a, it reads the order status and whether an outcome is recorded | confirmation pending: `TestConfirmationPendingConfirmsAndCompletes`<br>a recorded outcome: `TestReleasePendingReusesTheRecordedOutcome`<br>no recorded outcome: `TestReleasePendingWithoutOutcomeFailsRatherThanGuess`<br>an order status that it does not know: `TestUnrecoverableStatusIsHandedBack` | – |
| C26 `resolveQueuedCompensation` `recovery/runner.go` | all eight: n/a, it reads whether the operation exists and who owns it | own operation, absent: `TestTheReconciliationEntryLookupDecidesBeforeStatus` (rows "own operation, refused token", "no operation")<br>absent, and recorded as never charged: `TestAnUnparkedOrderThatWasNeverChargedIsReleased`<br>no owner: `TestAMissingOwnerIsRetried` (row "reconciliation_required") | another order: `TestAnotherOrdersOperationIsParkedAndNeverActedOn` (row "reconciliation_required")<br>a failed read: `TestTheReconciliationEntryLookupDecidesBeforeStatus` (row "failed read") |
| C27 `resolveZeroCreated` `recovery/runner.go` | all eight: n/a, it runs only when no operation exists | absent with an intent fact, absent without one: `TestZeroCreatedWithNoOperationAndAnIntentFactIsCompletedNotReleased`, `TestZeroCreatedWithNoOperationAndNoIntentFactIsNotAttemptedThenReleased` | a failed fact read: `TestZeroCompletionTransientFailuresRetryWithoutReleasing` (row "intent read") |
| C28 `resolveWithProviderStatus` `recovery/runner.go` | all eight: n/a, C4 decides from it | the replay deadline passed, not passed: `TestExpiredReplayDeadlineParksWithoutCallingStatus`, `TestWithinWindowUnresolvedOperationCallsStatus` | replay window expired: `TestStatusReplayExpired409ParksInOnePass`<br>operation not found: none<br>other error: `TestAnUnresolvedStatusAnswerChangesNothing` (subtests "created", "payment_unknown") |
| C29 `TerminalStatus` `store/recovery.go` | declined: `TestRecordedOutcomeSurvivesForTheNextPass`<br>invalid_instrument: `TestNoSideEffectPresentsAsTimeoutButStaysDistinguishable` (key "invalid_instrument")<br>timeout: none (shared with not attempted)<br>authorized, captured, unknown, voided, refunded: n/a, C64 refuses it or no caller passes it | not attempted: `TestNotAttemptedPresentsAsTimeoutButStaysDistinguishable`<br>no side effect: `TestNoSideEffectPresentsAsTimeoutButStaysDistinguishable` (key "no_side_effect") | – |
| C30 `Service.charge` (409) `checkout/service.go` | all eight: n/a, it reads the HTTP status only | – | a plain 409: `TestAnExpiredChargeWindowAwaitsReconciliation` (row "plain 409")<br>a 400: n/a, C65 has it |
| C31 `chargeAnswer` `checkout/service.go` | declined: none<br>timeout: none (shared with declined)<br>authorized, captured, unknown, voided, refunded, invalid_instrument: n/a, Payments never writes it with a 402 or a 408 | a body without an outcome, the HTTP status answers: `TestChargeAnswerShowsOnlyTheStatusAndTheReplay`<br>an undeclared member, not copied to the buyer: `TestChargeAnswerShowsOnlyTheStatusAndTheReplay`<br>a body with another status: none (code gap: it copies the status to the buyer, TKT-721) | – |
| C32 `writeCheckout` `api/server.go` | all eight: n/a, it reads the outcome of the checkout service | each outcome has one code and body: `TestEachCheckoutOutcomeHasItsAnswer` | – |
| C33 `Service.stored` (after a lost write) `checkout/service.go` | the same function as C66, which has the statuses | release_pending: `TestParkedReleasePendingGetsTheSameAnswerFromBothPaths` (rows "parked", "unparked")<br>a refused token: `TestCheckoutAfterALostInvalidInstrumentWrite` (rows "a: recovery finished the order", "b: the order needs reconciliation before the outcome") | – |
| C34 `providerRefundFailure` `exchanges/money.go` | all eight: n/a, it reads a typed failure only | – | failed refund: `TestDowngradeProviderTerminalRefundIsReported`, `TestDowngradeRepeatAfterTerminal422ReusesTheOriginalKeys`<br>a wrong 422, another HTTP status: `TestExchangeProviderRefundFailureRequiresValidTerminalBody` (rows "wrong code", "missing reference", "malformed", "wrong status")<br>a 422 without the error text: none (code gap: it reads it as a failed refund, TKT-721)<br>a 422 with an undeclared or duplicate member: none (code gap: it reads it as a failed refund, TKT-721) |
| C35 `Service.settle` `exchanges/settlement.go` | all eight: n/a, C11 and C12 read it first | – | failed refund: `TestDowngradeProviderTerminalRefundIsReported`<br>no instrument: `TestARepeatedUpgradeStillNeedsACard`<br>refused charge: `TestARefusedUpgradeCanBePaidWithAnotherCard`<br>expired charge window: `TestAnUpgradeIsNotSettledByA200WithoutACapture` (row "coded 409")<br>other error: `TestAnUpgradeIsNotSettledByA200WithoutACapture` (row "200 without a capture") |
| C36 `exchangeProblem` `api/exchanges.go` | all eight: n/a, it reads a typed failure only | – | failed refund: `TestEachExchangeErrorHasItsAnswer` (row "provider terminal refusal")<br>other error: `TestEachExchangeErrorHasItsAnswer` (row "anything else")<br>not exchangeable, another request under the key, another currency, an unknown order: `TestEachExchangeErrorHasItsAnswer` (rows "not exchangeable", "key reused", "currency mismatch", "unknown order")<br>an owned target: `TestEachExchangeErrorHasItsAnswer` (row "owned target")<br>a settlement that did not start: `TestEachExchangeErrorHasItsAnswer`<br>the replacement order of an exchange: `TestEachExchangeErrorHasItsAnswer` |
| C37 `Evidence` `exchangeunwind/service.go` | all eight: n/a, C14 and C18 read it first | no basis, no difference: `TestAnExchangeWithNoBasisAsksPaymentsNothing`, `TestAnEvenExchangeAsksPaymentsNothing`<br>upgrade, downgrade: `TestAnUpgradeIsAskedAboutAtTheOperationsEndpoint`, `TestAnUpgradeIsAskedAboutItsCurrentAttempt`, `TestADowngradeIsAskedAboutAtTheRefundLegEndpointWithBothKeys` | a failed read: `TestAPaymentsErrorIsIndeterminateNeverAbsent` |
| C38 `Service.Unwind` `exchangeunwind/service.go` | all eight: n/a, C14 and C18 read it first | absent: `TestATerminalTargetClaimBeforeFinalizeWedgesTheExchangeAndIsUnwound`<br>refused: `TestARefusedUpgradeCanBeUnwound` (name "lost refusal")<br>present: `TestAnExchangeChargedThenReleasedIsWedgedWithTheBuyerPaid`, `TestADowngradeReleasedAfterItsRefundLegIsRefusedByTheUnwind`<br>indeterminate: none | a failed read: none |
| C39 `HTTPAbandoner.AbandonRefundLeg` `refundoutcome/client.go` | all eight: n/a, it reads a refund proof and no outcome | – | failed refund: `TestEvidenceAcceptsWhatPaymentsWrites` (row "control"), `TestHTTPAbandonerPostsOneScopedAbandon` (one case; the loop compares the request)<br>refused: `TestHTTPAbandonerClassifiesEveryAnswer` (rows "no such leg", "leg completed")<br>uncertain answer: `TestHTTPAbandonerClassifiesEveryAnswer` (rows "provider inconclusive", "server error", "bad request", "unauthorized", "200 not the declared shape", "200 with trailing content", "200 with an unknown field", "transport failure"), `TestAbandonClientRefusesARedirect` (names 301, 302, 303, 307 or 308, a space, then "constructor" or "injected client") |
| C40 `RecordRefundedOutside` (proof answer) `refundoutcome/service.go` | all eight: n/a, it reads a refund proof and no outcome | a proof for other money: `TestRefundedOutsideRefusesWithoutAValidProof` (rows "the proof is for a different amount", "the proof is for a different currency") | failed refund: `TestRefundedOutsideRecordsAfterAReadOnlyProof`<br>refused proof: `TestRefundedOutsideRefusesWithoutAValidProof` (rows "payments completed the leg", "payments holds an abandonment marker", "payments has no such leg")<br>unavailable proof: `TestRefundedOutsideRefusesWithoutAValidProof` (row "the provider is inconclusive"), `TestRefundedOutsideRecordsNothingOnARedirectOrInvalidProof` (rows "302 to another host", "307 to another host", "duplicate amount", "case-variant currency", "256-byte reference", "null reference", "trailing second answer") |
| C41 `RecordAbandoned` (Payments answer) `refundoutcome/service.go` | all eight: n/a, it reads a refund proof and no outcome | a proof for another amount: `TestAbandonedRefusesEvidenceForOtherMoney`<br>a proof in another currency: none (shared with a proof for another amount) | failed refund: `TestAbandonedRecordsAfterPaymentsMarksTheLeg`<br>refused: `TestAbandonedRefusalKeepsTheReservationPending` (rows "404", "409")<br>uncertain answer: `TestAbandonedStaysPendingOnARedirectOrInvalidAnswer` (names "307 to another host", "308 to another host", or "marker committed, " then "duplicate amount", "case-variant currency", "256-byte reference", "null reference" or "trailing second answer") |
| C42 `HTTP.ChargeOperation` `exchangeabandon/client.go` | captured: `TestChargeOperationReadsTheScopedKey`<br>declined: none (shared with captured)<br>timeout: none (shared with captured)<br>invalid_instrument: none (shared with captured)<br>authorized, unknown, voided, refunded: n/a, C55 refuses it | unresolved, absent: `TestChargeOperationReadsTheScopedKey` | another order, a contradiction: `TestAbandonmentReadsRefuseImpossibleEvidence` (rows "another order's capture", "declined with a capture") |
| C43 `HTTP.RefundLeg` `exchangeabandon/client.go` | all eight: n/a, it reads the refund leg and no outcome | completed, bound, absent: `TestRefundLegReadsTheScopedLeg` (the steps before the loop) | a failed read: `TestRefundLegReadsTheScopedLeg` (inputs "503", "missing completed", "404 with another message"), `TestAbandonmentReadsRefuseImpossibleEvidence` (row "refund leg of amount 0") |
| C44 `Service.drive` (recorded failed refund) `exchangeabandon/service.go` | all eight: n/a, it reads the recorded failure and no outcome | a recorded failed refund: `TestARecordedProviderFailureStopsWithoutAnyLaterCall` | – |
| C45 `HTTP.PartialRefund` (200 answer) `exchangeabandon/client.go` | refunded: `TestPartialRefundClassifiesEveryAnswer` (the first step)<br>authorized, captured, declined, timeout, unknown, voided, invalid_instrument: n/a, Payments never writes it in this answer | a 200 that Payments cannot write: `TestPartialRefundClassifiesEveryAnswer` (inputs "200 wrong status", "200 nil fact", "200 missing fact", "200 missing amount", "200 unknown field", "200 trailing", "200 with a case variant", "200 null replay")<br>a 200 without currency: none<br>a duplicate member: `TestEveryEvidenceObjectRefusesADuplicateMemberName` (row "partial refund") | – |
| C46 `refundProblem` `api/refunds.go` | all eight: n/a, it reads a typed failure only | – | failed refund: `TestRefundProblemMapsEveryStoreError` (row "provider terminal refusal")<br>refused by Payments: `TestStaffReplayOfAnAbandonedRefundAnswersRefundAbandoned` (the fresh-key step)<br>unresolved: `TestStaffRefundOfAnUnissuedReplacementNeverReachesPayments` (rows "zero issued tickets", "access unavailable")<br>other error: `TestRefundProblemMapsEveryStoreError` (row "anything else")<br>refused before the money, by the store: `TestRefundProblemMapsEveryStoreError` (rows "not completed", "replacement of an exchange", "over refund", "no money", "key reused") |
| C47 `refundOrder` `api/refunds.go` | all eight: n/a, C13 reads it first | – | failed refund: `TestRefundOrderProviderTerminalFailureAnswers422AndStaysPending`, `TestStaffRefundRepeatAfterTerminal422ReusesTheOriginalKeys`<br>an abandoned refund: `TestStaffReplayOfAnAbandonedRefundAnswersRefundAbandoned`<br>refused by Payments: `TestStaffReplayOfAnAbandonedRefundAnswersRefundAbandoned` (the fresh-key step) |
| C48 `Runner.process` (refused by Payments) `bulkrefund/runner.go` | all eight: n/a, C69 reads it first | an abandonment before the refusal: `TestBulkRunClassifiesAPaymentsRefusalAfterAnAbandonment` (rows "abandoned, replacement discharged", "abandoned, replacement reversal outstanding")<br>no abandonment: `TestBulkRunClassifiesAPaymentsRefusalAfterAnAbandonment` (row "not abandoned")<br>a failed read after the refusal: `TestBulkRunRetriesWhenTheReadAfterAPaymentsRefusalFails` (rows "not abandoned", "abandoned during the call") | – |
| C49 `resolveQuantity` (abandoned refund or failed read) `bulkrefund/runner.go` | all eight: n/a, it reads the local refund and no outcome | an abandoned refund: `TestBulkRunSkipsAnAbandonedRefundWithoutCallingPayments` (names "unfixed quantity" or "fixed quantity", then "/", then "remaining quantity")<br>a refund that is not abandoned: `TestBulkRunClassifiesAPaymentsRefusalAfterAnAbandonment` (row "not abandoned")<br>a failed read with no fixed quantity: `TestPreDriveRetryableFailureConsumesAttemptBudget` (row "LookupRefund fails on a row with no fixed quantity")<br>a failed read with a fixed quantity: none | – |
| C50 `refundFailureCode` `bulkrefund/runner.go` | all eight: n/a, it reads a typed failure only | – | unresolved: `TestAmbiguousFailureIsRetriedNotFinalized`<br>a fact that the journal did not take: none<br>refused: `TestDefiniteRefusalIsTerminalOnTheFirstAttempt`<br>failed refund: `TestProviderTerminalRefundIsImmediateCancellationFailure`<br>more than the order: n/a, C134 reads it first<br>another request under the key: none<br>an order that is not refundable: `TestBulkRefundOfAReplacementAfterTheAbandonmentReservationIsNotRefundable`<br>the replacement order of an exchange: `TestBulkRefundOfAReplacementIsNotRefundable`<br>an order without money: none<br>other error: none |
| C51 `unwindRefusal` `cmd/commerce/exchange_operations.go` | all eight: n/a, C38 decides before it | – | money moved: `TestEachUnwindRefusalHasItsMessage` (rows "money_moved_upgrade", "money_moved_downgrade")<br>money indeterminate: `TestEachUnwindRefusalHasItsMessage` (row "indeterminate")<br>settlement in progress: `TestEachUnwindRefusalHasItsMessage` (row "in_flight")<br>target kept: `TestEachUnwindRefusalHasItsMessage` (row "kept")<br>target not released: `TestEachUnwindRefusalHasItsMessage` (rows "incomplete_owner_unread", "incomplete_refused", "incomplete_unconfirmed")<br>other error: `TestEachUnwindRefusalHasItsMessage` (row "anything_else") |
| C52 `reportRefundOutcomeRefusal` `cmd/commerce/refund_outcomes.go` | all eight: n/a, it reads a typed failure only | – | another recorded outcome: none<br>a completed refund: none<br>refused proof: none<br>unavailable proof: none<br>a proof for other money: none (shared with unavailable proof)<br>a refund that changed: none<br>a reserved abandonment: none<br>an unknown refund: none |
| C53 `reportAbandonedRefusal` `cmd/commerce/refund_outcomes.go` | all eight: n/a, it reads a typed failure only | – | another recorded outcome: none<br>a completed refund: none<br>refused by Payments: none<br>uncertain answer: none<br>a refund that changed: none<br>an unknown refund: none<br>other error: none |
| C54 `reportAbandonRefusal` `cmd/commerce/settled_exchange_operations.go` | all eight: n/a, it reads a typed failure only | – | failed refund: `TestAbandonRefusalNamesTheRecordedProviderFailure`<br>wrong evidence for the difference: none<br>a replacement refund leg: none (shared with wrong evidence for the difference)<br>a completed replacement refund: none (shared with wrong evidence for the difference)<br>another operator or reason: none<br>an exchange that cannot be abandoned: none<br>a source or replacement that is not admitted: none<br>other error: none |
| C55 `operationBody.refusal` `peerevidence/reader.go` | captured: `TestOperationReadsOnlyProducerAnswers` (inputs "captured and confirmed", "captured before confirmations", "captured without amounts, with an owner", "captured amount 0")<br>declined: `TestOperationReadsOnlyProducerAnswers` (inputs "declined", "declined with a capture", "declined without a fact id", "declined with the nil fact id")<br>timeout: `TestOperationReadsOnlyProducerAnswers` (inputs "timeout")<br>invalid_instrument: `TestOperationReadsOnlyProducerAnswers` (inputs "refused token", "refused token with a capture")<br>authorized, unknown, voided, refunded: n/a, Payments never stores it as a status | timeout with a capture: none (shared with declined)<br>a status that it does not know: `TestOperationReadsOnlyProducerAnswers` (inputs "unknown status", "resolved without a status")<br>a wrong unresolved answer: `TestOperationReadsOnlyProducerAnswers` (inputs "unresolved with a status", "unresolved with a fact id", "deadline at the bind time")<br>a resolved answer with a deadline: `TestOperationReadsOnlyProducerAnswers` (inputs "resolved with a deadline")<br>no resolution, no bind time: `TestOperationReadsOnlyProducerAnswers` (inputs "no resolved", "no bind time")<br>wrong captured money: `TestOperationReadsOnlyProducerAnswers` (inputs "currency without an amount", "negative amount", "amount without a currency")<br>wrong confirmed money: `TestOperationReadsOnlyProducerAnswers` (inputs "another confirmed amount", "another confirmed currency", "only the confirmed amount", "only the confirmed currency", "confirmation without a capture")<br>no owner: `TestOperationReadsOnlyProducerAnswers` (inputs "no owner", "nil owner", "uppercase owner") | – |
| C56 `Reader.read` (exact absence) `peerevidence/reader.go` | all eight: n/a, C55 and C73 read the body | the exact 404: `TestOperationReadsOnlyProducerAnswers` (inputs "absent")<br>other 404: `TestOperationReadsOnlyProducerAnswers` (inputs "generic 404", "404 without a body", "404 with one more member", "404 with two errors", "404 of the refund-leg endpoint", "404 of the inventory endpoints", "404 with a case variant")<br>a wrong shape: `TestOperationReadsOnlyProducerAnswers` (inputs "unknown member", "duplicate member, escaped", "null resolved", "null owner") | another HTTP status: `TestOperationReadsOnlyProducerAnswers` (inputs "409", "500 with the absence body", "500 with a capture")<br>no complete answer: `TestARefusalNeverQuotesTheAnswer` (inputs "redirect", "cut answer", "oversize answer", "closed server") |
| C57 `consistentStatus` `recovery/clients.go` | captured: `TestStatusRejectsContradictoryEvidence` (rows "captured but flagged no-side-effect", "captured without captured money")<br>authorized: `TestStatusRejectsContradictoryEvidence` (rows "authorized but captured", "authorized without authorized money", "authorized but flagged no-side-effect")<br>declined: `TestStatusRejectsContradictoryEvidence` (rows "declined but captured", "declined without no-side-effect")<br>timeout: `TestStatusRejectsContradictoryEvidence` (row "timeout but authorized")<br>voided: `TestStatusRejectsContradictoryEvidence` (row "voided but captured")<br>refunded: `TestStatusRejectsContradictoryEvidence` (rows "refunded but captured", "refunded but authorized", "refunded flagged no-side-effect")<br>invalid_instrument: `TestStatusRejectsContradictoryEvidence` (rows "invalid_instrument but captured", "invalid_instrument but authorized", "invalid_instrument without no-side-effect")<br>unknown: `TestStatusRejectsContradictoryEvidence` (row "unknown") | captured not authorized: none (code gap: it accepts the answer, TKT-721)<br>unknown and captured: none (code gap: it accepts the answer, TKT-721)<br>unknown and authorized: none (code gap: it accepts the answer, TKT-721)<br>unknown and terminal: none (code gap: it accepts the answer, TKT-721)<br>an outcome that it does not know: none (code gap: it accepts the answer, TKT-721)<br>declined and authorized: none (shared with declined)<br>timeout and captured: none (shared with declined)<br>timeout not terminal: none (shared with declined)<br>voided and authorized: none (shared with timeout)<br>voided not terminal: none (shared with declined) | – |
| C58 `unstatedFlag` `recovery/clients.go` | all eight: n/a, it reads only whether a flag is present | a missing or null flag: `TestAnIncompleteStatusAnswerChangesNothing` (names order status "created" or "reconciliation_required", "/", each of the eight outcomes, "/", flag "terminal_no_side_effect", "captured" or "authorized", then " " and "missing" or "null") | – |
| C59 `resolveReconciliation` (status error) `recovery/runner.go` | all eight: n/a, C5 reads the outcome | – | operation not found: `TestZeroTotalOrdersInOtherStatusesKeepTheirExistingPaths` (row "reconciliation_required asks payments for status")<br>replay window expired: none (shared with C28)<br>other status error: `TestAnUnresolvedStatusAnswerChangesNothing` (row "reconciliation_required") |
| C60 `resolveReconciliation` (refund error) `recovery/runner.go` | all eight: n/a, C5 reads the outcome | – | failed refund: `TestTerminalRefundParksOnFirstAnswer`, `TestTerminalRefundParksRegardlessOfAttemptHistory` (rows "unparked", "prior attempt", "one before exhaustion")<br>a failed refund with an unusable reference: none<br>wrong compensation: `TestRefundWrongCompensationReDerivesNextPass`<br>provider unresolved: `TestRefundProviderUnresolvedRetriesLater` |
| C61 `HTTPClients.compensate` (422 answer) `recovery/clients.go` | all eight: n/a, it reads a typed failure only | – | failed refund: `TestRefund422AtTheAnswerLimit` (row "at the limit")<br>a wrong code: `TestRefund422RequiresValidTerminalBody` (row "wrong code")<br>an unreadable 422: `TestRefund422RequiresValidTerminalBody` (row "malformed JSON"), `TestRefund422AtTheAnswerLimit` (row "one byte over")<br>a 422 without the error text: none (code gap: it reads it as a failed refund, TKT-721)<br>a 422 with an undeclared or duplicate member: none (code gap: it reads it as a failed refund, TKT-721)<br>a failed-refund 422 for a void: none |
| C62 `HTTPClients.compensate` (other error answers) `recovery/clients.go` | all eight: n/a, it reads the HTTP status only | – | 404, 409, 502 to a refund: `TestCompensationMapping` (after the rows: 409, 502 and 404 to a refund), `TestRecoveryRefusesACutAnswer` (names "Refund", a space, then 404, 409 or 502)<br>404 to a void: none<br>409 to a void: none<br>502 to a void: none<br>another HTTP status: none |
| C63 `usableRefundRef` `recovery/clients.go` | all eight: n/a, it reads a provider reference only | a usable reference: `TestRefund422AtTheAnswerLimit` (row "at the limit")<br>a missing or wrong reference: `TestRefund422RequiresValidTerminalBody` (rows "missing reference", "bad reference") | – |
| C64 `releasableOutcome` `store/recovery.go` | declined, timeout, invalid_instrument: `TestOnlyProvenOutcomesAreRecordable` (accepted inputs "declined", "timeout", "invalid_instrument")<br>captured, unknown: `TestOnlyProvenOutcomesAreRecordable` (refused inputs "captured", "unknown")<br>authorized, voided, refunded: n/a, no caller passes it | not attempted, no side effect: `TestOnlyProvenOutcomesAreRecordable` (accepted inputs "not_attempted", "no_side_effect") | – |
| C65 `Service.refuseToken` (400 answer) `checkout/service.go` | invalid_instrument: `TestAPaymentsTokenRefusalIsAnswered400NotParkedForRecovery` (rows "POST /orders", "POST /partners/orders")<br>authorized, captured, declined, timeout, unknown, voided, refunded: n/a, Payments never writes it with a 400 | a refusal whose release fails: `TestATokenRefusalWhoseReleaseFailsIsNotAnswered400` (rows "redirected release", "transport error", "truncated 200 body", "release 409", "release 500", "partner release 500")<br>a refusal whose outcome write is lost: `TestCheckoutAfterALostInvalidInstrumentWrite` (rows "b: the order needs reconciliation before the outcome", "outcome write fails", "f: recovery parked the order before the outcome")<br>a refusal whose final write is lost: `TestCheckoutAfterALostInvalidInstrumentWrite` (rows "d: the final write fails", "g: recovery parked the order before the final write", "h: the order needs reconciliation before the final write", "i: the reservation write changes no row", "j: the reservation has another state") | a 400 without the code: `TestARefusalWithoutACodeKeepsTheOrder` |
| C66 `Service.stored` (stored order status) `checkout/service.go` | captured: `TestCheckoutSuccessDeclineAndRecovery` (the replay of "order-success")<br>declined: `TestCheckoutSuccessDeclineAndRecovery` (the replay of "order-decline")<br>timeout, refunded: `TestCheckoutReplayAgainstRecoveredOrders` (timeout and refunded steps)<br>invalid_instrument: `TestAPaymentsTokenRefusalIsAnswered400NotParkedForRecovery` (rows "POST /orders", "POST /partners/orders")<br>authorized, unknown, voided: n/a, not an order status | reconciliation_required: `TestCheckoutReplayAgainstRecoveredOrders` (the reconciliation step)<br>release_pending: `TestParkedReleasePendingGetsTheSameAnswerFromBothPaths` (rows "parked", "unparked")<br>a parked order that checkout can resume: `TestAParkedResumableOrderIsRefusedBeforeTheMoneyPath` (names "created", "payment_unknown", "confirmation_pending")<br>an order that checkout can resume: `TestAnUnparkedResumableOrderStillResumesCheckout` (names "created", "payment_unknown", "confirmation_pending") | – |
| C67 `Service.charge` (no conclusive answer) `checkout/service.go` | all eight: n/a, the answer does not prove an outcome | no complete answer: `TestAChargeWithoutADirectAnswerIsPaymentUnknown` (rows "redirect 307", "redirect 302", "cut 200 body") | a 409: `TestRecoveryNeverActsOnAnotherOrdersPayment` (row "a: captured, hold confirmable")<br>a 500: `TestAResumedCheckoutRecordsTheRefusal` (row "refusal that is not recorded") |
| C68 `refundPayment` (422 answer) `refunds/service.go` | all eight: n/a, it reads a typed failure only | – | failed refund: `TestRefundOrderProviderTerminalFailureAnswers422AndStaysPending`, `TestStaffRefundRepeatAfterTerminal422ReusesTheOriginalKeys`<br>a wrong 422: `TestRefundPaymentClassifiesProviderTerminalAnswer` (rows "wrong code", "missing reference", "malformed body")<br>a 422 without the error text: none (code gap: it reads it as a failed refund, TKT-721)<br>a 422 with an undeclared or duplicate member: none (code gap: it reads it as a failed refund, TKT-721) |
| C69 `refundPayment` (other error answers) `refunds/service.go` | all eight: n/a, it reads the HTTP status only | – | a 409: `TestStaffReplayOfAnAbandonedRefundAnswersRefundAbandoned` (the fresh-key step)<br>a 502: `TestRefundPaymentClassifiesProviderTerminalAnswer` (row "gateway failure")<br>no complete answer: none |
| C70 `verifyDeltaEvidence` (downgrade leg) `exchangeabandon/service.go` | all eight: n/a, it reads the refund leg and no outcome | completed: `TestMatchingConfirmationsAreAccepted` (inputs "downgradeUnit")<br>bound: `TestDeltaEvidenceThatDisagreesStopsBeforeTheReservation` (row "downgrade leg incomplete")<br>an absent leg, a regression control: `TestDeltaEvidenceThatDisagreesStopsBeforeTheReservation` (row "downgrade leg missing")<br>the absence condition alone: n/a, an absent answer is also not completed, so the completion condition already refuses it<br>other money: `TestDeltaEvidenceThatDisagreesStopsBeforeTheReservation` (rows "downgrade leg of another amount", "downgrade leg in another currency")<br>an unreadable answer: none | – |
| C71 `confirmationAgrees` `exchangeabandon/service.go` | all eight: n/a, it reads confirmed money and no outcome | the same money: `TestMatchingConfirmationsAreAccepted` (inputs "upgradeUnit", "downgradeUnit")<br>no confirmation: `TestAbandonAnUpgradeRefundsTheDeltaReturnsTheTargetAndJournals` (one case; the loop compares the call order)<br>other money: `TestDeltaEvidenceThatDisagreesStopsBeforeTheReservation` (rows "upgrade confirmation of another amount", "upgrade confirmation in another currency", "downgrade confirmation of another amount")<br>half a confirmation: `TestDeltaEvidenceThatDisagreesStopsBeforeTheReservation` (rows "upgrade partial confirmation", "downgrade partial confirmation") | – |
| C72 `decodeEvidence` `refundoutcome/client.go` | all eight: n/a, it reads a refund proof and no outcome | a proof that Payments writes: `TestEvidenceAcceptsWhatPaymentsWrites` (rows "control", "a 255-byte reference", "a one-character suffix", "the smallest amount")<br>a wrong shape: `TestEvidenceRefusesAnAnswerPaymentsDoesNotWrite` (rows "duplicate member", "unknown member", "no provider_ref", "no amount", "no currency", "null amount")<br>a wrong reference: `TestEvidenceRefusesAnAnswerPaymentsDoesNotWrite` (rows "reference without the re_ prefix", "bare re_ prefix", "a 256-byte reference")<br>wrong money: `TestEvidenceRefusesAnAnswerPaymentsDoesNotWrite` (rows "zero amount", "negative amount", "lowercase currency") | – |
| C73 `refundLegBody.refusal` `peerevidence/reader.go` | all eight: n/a, it reads the refund leg and no outcome | completed, bound: `TestRefundLegReadsTheScopedLeg` (the steps before the loop)<br>no completion or money: `TestAnImpossibleRefundLegIsIndeterminate` (rows "no completed", "no amount", "amount 0", "negative amount", "no currency", "lowercase currency")<br>a bound leg with a confirmation: `TestAnImpossibleRefundLegIsIndeterminate` (rows "bound with a confirmed amount", "bound with a confirmed currency")<br>another confirmation: `TestAnImpossibleRefundLegIsIndeterminate` (rows "confirmed with another amount", "confirmed with another currency", "only the confirmed amount", "only the confirmed currency") | – |
| C74 `inspectReplacementRefunds` (refund leg) `exchangeabandon/service.go` | all eight: n/a, it reads the refund leg and no outcome | bound, completed: `TestReplacementRefundsDecideTheReservation` (row "a pending refund with a leg refuses")<br>absent: `TestReplacementRefundsDecideTheReservation` (row "a pending refund with a conclusive 404 proceeds and stays pending"), `TestOnlyPaymentsLegAbsenceAnswerAdmitsAPendingReplacementRefund` (rows "payments' leg-absence answer", "a route-level 404") | a failed read: `TestReplacementRefundsDecideTheReservation` (row "an indeterminate leg read stops for a retry")<br>an unreadable answer: `TestContradictoryEvidenceStopsBeforeTheReservation` (row "leg absence with a duplicate field") |
| C75 `refundDelta` (refund answer) `exchangeabandon/service.go` | refunded: `TestAbandonAnUpgradeRefundsTheDeltaReturnsTheTargetAndJournals` (one case; the loop compares the call order)<br>authorized, captured, declined, timeout, unknown, voided, invalid_instrument: n/a, C45 refuses it | an answer for other money: `TestRefundFailuresLeaveTheAbandonmentPending` (rows "answer for another amount", "answer in another currency") | – |
| C76 `Service.lostRefusal` `checkout/service.go` | all eight: n/a, C33 reads the order status | parked: `TestCheckoutAfterALostInvalidInstrumentWrite` (rows "f: recovery parked the order before the outcome", "g: recovery parked the order before the final write") | no recovered answer: `TestCheckoutAfterALostInvalidInstrumentWrite` (row "the order is resumable before the final write") |
| C77 `Service.Unwind` (money moved: refused before the call of `UnwindWedgedExchange`, which reads no money value) `exchangeunwind/service.go` | all eight: n/a, C14 and C18 read them first | money moved, an upgrade: `TestAnExchangeChargedThenReleasedIsWedgedWithTheBuyerPaid`<br>money moved, a downgrade: `TestADowngradeReleasedAfterItsRefundLegIsRefusedByTheUnwind`<br>no money moved: `TestATerminalTargetClaimBeforeFinalizeWedgesTheExchangeAndIsUnwound` | – |
| C78 `RecordRefundedOutside` (local state before the proof) `refundoutcome/service.go` | all eight: n/a, it reads the local refund and no outcome | a recorded outcome: `TestRefundedOutsideRecordsAfterAReadOnlyProof` (the exact repeat)<br>a completed or abandoned refund: `TestRefundedOutsideAnswersLocallyWithoutAskingPayments` (rows "completed", "abandoned")<br>a reserved abandonment: `TestRefundedOutsideRefusesAPendingReservationBeforeTheProof` | – |
| C79 `RecordAbandoned` (local state before the call) `refundoutcome/service.go` | all eight: n/a, it reads the local refund and no outcome | a completed refund or another outcome: `TestAbandonedAnswersLocallyWithoutAskingPayments` (rows "completed", "outside")<br>a recorded abandonment: `TestAbandonedRecordsAfterPaymentsMarksTheLeg` (the exact repeat)<br>a pending reservation: `TestAbandonedRecoversWithAProviderReferenceLongerThan200Bytes` | – |
| C80 `Service.drive` (recorded refund fact) `exchangeabandon/service.go` | all eight: n/a, it reads the recorded fact and no outcome | no refund fact: `TestAnInterruptedAbandonmentResumesFromItsRecordedProgress` (rows "after the reservation", "after the payments bind")<br>a refund fact: `TestAnInterruptedAbandonmentResumesFromItsRecordedProgress` (row "after Commerce recorded the refund") | – |
| C81 `Service.drive` (refund error) `exchangeabandon/service.go` | all eight: n/a, C45 reads it first | – | failed refund: `TestALostProviderFailureIsRecordedOnceOnTheRetry`<br>an ambiguous 422: `TestAnAmbiguousProviderFailureStaysRetryable`<br>refused, unavailable: `TestRefundFailuresLeaveTheAbandonmentPending` (rows "exhausted ceiling", "unavailable") |
| C82 `HTTP.PartialRefund` (422 answer) `exchangeabandon/client.go` | all eight: n/a, it reads a typed failure only | – | failed refund: `TestPartialRefundClassifiesEveryAnswer` (the second step)<br>a wrong 422: `TestPartialRefundClassifiesEveryAnswer` (inputs "422 without code", "422 wrong code", "422 bare re_", "422 not re_", "422 wrong error", "422 without error", "422 with a case variant", "422 with an unknown field")<br>a duplicate member: `TestEveryEvidenceObjectRefusesADuplicateMemberName` (row "typed provider failure")<br>a 422 with a 255-byte reference: none<br>a 422 with a 256-byte reference: none |
| C83 `HTTP.PartialRefund` (other error answers) `exchangeabandon/client.go` | all eight: n/a, it reads the HTTP status only | – | 404, 409, 502: `TestPartialRefundClassifiesEveryAnswer` (inputs "404 no operation", "409 exhausted ceiling", "502 unresolved")<br>a 400: none<br>no complete answer: `TestARedirectIsUnresolvedAndIsNotFollowed` (call "partial refund" with each of 302, 307 and 308) |
| C84 `Runner.process` (abandoned refund) `bulkrefund/runner.go` | all eight: n/a, it reads the local refund and no outcome | – | a refund that is abandoned: `TestBulkRunClassifiesAnAbandonmentThatLandsAfterItsLookup` (rows "unfixed quantity", "fixed quantity")<br>an order with an abandoned refund: `TestBulkRunRefusesAFreshBindOnAnOrderWithAnAbandonedStaffRefund` (rows "staff R1 abandoned, R2 replaced, one unit left", "zero left, reversal discharged", "zero left, reversal outstanding"), `TestBulkRunRefusesAStaffAbandonmentThatLandsBeforeItsBind` |
| C85 `abandonedPlan` `bulkrefund/runner.go` | all eight: n/a, it reads the local refunds and no outcome | quantity left: `TestBulkRunSkipsAnAbandonedRefundWithoutCallingPayments` (names "unfixed quantity" or "fixed quantity", then "/", then "remaining quantity")<br>no quantity left: `TestBulkRunSkipsAnAbandonedRefundWithoutCallingPayments` (names "unfixed quantity" or "fixed quantity", then "/", then "zero quantity, reversal discharged" or "zero quantity, reversal outstanding")<br>a failed read: none | – |
| C86 `retryable` `bulkrefund/runner.go` | all eight: n/a, it reads the result and the failure code of the run | the code unavailable: `TestAmbiguousFailureIsRetriedNotFinalized`<br>the code ceiling_moved: `TestCeilingMovingUnderTheRunnerClearsTheFixedQuantity`<br>the code internal: `TestPreDriveRetryableFailureConsumesAttemptBudget` (rows "LookupRefund fails on a row with no fixed quantity", "FixQuantity fails after a lookup miss and an order-state read")<br>the code reversal_outstanding: none<br>a final code: `TestDefiniteRefusalIsTerminalOnTheFirstAttempt`, `TestProviderTerminalRefundIsImmediateCancellationFailure`<br>a success: n/a, it has no failure code, so the answer is the same as for a final code<br>a void with an obligation outstanding: none (code gap: it is not retried, as in C144, TKT-724) | – |
| C87 `Service.Refund` (stored refund) `refunds/service.go` | all eight: n/a, it reads the local refund and no outcome | pending: `TestStaffRefundRepeatAfterTerminal422ReusesTheOriginalKeys`<br>completed: none<br>abandoned: `TestStaffReplayOfAnAbandonedRefundAnswersRefundAbandoned` | – |
| C88 `BindOrderRefund` (exchange being abandoned) `store/refunds.go` | all eight: n/a, it reads the abandonment marker and no outcome | a started abandonment: `TestBindOrderRefundRefusesAFreshBindOnAnAbandoningReplacement`, `TestBindOrderRefundRefusesAReplayOnAnAbandoningReplacement`<br>no started abandonment: `TestBindOrderRefundReadsOnlyAStartedMarkerOfItsOwnOrganizer` | – |
| C89 `BindOrderRefund` (abandoned refund on the order) `store/refunds.go` | all eight: n/a, it reads the recorded outcome of a refund | an abandoned refund: `TestFreshCancellationBindRefusesAnOrderWithAnAbandonedRefund`, `TestForeignRefundRowsOnTheOrderDecideNothing` (row "cancellation guard")<br>a staff refund after an abandoned one: `TestAbandonedOutcomeReleasesOnlyItsQuantity` | – |
| C90 `BindOrderRefund` (quantity ceiling) `store/refunds.go` | all eight: n/a, it reads the recorded outcome of a refund | abandoned refunds: `TestAbandonedOutcomeReleasesOnlyItsQuantity`, `TestAbandonedOutcomeOfAnotherOrganizerReleasesNothing`<br>completed and pending refunds: `TestOutsideCompletionKeepsTheQuantityCeilingConsumed`, `TestForeignRefundRowsOnTheOrderDecideNothing` (row "quantity ceiling") | – |
| C91 `lookupRefund` `store/refunds.go` | all eight: n/a, it reads the local refund and no outcome | abandoned, not abandoned: `TestRefundLookupReportsTheAbandonedFlag` (an ordinary refund, an abandoned refund and one refunded outside)<br>completed: none (shared with C87) | – |
| C92 `CompleteOrderRefund` `store/refunds.go` | all eight: n/a, it reads the local refund and no outcome | pending: `TestOutsideAndOrdinaryCompletionsOnOneOrderSumExactly`<br>completed: `TestRefundLeavesCheckoutStatusCompleted` (the repeated completion) | – |
| C93 `RefundOutcomeRequest.Validate` (outcome kind) `store/refund_outcomes.go` | all eight: n/a, it reads an operator request | refunded outside: `TestRecordRefundedOutsideCompletesWithTheOutcomeAsEvidence`<br>abandoned: `TestFinishAbandonmentFinalizesWithTheOutcome`<br>another kind: none | – |
| C94 `RefundOutcome.matches` `store/refund_outcomes.go` | all eight: n/a, it reads the recorded outcome of a refund | the same outcome: `TestRecordRefundedOutsideReplayAndConflict` (the exact repeat, before the subtests), `TestAbandonmentReplayAndConflict` (the exact repeat, before the loop)<br>another kind: `TestRecordRefundedOutsideConflictsWithAnAbandonedOutcome`<br>another reason or operator or reference: `TestRecordRefundedOutsideReplayAndConflict` (rows "reason", "operator", "external ref") | – |
| C95 `AbandonmentDisposition.resumes` `store/refund_outcomes.go` | all eight: n/a, it reads a reserved abandonment | the same pair, another pair: `TestReserveAbandonmentInsertsResumesAndConflicts` (inputs "reason", "operator") | – |
| C96 `RefundOutcomeTarget.Completed` `store/refund_outcomes.go` | all eight: n/a, it reads the local refund status | completed, pending: `TestRefundedOutsideAnswersLocallyWithoutAskingPayments` (row "completed"), `TestRefundedOutsideRecordsAfterAReadOnlyProof` | – |
| C97 `RefundOutcomeTarget.Replay` `store/refund_outcomes.go` | all eight: n/a, it reads the recorded outcome of a refund | the same outcome: `TestAbandonmentReplayAndConflict` (the exact repeat, before the loop), `TestRefundedOutsideRecordsAfterAReadOnlyProof` (the exact repeat)<br>another outcome: `TestAbandonmentReplayAndConflict` (inputs "reason", "operator")<br>no outcome: `TestRefundedOutsideRecordsAfterAReadOnlyProof` | – |
| C98 `lockedOutcomeTarget.replay` `store/refund_outcomes.go` | all eight: n/a, it reads the recorded outcome of a refund | the same outcome: `TestRecordRefundedOutsideReplayAndConflict` (the exact repeat, before the subtests)<br>another outcome: `TestRecordRefundedOutsideReplayAndConflict` (rows "reason", "operator", "external ref")<br>no outcome: `TestRecordRefundedOutsideCompletesWithTheOutcomeAsEvidence` | – |
| C99 `RecordRefundedOutside` `store/refund_outcomes.go` | all eight: n/a, it reads the local refund and no outcome | pending: `TestRecordRefundedOutsideCompletesWithTheOutcomeAsEvidence`<br>completed: `TestRecordRefundedOutsideRefusesAnOrdinarilyCompletedRefund`<br>a reserved abandonment: `TestRecordRefundedOutsideRefusesAReservedRefund` | – |
| C100 `ReserveAbandonment` `store/refund_outcomes.go` | all eight: n/a, it reads the local refund and no outcome | pending, the same reservation again: `TestReserveAbandonmentInsertsResumesAndConflicts` (the steps before the loop)<br>a reservation with another reason or operator: `TestReserveAbandonmentInsertsResumesAndConflicts` (inputs "reason", "operator")<br>completed: `TestAbandonmentRefusals` (row "completed")<br>another outcome: `TestReserveAbandonmentRefusesAnOutsideOutcome` | – |
| C101 `FinishAbandonment` `store/refund_outcomes.go` | all eight: n/a, it reads the local refund and no outcome | a pending reservation: `TestFinishAbandonmentFinalizesWithTheOutcome`<br>no reservation: `TestAbandonmentRefusals` (row "finish without a reservation")<br>a reservation for other money: none<br>a completed refund: `TestReserveAbandonmentInsertsResumesAndConflicts` (the step after the completion)<br>a wrong provider reference: `TestAbandonmentRefusals` (row "not a provider reference")<br>a reservation of another operator or reason: none | – |
| C102 `lockOutcomeTarget` (refund that changed) `store/refund_outcomes.go` | all eight: n/a, it compares the refund with the inspected one | unchanged: `TestRecordRefundedOutsideCompletesWithTheOutcomeAsEvidence`<br>changed: `TestRecordRefundedOutsideRechecksTheInspectedRow` (rows "charge key", "amount", "currency", "order")<br>absent: `TestRefundOutcomeTargetIsOrganizerScoped` (rows "missing", "foreign-only") | – |
| C103 `ReserveExchangeAbandonment` (replacement refunds) `store/exchange_abandonment.go` | all eight: n/a, it reads local refunds and no outcome | pending and unchanged: `TestReserveRefusesAReplacementRefundSetThatChanged` (row "the inspected pending refund is still the whole set")<br>changed: `TestReserveRefusesAReplacementRefundSetThatChanged` (rows "a refund bound after the inspection", "an inspected refund that completed")<br>completed: `TestReserveRefusesAReplacementRefundSetThatChanged` (row "a completed refund inspected as completed") | – |
| C104 `RecordExchangeAbandonmentRefund` `store/exchange_abandonment.go` | all eight: n/a, it reads the recorded progress and no outcome | no progress, the same fact, another fact: `TestRecordAbandonmentRefundFillsOnceAndReadsBackTheSameFact`<br>no upgrade: `TestRefundEvidenceIsRefusedWithoutAnUpgradeDelta` (target unit prices 1000 and 1500)<br>not started: `TestRecordAbandonmentRefundFillsOnceAndReadsBackTheSameFact` | a recorded failed refund: `TestRecordAbandonmentRefundFailureFillsOnce` (the refund step after a recorded failure) |
| C105 `RecordExchangeAbandonmentRefundFailure` `store/exchange_abandonment.go` | all eight: n/a, it reads the recorded progress and no outcome | no progress, the same reference, another reference, a wrong reference: `TestRecordAbandonmentRefundFailureFillsOnce` (the same reference, "re_other", then the wrong references: empty, "pi_123", "re_", and one of 256 bytes)<br>a recorded refund fact: `TestRecordAbandonmentRefundFillsOnceAndReadsBackTheSameFact`<br>no upgrade: `TestRefundEvidenceIsRefusedWithoutAnUpgradeDelta` (target unit prices 1000 and 1500)<br>not started: none | – |
| C106 `RecordExchangeAbandonmentTargetReturned` `store/exchange_abandonment.go` | all eight: n/a, it reads the recorded progress and no outcome | a refund fact, no refund fact: `TestRecordTargetReturnedNeedsTheUpgradeRefundAndKeepsTheFirstInstant`<br>not started, already returned: `TestRecordTargetReturnedNeedsTheUpgradeRefundAndKeepsTheFirstInstant` | a recorded failed refund: `TestRecordAbandonmentRefundFailureFillsOnce` (the target step after a recorded failure) |
| C107 `BuildExchangeAbandonedFact` `store/exchange_abandonment.go` | all eight: n/a, it reads the recorded progress and no outcome | a refund fact: `TestTheAbandonedFactIsBuiltFromTheExchangeFields` (rows "upgrade", "downgrade", "even")<br>no refund fact: none<br>target not returned: `TestTheAbandonedFactNeedsTheTargetReturn`<br>not started: none | a recorded failed refund: none |
| C108 `FinishExchangeAbandonment` `store/exchange_abandonment.go` | all eight: n/a, it reads the recorded progress and no outcome | the recorded refund: `TestFinishAppendsTheFactAndTheTerminalMarkerTogether` (row "upgrade")<br>another fact: `TestFinishRefusesAFactTheRowDoesNotDescribe` (rows "amount", "write-off", "occurred", "buyer", "fact id", "organizer", "refund", "source sum")<br>an abandoned exchange: `TestFinishAppendsTheFactAndTheTerminalMarkerTogether` (the second finish of rows "upgrade", "downgrade", "even")<br>a stored fact that differs, a stored fact of another organizer: `TestFinishRefusesAConflictingFactIdentity`, `TestFinishRefusesAFactIdentityHeldByAnotherOrganizer` | – |
| C109 `CompleteExchangeSettlement` (abandoned exchange) `store/exchanges.go` | all eight: n/a, it reads the terminal abandonment marker | not abandoned: `TestCompleteExchangeSettlementIsOnceOnly`<br>abandoned: `TestAReplayThatLosesTheLockToTheTerminalCommitAnswersAbandoned`, `TestAnExchangeReplayAfterTheAbandonmentReportsItsState` | – |
| C110 `BindOrderExchange` (order that cannot be exchanged) `store/exchanges.go` | all eight: n/a, it reads the order status, the identity of a replacement order, and whether a local refund or void exists | a refund: `TestExchangeAndRefundCannotBothReverseTheSameOrder`<br>an abandoned refund: none<br>an order that is not completed: `TestBindOrderExchangeRejectsNonCompletedOrder` (inputs "created", "payment_unknown", "confirmation_pending", "release_pending")<br>a void: `TestVoidAndExchangeExcludeEachOtherInBothDirections` (row "void first, then exchange")<br>the replacement order of an exchange: `TestAReplacementIsNotExchangedAgain` (row "bind") | – |
| C111 `BindOrderVoid` (exchange being abandoned) `store/voids.go` | all eight: n/a, it reads the abandonment marker and no outcome | a started abandonment, no started abandonment: `TestBindOrderVoidRefusesOnlyAStartedMarkerOfItsOwnOrganizer`, `TestBindOrderVoidRefusesAReplayOnAnAbandoningReplacement` | – |
| C112 `ClaimOutstandingReversals` `store/refund_reversal.go` | all eight: n/a, it reads the local refund status | completed: `TestReversalClaimTakesAnOutsideCompletionAndNotAPendingRefund`<br>pending: `TestReversalClaimTakesAnOutsideCompletionAndNotAPendingRefund`, `TestClaimSkipsARefundWhoseMoneyHasNotMoved`<br>one obligation left: `TestEitherOutstandingObligationKeepsARefundClaimable`<br>no obligation left: `TestClaimSkipsAFullyDischargedReversal`<br>parked: `TestClaimSkipsAParkedReversal` | – |
| C113 `ReadOrderCancellationState` (completed refunds) `store/refunds.go` | all eight: n/a, it reads the local refund status | completed: `TestBulkRunSkipsAnAbandonedRefundWithoutCallingPayments` (names "unfixed quantity" or "fixed quantity", then "/", then "zero quantity, reversal discharged" or "zero quantity, reversal outstanding")<br>pending: `TestBulkRunSkipsAnAbandonedRefundWithoutCallingPayments` (names "unfixed quantity" or "fixed quantity", then "/", then "zero quantity, reversal discharged")<br>an obligation of this refund: none<br>an obligation of another refund: none (shared with an obligation of this refund) | – |
| C114 `guard_abandonment_disposition` (SQL trigger) `store/migrations/0027_refund_outcomes.sql` | all eight: n/a, it reads the state of a reserved abandonment | pending to finalized: `TestMigration0027DispositionRules` (after the rows: pending to finalized)<br>another change: `TestMigration0027DispositionRules` (rows "change the reason", "finalize and rewrite", "delete", "truncate") | – |
| C115 `order_exchanges_abandonment_write_once` (SQL trigger) `store/migrations/0028_exchange_abandonments.sql` | all eight: n/a, it reads the recorded progress and no outcome | a changed refund fact, a changed failed reference: `TestMigration0028AbandonmentFieldsAreWriteOnce` (rows "change the refund fact", "change the provider failure")<br>another changed field: `TestMigration0028AbandonmentFieldsAreWriteOnce` (rows "change the start time", "change the target return time", "clear the terminal marker", "clear the write-off with the terminal marker") | – |
| C116 `Service.Abandon` (recorded abandonment) `exchangeabandon/service.go` | all eight: n/a, it reads the recorded abandonment and no outcome | the same operator and reason: `TestAnInterruptedAbandonmentResumesFromItsRecordedProgress` (row "after the reservation")<br>another operator or reason: `TestTheFirstOperatorAndReasonPairOwnsTheAbandonment` (rows "pending", "after a recorded failure", "after completion")<br>not started: `TestAbandonAnUpgradeRefundsTheDeltaReturnsTheTargetAndJournals` (one case; the loop compares the call order) | – |
| C117 `Service.reserve` (replacement refunds that changed) `exchangeabandon/service.go` | all eight: n/a, it reads local refunds and no outcome | a change in the first two inspections: `TestAFullValidRefundSetFitsTheCommandDeadline`<br>a change in each inspection: none | – |
| C118 `ReserveExchangeAbandonment` (recorded abandonment) `store/exchange_abandonment.go` | all eight: n/a, it reads the recorded abandonment and no outcome | not started, the same pair, another pair: `TestReserveResumesTheSamePairAndRefusesAnother` (the same pair, then the inputs "Grace Operator" and "another reason")<br>a switch before the lock: `TestReserveRechecksTheSwitchUnderTheLock`<br>not settled: none (shared with C132) | – |
| C119 `Service.drive` (abandoned exchange) `exchangeabandon/service.go` | all eight: n/a, it reads the abandonment marker and no outcome | abandoned before the command: `TestATerminalAbandonmentReplaysWithZeroRemoteCalls` (the subtest name is the unit price: upgradeUnit, downgradeUnit, evenUnit)<br>abandoned during the command: `TestAnOverlappingCommandThatReloadsTheTerminalRowStops` (rows "journal available", "journal unavailable") | – |
| C120 `Service.settle` (abandoned exchange) `exchanges/settlement.go` | all eight: n/a, it reads a typed error of C109 | – | abandoned exchange: `TestAReplayFromAnUnsettledBasisAnswersAbandonedWhenTheAbandonmentWins` (row "paused at the final settlement")<br>other error: none |
| C121 `Service.finish` `exchanges/settlement.go` | all eight: n/a, it reads a typed error of C109 | not abandoned: `TestAnExchangeReplayAfterTheAbandonmentReportsItsState` (the replay of a started abandonment) | abandoned exchange: `TestAnExchangeReplayAfterTheAbandonmentReportsItsState`, `TestAReplayThatLosesTheLockToTheTerminalCommitAnswersAbandoned`<br>other error: none |
| C122 `resumeRelease` (owner of the operation) `recovery/runner.go` | all eight: n/a, it ignores the operation status and C7 reads the recorded outcome | own operation, absent: `TestAReleaseResumesOnOwnOrAbsentEvidenceOnly` (rows "own operation", "no operation")<br>an ignored captured status, a regression control: `TestReleasePendingReusesTheRecordedOutcome`<br>no owner: `TestAMissingOwnerIsRetried` (row "release_pending") | another order: `TestAnotherOrdersOperationIsParkedAndNeverActedOn` (rows "release_pending, declined", "release_pending, timeout", "release_pending, no_side_effect", "release_pending, invalid_instrument")<br>a failed read: `TestAReleaseResumesOnOwnOrAbsentEvidenceOnly` (row "failed read") |
| C123 `resolveCreated` (zero-total order) `recovery/runner.go` | all eight: n/a, it reads whether an operation exists and C3 reads the outcome | an operation on a confirmation_pending order: `TestZeroConfirmationPendingWhoseLookupFindsAnOperationParksOnce` (rows "unresolved", "captured", "declined", "timeout")<br>an operation on a created order: `TestZeroCreatedWhoseLookupFindsAnOperationKeepsTheExistingBranches` (rows "captured confirms and completes with no completion fact", "unresolved operation asks the provider for status")<br>absent on a confirmation_pending order: `TestZeroConfirmationPendingWithNoOperationCompletes`<br>absent on a created order: `TestZeroCreatedWithNoOperationAndAnIntentFactIsCompletedNotReleased` | a failed read: `TestZeroConfirmationPendingWhoseLookupFailsRetriesWithoutConfirming`, `TestZeroLookupErrorRetriesAndIsNeverReadAsNotFound` |
| C124 `Service.unknown` (lost write after an uncertain answer) `checkout/service.go` | all eight: n/a, C9 and C67 read the answer first | the write holds: `TestAChargeWithoutADirectAnswerIsPaymentUnknown` (rows "redirect 307", "redirect 302", "cut 200 body"), `TestA200WithoutACaptureIsPaymentUnknown` (rows "the status of a refused token", "an empty object")<br>a lost write after no complete answer: none<br>a lost write after a 200 without a capture: none (shared with a lost write after no complete answer) | – |
| C125 `Service.complete` (lost write after the capture) `checkout/service.go` | all eight: n/a, C9 reads the answer first | the write holds: `TestAConfirmFailureLeavesAnOrderPendingWithoutACompletionFact` (rows "paid", "zero total")<br>a lost write on a parked order: `TestCheckoutConsultsTheParkedTruthWhenItsGuardedWriteLoses` | – |
| C126 `Service.Exchange` (settled exchange) `exchanges/settlement.go` | all eight: n/a, it reads whether the exchange is settled | settled at the first read: `TestResumingAnExchangeMakesNoSecondProviderMovement` (the second retry), `TestAnExchangeReplayAfterTheAbandonmentReportsItsState`<br>settled before the bind: `TestAReplayFromAnUnsettledBasisAnswersAbandonedWhenTheAbandonmentWins` (rows "fresh request paused at its bind", "paused at the basis bind")<br>not settled: `TestAnInterruptedExchangeResumesFromItsPersistedBasis` | – |
| C127 `Service.settle` (settlement marker before the money) `exchanges/settlement.go` | all eight: n/a, no money has moved at this point in this attempt | marked: `TestTheHandlerMarksSettlingBetweenFinalizeAndTheProvider` (row "the marker is set before the provider is called")<br>a refused finalize, not marked: `TestTheHandlerMarksSettlingBetweenFinalizeAndTheProvider` (row "a refused finalize leaves the exchange unwindable")<br>an unwound exchange: `TestAnExchangeUnwoundBeforeTheMoneyMovesNoMoney`<br>another failed mark: `TestAnExchangeWithoutItsMarkerMovesNoMoney` | – |
| C128 `MarkExchangeSettling` `store/exchange_unwind.go` | all eight: n/a, it reads the settlement marker of the exchange | not marked, already marked: `TestMarkingSettlingTwiceKeepsTheFirstInstant`<br>an unwound exchange: `TestMarkingSettlingReportsAnExchangeThatWasUnwound` | – |
| C129 `LoadWedgedExchange` (settled exchange) `store/exchange_unwind.go` | all eight: n/a, it reads whether the exchange is settled | settled, absent: `TestLoadWedgedExchangeRefusesSettledAndUnknown`<br>not settled: `TestATerminalTargetClaimBeforeFinalizeWedgesTheExchangeAndIsUnwound` | – |
| C130 `UnwindWedgedExchange` (settled exchange or settlement in progress) `store/exchange_unwind.go` | all eight: n/a, it reads the settlement markers of the exchange | settled: `TestUnwindRefusesASettledExchangeAndItSurvives`<br>settlement in progress: `TestUnwindRefusesAnExchangeWhoseSettlementIsInFlight`<br>an old settlement marker: `TestAStaleSettlingMarkerNoLongerVetoesTheUnwind`, `TestTheFreshnessCheckAndTheDeleteUseTheSameClock`<br>no settlement marker: `TestUnwindFreesTheSourceOrderForBothAnExchangeAndARefund`<br>a new attempt during the unwind: `TestAnAttemptThatRacesTheUnwindKeepsTheExchange` | – |
| C131 `CompleteExchangeSettlement` (settled or unwound exchange) `store/exchanges.go` | all eight: n/a, its callers read the money evidence first | not settled: `TestCompleteExchangeSettlementIsOnceOnly`<br>already settled: `TestCompleteExchangeSettlementIsOnceOnly`, `TestReplayRepairsASettledExchangeThatOwesNoEvent`<br>an unwound exchange: `TestSettlingAnUnwoundExchangeFailsLoudly`<br>no basis: none | – |
| C132 `SettledExchange.stateError` `store/exchange_abandonment.go` | all eight: n/a, it reads whether the exchange is settled and switched | not settled, already switched: `TestFreshEligibilityRefusesEachIneligibleShape` (the steps "unsettled" and "switched", before the subtests)<br>settled and not switched: `TestLoadSettledExchangeIsOrganizerScoped` (both organizers of the loop) | – |
| C133 `BindOrderRefund` (existing refund) `store/refunds.go` | all eight: n/a, it reads whether a refund exists under the key | no refund, the same request, another request under the key: `TestBindOrderRefundReplayReturnsTheSameRefund` | – |
| C134 `Runner.process` (quantity ceiling that moved) `bulkrefund/runner.go` | all eight: n/a, it reads a typed error of the refund bind | – | more than the order: `TestCeilingMovingUnderTheRunnerClearsTheFixedQuantity` |
| C135 `Runner.record` (final or retry) `bulkrefund/runner.go` | all eight: n/a, it reads the result of the run and the attempt count | below the cap, at the cap: `TestTheAttemptBudgetIsSpentOneDrivePerPass`<br>a final code: `TestDefiniteRefusalIsTerminalOnTheFirstAttempt`<br>an interruption before the refund: `TestInterruptedPreDriveClaimIsHandedBackWithoutCharge`<br>the charge for an interruption after the refund: `TestADrivenAttemptIsChargedOnAContextThatOutlivesTheCaller`<br>the return of the claim after that interruption: `TestInterruptedRunResumesWithoutSkipOrDuplicate` (the second run)<br>a success: `TestPaidOrderStillTakesTheRefundPath`<br>a void with an obligation outstanding: none (code gap: it is made final, as in C144, TKT-724) | – |
| C136 `Runner.resolveQuantity` (existing refund or new quantity) `bulkrefund/runner.go` | all eight: n/a, it reads the local refund and no outcome | no refund, a refund of an earlier run: `TestSecondRunOverARefundedBookReportsAlreadyRefunded` (the first run, then the second)<br>a fixed quantity with a refund of an earlier run: `TestResumedSecondRunStillReportsAlreadyRefunded`<br>a fixed quantity without a refund of an earlier run: none | – |
| C137 `Runner.resolveQuantity` (quantity left) `bulkrefund/runner.go` | all eight: n/a, it reads the refund totals of the order and no outcome | quantity left: `TestRunOnceRefundsEveryNonFullOrderExactlyOnce` (the fresh order and the partial order)<br>nothing left: `TestForeignOutstandingReversalIsTerminalNotRetried`<br>an order without money: `TestZeroPriceOrderIsVoidedNotRefunded`<br>money without a refundable unit amount: `TestNonCompedOrdersAreReportedNotVoided` (rows "zero face with captured fees", "negative unit amount")<br>an order that is not completed: none<br>a fixed quantity above the quantity left: none | – |
| C138 `Runner.classify` (refund of an earlier run) `bulkrefund/runner.go` | all eight: n/a, it reads the recorded attribution of the refund | a refund of an earlier run: `TestSecondRunOverARefundedBookReportsAlreadyRefunded` (the second run), `TestResumedSecondRunStillReportsAlreadyRefunded`<br>a refund of this run: `TestPaidOrderStillTakesTheRefundPath` | – |
| C139 `Runner.classify` (money returned and obligations) `bulkrefund/runner.go` | all eight: n/a, it reads the refund totals of the order and no outcome | full and discharged: `TestPaidOrderStillTakesTheRefundPath`<br>an obligation outstanding: `TestMoneyBackWithOutstandingReversalIsNotASuccess`, `TestObligationsAreReportedSeparately`<br>an obligation of this refund is retried: none<br>an obligation of another refund is final: none<br>a refund that is not full: none | – |
| C140 `fullyRefundedPlan` `bulkrefund/runner.go` | all eight: n/a, it reads the refund totals of the order and no outcome | discharged: `TestRunOnceRefundsEveryNonFullOrderExactlyOnce` (the full order)<br>an obligation outstanding: `TestForeignOutstandingReversalIsTerminalNotRetried`<br>the recorded money with an obligation outstanding: `TestBulkRunClassifiesAPaymentsRefusalAfterAnAbandonment` (row "abandoned, replacement reversal outstanding") | – |
| C141 `Runner.process` (decided before the refund) `bulkrefund/runner.go` | all eight: n/a, it reads the decision of C49, C85, C137 or C140 | final: `TestForeignOutstandingReversalIsTerminalNotRetried`<br>not final: `TestPreDriveRetryableFailureConsumesAttemptBudget` (rows "LookupRefund fails on a row with no fixed quantity", "FixQuantity fails after a lookup miss and an order-state read") | – |
| C142 `Runner.process` (final or retry after the refund) `bulkrefund/runner.go` | all eight: n/a, it reads the decision of C85 or C139 | an abandoned refund with a final decision: `TestBulkRunClassifiesAPaymentsRefusalAfterAnAbandonment` (row "abandoned, replacement reversal outstanding")<br>an abandoned refund with a failed read: none<br>a final decision of C139: none<br>a decision of C139 that is not final: none | – |
| C143 `Runner.finalize` (interrupted failure) `bulkrefund/runner.go` | all eight: n/a, it reads the result of the run | an interrupted failure: none<br>an interrupted success: none | – |
| C144 `Runner.processVoid` `bulkrefund/runner.go` | all eight: n/a, a void of an order without money has no outcome | the voided result of a discharged void: `TestZeroPriceOrderIsVoidedNotRefunded` (the store of the test is a fake)<br>a discharged void is final without a retry: none<br>the write of the voided result: none (code gap: the database refuses it, TKT-724)<br>an obligation outstanding: none (code gap: the run does not retry it, TKT-724) | a refused void: `TestBulkVoidOfACompedReplacementAfterTheAbandonmentReservationIsRefused` (rows "fresh void", "void bound before the reservation")<br>another void error: none |
| C145 `voidFailureCode` `bulkrefund/runner.go` | all eight: n/a, it reads a typed failure only | – | not voidable: `TestBulkVoidOfACompedReplacementAfterTheAbandonmentReservationIsRefused` (rows "fresh void", "void bound before the reservation")<br>an order with money: none<br>another void error: none |
| C146 `voidProblem` `api/voids.go` | all eight: n/a, it reads a typed failure only | – | an unknown order: `TestVoidProblemMapsANoRowsMissTo404`<br>an order with money: `TestAPaidOrderCannotBeVoided`<br>not voidable: `TestStaffVoidOfACompedReplacementAfterTheAbandonmentReservationAnswers409` (rows "fresh void", "void bound before the reservation")<br>a conflict: n/a, the bind of a void adopts an existing void and returns no conflict<br>another void error: none |
| C147 `Runner.confirmAndComplete` `recovery/runner.go` | all eight: n/a, it reads the answer of Inventory about the claim, after another row read the outcome | a claim that Inventory confirms: `TestConfirmationPendingConfirmsAndCompletes`<br>a captured order without a claim: `TestCapturedOrderWithGoneClaimIsRefundedSamePass`, `TestZeroCreatedWhoseLookupFindsAnOperationKeepsTheExistingBranches` (row "captured with a gone claim is compensated") | – |
| C148 `Runner.finishRefunded` `recovery/runner.go` | all eight: n/a, it reads the answer of Inventory about the claim, after another row read the outcome | a claim that Inventory releases: `TestReconciliationRequiredRefundsCapturedMoney`<br>a refunded order with a confirmed claim: `TestReconciliationRequiredRefundAgainstConfirmedClaimIsParkedOnly` | – |
| C149 `Runner.releaseAndFail` `recovery/runner.go` | all eight: n/a, it reads the answer of Inventory about the claim, after another row read the outcome | a claim that Inventory releases: `TestReleasePendingReusesTheRecordedOutcome`<br>a failed order with a confirmed claim: `TestFailedOrderWithConfirmedClaimIsParkedNotJournalled` | – |
| C150 `Runner.completeZero` `recovery/runner.go` | all eight: n/a, it reads the answer of Inventory about the claim, after another row read the outcome | a claim that Inventory confirms: `TestZeroConfirmationPendingWithNoOperationCompletes`<br>an order without money and without a claim: `TestZeroCompletionWithAGoneClaimParksAndNeverCompensates` (rows "confirmation_pending", "created") | – |
| C151 `ReleaseStuckOrder` `store/recovery.go` | all eight: n/a, it reads the attempt count of the recovery | below the cap, at the cap: `TestParkingBoundaryIsExactlyMaxRecoveryAttemptsDrivenFailures`<br>a stale claim: `TestStaleRecoveryClaimantCannotDisturbSuccessor` | – |
| C152 `ClaimStuckOrders` `store/recovery.go` | all eight: n/a, it selects by the order status and the parking, and C25 reads the status | an order that recovery can claim: `TestEligibleUnparkedMembershipByInputClass` (rows "status payment_unknown", "status confirmation_pending", "status release_pending", "status reconciliation_required, unparked")<br>a final order: `TestEligibleUnparkedMembershipByInputClass` (rows "status completed, outside the set", "status declined, outside the set", "status timeout, outside the set", "status refunded, outside the set")<br>a parked order: `TestEligibleUnparkedMembershipByInputClass` (rows "parked", "status reconciliation_required, parked") | – |
| C153 `CompleteOrder` `store/store.go` | all eight: n/a, it reads the order status, after another row read the outcome | an order to complete, a completed order: `TestCompleteOrderReturnsOneCanonicalReferenceConcurrently`<br>an order in another status: none<br>an order that changed during the write: none | – |
| C154 `ReleaseReversalClaim` `store/refund_reversal.go` | all eight: n/a, it reads the obligations and the attempt count of a completed refund | no progress at the cap: `TestAReversalThatNeverProgressesParks`<br>no progress below the cap: `TestTheAttemptIsChargedByTheReleaseNotTheClaim`<br>progress: `TestProgressResetsTheAttemptBudgetAndClearsTheBackoff`<br>discharged by another writer: `TestAReversalCompletedBySomeoneElseIsNotParked`<br>a stale claim: `TestReleaseIsFencedByTheClaimToken` | – |
| C155 `ReleaseExchangeReversalClaim` `store/exchange_reversal.go` | all eight: n/a, it reads the obligations and the attempt count of a settled exchange | no progress at the cap: `TestAnExchangeThatNeverProgressesParks`<br>no progress below the cap: `TestProgressReadsEachColumnAgainstItsOwnClaimTimeObservation`<br>progress that discharges the exchange: `TestProgressOnTheCapacityAloneResetsTheBudget` (the attempt count)<br>the progress condition alone, the discharge condition alone: n/a, a claimed exchange is always switched with its capacity not returned, so for the attempt count the two conditions are true together<br>the retry time after progress: none<br>an exchange that waits for its switch after a repair cleared it: none<br>a stale claim: none<br>a claim of another organizer: `TestReleaseIsFencedByTheFullCompositeKey` | – |
| C156 `ClaimOutstandingExchangeReversals` `store/exchange_reversal.go` | all eight: n/a, it reads the settlement marker and the obligations of an exchange | not settled: n/a, the schema allows a switch only after the settlement, so the switch condition already excludes it<br>an exchange without settlement and switch, a regression control: `TestConjunct1AnUnsettledExchangeIsNotClaimed`<br>settled but not switched: `TestAnExchangeAwaitingItsSwitchIsNeverClaimedAndAccruesNoState`<br>switched with capacity outstanding: `TestOnceAccessConfirmsTheSwitchTheRowBecomesActionable`<br>discharged: `TestConjunct2AFullyDischargedExchangeIsNotClaimed`<br>parked: `TestConjunct3AParkedExchangeIsNotClaimed` | – |
| C157 `source.settle` (finish or retry a refund or a void) `reversal/runner.go` | all eight: n/a, it reads the obligations of the row | discharged and outstanding: `TestTheRunnerRecordsWhatADriveAchieved` | – |
| C158 `source.settle` (finish or retry an exchange) `reversal/runner.go` | all eight: n/a, it reads the obligations of a settled exchange | discharged and capacity outstanding: `TestTheRunnerRecordsWhatADriveAchieved`<br>not switched: `TestARowWhoseTicketsCanAdmitIsNeverComplete` | – |
| C159 `Service.requireIssuedReplacement` `refunds/service.go` | all eight: n/a, it reads the switch marker and the issued tickets | no issued ticket: `TestStaffRefundOfAnUnissuedReplacementNeverReachesPayments` (row "zero issued tickets"), `TestBulkRefundOfAnUnissuedReplacementNeverReachesPayments`<br>issued tickets: `TestBulkRefundOfAnUnissuedReplacementNeverReachesPayments` (the second pass)<br>a recorded switch: `TestStaffRefundOfARecordedSwitchDispatchesWithoutAccess`<br>an order that is not a replacement: `TestAnOrdinaryRefundIsNotAReplacementOfAnotherOrganizersExchange` (one case; its loop writes the rows)<br>a replacement whose exchange was unwound: `TestAnUnwoundReplacementStaysOne` (the older refund) | Access is not available: `TestStaffRefundOfAnUnissuedReplacementNeverReachesPayments` (row "access unavailable") |
| C160 `VerifyExchangeGrossFacts` `store/exchange_abandonment.go` | all eight: n/a, it compares the two gross facts of an exchange | no fact: `TestVerifyExchangeGrossFactsRefusesEachDisagreement` (rows "reversed fact missing", "sold fact in another organizer"), `TestAMissingGrossFactStopsBeforeAnyRemoteCall`<br>a fact that differs: `TestVerifyExchangeGrossFactsRefusesEachDisagreement` (rows "reversed fact on another order", "sold fact for another buyer", "reversed fact of another type", "sold fact in another currency", "reversed amount is not the source gross", "sold amount is not the target gross") | – |
| C161 `SettledExchange.consistencyError` `store/exchange_abandonment.go` | all eight: n/a, it compares the rows of an exchange and its replacement | consistent rows: `TestLoadSettledExchangeIsOrganizerScoped` (the exchange of each organizer)<br>one row that differs: `TestFreshEligibilityRefusesEachIneligibleShape` (each row of the list inconsistencyCases)<br>rows that differ after the start: `TestAStartedAbandonmentWithInconsistentRowsStopsBeforeAnyRemoteCall` (rows "source reservation in another organizer", "replacement reservation in another organizer", "replacement reservation on another hold") | – |
| C162 `ReserveExchangeAbandonment` (identities that changed) `store/exchange_abandonment.go` | all eight: n/a, it compares the ids and amounts of the exchange | a changed identity: `TestReserveRefusesIdentitiesThatChangedSinceTheLoad`<br>the same identities: `TestReserveResumesTheSamePairAndRefusesAnother` (the first call) | – |
| C163 `Service.drive` (recorded target return) `exchangeabandon/service.go` | all eight: n/a, it reads the recorded progress of the abandonment | not recorded: `TestAnInterruptedAbandonmentResumesFromItsRecordedProgress` (row "after inventory returned the target, before Commerce recorded it")<br>recorded: `TestAnInterruptedAbandonmentResumesFromItsRecordedProgress` (row "after the journal appended, before the terminal Commerce commit") | – |
| C164 `Service.Exchange` (recorded basis) `exchanges/settlement.go` | all eight: n/a, it reads whether the money basis is recorded | a recorded basis: `TestAnInterruptedExchangeResumesFromItsPersistedBasis`<br>a basis that another request recorded before the bind: `TestALateFirstRequestAsksAgain` (row "late bind")<br>a basis that another request recorded after the bind: `TestALateFirstRequestAsksAgain` (row "late basis") | – |
| C165 `RecordExchangeBasis` `store/exchanges.go` | all eight: n/a, it reads the recorded money basis | no basis: `TestTheWriterOfABasisIsToldItWroteIt`<br>a basis of another request: `TestTheLoserOfABasisRaceContinuesWithTheWinnersBasis`<br>no exchange: `TestRecordExchangeBasisRefusesAnExchangeThatDoesNotExist` | – |
| C166 `LookupExchangeFor` `store/exchanges.go` | all eight: n/a, it reads whether an exchange exists under the key | the same request, another request under the key: `TestLookupExchangeForRefusesADifferentRequestUnderTheSameKey`<br>no exchange: none | – |
| C167 `LoadExchangeSource` `store/exchanges.go` | all eight: n/a, it reads the order status and the identity of a replacement order | a completed order: `TestLoadExchangeSourceWritesNothing`<br>an order that is not completed: none<br>the replacement order of an exchange: `TestAReplacementIsNotExchangedAgain` (row "load") | – |
| C168 `BindOrderExchange` (existing exchange) `store/exchanges.go` | all eight: n/a, it reads whether an exchange exists under the key | no exchange, the same request, another request under the key: `TestBindOrderExchangeReplayReturnsTheSameExchange` | – |
| C169 `mapBindInsertError` `store/exchanges.go` | all eight: n/a, it reads the constraint that a write broke | – | another exchange of the order, the same identity, the same key, another constraint: `TestABindCollidingOnTheExchangeIdentityReportsConflict`<br>another error: none |
| C170 `BindOrderRefund` (order that cannot be refunded) `store/refunds.go` | all eight: n/a, it reads the order status, the amount, the exchanges and the identity of a replacement order | an order that is not completed: `TestBindOrderRefundRejectsNonCompletedOrder` (inputs "created", "payment_unknown", "confirmation_pending", "release_pending")<br>an exchanged order: `TestExchangeAndRefundCannotBothReverseTheSameOrder`<br>an order without money: `TestBindOrderRefundRejectsZeroAmountOrder`<br>the replacement order of an exchange: `TestAReplacementIsNotRefunded` (rows "fresh", "zero price", "abandoned refund") | – |
| C171 `BindOrderVoid` (existing void) `store/voids.go` | all eight: n/a, it reads whether a void exists | the same caller, another key: `TestBindOrderVoidReplaysAcrossDifferentRequestKeys`<br>another caller: `TestBindOrderVoidIsAdoptedByASecondCaller` | – |
| C172 `BindOrderVoid` (order that cannot be voided) `store/voids.go` | all eight: n/a, it reads the order status, the amounts and the exchanges | an order that is not completed: `TestBindOrderVoidGuards` (row "an incomplete order is not voidable")<br>an exchanged order: `TestVoidAndExchangeExcludeEachOtherInBothDirections` (row "exchange first, then void")<br>an order with money: `TestBindOrderVoidRefusesAPaidOrder`, `TestBindOrderVoidRefusesAZeroFaceOrderThatCapturedFees` | – |
| C173 `advanceOrderRefundProjection` `store/refunds.go` | all eight: n/a, it reads the refunded quantity and no outcome | a part of the order, the full order: `TestRefundLeavesCheckoutStatusCompleted`<br>an order of another organizer: `TestOrderRefundProjectionScopeMissRollsBackTheCompletion` | – |
| C174 `FixCancellationRequestedQuantity` `store/cancellation_refunds.go` | all eight: n/a, it writes the quantity and the attribution of the run | the recorded attribution to an earlier run: none<br>another quantity than the fixed one: none<br>a stale claim: none | – |
| C175 `FinalizeCancellationOrder` `store/cancellation_refunds.go` | all eight: n/a, it writes the result that its caller chose, one time | no result, a stale claim: `TestFinalizeCancellationOrderIsClaimFencedAndOnceOnly`<br>a recorded result: none<br>a voided result: none (code gap: the database refuses it, TKT-724) | – |
| C176 `ChargeCancellationAttempt` `store/cancellation_refunds.go` | all eight: n/a, it reads the attempt count of the claim | a first charge: `TestCancellationAttemptsAreChargedPerFailedPass` (row "a retryable failure charges one and KEEPS its lease")<br>a second charge on one claim: `TestCancellationAttemptsAreChargedPerFailedPass` (row "charging twice on one claim charges once")<br>a stale claim: `TestCancellationAttemptsAreChargedPerFailedPass` (row "a stale claimant cannot spend its successor's budget") | – |
| C177 `RecordRefundedOutside` (recorded outcome) `store/refund_outcomes.go` | all eight: n/a, it reads the recorded outcome of a refund | no outcome: `TestRecordRefundedOutsideCompletesWithTheOutcomeAsEvidence`<br>the same outcome: `TestRecordRefundedOutsideReplayAndConflict` (the exact repeat, before the subtests)<br>another outcome: `TestRecordRefundedOutsideReplayAndConflict` (rows "reason", "operator", "external ref"), `TestRecordRefundedOutsideConflictsWithAnAbandonedOutcome` | – |
| C178 `ReserveAbandonment` (recorded outcome) `store/refund_outcomes.go` | all eight: n/a, it reads the recorded outcome of a refund | no outcome: `TestReserveAbandonmentInsertsResumesAndConflicts` (the first call)<br>the same abandonment: `TestAbandonmentReplayAndConflict` (the reserve after the finish)<br>an outside refund: `TestReserveAbandonmentRefusesAnOutsideOutcome`<br>an abandonment of another operator or reason: none | – |
| C179 `FinishAbandonment` (recorded outcome) `store/refund_outcomes.go` | all eight: n/a, it reads the recorded outcome of a refund | no outcome: `TestFinishAbandonmentFinalizesWithTheOutcome`<br>the same abandonment: `TestAbandonmentReplayAndConflict` (the locked replay)<br>an abandonment of another operator or reason: `TestAbandonmentReplayAndConflict` (inputs "reason", "operator")<br>an outside refund: none | – |
| C180 `UnparkOrder` `store/recovery.go` | all eight: n/a, it reads the parking and the order status, and C25 reads the status | a parked order that recovery can claim: `TestUnparkedOrderIsClaimedAgainByTheRunnerForEveryClaimableStatus` (inputs "created", "payment_unknown", "confirmation_pending", "release_pending", "reconciliation_required")<br>an order that is not parked: `TestUnparkRefusesAnUnparkedOrderDistinguishably`<br>a parked final order: `TestUnparkRefusesANonClaimableStatusDistinguishably`<br>an unknown order: `TestUnparkRefusesAnUnknownOrderDistinguishably` | – |
| C181 `ClaimCancellationOrders` `store/cancellation_refunds.go` | all eight: n/a, it reads whether the bulk run recorded a result | an order without a result: `TestClaimCancellationOrdersIsBatchBounded`<br>an order with a result: `TestRunCompletesOnlyWhenEveryRowIsTerminal` | – |
| C182 `EnumerateCancellationBook` `store/cancellation_refunds.go` | all eight: n/a, it reads the order status and no outcome | a completed order, an order that is not completed: `TestEnumerateCancellationBookScopesTheSlot` | – |
| C183 `Runner.process` (void or refund) `bulkrefund/runner.go` | all eight: n/a, it reads the plan of C137 | an order without money: `TestZeroPriceOrderIsVoidedNotRefunded`<br>an order with money: `TestPaidOrderStillTakesTheRefundPath` | – |
| C184 `CompleteFinishedCancellationRuns` `store/cancellation_refunds.go` | all eight: n/a, it reads whether each order of the run has a result | an order without a result, all orders with a result: `TestRunCompletesOnlyWhenEveryRowIsTerminal`<br>a run that does not have all its orders yet: none<br>a run that is already completed: none | – |
| C187 `refundOrder` (totals of the answer) `api/refunds.go` | all eight: n/a, it reads whether the refund was completed before this request | a refund that this request completed: `TestDocumentedOperationHappyPathDrivers` (the refund of one ticket)<br>a refund that was already completed: none | – |
| C188 `OrderCancellationState.Outstanding` `store/refunds.go` | all eight: n/a, it reads the open obligations of the refunds | no obligation: `TestPaidOrderStillTakesTheRefundPath`<br>capacity outstanding: `TestForeignOutstandingReversalIsTerminalNotRetried`<br>tickets outstanding: n/a, the schema allows the capacity return only after the void, so capacity is then outstanding too | – |
| C189 `sameIdentities` `store/exchange_abandonment.go` | all eight: n/a, it compares the ids and amounts of the exchange | the same identities: `TestReserveResumesTheSamePairAndRefusesAnother` (the first call)<br>another target hold: `TestReserveRefusesIdentitiesThatChangedSinceTheLoad`<br>another source order: none<br>another source reservation: none<br>another source hold: none<br>another replacement order: none<br>another replacement reservation: none<br>another buyer: none<br>another quantity: none<br>another difference: none<br>another currency: none | – |
| C190 `Service.Void` (replay) `refunds/service.go` | all eight: n/a, it reads whether a void was recorded before this request | no void: `TestACompedOrderIsVoidedAndItsSeatComesBack` (the first void)<br>a recorded void: `TestACompedOrderIsVoidedAndItsSeatComesBack` (the second request, with another key)<br>a recorded void with another id: n/a, the id is made from the organizer and the order | – |
| C191 `ExchangeAbandonedFact.equal` `store/exchange_abandonment.go` | all eight: n/a, it compares two copies of one fact | the same fact: `TestFinishAppendsTheFactAndTheTerminalMarkerTogether` (rows "upgrade", "downgrade", "even")<br>another amount, write-off, time, buyer, fact id, refund fact or source gross: `TestFinishRefusesAFactTheRowDoesNotDescribe` (rows "amount", "write-off", "occurred", "buyer", "fact id", "refund", "source sum")<br>another order: none<br>another currency: none<br>another difference: none<br>another organizer or exchange: n/a, C108 reads the row by these two ids first | – |
| C192 `Service.Refund` (payment call for a replacement) `refunds/service.go` | all eight: n/a, it reads the answer of C159 | no issued ticket: `TestStaffRefundOfAnUnissuedReplacementNeverReachesPayments` (row "zero issued tickets"), `TestBulkRefundOfAnUnissuedReplacementNeverReachesPayments` (the first pass), `TestAnUnwoundReplacementStaysOne` (the older refund)<br>issued tickets: `TestBulkRefundOfAnUnissuedReplacementNeverReachesPayments` (the second pass) | Access is not available: `TestStaffRefundOfAnUnissuedReplacementNeverReachesPayments` (row "access unavailable") |
| C193 `Service.reserve` (evidence before the reservation) `exchangeabandon/service.go` | all eight: n/a, C15 reads the status of the charge | all the evidence agrees: `TestAbandonAnUpgradeRefundsTheDeltaReturnsTheTargetAndJournals` (one case; the loop compares the call order)<br>an exchange that is not eligible: none<br>a missing gross fact: `TestAMissingGrossFactStopsBeforeAnyRemoteCall`<br>money evidence that disagrees: `TestDeltaEvidenceThatDisagreesStopsBeforeTheReservation` (rows "upgrade capture declined", "downgrade leg incomplete")<br>a replacement refund that is completed or has a leg: `TestReplacementRefundsDecideTheReservation` (rows "a completed refund refuses", "a pending refund with a leg refuses") | – |
| C194 `Service.drive` (consistency before the remote calls) `exchangeabandon/service.go` | all eight: n/a, it reads the answer of C161 | consistent rows: `TestAnInterruptedAbandonmentResumesFromItsRecordedProgress` (row "after the reservation")<br>rows that differ after the start: `TestAStartedAbandonmentWithInconsistentRowsStopsBeforeAnyRemoteCall` (rows "source reservation in another organizer", "replacement reservation in another organizer", "replacement reservation on another hold") | – |
| C195 `IsChargeWindowExpired` `peerevidence/charge.go` | all eight: n/a, it reads a refusal and no outcome | the coded body: `TestChargeWindowExpired` (row "coded")<br>a body that is not this refusal: `TestChargeWindowExpired` (rows "missing error", "null error", "other error", "missing code", "other code", "duplicate code", "case alias", "unknown member", "trailing content", "token refusal") | – |
| C196 `Service.charge` (expired charge window) `checkout/service.go` | all eight: n/a, the refusal is not an outcome | – | the coded 409: `TestAnExpiredChargeWindowAwaitsReconciliation` (row "coded 409")<br>a plain 409: `TestAnExpiredChargeWindowAwaitsReconciliation` (row "plain 409")<br>the coded body with a 500: `TestAnExpiredChargeWindowAwaitsReconciliation` (row "coded body with a 500"; a control of the status test, because Payments cannot send it)<br>an ordinary 500: n/a, C67 has it |
| C197 `Service.unknown` (lost write after an expired window) `checkout/service.go` | all eight: n/a, it reads the order and no outcome | the write holds: `TestAnExpiredChargeWindowAwaitsReconciliation` (row "coded 409")<br>lost with a durable answer: `TestAnExpiredChargeWindowAwaitsReconciliation` (row "coded 409, recovery moved the order")<br>lost with no durable answer: `TestAnExpiredChargeWindowAwaitsReconciliation` (row "coded 409, the write is lost") | – |
| C198 `Service.charge` (expired charge window) `exchanges/money.go` | all eight: n/a, the refusal is not an outcome | – | the coded 409: `TestAnUpgradeIsNotSettledByA200WithoutACapture` (row "coded 409")<br>a plain 409: `TestAnUpgradeIsNotSettledByA200WithoutACapture` (row "plain 409")<br>the coded body with a 500: `TestAnUpgradeIsNotSettledByA200WithoutACapture` (row "coded body with a 500"; a control of the status test, because Payments cannot send it)<br>no complete answer: n/a, C11 reads it first |
| C199 `RefusedCharge` `peerevidence/charge.go` | declined, timeout, invalid_instrument: `TestRefusedCharge` (rows "declined", "timeout", "refused token")<br>captured: `TestRefusedCharge` (row "captured with a 402")<br>authorized, unknown, voided, refunded: n/a, Payments never writes them on a charge | a status and a body that do not agree: `TestRefusedCharge` (rows "timeout with a 402", "declined with a 408", "declined with a 200", "refused token with a 409")<br>a body that is not a result: `TestRefusedCharge` (rows "a 402 without a result", "a 408 of a proxy", "a 400 without a code") | – |
| C200 `Service.charge` (evidence of the key after a 409) `exchanges/money.go` | all eight: n/a, C14 reads them first | refused: `TestALostRefusalDoesNotBlockTheNextCardAndChargesOnce`<br>present: `TestAnotherCardAfterACaptureDoesNotChargeAgain`<br>a refusal of an earlier attempt: `TestASlowRequestDoesNotChargeAfterTheAttemptThatCaptured`<br>absent: `TestAnUpgradeIsNotSettledByA200WithoutACapture` (row "plain 409")<br>refused, and the source is admitted, not issued or unknown: `TestTheNextAttemptNeedsAnAdmissionAnswer` (rows "admitted", "not issued", "failed")<br>refused, and another request started a later attempt: `TestTheNextAttemptNeedsAnAdmissionAnswer` (row "skipped attempt") | another order: `TestAFirstChargeConflictNeedsARefusal` (row "another owner")<br>another failed read: `TestAFirstChargeConflictNeedsARefusal` (row "a failed read") |
| C201 `ChargeRefused.Code` `exchanges/settlement.go` | declined, timeout, invalid_instrument: `TestARefusedUpgradeCanBePaidWithAnotherCard` (names "declined", "timeout", "invalid_instrument")<br>all others: n/a, C199 returns only these three | – | – |
| C202 `AdvanceExchangeCharge` (SQL) `store/exchange_unwind.go` | all eight: n/a, C199 and C14 read them first | the current attempt, an earlier attempt: `TestAdvanceExchangeChargeStartsOneAttemptForOneRefusal`<br>a settled exchange: `TestAdvanceExchangeChargeRefusesASettledExchange`<br>an unwound exchange: `TestAdvanceExchangeChargeStartsOneAttemptForOneRefusal` | – |
| C203 `MoneyEvidence.NoMoneyMoved` `exchangeunwind/service.go` | all eight: n/a, C14 and C18 read them first | absent, refused, present, indeterminate, an unknown value: `TestTheZeroEvidenceValueRefuses` | – |
| C204 `Service.Unwind` (exchange that is already unwound) `exchangeunwind/service.go` | all eight: n/a, no payment value is read | a record of an unwind: `TestARefusedUpgradeCanBeUnwound`<br>no record: none | – |
| C205 `refuseUnwoundExchange` `store/exchanges.go` | all eight: n/a, it reads the record of an unwind | an unwound exchange, another key: `TestAnUnwoundExchangeIsNotBoundAgain`, `TestAfterAnUnwindTheSameKeyIsRefusedAndANewKeyWorks`<br>an exchange that is unwound during the bind: `TestABindCannotUseAnIdentityThatWasUnwoundMeanwhile` (rows "the unwind committed", "the unwind holds the identity") | – |
| C206 `Service.Exchange` (owner of the target before the bind) `exchanges/settlement.go` | all eight: n/a, it reads the owner of the hold | another reservation owns the target: `TestAnExchangeNeverTakesTheClaimOfAReservation` (row "owned_before_the_bind")<br>no other owner: `TestAnExchangeNeverTakesTheClaimOfAReservation` (row "unowned_target/settles") | a failed read: `TestAnExchangeNeverTakesTheClaimOfAReservation` (row "failed_read/before_the_bind") |
| C207 `Service.settle` (owner of the target before finalize) `exchanges/settlement.go` | all eight: n/a, it reads the owner of the hold | another reservation owns the target: `TestAnExchangeNeverTakesTheClaimOfAReservation` (row "owned_after_the_basis")<br>another reservation owns the target after the money moved: `TestAnExchangeNeverTakesTheClaimOfAReservation` (rows "money_moved/captured_upgrade", "money_moved/completed_downgrade")<br>the own replacement only: `TestAnExchangeNeverTakesTheClaimOfAReservation` (row "own_replacement_exists/settles") | a failed read: `TestAnExchangeNeverTakesTheClaimOfAReservation` (row "failed_read/at_settle") |
| C208 `Service.releaseTarget` (owner of the target before the release) `exchangeunwind/service.go` | all eight: n/a, C38 decides before it | another reservation owns the target: `TestAnExchangeNeverTakesTheClaimOfAReservation` (rows "owned_finalizing_unwind", "even_exchange")<br>no other owner: `TestAnExchangeNeverTakesTheClaimOfAReservation` (row "unowned_target/unwinds") | a failed read: `TestAnExchangeNeverTakesTheClaimOfAReservation` (row "failed_read/before_the_release") |
| C209 `ReservationOwnsHold` (SQL) `store/exchanges.go` | all eight: n/a, it reads the reservations | another reservation, the own replacement, no reservation, another hold, another organizer: `TestAnExchangeNeverTakesTheClaimOfAReservation` (rows "query/another_reservation", "query/own_replacement", "query/no_reservation", "query/another_hold", "query/another_organizer") | – |

The Payments status, void and refund endpoints do not check the owner, by decision ([ADR-090](./ADR-090-commerce-peer-calls-named-credential-direct-answer.md), Limits).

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

- TKT-56, TKT-168, TKT-257 (§Provider-neutral evidence reads), TKT-717 (§Payment outcomes and their readers)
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
