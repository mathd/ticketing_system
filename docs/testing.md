# Testing

Run `make check`. The wrapper locks the tree and writes `.gate.verdict`; never edit tracked
files while it runs or call `make check-all` directly. CI runs the same stages as parallel parts,
plus the gate self-test (see [Parallel parts in CI](#parallel-parts-in-ci)).
[Makefile](../Makefile) is the executable stage order. At this revision it is:

```text
deps -> check-generate -> check-dep-drift -> check-build-list-lag
-> check-security-workflow-trigger -> check-scan-allowlist
-> check-hermetic-workflow-trigger -> check-check-workflow-trigger
-> check-adr-numbers -> check-markdown-links -> check-hooks -> check-go-toolchain
-> lint -> check-astro-image-premise -> check-go-standalone -> test -> build -> smoke
```

`check-generate` compares the twelve [generated contract outputs](contracts.md) with HEAD.
Commit authorized regeneration before the gate. The scan allowlist and Astro image-premise
checks cover the accepted risks in [security policy](conventions/security.md).
Markdown checks confirm file targets, not heading fragments or external URLs.
[Engineering rules](conventions/engineering-rules.md) govern assertion tiers and fixture proof.

## Stages

| Stage | Go | TS |
|---|---|---|
| deps | — | `pnpm install --frozen-lockfile` |
| dep-drift | one version per dependency across the eight modules — manifest-only and offline ([ADR-035](adr/ADR-035-go-module-dependency-declarations.md)) | — |
| build-list-lag | no module declares **below** the version the workspace selects ([ADR-035](adr/ADR-035-go-module-dependency-declarations.md) §Amendment). Resolves the module graph via `go list -m`, so unlike dep-drift it **needs the module cache or network**; fails closed (exit 2) when the graph cannot be resolved | — |
| lint | golangci-lint (pinned) per module (`--build-tags smoke`) | `oxlint --deny-warnings` |
| standalone | workspace-disabled, network-disabled readonly package loading for every Go module | — |
| test | `go test` per module | `vitest run` (jsdom + testing-library) |
| build | `go build` + `go vet` per module | Scanner: `tsc -b && vite build`; Storefront and Back Office: `astro sync && tsc --noEmit && astro build` |
| smoke | `smoke/` suite via `scripts/smoke.sh` | — |

## Smoke build paths (TKT-42)

Per-PR/local smoke packages **host-built artifacts** into the images: static Go binaries
(`make build-gate-linux`, `CGO_ENABLED=0 GOOS=linux`) and the Scanner, Storefront, and Back Office
`dist` directories (from `build-ts`). `compose.smoke.yaml` selects the packaging-only
`build/go-bin.Dockerfile` and each web application's `Dockerfile.smoke`. This removes the
in-Docker compiles that dominated gate time (CI daemons are cold; `RUN` cache mounts don't
persist).

The **hermetic** in-Docker build path (`build/go.Dockerfile` and each web application's
`Dockerfile`) is still what `make up` uses. `.github/workflows/hermetic.yaml` exercises it
end-to-end with `make smoke-hermetic`, weekly on main and on any PR touching the build files
(Dockerfiles, Compose files, `.dockerignore`, or `go.work*`). `make smoke-hermetic` runs only the
`e2e` and `e2e-slow` parts. The `services-*` parts run `go test` on the host and use no image built
in Docker, so `make check` already covers them on the same commit.

## Parallel parts in CI

[ADR-086](adr/ADR-086-parallel-ci-gate-parts.md). `scripts/smoke.sh` has four parts, listed in
`SMOKE_ALL_PARTS` and selected by `SMOKE_PARTS` (default `all`):

| Part | What it runs |
|---|---|
| `services-inventory` | inventory's DB-backed service tests |
| `services-rest` | the DB-backed service tests of commerce, access, catalog and payments, and the `payments_store_smoke` journal checks |
| `e2e` | the `smoke/` module with `-skip` of `SMOKE_SLOW_TESTS`, then the post-suite integrity checks |
| `e2e-slow` | the `smoke/` module with `-run` of `SMOKE_SLOW_TESTS` |

The local `make check` runs all four on one stack, and the `smoke/` module once with no filter. CI
runs `gate-static` (`make check-all` with no smoke part) and one job per part, each on its own
stack, and the `check` job fails unless all five succeeded. `-run R` and `-skip R` with one `R`
select complementary sets of tests. The `e2e-slow` part fails unless each name in
`SMOKE_SLOW_TESTS` reports `--- PASS`, so a renamed slow test cannot make it pass empty.

Two differences from the local run, both deliberate:

- The coverage gate in `TestMain` runs only when `-run` is unset. In CI it runs in the `e2e` part,
  over the operations that part drives. An operation that only a slow test drives fails it.
- The post-suite integrity checks run in the `e2e` part, over the data of its stack only. The slow
  tests use GA venues and write no seat map, so `reconcile-pins` cannot run over their stack alone.
  Their journal and lifecycle data is not verified in CI. The local and hermetic runs share one
  stack, so there the checks still read the data of the whole suite.

To run one part locally: `SMOKE_PARTS=e2e-slow make smoke`. Its result is not a gate verdict.

Gate timings measured on TKT-42 (before → after):

| run | before | after |
|---|---|---|
| CI `make check` | 10m32 | 5m14 (cold caches; warm is lower) |
| CI `gate-selftest` | 2m32 | 45s |
| local `make check` (warm) | ~10m | 1m29 |
| hermetic smoke | in every PR run | 6m20, weekly + build-file PRs only |

## The smoke seam

`smoke/smoke_test.go` (build tag `smoke`) is black-box against the composed stack through
the gateway, plus named infra assertions:

- `/healthz/all` — all five services up
- storefront and scanner served through the gateway
- trace propagation — a caller-chosen trace id appears in gateway **and** service JSON logs
- JetStream — the `PLATFORM` stream exists from stack init (nats-init) + publish/durable consume
- NATS publisher ACLs — real-broker enforcement of unauthenticated publish refusal, cross-prefix
  publication refusal, payments zero-rights connection, and residual credentialed forgery pinning
  (ADR-072, `smoke/nats_acl_test.go`). Operator-identity isolation is asserted on the CONTAINER
  ENVIRONMENT, not on a broker refusal: the property is "no other component holds this password",
  and a broker cannot report who else was given one
- DB credential isolation — service A's role cannot connect to service B's database
- metrics ingestion — `http_server_*` series queryable in Prometheus after traffic
- checkout-path dashboard (TKT-337, `smoke/checkout_dashboard_test.go`) — Grafana serves the
  provisioned dashboard, and each panel query runs through Grafana's `/api/ds/query`. After two
  `fake-auth-hold` checkouts, payments shows a 5xx rate above 0 and commerce and gateway show 0.
  The trace panel finds the test's own traced checkout, and Tempo returns its spans. The
  induced slow-inventory example in `smoke/checkout_dashboard_induced_test.go` is opt-in
  (`SMOKE_CHECKOUT_DASHBOARD_INDUCE=1`) and is not part of the gate:
  [procedure and evidence](./verification/checkout-dashboard/README.md)
- checkout-path 5xx alert (TKT-338, `smoke/checkout_alert_test.go`) — Grafana serves the
  provisioned rule, and its four per-service instances are Normal. After two `fake-auth-hold`
  checkouts, the payments instance is Alerting and the other three stay Normal. It is Normal
  again after the 1-minute window: [rule and limits](./verification/checkout-dashboard/README.md#checkout-path-5xx-alert-tkt-338)
- US-004/006 checkout and gate scan — authoritative EUR price, capture+confirm,
  issuance/delivery, accepted scan, trace-derived duplicate rejection, and a concurrent
  real-PostgreSQL redemption race
- ADR-003 journal — `payments verify-journal` runs against the populated smoke database
  before Compose teardown and fails the gate on a gap, hash or signature mismatch

Run `make browser` for the reproducible browser check. The checkout spec creates a published offer,
submits successful and declined payments, opens the guest ticket page, pairs a scanner, and checks
accepted and duplicate scans. It requires real Google Chrome and `zbarimg` from the host's ZBar
command-line tools. The spec decodes the PNG the ticket page loaded and submits that decoded value,
so a broken image route cannot pass through a direct ticket-bundle fallback. The screenshots in `docs/verification/checkout/` and
`docs/verification/ticket-delivery/` record earlier manual proof runs. The scanner timing journey
does rewrite tracked evidence; see the preservation requirement below.

## Historical scanner browser prerequisites

The maintained scanner suite builds two frozen clients from Git. The object database must contain
`ec336db814d719130cdefd263ca84be73b9f06e2` for the old-reader upgrade check and
`3752a96a16a2ed6e7fe267206c3dbd05bf5271bf` for predecessor Exit compatibility. A shallow clone can
lack these objects. Check both with `git cat-file -e <commit>^{commit}` before the run.

The historical baselines pin pnpm `11.12.0`, a broken release that pnpm `12.22.0` refuses to
install. Each harness therefore sets `packageManager` to `pnpm@11.13.1` in its extracted copy, after
it records the original source manifest, and asserts that version. The pin stays on `11.13.1`, behind
the `latest-11` release, on purpose: it is the nearest working release to the baselines' `11.12.0`, so
the rebuilt historical clients stay close to the original build. A newer 11.x changes a maintained
browser fixture and needs its own mutation and repeat runs (TKT-596 review R1-1).
The current workspace requires `12.22.0`. Use a manifest-aware pnpm that selects the version from
the working directory, such as
pnpm `12.22.0` with its own version management. A pnpm that ignores `packageManager` fails the
historical version assertions.
Cache both package-manager versions and the packages selected by both historical lockfiles before
running the suite. Historical installs use `--offline --frozen-lockfile`, so an empty or incomplete
store fails a prerequisite before the browser assertions. The code establishes these requirements;
a clean-host bootstrap for both historical workspaces has not been verified.

The [scanner entrypoint](../test/browser/scanner.mjs) maintains these combined checks:

- [Entry reasons](../test/browser/lib/scanner-entry-reasons.mjs): refusal instructions and local outcomes, including real Access policy refusals.
- [Mixed reconciliation](../test/browser/lib/scanner-mixed.mjs): seven rows, wire fields, results, local transitions and Access facts.
- [Sync lifecycle](../test/browser/lib/scanner-sync-lifecycle.mjs): queue refresh, native focus and
  real storage contention. The visibility case uses a synthetic event; it does not prove native
  visibility delivery.
- [Old reader](../test/browser/lib/scanner-old-reader.mjs): the frozen version-2 reader and upgrade barrier.
- [Predecessor Exit](../test/browser/lib/scanner-predecessor.mjs): an earlier version-3 reader and current Exit records.
- [Camera submission](../test/browser/lib/scanner-camera.mjs): a camera detection fills the field,
  ends the track and makes one scan write through the gateway to Access. A credential pasted and
  submitted while a detection is held ends the track, and the released detection makes no second
  write. It uses its own Chrome
  with Chrome's fake capture device and a test-double detector. It proves no physical camera
  and no native QR decoding.

The timing journey rewrites `docs/sprints/S-2/evidence/TKT-559-strict-commits.json`. Preserve that
path's pre-run bytes and any existing edits. Keep fresh measurements outside the historical path,
then restore the pre-run bytes and check the hash. Do not include the runner's rewrite in an
unrelated ticket commit. A passing browser run does not preserve this historical file for you.

## The gate self-test

`scripts/gate-selftest.sh` proves the gate actually fails: it seeds, one at a time in a
disposable git worktree (never your tree, trap-cleaned), a Go lint violation, a failing Go
test, a Go compile error, a TS lint violation, a failing vitest test and a TS type error —
and requires the corresponding `make` stage to exit non-zero.

## Concurrency proofs

From US-003 the inventory no-oversell property has automated contention tests inside
`make check` (`smoke/inventory_contention_test.go`). From TKT-82 the **on-sale load proof**
(`smoke/onsale_load_test.go` + `smoke/internal/loadtest`) adds a sustained open-loop profile
against the real gateway→inventory hold/finalize/confirm path; read-path and observability
load profiles remain TKT-31/TKT-37.

**Two profiles, one harness** (parameters only, `ONSALE_PROFILE`):

- **Gate** (in `make check`): one capacity-500 pool; 5/s warm-up, a 25 attempts/s × 10s
  sustained window (1,500 attempts/min), an exact fill to capacity, a 25-attempt rejection
  tail. Budget: hard 30s deadline on the load portion (adds ~15–30s to smoke).
  **Correctness-fatal, throughput-advisory**: it fails on oversell, DB accounting mismatch,
  missing `claim_history` rows, and errors of either class — but records (never asserts)
  latency percentiles and dropped arrivals, so a slow runner can't turn the pool's
  deliberate ADR-010 serialization into a flake. Errors are split (TKT-92): transport-level
  failures with no delivered status (or a truncated success body) are **client-side** and
  fail the run as *inconclusive* (generator health, rerun); delivered unexpected
  statuses/5xx/malformed bodies are **server-side** and fail it as a correctness finding —
  a forbidden status decides on its own, truncated body or not.
- **Full NFR** (on-demand): `make onsale-load-full`. 3,000 attempts/min sustained for 3
  minutes against a 100k pool (SLO: per-mutation p99 ≤ 1s, lifecycle p99 ≤ 3s), a per-pool
  ceiling sweep (75→3,000 attempts/s, fresh pool per rate, stop at first unstable — unstable
  = drops, server errors, rejections, <99% delivery **or** lifecycle p99 over the 3s SLO;
  client-side errors instead abort the stage as inconclusive; published
  as a highest-stable/first-unstable bracket, or a lower bound if no knee is observed), and a
  quantity-50 oversell tail on a 50k pool. Evidence is written to
  `docs/evidence/TKT-82/full-profile.json`; the published per-pool ceiling (the number
  TKT-20's waiting room must respect) lives in `docs/verification/on-sale-load/README.md`.

The zero-oversell verdict is **database-side**: post-drain accounting over
`inventory_pools`/`claims`/`claim_history` with ADR-010's live-claims predicate — the client
only offers load. The `claim_history` INSERT overhead inside the pool-locked transaction
(ADR-023 amendment) is reported per-mutation from `pg_stat_statements`, preloaded in smoke
stacks via `compose.onsale-load.yaml` (aggregate DB execution time, not a causal
with/without delta). Latency samples cover mutations only — availability is a cached read
(ADR-004) and never appears in them.
