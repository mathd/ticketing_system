# Testing

Run `make check`. The wrapper locks the tree and writes `.gate.verdict`; never edit tracked
files while it runs or call `make check-all` directly. CI runs the same stages as parallel parts,
plus the gate self-test (see [Parallel parts in CI](#parallel-parts-in-ci)).
The [Makefile](../Makefile) orders installation and generation before the
parallel builds and the workflow, documentation and Go toolchain checks.
Start the three smoke projects together with the remaining static checks and
tests as soon as the first group finishes.
The gate joins all jobs before it checks the tree and reports a verdict.

`check-generate` compares the nine [generated contract outputs](contracts.md) with HEAD.
Commit authorized regeneration before the gate. The scan allowlist and Astro image-premise
checks cover the accepted risks in [security policy](conventions/security.md).
Markdown checks confirm file targets, not heading fragments or external URLs.
[Engineering rules](conventions/engineering-rules.md) govern assertion tiers and fixture proof.

## Stages

| Stage | Go | TS |
|---|---|---|
| deps | — | `pnpm install --frozen-lockfile` |
| lint | golangci-lint (pinned, `--build-tags smoke`), with the import rule between components ([ADR-093](adr/ADR-093-one-go-module.md)) | `oxlint --deny-warnings` |
| test-go-static, test-ts | Go packages assigned to the static stage | `vitest run` (jsdom + testing-library) |
| build | `go build` + `go vet` | Scanner: `tsc -b && vite build`; Storefront and Back Office: `astro sync && tsc --noEmit && astro build` |
| smoke | Mixed and smoke-only packages via `scripts/smoke.sh` | — |

## Go test selection

Run each Go package once per gate when the smoke build includes all of its ordinary tests.
Use the test files that Go selects with and without the `smoke` tag. Include external test
packages. A package with extra smoke tests runs in full with its service database. Packages
with only ordinary tests run in the static stage. The end-to-end stage owns the whole
`smoke/...` tree, including its load generator tests. Keep both runs if the two builds
need different test files. Fail on a smoke suite with no assigned stage.

Keep `make test` and `make test-go` useful without Docker. Both run all ordinary Go tests.
The gate must still run uncached, discover new packages and tests, and enforce the operation
coverage checks. Keep distinct guard inputs and all required scanner matrix cases.
Measure repeated executions by package and full test name, including subtests. Count wall
time separately. See [ADR-094](adr/ADR-094-go-test-selection.md).

## Gate timing and isolation

Record elapsed seconds for the whole gate in `.gate.log`, including teardown. Record
the smoke start and the time each service and the end-to-end suite take. Compare
wall time on the same host, since parallel package times overlap.

Use separate projects for service tests, regular end-to-end tests and the slow
end-to-end group. Bind ports to loopback. Keep every load, alert and replay window
intact. A failed worker must fail the gate. See [ADR-095](adr/ADR-095-parallel-local-gate.md).

On the disposable Inventory and Access/Catalog servers, migrate a template per
service. Clone it only for fixtures that need the complete schema. Check that
two copies cannot see each other's writes and that cleanup removes each copy.
Reopen secondary connections on the same copy. Run partial migrations, upgrades
and fault injection on their original fixtures.

Poll asynchronous reads with a short initial delay and back off to two seconds.
Take one log snapshot per service for related exchange route counts. Refresh
the snapshots on every poll throughout the full replay observation window.
Keep the original deadlines and the retry interval for writes. Give each new console
order its own reservation and order keys so repeated runs can use the same stack.

## Scanner test budgets (TKT-606)

Static Go tests can overlap TS tests. Inside `test-ts`, `pnpm -r test` starts `web/backoffice`, `web/scanner`, and `web/storefront`
together. In `vitest run`, each suite starts `cores - 1` workers (15 per suite, about 45 Vitest
workers on a 16-core host). Other host load adds to that pressure. Under CPU starvation, the
scanner tests failed in different places on each run, and each failure was a fixed real-time
limit that expired.

Four shared real-time limits govern `web/scanner` waits, hooks, and tests. The two single-wait
limits (`asyncUtilTimeout` and `BOUND_MS`) stay below `hookTimeout` and `testTimeout`, so a
stalled wait reports its own diagnostic (DOM dump or wait label) before Vitest stops the hook or
test. The margin column compares each limit with 11,786 ms, the largest passing-test duration
in all recorded loaded runs (a CPU-pinned diagnostic run, `App.safety.test.tsx`).

| Limit | Location | Old | New | Margin vs 11,786 ms |
|---|---|---|---|---|
| `asyncUtilTimeout` | `web/scanner/src/test-setup.ts` | 1,000 ms | 5,000 ms | 0.4x. Below 3x on purpose: one wait checks one DOM step and must fail with its DOM dump well before `testTimeout` and `hookTimeout`. Per-wait margin is not measured; the runs measured whole tests. |
| `BOUND_MS` | `web/scanner/src/test/page-fixture.ts` | 2,000 ms | 10,000 ms | 0.8x. Below 3x on purpose: one call covers one wait and must reject with its wait label before `hookTimeout` and `testTimeout`. |
| `hookTimeout` | `web/scanner/vite.config.ts` | 10,000 ms | 45,000 ms | 3.8x. Meets the 3x rule. The 10,000 ms default is equal to the new `BOUND_MS`, so a stalled `beforeEach` `page.ready()` would stop as a hook timeout without its wait label. |
| `testTimeout` | `web/scanner/vite.config.ts` | 5,000 ms | 45,000 ms | 3.8x. Meets the 3x rule. The plan started at 30,000 ms; a loaded passing test at 10,647 ms took that below 3x, so both outer limits were raised together. |

`web/scanner/src/test-timeouts.test.ts` pins the three live values: `asyncUtilTimeout` through
`@testing-library/react`, `testTimeout` through the Vitest `task.timeout`, and `BOUND_MS`.
`web/scanner/test/test-timeouts-config.test.ts` pins `hookTimeout` with a static config check,
because Vitest 5.1.2 has no live, typed public seam for the resolved `hookTimeout`. Ten per-test
`15_000` ms timeouts in `web/scanner/src/App.sync.test.tsx` were removed. They were a lower,
unmeasured limit, and sequential `BOUND_MS` waits in those tests can take more than 15 s. Those
tests now use the 45,000 ms default.

Real-time limits outside the four shared budgets (not changed):

- **IndexedDB hold watchdog (excluded):** `hold()` in `web/scanner/src/test/idb-instrument.ts`
  aborts a held transaction and records `'hold-watchdog'` after 3,000 ms by default, or after
  5,000 ms where `App.sync.test.tsx` passes that value. While a transaction is held, this limit is
  below `BOUND_MS` and below or equal to `asyncUtilTimeout`. If a held transaction aborts with
  `'hold-watchdog'` or an unexpected `'abort'`, diagnose and escalate. Do not raise a shared
  budget for it.
- **Explicit waits:** the `App.sync.test.tsx` T5 wait
  `findByText(waitingNote, {}, { timeout: 3_000 })` runs inside a 5,000 ms hold, so the hold
  watchdog bounds it. In
  `web/scanner/src/occurrence-recovery.test.ts`, `vi.waitFor(..., { timeout: 2_000 })` does not
  read `asyncUtilTimeout`. Neither failed in the measured runs.
- **Production deadlines (ADR-085, out of scope):** in `web/scanner/src/entry-scan.ts`, for Entry
  and Exit scans, the local deadline (3,000 ms, on the real `productionScanClock`) and the send and
  response deadline (30,000 ms); and App `reconcileTimeoutMs` (15,000 ms), which runs on real
  timers except in the fake-timer tests of `App.sync.test.tsx`. The default wait (5,000 ms) and `BOUND_MS` (10,000 ms) are now above the
  3,000 ms scan deadline. A failure DOM that shows "Scan stopped", "took too long", or a sync note
  from an aborted reconcile is a production deadline, not a test budget.

Measured runs on a 16-core host. Each line gives the passing-test maximum, and the passing-test
p99 where the line names it. Per-run data is in [the TKT-606 evidence](sprints/S-9/evidence/TKT-606/summary.md).

- Shaping, Vitest 5.1.1, 16 `yes` CPU hogs while a Docker container restart loop also loaded the
  host: unfixed `c1..c3` failed 14, 4 and 10 tests (p99 1,777–2,197 ms, max 4,287–4,832 ms);
  `testTimeout=15,000` alone (`t15_1`) left 6 Testing Library wait misses (p99 2,088 ms, max
  8,057 ms); the `15,000 / 5,000 / 10,000` set (`h_1..h_3`) passed 3 of 3 (max 3,771 ms).
- 16, 32 and 64 CPU hogs without the restart loop (Vitest 5.1.2, unfixed): 0 failures (max
  1,401–2,902 ms). CPU load from inside the distribution alone no longer reproduces the failure.
- CPU-pinned harness (8 hogs and the suite with `--maxWorkers=15`, all on CPU 0), unfixed
  (COS-1, `red-pin-1`): 6 failures, all budget classes (p99 1,784 ms, max 5,156 ms).
- CPU-pinned harness, first fixed set (`30,000 / 30,000 / 5,000 / 10,000`): 8 of 8 passed (max
  6,880 ms), but a diagnostic run after them passed one test at 10,647 ms. That took 30,000 ms
  below 3x, so `testTimeout` and `hookTimeout` became 45,000 ms and COS-4 restarted.
- CPU-pinned harness, final set (`45,000 / 45,000 / 5,000 / 10,000`, COS-4): 0 failures in 8 of 8
  consecutive runs (p99 1,793–2,220 ms, max 5,325–6,303 ms). Three diagnostic runs after them
  passed with max 5,252–11,786 ms and no hold-watchdog abort.

Rejected options:

- **Bare `testTimeout` increase:** leaves the 1,000 ms Testing Library default, the 2,000 ms
  `BOUND_MS`, and the 10,000 ms `hookTimeout` to fail first (`t15_1`).
- **Worker cap in `web/scanner/vite.config.ts`:** `--maxWorkers=8` passed 2 of 2 loaded runs,
  `--maxWorkers=4` failed 2 of 2, and `pnpm -r test --maxWorkers=5` passed 1 of 3. Fewer workers
  get a smaller CPU share against external host load, and 4-vCPU CI runners were not measured.
- **Serial `test-ts` in the `Makefile`:** `--workspace-concurrency=1` does not defend against
  external host load, raised loaded wall time to 121–220 s, and edits the `Makefile` gate recipe,
  which this ticket excludes.
- **Fake-timer rewrite:** the failing tests wait on `fake-indexeddb` and DOM updates, not on
  `setTimeout`. Timer-sensitive tests in `App.sync.test.tsx` already use fake timers.
- **Storefront and back-office SSR timeouts:** the same starvation class in other apps, tracked
  separately in TKT-637.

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
(Dockerfiles, Compose files, `.dockerignore`, `go.mod` or `go.sum`). `make smoke-hermetic` runs only the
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

Both the local gate and CI run all four parts. CI has a job for each part and
a static job. Its `check` job requires all five to succeed. Locally the two service
parts share an isolated project. The end-to-end groups use separate projects.
The complementary `-run` and `-skip` filters use the same anchored pattern.
The slow group requires an explicit pass for every named test. The regular
group enforces the operation coverage gate in `TestMain`. Both groups check
their live journals and lifecycle trails. Only the regular group runs the
corruption cases and reconciles seat pins. Run these checks concurrently on
their separate databases. Hermetic smoke runs both groups
without a filter on one stack.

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
the gateway, plus named infra assertions. `scripts/stack-env.sh` pins `STRIPE_SECRET_KEY=fake` and
`PAYMENTS_STATUS_REPLAY_RETENTION=24h` for the smoke and browser stacks, whatever the shell or `.env`
says:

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
- ADR-003 journal and ADR-021 ticket trail — `payments verify-journal` and `access verify-lifecycle`
  run against the populated smoke databases before Compose teardown and fail the gate on a gap, hash or
  signature mismatch. The stage then damages a copy of each database and requires that the verifier
  fails with the reason that belongs to the damage (`scripts/smoke-tamper.sh`). It never damages the
  database of a running service

Run `make browser` for the reproducible browser check. The checkout spec creates a published offer,
submits successful and declined payments, opens the guest ticket page, pairs a scanner, and checks
accepted and duplicate scans. It requires real Google Chrome and `zbarimg` from the host's ZBar
command-line tools. The spec decodes the PNG the ticket page loaded and submits that decoded value,
so a broken image route cannot pass through a direct ticket-bundle fallback. The screenshots in `docs/verification/checkout/` and
`docs/verification/ticket-delivery/` record earlier manual proof runs. No spec changes a tracked file.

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

The timing journey writes its measurements to `test/browser/.out/strict-commits.json`, which git ignores. The committed file
of TKT-559 under `docs/sprints/S-2/` is a dated record, and a run does not change it.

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
