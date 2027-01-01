# Development

Local Docker Compose testbed. Run commands from the repo root.

## Toolchain

Use the versions selected in [go.mod](../go.mod), [package.json](../package.json), and
[CI](../.github/workflows/check.yaml). At this revision, Go requires 1.27.5. CI and
`.nvmrc` select Node 26.13.1, the web images use Node 26.15.1, and the package manager is pnpm 12.22.0. The gate requires the active Go minor version to match the declared
1.27 line and the pinned linter to read its export data. Patch compatibility still needs the lint
stage. See [toolchain check](../scripts/check-go-toolchain.sh). See [dependency policy](conventions/dependencies-and-versions.md)
for holds and tool upgrades. Node 26 has no Corepack. Install the pinned pnpm with
`npm install -g pnpm@12.22.0` or your approved package-manager method. The web images do the same.
Docker with Compose v2 is required. Browser checks also need real
host Chrome. `make lint-go` installs the pinned linter into `bin/`.

## Everyday loop

Use `make up` for a new stack, or to start the same build again. Every clone uses the same default Compose
project, `ticketing`, so `make up` builds the current checkout on the data that this project kept,
also when another clone made that data. A start after a change of the checkout, or from another
clone, can thus be an upgrade or a rollback. **Do not use `make up` for an upgrade or a rollback of
Payments, Commerce or Inventory with kept data.** For Commerce and Inventory, the [TKT-699 rule](#commerce-and-inventory-on-kept-data-tkt-699) applies. For Payments, use the Payments
runbook instead, and read both of its deployment sections before you start:
[refused payment tokens](runbooks/payments.md#deployment-and-rollback-with-refused-payment-tokens-tkt-661)
and [the charge window](runbooks/payments.md#deployment-and-rollback-with-the-charge-window-tkt-703).

```bash
make deps
make up
```

`make up` creates missing local credentials in ignored `.env`, then builds and starts Compose
with the loopback diagnostic-port overlay. It waits for health. Open the gateway at
<http://localhost:8080/> or the `GATEWAY_PORT` you configured. An empty catalog or missing staff
account is not a boot failure. See [staff provisioning](runbooks/staff-accounts.md).

Run focused stages during work, then the full gate as a standalone command:

```bash
make lint
make test
make build
make check
```

Expect `.gate.verdict` to report `PASS` for the unchanged tree. On failure, inspect `.gate.log`
and fix the reported cause. Never edit tracked files while `.gate.lock` exists. Never call
`make check-all` directly. Commit authorized generated outputs before checking because generation
is compared with HEAD. See [testing](testing.md) for stages, smoke isolation, and browser checks.

To stop the dev stack while keeping data:

```bash
docker compose -f compose.yaml -f compose.direct-ports.yaml down
```

The [TKT-699 rule](#commerce-and-inventory-on-kept-data-tkt-699) applies to the next start on that data.

`make down` runs `down -v` and deletes the two dev volumes, `pgdata` (all five databases) and `natsdata`. All clones share them. Use
it only when a data reset is intended. To start again on empty volumes, use `make recreate`. It checks that the volumes are gone.
The base Compose file publishes only the gateway; `make up` adds diagnostic ports on loopback.
Do not omit the overlay when diagnosing published ports.

## Commerce and Inventory on kept data (TKT-699)

TKT-699 reserves the key of an exchange target ([ADR-067](adr/ADR-067-wedged-exchange-operator-unwind.md) § 9). Data of a build without
it can hold a reservation that this rule forbids. So the change supports a new stack only. A "build with TKT-699" contains the change.

- A build of Commerce or Inventory with TKT-699 starts only on empty volumes, or on data that only builds with TKT-699 used.
- A build without TKT-699 never starts on data that a build with TKT-699 used.
- Both rules are true for each way to start a process: `make up`, `docker compose`, a one-off container, and a `go run` or a binary on the host. They are also true for the loopback ports 8091 and 8092 and with a stopped gateway.
- **To change between the two, in either direction, or if you do not know which builds used the data: recreate the stack.** Nothing in the data tells which builds used it, and no check can make the data usable.
- A restart is permitted when only builds with TKT-699 used the data, for example the same build after a credential rotation. `make up` builds the current checkout, so first make sure that it contains TKT-699. The first command must print `contained`, and the second one nothing:

  ```bash
  git grep -q reserved_idempotency_key HEAD -- services/inventory/internal/api && echo contained
  git status --porcelain
  ```

- A deployment whose data must be kept needs its own ticket first.
- This rule is only about Commerce and Inventory. The rules of the [Payments runbook](runbooks/payments.md#deployment-and-rollback-with-refused-payment-tokens-tkt-661) also apply. Payments alone can change with its own procedure.

### Recreate the stack

**This deletes all data of one Compose project: the five databases and all JetStream messages. There is no backup.** All clones on a Docker daemon share the default project, `ticketing`, so it also deletes the data that another clone made. `.env` stays. A person decides to run it.

1. Stop each process outside the containers of the project that uses these databases: a `go run` or a binary on the host, and a container of another project. The script cannot see them, and they would write to the new databases.
2. Read the effective project, in the checkout that must start. `COMPOSE_PROJECT_NAME`, in the environment or in `.env`, changes it:

   ```bash
   docker compose -f compose.yaml -f compose.direct-ports.yaml config --no-interpolate | head -n 1
   ```

   Make sure that this is the project whose data you want to delete. If it is not, correct `COMPOSE_PROJECT_NAME` first.
3. Run one command from the checkout that must start, in the same shell:

   ```bash
   make recreate                                # the default project, ticketing
   ./scripts/recreate-stack.sh <project>        # another project: COMPOSE_PROJECT_NAME has the same name
   ```

   Another project also needs its own ports in the environment.
4. If it fails, it started nothing, or the start itself failed on empty volumes. Correct the cause and run **the same command** again. Do not run `make up` after a `STOP`.

`make recreate` calls [`scripts/recreate-stack.sh`](../scripts/recreate-stack.sh) for the project `ticketing`. The script first compares
its argument with the effective project of its checkout, and deletes nothing when they are different. Then it deletes the containers and
volumes, checks that both volumes are gone, and only then builds and starts. It stops at each failure.

**To go back to a build without TKT-699**, the older checkout must start, and it does not have the script. Do step 1. Do step 2 in
**both** checkouts: both must print the same project. Then:

1. From a checkout **with** TKT-699, delete the data and start nothing:

   ```bash
   ./scripts/recreate-stack.sh <project> --no-start
   ```

   Continue only when it says that the volumes are gone. After a `STOP`, correct the cause and run the same command again.
2. From the older checkout, in a shell with the same `COMPOSE_PROJECT_NAME` and ports, run its ordinary command: `make up`.

## Context by task

Use [runbooks](runbooks/README.md) for recovery and administration,
[configuration](configuration.md) for environment and key rules, and
[architecture](architecture.md) for the Go components and three web apps.
Cross-service clients use `obs.Client()` for trace propagation. Grafana's provisioned checkout
view is documented with its [queries, evidence, and limits](verification/checkout-dashboard/README.md).
The [engineering rules](conventions/engineering-rules.md) apply to source, tests, and review.

## Moved procedures

The headings below preserve existing links. Each points to the current task file.

## Access failed-event recovery

See [Access failed-event recovery](runbooks/domain-events.md).

## Inventory catalog-event quarantine operations

See [Inventory catalog-event quarantine operations](runbooks/domain-events.md).

## Inventory moot slots and parked catalog events (TKT-317)

See [Inventory moot slots and parked catalog events (TKT-317)](runbooks/domain-events.md).

## Restoring `claim_history` (TKT-295)

See [Restoring `claim_history` (TKT-295)](runbooks/inventory.md).

## Seat-pin reconciliation (TKT-112)

See [Seat-pin reconciliation (TKT-112)](runbooks/inventory.md).

## Pools without ordering data

See [Pools without ordering data](runbooks/inventory.md#pools-without-ordering-data).

## Parked recovery orders (TKT-146)

See [Parked recovery orders (TKT-146)](runbooks/order-recovery.md).

## Refund reversal reconciliation

See [Refund reversal reconciliation](runbooks/order-recovery.md).

## Exchange obligation sweep

See [Exchange obligation sweep](runbooks/order-recovery.md).

## Wedged exchange operator unwind

See [Wedged exchange operator unwind](runbooks/order-recovery.md). When `unwind-exchange` prints `KEPT`, another reservation owns the
target hold: do not run the command again, and give the case to the platform owner.

## Access ticket lifecycle trail operations

See [Access ticket lifecycle trail operations](runbooks/ticket-lifecycle.md).

## Event-cancellation bulk refunds (TKT-159)

See [Event-cancellation bulk refunds (TKT-159)](runbooks/payments.md).

## Journal signing key rotation

See [Journal signing key rotation](runbooks/payments.md).

## Back-office sign-in (TKT-190)

See [Back-office sign-in (TKT-190)](runbooks/staff-accounts.md).

## NATS publisher ACLs and credential operations (ADR-072)

See [NATS publisher ACLs and credential operations (ADR-072)](runbooks/nats.md).

### Pre-provisioned service durables (TKT-327)

For a durable-configuration drift error, use [durable reconciliation](runbooks/nats.md#pre-provisioned-service-durables-tkt-327).

## Customer accounts (TKT-220)

See [Customer accounts (TKT-220)](runbooks/customer-accounts.md).

### Password recovery

See [password recovery](runbooks/customer-accounts.md#password-recovery-and-the-mail-path-tkt-226).

## Cache kill-switch (TKT-210)

See [Cache kill-switch (TKT-210)](runbooks/caches.md).

## Scanner device enrolment (ai-review S1)

See [Scanner device enrolment (ai-review S1)](runbooks/scanner.md).

### Scanner Entry outcomes and local records

TKT-559 checks both wall and monotonic elapsed time from submission. Mint and send must finish
before 3 s; an admission decision must finish before 30 s. Equality is late.
A gateway-hidden refusal cannot select the offline fallback at or after 30 s.
A failed terminal write followed by actual page loss can still recover as a false admission.
Reconciliation records facts and does not decide permission. A local reservation does not prove
physical passage. Keep the page open and retry storage when a repair warning appears.
Read [the scanner runbook](runbooks/scanner.md#scanner-entry-outcomes-and-local-records) for the
complete outcome table, deadline behavior and residual limits.

### Entry rejection instructions

See [current Entry refusal instructions](runbooks/scanner.md#entry-rejection-instructions).

## Finding misconfigured rule currencies (TKT-243)

See [Finding misconfigured rule currencies (TKT-243)](runbooks/catalog-rules.md).

## When a scheduled workflow fails (TKT-213)

See [When a scheduled workflow fails (TKT-213)](runbooks/scheduled-workflows.md).

## The browser-submit gate (TKT-228)

See [The browser-submit gate (TKT-228)](runbooks/browser-forms.md).

## Conventions

See [engineering rules](conventions/engineering-rules.md) and [PR conventions](conventions/pull-requests.md).
