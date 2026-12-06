# TKT-606 evidence: scanner test budgets under CPU starvation

This file holds the loaded-run evidence for TKT-606. It does not hold the COS-6 `make check`
result: that result is on the ticket and the pull request only, so the committed tree does not
move past `.gate.verdict` (TKT-606 D16). Per-run data is in [runs.json](runs.json). Raw Vitest
JSON reports (about 700 KB each) stay outside Git (TKT-606 D10).

All durations are passing-test durations from the Vitest JSON report (nearest-rank p50, p90, p99
and maximum). "Tested-tree SHA-256" is the digest of `git diff HEAD -- web/scanner` plus the
content of each untracked file under `web/scanner`, computed at the start of each run.
`numFailedTestSuites` counts `describe` blocks as well as files, so it can be larger than the
failed-file count on the `Test Files` line.

## Result

| Limit | Old | New | Margin vs 11,786 ms (largest passing test in all recorded loaded runs) |
|---|---|---|---|
| `asyncUtilTimeout` (`web/scanner/src/test-setup.ts`) | 1,000 ms | 5,000 ms | 0.4x, single-wait limit, below 3x on purpose |
| `BOUND_MS` (`web/scanner/src/test/page-fixture.ts`) | 2,000 ms | 10,000 ms | 0.8x, single-wait limit, below 3x on purpose |
| `hookTimeout` (`web/scanner/vite.config.ts`) | 10,000 ms | 45,000 ms | 3.8x |
| `testTimeout` (`web/scanner/vite.config.ts`) | 5,000 ms | 45,000 ms | 3.8x |

- COS-1: the CPU-pinned run `red-pin-1` on the unfixed tree failed 6 tests. All 6 are budget
  classes.
- COS-3: each of the 4 single-value mutations failed only its own pin case (1 failed, 3 passed).
  8 of 8 unmutated runs passed (4 of 4 each). This was done for the 30,000 ms values and again
  for the 45,000 ms values.
- COS-4: 8 of 8 consecutive CPU-pinned runs on the final tree passed under the runner verdict
  (rc 0, 2,136 tests, 0 failed suites, 0 failed tests).
- R4-2: 0 `TKT606_HOLD_WATCHDOG` lines in the diagnostic runs after each COS-4 attempt.

## Superseding decision: testTimeout and hookTimeout 45,000 ms (Section 7 high-duration row)

The plan started `testTimeout` and `hookTimeout` at 30,000 ms. COS-4 attempt 1 passed 8 of 8
(passing max 6,880 ms). The R4-2 diagnostic run `a1-diag-2`, on the same tree plus the temporary
diagnostic line, then passed with one passing test at 10,647 ms: `App.safety.test.tsx` "protects
denial 409 Future_Reason through a throw final write, close, expiry and foreign recovery". The
whole run was slower (passing p99 2,883 ms; 11 other tests took 6,700–9,984 ms). No test failed
and no hold watchdog fired, so this is CPU starvation, not a fixture failure.

That run made the largest passing-test duration in all recorded loaded runs 10,647 ms, above the
10,000 ms trigger of the plan's Section 7 high-duration row. 30,000 ms became 2.8x, below the 3x
rule. As the row and amendment R4-3 require, `testTimeout` and `hookTimeout` were raised together
to 45,000 ms (4.2x against 10,647 ms; the minimum was 31,941 ms; 3.8x against the later 11,786 ms). `asyncUtilTimeout` and `BOUND_MS` did not change.
The two pin expectations changed to 45,000. The 4 mutations and 8 unmutated pin runs were
repeated, and COS-4 restarted from run 1 (attempt 2). Attempt 1 runs are kept below with the
`a1-` prefix. Triggering log: `/tmp/s9/606/build/attempt1/diag-2.log` (local only).

## Harness (TKT-606 D18)

