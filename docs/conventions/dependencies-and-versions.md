# Dependencies and versions

## Latest stable by default (owner directive, 2026-07-12)

This is a greenfield platform: every language, runtime and dependency targets its **latest stable
release**, looked up at implementation time — never assumed from memory. Applies to Go, Node,
TypeScript, Vite, PostgreSQL, Redis, NATS, GitHub Actions, linters, everything. Pinning behind
latest requires a stated compatibility reason, recorded next to the pin.

Current anchors (update as they move): Go 1.27.5 · Node 26.13.1 · pnpm 12 (pinned via `packageManager`,
which also enforces pnpm's supply-chain `minimumReleaseAge` policy) · PostgreSQL 18.7 · Vite 8 ·
React 19 · TypeScript `~7.0.2`. Read the manifests and lockfile for exact resolutions.
PostgreSQL 19 waits for TKT-597. The major upgrade needs `pg_upgrade` or a dump and restore of
existing volumes, an ADR-007 amendment, and a new check of the PostgreSQL ADR claims.

- **Hold: the TypeScript 6 API for `openapi-typescript`.** Every compiler in the repository is
  TypeScript 7. TypeScript 7 has no JavaScript compiler API, and `openapi-typescript` (latest
  7.13.0, peer `typescript: ^5.x`) calls that API. The root `typescript` dependency is therefore
  the alias `npm:@typescript/typescript6@~6.0.2`, Microsoft's side-by-side package for the TS 6
  API. It has no `tsc` binary. pnpm resolves a peer from the dependent's parent, so
  `packageExtensions` and `overrides` cannot point the peer elsewhere. `@hey-api/openapi-ts`
  0.99.0 also calls the TS JS API, so a generator change does not remove the hold. Remove the
  alias when an `openapi-typescript` release accepts `typescript@7`.
- **Local Node selection.** Run `nvm use` from the repo to select the Node 26.13.1 release
  pinned in `.nvmrc`.
- **Node 26 in CI and images.** CI and the web images use Node 26.13.1. Node 25+ has no Corepack.
  The web images install pnpm with npm. CI runs `corepack enable` before `setup-node`, with the
  runner's preinstalled Node; the pnpm shim then runs under Node 26.

### Go directive and holds (TKT-523)

- **The `go` directive in `go.work` and in every `go.mod` names the patch release, 1.27.5.** With
  `go 1.27.0`, the local `GOTOOLCHAIN=auto` selection can run 1.27.0, which has the standard-library
  advisories, while CI runs 1.27.5. The directive is a minimum, not a lock: a newer local Go can
  still run. `go.work` must be at least every module's directive.
- **A Go patch release can break the linter.** golangci-lint v2.13.2 cannot read the go1.27.2
  export data. `check-go-toolchain` compares minor versions only, so it stays green for that pair.
  After a Go bump, run `make lint-go`.
- **No Go module hold (2026-11-21).** `oapi-codegen` v2.9.0 does not import
  `github.com/dprotaso/go-yit`, `vmware-labs/yaml-jsonpath` or the Speakeasy modules. `go mod tidy`
  removed them from `services/catalog/go.mod`, and the TKT-523 holds on them ended.
- **Upstream-selected Go module paths (TKT-596, TKT-675).** `dlclark/regexp2` has a v2 path.
  `oapi-codegen` still imports `regexp2` v1, so the `// indirect` requirement stays on v1 until
  `oapi-codegen` moves. Since TKT-675 the OpenTelemetry OTLP exporters import `cenkalti/backoff/v7`,
  and the `// indirect` requirement is on `backoff/v7`. `backoff/v5` is not in the build list. v7 is
  the newest path. A v6 path exists, but no exporter uses it.
- **Hold: `golang.org/x/net` v0.64.0 and `golang.org/x/crypto` v0.60.0 (TKT-671).** These are not
  the latest releases (v0.65.0 and v0.61.0). The latest releases also raise `golang.org/x/sys` and
  `golang.org/x/text`, and those changes are outside the TKT-671 boundary. A later dependency
  update can raise these modules together.
- **npm comes with the Node image (TKT-596).** The web Dockerfiles install pnpm with the npm bundled
  in `node:26.13.1-alpine3.24` (npm 11.20.0). npm is not pinned on its own: it moves with the Node
  image pin.

## Executable dependency pins

Container base images use an exact release tag and multi-architecture manifest digest. GitHub
Actions use a full commit SHA with the corresponding release tag in a comment; tools installed by
an action also declare their exact version. This makes a reviewed commit reproducible even when an
upstream tag moves.

Dependabot checks all eight Go modules, the root pnpm workspace, GitHub Actions, Compose, and every
Dockerfile directory weekly. The Go modules have a `go-shared` cross-directory group by dependency
name for direct declarations; hosted proof is pending (see
[ADR-035](../adr/ADR-035-go-module-dependency-declarations.md), amendment TKT-663). An update PR must preserve both the human-readable version and its
matching immutable digest or SHA. Verify the pair against the upstream project's official registry
or release before merging; do not copy a digest between architecture-specific and multi-platform
manifests.

## One version per shared Go dependency (TKT-129, [ADR-035](../adr/ADR-035-go-module-dependency-declarations.md))

The eight Go modules ship as one deploy unit, so any dependency declared by two or more of them
declares **one** version. `make check` enforces it (`check-dep-drift`); a dependency only one module
imports is exempt. Realign with `go work sync` and commit the resulting `go.mod`/`go.sum` changes —
`go mod tidy` will not do it, having been measured as a no-op on a drifted tree.

**A manifest must also not declare *below* what the workspace selects** (TKT-265, ADR-035
§Amendment). MVS can raise a selected version through a transitive requirement without any `go.mod`
line changing, which leaves every manifest internally consistent while describing a build that is
not what happens — `check-dep-drift` cannot see it, because the versions all agree with each other
and simply agree on the wrong number. `make check` enforces this second direction separately
(`check-build-list-lag`). The repair is the same `go work sync`; what differs is that this check
resolves the module graph, so it **needs the module cache or the network** and fails closed rather
than reporting "no lag" when it cannot. An *absent* declaration is not lag — a module that does not
import a dependency should not pin it.

Dependabot `gomod` has one group, `go-shared`, with `group-by: dependency-name` (TKT-663, ADR-035
§Amendment). The configured intent is one PR for each dependency, across the directories that
declare that dependency directly. Grouping decided, hosted proof pending: no hosted Dependabot run
has shown this yet. The sampled Dependabot `gomod` PR titles did not target a directory where the
dependency is only `// indirect`. But a PR can also change `// indirect` rows in the module that
it targets: #608 raised an `// indirect` `otel` row in access (ADR-035 records the evidence).
Thus a PR for a mixed dependency (direct in some modules, `// indirect` in others, for example
`otel`) can leave the `// indirect` declarations in the other directories at the old version.
That is a prediction, not a proven result. Without the group, Dependabot opened one PR for each
dependency in each directory. A PR that leaves a shared declaration at two versions **will fail
the gate** at `check-dep-drift` until the siblings are raised. This can occur for a mixed
dependency, and for an ungrouped PR that bumps a dependency that two or more modules declare. A
dependency that only one module declares cannot fail that check. That is the check working: add a
`go work sync` commit to the PR.

## Go HTTP conventions (TKT-25 plan gate, 2026-07-12)

- **Services route with chi** (v5+): net/http-compatible, stdlib handlers, standard middleware
  (incl. otelhttp) works unmodified; subrouters + per-group middleware cover what stdlib ServeMux
  lacks (tenant extraction, auth groups, ADR-004 cache-header layers).
- **The gateway stays bare stdlib** (`httputil.ReverseProxy` + an explicit route table) — it is a
  route table, not an API.
- Rejected: Fiber (fasthttp breaks the net/http + OTel ecosystem), Gin/Echo (custom context types,
  no added value over OpenAPI codegen).
- All cross-service calls go through `obs.Client()` (W3C trace propagation); all servers wrap
  `obs.Middleware` + `obs.RequestLogger`.
- **Every outbound client is bounded, and the bounds nest** (TKT-116). Innermost first:
  recovery → payments **10s** (`services/commerce/cmd/commerce/main.go`), payments → Stripe **15s**
  (`psp.NewStripe`'s default), any service → peer **30s** (`obs.Client()`), and commerce's recovery
  grace period **120s** (`services/commerce/internal/store/recovery.go`). The grace period is the
  one that matters: an internal call that outlives it lets a live checkout and the recovery runner
  act on the same order. A call site needing something stricter still passes a per-request context —
  the gateway's health fan-out uses 2s. Never hand a money-path adapter `http.DefaultClient`; it has
  no timeout.
