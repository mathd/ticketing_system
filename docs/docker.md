# Docker and Compose

Base stack: [compose.yaml](../compose.yaml), default project `ticketing`. It publishes only the gateway.
`make up` bootstraps local credentials and adds the direct-port overlay.

| Overlay | Role |
|---|---|
| `compose.direct-ports.yaml` | Loopback infrastructure and service diagnostics, added by make up and test harnesses |
| `compose.smoke.yaml` | Package host-built artifacts for fast smoke/browser checks |
| `compose.onsale-load.yaml` | Real load-proof database instrumentation |
| `compose.smoke-cadence.yaml` | Accelerated isolated-stack worker cadence |

The harness determines its exact overlay list; see `scripts/smoke.sh` and `scripts/browser.sh`.

## Containers


| Service | Image / build | Notes |
|---|---|---|
| postgres | `postgres:18.7-trixie` (digest-pinned) | init script creates 5 DBs + roles, CONNECT revoked cross-service (ADR-007) |
| nats | `nats:2.15.3-alpine3.22` (digest-pinned), `-js -sd /data` | file-backed JetStream on a named volume; monitoring on 8222 |
| nats-init | `natsio/nats-box:0.20.2` (digest-pinned, one-shot) | provisions the `PLATFORM` stream at stack init (ADR-007) |
| lgtm | `grafana/otel-lgtm:0.44.0` (digest-pinned) | collector + Tempo + Loki + Prometheus + Grafana (:3000) |
| `<svc>`-migrate | `build/go.Dockerfile`, `command: ["migrate"]` | one per Go service, from the `x-migrate-job` anchor; each service waits on its own with `service_completed_successfully` (ADR-022) |
| access-lifecycle-backfill | `build/go.Dockerfile` (one-shot) | runs after `access-migrate`; backfills the lifecycle trail |
| catalog…access | `build/go.Dockerfile` (arg `PKG`) | distroless static; healthcheck = `/app healthcheck` subcommand (no shell in image) |
| gateway | `build/go.Dockerfile` | only published app port (:8080) |
| storefront | `web/storefront/Dockerfile` | Astro 7 SSR standalone build on Node, `/healthz` |
| backoffice | `web/backoffice/Dockerfile` | Astro 7 SSR back-office shell behind `/admin/` (ADR-042); root build context for the pnpm lockfile |
| scanner | `web/scanner/Dockerfile` | pnpm build stage → nginx under `/scanner/`, `/healthz` |

Published host ports are env-overridable (`GATEWAY_PORT`, `POSTGRES_PORT`, `NATS_PORT`,
`GRAFANA_PORT`, `PROM_PORT`, `OTLP_PORT`) — published infra ports bind to `127.0.0.1` only; that's how `make smoke` runs an isolated copy
beside your dev stack. `scripts/stack-env.sh` derives a **slot** from the checkout path *and* the
stack name:

```bash
SLOT=$(( $(printf '%s/%s' "$ROOT" "$STACK" | cksum | cut -d' ' -f1) % 40 ))
```

The `printf` matters if you reproduce this by hand: it emits no trailing newline, and `echo`
instead changes the checksum and so the slot. Because `$STACK` is part of the input, the smoke and
browser stacks in one worktree normally get *different* slots.

The script shifts every port by the slot (gateway `18080+slot`, postgres `15432+slot`, and so on).
Unless `SMOKE_COMPOSE_PROJECT` explicitly overrides it, the Compose project is derived separately
as `ticketing-<stack>-<path-digest>`. Two checkout paths that land in the same 40-slot port range
therefore keep distinct containers and volumes; the second stack fails on the occupied ports
instead of gaining authority to tear down the first. Do not assume a literal project name or port
in scripts; read the exported values instead.

Gotchas already paid for:

- Distroless images have no shell/curl: container healthchecks exec the service binary's
  `healthcheck` subcommand.
- nginx must listen on `[::]` too — healthcheck probes hit `127.0.0.1` explicitly.
- Go images build from the repo root context (one Go module); the scanner also builds
  from the root context to see the pnpm workspace lockfile.
- OTel export cadence is tightened via env (`OTEL_METRIC_EXPORT_INTERVAL=5000` etc.) so
  telemetry is queryable within seconds locally.