Eight `taskset -c 0 yes > /dev/null` CPU hogs, then
`taskset -c 0 pnpm --filter ./web/scanner exec vitest run --maxWorkers=15 --reporter=default
--reporter=json`. The hogs and all 15 workers share CPU 0. `--maxWorkers=15` is a harness flag
only: under `taskset`, Vitest sizes its default pool from the affinity mask, and 15 is the
unpinned default on this 16-core host (`cores - 1`). `vite.config.ts` has no worker cap. A trap
kills the hogs, and `pgrep -x yes` printed nothing after every run (`yes_left` 0). Node v26.13.1,
Vitest 5.1.2, base commit `d29b6bf1`. Before COS-1, `docker ps --filter status=restarting`
printed nothing, and `/proc/loadavg` was `0.56 1.45 5.78`.

## Shaping runs (durable maxima)

Shaping ran on Vitest 5.1.1 with 16 `yes` hogs while a Docker container restart loop also loaded
the host (`a4`: no hogs). `g_1..g_3` ran as a `BOUND_MS = 2,000` variant because the shaping
override did not apply (TKT-606 D9); `g_2` failed `App.exit-reconcile.test.tsx` "transport" at
3,149 ms. `h_1..h_3` ran with the live `BOUND_MS = 10,000`.

| Run | Configuration | `Tests` line | Passing p99 (ms) | Passing max (ms) |
|---|---|---|---|---|
| `a4` | no hogs, ambient load 21 | Tests 2132 passed (2132) | 690 | 1,789 |
| `c1` | unfixed | Tests 14 failed, 2118 passed (2132) | 2,035 | 4,832 |
| `c2` | unfixed | Tests 4 failed, 2128 passed (2132) | 1,777 | 4,287 |
| `c3` | unfixed | Tests 10 failed, 2122 passed (2132) | 2,197 | 4,471 |
| `t15_1` | testTimeout=15,000 only | Tests 6 failed, 2126 passed (2132) | 2,088 | 8,057 |
| `g_1` | BOUND_MS=2,000 variant (testTimeout=15,000, asyncUtilTimeout=5,000; BOUND_MS override inert) | Tests 2132 passed (2132) | 1,231 | 2,475 |
| `g_2` | BOUND_MS=2,000 variant | Tests 1 failed, 2131 passed (2132) | 1,754 | 4,564 |
| `g_3` | BOUND_MS=2,000 variant | Tests 2132 passed (2132) | 1,230 | 4,441 |
| `h_1` | 15,000 / 5,000 / 10,000 | Tests 2132 passed (2132) | 1,407 | 3,566 |
| `h_2` | 15,000 / 5,000 / 10,000 | Tests 2132 passed (2132) | 1,553 | 3,771 |
| `h_3` | 15,000 / 5,000 / 10,000 | Tests 2132 passed (2132) | 1,351 | 3,067 |

## Why the harness changed: 16-hog runs and D18 probes (unfixed tree unless noted)

The approved 16-hog harness did not fail on the unfixed tree after the restart loop stopped.
The probes found the CPU-pinned harness. `fix-pin1w15h8-1` applied the planned values for one
run and was then reverted; it is a feasibility probe, not COS evidence.

| Run | Harness | rc | Wall (s) | `Tests` line | Passing p99 (ms) | Passing max (ms) | `yes_left` |
|---|---|---|---|---|---|---|---|
| `red-1` | 16 yes hogs, unpinned, default workers | 0 | 55 | Tests 2132 passed (2132) | 610 | 1,808 | 0 |
| `red-2` | 16 yes hogs, unpinned, default workers | 0 | 44 | Tests 2132 passed (2132) | 515 | 1,652 | 0 |
| `red-3` | 16 yes hogs, unpinned, default workers | 0 | 44 | Tests 2132 passed (2132) | 458 | 1,401 | 0 |
| `p32-1` | 32 yes hogs, unpinned | 0 | 65 | Tests 2132 passed (2132) | 833 | 2,586 | 0 |
| `p64-1` | 64 yes hogs, unpinned | 0 | 108 | Tests 2132 passed (2132) | 1,075 | 2,902 | 0 |
| `pin4-1` | taskset -c 0-3, 8 hogs, default workers | 0 | 75 | Tests 2132 passed (2132) | 259 | 1,162 | 0 |
| `pin2w15-1` | taskset -c 0-1, 4 hogs, --maxWorkers=15 | 0 | 64 | Tests 2132 passed (2132) | 857 | 2,620 | 0 |
| `pin1w15-1` | taskset -c 0, 3 hogs, --maxWorkers=15 | 0 | 123 | Tests 2132 passed (2132) | 1,798 | 4,695 | 0 |
| `pin1w15h8-1` | D18: 8 yes hogs + vitest --maxWorkers=15, all taskset -c 0 | 1 | 173 | Tests 4 failed, 2128 passed (2132) | 1,693 | 4,374 | 0 |
| `fix-pin1w15h8-1` | D18: 8 yes hogs + vitest --maxWorkers=15, all taskset -c 0; planned values applied temporarily, then reverted | 0 | 180 | Tests 2132 passed (2132) | 1,910 | 5,506 | 0 |

