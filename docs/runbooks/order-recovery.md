# Order, refund, and exchange recovery

Local Compose procedures. Run commands from the repository root. Configuration comes from
[configuration](../configuration.md); safety and approval rules remain in [AGENTS.md](../../AGENTS.md).
Load only the section needed for the operation. Historical examples retain their ticket IDs.

## Parked recovery orders (TKT-146)

Commerce's recovery runner re-drives orders stranded in a non-terminal state. When an order
exhausts its budget (`MaxRecoveryAttempts`, 10), `ReleaseStuckOrder` sets `recovery_parked_at` and
stops: `ClaimStuckOrders` excludes parked rows, so **nothing in the service revisits a parked
order** (ADR-016 §Decision 1, deliberately — an order that failed ten re-drives should not keep
failing them on a timer). `ParkForReconciliation` parks the harder case, moving the order to
`reconciliation_required`.

While Payments is down, the runner claims nothing and charges no attempt. It logs
`recovery pass skipped: payments is not ready` at each interval, and the orders stay due. Restore Payments: the
next pass continues without an operator. A wrong `PAYMENTS_URL` gives the same line. An outage of Inventory or
of the payment provider still uses the attempts.

Parking hands the problem to a human. These two commands are what the human uses.

```bash
docker compose exec commerce /app list-parked
# order=0f9c… status=release_pending attempts=10 parked_at=2026-08-19T14:02:11Z \
#   terminal_outcome=timeout last_error=psp unreachable
# order=1a3e… status=reconciliation_required attempts=4 parked_at=2026-08-18T09:41:55Z \
#   terminal_outcome=<none> last_error=captured payment whose claim is gone

docker compose exec commerce /app unpark-order 0f9c…  "psp restored; re-driving (OPS-4412)"
```

Both need only the service's usual `DATABASE_URL`. `list-parked` exits **zero** when nothing is
parked — "nothing to do" is not a failure, the same contract `reconcile-pins` states — and non-zero
only on a store failure, so a wrapper can tell an empty queue from a broken one.

**What `unpark-order` does, exactly.** It clears `recovery_parked_at`, resets `recovery_attempts`
to 0, makes the order due immediately, and clears any stale claim and lease. `recovery_last_error`
is **retained** as operator context. The attempts reset is not cosmetic: `ReleaseStuckOrder`
re-parks on `recovery_attempts >= MaxRecoveryAttempts`, so clearing the marker alone would buy
exactly one re-drive before the order parked again.

**What it does not do — and this is the part to be careful about.** It does not resolve the order.
It makes the order *drivable again* by the existing runner under the existing rules; whether the
re-drive succeeds depends on whatever was failing. It never touches `status`, never reads or writes
`terminal_outcome`, never calls the PSP, and writes no money column.

