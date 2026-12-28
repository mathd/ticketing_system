# Configuration

Process configuration uses environment variables; CLI commands also have flags. Base Compose,
overlays, and service startup code determine what reaches each process. This page explains key
relationships and limits. The [override register](configuration-reference.md) covers all 56 base
Compose interpolations, code-only Commerce worker settings, and overlay port inputs.

## Shared settings and Access event settings

| Variable | Meaning | Default |
|---|---|---|
| `PORT` | listen port | `8080` |
| `DATABASE_URL` | own Postgres database (ADR-007: one DB + role per service) | — (required) |
| `NATS_URL` | JetStream bus; Payments does not read it (ADR-073) | — (required) |
| `DB_MAX_OPEN_CONNS` | maximum open database connections per service | `25` |
| `DB_MAX_IDLE_CONNS` | maximum idle database connections; must not exceed open | `10` |
| `DB_CONN_MAX_LIFETIME` | maximum lifetime of a pooled connection | `30m` |
| `DB_CONN_MAX_IDLE_TIME` | maximum time a pooled connection remains idle | `5m` |
| `OPENAPI_RESPONSE_VALIDATION_ENABLED` | enforce ADR-028 response-drift fail-closed at runtime; off skips the response buffer and schema walk, and drifted payloads reach the client unchecked (TKT-125) | `true` |
| `ACCESS_EVENT_RETRY_BACKOFF` | Access-only comma-separated event retry intervals. Must agree with the `backoff` of the file `NATS_ACCESS_TICKET_ISSUER_CONFIG` selects, or access refuses its durable at startup (TKT-327) | `1s,5s,30s,2m,5m,10m` |
| `NATS_ACCESS_TICKET_ISSUER_CONFIG` | `nats-init` only: the file in `deploy/nats/consumers/` it provisions `access-ticket-issuer` from. `scripts/stack-env.sh` sets `access-ticket-issuer.smoke.json` beside its short `ACCESS_EVENT_RETRY_BACKOFF` | `access-ticket-issuer.json` |
| `OTEL_EXPORTER_OTLP_ENDPOINT` | collector (lgtm container) | SDK default |
| `OTEL_METRIC_EXPORT_INTERVAL`, `OTEL_BSP_SCHEDULE_DELAY`, `OTEL_BLRP_SCHEDULE_DELAY` | export cadence (tightened locally) | SDK defaults |

## HTTP servers (services and gateway)

| Variable | Meaning | Default |
|---|---|---|
| `HTTP_READ_HEADER_TIMEOUT` | deadline for reading request headers | `5s` |
| `HTTP_READ_TIMEOUT` | deadline for reading the complete request | `15s` |
| `HTTP_WRITE_TIMEOUT` | deadline for writing the response | `30s`; gateway `35s` |
| `HTTP_IDLE_TIMEOUT` | keep-alive idle timeout | `60s` |

Durations use Go duration syntax and must be positive. Database counts must be positive. A process
fails at startup when a value is invalid; silently falling back would hide a broken capacity
contract. Compose forwards these variables to every applicable process.

**Access and the gateway need `HTTP_WRITE_TIMEOUT` of at least `30s`** (TKT-557, ADR-085 §2.4b).
Both processes refuse to start when the resolved value is below `30s`. The error names the variable
and the minimum. The check runs before the process opens any resource or listener. The scanner can
show a result up to 30 s after a scan, so a shorter write deadline would lose more committed answers.
The other services keep their current policy.

