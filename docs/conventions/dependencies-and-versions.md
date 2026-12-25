# Dependencies and versions

## Latest stable by default (owner directive, 2026-07-12)

This is a greenfield platform: every language, runtime and dependency targets its **latest stable
release**, looked up at implementation time — never assumed from memory. Applies to Go, Node,
TypeScript, Vite, PostgreSQL, Redis, NATS, GitHub Actions, linters, everything. Pinning behind
latest requires a stated compatibility reason, recorded next to the pin.

Current anchors (update as they move): Go 1.27.5 · Node 26.15.1 in the web images,
26.13.1 in CI and `.nvmrc` · pnpm 12 (pinned via `packageManager`,
which also enforces pnpm's supply-chain `minimumReleaseAge` policy) · PostgreSQL 18.7 · Vite 8 ·
React 19 · TypeScript `~7.1.2`. Read the manifests and lockfile for exact resolutions.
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
- **Node 26 in CI and images.** The web images use Node 26.15.1 since TKT-718. CI and `.nvmrc` stay
  at 26.13.1: that ticket covers the image pins only. CI unit tests thus run another Node release
  than the images. Both have ICU 78.3 and CLDR 48.0. Node 25+ has no Corepack.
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
- **Go module versions and holds (TKT-682, 2026-12-19; TKT-690, 2026-12-21).** `golang.org/x/net`
  is at v0.65.0 in the seven modules that declare it (`smoke` does not). Its companions
  `golang.org/x/sys` v0.51.0 and `golang.org/x/text` v0.45.0 are in all eight modules.
  `golang.org/x/crypto` is at v0.62.0, the latest release, in the five modules that declare it.
  Vulnerability check of 2026-12-21: advisories that apply to v0.62.0: none. The sources are the Go
  vulnerability index (`vuln.go.dev`) and an OSV query. govulncheck v1.10.0 found no vulnerability
  in the five modules. `go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp`
  is held at v0.72.0: v0.73.0 adds `url.query` to server spans and does not redact `token`, so a
  storefront span for `/<locale>/account/reset-password?token=...` would export the raw
  password-reset token (TKT-682 finding R1, follow-up TKT-686).
- **Versions held behind the latest release (TKT-690, 2026-12-21).** Each version below was selected
  for S-12. A newer release existed on that date.
    - `astro` 7.5.2 and `@astrojs/node` 11.2.1, not 7.5.3 and 11.2.2. The newer releases were about
      two hours old when the update was planned. They change client CSS chunking, the middleware CSP
      and the server bundles. Astro 7.5.2 passed `check` on #644 and the adapter 11.2.1 on #643, each
      without the other. The two versions together passed `check` on #670.
    - `oxlint` 1.98.0, not 1.99.0. 1.99.0 is a new minor release, and the ticket allows only a newer
      patch. 1.98.0 needs seven line suppressions in `web/scanner/src/App.tsx`, each with its reason.
      TKT-693 removes them.
- **Hold: `vite` 8.4.4 in the scanner, not 8.4.5 or 8.4.6 (TKT-718, 2026-12-25).** The Astro apps
  resolve vite 8.4.4, so the scanner stays on it and the repository has one vite version. 8.4.6
  also needs rolldown `~1.6.0`, a new minor release of 2026-12-23.
- **kin-openapi v0.154.0 accepts lowercase `t` and `z` in `date-time` (TKT-682).** The `date-time`
  format check follows RFC 3339 §5.6, so the contract validator now accepts `2026-01-02t03:04:05z`.
  The request bodies with `date-time` fields (catalog `POST /performances`, inventory
  `POST /internal/group-reservations` and `PUT /internal/slots/{id}/channel-allocations`, payments
  `POST /internal/facts`) decode them into `time.Time`, and Go's `time.Time` JSON decoding refuses
  the lowercase form. An otherwise valid, authorized request in that form now passes the
  validator and gets the handler's 400 instead of the validator's 400.
- **npm comes with the Node image (TKT-596).** The web Dockerfiles install pnpm with the npm bundled
  in `node:26.15.1-alpine3.24` (npm 11.21.3). npm is not pinned on its own: it moves with the Node
  image pin.

## Executable dependency pins

Container base images use an exact release tag and multi-architecture manifest digest. GitHub
Actions use a full commit SHA with the corresponding release tag in a comment; tools installed by
an action also declare their exact version. This makes a reviewed commit reproducible even when an
upstream tag moves.

Dependabot checks all eight Go modules, the root pnpm workspace, GitHub Actions, Compose, and every
Dockerfile directory weekly. The Go modules have a `go-shared` cross-directory group by dependency
name for direct declarations; hosted proof is pending: the COS 6 procedure applied to #657 to
#661 on 2026-12-19 left it open (see [ADR-035](../adr/ADR-035-go-module-dependency-declarations.md),
amendment TKT-663 and its TKT-682 result). An update PR must preserve both the human-readable version and its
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
declare that dependency directly. Grouping decided, hosted proof pending: hosted grouping is
unproven until ADR-035 COS 6 is met, and the hosted runs of 2026-12-14 and 2026-12-15 did not meet
it (S-10, TKT-682). The five PRs that Dependabot opened on 2026-12-15 showed this, as observations of those PRs
only: #657
(kin-openapi, all-direct) changed seven directories in one PR and passed `check-dep-drift`. #660
(otelslog) and #661 (otelhttp), both mixed dependencies, passed it with no companion change; they
also raised the `// indirect` rows in directories that do not declare the dependency directly.
#658 (`golang.org/x/net`) and #659 (`golang.org/x/crypto`) failed it: their new versions require
newer companions (`x/crypto`, `x/sys`, `x/text`), and a directory that declares a companion but not
the updated dependency kept the old companion version. ADR-035 records the evidence. Without the
group, Dependabot opened one PR for each dependency in each directory. A PR that leaves a shared
declaration at two versions **will fail the gate** at `check-dep-drift` until the siblings are
raised. This can occur for a mixed dependency, and for an ungrouped PR that bumps a dependency
that two or more modules declare. A dependency that only one module declares cannot fail that
check. That is the check working: add a `go work sync` commit to the PR.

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
