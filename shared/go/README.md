# Shared Go packages

Use this module for cross-service mechanics. Keep domain decisions in the service that owns
the data. A new shared package needs an [architecture decision](../../docs/adr/README.md).

| Task | Start here |
|---|---|
| OpenAPI enforcement | [contract](contract/http.go) validates requests and responses. [contractlint](contract/contractlint/) checks spec policy. Compare the service's router and [contract tests](../../docs/contracts.md). |
| Event compatibility | [domainevent](domainevent/envelope.go) defines the envelope. [durableconsumer](durableconsumer/wait.go) handles shutdown and termination. Each [consumer](../../docs/contracts.md#domain-events) chooses supported schemas and retry behavior. |
| HTTP and access controls | [httpx](httpx/) for HTTP helpers, [organizerassertion](organizerassertion/assertion.go) for verification, [ratelimit](ratelimit/) for limits |
| Start and stop | [service](service/service.go) starts a binary and [stops it](service/serve.go). See [ADR-091](../../docs/adr/ADR-091-shared-service-start-and-stop.md). |
| Runtime | [cmdline](cmdline/dispatch.go) dispatches binary commands, [runtimecfg](runtimecfg/) parses settings and [obs](obs/) handles telemetry and trace propagation. |
| Read freshness | [cachetier](cachetier/cachetier.go) maps TTLs to headers. Its [audit](cachetier/spec_audit_test.go) reads service specs outside this module. |
| Database tests | [pgtest](pgtest/pgtest.go) gives a test its own PostgreSQL schema and drops it. See [ADR-092](../../docs/adr/ADR-092-shared-test-schemas.md). |
| Offline test adapters | [fakepsp](fakepsp/tokens.go) defines fake payment tokens. [mail](mail/) provides the transactional mail port and fake. Access has a separate [delivery interface](../../services/access/internal/consumer/consumer.go). |

For a new CLI command, check the binary's registry. `Dispatch` starts the server only with
no arguments. Unknown commands and extra arguments to a no-argument command return exit code 2.

Find callers from the root with `git grep -n 'ticketing/shared/cachetier' -- '*.go'`,
substituting the package name. Run `go test -count=1 ./...` here to avoid stale cached
results, then test the callers. For dependency changes check
[ADR-035](../../docs/adr/ADR-035-go-module-dependency-declarations.md) and the
[workspace](../../go.work).