**The gateway's write default is `35s`; every other process keeps `30s`** (TKT-336,
[ADR-073](adr/ADR-073-runtime-bounds-and-service-dependencies.md)). The binary and Compose both use
these defaults. The gateway also needs `HTTP_WRITE_TIMEOUT` to be at least `5s` greater than
`GATEWAY_PROXY_TIMEOUT` (TKT-632, see [Gateway](#gateway)), so with the default `30s` proxy budget it
refuses a write timeout below `35s`. A shell or `.env` value of `HTTP_WRITE_TIMEOUT` reaches Access and
the gateway alike. Compose itself accepts `29s`: both processes refuse it. Compose also accepts an
explicit `30s`: Access accepts it, and the gateway refuses it with the proxy upper-bound message. A
value above `30s` and below `35s` is accepted by Access and refused by the gateway with the headroom
message. That headroom message assumes the default `30s` proxy budget. With a larger budget, a write
timeout from `30s` to the budget gets the upper-bound message, and a write timeout less than `5s`
above the budget gets the headroom message. Each proxy message applies only when the earlier startup
checks pass (see [Gateway](#gateway)). A write timeout below `30s` always gets the TKT-557 write-floor
message first: for example, a `40s` budget with a `29s` write timeout gets the write-floor message.

To upgrade an `.env` that sets `HTTP_WRITE_TIMEOUT` below `35s` while `GATEWAY_PROXY_TIMEOUT` keeps
its `30s` default, remove that line to use the split defaults. With another proxy budget, removing the
line does not help: the `35s` fallback does not leave `5s` above any budget greater than `30s`. Set
`HTTP_WRITE_TIMEOUT` at least `5s` above the resolved budget, for example `45s` with
`GATEWAY_PROXY_TIMEOUT=40s`.

The proxy budget does not close the boundary race with Access. The gateway starts its proxy timer
before the forwarded Access request starts Access's write deadline. With the defaults, the gateway's
30 s proxy timer expires first, so a response that Access commits at that boundary becomes a gateway
`504` and its outcome stays uncertain. A proxy budget equal to Access's write timeout is allowed and
does not close this race. `HTTP_READ_TIMEOUT` is a request-read deadline, not a handler deadline:
nothing guarantees a total handler time.

## Gateway

The HTTP variables above, `PORT`, `OTEL_EXPORTER_OTLP_ENDPOINT`, `GATEWAY_PROXY_TIMEOUT`, plus one
URL per registered route: `CATALOG_URL`, `INVENTORY_URL`, `COMMERCE_URL`, `PAYMENTS_URL`,
`ACCESS_URL`, `STOREFRONT_URL`, `SCANNER_URL`, `BACKOFFICE_URL`. The gateway refuses to start if a
registered route's env var is missing. The route table is explicit by design.

`GATEWAY_PROXY_TIMEOUT` (default `30s`) is the upstream budget of every proxied request (TKT-336,
[ADR-073](adr/ADR-073-runtime-bounds-and-service-dependencies.md)). The accepted range is
`30s ≤ GATEWAY_PROXY_TIMEOUT` and `GATEWAY_PROXY_TIMEOUT + 5s ≤ HTTP_WRITE_TIMEOUT`, using the
gateway's resolved write timeout (default `35s`). The gateway checks, in this order, the TKT-557 write
floor, a positive duration, the `30s` floor, the strict upper bound, and the `5s` write headroom
(TKT-632), and refuses to start with a separate message for each. The `30s` floor keeps a gateway
`504` from ending the scanner's 30 s window early. The server write deadline starts before the proxy
timer, so the headroom gives the gateway time to send its `504`. The `5s` gap is nominal: the time
from reading the request headers to the start of the proxy timer uses part of it. The binary refuses an
explicitly empty value; Compose replaces an empty value with the default.

The gateway never sends a proxied write to the upstream a second time (TKT-632). A write is every
method other than `GET`, `HEAD`, `OPTIONS` and `TRACE`, with or without a body or an idempotency
header. Those four read methods keep the standard Go transport retries. When the reused upstream
connection of a write fails before upstream headers, the gateway answers `504` if the proxy budget has
expired at the time its error handler checks the request context. If not, it answers `502`. Over HTTP/1, a bodyless `POST`,
`PUT` or `PATCH` reaches the upstream as an empty chunked body. No upstream uses HTTP/2 today. For
HTTP/2, the Go source shows that the transport can replace an unusable connection before it sends the
request, and that it does not send a write a second time. That HTTP/2 path is not tested.

The budget covers active upstream I/O: headers, the response body, and upgraded connections. It does
not guarantee that a `504` reaches a blocked or disconnected client. Before upstream headers, the
gateway answers `504` only when its own budget expired, and `502` for every other proxy error. After
upstream headers, it aborts a stalled body. Upgraded connections close when the budget ends.

## Commerce: ACCESS_URL and the refund reversal runner

`ACCESS_URL` is how commerce voids a refunded order's tickets. The binary still **starts** without
it — a refund returns the money and records the obligation either way — but its absence fails
**readiness**: `/readyz` answers `503` with `access_configured: unhealthy` while `/healthz` stays
green when its dependencies are healthy. The [Commerce healthcheck](../services/commerce/cmd/commerce/main.go)
uses `/healthz`. The [gateway](../gateway/cmd/gateway/main.go) reports readiness separately
and does not use that result to disable proxy routes.
Without it nothing, including the reconciler, can ever discharge ticket voiding
([ADR-062](adr/ADR-062-refund-reversal-reconciliation.md) §5).

`REFUND_REVERSAL_INTERVAL` (default `1m`) and `REFUND_REVERSAL_BATCH` (default `16`) tune the runner
that drives outstanding reversals. Operator surface and the meaning of each state:
[order recovery](runbooks/order-recovery.md#refund-reversal-reconciliation).

`EXCHANGE_REVERSAL_INTERVAL` (default `1m`) and `EXCHANGE_REVERSAL_BATCH` (default `16`) tune the
equivalent sweep for outstanding exchange obligations. Both are plain defaults with no compose `:?`
marker — they are tuning knobs, not credentials. Operator surface and the meaning of each state:
[order recovery](runbooks/order-recovery.md#exchange-obligation-sweep).

Base Compose does not forward these Commerce worker variables. Setting them only in `.env`
has no effect. Pass them explicitly with a local overlay; see the [worker register](configuration-reference.md#commerce-worker-settings).

## Compose host ports (dev defaults / smoke)

Published ports bind to `127.0.0.1`. The dev overlay defaults are gateway 8080, PostgreSQL 5432,
NATS 4222, Grafana 3000, Prometheus 9090, and OTLP 4318. Smoke and browser runs add a path-derived
slot to their own base port ranges. Read their startup line and [Docker's slot rule](docker.md),
not a fixed smoke-port pair.

## Secrets

The local stack uses per-clone throwaway credentials generated into `.env` by `make up`; isolated
smoke and browser stacks generate separate values for every run. None is production-grade. Never
commit real credentials or reuse local values outside development. See
[`conventions/security.md`](conventions/security.md).

## Back-office staff sign-in

Back Office sends staff sign-in to Catalog's `POST /staff/authenticate` through `GATEWAY_URL`.
It also uses `GATEWAY_URL` for the public venue list, other gateway Catalog routes, the public
order state, and ticket bundles. Back Office deliberately runs without `INTERNAL_SERVICE_TOKEN`.
That shared value opens most services' internal surfaces, including Inventory's operational holds.
Keep it out of the public-facing SSR process (ADR-042). Commerce's staff refund, void
and order read take neither that token nor a tenant from the request: they require
`COMMERCE_STAFF_WRITE_TOKEN` and the staff session's organizer assertion, which commerce verifies
with `COMMERCE_ORGANIZER_ASSERTION_PUBLIC_KEYS` (TKT-287).

Direct `/internal/` calls use the service URL. `CATALOG_URL` serves the operator channel list.
`COMMERCE_URL` serves staff order detail and refund writes. `INVENTORY_URL` serves staff
availability and channel allocations. `ACCESS_URL` serves ticket redelivery.

Set all five URLs to their final addresses with no trailing slash. A `3xx` leaves a write ambiguous
or a read unavailable ([ADR-088](adr/ADR-088-backoffice-upstream-redirects.md)).

`scripts/smoke.sh` provisions a throwaway account per run and passes it to the test process as
`SMOKE_STAFF_IDENTIFIER` / `SMOKE_STAFF_PASSWORD`. The password is generated per run and never
written to a file or the log.

## Access QR keys

`ACCESS_QR_PRIVATE_KEY` is the raw-base64 Ed25519 signing seed used only for issuance;
`ACCESS_QR_KID` must be an `access-qr/`-namespaced key identifier. `ACCESS_QR_PUBLIC_KEYS`
is the comma-separated `access-qr/<kid>=<raw-base64-public-key>` verifier keyring used by
the scan API. Access fails closed at startup if the keyring is invalid or does not include
the active key.

## Payments has its own internal credential

`PAYMENTS_INTERNAL_TOKEN` opens payments' internal surface — every charge, void, refund
and partial refund. It is **not** `INTERNAL_SERVICE_TOKEN`, which the other Go services hold:
before ai-review S8 a compromise of any one service yielded the whole platform's money
surface. Commerce is payments' only caller and holds both; it refuses to start when any
two of its four credentials are equal. The Compose stack does not give the shared token to payments,
which has no use for it. If a deployment gives it anyway, payments refuses to start when the two are equal.

The Commerce operator commands `record-refund-outcome`, `unwind-exchange` and `abandon-exchange`
call payments with this credential. Each command reads it with the validator payments uses. The
value must have at least 32 bytes and must differ from `INTERNAL_SERVICE_TOKEN`, and there is no
fallback to the shared token. Each command checks the credential before it opens the database
(TKT-595). `unwind-exchange` and `abandon-exchange` also call inventory, with `INVENTORY_URL` and
`INTERNAL_SERVICE_TOKEN`. For their setup, see the [order recovery runbook](runbooks/order-recovery.md).

This is a reduction, not a solution: compromising commerce still reaches payments. For the
Payments boundary, per-caller credentials or mTLS is the remaining production control. The shared
`INTERNAL_SERVICE_TOKEN` elsewhere also remains a testbed credential model, not a production
service-identity design.

## Ticket bundle links

`ACCESS_TICKET_LINK_KEY` signs the short-lived QR **image** URLs the ticket bundle hands
out (ai-review S2). Distinct from `ACCESS_QR_PRIVATE_KEY`: it proves a URL was minted
recently, not that a credential admits at a gate.

The order ref remains the bundle's bearer credential: forwarding "here are your tickets" is a
feature. What expires is the image URL, which is what ends up in a screenshot, a referrer header,
or a proxy log. The bundle page mints fresh links on every successful load, so a buyer with a valid
order reference can replace an expired image URL by reloading the bundle.

## Access: CATALOG_URL and ticket time zones

`CATALOG_URL` is the Catalog base URL that Access reads each ticket's performance time zone
from when it serves the ticket bundle (TKT-365,
[ADR-083](adr/ADR-083-access-reads-performance-time-zones-from-catalog.md)). Access refuses to
start without it. Access sends the shared `INTERNAL_SERVICE_TOKEN` and asks for at most 20
performances per request, all requests within one 1.5 s deadline. A request that fails or does
not finish in time leaves the zones it asked for `null`; zones from requests that succeeded are
kept. The bundle still loads, and the storefront shows a `null` zone's history times in labelled
UTC.

## Scanner devices

The scan routes require `X-Scanner-Token` from an enrolled device (ai-review S1). No
environment variable configures it: devices are enrolled per organizer with
`access enrol-scanner` and stored hashed. See [scanner enrollment](runbooks/scanner.md).

**Provisional pre-decision bounds** (TKT-557, ADR-085 §8 ticket 0). Access limits four steps that
run before any ticket decision to **500 ms each**: the device lookup, the initial policy read of a
live scan, and the single and pass transaction acquisitions. A step that passes its bound answers
`503`. The advisory device Touch after a successful lookup has its own **500 ms** bound and never
changes the answer. Both values are **PROVISIONAL**: TKT-557 ships them without load proof, and
TKT-560 qualifies them. They are code constants, not settings; a changed value needs an ADR-085
amendment. **Venue use after TKT-558 requires TKT-560 Done and the owner's selection of the bound
and of the acceptable offline-spill rate.** Nothing enforces that order: the operator must follow it.
The bound sets how many healthy but slow scans go offline at normal peak, not only latency.

## Access: `DATABASE_URL` must set `sslmode=disable`

Every Access command that opens its database refuses `DATABASE_URL` unless the string sets
`sslmode=disable` **explicitly** and the parsed configuration enables no TLS and no TLS fallback
(TKT-557 decision D21, recorded in ADR-085). This covers the server, `migrate`, and every database command of the
CLI (`lifecycle-backfill`, `verify-lifecycle`, `seal-lifecycle-epoch`, `set-lifecycle-mode` and the
scanner commands). `healthcheck` and `keygen` open no database. The refusal comes before any dial,
and its text does not contain the URL.

- The last `sslmode` in the string decides, as in pgx, in URL and keyword form. A keyword value can
  be quoted; text inside a value is never read as a key.
- `PGSSLMODE` in the environment cannot supply the setting, and it cannot override it.
- A later `ssl=true` in a URL turns TLS on, so that URL is refused too.

The three Access URLs in `compose.yaml` set it. Other services are not affected.

**Why, and what it costs.** Access answers a connect-time restart (SQLSTATE 57P03) or a full server
(53300) with a pre-decision `503` only when every connect attempt fails with a known class. With the
pgx default (`prefer`), a failed TLS attempt adds an error with no type, and the answer would be
`500`; after TKT-558 a routine database restart would then stop the gates. The Compose PostgreSQL has
no TLS, so `prefer` already ends in plaintext there: this costs no encryption. It is a
**Compose-only restriction**. A deployment with database TLS needs a new ADR and a new real-driver
probe first.

**DNS is availability only inside Compose.** A device lookup or scan step whose connect fails on DNS
answers `503`, because in Compose the name `postgres` is the database service and a DNS failure means
it is stopped or disconnected. Outside that topology a wrong host name gives the same error, and the
scanner can then admit offline. The check above does not prove that the host name is correct.

## Database passwords have no defaults

`POSTGRES_PASSWORD` and one password per service role (`CATALOG_DB_PASSWORD`,
`INVENTORY_DB_PASSWORD`, `COMMERCE_DB_PASSWORD`, `PAYMENTS_DB_PASSWORD`,
`ACCESS_DB_PASSWORD`) are required. Until ai-review S11 the superuser's password was the
committed literal `postgres` and each role's was its own **name**, so anything that could
reach the published port owned every database by typing the obvious thing.

`make up` generates all six into `.env`; the isolated stacks generate their own per run.
Init scripts apply these passwords only on first boot, against an empty data directory.
`make down` deletes the volumes and their data. It resets a disposable stack; it does not rotate
passwords in a retained database. For retained data, an authorized `ALTER ROLE` and matching credential update
must preserve database access. Do not regenerate a password beside an unchanged role.

## Published ports

`compose.yaml` publishes **only the gateway**. Direct loopback access to PostgreSQL,
NATS, Grafana, Prometheus and the five services lives in `compose.direct-ports.yaml`,
which `make up`, `scripts/smoke.sh` and `scripts/browser.sh` add (ai-review S11). Local
work is unchanged; a deployment built from `compose.yaml` no longer inherits a loopback
door into every internal surface.

## Signing keys have no defaults

`JOURNAL_SIGNING_KEY`, `ACCESS_QR_PRIVATE_KEY` / `ACCESS_QR_PUBLIC_KEYS` and
`ACCESS_LIFECYCLE_PRIVATE_KEY` / `ACCESS_LIFECYCLE_PUBLIC_KEYS` are **required**: Compose
refuses to start without them, and the binaries refuse the three values that used to be
their defaults, forever — the way `INTERNAL_SERVICE_TOKEN` refuses `local-service-token`
(TKT-83). Those three are in this repository's history, so they are published key material,
not secrets. A forged QR signed with the old seed passed `ed25519.Verify` at the gate, and a
forged checkpoint passed `access verify-lifecycle`.

`make up` generates each private secret independently per clone into `.env`
(`scripts/env-bootstrap.sh`); the isolated smoke and browser stacks generate their own per run
(`scripts/stack-env.sh`). Each Ed25519 public key is derived from its corresponding seed, and the
pair is written together. A fresh seed beside an old public key breaks verification; a fresh
public key beside an old seed leaves the old seed a valid signer.

`access keygen` prints one fresh `<seed> <public key>` pair for either namespace; the KID
decides which. Use it for a manual rotation.