**It is not, however, a decision with no bearing on money.** A parked `reconciliation_required`
order may hold **captured** funds (ADR-016 §Consequences), and clearing its marker is what re-admits
it to the runner. When the runner decides on a payment operation, it first requires that the operation
belongs to the order. An operation of another order parks the order again, with no status, refund or
void call: see [Payment operation of another order](#payment-operation-of-another-order-tkt-586). What
happens to a `reconciliation_required` order with its own operation depends on the provider evidence:

- `captured` **with positive durable captured-amount evidence** → submitted for refund, and only
  *afterwards* does `inventory.Release` discover whether the claim was already confirmed, re-parking
  as *"refunded money against a confirmed claim"* when it was.
- `captured` **with no such evidence** → re-parks in one pass as *"operation predates durable provider
  evidence"*, without refunding. An operation from before Payments migration 0002 does not get this far:
  it has no stored owner, so the order retries and parks after ten attempts.
- anything else → the shared provider-status decision table (voids release, refunded finishes,
  unknown retries).

Two parked shapes have no owner check:

- A `release_pending` order with `terminal_outcome=not_attempted` retries its release. The runner recorded
  that outcome because Payments had no operation. If Inventory answers that the claim is confirmed, the
  order parks for reconciliation.
- A paid `confirmation_pending` order retries its confirmation. Its own charge succeeded. If Inventory
  answers that the claim is gone, the runner queues the order for compensation and can refund it in the
  same pass.

That ordering is the runner's and predates these commands — any unparked `reconciliation_required`
row reaches it, and migration 0005's backfill created a population of them — but it is what an
operator is switching on.

So: **read `last_error` and establish what the order actually needs before unparking one.** If the
underlying condition has not been fixed, the order burns a fresh budget of ten attempts and parks
again. If it is a `reconciliation_required` row whose claim may have been confirmed or manually
repaired, resolve that first — after the owner check, the runner decides on PSP evidence and not on the
claim.

**A `last_error` that starts with `lookup payment operation: payments operation read`** means that
Payments gave no usable answer about the charge. The order keeps its status and its seats, and no
money moved in that pass. The rest of the text names the cause:

- `HTTP 404 is not the endpoint's own absence answer`, `payments redirect refused`,
  `the body is not one object of the declared shape` or `upstream response body too large`: a router,
  a proxy or a wrong `PAYMENTS_URL` probably answered. Correct the route.
- `unexpected HTTP status`: a 5xx is a Payments or a proxy fault, and a 401 is a credential fault.
- `no complete answer`: the request or its answer failed. Payments was not reachable, the request
  timed out or was cancelled, or a redirect had a malformed `Location`, which is a routing fault.
- `the answer is cut`: the connection closed before the end of the answer.
- `the operation has no valid order id`: Payments did not name the owner of the operation. An older
  Payments build does not send it, and an operation from before Payments migration 0002 has none. Use
  [the procedure for a missing owner](#the-operation-has-no-valid-order-id), not the next paragraph.
- Any other text names a rule that the Payments record breaks. Read the record before you unpark.
  `the capture evidence is not a valid money pair` can be an operation that has the provider state
  `captured` and no stored currency. On a retained Payments database, this optional read-only query
  counts those operations:

  ```sql
  SELECT count(*) FROM payment_operations WHERE provider_state='captured' AND request_currency IS NULL;
  ```

After you correct the cause, read the `status` of the payment operation of each order
([query 2](#payment-operation-of-another-order-tkt-586)), because `list-parked` does not show it.
Then run `unpark-order` for each order, with two exceptions. For
`the operation has no valid order id`, unpark only through its own procedure. For an order whose
`terminal_outcome` or payment operation is `invalid_instrument`, use
[the table for a refused token](#refused-payment-token-tkt-661) first.

**`unpark-order` refuses three ways, distinguishably**, because during an incident the three call for different
next actions: the order does not exist (wrong id); the order is not parked (someone already did
this, or it was never parked); the order's status is not one the runner can claim. The third is
reachable only by a direct database write — no code path in the service produces a parked row with
a non-claimable status — and it is a fail-closed guard, because clearing the marker there would
look like a resolution while leaving the order just as unreachable.

**Every unpark is recorded** in `order_recovery_unparks`: the order, when, the operator's stated
reason, and the pre-unpark attempts, park timestamp and last error — the three values the unpark
destroys on the order row. The reason is required and cannot be blank; it is the only part of the
record a later reader cannot reconstruct.

**Scope of that claim (ADR-021).** This is evidence about an **honest operator**. It is append-only
by application behaviour, not tamper-evident: anyone holding commerce's database credentials can
insert, alter or delete these rows and nothing here detects it. The migration's `Down` refuses while
evidence exists, which protects against an accidental rollback — not against a writer.

### Refused payment token (TKT-661)

The code that reads this outcome, and the test of each reader, are in [ADR-032](../adr/ADR-032-stripe-behind-the-psp-port.md#payment-outcomes-and-their-readers-tkt-717).

`terminal_outcome=invalid_instrument` means that Payments refused the payment token and recorded the refusal. While
such an order is `release_pending` and not parked, recovery finishes it: it reads the operation again, releases the
hold, journals `order.failed` and sets the status `invalid_instrument`. That status is terminal and needs no action.
If Inventory answers that the claim is confirmed, the order parks as `reconciliation_required` and keeps the outcome.

**Before you unpark such an order, use this table.** It also applies after you correct a lookup fault, and to an order
that parked before Commerce had this state. `list-parked` gives the status and the `terminal_outcome`. Query 1 of
[the next section](#payment-operation-of-another-order-tkt-586) gives the organizer.

<a name="read-a-checkout-key"></a>

**Read a checkout key as hex.** A buyer can choose this key, and it can contain quotes, backslashes, backquotes and
tabs. A terminal shows a tab as spaces, so do not copy the key itself. For a refund, the
[disposition query](#inspect-one-refunds-disposition) gives the order id. In the Commerce database
(`docker compose exec postgres psql -U postgres -d commerce`), read the key as hex and its digest:

```sql
SELECT encode(convert_to(idempotency_key, 'UTF8'), 'hex') AS key_hex,
       encode(sha256(convert_to(idempotency_key, 'UTF8')), 'hex') AS key_sha256
FROM orders WHERE id = '<order-id>';
```

<a name="read-an-exchange-charge-key"></a>

**For the charge of an exchange upgrade, use this query instead.** The source order does not hold this key: Commerce
makes it from the exchange id. The listings [`list-wedged-exchanges`](#wedged-exchange-operator-unwind) and
[`list-settled-unswitched-exchanges`](#1-list-the-candidates) show the id as `exchange=` and the organizer as
`organizer=`. In the Commerce database, run:

```sql
SELECT encode(convert_to(k, 'UTF8'), 'hex') AS key_hex,
       encode(sha256(convert_to(k, 'UTF8')), 'hex') AS key_sha256
FROM (SELECT 'exchange-charge:' || id || CASE WHEN charge_attempt > 0 THEN ':' || charge_attempt ELSE '' END AS k
      FROM order_exchanges WHERE id = '<exchange-id>') c;
```

The key holds the charge attempt. Each refused card starts a new one, so this is the only key that can have the buyer's money.
For an exchange that was unwound, read `exchange_id` and `pre_charge_attempt` from `order_exchange_unwinds`.

In the SQL queries of this runbook, put `key_sha256` in place of `<key-sha256>`. The
[shell step](#prove-the-provider-failure) needs both values: put `key_hex`, as one line, in place of `<key-hex>`, and
`key_sha256` in place of `<key-sha256>`. When a query with `<key-sha256>` gives no row, compare the 64 characters with
the Commerce result again before you conclude that the row does not exist.

Then, in the Payments database (`-d payments`), read the owner and the result:

```sql
SELECT order_id, status FROM payment_operations
WHERE organizer_id = '<organizer-id>' AND encode(sha256(convert_to(idempotency_key, 'UTF8')), 'hex') = '<key-sha256>';
```

| Order | Its own operation | Action |
|---|---|---|
| `created`, `payment_unknown` or `reconciliation_required`, no `terminal_outcome` | `invalid_instrument` | Run `unpark-order`. Recovery records the outcome, releases the hold and finishes the order. For `reconciliation_required`, do this only with a Commerce build that has TKT-707 and a Payments build that has TKT-661 or later ([how to test](payments.md#deployment-and-rollback-with-refused-payment-tokens-tkt-661)). |
| `release_pending`, `terminal_outcome=invalid_instrument` | `invalid_instrument` | Run `unpark-order`. Recovery releases the hold and finishes the order. |
| `reconciliation_required`, with a `terminal_outcome` | `invalid_instrument` | First make sure that Inventory can release the claim, because a confirmed claim parks the order again. Then run `unpark-order`. Recovery records the current answer, releases the hold and finishes the order. This needs a Commerce build with migration 0031 or later. |
| Any other combination | | Do not unpark. Reconcile by hand. |

Examples of the last row:

- The operation has no result (`status` is NULL). Payments refused the token but did not record it, for one of these
  reasons: its build is older than TKT-661 (with Stripe, older than TKT-687); there was an earlier attempt under the
  same key; a status call reached the provider step first; the connection to Stripe sent the charge again; or the
  write failed. Recovery asks for the provider status, which normally proves nothing after a refused token, so the
  order would park again. With the fake provider, its `last_error` normally says
  `provider status proves nothing; retrying`. A build from before TKT-712 also wrote the outcome in this text, after
  `provider status`, for example `provider status "unknown"`. With Stripe, `last_error` normally says
  `psp status: provider state unresolved; compensation stays bound`.
- The order is `release_pending` with another outcome or none. Recovery finishes with the outcome of the order and does
  not correct it from the operation.
- The order is `reconciliation_required` with a `terminal_outcome`, and the Commerce build is older than migration 0031.
  Recovery cannot record an outcome again. After ten attempts the order parks again with the `last_error`
  `record terminal outcome: order changed state during recovery`.

If the operation has another owner or no owner, use the next section.

### Payment operation of another order (TKT-586)

**`payment operation belongs to another order; manual reconciliation required`** means that the key of
this order names a payment operation that Payments stored for a different order of the same organizer.

- **The money belongs to the other order.** Do not refund or void under this key for the parked order.
  The Payments endpoints act by organizer and key, and do not check the owner.
- **The park does nothing to the seats.** Recovery makes no Inventory call, so the claim keeps the state
  that it has. A `finalizing` claim does not expire: it keeps its seats, and no command releases it
  (TKT-700). A `held` claim can still expire. A claim that expired or was released stays gone.
- **`unpark-order` does not help.** The owner of an operation never changes, so the next pass parks the
  order again with the same text. Only a Commerce build with TKT-586 does this. An older runner has no
  owner check, and it can refund the money of the other order. Keep the order parked while an older
  runner can claim it: see [Deployment and rollback order](#deployment-and-rollback-order).

Before you decide anything, read three things:

1. In the Commerce database, the key, the organizer and the hold of the order:

   ```sql
   SELECT o.id, r.organizer_id, o.idempotency_key, r.hold_id
   FROM orders o JOIN reservations r ON r.id = o.reservation_id WHERE o.id = '<order-id>';
   ```

2. In the Payments database, the owner and the `status` of the operation. First
   [read the digest of the key](#read-a-checkout-key):

   ```sql
   SELECT order_id, status FROM payment_operations
   WHERE organizer_id = '<organizer-id>' AND encode(sha256(convert_to(idempotency_key, 'UTF8')), 'hex') = '<key-sha256>';
   ```

3. In the Inventory database, the state of the claim:

   ```sql
   SELECT status, expires_at FROM claims WHERE organizer_id = '<organizer-id>' AND id = '<hold-id>';
   ```

Then reconcile the two orders by hand.

**Checkout refuses the keys that can cause this.** `POST /orders` answers 400
`Idempotency-Key uses a reserved prefix` for a key that starts with `exchange-charge:`, `exchange:` or
`partner:`. A buyer who repeats an older checkout under such a key also gets this 400, with no order
state, even when that order completed. Read the state from `GET /orders/{id}` and tell the buyer.

**Find the older orders.** This read-only query on the Commerce database gives the orders that a checkout
stored under a reserved key, and the orders of one organizer that have the same key. A result is a
candidate, not a proven error: read its owner in Payments with steps 1 and 2. Its `id` is the order id.

```sql
SELECT id, status, idempotency_key, recovery_parked_at, slot_id
FROM (SELECT o.id, o.status, o.idempotency_key, o.recovery_parked_at, r.reseller_id, r.slot_id,
             count(*) OVER (PARTITION BY r.organizer_id, o.idempotency_key) AS orders_with_key
      FROM orders o JOIN reservations r ON r.id = o.reservation_id) c
WHERE orders_with_key > 1
   OR idempotency_key LIKE 'exchange-charge:%'
   OR (idempotency_key LIKE 'exchange:%' AND NOT EXISTS (
         SELECT 1 FROM order_exchanges x WHERE x.replacement_order_id = c.id))
   OR (idempotency_key LIKE 'partner:%' AND reseller_id IS NULL);
```

**Check a completed candidate before you refund it or exchange it for a cheaper ticket.** Before TKT-586,
recovery could complete an order on the payment of another order, for example a checkout under the charge
key of an exchange, or a second checkout under the key of the first. Commerce sends the stored key with a
refund or a downgrade, and Payments does not check the owner, so the money comes out of the other order's
payment. When the owner in Payments is not the order itself, do not refund or downgrade it. Reconcile by
hand. A cancellation run refunds without this question, so check the candidates of that event first.
Commerce refuses a new refund and a new exchange of a replacement order (TKT-734), so for such an order this check is only for
a refund or an exchange that already exists.

#### The operation has no valid order id

A `last_error` that ends with `the operation has no valid order id` has two possible causes: Payments is
older than Commerce, or the stored owner is NULL. No money moved and no seat was released on that
answer. The order kept its status and parked after ten attempts. One procedure covers both causes:

1. Deploy the Payments build that sends the owner.
2. Run `list-parked`. The candidates are the orders whose `last_error` ends with that text.
3. For each candidate, read its organizer in the Commerce database (query 1 above), and
   [the digest of its key](#read-a-checkout-key).
4. Read the owner and the `status` of the operation in the Payments database (query 2 above).
5. Run `unpark-order` only when that owner is the order's own id **and** the claim checks of this runbook
   allow it. If the `status` of the operation or the `terminal_outcome` of the order is
   `invalid_instrument`, [the table for a refused token](#refused-payment-token-tkt-661) must also allow
   it. A NULL owner, the nil UUID, the id of another order or a missing row needs a manual reconciliation.

#### Deployment and rollback order

**This procedure is only for builds without TKT-699, on data that no build with TKT-699 used.** To get a build with
TKT-699, recreate the stack ([the TKT-699 rule](../development.md#commerce-and-inventory-on-kept-data-tkt-699)): a new stack does not need these steps.

This order is only for the step from a build before TKT-586 to a build with it. "New" and "older" in this
section mean with and without TKT-586. A later release has its own order: see
[the next section](#deploy-commerce-with-the-refused-token-state-tkt-661) for TKT-661, and
[the table of the build pairs](payments.md#deployment-and-rollback-with-refused-payment-tokens-tkt-661) for the
result of each pair.

**Deploy Payments first, then Commerce. Roll back Commerce first, then Payments.** With the new Commerce
and an older Payments, every operation that Commerce finds has no owner. Recovery then retries and parks
the orders that need the read, and for an upgrade `unwind-exchange` and `abandon-exchange` do not finish.
No money moves on such an answer. If Commerce went first, deploy Payments. Recovery then decides the
orders that are not parked: it finishes the ones that own their operation and parks the others. Use the
procedure above for the parked ones.

**Only the new Commerce runner has the owner check.** A rollback of Commerce brings the defect back, also
with the new Payments: an older runner acts on the operation of another order for each order that it can
claim. The same is true while old and new Commerce processes run together. Before a rollback, run
`list-parked`, and do not unpark an order that has the text `payment operation belongs to another order`
until all runners are new again.

#### Deploy Commerce with the refused-token state (TKT-661)

**This procedure is only for builds without TKT-699, on data that no build with TKT-699 used.** To get a build with
TKT-699, recreate the stack ([the TKT-699 rule](../development.md#commerce-and-inventory-on-kept-data-tkt-699)): a new stack does not need these steps.

Do this before you deploy a Payments build that records refused tokens. During an overlap of two Payments builds, or
after a Payments rollback, an older Payments process answers 200 for an operation that a newer one refused. An older
Commerce process takes that 200 as a payment, so it must end first.

1. Use the checkout and the `.env` of the running stack. The checkout must contain the commit that adds the capture
   check of the charge answer, and must have no local change. The first command below prints that commit, the second
   must print `contained`, and the third must print nothing:

   ```bash
   added=$(git log --diff-filter=A --format=%H origin/main -- \
     services/commerce/internal/peerevidence/charge.go); echo "$added"
   git merge-base --is-ancestor "$added" HEAD && echo contained
   git status --porcelain
   ```

   Use the project name and the Compose files of the running stack in every command below. `docker compose ls` shows
   both. The function is correct for a stack that `make up` started. Change it for another project or other files. The
   last command must show the running Commerce container:

   ```bash
   compose() { docker compose -p ticketing -f compose.yaml -f compose.direct-ports.yaml "$@"; }
   compose ps commerce
   ```

2. Build both images, then replace the container. Without the build, `up` can start the old image and still
   succeed:

   ```bash
   compose build commerce-migrate commerce
   compose up -d --wait commerce
   ```

3. Check the result. The query must print `t`, and the two image ids must be equal:

   ```bash
   compose exec -T postgres psql -U postgres -d commerce -Atc \
     "SELECT is_applied FROM goose_db_version WHERE version_id=29 ORDER BY id DESC LIMIT 1"
   container=$(compose ps -q commerce)
   docker inspect --format '{{.Image}}' "$container"
   docker image inspect --format '{{.Id}}' "$(docker inspect --format '{{.Config.Image}}' "$container")"
   ```

4. After the old container exits, wait **at least 60 seconds**. The longest outbound HTTP timeout of the Commerce
   server is 30 seconds, and `abandon-exchange` waits at most 35 seconds for one answer.

**Rollback of Commerce.** The first sentence of this section applies to the rollback too. The target must contain TKT-586. The Down of migration 0029 refuses while an order carries
`invalid_instrument`, and the migration can stay: the older build does not write the value. That says nothing about the
Payments build. After a Payments build recorded refused tokens, an older Commerce can take the 200 of an older Payments
as a payment, so never run these two together:
[the rollback rule](payments.md#deployment-and-rollback-with-refused-payment-tokens-tkt-661) has the check. The older
Commerce does not know the value either, and it parks a `release_pending` order that carries it. After the upgrade,
use [the table for a refused token](#refused-payment-token-tkt-661) before you unpark it.

### Charge window expired (TKT-703)

Payments answers 409 `charge window expired; manual reconciliation required`, with the code `charge_window_expired`, when
an operation has no result and is older than its limit: the configured `PAYMENTS_STATUS_REPLAY_RETENTION`, at most 23 hours with Stripe (a shorter setting stops the charge sooner). After that time, Stripe can have forgotten the
key, so a new create could take the money twice ([ADR-032](../adr/ADR-032-stripe-behind-the-psp-port.md)). A buyer then gets
409 `order awaiting payment reconciliation`. An exchange upgrade gets 409
`exchange charge can no longer be sent; manual reconciliation required`.

**What the 409 means.** This charge can never be sent while the operation has no result and its limit is past. It is a
statement about now, not about the payment. An attempt that was already at the provider can still record its result, and a
result has no age limit. Thus read the operation again before each decision.

**The age alone never authorizes a release of the hold, an unwind or another payment.**

#### An order whose charge window expired

1. Stop the automatic repeats. Recovery claims an order only after two quiet minutes, and each repeated checkout starts
   them again.
2. Get the organizer and the digest of the key in the Commerce database. This query does not show the key, because a buyer
   chooses it:

   ```sql
   SELECT o.id AS order_id, r.organizer_id,
          encode(sha256(convert_to(o.idempotency_key, 'UTF8')), 'hex') AS key_sha256
   FROM orders o JOIN reservations r ON r.id = o.reservation_id
   WHERE o.id = '<order-id>';
   ```

   Do not use query 1 of [the TKT-586 section](#payment-operation-of-another-order-tkt-586) here: it prints the raw key. If
   a later step needs the key itself, read it [as hex](#read-a-checkout-key).

   <a name="read-an-expired-operation"></a>
3. Read the operation in the Payments database:

   ```sql
   SELECT order_id, status, occurred_at,
          provider_payment_ref IS NOT NULL AS has_reference, provider_payment_ref,
          provider_state, request_amount, request_currency,
          provider_idempotency_key,
          provider_idempotency_key IS NULL AS sent_the_operation_key
   FROM payment_operations
   WHERE organizer_id = '<organizer-id>' AND encode(sha256(convert_to(idempotency_key, 'UTF8')), 'hex') = '<key-sha256>';
   ```

   `order_id` must be this order. If it is not, use [the TKT-586 section](#payment-operation-of-another-order-tkt-586). The
   result is the state at this moment only.
4. Decide from the row:

   | The row | Meaning | Action |
   |---|---|---|
   | `status` has a value | A result arrived, maybe late | This section does not apply any more. Use the procedure for a result below. |
   | `status` is NULL, `has_reference` is `t` | A status call reads the payment at Stripe, at any age. It sends no create. | If the order is not parked, wait for recovery. If it is parked, `unpark-order` can help. First read [what it does](#parked-recovery-orders-tkt-146): a `reconciliation_required` order with a capture is refunded. |
   | `status` is NULL, `has_reference` is `f` | A status call would have to send the create again, so it answers 409 `status replay window expired; manual reconciliation required` | Recovery parks the order. Do not unpark it while the row stays like this: it parks again. Continue with step 5. |

   **The procedure for a result.** `captured`: read the Commerce order `status` and its parking marker together; the
   marker alone does not tell what recovery does. An order in `created` or `payment_unknown` goes on to confirmation.
   An order in `reconciliation_required` (recovery parked it when the status call answered 409) goes to compensation, and
   a proven capture is **refunded**, also after `unpark-order` clears the marker. Read
   [what `unpark-order` does](#parked-recovery-orders-tkt-146) and the compensation precautions there before you choose. `invalid_instrument`: use
   [the table for a refused token](#refused-payment-token-tkt-661). `declined` or `timeout`: no money moved, and recovery
   releases the hold, after an unpark if the order is parked.

   <a name="find-the-payment-of-an-expired-charge"></a>
5. Find the payment in the original Stripe account:
   - **With a reference:** open that PaymentIntent (`pi_…`) directly. Do not search.
   - **Without a reference:** search by time from `occurred_at`, by amount and by currency. A candidate needs a check of
     its idempotency key, if the request log shows it. That visibility was not verified.
   - **The key that Stripe got is not always the key of the order.** Commerce sends Payments an operation key. Payments
     sends Stripe its own provider key.

     | `provider_idempotency_key` | The key at Stripe | How to compare |
     |---|---|---|
     | A value, in any form | Exactly this value. Today it is `psp-charge-v1:` and 64 characters, but another build can have stored another form. A search for the checkout key finds nothing. | Compare the complete text. Do not calculate it again, and do not reject it for its form. |
     | NULL (bound before migration 0008, or by an older build) | The operation key itself | A buyer can choose it, so do not print or copy it from Payments. Compute the SHA-256 of the key from the log and compare it with `<key-sha256>`. Another organizer can have sent the same raw key, so the amount, the currency and the time must agree too. |

     To compute the digest: `IFS= read -r k; printf %s "$k" | sha256sum`, then paste the key from the log.
6. **Read the operation and its owner again (step 3) directly before you decide.** If `status` has a value now, go back to
   step 4.
7. If money was captured, reconcile by hand and record the evidence. **If the search finds nothing, that proves nothing.**
   The log can be incomplete, and the age of the operation is not evidence. Do not ask the buyer to pay again while the
   result is unknown. No command releases this hold.

#### An exchange upgrade whose charge window expired

1. Stop the automatic repeats. Each repeat gets the 409 while the operation has no result and its limit is past. Keep the
   binding and the target.
2. Read `settling` in `list-wedged-exchanges`. If it is `YES` and the last attempt is less than five minutes old, wait: a
   charge can be at the provider now. The listing shows the first attempt only. `unwind-exchange` has the refusal
   `settlement in flight`, with the time of the last attempt, for this time. It asks Payments first, so an
   exchange that has an operation normally gets `indeterminate` or `money moved` also in these five minutes. After five
   minutes, the marker decides nothing. That is not a permission to unwind.
3. Read the operation with [the query of step 3 above](#read-an-expired-operation), with
   [the digest of the exchange charge key](#read-an-exchange-charge-key) and the organizer of the listing. `order_id` is
   the source order, and `request_amount` is the difference that the upgrade charges. Read it again before each decision.

   | The row | Action |
   |---|---|
   | `status` is `captured` | A late result arrived, and the 409 does not apply any more. One repeat of the same exchange request, with the same key and the same payment token, gets this result from the record and can finish the exchange. If it answers `exchange target is unavailable`, use the row `money moved` of [the refusals](#wedged-exchange-operator-unwind). |
   | `status` is `invalid_instrument`, `declined` or `timeout` | No money moved. Use [A refused exchange upgrade](#refused-exchange-upgrade). |
   | `status` is NULL, with a reference | A repeat still gets the 409, because a charge never uses the reference. Open the PaymentIntent in Stripe. |
   | `status` is NULL, without a reference | Search in Stripe as in [step 5 above](#find-the-payment-of-an-expired-charge). Stripe got the provider key, not `exchange-charge:<id>`, unless `provider_idempotency_key` is NULL. |

4. The answers of `unwind-exchange` for such an exchange: `indeterminate` while the operation has no capture evidence, and
   `money moved` when it has. No command finishes or releases an exchange whose operation stays without a result.

### Knowing a parked order exists (TKT-263)

`list-parked` answers *which*, but only when someone runs it. Four gauges answer *how many* and
*how old* without being asked ([ADR-065](../adr/ADR-065-parked-recovery-order-observability.md)):

| Gauge | Reports |
|---|---|
| `commerce.recovery.parked` | Parked orders **excluding** `reconciliation_required` — attempt budget spent, no longer retried. |
| `commerce.recovery.parked.reconciliation_required` | Parked orders in `reconciliation_required`. Separate because these **may** hold captured money and what a re-drive does to one depends on provider evidence. |
| `commerce.recovery.parked.total` | Every parked order. The two above must sum to it. |
| `commerce.recovery.parked.oldest_age_seconds` | Age of the oldest park, measured from `recovery_parked_at`. |

They exported to the OTLP collector like every other metric; in the compose stack they land in the
`lgtm` Prometheus with dots rewritten as underscores (`commerce_recovery_parked`).

**Only parked rows are counted, and the distinction is load-bearing.** An **unparked**
`reconciliation_required` order is a queued compensation the runner is still driving — not a human's
inbox — so it is excluded. If it were counted, these numbers would rise exactly when recovery was
working.

**Reading them.** A steady small count is ordinary residue. A rising count means something upstream
stopped recovering. A flat count with a growing `oldest_age_seconds` means a specific order is stuck
and nobody has looked — which is the case this whole surface exists for, because nothing revisits a
parked order on its own.

**What they do not do.** Nothing fires: there is deliberately **no alert rule and no threshold**
(ADR-065 §4 gives the reasoning — a threshold chosen without production volumes would be muted
within a week). They never unpark anything, and they cannot tell you *which* order — that is still
`list-parked`, and unparking still calls for reading `last_error` first.

## Paid order without tickets: owed completion events

A completed order owes one event to NATS, and Access issues the tickets from it. A settled exchange owes one too, for its
ticket switch. Commerce keeps the event in `completion_outbox` until NATS accepts it
([ADR-016](../adr/ADR-016-checkout-recovery-state-machine.md), amendment of 2026-12-28).

| Gauge | Reports |
|---|---|
| `commerce.completion_outbox.owed` | Events that Commerce still retries. |
| `commerce.completion_outbox.dead_lettered` | Events that NATS rejected and that nothing retries. |
| `commerce.completion_outbox.oldest_age_seconds` | Age of the oldest event of both groups. |

**`owed` stays above zero and the age grows:** NATS does not accept events. Repair NATS or its credentials
([NATS runbook](nats.md)). Then do nothing: each event goes out within five minutes, plus its time in the queue. An outage
never moves an event to the dead letters.

**`dead_lettered` is above zero:** a person must act. Read the cause first:

```bash
docker compose exec -T postgres psql -U postgres -d commerce -c \
  "SELECT event_id, order_id, subject, attempts, dead_lettered_at, last_error
   FROM completion_outbox WHERE published_at IS NULL AND dead_lettered_at IS NOT NULL ORDER BY created_at"
```

- `last_error` contains `the broker rejected the message`: the payload is too large for the server or the stream, or the
  subject is invalid. Correct that limit or the code first. If you do not, the event returns to the dead letters.
- Any other cause: a build from before 2026-12-28 stopped after ten attempts, for example in an outage of about 13
  minutes. The event is good.

Then return the events to the queue. The command takes every dead-lettered event, and the running service publishes the
original bytes:

```bash
docker compose exec commerce /app requeue-dead-lettered-events
# event=9aab… order=1111… subject=platform.commerce.order.completed last_error=publish …: nats: timeout
```

It is safe to repeat. A second run finds nothing, and Access issues tickets only once for the same event.

**Run the command one time after the first deployment of this version**, and again after each rollback past it and new
deployment: an older build stops after ten attempts. It repairs the paid orders that the old limit left without tickets.
Tell the owner first if the list has events of past performances, because their buyers then get tickets that they can no
longer use.

This repairs data of a build that a build with TKT-699 cannot follow ([the TKT-699 rule](../development.md#commerce-and-inventory-on-kept-data-tkt-699)).

**An order that was refunded or voided in the meantime needs no action.** The publication of the event starts the
reversal of its refund, or the void of a comped order, again. The reversal worker then voids the new tickets. Confirm
that `commerce.refund.reversal.outstanding` goes down.

## Refund reversal reconciliation

A refund has two obligations beyond the money: the tickets must be **voided** and the seat's
**capacity returned**. Both are discharged after the money has already moved, so either can be left
outstanding by an access outage, an unset `ACCESS_URL`, or a refund that outruns issuance (access
answers `503` — "not yet", not "nothing to void").

When exchanged tickets leave too few eligible tickets, the exchanged tickets are already void and
Commerce logs `reversal obligation not discharged` with status 409. Commerce leaves this refund's
ticket-voiding and capacity-return obligations outstanding and retries until the row parks
(TKT-527, ADR-038 §5). The exchange may already have returned the same source capacity under its
own operation, so check the exchange's `capacity_returned_at` to see recorded exchange progress.

Since TKT-163 a background runner in commerce drives them to completion. **No operator action is
needed for the ordinary case**, and replaying the refund by hand is no longer the recovery path.

The void of a comped order owes the same two obligations, and the same runner drives it. Its rows are in `order_voids`,
with the same `reversal_*` columns, and the gauges count them with the refunds. For a void, put `order_voids` in
place of `order_refunds` in the query below and remove the line `AND status='completed'`. In the log line, `operation_id`
is the id of the void.

Reading the state of an outstanding reversal:

```sql
-- outstanding obligations, newest first
SELECT id, order_id, tickets_voided_at IS NOT NULL AS voided,
       capacity_returned_at IS NOT NULL AS capacity_back,
       reversal_attempts, reversal_next_attempt_at, reversal_parked_at, reversal_last_error
FROM order_refunds
WHERE (tickets_voided_at IS NULL OR capacity_returned_at IS NULL)
  AND status='completed'
ORDER BY created_at DESC;
```

| State | Means |
|---|---|
| `voided=f`, attempts rising, `parked_at` null | Ticket voiding is outstanding. Read the downstream status in the Commerce WARN `reversal obligation not discharged` for this `operation_id`. `503`: Access has not issued the tickets yet; status `0` with an error: Access is unreachable. Both retry on backoff; nothing to do. `409`: an exchange shortage (TKT-527) or refund-ID reuse; retries cannot succeed, and the row parks. |
| `voided=t`, `capacity_back=f`, `parked_at` null | The tickets no longer admit; the seat has not come back. Under-selling, which is the safe direction. Retrying. |
| `parked_at` set | **The other service refused**, and `reversal_attempts` is 10 or more. `reversal_last_error` says which half. The runner has stopped, so this needs a human. |
| Both timestamps set | Complete. The row is no longer claimed or scanned. |

**A parked refund is almost always a seated partial return.** Inventory refuses to return part of a
seated claim — nothing associates an issued ticket with a seat identity, so no subset of seats can be
derived (TKT-164) — and no number of retries changes that. The buyer has their money and the tickets
are void; only the seat is stuck. Unparking has no operator command yet (TKT-146, which owns the same
gap for parked recovery orders).

**A parked void is different.** A void is always for the whole order, so read `tickets_voided_at` first. If it is empty,
Commerce has no confirmation that the tickets are void, and they can still admit. Find the refusal in the Commerce WARN,
correct its cause, and send the void again to `POST /internal/orders/{id}/voids` of Commerce. The request needs:

- the Commerce staff credential in `X-Commerce-Staff-Write-Token`
- an organizer assertion for the organizer of the order in `X-Catalog-Organizer-Assertion`
- an `Idempotency-Key` of at most 200 bytes that does not start with `cancel:`
- a body with `actor` and `reason`, both not blank

The back office has no form for it. The call continues the first void and does not make a second one. For a parked refund,
send the refund again with its own key.

**An outage does not park a row.** While Access or Inventory is down, each attempt makes the next wait longer, up to five
minutes, and the row stays in the queue. Only a refusal after ten attempts parks it. A build older than migration 0033
also parked rows in an outage. The migration makes all parked rows due again, so after its deployment `parked` drops and
the refused ones come back at their next attempt.

Metrics (commerce's first): `commerce.refund.reversal.outstanding`,
`commerce.refund.reversal.parked`, `commerce.refund.reversal.oldest_age_seconds`. Sustained nonzero
`outstanding` means a downstream is not recovering; any nonzero `parked` means work is owed that
nothing is driving. Alert on `parked`.

Tuning: `REFUND_REVERSAL_INTERVAL` (default `1m`) and `REFUND_REVERSAL_BATCH` (default `16`). A
restart drains immediately, so the interval bounds the steady state, not recovery from a deploy.

**`ACCESS_URL` is required for readiness.** Without it commerce boots and still refunds money, but
ticket voiding can never be discharged — by the runner or anything else — so `/readyz` answers `503`
with `access_configured: unhealthy` while `/healthz` stays green. Rationale, and why this does not
contradict ADR-021 §D6: [ADR-062](../adr/ADR-062-refund-reversal-reconciliation.md) §5.

## Exchange obligation sweep

`order_exchanges` carries two obligations — the switch (`tickets_exchanged_at`) and the source line's
capacity (`capacity_returned_at`). The tickets-switched callback discharges both on the happy path and
answers **502** when capacity is unresolved, which keeps access's message unacknowledged so JetStream
redelivers. The sweep (TKT-259, [ADR-063](../adr/ADR-063-exchange-reversal-reconciliation.md)) is the
backstop for rows redelivery gave up on — a dead-lettered message, or an `order.exchanged` never
consumed.

**The four states, and who owns each:**

| State | Meaning | Who resolves it |
|---|---|---|
| both timestamps set | complete | — |
| switched, capacity outstanding | safe under-sell; inventory refused or was down | **the sweep**, automatically |
| settled, switch not confirmed | access has not told commerce the old tickets stopped admitting | **access** — check its consumer and dead-letter queue |
| parked | no progress after the bounded budget | a human; investigate before unparking |

**The sweep never writes `tickets_exchanged_at`, and never claims a row that lacks it.** That marker
is access's fact, and migration 0011 gates the capacity return on it because freeing the seat while the
ticket still admits is the one ordering that can oversell. A settled exchange whose switch is
unconfirmed is *counted and monitored*, never claimed and never completed by the sweep (ADR-063 §2).
It accrues no attempts or error, so it can never park or block migration 0022's rollback. It becomes
actionable the moment access confirms, with no backoff to wait out. **A rising `awaiting_switch` is an
access incident, not an inventory one** — check access's consumer and its dead-letter queue, not
inventory. If Access records `exchange_refused` because a source ticket was admitted, see
[Settled exchange without a ticket switch](#settled-exchange-without-a-ticket-switch-tkt-498).

**Attempts reset on progress.** An outage of any length costs one attempt per pass while nothing
moves, and the first discharged obligation restores the full budget.

Metrics: `commerce.exchange.reversal.outstanding`, `commerce.exchange.reversal.parked`,
`commerce.exchange.reversal.awaiting_switch`, `commerce.exchange.reversal.oldest_age_seconds`. The age
is measured from **settlement**, not row creation — an exchange is bound before it settles, and a bind
that never settled owes nothing. Alert on `parked` and on a sustained `awaiting_switch`.

Tuning: `EXCHANGE_REVERSAL_INTERVAL` (default `1m`) and `EXCHANGE_REVERSAL_BATCH` (default `16`). A
restart drains immediately, so the interval bounds the steady state, not recovery from a deploy.

Unparking has no operator command yet (TKT-146, which owns the same gap for parked recovery orders).

## Wedged exchange operator unwind

An exchange whose inventory **target claim went terminal** before settlement — `expired`, or an
explicit `finalizing -> released` — answers **409 "exchange target is unavailable"** on every retry,
forever. Its durable `order_exchanges` row then leaves the source order stuck in *both* directions:
`order_exchanges_one_per_source` blocks a corrected exchange, and `BindOrderRefund` counts any
exchange row for the source with no state predicate and refuses the refund. Nothing in the service
resolves it (TKT-255, [ADR-067](../adr/ADR-067-wedged-exchange-operator-unwind.md)).

<a name="refused-exchange-upgrade"></a>

**A refused exchange upgrade is the second case.** The charge of an upgrade can be refused: the caller got a 402 with
`payment_declined`, `payment_timeout` or `payment_token_refused`. No money moved, and the exchange waits with its price and its
target hold. The buyer can pay with another card: send the same exchange request, with the same `Idempotency-Key` and another
payment token. If the buyer does not want to pay, use `unwind-exchange` below. It releases the target hold, unless another
reservation owns it, and this exchange no longer blocks a refund or another exchange of the source order. Until then the target capacity stays taken
([ADR-039 §3d](../adr/ADR-039-exchange-settles-the-difference.md)).

**Two commands, and the second refuses more often than it acts:**

```
commerce list-wedged-exchanges
commerce unwind-exchange <organizer-id> <exchange-id> "<reason>"
```

`unwind-exchange` needs `DATABASE_URL` set to the intended Commerce database, `PAYMENTS_URL`, the
dedicated `PAYMENTS_INTERNAL_TOKEN`, `INVENTORY_URL` and `INTERNAL_SERVICE_TOKEN`. The Payments token must have at least 32 bytes and must differ from
`INTERNAL_SERVICE_TOKEN`. There is no fallback to the shared token. At startup, before it opens the
database, the command checks the settings: the two URLs are absolute `http` or `https` base URLs
with a host name, no query and no `#`; the tokens are valid; and `DATABASE_URL` is not empty. It refuses
immediately if one of them is missing or not valid. It calls Payments only for an
exchange with a recorded nonzero delta. For an exchange with no recorded basis, or with a zero
delta, it uses local evidence and makes no Payments request
([service](../../services/commerce/internal/exchangeunwind/service.go)). A Payments outage
therefore does not stop those two cases.

Before an unwind that calls Payments, check the exact `PAYMENTS_URL` configured for the command.
Use the same lookup route the command will use. For an upgrade, use `GET /internal/operations`
with `organizer_id` and the `idempotency_key` of a charge you know exists. For a downgrade, use
`GET /internal/refund-legs` with `organizer_id`, `source_idempotency_key`, and
`refund_idempotency_key` for a leg you know exists. Send the dedicated Payments credential. Use a
client that stops at the first response. Require HTTP 200 and a Payments response for the known
record. Run the check from the throwaway curl container on the stack network shown under [Prove
the provider failure](#prove-the-provider-failure), against the address that `PAYMENTS_URL`
names. Read the key as hex: for the charge of an exchange, with
[the query for an exchange charge](#read-an-exchange-charge-key); for the charge of an order, or for
the source order of a downgrade, with [the query on `orders`](#read-a-checkout-key). Set
`CHECKOUT_KEY` as the proof section does. If you start from a Payments row, use the same two `encode`
expressions on `idempotency_key` in `payment_operations`, or on `source_idempotency_key` in
`payment_refund_legs`. Stop if the check fails. The unwind client refuses a redirect and a 404 that is
not the endpoint's own answer. The check is still necessary: the exact 404 body does not prove which
service answered.

**The listing reports CANDIDATES, not confirmed wedges.** Commerce holds no copy of inventory's
claim state, so it cannot tell a genuinely terminal target claim from an exchange that is in flight
right now — one is unsettled for a few hundred milliseconds and looks identical. Read the `age`
column, and **before unwinding, confirm that the target claim is terminal in inventory, or that the charge was refused and the
buyer does not want to pay**. The command cannot check this for you, and it will happily unwind a healthy exchange.

**`settling=YES` means wait.** The exchange passed inventory's finalize, which is the moment it stops
being wedged and becomes able to move money, so `unwind-exchange` refuses it — for **five minutes**
from the last attempt. The listing shows the FIRST attempt, so the exchange can be refused although that time is long
past. Only the `settlement in flight` refusal names the last one. After that the marker stops vetoing and payments' own
records decide, which is what keeps a settlement that failed outright from stranding the order forever. A movement that the command
finds at payments still refuses the unwind, ageing or not.

**What the five minutes prove (TKT-730).** The marker says that a settlement could start to move money. It is no proof that money
moved, and its age is no proof that none will. The command compares the later one of the two stored times with the start of its
transaction. A delayed marker write can replace a newer time with an older one, so the limit holds only for the times that are
stored. With a stable database clock, a marker that the later stored time represents, and a command inside its 30 seconds, more
than 4 min 30 s must pass between that time and a later payment that the command missed. A database wait or a paused process can
take longer. The command also reads Payments for one charge attempt, and it does not compare the attempt again under its lock. So a
refusal of an older attempt does not exclude a charge of a later one.
([ADR-067 § 5](../adr/ADR-067-wedged-exchange-operator-unwind.md)).

A marker much older than the window is not "now safe". The settlement can have stopped after finalize, its charge can have been
refused or declined, a later attempt can have failed to write its marker, or a slow or paused request can still be active. The age
of the marker does not show which one. Read the timestamp and check payments before unwinding. If the operation has no result, a retry of the buyer's request may still complete it, but only
inside the configured charge window (`PAYMENTS_STATUS_REPLAY_RETENTION`, at most 23 hours with Stripe). As soon as a
retry gets HTTP 409 with the exact text `exchange charge can no longer be sent; manual reconciliation required`, stop the
retries, also with a shorter window, and use [Charge window expired](#charge-window-expired-tkt-703). This answer of
Commerce has no `code`. Only Payments sends the code `charge_window_expired`. If the operation is resolved without a
capture (`invalid_instrument`, `declined` or `timeout`), use
[A refused exchange upgrade](#refused-exchange-upgrade).

**What `money=` in the listing means.** `impossible` means no provider call can have been made — the
basis is persisted *before* the provider is called, so an exchange with no basis never reached
payments, and an even exchange calls nobody. `possible` means only that a call could have been made;
`unwind-exchange` then asks payments and refuses if money moved, or if payments does not know.

**The refusals, and where each one sends you:**

| Refusal | Meaning | What to do |
|---|---|---|
| `money moved` | payments records a provider movement for this exchange | **Stop.** Payments has a movement for this exchange: a capture for an upgrade, or a completed refund for a downgrade. This refusal does not show that the settlement ended. The listing shows the first attempt only. Wait at least five minutes, then read the listing and check Payments again. A retry of the buyer's request can still complete the exchange. Do not decide to compensate from this refusal or from the age of the marker alone. Compensating the buyer is a product decision, not an unwind — see below. |
| `settlement in flight` | the last stored settling marker is less than five minutes old, so a settlement may be at the provider right now | **Wait and re-run.** Five minutes after the last stored attempt, payments decides. The marker is no proof that money moved, and its age is no proof that none will. A much older marker does not show that the settlement stopped, so check payments before acting. The command asks payments first, so an exchange whose operation has no result or a capture normally gets `indeterminate` or `money moved` instead, also inside the window. |
| `indeterminate` | payments could not be asked, or gave no clean answer | Fix why payments could not answer, then re-run. **Do not** treat an unanswered question as a no. |
| `KEPT: … Its target hold … belongs to another reservation` | the binding of this exchange was removed. Another reservation names the target hold, so the command did not ask inventory to release it | **Stop, and give the case to the platform owner.** Do not run the command again. Do not release the hold or return its capacity by hand. |
| `INCOMPLETE: … could not read which reservation owns its target hold` | the binding of this exchange was removed. The command did not ask inventory to release the hold | Fix the database read, then run **the same command** again: it reads the owner first. Do not return the capacity by hand. |
| `INCOMPLETE: … Inventory refused (409) to release its target hold` | the binding of this exchange was removed. The hold is confirmed, for example because an even exchange stopped late. The command did not change capacity, and it does not know how much is left | **Stop, and give the case to the platform owner.** A repeat gets the same answer. Do not return the capacity by hand: a reservation that names the hold could sell it again. |
| `INCOMPLETE: … Inventory did not confirm the release of its target hold` | the binding of this exchange was removed. Nobody knows if the target capacity is free, because the answer of inventory is missing | Fix the reason, then run **the same command** again: it reads the owner first, and a repeated release is safe. Do not return the capacity by hand. If the error stays, give the case to the platform owner. |
| `settled` | the exchange settled; it is not wedged | A settled exchange's remaining obligations belong to the sweep above. If Access refused its switch because a source ticket was already admitted, use [Settled exchange without a ticket switch](#settled-exchange-without-a-ticket-switch-tkt-498). |
| `not found` | no such organizer/exchange pair | Check the ids against the listing. |

A repeat of the command does not read the source order. So it does not show if that order can be exchanged or refunded now: for example,
a later exchange can have bound it.

**If the exchange has a recorded nonzero delta, Payments must prove that no money moved before Commerce can unwind.** The
proof is the endpoint's exact 404, `{"error":"operation not found"}` for an upgrade or
`{"error":"refund leg not found"}` for a downgrade, or a charge that Payments recorded as `declined`, `timeout` or
`invalid_instrument`. Commerce refuses an unresolved operation, an uncompleted refund leg, and an unavailable or
inconclusive answer. This is a deliberate under-approximation. A wedge remains visible and reversible, while deleting a charged
buyer's binding removes evidence needed for recovery. If the exchange has no recorded basis or its
delta is zero, Commerce uses local evidence. The command still checks its settings before it
opens the database.

**`the operation belongs to another order`** in an indeterminate refusal means that Payments stored the
charge key of the exchange for an order that is not the source order. No command finishes
this exchange, and a repeat does not help. Read
[the digest of the exchange charge key](#read-an-exchange-charge-key), not of the source order's key. With
that digest, compare the owner in Payments with the source order
([query 2](#payment-operation-of-another-order-tkt-586)) and reconcile by hand.

**The answers to a repeat of the exchange request (TKT-699).** An exchange with a recorded basis answers the first one that applies:

1. 409 `exchange was unwound…` or 409 `exchange conflicts with an existing request`.
2. 409 `source_tickets_already_admitted`, 502 `access admission unavailable` or 503 `source tickets are not issued yet`. They come only
   when Payments proved that no money moved, and each one keeps its own instruction. For an upgrade whose evidence in Payments is
   unknown, 502 `exchange settlement unresolved` comes here.
3. 409 with the code `exchange_target_owned`, or 500 when Commerce could not read the owner.
4. 503 `exchange settlement could not start…`.
5. The normal settlement.

An exchange **without** a recorded basis answers as a new request. When its source is itself a replacement order, that is 409 `this order is the
replacement of an earlier exchange; Commerce cannot exchange it` (TKT-734). It has no price and no money, and no repeat can help. Run
`unwind-exchange` for it.

**For a 502 `exchange settlement unresolved`** (TKT-734): this answer does not establish whether money moved. Repeat the same request with the
same key and the original payment token. Check Payments before any correction. If the log shows that the evidence read failed before the
settlement (`payment evidence`), this request made no money call. An earlier request can have moved money.

**For `exchange settlement could not start; this attempt moved no money, send the same request again`** (TKT-730): Commerce could not
confirm the write of its settling marker, and the log line `mark exchange settling` has the cause. The marker can still be in the
row, and an unwind then refuses for up to five minutes. This attempt moved no money. An earlier attempt
can have moved it. Send the same request again, with the same key and, for an upgrade, the payment token. After a first failed
marker, the target hold is `finalizing`. It does not expire, so its seats stay taken until a repeat or an `unwind-exchange`. On a
repeat, the hold can already be `confirmed`. Before an unwind, check Payments, and follow [the refusals](#wedged-exchange-operator-unwind)
for a captured, an indeterminate and a confirmed case. The removal of the exchange does not guarantee the release of a confirmed hold.

**For `exchange_target_owned`: stop.** Another reservation owns the target hold. Do not send the request again, and give the case to the
platform owner. This attempt moved no money and changed no hold, but an earlier attempt can have moved money. The exchange keeps its
basis. Another answer does not prove that the target is free
([ADR-067 § 9](../adr/ADR-067-wedged-exchange-operator-unwind.md)).

**A charged buyer of an UNSETTLED exchange is NOT compensated by this command, by design.** It
refuses and leaves everything intact. Choosing between refunding them and re-selling them a target
has not been decided (ADR-039 §2: an exchange has no safe partial state). If you hit this, the exchange row still carries
what the buyer was charged, which is what makes a manual resolution possible at all.

**After a successful unwind** the binding is gone: this exchange no longer blocks a refund of the source order, or another exchange
**with a new idempotency key** (with the old one, Commerce answers 409 `exchange was unwound`). The command
releases the target hold that the record of the unwind names, unless another reservation owns it: then it reports `KEPT`. If the
record names no hold, because no basis was recorded, the command releases nothing, and the unused hold expires. The source
line's capacity was never released, so nothing is oversold. If the source is itself the
replacement of an earlier exchange, Commerce still refuses its refund and a new exchange (TKT-734).

The success message of `unwind-exchange` says that the target hold is released in both cases. Read the record to know which case
applies. This query only reads:

```sql
SELECT unwound_at, source_order_id, pre_basis_recorded, pre_target_hold_id
FROM order_exchange_unwinds
WHERE organizer_id = '<organizer-id>' AND exchange_id = '<exchange-id>';
```

`pre_basis_recorded = true` always comes with a `pre_target_hold_id`: the hold that the command released, kept or could not
release. The output of the command says which one. With `false`, there is no
hold in the record.

**What the release covers.** `unwind-exchange` releases the target hold in the record of the unwind, and no later exchange can use
that key. Each run first reads which reservation owns the hold, and it never releases the hold of another reservation. A request
without the service credential cannot use the key of an exchange target
([ADR-067 § 9](../adr/ADR-067-wedged-exchange-operator-unwind.md)).

If the exchange had no recorded basis, the record names no hold and the command releases nothing. That exchange did not finalize the
hold, and a settlement that comes later fails before it finalizes. An unused hold expires.

**A refused exchange request keeps its target seats for a short time.** Commerce takes the target hold before it binds the exchange,
and it does not release the hold when the bind fails. The seats come back at the original expiry of the hold: `HOLD_TTL`, 10 minutes
by default. No action is necessary. Do not release that hold by hand: another request with the same key can use it, also for another
source order. A `finalizing` hold does not expire, so this paragraph does not apply to it.

**A late repeat of a refused request.** After the expiry, a repeat with the same key and the same terms and reseller scope does not
get new seats. If the hold is still `held`, the repeat marks it `expired` and gets 409 `exchange target is unavailable`, and no
exchange is bound. If the hold is already `expired` (an earlier repeat, or a committed sweep of the same Inventory pool), Inventory
returns it. If the source order passes the other Commerce checks, the exchange is then bound and stops at finalize with the same 409.
First confirm that the exchange exists. Then use `unwind-exchange` for it, and a new `Idempotency-Key`.

A 409 `exchange target is unavailable` without a code can also come from a hold that another reservation owns. Commerce then binds no
exchange, and a new `Idempotency-Key` gets another hold.

Every unwind writes a row to `order_exchange_unwinds` carrying the reason you gave and the state of
the exchange at the moment it was removed. That table is the only record the exchange ever existed;
migration 0024's Down refuses to roll back over it. Like everything else here it is
**honest-operator evidence, not tamper-evidence** (ADR-021): anyone with commerce's database
credentials can forge it, or delete an exchange row directly without leaving any.

## Settled exchange without a ticket switch (TKT-498)

Access refuses the ticket switch of a settled exchange when a source ticket was already admitted.
The exchange then stays settled and unswitched: the delta moved, the replacement order exists, and
the target capacity stays held. The buyer used the source ticket, so the replacement must never
issue. `unwind-exchange` refuses a settled exchange, so it does not apply. The remedy is to
**abandon** the exchange. Decision record: [ADR-039 §2](../adr/ADR-039-exchange-settles-the-difference.md),
amended by TKT-498.

Access records the refusal as a failed-event record with reason `exchange_refused`
([ticket lifecycle](./ticket-lifecycle.md)). Commerce keeps the exchange in the reversal backlog
(`commerce.exchange.reversal.outstanding` and `awaiting_switch`) until the abandonment completes.

### Before the first use: rollout order

**This procedure is only for builds without TKT-699, on data that no build with TKT-699 used.** To get a build with
TKT-699, recreate the stack ([the TKT-699 rule](../development.md#commerce-and-inventory-on-kept-data-tkt-699)): a new stack does not need these steps.

Do these steps once, in this order, when the release that adds `abandon-exchange` is deployed:

1. Deploy Payments first. Only the new Payments accepts the `order.exchange.abandoned` journal fact.

   ```bash
   docker compose up -d --build payments
   ```

2. Run Commerce migration 0028 and replace the Commerce container. The `commerce` service waits for
   the `commerce-migrate` job, so one command does both:

   ```bash
   docker compose up -d --build commerce
   ```

3. After the old Commerce container exits, wait **at least 60 seconds** before the first
   `abandon-exchange`. The longest Commerce outbound HTTP timeout is 30 seconds. The wait lets every
   staff or bulk refund request that the old container sent to Payments finish. Only the new
   Commerce refuses a new replacement refund, and checks replacement-ticket issuance before it sends one
   that already exists (see [Replacement refunds](#replacement-refunds-of-an-abandoned-exchange)).

If you deploy Commerce before Payments, the command fails closed: Payments refuses the unknown fact,
and the abandonment stays started with its target returned. Deploy Payments, then run the same
command again. After the first reservation exists, roll forward only: migration 0028's Down refuses
to run over started, failed or completed abandonments.

### 1. List the candidates

```bash
docker compose exec commerce /app list-settled-unswitched-exchanges <organizer-id>
# organizer=4b1e… exchange=9c0d… source_order=21fa… replacement_order=7e3b… target_hold=c55a… \
#   settled_at=2026-11-20T09:30:00Z quantity=2 delta=+1000 EUR abandonment=none
```

The command needs only `DATABASE_URL`, which must not be empty, and reads Commerce only, so it works
while Access, Payments and Inventory are down. It exits **zero** when there is nothing to list. Rows are sorted by
settlement time, then by exchange id.

**The rows are candidates.** Commerce cannot see Access's tickets. A row can be a switch whose
Commerce callback is late, or an exchange that Access refused. The listing cannot tell them apart.
`abandon-exchange` asks Access before it changes anything (step 2).

| Column | Meaning |
|---|---|
| `delta` | The signed face-value difference. `+` is an upgrade the buyer paid, `-` a downgrade refunded to the buyer, `0` an even exchange. |
| `abandonment=none` | No abandonment has started. |
| `abandonment=started` | An abandonment is reserved, with its start time and the operator who typed the reservation. |
| `abandonment=refund-failed` | The provider refused the upgrade's delta refund. `refund_failed_ref` is the provider reference. The buyer is still charged and the target is still held. TKT-588 owns this state (see below). |
| `abandonment=target-returned` | The target capacity came back. Only the journal entry and the terminal step are left. |

A completed abandonment does not appear in the listing.

**The listing omits inconsistent rows.** A settled, unswitched exchange whose reservations belong to
another organizer, whose replacement uses another reservation or hold, whose quantities differ, or
whose replacement is not completed is not a candidate. The backlog gauges still count it. If the
`outstanding` gauge counts an exchange that the listing does not show, query the table directly:

```sql
SELECT id, source_order_id, replacement_order_id, target_hold_id, settled_at, abandonment_started_at
FROM order_exchanges
WHERE organizer_id = '<organizer-id>' AND settled_at IS NOT NULL
  AND tickets_exchanged_at IS NULL AND abandoned_at IS NULL
ORDER BY settled_at, id;
```

`abandon-exchange` refuses an inconsistent row. Treat it as an incident and do not edit the row.

### 2. Abandon the exchange

**Agree on the disposition first.** Agree with the other operators that this exchange is to be
abandoned, and who runs the command.

```bash
docker compose exec commerce /app abandon-exchange <organizer-id> <exchange-id> "<operator name>" "<reason>"
```

The command checks its arguments and its configuration before it opens the database or calls a
service. It needs all of these, and the `commerce` container has them:

- `DATABASE_URL`, not empty. An empty value would select the shell's PostgreSQL defaults.
- `ACCESS_URL`, `PAYMENTS_URL` and `INVENTORY_URL`, each an absolute `http` or `https` base URL with
  a host name, a port in 1–65535 if it names one, no query, and no `#` anywhere.
- `INTERNAL_SERVICE_TOKEN` for Access and inventory.
- `PAYMENTS_INTERNAL_TOKEN` for Payments. It must be set and must differ from
  `INTERNAL_SERVICE_TOKEN`. There is no fallback to the shared token.

The operator name is 1–200 and the reason 1–500 characters after trimming.

The command first prints `abandon-exchange trace_id=<id>` on stderr. Every service request log
stamps that trace id on this run's calls, so you can find them. The run can take up to 29 min 5 s
when every dependency is slow: up to 159 calls of 10 s each (three inspections of up to 51
replacement refund legs), the delta refund of up to 35 s, and 2 minutes of database work. The refund
waits longer because Payments answers it only after its provider calls; 35 s is just over Payments'
30 s default response-write deadline. A run stopped at a deadline keeps its recorded progress; run the
same command again.

The command reads Access about the source and then the replacement, checks the money and journal
evidence, reserves the abandonment, refunds an upgrade's delta, returns the target claim, and
journals one `order.exchange.abandoned` fact. [ADR-039 §2](../adr/ADR-039-exchange-settles-the-difference.md#amended-by-tkt-498-a-settled-exchange-whose-source-was-admitted-is-abandoned)
gives the reasons for this order.

What each branch leaves:

| Delta | Money | Recorded on the exchange |
|---|---|---|
| Upgrade (`+`) | The buyer receives the delta back: one refund leg against the delta charge, and one `payment.refunded` fact. | `abandonment_refund_fact_id`, the Payments fact of that refund. |
| Downgrade (`-`) | No money moves. The buyer keeps the settlement's refund. | `abandonment_written_off_amount`, the delta the platform writes off. |
| Even (`0`) | No money moves. | Neither. |

In every branch the target claim stays `confirmed` with all of its quantity returned, and the pool's
confirmed count drops by the exchange quantity. The source order keeps its admitted tickets and its
capacity. The replacement issues no ticket. The journal fact's `amount` is the target gross that the
abandonment removes from the recorded exchange sale. Its payload carries the source order, the
exchange, the source gross it restores, the signed delta, and the refund fact (upgrade) or the
write-off (downgrade).

The output is the terminal record:

```
organizer=… exchange=… source_order=… replacement_order=… target_hold=… quantity=2 delta=+1000 EUR \
  operator="Ada Operator" session_user="commerce" reason="…" started_at=… target_returned_at=… \
  abandoned_at=… refund_fact=… replay=false
```

### Ownership, retries and replay

- **The first trimmed operator name and reason pair owns the abandonment.** Only that exact pair can
  resume it or replay it. Any other pair is refused, before and after completion. The listing shows
  the operator; the reason is in `order_exchanges.abandonment_reason`.
- **Run the same command again** after any `INCOMPLETE` answer. Each step keeps its recorded
  progress, and the refund and the capacity return use one stable key, so a retry does not refund or
  return twice. If the same `payments operation read` or `payments refund-leg read` refusal repeats,
  examine the Payments record before the next retry: a contradictory record does not correct itself.
- **`the operation belongs to another order` never clears.** Payments stored the charge key
  of the exchange for an order that is not the source order. No command finishes this
  exchange. Read [the digest of the exchange charge key](#read-an-exchange-charge-key), not of the source
  order's key. With that digest, compare the owner in Payments with the source order
  ([query 2](#payment-operation-of-another-order-tkt-586)) and reconcile by hand.
- **An identical command after success** prints the original record with `replay=true` and its
  original times. It reads Commerce only and calls no other service.
- **An identical command that overlaps a successful one** also prints the original record with
  `replay=true` when it finds the terminal marker, and calls no other service after that.

### Refusals and what to do

| Output starts with | Meaning | What to do |
|---|---|---|
| `REFUSED: no exchange … for this organizer` | No such organizer and exchange pair. | Check both ids against the listing. |
| `REFUSED: the abandonment of exchange … belongs to another operator name and reason` | Another pair started this abandonment. Nothing changed. | Repeat the first pair exactly. |
| `STOPPED: the provider refused the upgrade's delta refund` | The provider failed the delta refund for good. | Stop. See [The provider refused the delta refund](#the-provider-refused-the-delta-refund-tkt-588). |
| `REFUSED: exchange … is not a candidate` | The exchange is not settled, Access switched its tickets, its rows are inconsistent, or its gross journal facts disagree with it. A started abandonment whose rows became inconsistent is refused the same way before any further step. Nothing changed. | Not settled: use the [wedged exchange unwind](#wedged-exchange-operator-unwind). Switched: the [exchange obligation sweep](#exchange-obligation-sweep) owns it. Inconsistent rows or facts: treat as an incident. |
| `REFUSED: Access does not prove an admitted source with an unissued replacement` | Access reports the source not admitted or not fully issued, or reports replacement tickets. Nothing changed. | Replacement tickets mean that the switch happened and its Commerce callback is late. Follow the failed-event procedure in [ticket lifecycle](./ticket-lifecycle.md). A source that is not admitted is not this procedure's case. |
| `REFUSED: payments evidence for exchange … needs reconciliation first` | The delta charge or the downgrade refund does not match the exchange, a refund of the replacement completed, or Payments holds a leg for a pending refund of the replacement. | Reconcile by hand. Money can have moved on the replacement through the TKT-586 checkout-key alias, when an older checkout order used the replacement's key. Since TKT-734, only an older version can have written such a refund. Do not abandon until it is understood. |
| `INCOMPLETE: exchange … was not abandoned` | A dependency was unavailable, gave an answer that proves nothing (a redirect, a `404` that is not Payments' own "not found" answer, an answer that is not exactly what the dependency writes, such as a field named twice, a case variant of a field name, a null field or a malformed journal hash, or an Access admission with no issued ticket), or refused one request. Every recorded step stays. | Clear the cause and run the **same** command again. If the text says `the operation belongs to another order`, a repeat does not help: see [Ownership, retries and replay](#ownership-retries-and-replay). |

### The provider refused the delta refund (TKT-588)

For an upgrade, a provider's terminal failure of the delta refund stops the command. The platform
never submits that refund again (ADR-032, ADR-087). The exchange is then in this state:

- settled, with the abandonment started and the provider's `re_` reference recorded;
- the Payments refund leg bound, with its amount still counted against the delta charge;
- the buyer still charged for the delta;
- the target claim still held;
- the replacement inert: no money, no tickets, no capacity;
- no terminal marker, so the exchange stays in the listing (`abandonment=refund-failed`) and in the
  reversal backlog.

The same command reports the stored failure and calls nothing. `record-refund-outcome` does not apply:
it records outcomes of order refunds, not of an exchange. TKT-588 owns the next step. Until it ships,
leave the exchange as it is.

### Replacement refunds of an abandoned exchange

- **A new refund of a replacement order is always refused** (TKT-734), with 409 or `not_refundable` and the text `this order is the
  replacement of an earlier exchange; Commerce cannot refund it, follow the manual refund procedure`. The other points here are for
  refund rows that an older version wrote.
- **After the abandonment starts**, the replacement order cannot bind or replay a refund. A staff
  refund answers `409 only a completed order can be refunded`, and a cancellation run reports
  `not_refundable`.
- **After the abandonment starts**, the replacement order cannot bind or replay a void either. A
  staff void answers `409 only a completed, unexchanged order can be voided`, and a cancellation run
  reports `refund_refused`. An existing void row stays as history.
- **An existing refund of an exchange replacement whose switch Commerce has not recorded reaches Payments only
  after Access reports issued replacement tickets.** This applies to staff refunds and cancellation
  runs. Without issued tickets, or when Access cannot answer, a staff refund answers
  `502 refund unresolved`, a cancellation run reports `unavailable`, and the refund stays `pending`.
  A replacement with `tickets_exchanged_at` set needs no Access read, so an Access outage does not
  block its refunds. The check exists because of the TKT-586 checkout-key alias. Payments looks up the
  exact (organizer, key) pair. It does not translate the replacement's key `exchange:<id>` to the
  exchange's `exchange-charge:<id>` operation. Checkout no longer accepts the literal key
  `exchange:<id>`, but an older checkout order in the same organizer can have it: a replacement refund
  would refund that order's charge. When you reconcile, look for that order, not for the exchange's own
  charge.
- **The check proves issued tickets, not the owner of the charge.** With a recorded switch or with issued
  tickets, an existing refund of the replacement, or an existing downgrade that takes the replacement as its
  source, can still draw on the captured money of such an older order. Before you repeat either one, when the
  [candidate query](#payment-operation-of-another-order-tkt-586) returns an order with the replacement's
  key, find the owner of the charge in Payments. Do not refund or downgrade when the owner is another
  order. Reconcile by hand.
- **A pending replacement refund for which Payments answered 404 does not stop the abandonment, and it
  stays `pending` after it.** `record-refund-outcome` cannot close it: both of its outcomes need
  Payments' proof of a provider failure, and there is no Payments leg to prove.

### After success

- The exchange leaves the listing and the reversal backlog gauges (`outstanding`, `awaiting_switch`
  and the oldest age).
- The exchange, both orders and the original journal facts stay as history. The source order still
  cannot be refunded, voided or exchanged again, because its exchange row still exists.
- A replay of the exchange request answers `200` with status `abandoned`. The other fields keep the
  original exchange and money values as history, and the replay repairs nothing. The exchange stays
  settled and unswitched for good. Tell the buyer the outcome through support. While the abandonment
  is started but not finished, the replay still answers `switch_pending`.
- A redelivery of the original `order.exchanged` event is refused again by Access. It issues no
  ticket.

### What the record proves

The abandonment record is **honest-operator evidence, not tamper-evidence** (ADR-021):

- The typed operator name is the operator's own attestation. `session_user` is the database login
  of the process that ran the command, which is the shared `commerce` login in the container. It
  does not identify a person.
- A write-once trigger refuses any change to an abandonment field that has a value. It protects
  against application defects only. A writer with privileges on the Commerce database can disable it
  and change or delete the fields.
- A restore of the Commerce database can roll the record back. The Payments journal entry is
  hash-chained, so `payments verify-journal` detects an edit of the journal itself, but a coordinated
  restore of both databases removes both records.

## Refund an exchanged order by hand

Use this procedure only for a full refund of a paid replacement order B. A is the original order. Commerce does not lock or
record this refund. The tickets stay valid and the seats stay taken. This procedure does not check if somebody already used a
ticket of B. That is a question for the person who approves the refund.

**If a check fails, if evidence is missing, or if a result is uncertain: stop, write down what you know, and ask the platform
owner.** Never repeat a transfer with an uncertain result.

**1. Identify the exchange.**

In Commerce:

```sql
SELECT x.id AS exchange_id, so.id AS order_a, x.delta_amount, x.currency,
       x.settled_at, x.tickets_exchanged_at, x.abandonment_started_at,
       sr.face_value_amount AS a_face, sr.total_amount AS a_gross,
       rr.face_value_amount AS b_face, rr.total_amount AS b_gross,
       (SELECT count(*) FROM order_exchanges o WHERE o.organizer_id = x.organizer_id AND o.id <> x.id
          AND (o.source_order_id IN (so.id, ro.id)
            OR o.replacement_reservation_id IN (sr.id, rr.id))) AS other_exchanges,
       (SELECT count(*) FROM order_refunds f WHERE f.organizer_id = x.organizer_id
          AND f.order_id IN (so.id, ro.id)) AS refunds,
       encode(sha256(convert_to(so.idempotency_key, 'UTF8')), 'hex') AS a_key_sha256,
       encode(sha256(convert_to('exchange-charge:' || x.id || CASE WHEN x.charge_attempt > 0
         THEN ':' || x.charge_attempt ELSE '' END, 'UTF8')), 'hex') AS upgrade_key_sha256
FROM orders ro
JOIN reservations rr ON rr.id = ro.reservation_id
JOIN order_exchanges x ON x.organizer_id = rr.organizer_id
 AND x.replacement_order_id = ro.id AND x.replacement_reservation_id = rr.id
JOIN orders so ON so.id = x.source_order_id
JOIN reservations sr ON sr.id = so.reservation_id AND sr.organizer_id = x.organizer_id
WHERE ro.id = '<order-b>' AND rr.organizer_id = '<organizer-id>';
```

Require exactly one row, and all of these:
- `settled_at` has a value, `abandonment_started_at` has none, and `other_exchanges` and `refunds` are 0.
- `tickets_exchanged_at` has a value. If not, use
  [Settled exchange without a ticket switch](#settled-exchange-without-a-ticket-switch-tkt-498) in place of this procedure.
- `a_face = a_gross` and `b_face = b_gross`. A difference is a fee that the buyer paid, and no rule exists for its refund.
- `b_face > 0`, and `a_face + delta_amount = b_face`.

**2. Identify the payments.**

In Payments, use `a_key_sha256`. For a positive delta, use `upgrade_key_sha256` too.

```sql
SELECT order_id, status, request_amount, request_currency, captured_amount,
       confirmed_captured_amount, confirmed_currency, provider_payment_ref
FROM payment_operations WHERE organizer_id = '<organizer-id>'
  AND encode(sha256(convert_to(idempotency_key, 'UTF8')), 'hex') = '<key-sha256>';
```

Each positive charge has one captured row, with A as its order, a payment reference, and the currency of the exchange. The
charge of A is `a_gross`. The upgrade charge is the delta. If A was free, it has no row, and only the upgrade charge exists.
Stop if a free A has a row.

For a negative delta, also read the refund leg:

```sql
SELECT status, amount, currency, confirmed_amount, confirmed_currency,
       provider_ref, provider_idempotency_key AS compensation_stamp
FROM payment_refund_legs WHERE organizer_id = '<organizer-id>'
  AND encode(sha256(convert_to(source_idempotency_key, 'UTF8')), 'hex') = '<a-key-sha256>'
  AND refund_idempotency_key = 'exchange-refund:<exchange-id>';
```

Require one row with the status `refunded`, the delta without its sign, the currency, a provider reference and a stamp. In
both tables, a `confirmed_` value can be empty. If it has a value, it must be equal to the amount and the currency beside it.

**3. Agree with the other operators.**

Follow "Agree on the disposition first" in
[Failed post-purchase refund](#failed-post-purchase-refund-operator-outcome-tkt-525), for A, B and each payment reference.
Read the support case and the payment records outside the platform. Stop if somebody already sent money to this buyer another way for A or B, if
such a transfer is in progress, or if you cannot exclude it. Keep the agreement until you recorded the last result.

**4. Compute the balances.**

Even: the charge of A. Upgrade: each positive charge, separately. Downgrade: the charge of A minus the leg. The sum must be
`b_face`.

**5. Refund each balance one time.**

For each payment, immediately before the transfer, read the payment and all pages of its refunds **at the provider**. The
records of the platform do not prove the present balance: a refund can fail after the provider reported its success.
- The captured amount and the currency agree with step 2.
- The payment has no dispute. If the provider shows one, stop.
- Use the listing rules in step 2 of [the checks before an outside transfer](#before-an-outside-transfer). Here, the only
  refund that can have returned money is the downgrade leg. Its `re_` reference and its `metadata.compensation_key` agree
  with the leg, its status is `succeeded` now, and its amount and currency agree.
- The balance that remains at the provider is equal to the amount that you will send.

Send the refund on that payment. Immediately record the amount, the currency and the provider reference. Continue with the
next payment, or close the case, only when the provider shows `succeeded`.

Do not refund A separately, and do not use `record-refund-outcome`. Include the payment references in the provider reconciliation.

**What no check can exclude:** an outside transfer that nobody recorded, an operator outside the agreement, and a refund that
fails at the provider after you close the case.

## Failed post-purchase refund: operator outcome (TKT-525)

A staff refund or an event-cancellation (bulk) refund whose provider refund failed stays `pending`.
Its Payments leg stays `bound`, and both refund allowances stay reserved. The platform never
re-submits it (ADR-032, TKT-347). The staff order read shows the refund as `pending`. The bulk report
row shows `outcome` `failed` with `failure.code` `refund_refused`. Decision record:
[ADR-087](../adr/ADR-087-operator-outcomes-for-failed-post-purchase-refunds.md).

Find the exact refund under the intended organizer. Commerce staff order detail is
`GET /internal/orders/<order-id>` on Commerce. The request needs the Commerce staff credential and an
organizer assertion for the intended organizer. Commerce takes the organizer from the assertion, not
from the request. An order of another organizer returns `404`.

For a staff refund, open staff order detail, identify the refund attempt, and read its `refund_id`,
stored `amount` in minor units, and `currency`.

For a bulk refund, use the procedure below only for a money refund that the provider failed:

1. Read the organizer's cancellation report with
   `GET /internal/cancellation-refunds/<run-id>?organizer_id=<organizer-id>`. Send the Commerce
   shared internal credential in `X-Internal-Token`. Use the
   [report example](payments.md#event-cancellation-bulk-refunds-tkt-159) as written: `-q` first, the
   header on standard input, `--noproxy '*'`, `--fail-with-body` and the printed HTTP status. Do not
   put the token in a command line. Use an answer only when curl exits `0` and prints the status.
   If curl prints `HTTP 200` or `HTTP 202` and exits with a different code, the body can be
   incomplete: read again. On `HTTP 202` with exit `0` the run is still going: wait and read again.
   Read the order rows only from an `HTTP 200` report with exit `0`. Record the run's `slot_id`. If
   such a page does not contain the order and returns `next_after_order_id`, use that value as
   `after_order_id` in the next request. Repeat until you find the order or an `HTTP 200` page with
   exit `0` returns no cursor.
2. Find the row of the order. A row can include `refund_id`. A row with `outcome` `failed` and
   `failure.code` `reversal_outstanding` has a refund whose money moved and whose ticket or capacity
   reversal is outstanding. Do not record an outcome for it. Use
   [refund reversal reconciliation](#refund-reversal-reconciliation) instead.
3. Continue only for a row with `outcome` `failed` and `failure.code` `refund_refused`. This code also
   covers other refusals. For example, Payments refused the refund for a different cause, an operator
   already recorded the refund as `abandoned`, or the refund did not return the whole order. Thus the
   row alone does not prove a provider failure. For an `unavailable` row, use steps 4–6 to
   identify the original attempt for diagnosis. Follow
   [Resolve a lost provider reply](#resolve-a-lost-provider-reply). TKT-605 tracks the report
   entry rule.
4. Open staff order detail for the row's `order_id`. Select the refund whose `idempotency_key` is
   `cancel:<slot_id>:<order_id>`, with the run's `slot_id` and the row's `order_id`. Its `actor` must
   also be `system:event-cancellation`. Use the actor only to confirm the selection. A staff refund
   can have the same actor text under a different key.
5. Continue only if that refund has `status` `pending` and `abandoned` `false`. If no such refund
   exists, stop. This procedure does not apply to the order. Staff detail shows
   `abandoned: false` while Commerce holds a pending abandonment reservation.
6. Read the `refund_id`, stored `amount` in minor units, and `currency` of that refund.

**Agree on the disposition first.** Agree with the other operators before any money action or
outcome command. Include other refunds and outside transfers on the same charge in that
agreement. Keep it in effect through the transfer and the recording. Stop and investigate if
another operator is taking a conflicting action.

For a bulk refund, wait for the terminal report. A terminal report covers that run only. Before
a replay, a new-key refund, or an outside transfer, wait for any known overlapping cancellation
run, staff retry, Payments dispatch, or outside transfer on the charge to finish. Reconcile the
result before you continue.

<a name="prove-the-provider-failure"></a>

**Prove the provider failure.** Use the read-only Payments proof for the exact refund, stored
amount, and currency. From a client on the platform network, use the Payments service address.
Base Compose uses `http://payments:8080` on its network. The Commerce container's `PAYMENTS_URL`
sets the address for the Commerce command. For local work, `compose.direct-ports.yaml` makes
Payments available from the host at `http://127.0.0.1:${PAYMENTS_PORT:-8093}`. The Payments and
Commerce containers have no shell or `curl`.

For `organizer_id`, use the refund's organizer. For `idempotency_key`, read the order's stored
checkout key [as hex](#read-a-checkout-key) from the intended Commerce database. Staff order detail
shows the refund attempt's own `idempotency_key`. Use the checkout key from the Commerce query for the
Payments request.

```sh
docker compose exec postgres psql -U postgres -d commerce
```

```sql
SELECT encode(convert_to(o.idempotency_key, 'UTF8'), 'hex') AS key_hex,
       encode(sha256(convert_to(o.idempotency_key, 'UTF8')), 'hex') AS key_sha256
FROM orders o
JOIN reservations r ON r.id = o.reservation_id
WHERE o.id = '<order-id>' AND r.organizer_id = '<organizer-id>';
```

For `refund_key`, copy `refund_id` exactly as staff order detail shows it, as a canonical lowercase
UUID. Set `ORGANIZER_ID` and `REFUND_ID` in your shell. Set `CHECKOUT_KEY` from `key_hex`
and `key_sha256`:

```sh
CHECKOUT_KEY=$(perl -C0 -MDigest::SHA=sha256_hex -e '($h, $d) = @ARGV; $h =~ /\A(?:[0-9a-f]{2})+\z/ && sha256_hex($k = pack "H*", $h) eq $d or die "key and digest do not agree\n"; print $k' '<key-hex>' '<key-sha256>')
```

If this step prints an error, stop: `CHECKOUT_KEY` is empty. Copy both values from the Commerce result again.

Export the dedicated `PAYMENTS_INTERNAL_TOKEN` in your shell.
For base Compose, use a throwaway, digest-pinned curl
container on the `ticketing_default` network. The image runs curl as its entry point. Your host
shell writes the header to the container's standard input, and curl reads it with `--header @-`.
`printf` is a shell builtin, so the token is in no command line, and it is not in the container's
environment or configuration. `-q` (`--disable`) is the first curl option, so curl reads no curl
configuration file that could turn on redirects or verbose output. `--noproxy '*'` sends the request
directly to Payments, also when Docker gives the container proxy settings.

```sh
printf 'X-Internal-Token: %s\n' "$PAYMENTS_INTERNAL_TOKEN" |
  docker run --rm -i --network ticketing_default \
    curlimages/curl:8.23.0@sha256:3fb7e13e5d179a845c97d78204f3f1064d1907037f26a3ebf91710571151fd93 \
    -q --silent --show-error --fail-with-body --noproxy '*' --header @- --get \
    --data-urlencode "organizer_id=$ORGANIZER_ID" \
    --data-urlencode "idempotency_key=$CHECKOUT_KEY" \
    --data-urlencode "refund_key=$REFUND_ID" \
    --write-out '\nHTTP %{http_code}\n' \
    http://payments:8080/internal/psp/partial-refund/failure-proof
```

Continue only when curl exits `0` and prints `HTTP 200` with the provider reference and matching
amount and currency. Stop if the provider refund is still pending or the proof is missing,
contradictory, or inconclusive. The proof is read-only: after a successful proof, Commerce still
shows the refund as `pending` until you record the outcome below
([ADR-087](../adr/ADR-087-operator-outcomes-for-failed-post-purchase-refunds.md) §3).

Run either command with `docker compose exec commerce /app record-refund-outcome …`. This uses the
`commerce` container's Compose values. It ignores values set in your shell unless you pass each one
with `-e`, for example
`docker compose exec -e PAYMENTS_URL=<url> commerce /app record-refund-outcome …`.
Set `DATABASE_URL` to the intended Commerce database. Set `PAYMENTS_URL` to an absolute `http` or
`https` base URL with a host name and, if it names a port, a port in 1–65535. Do not include a query
or a fragment. Set `PAYMENTS_INTERNAL_TOKEN` to the dedicated credential that this Payments service
accepts. It must have at least 32 bytes and must differ from `INTERNAL_SERVICE_TOKEN`. There is no
fallback to the shared token. Both forms check their arguments and these three settings before they
open the Commerce database. A local configuration refusal creates no reservation. If a migration
fails, follow
[ADR-087's rollout recovery](../adr/ADR-087-operator-outcomes-for-failed-post-purchase-refunds.md#consequences).

The command sends the Payments credential only to `PAYMENTS_URL` and does not follow a redirect.
It accepts a Payments `200` only when the body is exactly the evidence that Payments writes: one
object with `provider_ref`, `amount` and `currency`, each once, with these exact names and no null
value; a `re_` reference of at most 255 bytes; a positive amount in minor units; three uppercase
letters for the currency; and no more than 64 KiB. The refusal of a `200` does not show its body.

### The buyer was refunded outside the platform

<a name="before-an-outside-transfer"></a>

1. Complete the [Payments proof](#prove-the-provider-failure). Continue only after `HTTP 200` with
   a provider reference and the stored amount and currency.
2. List every refund on the charge with the provider, all pages. Every refund that Payments
   sends for a refund leg carries `metadata.compensation_key`. An unstamped refund came from
   outside the platform, for example from the provider dashboard. The proof does not see it.
   Stop if the listing is incomplete or unclear. Stop if any refund other than the refund from
   step 1 returned money, can still move money, or has an unknown status. This includes
   `pending` refunds, with or without the stamp. A terminal status is `succeeded`, `failed` or
   `canceled`. Any other status, or a refund that the listing does not show clearly, is an
   unknown status. Wait for each of these refunds to reach a terminal status. If one of them
   returned money for this order, do not continue: reconcile the order with the other operators.
3. Immediately before the transfer, run the Commerce query under
   [Inspect one refund's disposition](#inspect-one-refunds-disposition). Use the intended Commerce
   database. Require exactly one row for the organizer, order, and refund you selected. Require
   `refund_status = pending`, the stored amount and currency, and NULL in both `state` and `kind`.
   Stop on a read error, zero rows, more than one row, any mismatch, a disposition, or an outcome.
4. Send the full stored amount in its stored currency only after all three checks pass and you
   confirm that the buyer is still owed that amount for this refund. The buyer is still owed it
   only when step 2 found no other refund that returned money for this order, and no operator
   knows of another outside transfer for this order. Otherwise, stop and reconcile the order.
   This procedure never sends a partial amount. The checks reserve nothing.
   A dispatch can still submit after the listing (ADR-087 §13). Keep the other operators'
   agreement in effect until you record the outcome.
5. Confirm that the full transfer settled. Record it with the command below. Use the bank or PSP
   transfer reference and your own name. The command copies the stored amount and currency. The
   command also records the shared Commerce database login as `session_user`.

```
commerce record-refund-outcome <organizer-id> <refund-id> refunded_outside "<operator name>" "<external reference>" "<reason>"
```

If the Commerce check finds a reservation before you send money, stop the outside transfer.
Confirm that no outside transfer occurred or remains in flight. After you resolve any refusal,
finish the abandonment with the original operator name and reason. After the abandonment, the
Back Office offers a fresh refund under a new key (ADR-087 §16). Run [Detect a late provider
refund](#detect-a-late-provider-refund) for the original attempt before staff refund the buyer
under a new key. Apply its stop conditions. Apply the stop and reconciliation rules in step 2
above to the other refunds on the charge. A dispatch that Payments admitted before the
abandonment marker can still send its POST after the check. A new-key refund keeps the residual
risk accepted in ADR-087 §13. The buyer can receive two refunds. Run the same check again
during reconciliation (ADR-087 §13).

What the command does (ADR-087 §3–§6): it asks Payments, read-only, to prove that the leg is still
bound and unmarked and that the provider's stamped refund is `failed` or `canceled` for the stored
money. Then, in one short transaction, it appends the outcome, completes the refund with that outcome
as its evidence, and advances the order's refund totals once. It makes no writing HTTP call.

The result line shows `amount`, `currency`, `external_ref`, `operator`, `session_user`,
`recorded_at` and `replay`.

After success: both allowances stay consumed. No Commerce `order.refunded` fact and no Payments
journal entry is written, so a report that reads only `order_facts` or the Payments journal does not
see this refund; read `refund_outcomes`. The reversal reconciler then voids the tickets and, only
after that, returns the capacity. Follow it in [Refund reversal reconciliation](#refund-reversal-reconciliation).
If the outside transfer completed an earlier cancellation refund, a later run for the same slot uses
the same cancellation key and replays that refund without calling Payments. It reports
`already_refunded` after the order is fully refunded and all reversals are complete. After a partial
staff refund, a cancellation run can refund the remaining quantity under the cancellation key and
report `refunded`.

**Run the same command again** after a timeout or a lost reply. An identical command returns the
original record (`replay=true`) with its original time and attribution, and asks Payments nothing.
A command that differs in kind, operator name, reference or reason is refused as a conflict.

If an outside transfer is in flight or settled, follow
[Outside transfer incident](#outside-transfer-incident) for every refusal below. Stop retries.

| Refusal | Meaning | What to do |
|---|---|---|
| `no refund … for this organizer` | Wrong ids, or the refund belongs to another organizer | Check both ids. |
| `already carries a different outcome` | An outcome is recorded and it is not this one | Stop. Outcomes are append-only. Investigate before any money action. |
| `completed through payments` | The money moved through the platform | Nothing to record. |
| `payments refused the failure proof` (404 or 409) | No such leg, the leg completed, it has an abandonment marker, or the provider says the refund did not fail | If you did not send a transfer, reconcile the original refund first and do not transfer money. If a transfer is in flight or settled, follow [Outside transfer incident](#outside-transfer-incident). A 409 can mean that a late dispatch completed the leg, so the buyer can have two refunds. |
| `payments could not prove` (502, timeout, malformed answer, or different money) | No proof now | Nothing changed and both allowances stay reserved. Fix the cause and run the same command again. If a transfer is in flight or settled, follow [Outside transfer incident](#outside-transfer-incident). |
| `payments could not prove` with `payments redirect refused (HTTP <status>)` | The answer to the request at `PAYMENTS_URL` was a redirect (3xx). The command did not follow it and did not send the credential to another address. | Nothing changed and both allowances stay reserved. Check the routing from `PAYMENTS_URL` to the Payments service: it must reach Payments with no redirect. Correct the routing or the URL, then run the same command again. |
| `payments could not prove` with `payments returned invalid refund evidence` | A `200` answer is not exactly the evidence that Payments writes. This can occur when `PAYMENTS_URL` is correct. | Nothing changed and both allowances stay reserved. Find which service sent the answer: Payments, or a proxy or another service on the route. Correct the cause, then run the same command again. |
| `changed while the command ran` | The refund or its order changed between the read and the write | Run the same command again. |
| `an abandonment is reserved` | An operator started `abandoned` for this refund. | If the transfer is in flight or settled, follow [Outside transfer incident](#outside-transfer-incident). If you confirm that no transfer occurred or remains in flight, finish the abandonment with the original operator name and reason. |

<a name="outside-transfer-incident"></a>

**Outside transfer incident.** Use this procedure when an outside transfer is in flight or settled
and either Commerce refuses to record the outcome or the failure proof fails. The proof requires
`HTTP 200` with matching evidence. A timeout, a refused redirect, invalid evidence, or any
other HTTP status triggers this procedure. Stop further money actions on the order and its
charge. Keep the transfer reference.
Follow the leg and provider lookups under [Detect a late provider refund](#detect-a-late-provider-refund)
to reconcile the order and charge. A proof 409 can mean that a late dispatch completed the leg,
so the buyer can have two refunds.
If Commerce holds an abandonment reservation, also leave the reservation pending. Finishing it
releases both allowances. Without a Payments marker, a pending reservation keeps both allowances
reserved. Apply the same stop even if the command tells you to finish the abandonment.

If the provider reply was lost or the proof is inconclusive, follow [Resolve a lost provider
reply](#resolve-a-lost-provider-reply) before you take another money action.

After an outside completion the refund is in the reversal backlog until its tickets are voided and
its capacity is returned. Watch `commerce.refund.reversal.outstanding` and
`commerce.refund.reversal.parked` ([Refund reversal reconciliation](#refund-reversal-reconciliation)).
A nonzero `parked` for this refund needs a human, as for any completed refund.

### Nobody will refund this attempt: `abandoned`

Use `abandoned` when the buyer is still owed the refund, no outside transfer occurred, and none is in
flight. If an outside transfer is in flight, wait for a definitive result before recording either
outcome. Use `refunded_outside` only after the full stored amount settles in the stored currency.
After `abandoned`, staff can refund the buyer again under a **new** key through the Back Office.

```
commerce record-refund-outcome <organizer-id> <refund-id> abandoned "<operator name>" "<reason>"
```

It takes no reference: Payments supplies the provider's `re_` for the failed refund, and the command
records it as `external_ref`.

`abandoned` releases the allowance, so running it after an outside transfer opens the way to a second
refund of the same money.

**Starting `abandoned` commits you to it.** The first run reserves the abandonment in Commerce
(`order_refund_abandonment_dispositions`, state `pending`) before it calls Payments. From then on,
`refunded_outside` is refused for this refund. The reservation keeps the operator name and reason of
the run that started it, and the outcome is attributed to that operator. To finish it, anyone runs
the command again with exactly that operator name and reason.

If the configuration passed the local checks, Payments can still refuse the credential after
Commerce reserves the abandonment. The reservation can then stay `pending`. Correct the credential.
Repeat the original `abandoned` command with the same operator name and reason only after you
confirm that no outside transfer occurred or remains in flight. Otherwise, follow
[Outside transfer incident](#outside-transfer-incident).

What the command does (ADR-087 §10): reserve in Commerce; Payments proves the terminal failure with
the same read-only lookup and writes an append-only marker on the exact leg, which releases that
leg's amount in the Payments ceiling; then Commerce appends the `abandoned` outcome and finalizes the
reservation in one transaction, which releases the quantity. The refund stays `pending`, and the
order totals, the tickets and the capacity do not change.

After success:

- An abandoned refund never enters the reversal backlog, and the reversal gauges do not change: it
  has no completion, so there is nothing to void or return.
- Staff refund the buyer again through the Back Office order console, under a new key. If the Back
  Office still holds a saved retry for the old key, submitting it answers "An operator recorded this
  refund as abandoned", retires that saved retry, and shows a blank refund form with a fresh key.
  This also works when another staff member of the organizer holds the page: the order console
  reads Commerce's staff order detail, and when it confirms the abandonment of that exact key it
  retires the saved retry, so the next refund carries that staff member's identity and a fresh key.
  The platform never re-submits automatically, and no operator command re-submits. While the
  abandonment is only reserved, a staff retry of the old key still goes to Payments.
- A bulk cancellation run gets no new cancellation refund for this order, also after a staff
  replacement. It reports `refund_refused` while quantity remains, and at zero quantity
  `already_refunded`, or `reversal_outstanding` while a reversal is still owed. Staff own any further
  refund of the order.

**Retry only after you confirm that no outside transfer occurred or remains in flight.** If
money is in flight or settled, follow [Outside transfer incident](#outside-transfer-incident).
Otherwise, run the same command again after a refusal, timeout, 5xx, malformed answer or Commerce
error. Use the original operator name and reason.
The reservation stays `pending` until the run that finishes it; a 404 or 409 describes one request,
and an overlapping request can still have written the marker. If Payments wrote its marker, its
allowance is released while Commerce keeps the quantity counted: the stricter state. Payments
answers the next run from its marker without asking the provider (also when the provider is down),
and Commerce finishes once. An identical command after success returns the original record
(`replay=true`). A different operator name or reason is a conflict.

Apply this retry condition to every refusal below. Follow this runbook when the command's
refusal text gives different instructions.

| Refusal | Meaning | What to do |
|---|---|---|
| `no refund … for this organizer` | Wrong ids, or another organizer's refund | Check both ids. |
| `already carries a different outcome, or its abandonment was started with another operator name or reason` | An outcome is recorded and it is not this one, or the reservation has another attribution | Repeat the original operator name and reason, or stop and investigate before any money action. |
| `is completed` | The refund completed, through Payments or outside | Nothing to abandon. A pending reservation on it is inert. |
| `payments refused this abandon request` (404 or 409) | No such leg, the leg completed, its money differs, or the provider says the refund did not fail | The reservation stays. Correct the cause, or reconcile the original refund; then run the same command again. |
| `UNCERTAIN: payments' answer … is unknown` | Timeout, 5xx, provider inconclusive, or an answer for other money | Follow the retry condition above. If Payments keeps answering 502, use [Resolve a lost provider reply](#resolve-a-lost-provider-reply) to check the provider evidence. |
| `UNCERTAIN` with `payments redirect refused (HTTP <status>)` | The answer to the request at `PAYMENTS_URL` was a redirect (3xx). The command did not follow it and did not send the credential to another address. | The reservation stays `pending` and the quantity stays counted. The Payments marker can exist even on the first attempt. A redirect leaves the outcome of the initial request unknown. Check the routing from `PAYMENTS_URL` to the Payments service: it must reach Payments with no redirect. Correct the routing or the URL, then run the same command again. |
| `UNCERTAIN` with `payments returned invalid refund evidence` | A `200` answer is not exactly the evidence that Payments writes. This can occur when `PAYMENTS_URL` is correct. | The reservation stays `pending` and the quantity stays counted. The Payments marker can exist: Payments can have written it before the answer. Find which service sent the answer: Payments, or a proxy or another service on the route. Correct the cause, then run the same command again. |
| `changed while the command ran` | The refund or its order changed between the read and the write | Run the same command again. |
| `FAILED: … was not recorded in Commerce` | A Commerce error after Payments may have accepted | Run the same command again. |

<a name="inspect-one-refunds-disposition"></a>

**Inspect one refund's disposition.** Run this query in Commerce. In `psql`, set `organizer_id`
and `refund_id` with `\set`. The Payments leg query below shows whether Payments holds a marker.

```sql
-- commerce database
SELECT r.order_id, r.status AS refund_status, r.amount, r.currency,
       d.state, d.operator_name, d.reason, d.reserved_at, o.kind, o.external_ref, o.recorded_at
FROM order_refunds r
JOIN orders ord ON ord.id = r.order_id
JOIN reservations res ON res.id = ord.reservation_id AND res.organizer_id = r.organizer_id
LEFT JOIN order_refund_abandonment_dispositions d ON (d.organizer_id, d.refund_id) = (r.organizer_id, r.id)
LEFT JOIN refund_outcomes o
  ON (o.organizer_id, o.subject_kind, o.subject_id) = (r.organizer_id, 'order_refund', r.id)
WHERE r.organizer_id = :'organizer_id' AND r.id = :'refund_id';
```

- With a `pending` disposition and no outcome, stop the outside path. If the transfer is in
  flight or settled, follow [Outside transfer incident](#outside-transfer-incident).
- With a `pending` disposition and a Payments marker (`abandonment_ref` set), Payments released
  its allowance. Commerce still counts the quantity. If you confirm that no outside transfer
  occurred or remains in flight, run the original `abandoned` command again.
- With a `pending` disposition and no marker, both allowances stay reserved. Resume abandonment
  only after you confirm that no outside transfer occurred or remains in flight. If the proof
  stays inconclusive, the reservation stays pending.
- After abandonment finishes, the original attempt cannot record an outside transfer. The Back
  Office then offers a fresh refund under a new key (ADR-087 §16). Run [Detect a late provider
  refund](#detect-a-late-provider-refund) for the original attempt before staff refund the buyer
  under a new key. Apply its stop conditions. Apply the stop and reconciliation rules in step 2
  of the [outside-transfer checks](#before-an-outside-transfer) to the other refunds on the
  charge. A dispatch that Payments admitted before the abandonment marker can still send its
  POST after the check. A new-key refund keeps the residual risk accepted in ADR-087 §13. The
  buyer can receive two refunds. Run the same check again during reconciliation (ADR-087 §13).
- An outcome `refunded_outside` together with a Payments marker on the same leg is an invariant
  violation. Stop further money actions on the order and its charge. Investigate both records.

<a name="resolve-a-lost-provider-reply"></a>

**Resolve a lost provider reply.** A lost reply can appear as `502 refund unresolved` in staff
refunds or as `failed` with `failure.code = unavailable` in a bulk report. The Access gate can
also return a staff 502 on an existing exchange replacement refund before that request calls Payments.
Stripe can create the refund before the reply is lost. Payments puts
`metadata.compensation_key` on the request before it sends the POST.
Follow this procedure when the command says a refund with no provider stamp can never be proven.

Start with the [read-only Payments proof](#prove-the-provider-failure) for the original attempt.
Use the leg and provider lookups below to reconcile the exact charge, stamp, amount, and currency.
A proof 502 leaves the result unresolved. Keep both allowances reserved while the leg is unresolved
and unmarked. Use the read-only proof for diagnosis. Running `abandoned` first reserves the refund
in Commerce before Payments checks the provider.

The replay column describes an ordinary replay of the original refund attempt, with its original
key and request values. For a bulk refund, use the original cancellation attempt under its derived
key. A fresh staff refund has a different key.

| Provider evidence for this stamp | Same-key replay | Read-only proof |
|---|---|---|
| A complete, valid listing has no matching refund | Submits a refund under the stored provider key | 502 |
| One matching refund is `succeeded` | Adopts it and completes the original attempt | 409 |
| One matching refund is `pending` | 502. Wait and check again. | 502 |
| One matching refund is `failed` or `canceled` | 422. Sends no refund POST. | 200 |

With proof 200, follow the usual checks for the chosen outcome. If a listing is incomplete,
malformed, or has conflicting evidence, stop money actions and reconcile the provider record.
Multiple corroborated matches also require reconciliation.

**Unstamped refunds.** Every refund that Payments sends for a refund leg carries the stamp. The
stamp (commit `9b1d6a86`, 2026-07-30) is older than refund legs (commit `f7f419c8`, 2026-07-31).
An unstamped refund on the charge therefore came from outside the platform, for example from the
provider dashboard. The proof and the same-key replay ignore it as evidence for the original
attempt. Before a same-key replay or an outside transfer, list every refund on the charge with
the provider. Apply the stop and reconciliation rules in step 2 of the [outside-transfer
checks](#before-an-outside-transfer) to every refund other than the matching refund in the table.
Apply those rules to refunds with and without the stamp.

**Find the Payments leg** for a refund with the scoped leg key: the organizer, the order's checkout
idempotency key (`orders.idempotency_key`) and the refund id as the refund key. First
[read the digest of the checkout key](#read-a-checkout-key).

```sql
-- payments database
SELECT l.status, l.amount, l.currency, l.bound_at, m.provider_ref AS abandonment_ref, m.abandoned_at
FROM payment_refund_legs l
LEFT JOIN payment_refund_leg_abandonments m
  ON (m.organizer_id, m.source_idempotency_key, m.refund_idempotency_key)
   = (l.organizer_id, l.source_idempotency_key, l.refund_idempotency_key)
WHERE l.organizer_id = '<organizer-id>'
  AND encode(sha256(convert_to(l.source_idempotency_key, 'UTF8')), 'hex') = '<key-sha256>'
  AND l.refund_idempotency_key = '<refund-id>';
```

<a name="detect-a-late-provider-refund"></a>

**Detect a late provider refund** for a refund closed with either outcome (ADR-087 §13). A
dispatch admitted before the outside proof or the abandonment marker can still send one POST under
the leg's stored provider key. The provider deduplicates it within its 24 h key retention; a process
that stalls longer can create a new refund, and nothing in the platform stops or records it as an
error. Run this check as part of provider reconciliation for every refund closed with
`refunded_outside` or `abandoned`:

1. [Read the digest of the checkout key](#read-a-checkout-key). Then read the leg's compensation stamp
   and its charge reference:

   ```sql
   -- payments database
   SELECT l.provider_idempotency_key AS compensation_stamp, o.provider_payment_ref AS payment_intent,
          l.status, l.fact_id, l.provider_ref
   FROM payment_refund_legs l
   JOIN payment_operations o
     ON (o.organizer_id, o.idempotency_key) = (l.organizer_id, l.source_idempotency_key)
   WHERE l.organizer_id = '<organizer-id>'
     AND encode(sha256(convert_to(l.source_idempotency_key, 'UTF8')), 'hex') = '<key-sha256>'
     AND l.refund_idempotency_key = '<refund-id>';
   ```

2. List the PaymentIntent's refunds at the provider (`GET /v1/refunds?payment_intent=<payment_intent>`
   in Stripe, all pages) and keep each refund whose `metadata.compensation_key` equals
   `compensation_stamp`. Stop if the listing is incomplete or unclear.
3. Stop further money actions if a matching refund can still move money or has an unknown status.
   This includes a `pending` refund. Wait for a terminal status and reconcile the result before
   you continue.
4. A `succeeded` refund in that list, or a leg with `status = 'refunded'` and a `fact_id` (a
   `payment.refunded` journal fact), is an invariant violation for an attempt that an operator
   closed as refunded outside or abandoned. Stop all further money actions on the order and its
   charge. A journal fact alone does not prove that money moved: the fact can record a success the
   provider reported just before the refund failed. If the journal fact is the only signal, use the
   completed leg's `provider_ref` for `GET /v1/refunds/<re_ id>`. Confirm the current refund state
   before you reconcile with the buyer and the provider.

**Roll forward, not back.** Commerce migration 0027 refuses to roll back while `refund_outcomes` or
`order_refund_abandonment_dispositions` holds a row, and Payments migration 0007 refuses while
`payment_refund_leg_abandonments` holds a row. The records are honest-operator evidence, not
tamper-evidence (ADR-021): a writer with database credentials can forge or delete them, and a
coordinated rollback can erase them. The `session_user` on an outcome is the shared `commerce` login;
the typed operator name is the personal attribution. Both migration numbers were unreleased while
TKT-525 was in review: recreate a disposable database that applied an earlier draft of 0027 or 0007,
so that goose applies the current definitions from Commerce 26 and Payments 6.