## COS-1: red first on the unfixed tree

The first pinned run failed, so no repeat was necessary. The tree was clean at `d29b6bf1`
(the digest is the SHA-256 of empty input).

| Run | rc | Load start / end (1-min) | Wall (s) | `Tests` line | numTotalTests | Failed suites / tests | Passing p99 (ms) | Passing max (ms) | `yes_left` | Tested-tree SHA-256 (first 12) |
|---|---|---|---|---|---|---|---|---|---|---|
| `red-pin-1` | 1 | 1.34 / 13.57 | 172 | Tests 6 failed, 2126 passed (2132) | 2,132 | 8 / 6 | 1,784 | 5,156 | 0 | `e3b0c44298fc` |

Failure classes in `red-pin-1` (all are budget classes):

| Test | Duration | Error | Wait call | Class |
|---|---|---|---|---|
| `App.exit-reconcile.test.tsx` "transport" | 3,193 ms | `TestingLibraryElementError: Unable to find role="button" and name "Sync queued scans"` | `findByRole(..., { timeout: BOUND_MS })` at 2,000 ms | `BOUND_MS` wait expiry |
| `App.guards.test.tsx` "checks replay=true against actual own ACT" | 3,993 ms | `TestingLibraryElementError: Unable to find role="heading" and name "Already processed"` | `findByRole` with the default timeout | `asyncUtilTimeout` |
| `App.safety.test.tsx` "protects denial 409 Future_Reason ..." | 5,541 ms | `TestTimeoutError: Test timed out in 5000ms.` | none | `testTimeout` |
| `App.safety.test.tsx` "protects denial 409 already_redeemed ..." | 1,579 ms | `AssertionError: expected 0 to be greater than 0`, with a DOM dump | `waitFor(() => expect(failures).toBeGreaterThan(0))` with the default timeout | `asyncUtilTimeout` (R4-1) |
| `App.sync.test.tsx` "counts every result across real batches ...: false" | 4,066 ms | `TestingLibraryElementError: Unable to find role="button" and name "Sync queued scans"` | `findByRole(..., { timeout: BOUND_MS })` at 2,000 ms (`startMixedSync`) | `BOUND_MS` wait expiry |
| `App.test.tsx` "renders the scanner and accepts a pasted credential" | 3,694 ms | `TestingLibraryElementError: Unable to find role="heading" and name "Accepted"` | `findByRole` with the default timeout | `asyncUtilTimeout` |

## Tests first and COS-3

- Tests first (on the original settings): the 4 new pin cases failed, 4 of 4, with the old
  values (`asyncUtilTimeout` 1000, `task.timeout` 5000, `BOUND_MS` 2000, `hookTimeout`
  `undefined`).
- Mutations, each restored after its run. Each run: 1 failed, 3 passed; only the mutated case
  failed.
  1. `testTimeout` to `5_000`: "sets the Vitest default testTimeout from vite.config" failed.
  2. `asyncUtilTimeout` to `1_000`: "sets Testing Library asyncUtilTimeout from test-setup"
     failed. The bare `@testing-library/dom` import in `test-setup.ts` reaches the instance that
     `@testing-library/react` reads, so the dual-copy fallback was not needed.
  3. `BOUND_MS` to `2_000`: "sets the shared fixture BOUND_MS wait limit" failed.
  4. `hookTimeout` to `10_000`: "configures Vitest hookTimeout in vite.config (static config
     check)" failed.
