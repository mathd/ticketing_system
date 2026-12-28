# Gateway

The public entry point is [cmd/gateway/main.go](cmd/gateway/main.go). To trace a request,
find its prefix in `routes`, then follow `buildGateway` → `registerProxyRoutes` → `apiProxy`.

| Request | Next stop |
|---|---|
| `/api/<service>/…` | The proxy strips the registered service prefix. Match the remaining path in the service router and [contract](../docs/contracts.md). |
| `/admin/`, `/scanner/`, fallback `/` | The original path reaches [Back Office](../web/backoffice/README.md), [Scanner](../web/scanner/README.md) or [Storefront](../web/storefront/README.md). |
| `/healthz` | Gateway liveness only |
| `/healthz/all`, `/readyz` | `registerHealthRoutes` probes the five API backends for health or readiness. Web apps are outside this fan-out. |

For an unexpected 404, check `denyEncodedSeparators` and the explicit `internal/` child
registration first. The `edgeDenied` body distinguishes a gateway refusal from a downstream 404.
A new service route under a registered prefix can be public without a gateway edit.
Check the service guard under [ADR-043](../docs/adr/ADR-043-where-a-service-auth-guard-lives.md).

For a failed write, check `markWriteNonReplayable` and the [transport tests](cmd/gateway/write_replay_test.go).
The gateway does not replay writes. Before headers, its own proxy timeout yields 504 and other
proxy errors yield 502. A body failure after headers aborts the response. The default proxy
budget is 30 s. The write timeout defaults to 35 s and must leave at least 5 s of headroom.
See [configuration](../docs/configuration.md#gateway) and [ADR-073](../docs/adr/ADR-073-runtime-bounds-and-service-dependencies.md).

For a browser-only failure, inspect `securityHeaders`, the forwarded headers in `apiProxy`
and the app's origin check. Upstream URLs come from [Compose](../compose.yaml).

Run `go test -count=1 ./...` here. [main_test.go](cmd/gateway/main_test.go) covers route
refusals, forwarding, readiness and headers. Use [smoke](../smoke/README.md) for the composed
route and [browser tests](../test/browser/README.md) for actual submissions.
