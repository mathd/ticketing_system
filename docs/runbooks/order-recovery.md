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
again. Then unpark only an order that [the claim rule before an unpark](#claim-rule-before-an-unpark-tkt-710) permits:
after the owner check, the runner decides on PSP evidence and not on the claim.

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
Then run `unpark-order` for each order that [the claim rule](#claim-rule-before-an-unpark-tkt-710) permits. Two kinds
of order need one more check. For `the operation has no valid order id`, unpark only through its own
procedure. For an order whose `terminal_outcome` or payment operation is `invalid_instrument`, use
[the table for a refused token](#refused-payment-token-tkt-661) first.

**`unpark-order` refuses three ways, distinguishably**, because during an incident the three call for different
next actions: the order does not exist (wrong id); the order is not parked (someone already did
this, or it was never parked); the order's status is not one the runner can claim. The third is
reachable only by a direct database write — no code path in the service produces a parked row with
a non-claimable status — and it is a fail-closed guard, because clearing the marker there would
look like a resolution while leaving the order just as unreachable.

**Every unpark is recorded** in `order_recovery_unparks`: the order, when, the operator's stated
reason, and the attempts, park timestamp and last error from before the unpark. On the order row, the
unpark resets the attempts and clears the park timestamp. It keeps `recovery_last_error`, so directly
after an unpark that text is still the old error, not a new failure. The reason is required and cannot be
blank; it is the only part of the record a later reader cannot reconstruct.

**Scope of that claim (ADR-021).** This is evidence about an **honest operator**. It is append-only
by application behaviour, not tamper-evident: anyone holding commerce's database credentials can
insert, alter or delete these rows and nothing here detects it. The migration's `Down` refuses while
evidence exists, which protects against an accidental rollback — not against a writer.

### Claim rule before an unpark (TKT-710)

`unpark-order` does not read the claim or the payment. After an unpark, the runner can refund a payment before it learns that the seat
is sold. This rule is the only permission to unpark in this runbook. It accepts only records that are complete and agree. It is for the runner of this revision.
While an older runner can claim the order, see [Deployment and rollback order](#deployment-and-rollback-order).

**Step 1. Stop the automatic repeats** of this checkout. While the order is parked, a repeated checkout does nothing. After the unpark, it can continue the checkout.
A buyer, or a request that is already on its way, can thus still act after your read. The table permits no unpark after which such a repeat can charge the buyer.

**Step 2. Classify the three records.** Each query only reads. It prints one case name, or `STOP:` with the reason. **If a query prints `STOP:` or an error, do not unpark:
keep the order parked and reconcile by hand.** If the reason is an incomplete or changed copy, run the query of the order again and copy its complete `order_input`. Use `\x on` in `psql`, and always copy a complete value.

1. Make the input of the first query. The command also calculates the id of the `order.created` fact:

   ```bash
   python3 -c "import sys, uuid; o = uuid.UUID(sys.argv[1]); print(o, uuid.uuid5(uuid.NAMESPACE_OID, f'{o}:order.created'), sep='|')" '<order-id>'
   ```

2. **The order**, in the Commerce database. Put the output of the command in place of `<commerce-input>`:

   ```sql
   WITH input AS MATERIALIZED (
     SELECT '<commerce-input>'::text AS v
   ), i AS (
     SELECT split_part(v, '|', 1)::uuid AS order_id, split_part(v, '|', 2)::uuid AS intent_id FROM input
   ), r AS (
     SELECT o.id AS order_id, o.status, o.terminal_outcome, o.recovery_parked_at, o.recovery_attempts,
            coalesce(o.recovery_last_error, '') AS last_error,
            encode(sha256(convert_to(o.idempotency_key, 'UTF8')), 'hex') AS key_sha256,
            -- The characters that Go strings.TrimSpace removes: Payments trims each key that it gets.
            (o.idempotency_key <> '' AND octet_length(convert_to(o.idempotency_key, 'UTF8')) <= 200
              AND o.idempotency_key = btrim(o.idempotency_key, E'\u0009\u000a\u000b\u000c\u000d\u0020\u0085\u00a0\u1680'
                '\u2000\u2001\u2002\u2003\u2004\u2005\u2006\u2007\u2008\u2009\u200a\u2028\u2029\u202f\u205f\u3000')
            ) AS key_is_exact,
            s.organizer_id, s.hold_id, s.slot_id, s.ticket_type_id, s.quantity, s.total_amount, s.currency, s.status AS reservation_status,
            encode(sha256(convert_to(s.buyer_id::text, 'UTF8')), 'hex') AS buyer_sha256,
            s.organizer_id <> '00000000-0000-0000-0000-000000000000' AS has_organizer,
            s.buyer_id <> '00000000-0000-0000-0000-000000000000' AS has_buyer,
            EXISTS (SELECT 1 FROM order_facts f WHERE f.organizer_id = s.organizer_id AND f.order_id = i.order_id
                      AND f.fact_id = i.intent_id AND f.fact_type = 'order.created') AS own_intent,
            EXISTS (SELECT 1 FROM order_facts f WHERE f.organizer_id = s.organizer_id AND f.order_id = i.order_id
                      AND f.fact_type = 'order.completed') AS has_completion_fact,
            EXISTS (SELECT 1 FROM order_facts f WHERE f.organizer_id = s.organizer_id AND f.order_id = i.order_id
                      AND f.fact_type IN ('order.created', 'order.failed')
                      AND (f.buyer_id = s.buyer_id AND f.amount = s.total_amount AND f.currency = s.currency
                        AND f.occurred_at > '0001-01-01 00:00:00+00' AND f.occurred_at < '10000-01-01 00:00:00+00'
                        AND (f.fact_type = 'order.created' OR o.status IN ('release_pending', 'reconciliation_required'))) IS NOT TRUE) AS has_wrong_fact,
            EXISTS (SELECT 1 FROM completion_outbox e WHERE e.order_id = i.order_id) AS has_completion_event,
            (s.seat_identities IS NULL OR (t.seats = s.quantity AND t.distinct_seats = s.quantity)) AS seats_are_valid,
            CASE WHEN s.seat_identities IS NULL THEN 'ga' ELSE t.digest END AS seats
     FROM i LEFT JOIN orders o ON o.id = i.order_id LEFT JOIN reservations s ON s.id = o.reservation_id
     -- One digest for the set of seats, in any order. NULL seat_identities = general admission.
     LEFT JOIN LATERAL (
       SELECT count(*) AS seats, count(DISTINCT d.seat) AS distinct_seats,
              encode(sha256(convert_to(string_agg(d.seat, ',' ORDER BY d.seat COLLATE "C"), 'UTF8')), 'hex') AS digest
       FROM (SELECT CASE jsonb_typeof(x.v) WHEN 'string' THEN encode(sha256(convert_to(x.v #>> '{}', 'UTF8')), 'hex') END AS seat
             FROM jsonb_array_elements(CASE jsonb_typeof(s.seat_identities) WHEN 'array' THEN s.seat_identities ELSE '[]' END) AS x(v)) d
     ) t ON true
   ), c AS (
     SELECT r.*, CASE
       WHEN order_id IS NULL THEN 'STOP: no order has this id'
       WHEN order_id = '00000000-0000-0000-0000-000000000000' THEN 'STOP: the order id is the nil UUID'
       WHEN recovery_parked_at IS NULL THEN 'STOP: the order is not parked'
       WHEN starts_with(last_error, 'provider_refund_failed') THEN 'STOP: the provider refused the refund and will refuse it again'
       WHEN key_is_exact IS NOT TRUE THEN 'STOP: Payments would change or refuse the stored checkout key'
       WHEN (reservation_status IN ('held', 'finalizing', 'unknown')) IS NOT TRUE THEN 'STOP: the reservation is already completed or failed'
       WHEN (has_organizer AND has_buyer) IS NOT TRUE THEN 'STOP: the organizer or the buyer is the nil UUID'
       WHEN (currency = 'EUR') IS NOT TRUE THEN 'STOP: the Payments journal does not support this currency'
       WHEN (total_amount > 0 OR own_intent) IS NOT TRUE THEN 'STOP: zero total without its order.created fact'
       WHEN has_completion_fact THEN 'STOP: this order already has an order.completed fact'
       WHEN has_wrong_fact OR has_completion_event THEN 'STOP: a fact or a completion event of this order contradicts the order'
       WHEN seats_are_valid IS NOT TRUE THEN 'STOP: the seat list of the reservation is not valid'
       WHEN status = 'release_pending' THEN CASE terminal_outcome
         WHEN 'declined' THEN 'release_declined'
         WHEN 'timeout' THEN 'release_timeout'
         WHEN 'invalid_instrument' THEN 'release_refused_token'
         WHEN 'not_attempted' THEN 'release_not_attempted'
         WHEN 'no_side_effect' THEN 'STOP: a void by recovery or a cancellation at the provider can cause no_side_effect: read the current payment and compensation evidence'
         ELSE 'STOP: release_pending without a known terminal_outcome' END
       WHEN terminal_outcome IS NOT NULL THEN 'STOP: this status must not have a terminal_outcome'
       WHEN status = 'reconciliation_required' THEN 'compensate'
       WHEN status = 'confirmation_pending' AND total_amount > 0 THEN 'confirm_paid'
       WHEN status IN ('created', 'payment_unknown') AND total_amount > 0 THEN 'open_paid'
       WHEN status = 'confirmation_pending' AND total_amount = 0 THEN 'confirm_zero'
       WHEN status = 'created' AND total_amount = 0 THEN 'zero_promised'
       WHEN status = 'payment_unknown' AND total_amount = 0 THEN 'zero_unknown'
       ELSE 'STOP: recovery cannot claim this status'
     END AS order_case FROM r
   ), n AS (
     SELECT c.*, order_id || '|' || organizer_id || '|' || hold_id || '|' || slot_id || '|' || quantity
                 || '|' || key_sha256 || '|' || total_amount || '|' || currency || '|' || buyer_sha256
                 || '|' || ticket_type_id || '|' || seats AS record
     FROM c
   )
   SELECT
     order_case,
     CASE
       WHEN last_error = '' THEN 'none'
       WHEN starts_with(last_error, 'provider_refund_failed') THEN 'refund refused'
       WHEN last_error LIKE '%the operation has no valid order id' THEN 'missing owner'
       WHEN starts_with(last_error, 'lookup payment operation: payments operation read') THEN 'payment read fault'
       ELSE 'other'
     END AS last_error_class,
     CASE WHEN NOT starts_with(order_case, 'STOP') THEN
       record || '|' || encode(sha256(convert_to(record, 'UTF8')), 'hex') END AS order_input,
     order_id, status, terminal_outcome, reservation_status, recovery_attempts, recovery_parked_at
   FROM n;
   ```

   `order_input` is the input of the next two queries. It has twelve parts. Part 9 is a digest of the buyer of the reservation, because the payment must have the same buyer. Part 10 is the ticket type. Part 11 is a digest of the seats of the reservation, or `ga` for general admission: the claim must have the same seats. Part 12 is a check value: a query that gets a changed or cut copy says so and reads nothing.
3. **The payment**, in the Payments database. Put `order_input` in place of `<order-input>`:

   ```sql
   WITH RECURSIVE input AS MATERIALIZED (
     SELECT '<order-input>'::text AS v
   ), i AS (
     SELECT split_part(v, '|', 1)::uuid AS order_id, split_part(v, '|', 2)::uuid AS organizer_id,
            split_part(v, '|', 6) AS key_sha256, split_part(v, '|', 7)::bigint AS amount, split_part(v, '|', 8) AS currency,
            split_part(v, '|', 9) AS buyer_sha256
     FROM input WHERE v ~ '^[0-9a-f-]{36}(\|[0-9a-f-]{36}){3}\|[0-9]+\|[0-9a-f]{64}\|[0-9]+\|[A-Z]{3}\|[0-9a-f]{64}\|[0-9a-f-]{36}\|(ga|[0-9a-f]{64})\|[0-9a-f]{64}$'
       AND right(v, 64) = encode(sha256(convert_to(left(v, -65), 'UTF8')), 'hex')
   ), r AS (
     SELECT i.order_id, i.organizer_id, i.buyer_sha256, i.amount, i.currency, p.idempotency_key AS checkout_key,
            f.fact_id AS refund_fact_id, f.amount AS refund_amount, f.currency AS refund_currency, f.bound_at,
            p.idempotency_key IS NOT NULL AS found, p.order_id AS owner, p.status, p.fact_id, p.occurred_at,
            p.provider_state, p.request_amount, p.request_currency, p.captured_amount,
            (p.buyer_id <> '00000000-0000-0000-0000-000000000000'
              AND encode(sha256(convert_to(p.buyer_id::text, 'UTF8')), 'hex') = i.buyer_sha256) AS same_buyer,
            starts_with(coalesce(p.provider_payment_ref, ''), 're_') AS has_refund_reference,
            -- The key that Payments derives for the charge of this organizer and this checkout key. NULL = an older build sent the raw key.
            p.provider_idempotency_key = 'psp-charge-v1:' || encode(sha256(convert_to(p.organizer_id::text, 'UTF8') || '\x00'::bytea
              || convert_to(p.idempotency_key, 'UTF8')), 'hex') AS has_own_provider_key,
            -- The fake provider gives no reference: NULL and an empty text are never shared.
            EXISTS (SELECT 1 FROM (
                SELECT idempotency_key AS source_key, provider_payment_ref AS ref FROM payment_operations WHERE organizer_id = i.organizer_id
                UNION ALL SELECT idempotency_key, provider_charge_ref FROM payment_operations WHERE organizer_id = i.organizer_id
                UNION ALL SELECT source_idempotency_key, provider_ref FROM payment_compensations WHERE organizer_id = i.organizer_id
                UNION ALL SELECT source_idempotency_key, provider_ref FROM payment_refund_legs WHERE organizer_id = i.organizer_id
                UNION ALL SELECT source_idempotency_key, provider_ref FROM payment_refund_leg_abandonments WHERE organizer_id = i.organizer_id
              ) x WHERE x.source_key <> p.idempotency_key AND x.ref <> ''
                AND x.ref IN (p.provider_payment_ref, p.provider_charge_ref, f.provider_ref)) AS shares_reference,
            (SELECT count(*) FROM journal_entries j WHERE j.organizer_id = i.organizer_id AND starts_with(j.fact_type, 'payment.')
              AND j.payload->>'order_id' = i.order_id::text) AS entries_of_order,
            (SELECT count(*) FROM payment_operations x
             WHERE x.organizer_id = i.organizer_id AND x.order_id = i.order_id) AS operations_of_order,
            EXISTS (SELECT 1 FROM payment_refund_legs l WHERE l.organizer_id = i.organizer_id
                      AND encode(sha256(convert_to(l.source_idempotency_key, 'UTF8')), 'hex') = i.key_sha256) AS has_refund_legs,
            EXISTS (SELECT 1 FROM payment_compensations w WHERE w.kind = 'void' AND w.organizer_id = i.organizer_id
                      AND encode(sha256(convert_to(w.source_idempotency_key, 'UTF8')), 'hex') = i.key_sha256) AS has_void,
            CASE WHEN f.kind IS NULL THEN 'none'
                 WHEN (f.amount = p.captured_amount AND f.currency = p.request_currency) IS NOT TRUE THEN 'unexpected'
                 WHEN (f.bound_at > '0001-01-01 00:00:00+00' AND f.bound_at < '10000-01-01 00:00:00+00') IS NOT TRUE THEN 'unexpected'
                 WHEN f.provider_ref <> '' AND NOT starts_with(f.provider_ref, 're_') THEN 'unexpected'
                 -- The key that Payments derives for this refund. It recognizes an earlier attempt at the provider.
                 WHEN (f.provider_idempotency_key = 'psp-comp-v1:' || encode(sha256(convert_to(f.organizer_id::text, 'UTF8') || '\x00'::bytea
                         || convert_to(f.source_idempotency_key, 'UTF8') || '\x00'::bytea || convert_to('refund', 'UTF8')), 'hex')) IS NOT TRUE THEN 'unexpected'
                 WHEN f.status IS NULL AND f.fact_id IS NULL AND f.completed_at IS NULL
                      AND f.confirmed_amount IS NULL AND f.confirmed_currency IS NULL
                   -- Only Stripe gives a reference before the end of a refund. Payments then reads that refund and does not compare its payment.
                   THEN CASE WHEN f.provider_ref <> '' THEN 'pending' ELSE 'bound' END
                 WHEN f.status = 'refunded' AND f.fact_id <> '00000000-0000-0000-0000-000000000000'
                      AND f.fact_id <> p.fact_id AND f.completed_at IS NOT NULL
                      AND (f.confirmed_amount IS NULL
                           OR (f.confirmed_amount = f.amount AND f.confirmed_currency = f.currency)) THEN 'completed'
                 ELSE 'unexpected' END AS refund_row,
            (p.provider_state = 'captured' AND p.captured_amount = p.request_amount
              AND (p.confirmed_captured_amount IS NULL
                   OR (p.confirmed_captured_amount = p.captured_amount AND p.confirmed_currency = p.request_currency))
            ) IS TRUE AS capture_proven,
            (p.provider_state IS DISTINCT FROM 'captured' AND coalesce(p.captured_amount, 0) = 0
              AND p.confirmed_captured_amount IS NULL) AS no_capture_evidence
     FROM input LEFT JOIN i ON true
     LEFT JOIN payment_operations p ON p.organizer_id = i.organizer_id
       AND encode(sha256(convert_to(p.idempotency_key, 'UTF8')), 'hex') = i.key_sha256
     LEFT JOIN payment_compensations f ON f.kind = 'refund' AND f.organizer_id = i.organizer_id
       AND encode(sha256(convert_to(f.source_idempotency_key, 'UTF8')), 'hex') = i.key_sha256
   ), m AS (
     -- Payments derives the id of each journal entry: a version 5 UUID of the organizer, the key and the type of the fact.
     -- PostgreSQL has no function for its SHA-1. m is the padded text of the id, s calculates the SHA-1, and ids has the result.
     SELECT order_id, fact_type, text_of_id || '\x80'::bytea || decode(repeat('00', (119 - length(text_of_id) % 64) % 64), 'hex')
              || int8send(length(text_of_id) * 8::bigint) AS msg
     FROM (SELECT r.order_id, y.fact_type, '\x6ba7b8129dad11d180b400c04fd430c8'::bytea
             || convert_to('payment:' || r.organizer_id || ':' || r.checkout_key || ':' || y.fact_type, 'UTF8') AS text_of_id
           FROM r CROSS JOIN LATERAL unnest(ARRAY['payment.' || r.status, 'payment.authorized', 'payment.refunded']) AS y(fact_type)) d
     WHERE text_of_id IS NOT NULL
   ), s AS (
     SELECT order_id, fact_type, msg, 0 AS n, array_fill(0::bigint, ARRAY[16]) AS w, h, h AS v
     FROM m CROSS JOIN (SELECT ARRAY[1732584193, 4023233417, 2562383102, 271733878, 3285377520]::bigint[] AS h) h0
     UNION ALL
     SELECT s.order_id, s.fact_type, s.msg, s.n + 1, s.w[2:16] || x.x, CASE s.n % 80 WHEN 79 THEN z.v ELSE s.h END, z.v
     FROM s
     CROSS JOIN LATERAL (SELECT CASE WHEN s.n % 80 < 16 THEN ('x' || encode(substr(s.msg, s.n / 80 * 64 + s.n % 80 * 4 + 1, 4), 'hex'))::bit(32)::bigint
       ELSE ((y << 1) | (y >> 31)) & 4294967295 END AS x FROM (SELECT s.w[14] # s.w[9] # s.w[3] # s.w[1] AS y) g) x
     CROSS JOIN LATERAL (SELECT ARRAY[((s.v[1] << 5) | (s.v[1] >> 27)) + s.v[5] + x.x + CASE s.n % 80 / 20
         WHEN 0 THEN (s.v[4] # (s.v[2] & (s.v[3] # s.v[4]))) + 1518500249
         WHEN 1 THEN (s.v[2] # s.v[3] # s.v[4]) + 1859775393
         WHEN 2 THEN ((s.v[2] & s.v[3]) | (s.v[2] & s.v[4]) | (s.v[3] & s.v[4])) + 2400959708
         ELSE (s.v[2] # s.v[3] # s.v[4]) + 3395469782 END,
       s.v[1], (s.v[2] << 30) | (s.v[2] >> 2), s.v[3], s.v[4]] AS v) u
     CROSS JOIN LATERAL (SELECT array_agg((u.v[k] + CASE s.n % 80 WHEN 79 THEN s.h[k] ELSE 0 END) & 4294967295 ORDER BY k) AS v FROM generate_series(1, 5) k) z
     WHERE s.n < length(s.msg) / 64 * 80
   ), ids AS (
     SELECT order_id, fact_type, (substr(d, 1, 12) || '5' || substr(d, 14, 3)
              || substr('89ab', (('x' || substr(d, 17, 1))::bit(4)::int & 3) + 1, 1) || substr(d, 18, 15))::uuid AS fact_id
     FROM (SELECT order_id, fact_type, (SELECT string_agg(lpad(to_hex(v[k]), 8, '0'), '' ORDER BY k) FROM generate_series(1, 4) k) AS d
           FROM s WHERE n = length(msg) / 64 * 80) h
   ), c AS (
     -- How many entries this payment must have, how many of them the journal has with the same content, and if it has one that must not be there.
     SELECT r.*, 1 + (r.status = 'captured')::int + (r.refund_row = 'completed')::int AS entries_needed, k.entries_found, k.has_unexpected_id
     FROM r LEFT JOIN LATERAL (
       SELECT count(*) FILTER (WHERE e.is_needed AND j.fact_id = e.stored_id AND j.organizer_id = r.organizer_id AND j.fact_type = e.fact_type
                AND j.payload = jsonb_build_object('order_id', r.order_id) AND encode(sha256(convert_to(j.buyer_id::text, 'UTF8')), 'hex') = r.buyer_sha256
                AND j.amount = e.amount AND j.currency = e.currency AND j.occurred_at = e.occurred_at) AS entries_found,
              coalesce(bool_or(j.fact_id IS NOT NULL AND e.is_needed IS NOT TRUE), false) AS has_unexpected_id
       FROM (SELECT ids.fact_id, ids.fact_type, r.request_amount AS amount, r.request_currency AS currency, r.occurred_at,
                    (ids.fact_type = 'payment.' || r.status OR r.status = 'captured') AS is_needed,
                    CASE ids.fact_type WHEN 'payment.authorized' THEN ids.fact_id ELSE r.fact_id END AS stored_id
             FROM ids WHERE ids.order_id = r.order_id AND ids.fact_type <> 'payment.refunded'
             UNION ALL SELECT ids.fact_id, ids.fact_type, r.refund_amount, r.refund_currency, r.bound_at, r.refund_row = 'completed', r.refund_fact_id
             FROM ids WHERE ids.order_id = r.order_id AND ids.fact_type = 'payment.refunded') e
       LEFT JOIN journal_entries j ON j.fact_id = e.fact_id
     ) k ON true
   )
   SELECT
     CASE
       WHEN order_id IS NULL THEN 'STOP: the input is not a complete copy of order_input'
       WHEN NOT found AND operations_of_order = 0 AND refund_row = 'none' AND NOT has_void AND NOT has_refund_legs
            AND entries_of_order = 0 THEN 'no_operation'
       WHEN NOT found THEN 'STOP: no payment has this key, but another record names this order or this key'
       WHEN (owner = order_id AND owner <> '00000000-0000-0000-0000-000000000000') IS NOT TRUE THEN 'STOP: the owner is missing or is another order'
       WHEN same_buyer IS NOT TRUE THEN 'STOP: the buyer of the payment is missing or is another buyer'
       WHEN (operations_of_order = 1) IS NOT TRUE THEN 'STOP: more than one payment names this order'
       WHEN status IS NULL AND NOT no_capture_evidence THEN 'STOP: a capture without a result'
       WHEN status IS NULL THEN 'STOP: the payment has no result'
       WHEN (fact_id <> '00000000-0000-0000-0000-000000000000') IS NOT TRUE THEN 'STOP: the result has no valid fact id'
       WHEN (occurred_at > '0001-01-01 00:00:00+00' AND occurred_at < '10000-01-01 00:00:00+00') IS NOT TRUE THEN 'STOP: the payment has no valid bind time'
       WHEN has_refund_reference THEN 'STOP: the provider reference of this charge is a refund'
       WHEN shares_reference THEN 'STOP: another payment or refund has the same provider reference'
       WHEN has_own_provider_key IS NOT TRUE THEN 'STOP: the provider key of this payment is old, or is not its own'
       WHEN (request_amount = amount AND request_currency = currency) IS NOT TRUE THEN 'STOP: the payment has another amount or currency'
       WHEN has_refund_legs THEN 'STOP: a later partial refund exists'
       WHEN has_void THEN 'STOP: a payment with a result has a void record'
       WHEN refund_row = 'unexpected' THEN 'STOP: the refund record is not as expected'
       WHEN refund_row = 'pending' THEN 'STOP: a refund is pending at the provider, and no record proves that it is for this payment'
       WHEN (entries_found = entries_needed AND entries_of_order = entries_needed AND NOT has_unexpected_id) IS NOT TRUE
         THEN 'STOP: the Payments journal does not have exactly the entries that this payment must have'
       WHEN status = 'captured' AND capture_proven AND captured_amount > 0 THEN CASE refund_row
         WHEN 'none' THEN 'captured'
         WHEN 'bound' THEN 'refund_bound'
         WHEN 'completed' THEN 'refunded' END
       WHEN refund_row <> 'none' THEN 'STOP: a refund without a captured amount'
       WHEN status = 'captured' AND capture_proven THEN 'captured_zero'
       WHEN status = 'declined' AND provider_state = 'declined' AND no_capture_evidence THEN 'declined'
       WHEN status = 'timeout' AND provider_state = 'timeout' AND no_capture_evidence THEN 'timeout'
       WHEN status = 'invalid_instrument' AND provider_state IS NULL AND no_capture_evidence THEN 'refused_token'
       ELSE 'STOP: the result and the provider evidence contradict, or are unknown'
     END AS payment_case,
     order_id, captured_amount, refund_row, has_void
   FROM c;
   ```

4. **The claim**, in the Inventory database. Put the same `order_input` in place of `<order-input>`. Run this query last, directly before the unpark:

   ```sql
   WITH input AS MATERIALIZED (
     SELECT '<order-input>'::text AS v
   ), i AS (
     SELECT split_part(v, '|', 1)::uuid AS order_id, split_part(v, '|', 2)::uuid AS organizer_id, split_part(v, '|', 3)::uuid AS hold_id,
            split_part(v, '|', 4)::uuid AS slot_id, split_part(v, '|', 5)::bigint AS quantity,
            split_part(v, '|', 10)::uuid AS ticket_type_id, split_part(v, '|', 11) AS seats
     FROM input WHERE v ~ '^[0-9a-f-]{36}(\|[0-9a-f-]{36}){3}\|[0-9]+\|[0-9a-f]{64}\|[0-9]+\|[A-Z]{3}\|[0-9a-f]{64}\|[0-9a-f-]{36}\|(ga|[0-9a-f]{64})\|[0-9a-f]{64}$'
       AND right(v, 64) = encode(sha256(convert_to(left(v, -65), 'UTF8')), 'hex')
   )
   SELECT
     CASE
       WHEN i.order_id IS NULL THEN 'STOP: the input is not a complete copy of order_input'
       WHEN c.id IS NULL THEN 'STOP: the organizer of the order has no claim with this id'
       WHEN (c.claim_kind = 'buyer') IS NOT TRUE THEN 'STOP: not a buyer claim'
       WHEN (c.pool_id = i.slot_id AND c.quantity = i.quantity AND c.ticket_type_id = i.ticket_type_id) IS NOT TRUE
         THEN 'STOP: the claim has another pool, quantity or ticket type than the reservation'
       WHEN p.slot_id IS NULL THEN 'STOP: the pool of the claim belongs to another organizer'
       WHEN (c.returned_quantity = 0) IS NOT TRUE THEN 'STOP: seats of this claim were given back'
       WHEN (CASE i.seats WHEN 'ga' THEN t.seats = 0 ELSE t.digest = i.seats END) IS NOT TRUE
         THEN 'STOP: the claim has other seats than the reservation'
       WHEN i.seats <> 'ga' AND t.live_seats <> CASE WHEN c.status IN ('released', 'expired') THEN 0 ELSE i.quantity END
         THEN 'STOP: the live seats of the claim do not agree with its status'
       WHEN ((p.inventory_kind = 'seated') = (i.seats <> 'ga') AND (p.seat_map_id IS NOT NULL) = (i.seats <> 'ga')) IS NOT TRUE
         THEN 'STOP: the pool and the reservation are not both for general admission or both seated'
       WHEN c.status = 'held' AND c.expires_at > now() THEN 'held'
       WHEN c.status = 'held' AND c.expires_at <= now() THEN 'gone'
       WHEN c.status IN ('released', 'expired') THEN 'gone'
       WHEN c.status = 'finalizing' THEN 'finalizing'
       WHEN c.status = 'confirmed' THEN 'confirmed'
       ELSE 'STOP: unknown claim state'
     END AS claim_case,
     i.order_id, c.expires_at, now() AS read_at
   FROM input LEFT JOIN i ON true LEFT JOIN claims c ON c.organizer_id = i.organizer_id AND c.id = i.hold_id
   LEFT JOIN inventory_pools p ON p.slot_id = c.pool_id AND p.organizer_id = c.organizer_id
   LEFT JOIN LATERAL (
     SELECT count(*) AS seats, count(*) FILTER (WHERE d.released_at IS NULL) AS live_seats,
            encode(sha256(convert_to(string_agg(d.seat, ',' ORDER BY d.seat COLLATE "C"), 'UTF8')), 'hex') AS digest
     FROM (SELECT released_at, encode(sha256(convert_to(seat_identity, 'UTF8')), 'hex') AS seat FROM claim_seats WHERE claim_id = c.id) d
   ) t ON true;
   ```

**Step 3. Extra conditions.** Each one that applies must also permit the unpark:

- `last_error_class` is `missing owner`: [the procedure for a missing owner](#the-operation-has-no-valid-order-id) is stricter: there, `no_operation` is a stop.
  `payment read fault`: first correct [the cause](#parked-recovery-orders-tkt-146). `other`: read the complete text in `list-parked`.
- `order_case` is `release_refused_token` or `payment_case` is `refused_token`: [the table for a refused token](#refused-payment-token-tkt-661).

**Step 4. Find the combination.** Unpark only if the row and the column give an effect, **and you accept each effect in it**. If the cell says "Do not unpark", or the combination is not here:
**do not unpark, reconcile by hand.**

| | `order_case` | `payment_case` | `held` | `finalizing` | `gone` | `confirmed` |
|---|---|---|---|---|---|---|
| 1 | `confirm_zero`, `zero_promised` | `no_operation` | Completes. **If the hold expires first: (a)** | Completes | **Do not unpark** | Completes |
| 2 | `zero_promised`, `zero_unknown` | `captured_zero` | Completes. **If the hold expires first: (a)** | Completes | **Do not unpark** | Completes |
| 3 | `confirm_paid`, `open_paid` | `captured` | Completes. **If the hold expires first: refund**, ends as refunded | Completes | **Refund**, ends as refunded | Completes |
| 4 | `open_paid` | `no_operation` | **Do not unpark** | **Do not unpark** | Fails | **Do not unpark** |
| 5 | `open_paid`, `zero_promised`, `zero_unknown` | `declined`, `timeout`, `refused_token` | Releases the seats, fails | the same | Fails | **Do not unpark** |
| 6 | `release_declined`, `release_timeout` or `release_refused_token` | **the same word**: `declined`, `timeout` or `refused_token` | Releases the seats, fails | the same | Fails | **Do not unpark** |
| 7 | `release_not_attempted`, `zero_unknown` | `no_operation` | Releases the seats, fails | the same | Fails | **Do not unpark** |
| 8 | `compensate` | `captured`, `refund_bound` | **Refund**, releases the seats, ends as refunded | the same | **Refund**, ends as refunded | **Do not unpark** |
| 9 | `compensate` | `refunded` | Releases the seats, ends as refunded. No second refund | the same | Ends as refunded | **Do not unpark** |
| 10 | `compensate` | `declined`, `timeout`, `refused_token` | Releases the seats, fails | the same | Fails | **Do not unpark** |

(a) Nothing was charged. The order parks as `reconciliation_required`, and no later unpark completes it.

- "Completes", "fails" and "ends as refunded" are final. A refund and a release of the seats cannot be undone.
- In rows 3 and 5, a repeated checkout makes no new charge: Payments answers from the recorded result. The repeat can only complete the order (row 3), or release the seats and fail it (row 5).
  In row 4, a repeat stops before the charge, because Inventory refuses a claim that is gone. A repeat of a zero total makes no charge.
- A refund is an attempt. Payments can refuse it or give no answer. Then the order retries or parks.
- **A retry does not undo the attempt.** The attempt can already have changed the status, recorded the outcome, refunded the buyer or released the seats. Do step 2 again before another unpark, and before you change anything by hand.
- After the tenth failed attempt, the order parks with the status that it has then. Some other parks set `reconciliation_required`. An unpark never completes such an order: it only refunds, or releases and fails.

**Known manual cases.** These orders can be correct, but this rule does not permit an unpark. Keep the order parked, and do this first:

- **`STOP: the payment has no result`.** Nobody knows if money moved. Find the payment at the provider: steps 2 to 7 of [the charge-window procedure](#an-order-whose-charge-window-expired) apply at any age.
  While the order is parked, only a request that is already on its way can still record a result. If a result arrives, do step 2 again.
- **`STOP: a capture without a result`.** The buyer has probably paid. Open the payment at the provider and make sure that it is captured and not refunded. Then run the claim query of step 2
  with the same `order_input`. `gone`: the buyer paid for a seat that is gone. `held`: the seat is kept for this order only until `expires_at`. `finalizing` or `confirmed`: the seat is still kept for this order, so do not give it to another buyer.
  `STOP:`: you know nothing about the seat, so do not tell the buyer that it is kept.
- **`STOP: a void by recovery or a cancellation at the provider …`.** The outcome `no_side_effect` does not prove that recovery sent a void, and it does not show the payment of today. Get the organizer and the digest of the key
  (step 2 of [the charge-window procedure](#an-order-whose-charge-window-expired)). In the Payments database, read the payment ([query 2](#payment-operation-of-another-order-tkt-586)) and its compensation records. A completed `void` row is the record of a void by recovery. That void normally leaves `provider_state` at `authorized`. No row means that no void and no refund was recorded:

  ```sql
  SELECT kind, status, status IS NULL AS has_no_result FROM payment_compensations
  WHERE organizer_id = '<organizer-id>' AND encode(sha256(convert_to(source_idempotency_key, 'UTF8')), 'hex') = '<key-sha256>';
  ```

  Then open the payment at the provider and find out if it is captured or canceled, before you decide about the seat or the money.
- **`STOP: a payment with a result has a void record`.** Open the payment at the provider and find out if it is captured or canceled, before you decide about the seat or the money.
- **`STOP: another payment or refund has the same provider reference` or `STOP: the provider key of this payment is old, or is not its own`.** The provider can have one PaymentIntent, or one refund, for two orders. Then a refund here
  can return the money of another buyer. Or the refund of another buyer can end this order, and this buyer gets nothing. An equal amount proves nothing. Do not trust the result in Payments. First open the PaymentIntent at the provider:
  [step 3 of the charge-window procedure](#read-an-expired-operation) gives its reference and its key, and [step 5](#find-the-payment-of-an-expired-charge) tells how to find it and how to compare the key.
  - Make sure that this PaymentIntent belongs to this order. Another organizer can have the same one, and no query here shows that.
  - Read the refunds of this PaymentIntent. If Payments has a completed refund, but the PaymentIntent has none, this buyer did not get the money back.

  Then reconcile by hand. If you cannot prove which order the payment or the refund belongs to, escalate.
- **`STOP: a refund is pending at the provider, and no record proves that it is for this payment`.** Stripe accepted a refund but did not finish it, and Payments stored its reference. Recovery would read that refund and
  accept its result, also when it belongs to another payment. First read the references in the Payments database. Parts 2 and 6 of `order_input` are the organizer and the digest of the key:

  ```sql
  SELECT o.provider_payment_ref AS payment_intent, f.provider_ref AS refund, f.provider_idempotency_key AS compensation_key, f.amount, f.currency, f.bound_at
  FROM payment_compensations f JOIN payment_operations o ON o.organizer_id = f.organizer_id AND o.idempotency_key = f.source_idempotency_key
  WHERE f.kind = 'refund' AND f.organizer_id = '<organizer-id>' AND encode(sha256(convert_to(f.source_idempotency_key, 'UTF8')), 'hex') = '<key-sha256>';
  ```

  Then open the refund at Stripe. Its PaymentIntent must be `payment_intent`, its metadata `compensation_key` must be the same text as `compensation_key`, and its amount and currency must agree.
  - **All agree:** this refund is for this payment. `succeeded` means that the money went back to this buyer. `pending` means that it is not decided: read it again later. In both cases do not send a second refund.
    `failed` or `canceled` means that this refund gave no money back: read the refunds of `payment_intent` before you send money.
  - **One does not agree:** this refund does not prove that this buyer got money. Read the refunds of `payment_intent` before you send money.

  Keep the order parked in all cases, and reconcile by hand. If the claim is `finalizing`, it keeps its seats: do not give them to another buyer.
- **A STOP about a refund:** `the refund record is not as expected`, `a refund without a captured amount`, `a later partial refund exists`, `the provider reference of this charge is a refund`
  or `the provider refused the refund and will refuse it again`. Open the payment at the provider and read its refunds, before you send money again.
- **`STOP: Payments would change or refuse the stored checkout key`.** The key is empty, is longer than 200 bytes, or starts or ends with whitespace. Payments trims a key, so recovery can act on the payment of another order.
  Never edit the key. Read it [as hex](#read-a-checkout-key), remove the whitespace at both ends, and run `printf %s '<trimmed-hex>' | xxd -r -p | sha256sum`. Find the owner of the payment with this digest (query 2), and compare it with this order.
- **`STOP: the reservation is already completed or failed`.** `reservation_status` shows which one. Recovery cannot complete this order any more. Read the history of the reservation and of the order, then reconcile by hand.
- **`STOP: the organizer of the order has no claim with this id`.** This does not prove that the seat is lost. In the Commerce database, run [query 1](#payment-operation-of-another-order-tkt-586) with the order id. Make sure that
  the order id, the organizer and the hold are parts 1, 2 and 3 of `order_input`. Then run [query 3](#payment-operation-of-another-order-tkt-586) with this organizer and this hold. If it gives no row again, escalate: the record of the claim is missing. You know nothing about the seat.
- **`STOP: the claim has other seats than the reservation`, `STOP: the live seats of the claim do not agree with its status` or `STOP: the seat list of the reservation is not valid`.** You do not know which seats are kept for this buyer, so do not promise a seat and do not
  give one to another buyer. First read the seats that the order names, in the Commerce database. If `seat_identities` is NULL, the order is for general admission. An empty list (`[]`) is a defect:

  ```sql
  SELECT r.organizer_id, r.hold_id, r.quantity, r.seat_identities
  FROM orders o JOIN reservations r ON r.id = o.reservation_id WHERE o.id = '<order-id>';
  ```

  Then read the seats of the claim, in the Inventory database. If a seat has a `released_at`, this claim does not hold it any more, and another claim can have it:

  ```sql
  SELECT s.seat_identity, s.released_at, c.status FROM claims c JOIN claim_seats s ON s.claim_id = c.id
  WHERE c.organizer_id = '<organizer-id>' AND c.id = '<hold-id>' ORDER BY s.seat_identity;
  ```

  Do not change one list to match the other before you know which seats the buyer chose. Then escalate it as a data defect.
- **Another STOP about the claim:** `the claim has another pool, quantity or ticket type than the reservation`, `the pool of the claim belongs to another organizer`, `not a buyer claim`, `seats of this claim were given back`, `the pool and the reservation are not both for general admission or both seated` or `unknown claim state`. First read the claim and its pool in the Inventory database
  (organizer and hold are parts 2 and 3 of `order_input`), and compare the pool with part 4, the quantity with part 5 and the ticket type with part 10:

  ```sql
  SELECT c.claim_kind, c.status, c.pool_id, c.quantity, c.ticket_type_id, c.returned_quantity, c.expires_at, p.inventory_kind, p.seat_map_id
  FROM claims c LEFT JOIN inventory_pools p ON p.slot_id = c.pool_id AND p.organizer_id = c.organizer_id
  WHERE c.organizer_id = '<organizer-id>' AND c.id = '<hold-id>';
  ```

  With another pool, quantity or ticket type, Inventory would sell something else than the order names. Do not change one to match the other before you know which one the buyer chose. If seats were given back, find the refund or the exchange that did it, before you send money again.
  If part 11 is `ga` but `inventory_kind` is `seated`, no record names the seats of this buyer. If part 11 is a digest but `inventory_kind` is `ga`, the pool does not sell seats. In both cases do not promise a seat, and escalate it as a data defect.
  For another kind of claim, an unknown state or a pool of another organizer, escalate it as a data defect.
- **`STOP: the owner is missing or is another order`.** Use [the section about the payment of another order](#payment-operation-of-another-order-tkt-586).
- **`STOP: the buyer of the payment is missing or is another buyer`.** A data defect. With a missing buyer, the provider can refund the money, and then the Payments journal refuses the fact of the refund, so the order never finishes. With another buyer,
  the records would name two buyers for one order. Run this query in the Payments database. Parts 1, 2 and 6 of `order_input` are the order id, the organizer and the digest of the key:

  ```sql
  SELECT 'payment' AS record, coalesce(status, 'no result') AS state, coalesce(fact_id::text, 'missing') AS fact_id, occurred_at,
         request_amount AS amount, request_currency AS currency, coalesce(encode(sha256(convert_to(buyer_id::text, 'UTF8')), 'hex'), 'missing') AS buyer_sha256,
         encode(sha256(convert_to(idempotency_key, 'UTF8')), 'hex') AS key_sha256
  FROM payment_operations WHERE organizer_id = '<organizer-id>'
    AND (order_id = '<order-id>' OR encode(sha256(convert_to(idempotency_key, 'UTF8')), 'hex') = '<key-sha256>')
  UNION ALL
  SELECT 'journal', fact_type, fact_id::text, occurred_at, amount, currency, encode(sha256(convert_to(buyer_id::text, 'UTF8')), 'hex'), NULL
  FROM journal_entries WHERE organizer_id = '<organizer-id>' AND payload->>'order_id' = '<order-id>'
  ORDER BY record DESC, occurred_at;
  ```

  Compare each `buyer_sha256` with part 9 of `order_input`, the buyer of the reservation. The `journal` rows show the buyer that Payments recorded for each fact. Then escalate with this result. Do not change a buyer in a record.
- **Another STOP about the data of the payment:** `the result has no valid fact id`, `the payment has no valid bind time`, `the payment has another amount or currency`, `more than one payment names this order`, `the Payments journal does not have exactly the entries that this payment must have`,
  `no payment has this key, but another record names this order or this key` or `the result and the provider evidence contradict, or are unknown`. First run the same query. The `journal` row with the result of the charge (`payment.captured`, `payment.declined`, `payment.timeout` or `payment.invalid_instrument`)
  has the fact id, the time, the amount and the currency that the `payment` row must have. A `captured` payment also has a `payment.authorized` row with the same time, amount and currency. Only a completed refund has a `payment.refunded` row.
  Any missing or added row gives the STOP about the entries. If no `payment` row has this key, read the compensation records with the query above.
  A `payment.refunded` row says that the money already went back, also when no refund record exists or when the refund record has no result: Payments writes this row before the result. Do not send a second refund.
  If the rows look complete, the id of a row can be wrong, or a row of another order can have an id of this payment. Then open the payment at the provider, find out if it is captured or refunded, and escalate.
- **`STOP: the order id is the nil UUID`.** A nil id does not identify an order, so nothing proves which order this is or which payment it owns. Escalate it as a data defect.
- **`STOP: the organizer or the buyer is the nil UUID` or `STOP: the Payments journal does not support this currency`.** The Payments journal refuses a fact with a nil fact id, organizer or buyer, or with a currency that it does not support. Recovery needs such a fact to refund an order,
  to fail it, or to complete a zero total. Escalate it as a data defect. The supported currencies are in `SupportedCurrencies` (`services/payments/internal/store/store.go`), today only `EUR`. When that set changes, change the first query too.
- **`STOP: no order has this id` or `STOP: the order is not parked`.** Compare the id with `list-parked`. If the order is not in that list, there is nothing to unpark. For an order that is not parked, the result shows the present `status`.
- **`STOP: this status must not have a terminal_outcome`.** An order parks like this when recovery wanted to release the claim, but the claim was confirmed or the payment belongs to another order. First read `last_error` in `list-parked`: it tells which one.
  Then read the payment and the claim (queries 2 and 3 of [the same section](#payment-operation-of-another-order-tkt-586)). A `confirmed` claim counts as sold, but the outcome says that no payment was captured.
- **`STOP: release_pending without a known terminal_outcome` or `STOP: recovery cannot claim this status`.** The service of this revision does not write such a record on a parked order. Read the payment and the claim (queries 2 and 3 of the same section), then escalate it as a data defect.
- **`STOP: this order already has an order.completed fact`.** Checkout and recovery write this fact after Inventory sold the seats and before the order is `completed`. Thus the buyer normally paid and owns the seats, but has no tickets, because
  an outage stopped the last step. Do not refund the order and do not release its seats. First read the facts with the query of the next case. Then read the payment and the claim (queries 1 to 3 of [the same section](#payment-operation-of-another-order-tkt-586); query 1 gives the values for the other two),
  and the compensation records with the query above. If the claim is `confirmed`, the payment is `captured` or the total is zero, and no compensation record exists, the sale is good: escalate it, so that the order is completed by hand.
  Any other combination is a data defect: escalate it with the results.
- **`STOP: a fact or a completion event of this order contradicts the order`.** A fact names another buyer, amount or currency, has an impossible time, or says that the order failed, but its status does not. Or the order already has a completion event,
  so Access can already have made its tickets. First read them in the Commerce database, and compare each `buyer_sha256` with the last column:

  ```sql
  SELECT f.fact_type AS record, f.occurred_at, f.amount, f.currency, encode(sha256(convert_to(f.buyer_id::text, 'UTF8')), 'hex') AS buyer_sha256,
         r.total_amount, r.currency AS order_currency, o.status, encode(sha256(convert_to(r.buyer_id::text, 'UTF8')), 'hex') AS order_buyer_sha256
  FROM orders o JOIN reservations r ON r.id = o.reservation_id JOIN order_facts f ON f.order_id = o.id AND f.organizer_id = r.organizer_id
  WHERE o.id = '<order-id>'
  UNION ALL
  SELECT 'completion event', e.created_at, NULL, NULL, NULL, r.total_amount, r.currency, o.status, NULL
  FROM orders o JOIN reservations r ON r.id = o.reservation_id JOIN completion_outbox e ON e.order_id = o.id
  WHERE o.id = '<order-id>';
  ```

  Then read the payment and the claim (queries 2 and 3 of [the same section](#payment-operation-of-another-order-tkt-586)), and escalate it as a data defect. Do not change a fact.
- **`STOP: zero total without its order.created fact`.** No record shows that checkout promised this sale. Nothing was charged if there is no payment. Read the claim ([query 3](#payment-operation-of-another-order-tkt-586)). A `held` claim expires and gives its seats back without your help.
  A `finalizing` or `confirmed` claim contradicts the missing fact, because checkout writes the fact first.
- **An `open_paid` order with `no_operation` and a `held` or `finalizing` claim (row 4).** Nothing was charged. While the order is parked, a repeated checkout cannot charge the buyer. An unpark removes this protection: a repeat before recovery can then charge the buyer and
  sell the seats. Thus keep the order parked. A `held` claim expires and gives its seats back without your help. After that, the claim query says `gone`, and the unpark is permitted. A `finalizing` claim never expires, keeps its seats, and no command releases it (TKT-700):
  first make sure that Payments still has no payment for this order (step 2), tell the buyer that nothing was charged, and escalate the seats.
- **A `release_…` order with another payment case.** Compare the payment with the provider first. If the claim is `finalizing`, it never expires, keeps its seats, and no command releases it (TKT-700).
- **A `compensate` order with a `confirmed` claim.** The seat is sold, and an unpark can refund it. First find out if the buyer has the ticket.

**Step 5. Unpark, then look.** If more than two minutes passed since `read_at`, run the claim query again. Check that the three results show the same `order_id`, and use this id in `unpark-order`. A park shows in `list-parked` at once.
A retry does not show there until the tenth failed attempt: the query of the order then says `STOP: the order is not parked` and shows the present `status`, `recovery_attempts` and `last_error_class`.

### Refused payment token (TKT-661)

The code that reads this outcome, and the test of each reader, are in [ADR-032](../adr/ADR-032-stripe-behind-the-psp-port.md#payment-outcomes-and-their-readers-tkt-717).

`terminal_outcome=invalid_instrument` means that Payments refused the payment token and recorded the refusal. While
such an order is `release_pending` and not parked, recovery finishes it: it reads the operation again, releases the
hold, journals `order.failed` and sets the status `invalid_instrument`. That status is terminal and needs no action.
If Inventory answers that the claim is confirmed, the order parks as `reconciliation_required` and keeps the outcome.

**Before you unpark such an order, use this table.** It also applies after you correct a lookup fault, and to an order
that parked before Commerce had this state. `list-parked` gives the status and the `terminal_outcome`. Query 1 of
[the next section](#payment-operation-of-another-order-tkt-586) gives the organizer.
[The claim rule](#claim-rule-before-an-unpark-tkt-710) must also permit the unpark.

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
FROM (SELECT 'exchange-charge:' || '<exchange-id>'::uuid AS k) c;
```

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
| `created`, `payment_unknown` or `reconciliation_required`, no `terminal_outcome` | `invalid_instrument` | If the claim rule permits it, run `unpark-order`. Recovery records the outcome, releases the hold and finishes the order. For `reconciliation_required`, do this only with a Commerce build that has TKT-707 and a Payments build that has TKT-661 or later ([how to test](payments.md#deployment-and-rollback-with-refused-payment-tokens-tkt-661)). |
| `release_pending`, `terminal_outcome=invalid_instrument` | `invalid_instrument` | If the claim rule permits it, run `unpark-order`. Recovery releases the hold and finishes the order. |
| Any other combination | | Do not unpark. Reconcile by hand. |

Three examples of the last row:

- The operation has no result (`status` is NULL). Payments refused the token but did not record it, for one of these
  reasons: its build is older than TKT-661 (with Stripe, older than TKT-687); there was an earlier attempt under the
  same key; a status call reached the provider step first; the connection to Stripe sent the charge again; or the
  write failed. Recovery asks for the provider status, which normally proves nothing after a refused token, so the
  order would park again. Its `last_error` normally says `provider status "unknown" proves nothing; retrying` with the
  fake provider, and `psp status: provider state unresolved; compensation stays bound` with Stripe.
- The order is `release_pending` with another outcome or none. Recovery finishes with the outcome of the order and does
  not correct it from the operation.
- The order is `reconciliation_required` and has a `terminal_outcome`, for example because Inventory answered that the
  claim is confirmed. Recovery cannot record an outcome again. After ten attempts with the same refusal, the order parks
  again with the `last_error` `record terminal outcome: order changed state during recovery`.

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

1. In the Commerce database, the organizer, the hold and the digest of the key of the order. This query does not show the
   key, because a buyer chooses it:

   ```sql
   SELECT o.id, r.organizer_id, r.hold_id,
          encode(sha256(convert_to(o.idempotency_key, 'UTF8')), 'hex') AS key_sha256
   FROM orders o JOIN reservations r ON r.id = o.reservation_id WHERE o.id = '<order-id>';
   ```

2. In the Payments database, the owner, the `status` and the `provider_state` of the operation. Put `key_sha256` of
   query 1 in place of `<key-sha256>`:

   ```sql
   SELECT order_id, status, provider_state FROM payment_operations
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

#### The operation has no valid order id

A `last_error` that ends with `the operation has no valid order id` has two possible causes: Payments is
older than Commerce, or the stored owner is NULL. No money moved and no seat was released on that
answer. The order kept its status and parked after ten attempts. One procedure covers both causes:

1. Deploy the Payments build that sends the owner.
2. Run `list-parked`. The candidates are the orders whose `last_error` ends with that text.
3. For each candidate, read its organizer, its hold and the digest of its key in the Commerce database (query 1 above).
4. Read the owner and the result of the operation in the Payments database (query 2 above), and the claim in the
   Inventory database (query 3 above).
5. A NULL owner, the nil UUID, the id of another order or a missing operation row needs a manual reconciliation. If the
   owner is the order's own id, run `unpark-order` only when
   [the claim rule before an unpark](#claim-rule-before-an-unpark-tkt-710) permits it. That rule reads the three records
   again, directly before the unpark. If the `status` of the operation or the `terminal_outcome` of the order is
   `invalid_instrument`, [the table for a refused token](#refused-payment-token-tkt-661) must also allow it.

#### Deployment and rollback order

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

**Rollback of Commerce.** The target must contain TKT-586. The Down of migration 0029 refuses while an order carries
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

   If a later step needs the key itself, read it [as hex](#read-a-checkout-key).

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
   | `status` is NULL, `has_reference` is `t` | A status call reads the payment at Stripe, at any age. It sends no create. | If the order is not parked, wait for recovery. If it is parked, do not unpark it: [the claim rule](#claim-rule-before-an-unpark-tkt-710) refuses a payment without a result. Continue with step 5. |
   | `status` is NULL, `has_reference` is `f` | A status call would have to send the create again. When the limit is past, Payments answers a status call with 409 `status replay window expired; manual reconciliation required`. If a completed refund or void exists, Payments answers with it first, at any age, but only when the call reaches Payments. With the fake provider, `PAYMENTS_STATUS_REPLAY_RETENTION=0` means no limit, not a limit of zero. | If the order is not parked, wait for recovery. When the limit is past, recovery parks two kinds of order as `reconciliation_required`, with the text of that 409. **`created` or `payment_unknown`:** Commerce reads the operation and compares the limit with its own clock. It parks the order without a status call, also when a completed refund or void exists. **`reconciliation_required`, or a paid `confirmation_pending` order after Inventory refused the confirmation:** Commerce sends the status call without this check, and parks the order if the answer is the 409. If the order is parked, do not unpark it: [the claim rule](#claim-rule-before-an-unpark-tkt-710) refuses it before and after the limit. Continue with step 5. |

   **The procedure for a result.** `captured`: read the Commerce order `status` and its parking marker together; the
   marker alone does not tell what recovery does. An order in `created` or `payment_unknown` goes on to confirmation.
   An order in `reconciliation_required` (for example, recovery parked it because the limit was past) goes to compensation, and
   a proven capture is submitted for a **refund**. `invalid_instrument`: use
   [the table for a refused token](#refused-payment-token-tkt-661). `declined` or `timeout`: no money moved, and recovery
   releases the hold. If the order is parked, apply [the claim rule](#claim-rule-before-an-unpark-tkt-710) before
   `unpark-order`, for each of these results.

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
2. Read `settling` in `list-wedged-exchanges`. If it is `YES` and less than five minutes old, wait: a charge can be at the
   provider now. `unwind-exchange` has the refusal `settlement in flight` for this time. It asks Payments first, so an
   exchange that has an operation normally gets `indeterminate` or `money moved` also in these five minutes. After five
   minutes, the marker decides nothing. That is not a permission to unwind.
3. Read the operation with [the query of step 3 above](#read-an-expired-operation), with
   [the digest of the exchange charge key](#read-an-exchange-charge-key) and the organizer of the listing. `order_id` is
   the source order, and `request_amount` is the difference that the upgrade charges. Read it again before each decision.

   | The row | Action |
   |---|---|
   | `status` is `captured` | A late result arrived, and the 409 does not apply any more. One repeat of the same exchange request, with the same key and the same payment token, gets this result from the record and can finish the exchange. If it answers `exchange target is unavailable`, use the row `money moved` of [the refusals](#wedged-exchange-operator-unwind). |
   | `status` is `invalid_instrument`, `declined` or `timeout` | No repeat helps. Read [Stripe refusals](payments.md#stripe-refusals-tkt-687). |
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

Reading the state of an outstanding reversal:

```sql
-- outstanding obligations, newest first
SELECT id, order_id, tickets_voided_at IS NOT NULL AS voided,
       capacity_returned_at IS NOT NULL AS capacity_back,
       reversal_attempts, reversal_next_attempt_at, reversal_parked_at, reversal_last_error
FROM order_refunds
WHERE status='completed'
  AND (tickets_voided_at IS NULL OR capacity_returned_at IS NULL)
ORDER BY created_at DESC;
```

| State | Means |
|---|---|
| `voided=f`, attempts rising, `parked_at` null | Ticket voiding is outstanding. Read the downstream status in the Commerce WARN `reversal obligation not discharged` for this `operation_id`. `503`: Access has not issued the tickets yet; status `0` with an error: Access is unreachable. Both retry on backoff; nothing to do. `409`: an exchange shortage (TKT-527) or refund-ID reuse; retries cannot succeed, and the row parks. |
| `voided=t`, `capacity_back=f`, `parked_at` null | The tickets no longer admit; the seat has not come back. Under-selling, which is the safe direction. Retrying. |
| `parked_at` set | **The runner has given up** after `reversal_attempts` reached 10 without progress. `reversal_last_error` says which half kept failing. This needs a human. |
| Both timestamps set | Complete. The row is no longer claimed or scanned. |

**A parked row is almost always a seated partial return.** Inventory refuses to return part of a
seated claim — nothing associates an issued ticket with a seat identity, so no subset of seats can be
derived (TKT-164) — and no number of retries changes that. The buyer has their money and the tickets
are void; only the seat is stuck. Unparking has no operator command yet (TKT-146, which owns the same
gap for parked recovery orders).

**Attempts reset on progress.** An outage of any length costs one attempt per pass while nothing
moves, and the first discharged obligation restores the full budget — so a long outage does not park
refunds that are recovering.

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

**Two commands, and the second refuses more often than it acts:**

```
commerce list-wedged-exchanges
commerce unwind-exchange <organizer-id> <exchange-id> "<reason>"
```

`unwind-exchange` needs `DATABASE_URL` set to the intended Commerce database, `PAYMENTS_URL`, and
the dedicated `PAYMENTS_INTERNAL_TOKEN`. The token must have at least 32 bytes and must differ from
`INTERNAL_SERVICE_TOKEN`. There is no fallback to the shared token. At startup, before it opens the
database, the command checks three settings: `PAYMENTS_URL` is an absolute `http` or `https` base URL
with a host name, no query and no `#`; the token is valid; and `DATABASE_URL` is not empty. It refuses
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
column, and **confirm in inventory that the target claim is terminal before unwinding**. The command
cannot check this for you, and it will happily unwind a healthy exchange.

**`settling=YES` means wait.** The exchange passed inventory's finalize, which is the moment it stops
being wedged and becomes able to move money, so `unwind-exchange` refuses it — for **five minutes**
from the timestamp shown. After that the marker stops vetoing and payments' own records decide, which
is what keeps a settlement that failed outright from stranding the order forever. An exchange that
genuinely moved money is still refused, ageing or not.

A marker much older than the window is not "now safe" — it is a settlement that crashed after
finalize, or one whose charge was refused or declined. Read the timestamp and check payments before
unwinding. If the operation has no result, a retry of the buyer's request may still complete it, but only
inside the configured charge window (`PAYMENTS_STATUS_REPLAY_RETENTION`, at most 23 hours with Stripe). As soon as a
retry gets the coded 409 `exchange charge can no longer be sent; manual reconciliation required`, stop the retries, also
with a shorter window, and use [Charge window expired](#charge-window-expired-tkt-703). If the operation is resolved without a capture (`invalid_instrument`, `declined` or `timeout`), no retry helps:
stop the retries, keep the binding and the target, and read
[Stripe refusals](payments.md#stripe-refusals-tkt-687).

**What `money=` in the listing means.** `impossible` means no provider call can have been made — the
basis is persisted *before* the provider is called, so an exchange with no basis never reached
payments, and an even exchange calls nobody. `possible` means only that a call could have been made;
`unwind-exchange` then asks payments and refuses if it was.

**The refusals, and where each one sends you:**

| Refusal | Meaning | What to do |
|---|---|---|
| `money moved` | payments records a provider movement for this exchange | **Stop.** The buyer paid. Compensating them is a product decision, not an unwind — see below. |
| `settlement in flight` | the exchange passed inventory's finalize within the last five minutes and may be at the provider right now | **Wait and re-run.** Past the window the marker stops vetoing and payments decides; a marker much older than that means a settlement crashed after finalize, so check payments before acting. The command asks payments first, so an exchange that already has an operation normally gets `indeterminate` or `money moved` instead, also inside the window. It can also be a refused or declined charge: see the row `indeterminate`. |
| `indeterminate` | payments could not be asked, or gave no clean answer | Fix why payments could not answer, then re-run. **Do not** treat an unanswered question as a no. If payments answers with a resolved operation without a capture, a re-run does not help: stop the retries, keep the binding and the target, and read [Stripe refusals](payments.md#stripe-refusals-tkt-687). |
| `settled` | the exchange settled; it is not wedged | A settled exchange's remaining obligations belong to the sweep above. If Access refused its switch because a source ticket was already admitted, use [Settled exchange without a ticket switch](#settled-exchange-without-a-ticket-switch-tkt-498). |
| `not found` | no such organizer/exchange pair | Check the ids against the listing. |

**If the exchange has a recorded nonzero delta, the Payments lookup must return the endpoint's exact
404 before Commerce can unwind:** `{"error":"operation not found"}` for an upgrade, or
`{"error":"refund leg not found"}` for a downgrade. Commerce refuses an unresolved operation, a
declined operation, an uncompleted refund leg, and an unavailable or inconclusive answer. This is a
deliberate under-approximation. A wedge remains visible and reversible, while deleting a charged
buyer's binding removes evidence needed for recovery. If the exchange has no recorded basis or its
delta is zero, Commerce uses local evidence. The command still checks its three settings before it
opens the database.

**`the operation belongs to another order`** in an indeterminate refusal means that Payments stored the
charge key `exchange-charge:<exchange-id>` for an order that is not the source order. No command finishes
this exchange, and a repeat does not help. Read
[the digest of the exchange charge key](#read-an-exchange-charge-key), not of the source order's key. With
that digest, compare the owner in Payments with the source order
([query 2](#payment-operation-of-another-order-tkt-586)) and reconcile by hand.

**A charged buyer of an UNSETTLED exchange is NOT compensated by this command, by design.** It
refuses and leaves everything intact. Choosing between refunding them and re-selling them a target
has not been decided (ADR-039 §2: an exchange has no safe partial state). If you hit this, the exchange row still carries
what the buyer was charged, which is what makes a manual resolution possible at all.

**After a successful unwind** the binding is gone: the source order can be exchanged again **with a
new idempotency key** (the old one derives the same exchange id) and can be refunded. Inventory is
untouched — the old target claim stays terminal and the source line's capacity was never released,
so nothing is oversold.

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
   Commerce checks replacement-ticket issuance before it sends a replacement refund (see
   [Replacement refunds](#replacement-refunds-of-an-abandoned-exchange)).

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
  `exchange-charge:<exchange-id>` for an order that is not the source order. No command finishes this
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
| `REFUSED: payments evidence for exchange … needs reconciliation first` | The delta charge or the downgrade refund does not match the exchange, a refund of the replacement completed, or Payments holds a leg for a pending refund of the replacement. | Reconcile by hand. Money can have moved on the replacement through the TKT-586 checkout-key alias, when an older checkout order used the replacement's key. Do not abandon until it is understood. |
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

- **After the abandonment starts**, the replacement order cannot bind or replay a refund. A staff
  refund answers `409 only a completed order can be refunded`, and a cancellation run reports
  `not_refundable`.
- **After the abandonment starts**, the replacement order cannot bind or replay a void either. A
  staff void answers `409 only a completed, unexchanged order can be voided`, and a cancellation run
  reports `refund_refused`. An existing void row stays as history.
- **A refund of an exchange replacement whose switch Commerce has not recorded reaches Payments only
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
  tickets, a refund of the replacement, or a downgrade that takes the replacement as its source, can still
  draw on the captured money of such an older order. Before either one, when the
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
also return a staff 502 on an exchange replacement refund before that request calls Payments.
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
