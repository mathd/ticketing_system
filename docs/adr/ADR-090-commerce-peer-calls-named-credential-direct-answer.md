# ADR-090: Commerce peer calls name their credential and accept only a direct, complete answer

Date: 2026-12-21

## Status

Accepted

**Amended by TKT-694 (2026-12-22)** — *rule 7 and the text that depends on it: rule 3, Delivery,
Consequences and Limits.*

**Amended by TKT-586 (2026-12-22)** — *rule 7, Delivery, Consequences and Limits: an operation is
evidence only for the order that owns it.*

**Amended by TKT-661 (2026-12-22)** — *rule 7: its deployment order applies to one step only.*

**Amended by TKT-712 (2026-12-25)** — *rule 7, Delivery and Consequences: the recovery status reader
decodes exactly and requires its three flags.*

**Amended by TKT-734 (2027-01-02)** — *Consequences: inconclusive evidence stops a repeated upgrade.*

## Context

Commerce calls Catalog, Inventory, Payments and Access over HTTP. Payments has its own credential,
which opens Payments and nothing else ([ADR-071](./ADR-071-internal-mutation-ordering-honest-caller.md)
§5). Before TKT-589 these calls had three weaknesses:

- **The URL chose the credential.** A call whose URL started with the configured Payments URL sent
  the Payments credential. Two peers can share a host or a URL prefix. Inventory then received the
  Payments credential.
- **The client followed redirects.** Go repeats the custom `X-Internal-Token` header at the redirect
  target, also on another host. After a 307 or a 308 it also repeats the body. The final answer then
  decided about money or capacity, although the peer did not write it.
- **An incomplete body could be an answer.** Some callers read only the status. A cut body behind a
  200 counted as success.

Recovery had one more weakness: every 404 on an Inventory release or confirm meant that the claim
was gone. A router, a proxy or a wrong base URL also answers 404.

Access had the redirect and the incomplete-body weaknesses on its exchange switch callback to
Commerce.

## Possible Solutions

- **Option 1: name the credential kind at the call site and send through `exactcall`.**
    - Pros:
        - The configured URL has no part in the choice.
        - An omitted kind is an error before any request.
        - Each caller keeps its own error class.
    - Cons:
        - A call site can name a valid but wrong kind. Only a test of that call finds it.
- **Option 2: keep the URL rule and compare the exact host and port.**
    - Pros:
        - Fewer changed lines.
    - Cons:
        - Two peers behind one host still share a credential.
        - A configuration error still sends a secret to the wrong peer.
- **Option 3: refuse redirects in the shared HTTP transport.**
    - Pros:
        - One change covers every caller.
    - Cons:
        - It changes callers that are not internal calls.
        - A client that a caller builds without that transport loses the rule with no error.

## Decision

We adopt option 1.

1. **The call site names the credential kind.** `peercred.Kind` is `None`, `Internal` or `Payments`.
   The zero value and an unknown value are errors, and nothing is sent. `None` is only for a public
   route and sends no internal-token header.
2. **A redirect is never followed.** The target gets no request, no credential and no body. The rule
   is on a copy of the client for each request.
3. **An answer is complete and bounded.** The body is read to its end before the caller sees the
   status as an answer. `Server.call` accepts at most 8 MiB. Recovery, the journal submission,
   the Access callback and the Payments evidence reads (rule 7) accept at most 64 KiB.
4. **A refused answer takes the transport-error class of its call site.** There is no new status or
   code for a client. For example, an unusable charge answer is `payment_unknown`, and an unusable
   release answer is `release_pending`.
5. **Recovery accepts one 404 as proof that a claim is absent.** The body must be exactly
   `{"error":"not found"}`, which Inventory writes for a missing claim. Any other 404 on a release or
   a confirm is `ErrClaimAbsenceUnproven`. Recovery retries, then parks the order through the attempt
   budget ([ADR-016](./ADR-016-checkout-recovery-state-machine.md)).
6. **Access keeps a copy of rules 2 and 3** in its switch callback, because the services share no
   internal package. Only Commerce's own complete 200 acknowledges the switch. A refused callback
   stays unacknowledged ([ADR-063](./ADR-063-exchange-reversal-reconciliation.md) §2, §5).
