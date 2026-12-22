# ADR-090: Commerce peer calls name their credential and accept only a direct, complete answer

Date: 2026-12-21

## Status

Accepted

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
   status as an answer. `Server.call` accepts at most 8 MiB. Recovery, the journal submission and
   the Access callback accept at most 64 KiB.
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

### Delivery

TKT-589 delivers these rules for `Server.call` and its call sites, the recovery clients, the recovery
journal submission and the Access switch callback. TKT-694 owns two remaining parts: the strict reader
of Payments operations, and the `exchangeunwind` client. Until TKT-694 is delivered, that client
follows redirects.

## Consequences

- **Positive:**
    - A shared host, a shared URL prefix or a redirect no longer sends the Payments credential to
      another service.
    - A redirect or a cut body cannot confirm a charge, release capacity or acknowledge a journal
      fact.
    - A generic 404, or a 404 with another body, cannot make recovery report that a claim is gone.
- **Negative:**
    - A peer that must move behind a redirect needs a new configured URL first.
    - The rules exist in two copies, one in Commerce and one in Access.

### Limits

- A kind cannot stop a valid but wrong choice of kind.
- An empty configured credential still sends an empty header. The peer refuses the call, so a missing
  secret does not look like a public call.
- Without a Payments credential, `peercred.NewTokens` uses the internal one. Only the startup check in
  `cmd/commerce` (`credentialsAreDistinct`) makes the production credentials distinct.
- The exact 404 body does not prove which service answered.
- When Go cannot parse the `Location` of a 3xx, the caller gets Go's own transport error, not an
  `exactcall.RedirectError`. No request goes to a target, but the error text quotes the `Location`
  value, and recovery can store that text in `recovery_last_error`.
- **A refund 422 above 64 KiB is a narrow exception to the first-answer parking rule of
  [ADR-032](./ADR-032-stripe-behind-the-psp-port.md) (§Refund rule 3).** Its
  `provider_ref` has no maximum length. Recovery treats the oversize refusal as unresolved, so it
  retries and then parks without the reference. The operator gets the reference from the provider. A
  retry starts no second refund on the condition that ADR-032 gives in its amendment for TKT-347:
  Stripe keeps the failed refund in its refund list. No provider reference near this size is known.

## References

- TKT-589, TKT-694
- [ADR-032](./ADR-032-stripe-behind-the-psp-port.md)
- [ADR-063](./ADR-063-exchange-reversal-reconciliation.md)
- [ADR-071](./ADR-071-internal-mutation-ordering-honest-caller.md)
- [ADR-088](./ADR-088-backoffice-upstream-redirects.md)
