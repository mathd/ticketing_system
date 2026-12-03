# TKT-492 scanner latency evidence

## Result

The archived v1 analyzer reported `both_repetitions_meet_target` for the two September runs on `036f776f`. It reported 2,000 measured samples per run and zero at or above 500 ms. The recorded maxima were 74.3 ms and 253.2 ms. The v1 runner replaced the observed offline transport fields with planned values before it saved the rows. The receipts cannot establish transport validity for those offline samples.

The fourth artifact review found two limits in that evidence. The runner overwrote the observed offline control, transport and error fields before it saved them, so the saved offline rows do not show what Chrome observed. The reconciliation check did not assert the conflict notice that the scanner shows to the operator. The v1 receipts stay byte-for-byte unchanged; they do not prove either point.

Under owner decision D14, the 2026-12-03 supplement ran separate capture and reconciliation checks on `036f776f`. Both online scan controls returned `inconclusive_generator`. The runner sampled the exact visible notice after its checks on scanner A. S-7 limits these observations to honest runs on the pinned source. See [Supplement 2026-12-03](#supplement-2026-12-03) and the [accepted harness limits](RESULTS.md#accepted-limits-of-the-supplement).

`profile.json` remains the unchanged workload definition and still contains its original `pending` result placeholders. The v1 result is recorded in `runs/analysis.json` and `runs/analysis.md`. See [RESULTS.md](RESULTS.md) for the run details.

## Profile and boundary

The fixed profile is `tkt492-local-scanner-v1`, SHA-256 `497f6069cd79e344bf1605d7f531cbc2a971b7241e9aab8a7414beafd6746813`. Each repetition used four independent Chrome contexts, staggered by 250 ms. Each context offered one scan per second, for four offered scans per second. Each run had 240 warm-up scans and 2,000 measured scans: 400 single-entry acceptances, 400 duplicate refusals, 400 pass acceptances, 400 pass-policy refusals, and 400 offline queued decisions.

Latency starts at the scanner click and ends when the fresh result remains in the DOM at the second animation frame. This is a rendering-opportunity proxy, not proof that pixels reached a physical display. Online timings include the scan request and rendered result. Offline timings end at the queued result; they exclude later server reconciliation. The runs checked reconciliation and admission correctness separately.

The deciding statistic is the maximum across all measured samples. The requirement is strictly less than 500 ms for every sample. A percentile alone could hide a slow decision, so percentiles are diagnostic. A run is valid only when scheduling and transport checks pass, all planned samples arrive, and correctness passes independently.

## Host and topology

Both runs used the same recorded environment: Linux x64 under WSL2, kernel `6.18.33.2-microsoft-standard-WSL2`, a 12th Gen Intel Core i5-12600K, 16 logical CPUs, and 62.8 GiB reported host memory. The browser was headless Chrome `153.0.8010.47`, Playwright `1.62.1`, and Node `v24.11.1`.

The stack used the five Compose files recorded in each run's metadata and 19 services. Access lifecycle checkpoints ran every second. The recorded retry, health-check, telemetry, and database pool settings are in each run's `metadata.json`. Docker reported no per-container CPU or memory limits. These results do not state or assume a global Docker resource limit.

The runner pins source HEAD `036f776f32656cf978b8a397ff51787b7f834de6`. A separate artifact-provenance record lists 89 checked binary and frontend distribution files. The profile hash and each run's metadata provide the run provenance. For the pinned-source supplement build, follow [Reproduction](#reproduction). Do not change script or profile hashes to bypass the pin.

## Retained attempts and checks

The evidence inventory contains 22 controls invocations: 15 passed and 7 aborted. It contains five baseline invocations: two aborted before measurement, one complete run whose original analysis was invalid because of signed-versus-clamped lag handling, and the two runs for which the archived analyzer reported `profile_meets_target`. The earlier 77.2 ms observation came from the superseded run and is not part of this result. The two warm-up reconciliation aborts followed an asynchronous wait race in the measurement script; they do not establish an Access defect. Raw attempt files remain unchanged.

The orchestrator reports separate harness checks: four analyzer mutations caught with six clean passes; two lag mutations caught with six clean passes; two fixture mutations caught with six clean passes; and an old asynchronous browser wait mutation caught, followed by six clean helper runs. Its always-false poll timed out in 151 ms against a 150 ms deadline. These checks were run by the orchestrator and were not repeated for this report. The runner child-process self-check previously failed with `EPERM` and was not rerun. The supplemental `checkJs` attempt failed because of Node type and JavaScript typing issues; it is not a passing check.

The dated files `pass2-batch.md`, `follow-up-20260927.md`, `async-reconcile-polling-20260927.md`, and `fixture-wait-20260927.md` are historical investigation notes. Their pending-work statements describe earlier states. Use this README and [RESULTS.md](RESULTS.md) for the current evidence status.

## Supplement 2026-12-03

The supplement ran on the same pinned source `036f776f`, rebuilt in a separate worktree. The build changed `packageManager` from `pnpm@11.12.0` to `pnpm@11.13.1` for the build only and restored it before the runner started. Each supplement run's `metadata.json` contains the rebuilt artifact hashes and the build toolchain record. `artifact-provenance.json` records the September build. The [dated verification receipt](verification/supplement-2026-12-03.json) includes the supplement's toolchain record.

The runner copies the browser observation before it normalizes the sample. `analyze.mjs --supplement` compares the occurrence ID, offline control, transport, error classification, HTTP status, and decision in `captures.jsonl` and the saved samples. The independent self-check sets a valid offline control and supplies unknown scan transport. It checks for `inconclusive_generator` ([analyze.mjs:266](analyze.mjs#L266)). For an A/B abort due to unknown scan transport with otherwise consistent evidence, read-back reports `incomplete_aborted` as the overall result ([analyze.mjs:1249](analyze.mjs#L1249)). The A/B classification is `inconclusive_generator`. The live 502 control proves capture and preservation of these fields, not the unknown-transport classification; the classifier stops at the offline-control check first ([offline-evidence.mjs:97](offline-evidence.mjs#L97)) (S-7 finding VER-1).

Each supplement run uses four fresh tickets and four fresh Chrome contexts:

- `control-online` used an accepted online scan. `control-502` returned a non-JSON HTTP 502 in an online context. Both classified as `inconclusive_generator` at the offline-control check. In the live 502 case, the capture and saved sample both record transport `response`, error `unknown_transport`, HTTP status `502`, and a null decision.
- Scanner A queues the shared ticket and its own ticket offline. Scanner B queues the shared ticket offline. B reconnects first and commits the shared redemption. At the pre-A check, the runner verified B's committed occurrence and ticket and recorded zero reconciliation requests from A.
- A reconnects. The shared scan returns `conflict` with one admission-conflict alarm; the other scan records a redemption. Immediately before A reconnected, the runner found zero matching status nodes. After A's checks, it sampled one visible notice on the pinned `036f776f` scanner with the exact text `Synced 2 offline scan(s) — 1 conflict flagged for the operator.` The time of its first appearance is unverified.

Result: seven unmutated runs, all `pass`, none aborted. Eight live mutations each failed with the expected code: the restored overwrite and the restored status mask (`capture_fields_mismatch`), a wrong expected B occurrence and a wrong expected B ticket, a hidden notice, a wrong batch total, a wrong conflict count, and a stale notice. For each of the eight live mutations, the receipt records the change, command, harness hashes, and result. The nine pure mutation entries give the change and the reported failing self-check case. The receipt also notes one repeat of a pure mutation.

The seven honest runs record the scan controls and the later A/B notice sample on `036f776f`. They give no latency verdict. The scanner at `746f72a5` uses the recorded count and a period before the conflict sentence. The A/B run receipts cover `036f776f` only. The owner accepted R5-1, R5-2, R5-3, and A5-1 under TKT-492 D19 and S-7 amendment 1. See the [accepted harness limits](RESULTS.md#accepted-limits-of-the-supplement). TKT-647 must close those gaps before TKT-489 reuses the harness. TKT-489 owns new latency measurements and performance claims.

## Reproduction

The runner requires the pinned source revision, the exact profile and harness files, the build artifacts, Node dependencies, Google Chrome, Docker Compose, and `zbarimg` from the host ZBar command-line tools on `PATH` (the runner starts the stack with `scripts/browser.sh up`, which stops when `zbarimg` is missing; see the browser prerequisites in [docs/testing.md](../../testing.md)). It creates and removes an isolated Compose project.

Use a separate checkout at `036f776f`. In that checkout, record the SHA-256 of `package.json` and `pnpm-lock.yaml`. Save a copy of the original `package.json` outside that checkout; the runner preflight refuses any untracked file in the checkout outside `docs/evidence/TKT-492/` ([run.mjs:534](run.mjs#L534)). For the build, change only `packageManager` to `pnpm@11.13.1`. Check that `pnpm --version` reports `11.13.1`. Record the changed `package.json` hash and the actual pnpm, Node, and Go versions. Run `make deps`, then `make build-gate-linux build-ts`. Check that the lockfile hash still matches. Restore the original `package.json` from that copy even if the build fails, and leave no backup file in the checkout. Verify its hash before you run the scanner.

Copy `run.mjs`, `analyze.mjs`, `offline-evidence.mjs`, and `profile.json` from this evidence directory. In the same directory in the separate checkout, create `build-provenance.json` from this build. Use the eight field names from `build_toolchain` in the dated verification receipt. Put the fields at the top level of the new file. Use the original and effective package-manager values, both manifest hashes, the lockfile hash, and the tool versions you recorded. The runner requires this file and hashes the built artifacts itself.

Supplement:

```sh
node docs/evidence/TKT-492/run.mjs --mode supplement
# Set RUN_DIR to the run directory that the runner printed.
RUN_DIR=docs/evidence/TKT-492/runs/supplement-2026-12-03/run-YYYYMMDDTHHMMSSmmmZ-xxxxxxxx
node docs/evidence/TKT-492/analyze.mjs --supplement "$RUN_DIR"
```

Run `analyze.mjs --supplement` on a saved supplement run to print its read-back verdict. Read-back checks only the artifact hash entries in the run's `metadata.json` (S-7 finding DOC-4; [offline-evidence.mjs:176](offline-evidence.mjs#L176)). Each entry must have a safe relative path and a lowercase 64-digit hexadecimal SHA-256 value. Entries must exist for six executables under `bin/gate/` (`catalog`, `inventory`, `commerce`, `payments`, `access`, and `gateway`), `web/storefront/dist/server/entry.mjs`, `web/backoffice/dist/server/entry.mjs`, `web/scanner/dist/index.html`, and at least one `.js` or `.mjs` file under `web/scanner/dist/`. Read-back reads no build file and recomputes no build hash. Only the live runner reads and hashes the build files.

Use baseline analysis commands only on a disposable run tree. The current `--all-attempts` and `--attempt NN` modes write `analysis.json` and `analysis.md` ([analyze.mjs:1301](analyze.mjs#L1301), [analyze.mjs:1305](analyze.mjs#L1305)) before they set the failure exit status on a harness mismatch ([analyze.mjs:1309](analyze.mjs#L1309)) (S-7 finding IMPL-A2). To re-analyze the archived v1 runs, use the historical harness and receipts at `fbcac39a2c0374dfa383d5a4b617cded50b7c724` in a disposable copy. Verify the original build artifacts against `artifact-provenance.json` first. If those artifacts are unavailable, use the archived verdict.

`RESUME.md` and `TKT-489-amendment.md` are dated records from September. The owner since updated the TKT-489 description on the board; the draft amendment is superseded.