- 8 of 8 unmutated runs passed (4 of 4 each). The mutations and the unmutated runs were done for
  the 30,000 ms values and again for the 45,000 ms values.

## COS-4 attempt 1 (30,000 ms; superseded)

| Run | rc | Load start / end (1-min) | Wall (s) | `Tests` line | numTotalTests | Failed suites / tests | Passing p99 (ms) | Passing max (ms) | `yes_left` | Tested-tree SHA-256 (first 12) |
|---|---|---|---|---|---|---|---|---|---|---|
| `a1-fixed-1` | 0 | 2.74 / 13.97 | 181 | Tests 2136 passed (2136) | 2,136 | 0 / 0 | 1,939 | 5,736 | 0 | `09454b081e8b` |
| `a1-fixed-2` | 0 | 10.87 / 14.15 | 175 | Tests 2136 passed (2136) | 2,136 | 0 / 0 | 1,822 | 5,693 | 0 | `09454b081e8b` |
| `a1-fixed-3` | 0 | 10.92 / 13.65 | 174 | Tests 2136 passed (2136) | 2,136 | 0 / 0 | 1,971 | 5,695 | 0 | `09454b081e8b` |
| `a1-fixed-4` | 0 | 10.71 / 14.48 | 182 | Tests 2136 passed (2136) | 2,136 | 0 / 0 | 2,204 | 6,880 | 0 | `09454b081e8b` |
| `a1-fixed-5` | 0 | 11.42 / 14.32 | 175 | Tests 2136 passed (2136) | 2,136 | 0 / 0 | 1,951 | 5,498 | 0 | `09454b081e8b` |
| `a1-fixed-6` | 0 | 10.96 / 13.92 | 178 | Tests 2136 passed (2136) | 2,136 | 0 / 0 | 1,892 | 5,496 | 0 | `09454b081e8b` |
| `a1-fixed-7` | 0 | 10.69 / 13.73 | 176 | Tests 2136 passed (2136) | 2,136 | 0 / 0 | 2,019 | 5,960 | 0 | `09454b081e8b` |
| `a1-fixed-8` | 0 | 10.54 / 14.23 | 180 | Tests 2136 passed (2136) | 2,136 | 0 / 0 | 1,981 | 5,267 | 0 | `09454b081e8b` |

| Run | rc | Load start / end (1-min) | Wall (s) | `Tests` line | numTotalTests | Failed suites / tests | Passing p99 (ms) | Passing max (ms) | `yes_left` | Tested-tree SHA-256 (first 12) | Watchdog lines |
|---|---|---|---|---|---|---|---|---|---|---|---|
| `a1-diag-1` | 0 | 6.20 / 13.39 | 178 | Tests 2136 passed (2136) | 2,136 | 0 / 0 | 1,940 | 5,709 | 0 | `915a5b81eadd` | 0 |
| `a1-diag-2` | 0 | 10.23 / 14.88 | 182 | Tests 2136 passed (2136) | 2,136 | 0 / 0 | 2,883 | 10,647 | 0 | `915a5b81eadd` | 0 |
| `a1-diag-3` | 0 | 11.37 / 14.03 | 174 | Tests 2136 passed (2136) | 2,136 | 0 / 0 | 1,870 | 5,449 | 0 | `915a5b81eadd` | 0 |

## COS-4: eight consecutive pinned runs on the final tree

Each run passed under the runner verdict (amendment R4-5): rc 0, a fresh JSON report with
`numTotalTests` 2,136 (2,132 + 4 pins), 0 failed suites and 0 failed tests. Passing p99
1,793–2,220 ms, passing max 5,325–6,303 ms. No Section 7 row and no COS-5 stop row fired.
`App.exit-reconcile.test.tsx` and every held-transaction test passed in all 8 runs.

