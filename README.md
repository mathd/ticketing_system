# Ticketing system

An event-ticketing testbed for AI-assisted development. A Go gateway serves three TypeScript
apps and five Go services. Each service owns a PostgreSQL database. NATS JetStream carries events.

## Start a change

Read [AGENTS.md](AGENTS.md) and the [documentation map](docs/README.md).
Find the requirement, then use the module guides below to locate source and tests.
For cross-service changes, check [ownership](docs/architecture.md),
[contracts](docs/contracts.md) and [implementation limits](docs/known-limits.md).

## Layout

| Task | Guide |
|---|---|
| Public routes, headers, health or readiness | [Gateway](gateway/README.md) |
| Staff accounts, venues, seat maps, publishing or price rules | [Catalog](services/catalog/README.md) |
| Availability, holds, seat claims or allocations | [Inventory](services/inventory/README.md) |
| Customers, reservations, order totals, checkout, refunds or exchanges | [Commerce](services/commerce/README.md) |
| Provider operations, the money journal or settlement | [Payments](services/payments/README.md) |
| Issuance, delivery, ticket validity or admission | [Access](services/access/README.md) |
| Buyer pages and checkout | [Storefront](web/storefront/README.md) |
| Staff sessions, authoring and order operations | [Back office](web/backoffice/README.md) |
| Device pairing, local scan decisions and sync | [Scanner](web/scanner/README.md) |
| Common Go packages | [Shared Go](shared/README.md) |
| Integration tests or real form submissions | [Smoke](smoke/README.md) · [Browser](test/browser/README.md) |
| Compose, service settings or build targets | [Docker](docs/docker.md) · [Configuration](docs/configuration.md) · [Makefile](Makefile) |

## Quickstart

Use `make up` for a fresh stack or to restart the same build. All clones on a Docker daemon
share the default Compose project, `ticketing`. A different checkout can reuse data from another build.
**Do not use `make up` for an upgrade or a rollback of Payments, Commerce or Inventory with kept data.**
For Commerce and Inventory, the [TKT-699 rule](docs/development.md#commerce-and-inventory-on-kept-data-tkt-699) applies.
For Payments, first read both deployment procedures for
[refused payment tokens](docs/runbooks/payments.md#deployment-and-rollback-with-refused-payment-tokens-tkt-661)
and [the charge window](docs/runbooks/payments.md#deployment-and-rollback-with-the-charge-window-tkt-703).

For a fresh stack, install the [toolchain](docs/development.md#toolchain) and run at the root.

```bash
make deps
make up
```

`make up` generates missing credentials in ignored `.env`, builds the stack and waits for health.
**`make down` deletes volumes.** See
[how to stop and keep data](docs/development.md#everyday-loop).

Open the [storefront](http://localhost:8080/), [back office](http://localhost:8080/admin/),
[scanner](http://localhost:8080/scanner/) or [service health](http://localhost:8080/healthz/all).
The development overlay also exposes [Grafana](http://localhost:3000/).
For an empty catalog or a first staff login, follow [demo setup](docs/runbooks/demo.md).

## Local gate

Run `make check` as a standalone command. Read `.gate.verdict` after the lock clears.
See [testing](docs/testing.md) for focused checks, CI differences and the separate
[Chrome check for write forms](test/browser/README.md).
