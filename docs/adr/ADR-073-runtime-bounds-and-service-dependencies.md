# ADR-073: Runtime bounds and service dependencies

Date: 2026-09-14

## Status

Accepted, TKT-336.

**Amended by TKT-632 (2026-12-01)**, *Gateway deadline and the retry rule only.* The gateway now
requires at least `5s` between `GATEWAY_PROXY_TIMEOUT` and its `HTTP_WRITE_TIMEOUT`, with its own
startup message. The gateway transport never sends a proxied write a second time. The replaced
wording is kept at each changed paragraph.

**Amended by TKT-636 (2026-12-02)**, *the scanner deadlines in Gateway deadline only.* The `30s`
floor serves the live scan's decision window. Reconciliation has a 15-second abort timer for each
batch, and the gateway budget bounds each proxied voided-ticket feed page. The replaced wording is
kept at the changed paragraph.

## Context

The validated review identified four runtime issues:

- The gateway's pooled transport had no deadline covering upstream headers and response bodies. A server write deadline limits client writes; it does not itself interrupt a blocked upstream read.
- The proxy did not create outbound client spans. Adding OpenTelemetry transport instrumentation introduces `url.full`, which includes the query and is set after span creation. The existing span processor sanitized only `url.path` in `OnStart`.
- Unknown CLI commands started the server, and commands registered without arguments ignored trailing input.
- Payments connected to NATS and included it in health checks despite having no publishers or subscribers. Compose also required the broker and stream initializer before starting payments.

## Decision

### Gateway deadline

Add one gateway-wide `GATEWAY_PROXY_TIMEOUT`. It defaults to `30s`. The gateway accepts it only when `30s ≤ GATEWAY_PROXY_TIMEOUT` and `GATEWAY_PROXY_TIMEOUT + 5s ≤ HTTP_WRITE_TIMEOUT`, where `HTTP_WRITE_TIMEOUT` is the gateway's resolved value. Startup checks four conditions in this order, each with its own message: a positive duration, the `30s` floor, the strict upper bound, and the `5s` write headroom. The binary refuses an explicitly empty value. Compose replaces an empty value with the default.

> **Amended by TKT-632.** The original text was: "The gateway accepts it only when `30s ≤ GATEWAY_PROXY_TIMEOUT < HTTP_WRITE_TIMEOUT` [...] Startup checks three conditions in this order [...]: a positive duration, the `30s` floor, and the strict upper bound." The server write deadline starts when the request headers are read, before the proxy timer starts in the handler. A narrow gap could therefore close the write window before the gateway sends its pre-header 504. The strict upper bound stays before the headroom check, so an equal or reversed pair keeps the upper-bound message. The headroom message names both variables, both resolved values, and the `5s` minimum. The gap is inclusive: the default `30s`/`35s` pair and the `40s`/`45s` override are exactly at the boundary and stay valid. The `5s` value is a policy choice that keeps these two pairs. It is not derived from a measured need. The `5s` gap is nominal. The time from reading the request headers to the start of the proxy timer uses part of it, so the gateway has a little less than `5s` to send its 504. The headroom gives the gateway time to send a 504 to a responsive client. A blocked or disconnected client, or a gateway that stalls past the margin, can still lose that response.

The gateway resolves its HTTP timeouts with `runtimecfg.GatewayHTTPFromEnv()`. Its `HTTP_WRITE_TIMEOUT` fallback is `35s`. `HTTPFromEnv()` and the five services keep `30s`. Compose sets only the gateway's defaults to `HTTP_WRITE_TIMEOUT=${HTTP_WRITE_TIMEOUT:-35s}` and `GATEWAY_PROXY_TIMEOUT=${GATEWAY_PROXY_TIMEOUT:-30s}`; the shared `&go-env` anchor keeps `30s`. A shared `HTTP_WRITE_TIMEOUT` override still reaches the gateway, so an explicit `30s` or less now stops gateway startup.