| Run | rc | Load start / end (1-min) | Wall (s) | `Tests` line | numTotalTests | Failed suites / tests | Passing p99 (ms) | Passing max (ms) | `yes_left` | Tested-tree SHA-256 (first 12) |
|---|---|---|---|---|---|---|---|---|---|---|
| `fixed-1` | 0 | 4.15 / 14.10 | 176 | Tests 2136 passed (2136) | 2,136 | 0 / 0 | 2,190 | 5,751 | 0 | `1a20891299fc` |
| `fixed-2` | 0 | 11.28 / 13.95 | 174 | Tests 2136 passed (2136) | 2,136 | 0 / 0 | 1,830 | 5,439 | 0 | `1a20891299fc` |
| `fixed-3` | 0 | 10.94 / 14.67 | 175 | Tests 2136 passed (2136) | 2,136 | 0 / 0 | 1,845 | 5,333 | 0 | `1a20891299fc` |
| `fixed-4` | 0 | 11.21 / 13.93 | 174 | Tests 2136 passed (2136) | 2,136 | 0 / 0 | 1,793 | 5,477 | 0 | `1a20891299fc` |
| `fixed-5` | 0 | 13.17 / 14.37 | 174 | Tests 2136 passed (2136) | 2,136 | 0 / 0 | 1,895 | 5,393 | 0 | `1a20891299fc` |
| `fixed-6` | 0 | 11.24 / 14.15 | 175 | Tests 2136 passed (2136) | 2,136 | 0 / 0 | 2,220 | 6,146 | 0 | `1a20891299fc` |
| `fixed-7` | 0 | 11.18 / 14.04 | 177 | Tests 2136 passed (2136) | 2,136 | 0 / 0 | 1,928 | 5,325 | 0 | `1a20891299fc` |
| `fixed-8` | 0 | 11.15 / 14.48 | 178 | Tests 2136 passed (2136) | 2,136 | 0 / 0 | 1,971 | 6,303 | 0 | `1a20891299fc` |

## R4-2: hold-watchdog diagnostic

After each COS-4 attempt, three pinned runs used a temporary, uncommitted line
`console.warn('TKT606_HOLD_WATCHDOG', call.storeNames)` before `call.events.push('hold-watchdog')`
in `web/scanner/src/test/idb-instrument.ts`. Before the first diagnostic run, a throwaway test
(deleted after use) showed that with `--reporter=default` a passing test's `console.warn` reaches
the log, so a 0 count does not come from hidden output. (Without a reporter flag, Vitest 5.1.2
can select its minimal reporter, which hides logs from passing tests.) After each set, the
file was restored with `git checkout --`, and `git diff` showed no change to it. The diagnostic
runs found 0 watchdog lines. Diagnostic run `diag-3` passed one test at 11,786 ms. 45,000 ms is
3.8x that value, so the margin rule still holds.

| Run | rc | Load start / end (1-min) | Wall (s) | `Tests` line | numTotalTests | Failed suites / tests | Passing p99 (ms) | Passing max (ms) | `yes_left` | Tested-tree SHA-256 (first 12) | Watchdog lines |
|---|---|---|---|---|---|---|---|---|---|---|---|
| `diag-1` | 0 | 11.62 / 13.94 | 174 | Tests 2136 passed (2136) | 2,136 | 0 / 0 | 1,824 | 5,252 | 0 | `fba6cfbd916f` | 0 |
| `diag-2` | 0 | 10.85 / 14.05 | 175 | Tests 2136 passed (2136) | 2,136 | 0 / 0 | 1,864 | 5,517 | 0 | `fba6cfbd916f` | 0 |
| `diag-3` | 0 | 10.83 / 14.43 | 183 | Tests 2136 passed (2136) | 2,136 | 0 / 0 | 2,657 | 11,786 | 0 | `fba6cfbd916f` | 0 |

## Tested tree and later edits

The final COS-4 runs tested the tree with SHA-256
`1a20891299fc8dfc56509c207854e181e9d0cd902c9b4148c15e1a28026df7eb`. After COS-4, only comment
lines in `web/scanner/vite.config.ts`, `web/scanner/src/test-setup.ts` and
`web/scanner/src/test/page-fixture.ts` changed (the measured maximum and the ratios), plus
`docs/testing.md` and this evidence. When the old comment text was put back, the digest was again
`1a208912...`.