7. **Absence comes only from the endpoint's exact 404, and each Payments evidence endpoint has one
   reader in Commerce.** The package `services/commerce/internal/peerevidence` reads
   `GET /internal/operations` and `GET /internal/refund-legs` for recovery, the exchange unwind, the
   exchange abandonment and the exchange resume. The body of the 404 must be exactly
   `{"error":"operation not found"}` or `{"error":"refund leg not found"}`. An answer that Payments
   cannot write is an error, not evidence. The error text is fixed: it names the refused rule and
   quotes nothing from the answer, the URL or the key. Each caller decides what the evidence means
   for its operation.

   **The owner is part of the evidence (TKT-586).** Payments stores an operation under (organizer,
   key), and two Commerce orders can have one key. So the caller passes the order that it expects, the
   reader sends `include_order_id=true`, and Payments adds `order_id`, the owner that it stored at the
   bind. The reader gives two different errors:

   - A missing or malformed owner is an unusable answer. It can come from an older Payments build, so
     recovery retries.
   - Another order's id is `ErrOtherOrder`. The owner of an operation never changes, so recovery
     parks the order in one pass ([ADR-016](./ADR-016-checkout-recovery-state-machine.md)). For the
     unwind and the resume the answer is inconclusive, and the abandonment stops as incomplete.

   Payments sends the owner only on request, because a Commerce build from before TKT-586 refuses an
   unknown member. For the step from a build before TKT-586 to a build with it, deploy Payments first and
   roll back Commerce first. A later release has its own order: the
   [table of the build pairs](../runbooks/payments.md#deployment-and-rollback-with-refused-payment-tokens-tkt-661)
   gives the result of each pair (TKT-661). This order does not permit a change between a build with TKT-699 and one without it on
   kept data: recreate the stack ([ADR-067](./ADR-067-wedged-exchange-operator-unwind.md) § 9). Until Payments answers the owner,
   Commerce refuses every operation that it finds. The check is in Commerce, so a rollback of Commerce,
   or an older Commerce process beside a new one, acts on another order's operation as before.

   **The provider status has the same decoder, but its reader stays in `recovery` (TKT-712).**
   `HTTPClients.Status` is the one Commerce reader of `GET /internal/psp/status`. It decodes the 200 with
   `exactcall.Decode`, and refuses an answer in which `terminal_no_side_effect`, `captured` or
   `authorized` is missing or null. Both refusals are `ErrProviderUnresolved`, so recovery retries
   ([ADR-016](./ADR-016-checkout-recovery-state-machine.md)). The error text of these two refusals is
   fixed: it names the refused rule or the flag, and quotes nothing from the answer. The reader is not in
   `peerevidence` because it needs the error classes of `recovery` for the 409 and the 502, and
   `recovery` imports `peerevidence`, so the import would be a cycle.

### Delivery

TKT-589 delivers rules 1 to 6 for `Server.call` and its call sites, the recovery clients, the recovery
journal submission and the Access switch callback. TKT-694 delivers rule 7, and rules 1 to 3 for the
`exchangeunwind` client. TKT-586 delivers the owner check of rule 7 in Payments and in the Commerce
reader. TKT-712 delivers the exact decoder and the three required flags of the status reader.

The status reader refuses an undeclared member. So a Payments build that adds a member to the status
answer needs a Commerce build that declares it first, and the rollback order is Payments first.
This order does not permit a change between a build with TKT-699 and one without it on
kept data: recreate the stack ([ADR-067](./ADR-067-wedged-exchange-operator-unwind.md) § 9).

## Consequences

- **Positive:**
    - A shared host, a shared URL prefix or a redirect no longer sends the Payments credential to
      another service.
    - A redirect or a cut body cannot confirm a charge, release capacity or acknowledge a journal
      fact.
    - A generic 404, or a 404 with another body, cannot make recovery report that a claim is gone.
    - A generic 404 cannot make recovery release the seats of a charge, and it cannot make the unwind
      delete the binding of a charged buyer.
    - Recovery and the exchange commands do not act on an operation that Payments records for another
      order.
    - A status answer without one of its flags cannot make recovery release seats, move money or
      complete an order.
- **Negative:**
    - A peer that must move behind a redirect needs a new configured URL first.
    - The rules exist in two copies, one in Commerce and one in Access.
    - A 404 without the exact absence body on the operation read parks a stuck paid order and keeps its
      seats. Before, recovery released them.
    - A generic 404 no longer starts the second admission read of an exchange resume.
      For an upgrade, an inconclusive answer now stops the repeat with 502 before the charge (TKT-734,
      [ADR-039](./ADR-039-exchange-settles-the-difference.md) §2). The exchange waits until Payments
      answers again.
      For a downgrade, ADR-039 requires a resume for an inconclusive answer, so a refund can settle
      before Access refuses the switch of an admitted source. The refusal does not undo the settlement:
      the buyer keeps the refund and the platform writes off the delta.
    - A scan can still come after the admission answer of an upgrade and before its switch. The
      [abandonment](../runbooks/order-recovery.md#settled-exchange-without-a-ticket-switch-tkt-498)
      then refunds the delta when the provider accepts the refund. If the provider refuses it
      permanently, the buyer stays charged and the target claim stays held, and
      [no command resolves that state](../runbooks/order-recovery.md#the-provider-refused-the-delta-refund-tkt-588)
      until TKT-588 ships.
    - Payments answers an empty currency for an operation that has `provider_state='captured'` and no
      `request_currency`. The reader refuses that answer, and the order parks.
    - A capture without a money pair is a valid answer when its owner is valid. An operation from before
      Payments migration 0002 has no stored owner either, so the reader refuses it. Recovery retries,
      then parks the order. There is no backfill.
    - If Payments adds a status member before Commerce declares it, recovery refuses each status answer
      that carries it. Commerce does not release a hold, move money or complete an order on the basis of
      that answer. Payments can already have recorded a capture, or it can record one during the status
      call. On a later eligible pass, recovery can read the recorded result of the operation. For a
      `created` or `payment_unknown` order with a capture, recovery can complete the order if Inventory
      confirms the claim. If the claim is gone, recovery queues compensation. A temporary error can cause
      another retry. Recovery asks for status again for a queued compensation. An unresolved order can
      park when the replay window expires or when it uses its last attempt.

### Limits

- The owner check is in the Commerce reader. The Payments status, void and refund endpoints still act
  by organizer and key, and do not check the owner.
- A kind cannot stop a valid but wrong choice of kind.
- An empty configured credential still sends an empty header. The peer refuses the call, so a missing
  secret does not look like a public call.
- Without a Payments credential, `peercred.NewTokens` uses the internal one. Only the startup check in
  `cmd/commerce` (`credentialsAreDistinct`) makes the production credentials distinct.
- The exact 404 body does not prove which service answered. When `PAYMENTS_URL` names another
  Payments instance, that instance gives a valid absence, and recovery still releases the seats.
- When Go cannot parse the `Location` of a 3xx, the caller gets Go's own transport error, not an
  `exactcall.RedirectError`. No request goes to a target, but the error text quotes the `Location`
  value, and recovery can store that text in `recovery_last_error`. The evidence reads of rule 7 are
  the exception: they give a fixed text and no raw cause.
- **A refund 422 above 64 KiB is a narrow exception to the first-answer parking rule of
  [ADR-032](./ADR-032-stripe-behind-the-psp-port.md) (§Refund rule 3).** Its
  `provider_ref` has no maximum length. Recovery treats the oversize refusal as unresolved, so it
  retries and then parks without the reference. The operator gets the reference from the provider. A
  retry starts no second refund on the condition that ADR-032 gives in its amendment for TKT-347:
  Stripe keeps the failed refund in its refund list. No provider reference near this size is known.

## References

- TKT-586, TKT-589, TKT-694, TKT-712
- [ADR-016](./ADR-016-checkout-recovery-state-machine.md)
- [ADR-032](./ADR-032-stripe-behind-the-psp-port.md) — [each payment outcome, its readers and their tests](./ADR-032-stripe-behind-the-psp-port.md#payment-outcomes-and-their-readers-tkt-717)
- [ADR-063](./ADR-063-exchange-reversal-reconciliation.md)
- [ADR-071](./ADR-071-internal-mutation-ordering-honest-caller.md)
- [ADR-088](./ADR-088-backoffice-upstream-redirects.md)
