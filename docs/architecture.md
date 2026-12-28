# Architecture overview

This page describes the current Docker Compose system. Binding decisions live in
[`adr/`](./adr/); the product scope and ticket decomposition live in
[`product/prd-v1.md`](./product/prd-v1.md).

## Running system

```mermaid
flowchart TB
    subgraph Clients
        BUYER[Buyer browser]
        STAFF[Back-office staff browser]
        GATE[Enrolled scanner device]
    end

    subgraph Edge
        GW[gateway<br/>Go, explicit public route table<br/>web apps + /api/* + health]
    end

    subgraph Frontends
        SF[storefront<br/>Astro 7 SSR + React, ADR-006]
        BO[back office<br/>Astro 7 SSR, staff sessions and role checks, ADR-042]
        SC[scanner<br/>React/Vite via nginx under /scanner/]
    end

    subgraph Services["Go services (ADR-002)<br/>chi, /healthz, healthcheck subcommand"]
        CAT[catalog<br/>public-read cache]
        INV[inventory<br/>contention hot path, availability cache]
        COM[commerce]
        PAY[payments<br/>payment operations and journal]
        ACC[access]
    end

    subgraph Data
        PG[(PostgreSQL 18.7<br/>one DB + role per service, ADR-007)]
        NATS[[NATS JetStream<br/>PLATFORM stream, publisher ACLs, ADR-072]]
    end

    subgraph Schema
        MIG[one-shot migrate jobs<br/>one per service, ADR-022]
    end

    subgraph Observability
        LGTM[grafana/otel-lgtm<br/>collector + Tempo + Loki + Prometheus + Grafana]
    end

    BUYER --> GW
    STAFF --> GW
    GATE --> GW
    GW --> SF
    GW --> BO
    GW --> SC
    GW -->|/api/catalog| CAT
    GW -->|/api/inventory| INV
    GW -->|/api/commerce| COM
    GW -->|/api/payments| PAY
    GW -->|/api/access| ACC

    SF -.->|SSR API calls| GW
    BO -.->|public reads, login and Catalog writes| GW
    BO -.->|operator channel list| CAT
    BO -.->|credentialed operator calls| INV
    BO -.->|staff order detail and refunds| COM
    BO -.->|credentialed redelivery calls| ACC
    SC -.->|scan API via gateway<br/>scanner token + QR credential| GW

    CAT -->|performance lifecycle| NATS
    NATS -->|provision capacity and update offering| INV
    NATS -->|project re-entry policy on publication| ACC
    COM -->|order completed or exchanged| NATS
    NATS -->|issue or switch tickets| ACC

    CAT & INV & COM & PAY & ACC --> PG
    MIG --> PG
    MIG -.->|must complete before server starts| CAT & INV & COM & PAY & ACC
    CAT & INV & COM & PAY & ACC -->|OTLP: traces, metrics, logs| LGTM
    GW -->|OTLP| LGTM
```

In base `compose.yaml`, the gateway is the only published application port. It routes `/` to the
storefront, `/admin/` to the back office, `/scanner/` to the scanner, and explicit `/api/*`
prefixes to the five Go services. The local development overlay also publishes the services on
loopback for diagnostics; those ports are not public entry points. Internal service routes remain
edge-denied.

## Service ownership

| Component | Owns | Module |
|---|---|---|
| `catalog` | organizers, staff, venues, seat maps, events, slots, series, seasons, festivals, price and fee rule resolution | `services/catalog` |
| `inventory` | capacity, GA and seated claims, holds, group reservations and allocations | `services/inventory` |
| `commerce` | customers, reservations, order totals, checkout, refunds and exchanges | `services/commerce` |
| `payments` | fake and Stripe test-mode PSP adapters, payment operations, append-only money journal, and settlement | `services/payments` |
| `access` | ticket issuance and delivery, scanning, redemption, re-entry policy enforcement and reconciliation | `services/access` |
| `gateway` | the only public web entry point; explicit route registration; health fan-out | `gateway` |
| `storefront` | buyer discovery, account, reservation, checkout, and ticket-bundle UI; SSR page-data cache | `web/storefront` |
| `backoffice` | staff sessions, role-gated authoring, order lookup/refund, channel allocation administration | `web/backoffice` |
| `scanner` | browser UI for connected and offline admission workflows | `web/scanner` |
| `shared/go` | shared runtime, observability, cache-tier, rate-limit, mail, and event-consumer packages; additions require an ADR | `shared/go` |

This table describes implemented responsibilities. See [ADR-002](adr/ADR-002-services-from-day-one.md)
for the intended service boundaries and [known limits](known-limits.md) for proposed features.

## Synchronous service calls

The diagram emphasizes public entry points and event delivery. These direct HTTP dependencies
also run inside the Compose network. They do not pass through the public gateway.

