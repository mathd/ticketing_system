# TKT-492 scanner latency evidence

## Result

The v1 latency result is unchanged. The strict analyzer reported `both_repetitions_meet_target` for the two September runs: 2,000 measured samples each, no latency at or above 500 ms, maxima of 74.3 ms and 253.2 ms. These are historical observations at source `036f776f`.

The fourth artifact review found two limits in that evidence. The runner overwrote the observed offline control, transport and error fields before it saved them, so the saved offline rows do not show what Chrome observed. The reconciliation check did not assert the conflict notice that the scanner shows to the operator. The v1 receipts stay byte-for-byte unchanged; they do not prove either point.

The dated supplement of 2026-12-03 closes both points (owner decision D14). See [Supplement 2026-12-03](#supplement-2026-12-03) below.

`profile.json` remains the unchanged workload definition and still contains its original `pending` result placeholders. The v1 result is recorded in `runs/analysis.json` and `runs/analysis.md`. See [RESULTS.md](RESULTS.md) for the run details.

## Profile and boundary

The fixed profile is `tkt492-local-scanner-v1`, SHA-256 `497f6069cd79e344bf1605d7f531cbc2a971b7241e9aab8a7414beafd6746813`. Each repetition used four independent Chrome contexts, staggered by 250 ms. Each context offered one scan per second, for four offered scans per second. Each run had 240 warm-up scans and 2,000 measured scans: 400 single-entry acceptances, 400 duplicate refusals, 400 pass acceptances, 400 pass-policy refusals, and 400 offline queued decisions.

Latency starts at the scanner click and ends when the fresh result remains in the DOM at the second animation frame. This is a rendering-opportunity proxy, not proof that pixels reached a physical display. Online timings include the scan request and rendered result. Offline timings end at the queued result; they exclude later server reconciliation. The runs checked reconciliation and admission correctness separately.

The deciding statistic is the maximum across all measured samples. The requirement is strictly less than 500 ms for every sample. A percentile alone could hide a slow decision, so percentiles are diagnostic. A run is valid only when scheduling and transport checks pass, all planned samples arrive, and correctness passes independently.

## Host and topology

Both runs used the same recorded environment: Linux x64 under WSL2, kernel `6.18.33.2-microsoft-standard-WSL2`, a 12th Gen Intel Core i5-12600K, 16 logical CPUs, and 62.8 GiB reported host memory. The browser was headless Chrome `153.0.8010.47`, Playwright `1.62.1`, and Node `v24.11.1`.

The stack used the five Compose files recorded in each run's metadata and 19 services. Access lifecycle checkpoints ran every second. The recorded retry, health-check, telemetry, and database pool settings are in each run's `metadata.json`. Docker reported no per-container CPU or memory limits. These results do not state or assume a global Docker resource limit.

The runner pins source HEAD `036f776f32656cf978b8a397ff51787b7f834de6`. A separate artifact-provenance record lists 89 checked binary and frontend distribution files. The profile hash and each run's metadata provide the run provenance. The published documentation commit cannot run the pinned runner in place: reproduction requires a separate detached checkout at that source revision, with the unchanged evidence scripts and profile copied in, plus the required Node dependencies and build artifacts. Do not change script or profile hashes to bypass the pin.

## Retained attempts and checks

The evidence inventory contains 22 controls invocations: 15 passed and 7 aborted. It contains five baseline invocations: two aborted before measurement, one complete run whose original analysis was invalid because of signed-versus-clamped lag handling, and the two strict-valid runs reported here. The earlier 77.2 ms observation came from the superseded run and is not part of this result. The two warm-up reconciliation aborts followed an asynchronous wait race in the measurement script; they do not establish an Access defect. Raw attempt files remain unchanged.

The orchestrator reports separate harness checks: four analyzer mutations caught with six clean passes; two lag mutations caught with six clean passes; two fixture mutations caught with six clean passes; and an old asynchronous browser wait mutation caught, followed by six clean helper runs. Its always-false poll timed out in 151 ms against a 150 ms deadline. These checks were run by the orchestrator and were not repeated for this report. The runner child-process self-check previously failed with `EPERM` and was not rerun. The supplemental `checkJs` attempt failed because of Node type and JavaScript typing issues; it is not a passing check.

The dated files `pass2-batch.md`, `follow-up-20260927.md`, `async-reconcile-polling-20260927.md`, and `fixture-wait-20260927.md` are historical investigation notes. Their pending-work statements describe earlier states. Use this README and [RESULTS.md](RESULTS.md) for the current evidence status.

## Supplement 2026-12-03

The supplement ran on the same pinned source `036f776f`, rebuilt in a separate worktree. The build changed `packageManager` from `pnpm@11.12.0` to `pnpm@11.13.1` for the build only and restored it before the runner started. The rebuilt artifact hashes are in each supplement run's `metadata.json`; they replace `artifact-provenance.json` for the supplement only. The toolchain receipt is in [verification/supplement-2026-12-03.json](verification/supplement-2026-12-03.json).

The harness now keeps every observed offline field. `run.mjs` saves an immutable copy of each browser capture to `captures.jsonl` before any runner change. `analyze.mjs --supplement` compares each capture with its saved row and classifies each row with the shared rules in `offline-evidence.mjs`. An invalid offline control, or an unknown transport, gives `inconclusive_generator`. A wrong fresh render under a valid offline control, or an independently proven database failure, gives `correctness_failure`.

Each supplement run uses four fresh tickets and four fresh Chrome contexts:

- `control-online` (an accepted online scan) and `control-502` (an online scan answered with a non-JSON 502) each must give `inconclusive_generator`, with no correctness failure.
- Scanner A queues the shared ticket and its own ticket offline. Scanner B queues the shared ticket offline. B reconnects first and commits the shared redemption. The runner checks B's committed occurrence and ticket before A sends anything.
- A reconnects. The shared scan returns `conflict` with one admission-conflict alarm; the other scan records a redemption. A must show one visible status notice with exactly `Synced 2 offline scan(s) — 1 conflict flagged for the operator.` No status notice may exist before A reconnects.

Result: seven unmutated runs, all `pass`, none aborted. Eight live mutations each failed with the expected code: the restored overwrite and the restored status mask (`capture_fields_mismatch`), a wrong expected B occurrence and a wrong expected B ticket, a hidden notice, a wrong batch total, a wrong conflict count, and a stale notice. Nine pure mutations of the shared rules each failed a self-check case. The receipt lists each change, command, harness hash and result.

The supplement shows capture, classification and the operator notice on honest runs. It does not give a new latency verdict. Review round 5 found gaps in the supplement harness that the owner accepted (decision D19); see [RESULTS.md](RESULTS.md#accepted-limits-of-the-supplement). TKT-489 owns current-source latency measurements and any new performance claim.

## Reproduction

The runner requires the pinned source revision, the exact profile and harness files, the build artifacts, Node dependencies, Chrome, and Docker Compose. It creates and removes an isolated Compose project. Run it from a separate checkout at `036f776f` with the current `run.mjs`, `analyze.mjs`, `offline-evidence.mjs`, `profile.json` and a `build-provenance.json` receipt copied into `docs/evidence/TKT-492/`.

Supplement:

```sh
node docs/evidence/TKT-492/run.mjs --mode supplement
node docs/evidence/TKT-492/analyze.mjs --supplement <run-dir printed by the runner>
```

`analyze.mjs --supplement` also runs in this repository on the copied runs: it checks that the artifact manifest in the run metadata is complete and well formed. It does not read the binaries or recompute their hashes.

Re-analysis of the v1 receipts: the current scripts have new harness hashes, so they refuse the v1 runs. Use the historical harness revision `fbcac39a2c0374dfa383d5a4b617cded50b7c724` in a disposable copy, with the original artifacts, and verify the artifact hashes first. If those artifacts are not available, the archived verdict is the record and replay of the analysis is not available. The current `--mode controls`, `--mode baseline` and `--all-attempts` paths apply to a fresh v1-profile reproduction with the current harness hashes.

`RESUME.md` and `TKT-489-amendment.md` are dated records from September. The owner since updated the TKT-489 description on the board; the draft amendment is superseded.