The `30s` floor exists for the scanner (ADR-085 §2.4b). A live scan has a 30 s decision window, and its scan clock starts before the scanner sends the request, so before the gateway's proxy timer. A budget of at least 30 s therefore cannot end the live scan's window early with a gateway 504. Reconciliation has its own deadline: the scanner starts a 15 s abort timer for each batch and clears it after the fetch and the response decode, before it applies the results locally. The voided-ticket refresh fetches pages until the cursor is `null`. The gateway bounds each proxied page with its proxy budget, and the browser has no deadline for the full refresh. The first draft of this ADR used `25s`, which could end a live scan's window early. The five-second gap between the default proxy budget and the gateway write timeout is the same gap the `25s`/`30s` pair had.

> **Amended by TKT-636.** The original text was: "The scanner gives each scan, reconciliation and voided-ticket refresh 30 s, and its clock starts before the gateway's proxy timer. A budget of at least 30 s therefore cannot end the scanner's window early with a gateway 504. The first draft of this ADR used `25s`, which could do that." The scanner gives 30 s only to the live scan. Reconciliation uses a 15 s timer for each batch, and the voided-ticket refresh has no browser deadline.

The gateway keeps the TKT-557 check that `HTTP_WRITE_TIMEOUT` is at least `30s`, and runs it before the proxy check. With a `30s` proxy floor and the `5s` headroom, every write timeout that check refuses is also refused by the proxy checks. For a write timeout below `30s`, the check only selects which message the operator sees. This order applies with every proxy budget: for example, a `40s` budget with a `29s` write timeout gets the TKT-557 write-floor message, not the proxy upper-bound message. The proxy checks also refuse a write timeout from `30s` to below `35s`, which the TKT-557 check accepts.

> **Amended by TKT-632.** The original text was: "With a `30s` proxy floor and a strict `proxy < write` rule, every write timeout that check refuses is also refused by the proxy check. The check only selects which message the operator sees."

`buildGateway` resolves this configuration and registers every proxied route with the resolved budget, before `run` creates any resource. Wrap `ReverseProxy.ServeHTTP` with `context.WithTimeoutCause`, derived from the incoming request context, with a private cause, and defer cancellation. The standard transport observes this context during upstream I/O. Before final response headers, `ErrorHandler` answers 504 only when `context.Cause` is that private cause. Every other error answers 502, including a transport error that wraps `context.DeadlineExceeded`, such as a dial timeout, and a parent context that expired or was canceled. ADR-085 states that a gateway 504 comes only after the full proxy budget. That statement holds by construction because of this cause check. After headers, the proxy aborts a stalled response body. ReverseProxy also closes upgraded connections when the request context expires.

Keep the existing connection pools and add no application retry. A response-header timeout alone cannot cover a stalled body. Custom body wrappers would duplicate cancellation and upgrade handling already provided by `net/http`.

### Gateway write retries (TKT-632)

The gateway transport never sends a proxied write a second time. A write is every method other than `GET`, `HEAD`, `OPTIONS` and `TRACE`. The rule applies with or without a body, and with or without an idempotency header.

Go 1.27.4's HTTP/1 transport resends a request on a reused connection that fails before the first response byte when two conditions are true. First, the request has no body, or it can rewind its body with `GetBody`. Second, the method is one of the four read methods, or the request carries `Idempotency-Key` or `X-Idempotency-Key`. It also resends a request with no body or with `GetBody` when it wrote no byte (`nothingWrittenError`). Before TKT-632, a bodyless staff write with an idempotency header, for example `POST /api/catalog/performances/{id}/reopen`, could therefore reach the upstream twice. TKT-336 COS-2 prohibits application-level retries and request-body replays on writes. TKT-632 extends that rule to transport resends of bodyless writes.

`apiProxy.Rewrite` marks each outbound write as non-replayable. It clears `GetBody`. When the body is nil or `http.NoBody`, it sets an empty reader that is not `http.NoBody`. ReverseProxy sets a zero-length inbound body to nil before `Rewrite`, so every bodyless write gets the empty reader. A body that is not nil, not `http.NoBody`, and has no `GetBody` fails each replay condition above. The transport, its pools, its tracing, the forwarded headers, both idempotency header values and the request context do not change.

Retries that remain:

- `GET`, `HEAD`, `OPTIONS` and `TRACE` keep the standard transport retries.
- Writes have no transport retry. Two other Go retries also stop for writes:
  - `nothingWrittenError`: the transport wrote no byte of the request on a reused connection. Go sends the request again when it has no body or has `GetBody`. This retry does not look at the method or at an idempotency header, so before TKT-632 it applied to every bodyless write.
  - `errServerClosedIdle`: the transport saw the server close the connection while it was idle. Go handles this error separately and sends the request again only when the request is replayable by the two conditions above. Before TKT-632 it applied to a bodyless write with an idempotency header.

  That loss is forced: the same non-replayable body that stops a replay after the upstream read the request also stops these two retries. A bodyless write that meets either failure now gets a 502, as a body-bearing write already did. It gets a 504 if the proxy budget has expired at the time `ErrorHandler` checks the context.

The HTTP/1 framing of a bodyless write changes. Over HTTP/1, Go frames a bodyless `POST`, `PUT` or `PATCH` as `Transfer-Encoding: chunked` with a zero-length body. It still sends no payload byte. A bodyless `DELETE` is still sent without a body. A Catalog API test sends `POST /performances/{id}/reopen` with this framing through the contract-validated router and gets the normal 200. The other services' write operations with this framing are not verified by a dedicated test. A search of service and web source for `ContentLength`, `Content-Length` and `TransferEncoding` found no inbound check that depends on zero-length framing.

In the Go 1.27.4 source, the same body condition also stops HTTP/2 from resending a stream after `REFUSED_STREAM` or a retryable `GOAWAY`. HTTP/2 can still replace an unusable connection before it sends the stream (`errClientConnUnusable`). No request reaches the upstream on the unusable connection, so the write is still sent at most once. These HTTP/2 paths are not tested: all upstreams are plain `http://`, and the transport does not enable h2c.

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
- An operator `.env` that sets `HTTP_WRITE_TIMEOUT=30s` now stops gateway startup with the proxy upper-bound message. Since TKT-632, with the default `30s` proxy budget, a value above `30s` and below `35s` stops it with the headroom message. With a larger proxy budget, a write timeout from `30s` to the budget gets the upper-bound message, and a write timeout less than `5s` above the budget gets the headroom message. Each proxy message applies only when the earlier startup checks pass. A write timeout below `30s` gets the TKT-557 write-floor message first, for example `29s` with a `40s` budget. Removing the override restores the split defaults only with the default proxy budget, because the `35s` fallback is `5s` above `30s`. With another budget, set `HTTP_WRITE_TIMEOUT` at least `5s` above the resolved budget, for example `45s` with `40s`.
- Since TKT-632, a proxied write reaches the upstream at most once. When the reused connection of a write fails before upstream headers, the gateway answers 504 if the proxy budget has expired at the time `ErrorHandler` checks the context, and 502 otherwise. This includes a bodyless write that Go formerly sent again after a `nothingWrittenError` or `errServerClosedIdle`. A client that wants to try again must send a new request.
- The gateway cannot undo an Access commit. With the defaults, the proxy timer expires before Access's 30 s write deadline, so a response Access commits at that boundary becomes a gateway 504 and its occurrence stays uncertain. ADR-085 §2.4b records this race; this decision does not remove it.
- Gateway requests create client spans and propagate their context downstream. URL attributes pass through export-time sanitization; this is not a guarantee about arbitrary application-defined span attributes or events.
- CLI typos fail before starting a server or running a command.
- Payments startup and database health no longer depend on NATS. Charges still require the PSP, and the wider checkout workflow still uses NATS.

## References

- [Acceptance specification](../product/tkt-336-runtime-bounds-and-service-dependencies.md)
- [ADR-085 §2.4b: runtime limits](scanner-outcomes/state-model.md#24b-runtime-limits-and-closed-classes-adr-085-d35adr-085-d39)
- [ADR-002: Services from day one](ADR-002-services-from-day-one.md)
- [ADR-007: PostgreSQL and NATS](ADR-007-postgres-nats.md)
- [ADR-012: Ticket issuance and QR credentials](ADR-012-ticket-issuance-and-qr-credentials.md)
- [ADR-022: Out-of-band service migrations](ADR-022-out-of-band-service-migrations.md)
- [ADR-072: NATS publisher ACLs](ADR-072-nats-publisher-acls.md)
