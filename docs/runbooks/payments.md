# Payment operations and journal keys

Local Compose procedures. Run commands from the repository root. Configuration comes from
[configuration](../configuration.md); safety and approval rules remain in [AGENTS.md](../../AGENTS.md).
Load only the section needed for the operation. Historical examples retain their ticket IDs.

## Event-cancellation bulk refunds (TKT-159)

Refunds every completed, not-fully-refunded order on one slot, with a per-order outcome. Internal
and on demand — it does **not** require the slot to be in a cancelled state, and never reads catalog.

Base Compose publishes no Commerce port to the host. Run curl in a throwaway, digest-pinned curl
container on the `ticketing_default` network, and use the Commerce service address
`http://commerce:8080`. The image runs curl as its entry point. Set `INTERNAL_SERVICE_TOKEN` (the
Commerce shared internal credential), `ORGANIZER_ID` and `SLOT_ID` in your shell.

**Before you start a run, check the older orders of the slot.** Before TKT-586, recovery could complete an order on the
payment of another order. A run refunds such an order without a question, and the money comes out of the payment of the
other order. Use "Find the older orders" in
[Payment operation of another order](order-recovery.md#payment-operation-of-another-order-tkt-586), and check each
completed candidate with this `slot_id`. If the owner in Payments is not the order itself, do not start the run.
Reconcile that order by hand first.

```bash
CURL_IMAGE=curlimages/curl:8.23.0@sha256:3fb7e13e5d179a845c97d78204f3f1064d1907037f26a3ebf91710571151fd93

# Start a run. The Idempotency-Key is required. The same key and request replay the same run.
printf 'X-Internal-Token: %s\n' "$INTERNAL_SERVICE_TOKEN" |
  docker run --rm -i --network ticketing_default "$CURL_IMAGE" \
    -q --silent --show-error --fail-with-body --noproxy '*' --header @- \
    --header "Idempotency-Key: cancel-$SLOT_ID-1" \
    --header 'Content-Type: application/json' \
    --data '{"organizer_id":"'"$ORGANIZER_ID"'","actor":"ops@example.test","reason":"event cancelled"}' \
    --write-out '\nHTTP %{http_code}\n' \
    "http://commerce:8080/internal/slots/$SLOT_ID/cancellation-refunds"

# Read the report. Set RUN_ID to the run_id of the start response. For the next page, also set
# AFTER_ORDER_ID (see below); leave it unset for the first page.
printf 'X-Internal-Token: %s\n' "$INTERNAL_SERVICE_TOKEN" |
  docker run --rm -i --network ticketing_default "$CURL_IMAGE" \
    -q --silent --show-error --fail-with-body --noproxy '*' --header @- --get \
    --data-urlencode "organizer_id=$ORGANIZER_ID" \
    ${AFTER_ORDER_ID:+--data-urlencode "after_order_id=$AFTER_ORDER_ID"} \
    --write-out '\nHTTP %{http_code}\n' \
    "http://commerce:8080/internal/cancellation-refunds/$RUN_ID"
```

For local work with the opt-in `compose.direct-ports.yaml` overlay, you can run the same curl
options on the host instead, with `-q` still first, and the address
`http://127.0.0.1:${COMMERCE_PORT:-8092}`.

The credential:

- The shell builtin `printf` writes the header to curl's standard input (`--header @-`), so the
  token is in no command line, and it is not in the container's environment or configuration.
- `-q` (`--disable`) must be the first option. Curl then ignores a curl configuration file
  (`.curlrc`), which can turn on redirects or verbose output that forward or print the token.
- `--noproxy '*'` sends the request directly to Commerce, also when proxy settings are present.

The answer: `--write-out` prints `HTTP <status>` on the last line. `--fail-with-body` makes curl exit
`22` on a status of 400 or more, and still prints the body. Read curl's exit status with `echo $?`
directly after the command. Use a success body (`201`, `200` or `202` below), or end pagination,
only when curl exits `0` **and** prints that status. Curl can print a success status and still exit
with a different code when the transfer of the answer fails. The body can then be incomplete, for
example without its cursor: send the same request again. For any other status, including a
redirect, stop: the answer is not from this procedure.

- **Start.** With exit `0`, `HTTP 201` is a new run, and `HTTP 200` is a replay: a run with this key
  and request exists, and the body describes it. `HTTP 409` is the same key with a different
  request. Record `run_id` only from a `201` or `200` body with exit `0`.
- **Report.** With exit `0`, `HTTP 202` means that the run is still going. The body has the counts
  and no order rows. Wait, then read the report again. With exit `0`, `HTTP 200` means that the run
  is complete, and the body has the order rows.
- **Not found.** `HTTP 404` from the start means that the credential is wrong. `HTTP 404` from the
  report means one of these: the run does not exist, the organizer is wrong, or the credential is
  wrong. Commerce gives the same answer for all three.
- **Pages.** Apply this rule only to an `HTTP 200` report with exit `0`. If the page does not
  contain the order and returns `next_after_order_id`, set `AFTER_ORDER_ID` to that value and read
  the report again. Repeat until you find the order or an `HTTP 200` page with exit `0` returns no
  cursor.

Reading the outcomes:

| Outcome | Means |
|---|---|
| `refunded` | This run returned the money **and** the tickets are void **and** the seat is back. |
| `already_refunded` | The order was already fully refunded, with every obligation discharged. No provider call was made. |
| `failed` + `reversal_outstanding` | The money is back but a reversal is not done. `money_refunded`/`tickets_voided`/`capacity_returned` say which half. Inventory releases seats only when one return covers the entire seated claim and the claim has zero quantity already returned. An order refunded in parts stays outstanding for capacity. This includes a cancellation refund of the remainder after a partial staff refund. |
| `failed` + `no_captured_money` | A zero-price (comped) order. It has no money leg — and therefore got **no reversal at all**, so its tickets still admit. |
| `failed` + `refund_refused` / `unavailable` / `not_refundable` / `internal` | The refund did not happen. Failures are terminal **for that run**; retry by starting another run, which is safe. For an exchanged order, another run does not help: see below. |

**`not_refundable` can mean an exchanged order (TKT-734).** An exchange has an original order A and a replacement order B. When both
are for the cancelled slot, both are in the report. Read `failure.reason`:

- B has the reason `this order is the replacement of an earlier exchange; Commerce cannot refund it, follow the manual refund procedure`.
  The buyer is still owed the money of B, its tickets stay valid and its seats stay taken. Use
  [Refund an exchanged order by hand](order-recovery.md#refund-an-exchanged-order-by-hand).
- A has the reason `only a completed order can be refunded`. Do not refund A separately: the procedure for B returns the money of both.
- B has the reason `only a completed order can be refunded: its exchange is being abandoned` when somebody started to
  [abandon the exchange](order-recovery.md#settled-exchange-without-a-ticket-switch-tkt-498). Continue that procedure.
- B has the same reason as A when an older version exchanged B again. No procedure exists for that: ask the platform owner.

`incomplete_at_enumeration` on the report is the count of orders that existed on the slot at the run's
cutoff but were not completed, so this run could not refund them. Non-zero means a later run may owe
somebody money.

Tuning: `CANCELLATION_REFUND_INTERVAL` (default `10s`) and `CANCELLATION_REFUND_BATCH` (default `8`).
The batch bounds one claim and, through it, the lease.

Why a second run cannot double-refund, and why the refund key ignores the run:
[ADR-040](../adr/ADR-040-event-cancellation-bulk-refund-runs.md) §3.

## Deployment and rollback with refused payment tokens (TKT-661)

**Commerce in these steps.** A change of Commerce between a build with TKT-699 and one without it is not possible with kept data:
recreate the stack ([the TKT-699 rule](../development.md#commerce-and-inventory-on-kept-data-tkt-699)). A change of Payments alone is not affected.

The code that reads this outcome, and the test of each reader, are in [ADR-032](../adr/ADR-032-stripe-behind-the-psp-port.md#payment-outcomes-and-their-readers-tkt-717).

Payments records a refused payment token as the result of the operation, with the status `invalid_instrument`. This
is a refused operation. An older Payments build does not know that status, and answers **200** to a replay of the
charge. This table gives the result of each pair of builds.

- **Old** is a build from before TKT-586: `git merge-base --is-ancestor 882b32ae <build>` exits 1.
- **TKT-586** is a build that contains TKT-586 and not TKT-661.
- **TKT-661** for Commerce is a build with the capture check of the charge answer. The
  [Commerce procedure](order-recovery.md#deploy-commerce-with-the-refused-token-state-tkt-661) identifies it. For
  Payments, it is a build that records refused tokens:
  `git grep -q invalid_payment_token <build> -- services/payments/internal/api/server.go` exits 0.

These tests read a source revision. **Test the containers that run** with the commands below, because a start can
keep an older image. `compose` is the function of the Commerce procedure. The first command prints 0 for a Commerce
from before TKT-661, and the second prints 0 for a Payments from before TKT-661. A missing container also gives 0:

```bash
docker cp "$(compose ps -q commerce)":/app - | grep -ac 'internal/peerevidence/charge\.go'
docker cp "$(compose ps -q payments)":/app - | grep -ac invalid_payment_token
```

| Commerce | Payments | Result |
|---|---|---|
| TKT-661 | TKT-661 | The target. A refusal that Payments records ends the order. |
| TKT-661 | TKT-586 | Safe, also with refused operations. Payments records no new refusal, so an order with a refused token parks. For an operation that is already refused, Payments answers 200 with the status `invalid_instrument`. Commerce takes only `captured` as a payment, so it completes no order and no exchange upgrade. Recovery reads the stored status and finishes the order. **With Stripe, forbidden while a refused operation exists:** the status call of that Payments sends the create again, after Commerce released the seats. |
| TKT-586 | TKT-661 | Commerce takes no refusal for a payment, but refused orders need an operator. The buyer gets the coded 400 after the release, but recovery does not know the status and parks the order. This is also true for an order that is already `release_pending` with the outcome `invalid_instrument`. A replay for an order with the status `invalid_instrument` gets 409 `hold expired`. After the upgrade, use [the table for a refused token](order-recovery.md#refused-payment-token-tkt-661). |
| TKT-586 | TKT-586 | Safe only with no refused operation. **Forbidden while one exists:** Commerce reads only the 200. An order or an exchange upgrade completes with no money taken. |
| TKT-586 or TKT-661 | Old | Not a target. Payments does not name the owner of an operation, so recovery parks each order that needs the read. With Commerce TKT-586 and a refused operation, the forbidden case of the row above applies too. |
| Old | Any | **Forbidden as a target, also with no refused operation.** Recovery has no owner check, and it can act on the payment of another order. |

An older Payments build can leave an operation without a result. A new charge under that key is a second attempt, so
Payments does not record its refusal. It answers 500, and Commerce keeps the hold (TKT-687).

**A Commerce build with TKT-707 uses the TKT-661 rows, and finishes more orders.** Recovery then also ends an order when
the provider status gives the recorded refusal. Thus it can finish a parked `reconciliation_required` order that has a
claim that Inventory can release. If the order already has a `terminal_outcome`, it also needs a Commerce build with
migration 0031 or later. It needs a Payments build with TKT-661 or later, because the
status call of a TKT-586 build does not report the refusal. In a Commerce build with TKT-661 and without TKT-707,
recovery ends a `created` or `payment_unknown` order that has no `terminal_outcome` as refused only when the operation
read shows the refusal. It retries a `reconciliation_required` order with a refused operation until the order parks
again, so do not unpark that order there. Test the source revision of the Commerce build. The change is in two
functions, and the build needs both:

```bash
dir=services/commerce/internal/recovery
git show <build>:$dir/clients.go | sed -n '/^func consistentStatus/,/^}/p' | grep '^[[:space:]]*case "declined", "timeout", "voided", "invalid_instrument":$'
git show <build>:$dir/runner.go | sed -n '/) actOnProviderStatus/,/^}/p' | grep '^[[:space:]]*case "declined", "timeout", "invalid_instrument":$'
```

Each of the last two commands must print exactly one line. For any other result, do not unpark a
`reconciliation_required` order on that build.

The binary has no mark for this change. If you do not know the source revision of the running Commerce, first build and
replace it from a revision that passes this test, with steps 1 to 3 of the
[Commerce procedure](order-recovery.md#deploy-commerce-with-the-refused-token-state-tkt-661).

**A Payments build with TKT-687 uses the TKT-661 rows.** It also answers a refused token with a 400 only when it recorded
the refusal, and it marks an operation before a status call. This command must not print 0 for such a build. It finds
the build, not a second process, and a missing container also gives 0:

```bash
docker cp "$(compose ps -q payments)":/app - | grep -ac "interval '1 microsecond'"
```

**Only one Payments process may run at a time**, in a deployment and in a rollback. An older process sends a status call
without the mark, and that call can create a payment after a recorded refusal. `up` stops the old container before it
starts the new one. Do not scale Payments, and do not start a second copy by hand.

**Do not change the provider, or its account, on a retained Payments database.** The new provider does not know the
attempts of the old one, so its answer about an older operation proves nothing.

### Deploy

From a build before TKT-586, first deploy TKT-586 in
[its own order](order-recovery.md#deployment-and-rollback-order).

1. Deploy Commerce first, with
   [its procedure](order-recovery.md#deploy-commerce-with-the-refused-token-state-tkt-661). Do all four steps. They
   check that the capture check runs, and that the old Commerce process and its requests ended. The
   [TKT-699 rule](../development.md#commerce-and-inventory-on-kept-data-tkt-699) applies to this step.
2. Then deploy Payments, from a checkout with no local change:

   ```bash
   compose build payments-migrate payments
   compose up -d --wait payments
   ```

3. Test the Payments container that runs, with the `interval '1 microsecond'` command above. If it prints 0, a Payments
   from before TKT-687 runs. Correct the checkout, and do step 2 again. The `invalid_payment_token` command is not
   sufficient: a TKT-661 build passes it too.

### Roll back

**Payments alone** can go back while Commerce stays at TKT-661 or later. Do not go back past TKT-586. Test the
Commerce container that runs first: the `peerevidence/charge` command above must not print 0. With the fake provider,
then do step 2 of "Deploy" from the checkout of the target. **With Stripe, use this procedure:**

1. Stop Payments:

   ```bash
   compose stop payments
   ```

2. Do step 3 of the joint rollback below. Continue only when the query prints `0`. A stopped process can leave a refusal
   that still commits, and the target could send the payment again before that.
3. If the target is from before TKT-661, also count the refused operations, with the command in step 4 of the joint
   rollback below. If it does not print `0`, do not start that target: use a TKT-661 build or roll forward. A TKT-661
   target does not need this count.
4. Test if the target contains Payments migration 0008 (TKT-702):

   ```bash
   git cat-file -e <target>:services/payments/internal/store/migrations/0008_operation_provider_key.sql && echo contained
   ```

   If it prints `contained`, go to step 5. If not, count the open operations with a stored Stripe key:

   ```bash
   compose exec -T postgres psql -U postgres -d payments -Atc \
     "SELECT count(*) FROM payment_operations WHERE status IS NULL AND provider_idempotency_key IS NOT NULL"
   ```

   Continue only when the query prints `0`. For any other result, do not start that target: roll forward. An older build
   sends Stripe the raw key for such an operation, and that can create a second PaymentIntent. Do not wait for `0`:
   recovery can finish an order and leave its operation open.
5. If the target has no charge window (TKT-703), [read the age](#read-the-age) of the open operations. Its table decides
   if Commerce can run. This command tells you if the target has the window:

   ```bash
   git grep -q charge_window_expired <target> -- services/payments/internal/api/server.go && echo guarded
   ```

6. Start the target, from its checkout with no local change. Commerce runs during this procedure, so keep this order:

   1. Build the target:

      ```bash
      compose build payments-migrate payments
      ```

   2. If the target is not guarded, read the age again. If the deadline is reached, stop Commerce or roll forward, unless
      the owner accepted the age exposure in writing.
   3. Start it:

      ```bash
      compose up -d --wait payments
      ```

The schema stays at its newest version, and the `payments-migrate` of an older target accepts it. Do not run the Down
of 0008 or 0009. A target without migration 0009 records no settlement plan and no fact for a capture that a status
call proves. After the next deployment, [settle those captures](#captures-without-a-journal-fact).

A rollback from TKT-687 to TKT-661 keeps the recorded refusals: that build answers them from the record. The old
behaviour comes back: a missing Stripe payment method parks the order, and the Stripe client follows redirects. With the
fake provider, a later attempt that is refused gets a 400 without a code, and Commerce then tries to release the hold. A
refusal whose write failed still gets a 500, and Commerce keeps the hold.

**Commerce alone** can go back to TKT-586, with the effect in the table, when the
[TKT-699 rule](../development.md#commerce-and-inventory-on-kept-data-tkt-699) permits it. Payments must then stay at TKT-661. Test the
Payments container that runs first: the `invalid_payment_token` command above must not print 0.

**Both services** can go back only when no refused operation exists and the
[TKT-699 rule](../development.md#commerce-and-inventory-on-kept-data-tkt-699) permits the change of Commerce. In this procedure, both services stay stopped
until the last check passes:

1. Check both targets before you stop a service. Run this for each one. It must print `contained`:

   ```bash
   git merge-base --is-ancestor 882b32ae <target> && echo contained
   ```

   If it does not, select another target or roll forward. A count of zero in step 4 says nothing about the owner check.
2. Stop both services:

   ```bash
   compose stop commerce payments
   ```

3. Wait until the calls in progress end. No session of a service may be open on the Payments database. The query must
   print `0`:

   ```bash
   compose exec -T postgres psql -U postgres -d payments -Atc \
     "SELECT count(*) FROM pg_stat_activity WHERE datname='payments' AND backend_type='client backend' AND pid<>pg_backend_pid()"
   ```

4. Check the prerequisites. Count the refused operations:

   ```bash
   compose exec -T postgres psql -U postgres -d payments -Atc \
     "SELECT count(*) FROM payment_operations WHERE status='invalid_instrument'"
   ```

   With Stripe, also run the count of open operations with a stored Stripe key, from step 4 of the procedure for
   Payments alone. Each target of this rollback is older than migration 0008.

   If a count is not `0`, or if step 3 did not print `0`, start neither target. Roll forward. The age does not matter then,
   and an acceptance of the owner does not change this. With the fake provider, start both targets now, with the build of
   step 5 and then `compose up -d --wait payments commerce`. The age is not read.
5. With Stripe, [read the age](#read-the-age) and write the deadline down. Then build both targets, each from its own
   checkout, and start only Payments:

   ```bash
   compose build payments-migrate payments commerce-migrate commerce
   compose up -d --wait payments
   ```

6. Read the age again now, because the build takes time. If the count is `0`, start Commerce with
   `compose up -d --wait commerce`, and use [the table of the age](#read-the-age) for the deadline. If the count is not `0`,
   Commerce stays stopped until a roll forward, or until the owner accepts the age exposure in writing.

A refused operation is a permanent record. After the first one, a joint rollback to builds before TKT-661 is not
possible. With Stripe, a rollback of Payments alone to such a build is not possible either.

## Deployment and rollback with the charge window (TKT-703)

**Commerce in these steps.** A change of Commerce between a build with TKT-699 and one without it is not possible with kept data:
recreate the stack ([the TKT-699 rule](../development.md#commerce-and-inventory-on-kept-data-tkt-699)). A change of Payments alone is not affected.

Payments stops an unresolved charge that is older than 23 hours with Stripe, because Stripe can have forgotten its key
([ADR-032](../adr/ADR-032-stripe-behind-the-psp-port.md)). Such a build is **guarded**.

**Protection starts when the old Payments container has ended and the guarded one serves requests.** The Commerce build and
the compatible answers protect nothing.

| Commerce | Payments | Answers | Money guard | Advice to the buyer |
|---|---|---|---|---|
| New | Guarded | Compatible | **On** | Correct |
| Older | Guarded | Compatible: Commerce reads the coded 409 as a plain 409, so it releases and settles nothing | **On** | Wrong: checkout says "retry", and an upgrade gets 502 |
| New | Older | Compatible: the code never comes | **Off** | As before TKT-703 |
| Older | Older | As before TKT-703 | **Off** | As before TKT-703 |

### Deploy the charge window

Start from a pair with TKT-661 or later. From an older pair, first do [its own order](#deploy). Then:

1. Deploy Payments with step 2 of [Deploy](#deploy). The rule of one Payments process applies. `up` stops the old container
   before it starts the new one.
2. Test the container that runs. This must not print 0, and a missing container also gives 0:

   ```bash
   docker cp "$(compose ps -q payments)":/app - | grep -ac charge_window_expired
   ```

3. Deploy Commerce, when the [TKT-699 rule](../development.md#commerce-and-inventory-on-kept-data-tkt-699) permits it.
   Test it with the same command and `commerce`. Until then, the money is safe, but an old checkout still
   gives the advice to repeat, and an old upgrade answers 502.

### Roll back past the charge window

**Commerce alone:** the money guard stays. The wrong advice comes back. The
[TKT-699 rule](../development.md#commerce-and-inventory-on-kept-data-tkt-699) must permit the change.

**Payments to a build without the guard, with Stripe:** the second create is possible again at once. A provider reference
does not protect a charge. All rules of [Roll back](#roll-back) stay: stop Payments first, no session on the database, the
count of refused operations, and the count of open operations with a stored key. Then read the age:

<a name="read-the-age"></a>

```bash
compose exec -T postgres psql -U postgres -d payments -Atc \
  "SELECT count(*) FILTER (WHERE occurred_at < now()-interval '23 hours'), min(occurred_at)+interval '23 hours'
   FROM payment_operations WHERE status IS NULL"
```

The first value is the count of operations that are already too old. The second one is the **deadline**: from that time on,
the count is not 0. The query uses the clock of the database.

**Two kinds of condition decide a rollback, and they are separate:**

- **Prerequisites with no exception:** no session on the database, only one Payments process, no refused operation for a
  target from before TKT-661, and no open operation with a stored key for a target without migration 0008. If one fails, the
  target does not start. Roll forward. **The owner cannot waive one of these with an acceptance of the age.**
- **The age**, with Stripe only. Read it only after each prerequisite passed:

| Age result | Payments target | Commerce |
|---|---|---|
| The count is not 0: the deadline is reached | Can start, but only while Commerce is stopped | **Stays stopped** (`compose stop commerce`), or roll forward. Only Commerce sends charges, and there is no switch for old ones alone. |
| The count is 0, with a deadline | Can start | Can run until the deadline. Read the age again directly before you let Commerce send charges. |
| The count is 0, with no deadline: there is no open operation | Can start | Can run. The deadline is 23 hours after the start of the Payments target, because a new operation can stay open. |

At the deadline, stop Commerce or roll forward. Before it, read the age again: operations can have got their result, and the
query then gives a later deadline.

**An accepted exposure.** Only the owner can decide that Commerce runs after the deadline. Write the decision, the count and
the deadline in the incident record: each repeat of an old charge can take the money twice. That is an accepted exposure and
not a safe state. It covers the age only, and never a prerequisite of
[ADR-069](../adr/ADR-069-opaque-payment-tokens-and-exchange-upgrade-instruments.md) or TKT-702.

## Stripe refusals (TKT-687)

Stripe can answer that the payment method of a charge does not exist. Payments records that as a refused token, with the
status `invalid_instrument`. [ADR-032](../adr/ADR-032-stripe-behind-the-psp-port.md) defines the one answer that counts.
Each other answer keeps its meaning: a card error is a decline, and the rest is unknown, so the order normally parks.

**What each source proves.**

| Source | Meaning |
|---|---|
| Status `invalid_instrument` in Payments, or the coded 400 of `/internal/charges` | Payments recorded that Stripe refused the first charge attempt. |
| The coded 400 that the buyer gets | An answer of Commerce. It does not prove the record alone. Read the operation in Payments. |

**The limit.** The record is how Payments read one answer of Stripe. If other evidence contradicts it, for example a
PaymentIntent for this order in the Stripe dashboard, stop. Reconcile in the original Stripe account before you tell the
buyer anything about money.

**Many refusals at once.** Check the Stripe account and the key first. A key of the wrong account gives the same answer
as a missing payment method.

**A refusal that Payments did not record.** The order gets 202 `payment_unknown`, keeps its hold and normally parks. The
causes are in [the table for a refused token](order-recovery.md#refused-payment-token-tkt-661). Recovery claims an order
only after two quiet minutes, so a client that repeats the checkout more often delays it.

**A refused exchange upgrade.** Commerce answers 402 `payment_token_refused`, and the exchange waits with its target hold, as
after a decline. The buyer can pay with another card, or an operator closes the exchange. See
[A refused exchange upgrade](order-recovery.md#refused-exchange-upgrade).

**A charge that is too old.** A 409 with the code `charge_window_expired` is not a refusal of Stripe. Payments sent nothing,
because Stripe can have forgotten the key of the operation. It says nothing about an earlier attempt, which can have taken
the money. Use [Charge window expired](order-recovery.md#charge-window-expired-tkt-703) for the order or the exchange.
Recovery needs two quiet minutes here too, so first stop the repeats.

## Captures without a journal fact

A provider can capture a payment and lose the answer. A later status call then proves the capture, and Payments writes
its journal facts and its settlement ([ADR-048](../adr/ADR-048-settlement-ledger.md) §3f). It cannot do this for an
operation that a build without migration 0009 bound, because that operation has no stored settlement plan. The buyer has
the tickets or a refund, but the money is in no fact and no settlement line.

**Detect.** Run this one time after the first deployment with migration 0009, and after each rollback past it and new
deployment:

```bash
docker compose exec payments /app list-unjournaled-captures
# organizer=4b1e… order=21fa… amount=5600 currency=EUR occurred_at=2026-12-01T09:30:00Z repair=none idempotency_key="…"
```

The command only reads. It prints `no unjournaled captures` when there is nothing to do. New lines after that point are a
defect. Payments also writes one error for each such status call: `captured money has no journal fact and no settlement`.

**What the list does not show.** Payments does not know a capture that no status call and no charge retry resolved.

**Act on `repair=settle-recovered-captures`.** An older build ran after a rollback and stored only the evidence. The row
has all that its record needs. This command writes the facts and the settlement of each such row, calls no provider, and
prints the lines that stay. It is safe to repeat:

```bash
docker compose exec payments /app settle-recovered-captures
```

**Act on `repair=none`.** No command repairs these lines.

- Do not append a `payment.captured` fact through `/internal/facts`: the database refuses a capture without a settlement.
- Do not insert ledger rows by hand: they are append-only, and a wrong attribution is permanent.
- Compare each line with the provider's record. Give the list to the owner, who decides how to account for the money.
- If a line is inside the charge window and its order is still open, a repeated checkout under the same key writes the
  complete record. Do not start one for that purpose: the buyer must do it.

## Journal signing key rotation

The payments money journal is signed with HMAC-SHA256 under a **keyring**: one active key that new
entries are signed with, plus retired keys retained so their era stays verifiable (ADR-016 §Decision
8, ADR-032 §Keyring configuration, rotation and retirement).

```
JOURNAL_KEY_ID           active key id, e.g. local-v2
JOURNAL_SIGNING_KEY      active secret, >=16 bytes, raw (not base64)
JOURNAL_HISTORICAL_KEYS  retired keys: kid=<secret>,kid=<secret> — secrets base64.RawStdEncoding
```

**To rotate**, in one deployment (never two):

1. Encode the **outgoing** secret: `printf %s "$OLD_SECRET" | base64 | tr -d '=\n'`
   (unpadded standard alphabet — `base64.RawStdEncoding`; a padded value is rejected. Keep the
   `\n` in `tr`: GNU `base64` wraps at 76 columns, so a secret over 57 bytes otherwise carries an
   embedded newline. `openssl base64 -A` avoids the wrapping entirely.)
2. Set `JOURNAL_HISTORICAL_KEYS` to `"<old-kid>=<that value>"`, appending to any existing list.
3. Set `JOURNAL_KEY_ID`/`JOURNAL_SIGNING_KEY` to the new key. **`JOURNAL_SIGNING_KEY` is RAW — do
   not base64 it.** The asymmetry is deliberate (historical keys share one delimited variable and
   need an encoding; the active key does not), and it is the one step here that fails *silently*:
   a base64 blob is over 16 bytes and passes every check, so the service boots and signs real money
   facts under a key nobody wrote down. **Startup now rejects this outright when the pasted value is
   the base64 of a key in `JOURNAL_HISTORICAL_KEYS` (below) — it is no longer silent.**
4. Deploy, then run `verify-journal` — it must pass over the now mixed-key chain.

Steps 2 and 3 must land in the **same** deployment: a new active key without the old one in the
ring makes every pre-rotation entry fail verification.

**Startup rejects the classic mis-paste.** If `JOURNAL_SIGNING_KEY` **decodes** to a key listed in
`JOURNAL_HISTORICAL_KEYS` — i.e. you pasted step 1's output into step 3 — payments refuses to start
and names the key it matched. That is the one rotation error the steps above can actually produce,
and it used to be silent.

It compares *decoded bytes*, so it does not matter which encoding your tooling produced: the step-1
pipeline above strips padding, a bare `base64` keeps it, and both are caught.

Three honest bounds — the guarantee is exactly this and no wider:

- **Standard base64 only**, padded or unpadded. ADR-032 fixes the keyring's encoding as standard
  base64, so a URL-safe (`-_`) paste is a different mistake and is deliberately outside this
  guarantee rather than half-covered.
- It catches a key that decodes to a secret **in the ring**. Base64 of some other key, or any other
  wrong-but-plausible secret, is not detectable — nothing in this package can make that detectable.
- It cannot tell the mistake from intent. A raw key that happens to decode to a ring member is
  rejected too. That needs a key both arbitrary and a valid encoding of a secret already in the
  ring; the error names what to change, and there is deliberately no override — an escape hatch on
  a fail-closed check is worth less than the case it would serve.
- It is not a security control. This ring is secret material and every holder can forge under every
  kid in it (ADR-021 §the trust boundary). It catches an honest operator's paste error.

Payments also logs the active key id at startup and before `verify-journal`:

```json
{"msg":"journal signing key loaded","journal_key_id":"local-v2"}
```

The key **id** only, never anything derived from the key. An earlier draft of this feature logged a
truncated HMAC of the key as a "fingerprint" so operators could compare it; that was withdrawn
because a deterministic tag over a fixed public message is an **offline oracle** for guessing a
symmetric secret — anyone who can read logs could test candidate keys — and nothing here requires
`JOURNAL_SIGNING_KEY` to be high-entropy. Do not reintroduce a key-derived value into logs or
metrics. (The readable development default this once warned about is gone: ai-review S5 removed
every checked-in signing-key default, `make up` generates one per clone, and the binary refuses
the retired literal forever.)

**To retire** a key, drop its entry from `JOURNAL_HISTORICAL_KEYS` — but only once **no retained
entry references it**, including backups and archives expected to stay auditable. Retiring a key
that is still referenced deliberately makes that era permanently unverifiable; `verify-journal`
then fails naming the unknown key id. Nothing prevents this at startup (validating the ring's
structure is not scanning the journal's contents), and nothing runs `verify-journal` for you in a
deployed environment — so run it after any retirement.

**What the ring is, said plainly.** These are **secrets**, not public keys. This is the opposite of
the access lifecycle keyring (§Access ticket lifecycle trail operations), where a verifier holds
only public keys and genuinely cannot rewrite history. Here **anyone holding the ring can forge
under every key id in it**. Rotation buys one thing: retiring a key no longer invalidates its
history. It does not produce a verifier that lacks signing power, and `verify-journal` must never be
described to an auditor as if it did. Modification and insertion by a database writer who holds no
key are evident; targeted rollback and current-key compromise are not, and remain TKT-11's.
