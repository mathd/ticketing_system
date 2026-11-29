# ADR-073: Runtime bounds and service dependencies

Date: 2026-09-14

## Status

Accepted, TKT-336.

## Context

The validated review identified four runtime issues:

- The gateway's pooled transport had no deadline covering upstream headers and response bodies. A server write deadline limits client writes; it does not itself interrupt a blocked upstream read.
- The proxy did not create outbound client spans. Adding OpenTelemetry transport instrumentation introduces `url.full`, which includes the query and is set after span creation. The existing span processor sanitized only `url.path` in `OnStart`.
- Unknown CLI commands started the server, and commands registered without arguments ignored trailing input.
- Payments connected to NATS and included it in health checks despite having no publishers or subscribers. Compose also required the broker and stream initializer before starting payments.

## Decision

### Gateway deadline

Add one gateway-wide `GATEWAY_PROXY_TIMEOUT`. It defaults to `30s`. The gateway accepts it only when `30s ≤ GATEWAY_PROXY_TIMEOUT < HTTP_WRITE_TIMEOUT`, where `HTTP_WRITE_TIMEOUT` is the gateway's resolved value. Startup checks three conditions in this order, each with its own message: a positive duration, the `30s` floor, and the strict upper bound. The binary refuses an explicitly empty value. Compose replaces an empty value with the default.

The gateway resolves its HTTP timeouts with `runtimecfg.GatewayHTTPFromEnv()`. Its `HTTP_WRITE_TIMEOUT` fallback is `35s`. `HTTPFromEnv()` and the five services keep `30s`. Compose sets only the gateway's defaults to `HTTP_WRITE_TIMEOUT=${HTTP_WRITE_TIMEOUT:-35s}` and `GATEWAY_PROXY_TIMEOUT=${GATEWAY_PROXY_TIMEOUT:-30s}`; the shared `&go-env` anchor keeps `30s`. A shared `HTTP_WRITE_TIMEOUT` override still reaches the gateway, so an explicit `30s` or less now stops gateway startup.

The `30s` floor exists for the scanner (ADR-085 §2.4b). The scanner gives each scan, reconciliation and voided-ticket refresh 30 s, and its clock starts before the gateway's proxy timer. A budget of at least 30 s therefore cannot end the scanner's window early with a gateway 504. The first draft of this ADR used `25s`, which could do that. The five-second gap between the default proxy budget and the gateway write timeout is the same gap the `25s`/`30s` pair had.

The gateway keeps the TKT-557 check that `HTTP_WRITE_TIMEOUT` is at least `30s`, and runs it before the proxy check. With a `30s` proxy floor and a strict `proxy < write` rule, every write timeout that check refuses is also refused by the proxy check. The check only selects which message the operator sees.

`buildGateway` resolves this configuration and registers every proxied route with the resolved budget, before `run` creates any resource. Wrap `ReverseProxy.ServeHTTP` with `context.WithTimeoutCause`, derived from the incoming request context, with a private cause, and defer cancellation. The standard transport observes this context during upstream I/O. Before final response headers, `ErrorHandler` answers 504 only when `context.Cause` is that private cause. Every other error answers 502, including a transport error that wraps `context.DeadlineExceeded`, such as a dial timeout, and a parent context that expired or was canceled. ADR-085 states that a gateway 504 comes only after the full proxy budget. That statement holds by construction because of this cause check. After headers, the proxy aborts a stalled response body. ReverseProxy also closes upgraded connections when the request context expires.

Keep the existing connection pools and add no application retry. A response-header timeout alone cannot cover a stalled body. Custom body wrappers would duplicate cancellation and upgrade handling already provided by `net/http`.

### Proxy tracing and URL sanitization

Wrap the pooled gateway transport with `obs.WrapTransport`. Use the shared W3C propagator explicitly in transport and handler instrumentation. Production continues to use the provider installed by `obs.Setup`.

Retain early `url.path` sanitization in `OnStart`. In `OnEnd`, pass the next processor a read-only span wrapper with sanitized attributes. Sanitize `url.path` again and sanitize the decoded path in `url.full`. Remove query, fragment, userinfo, and stale `RawPath`; clear unparseable or opaque URLs. This covers client URL attributes added after span creation without changing the outgoing request.

Verify exported client spans through the production setup path, and verify parentage through the actual gateway transport. Tests must observe the client span as well as downstream trace continuity.

### CLI dispatch

An empty argument list starts the server. Unknown command names return a nonzero status and an error. `WithoutArgs` and `ExitStatus` reject trailing arguments before invoking their callbacks. `WithArgs` forwards the tail unchanged. The gateway adopts the shared dispatcher used by the five services.

### Payments dependencies

Remove the payments runtime NATS connection and health probe. Both `/healthz` and `/readyz` check PostgreSQL. Remove the supplied `NATS_URL` and override Compose dependencies to retain only healthy PostgreSQL and the completed payments migration.

Retain the broker's deny-all payments principal and its negative ACL tests for compatibility. ADR-072 records this distinction.

## Consequences

- Stalled upstream reads are canceled at the proxy deadline. The bound covers active upstream I/O. It does not guarantee delivery of a 504 to a disconnected or blocked client, or limit the number of concurrent requests. The server read and write limits stay in force.
- With the defaults, a stalled upstream or an upgraded connection holds gateway resources for 30 s, five seconds more than the first draft. Explicit overrides can extend that period.
- Streams and upgraded connections exceeding the deadline close. Longer-lived streams require coordinated proxy and server timeout settings.
- An operator `.env` that sets `HTTP_WRITE_TIMEOUT=30s` now stops gateway startup with the proxy upper-bound message. Remove the override to use the split defaults, or set it above the selected proxy budget.
- The gateway cannot undo an Access commit. With the defaults, the proxy timer expires before Access's 30 s write deadline, so a response Access commits at that boundary becomes a gateway 504 and its occurrence stays uncertain. ADR-085 §2.4c records this race; this decision does not remove it.
- Gateway requests create client spans and propagate their context downstream. URL attributes pass through export-time sanitization; this is not a guarantee about arbitrary application-defined span attributes or events.
- CLI typos fail before starting a server or running a command.
- Payments startup and database health no longer depend on NATS. Charges still require the PSP, and the wider checkout workflow still uses NATS.

## References

- [Acceptance specification](../product/tkt-336-runtime-bounds-and-service-dependencies.md)
- [ADR-002: Services from day one](ADR-002-services-from-day-one.md)
- [ADR-007: PostgreSQL and NATS](ADR-007-postgres-nats.md)
- [ADR-012: Ticket issuance and QR credentials](ADR-012-ticket-issuance-and-qr-credentials.md)
- [ADR-022: Out-of-band service migrations](ADR-022-out-of-band-service-migrations.md)
- [ADR-072: NATS publisher ACLs](ADR-072-nats-publisher-acls.md)