| Caller → service | Purpose | Credential |
|---|---|---|
| Commerce → Catalog | Resolve products, prices, fees, and rules | `INTERNAL_SERVICE_TOKEN` |
| Commerce → Inventory | Public holds and availability | None |
| Commerce → Inventory | Internal holds, claim transitions, releases and exchanges | `INTERNAL_SERVICE_TOKEN` |
| Commerce → Payments | Payment/refund operations and money evidence | `PAYMENTS_INTERNAL_TOKEN` |
| Commerce → Access | Check order admission and void refunded tickets | `INTERNAL_SERVICE_TOKEN` |
| Inventory → Catalog | Resolve publications and seat identity/pins | `INTERNAL_SERVICE_TOKEN` |
| Access → Commerce | Resolve delivery addresses and order seats; acknowledge committed ticket switches | `INTERNAL_SERVICE_TOKEN` |
| Access → Catalog | Resolve performance time zones for ticket bundles | `INTERNAL_SERVICE_TOKEN` |

Internal calls carry the selected credential in `X-Internal-Token`. Commerce selects the
[credential](../services/commerce/internal/peercred/peercred.go) at the call site and refuses
redirects under [ADR-090](adr/ADR-090-commerce-peer-calls-named-credential-direct-answer.md).
See each service's `cmd/<service>/main.go`,
Commerce's `internal/api/server.go`, Inventory's `internal/consumer/catalog.go`, and Access's
`internal/delivery/redelivery.go`, `internal/catalog/zones.go` and `internal/consumer/`. Commerce can boot without
`ACCESS_URL`, but its `/readyz` refuses readiness until that variable is set. This check proves
configuration, not Access reachability.

[Back Office](../web/backoffice/README.md) uses a separate staff credential for each service.
Catalog signs an organizer assertion at login. Scoped Catalog writes and Commerce staff refunds
use that assertion. Inventory allocation replacement and Access redelivery send the organizer ID
from the staff session. Trace the client and receiving handler for each operation.
See [staff configuration](configuration.md#back-office-staff-sign-in) for direct and gateway URLs.

## Cross-cutting invariants

- Scope tenant data by organizer, including reads after failed writes (ADR-002).
- Money uses integer minor units and ISO currency; floats are banned on money paths (ADR-001).
  Commerce currently refuses non-EUR prices. Catalog can store other ISO codes. Multi-currency
  selling remains a requirement tracked by TKT-10, not implemented checkout behavior.
  See `services/commerce/internal/api/catalog_pricing.go`, the resolved-price validation.
- Payments records money facts in its append-only journal. Access records ticket lifecycle events
  through its chained append path (ADR-003, ADR-021).
- Commerce commits the order before publishing [order completion](contracts.md#domain-events).
  Access issues signed QR tickets and resolves the delivery address from Commerce at dispatch.
  A separate exchange event triggers the ticket switch (ADR-012, ADR-039).
- Connected scans require an enrolled device token. Access verifies the scanner's organizer scope
  and the QR signature before recording the decision. Offline occurrences reconcile through the
  same lifecycle rules (ADR-025).
- Catalog owns staff accounts. Back Office owns process-local sessions and role enforcement.
  Derive the organizer and actor from the authenticated session (ADR-042, ADR-057, ADR-058).
- Public reads use the TTL tiers in ADR-004. The storefront caches SSR page data, Catalog caches its
  event, season, and festival public reads, and Inventory caches public availability. The two Go
  caches invalidate after committed writes and expose operator kill switches (ADR-044, ADR-045).
- Inventory remains the only writer for admission claims. Display caches may be stale within their
  tier; claim transactions decide availability and prevent oversell (ADR-005, ADR-010).
- Use `obs.Client` for Go HTTP trace propagation. [Shared observability](../shared/go/obs/obs.go)
  adds trace and span IDs to structured logs when the context contains a valid span.
- Migrations run through each binary's `migrate` subcommand as one-shot Compose jobs. Server mode
  never applies schema changes (ADR-022).
- NATS scopes publish and subscribe rights per user (ADR-072). Payments has no broker
  dependency. The broker retains a [Payments principal](runbooks/nats.md) with no publish
  or subscribe rights (ADR-073).

## Deployment topology

Docker Compose is the only runtime topology. The root [`compose.yaml`](../compose.yaml) runs the
`ticketing` project. Smoke and browser gates create isolated projects with shifted ports and their
own databases, streams, and credentials. No cloud infrastructure or application release pipeline
exists. GitHub Actions runs the [gate in parallel parts](testing.md#parallel-parts-in-ci).

## Decisions

See the [decision status and topic index](adr/README.md).

## Component and shared-package entry points

Choose a [module README](../README.md#layout) for task-specific source and test paths.
Each service starts in `cmd/<service>/main.go`. Look in `internal/api/` for HTTP handlers,
`internal/store/` for persistence and `internal/store/migrations/` for embedded SQL.
For migrations check [ADR-008](adr/ADR-008-embedded-migrations.md) with
[ADR-022](adr/ADR-022-out-of-band-service-migrations.md). The
[index build rules](adr/ADR-020-catalog-index-build-concurrency.md) apply to all five services.
See [contracts](contracts.md) for generated outputs and the
[shared package map](../shared/go/README.md) for common code.
