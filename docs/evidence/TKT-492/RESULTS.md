# TKT-492 results

## Decision

The archived v1 analyzer reported `both_repetitions_meet_target` for the two runs on `036f776f`. It reported valid scheduling and transport, passing correctness, and 2,000 measured samples per run. It reported zero samples at or above 500 ms. The maxima were 74.3 ms and 253.2 ms. The v1 runner replaced the observed offline transport fields before it saved the rows. The archived verdict therefore cannot establish transport validity for those offline samples. The December supplement used separate runs for the capture and notice checks.

| Run | Samples | p50 | p95 | p99 | Maximum | Scheduler lag p99 / max |
|---|---:|---:|---:|---:|---:|---:|
| [Baseline 01](https://github.com/mathd/ticketing_system/tree/7ba95e98f4b8e9cfb7cf4e84157239212664a729/docs/evidence/TKT-492/runs/baseline-01/run-20260927T234917112Z-9db69da7/) | 2,000 | 40.0 ms | 53.2 ms | 59.6 ms | 74.3 ms | 0.400 / 6.1 ms |
| [Baseline 02](https://github.com/mathd/ticketing_system/tree/7ba95e98f4b8e9cfb7cf4e84157239212664a729/docs/evidence/TKT-492/runs/baseline-02/run-20260928T000044752Z-f83a75d0/) | 2,000 | 41.7 ms | 58.0 ms | 74.1 ms | 253.2 ms | 2.400 / 11.9 ms |

The profile requires each measured latency to be below 500 ms. Both recorded maxima are below that threshold. Percentiles describe the distribution.

## Results by class

The following figures combine the two archived v1 runs. Each class has 800 online samples or 400 offline samples. The analyzer's quantile method produced the percentiles. The 500 ms test applies to every sample, including each class maximum.

### Accepted online

| Class | Samples | p50 | p95 | p99 | Maximum |
|---|---:|---:|---:|---:|---:|
| Single-entry acceptance | 800 | 43.6 ms | 57.2 ms | 69.0 ms | 109.8 ms |
| Pass acceptance | 800 | 44.3 ms | 57.2 ms | 69.3 ms | 122.6 ms |

### Refused online

| Class | Samples | p50 | p95 | p99 | Maximum |
|---|---:|---:|---:|---:|---:|
| Duplicate refusal, `already_redeemed` | 800 | 40.8 ms | 53.3 ms | 63.3 ms | 126.7 ms |
| Pass-policy refusal, `exit_required` | 800 | 41.1 ms | 53.3 ms | 60.9 ms | 253.2 ms |

### Offline queued

| Class | Samples | p50 | p95 | p99 | Maximum |
|---|---:|---:|---:|---:|---:|
| Single-entry queue | 400 | 37.8 ms | 57.8 ms | 68.8 ms | 79.7 ms |
| Pass queue | 400 | 36.4 ms | 60.3 ms | 71.9 ms | 125.6 ms |

Each run included exactly 400 samples in each of the four online classes and 400 offline queued samples. The archived analyzer reported zero missed arrivals, overlaps, unknown transport failures, and latency violations. Its offline transport count used the overwritten fields.

## Correctness evidence

Both `correctness.json` files report `passed`, six passing correctness sequences, no failures, a passing lifecycle verifier, and a passing four-context single-entry race. Each race observed one accepted scan and three `already_redeemed` refusals while all four request intervals overlapped.

Each run also checked the persisted admission and reconciliation state. The assertions found 800 accepted online decisions, 800 online refusals, 350 recorded offline decisions, 50 offline conflicts, no pass-policy conflicts, and 50 admission conflict alarms. The six sequences covered single acceptance, duplicate refusal, multi-entry pass admission and exit policy, offline queueing, and offline reconciliation. These assertions report the persisted outcomes for the recorded cases. The runs checked those outcomes outside the latency interval.

## Environment and limits

The exact profile SHA-256 is `497f6069cd79e344bf1605d7f531cbc2a971b7241e9aab8a7414beafd6746813`. Both runs used source HEAD `036f776f32656cf978b8a397ff51787b7f834de6`, headless Chrome `153.0.8010.47`, Playwright `1.62.1`, Node `v24.11.1`, and Linux x64 under WSL2 on a 12th Gen Intel Core i5-12600K host with 16 logical CPUs and 62.8 GiB reported memory. Docker reported zero per-container CPU and memory limits. The 19-service stack used `compose.yaml`, `compose.direct-ports.yaml`, `compose.onsale-load.yaml`, `compose.smoke-cadence.yaml`, and `compose.smoke.yaml`. The metadata records Access lifecycle checkpoints at 1 s, event retry delays of 100, 200, 400, 800, 1,000, and 1,000 ms, commerce recovery and refund reversal at 2 s, health checks and telemetry export at 5 s, and database pools of 25 open and 10 idle connections with 30 min maximum lifetime and 5 min maximum idle time. Service image IDs and references are retained in each run's `metadata.json`.

Four contexts offered four scans per second, staggered by 250 ms, with one request at a time per context. Each run used 240 warm-up scans followed by 2,000 measured scans. The scanner timing starts at click and ends after the fresh result remains in the DOM at a second animation frame. That point is a rendering-opportunity proxy; it does not prove physical display time. Offline timing ends at the queued result and excludes later reconciliation latency. Reconciliation, admission policy, and lifecycle checks ran outside that latency interval.

This result is local to the recorded host, Compose topology, browser, workload, and measurement boundary. It does not establish a general latency guarantee. It does not show that production optimization is needed. No production implementation was changed for this evidence report.

## Limits of the v1 receipts

The v1 runner overwrote the observed offline control, transport and error fields with `enabled`, `failed_offline` and `intentional_offline` before it saved the offline rows, and the normalizer cleared their HTTP status and decision. The saved offline rows therefore record the planned values, not what Chrome observed. The v1 analyzer could also report `correctness_failure` for an offline row with an invalid control or an unknown transport. The v1 reconciliation check verified the response, IndexedDB state, lifecycle rows and alarms, but not the conflict notice that the scanner shows. The v1 receipts stay unchanged as historical records.

## Supplement 2026-12-03

Owner decision D14 approved a focused supplement for the two limits. It ran on the pinned source `036f776f`, rebuilt in a separate worktree, with host Chrome `158.0.8127.88`, Playwright `1.62.1` and Node `v24.11.1` on the same host. Harness SHA-256: runner `8ee95434…`, analyzer `18fa3eaa…`, offline evidence `2cb07eb1…`. The full hashes, build toolchain receipt and eight live mutation records and nine pure mutation summaries are in [verification/supplement-2026-12-03.json](verification/supplement-2026-12-03.json).

| Run | Result | `control-online` | `control-502` | A/B set | A sync requests at pre-A check | Notice sampled after A's checks |
|---|---|---|---|---|---:|---|
| [run-20261203T081004646Z-09959181](https://github.com/mathd/ticketing_system/tree/7ba95e98f4b8e9cfb7cf4e84157239212664a729/docs/evidence/TKT-492/runs/supplement-2026-12-03/run-20261203T081004646Z-09959181/) | pass | inconclusive_generator | inconclusive_generator | pass | 0 | exact |
| [run-20261203T082007371Z-0d1359e9](https://github.com/mathd/ticketing_system/tree/7ba95e98f4b8e9cfb7cf4e84157239212664a729/docs/evidence/TKT-492/runs/supplement-2026-12-03/run-20261203T082007371Z-0d1359e9/) | pass | inconclusive_generator | inconclusive_generator | pass | 0 | exact |
| [run-20261203T082107728Z-3eea5e3d](https://github.com/mathd/ticketing_system/tree/7ba95e98f4b8e9cfb7cf4e84157239212664a729/docs/evidence/TKT-492/runs/supplement-2026-12-03/run-20261203T082107728Z-3eea5e3d/) | pass | inconclusive_generator | inconclusive_generator | pass | 0 | exact |
| [run-20261203T082206499Z-6c4b8171](https://github.com/mathd/ticketing_system/tree/7ba95e98f4b8e9cfb7cf4e84157239212664a729/docs/evidence/TKT-492/runs/supplement-2026-12-03/run-20261203T082206499Z-6c4b8171/) | pass | inconclusive_generator | inconclusive_generator | pass | 0 | exact |
| [run-20261203T082314248Z-98df8507](https://github.com/mathd/ticketing_system/tree/7ba95e98f4b8e9cfb7cf4e84157239212664a729/docs/evidence/TKT-492/runs/supplement-2026-12-03/run-20261203T082314248Z-98df8507/) | pass | inconclusive_generator | inconclusive_generator | pass | 0 | exact |
| [run-20261203T082414985Z-d51cd457](https://github.com/mathd/ticketing_system/tree/7ba95e98f4b8e9cfb7cf4e84157239212664a729/docs/evidence/TKT-492/runs/supplement-2026-12-03/run-20261203T082414985Z-d51cd457/) | pass | inconclusive_generator | inconclusive_generator | pass | 0 | exact |
| [run-20261203T082514710Z-76a67479](https://github.com/mathd/ticketing_system/tree/7ba95e98f4b8e9cfb7cf4e84157239212664a729/docs/evidence/TKT-492/runs/supplement-2026-12-03/run-20261203T082514710Z-76a67479/) | pass | inconclusive_generator | inconclusive_generator | pass | 0 | exact |

The first run preceded the mutations as a scenario check; the other six followed the last mutation. Each run's `verdict.json` comes from `analyze.mjs --supplement`. Read-back of the saved files in the ticket checkout gave the same verdict. The archived `run_dir` values were changed to repository paths after the run; nothing else in the verdicts changed.

Eight live mutations, each in a scratch directory outside `runs/`, failed as expected:

- Restored offline overwrite: `capture_fields_mismatch` on both controls for control, transport and error.
- Restored status and decision mask: `capture_fields_mismatch` on `status` and `decision` (`control-online`) and on `status` (`control-502`).
- Wrong expected B occurrence or wrong expected B ticket: `supplement_b_shared_occurrence_mismatch` or `supplement_b_shared_ticket_mismatch`, with zero A requests and no A commit.
- Hidden notice, batch total 2 changed to 3, conflict count 1 changed to 2: `supplement_notice_visibility_timeout` or `supplement_notice_text_mismatch`. Each run passed the request, response, local state, lifecycle and alarm checks first.
- A visible notice inserted before A reconnects: `supplement_notice_stale`, with zero A requests.

Under S-7 amendment 1, these seven honest runs record observations on the pinned source `036f776f`. Both online scan controls classified as `inconclusive_generator` at the offline-control check. The runner sampled `Synced 2 offline scan(s) — 1 conflict flagged for the operator.` after A's checks. The scanner at `746f72a5` uses the recorded count and a period before the conflict sentence ([App.tsx:393](../../../web/scanner/src/App.tsx#L393)). The maintained TKT-566 browser case checks that format for its own mixed batch ([scanner-mixed.mjs:203](../../../test/browser/lib/scanner-mixed.mjs#L203)) (S-7 findings DOC-1 and VER-S1). The A/B observation applies to the pinned build. The supplement gives no latency verdict. The accepted harness limits apply to these results.

## Accepted limits of the supplement

Round 5 found four High limits in the evidence harness. The owner accepted them under TKT-492 D19 and S-7 amendment 1. TKT-647 owns the fixes and must close the gaps before TKT-489 reuses the harness.

- R5-2. The harness can report a reconciliation request with no response as a database correctness failure.
- A5-1. The offline render check uses page visibility. A hidden result element can pass that check.
- R5-3. The runner samples the notice after A's checks. The time of its first appearance relative to A's matched response is unverified.
- R5-1. Read-back compares the occurrence ID and the five observed scan fields. It uses the saved class, heading, text prefix, and freshness data without deriving them from the capture.

Read-back requires `fixtures.json`. A pass can lack the independent fixture object or the host, browser, and topology provenance. A pass can also include an inventoried abort record when the metadata says the run is complete.

Read-back checks the consistency of the saved files against their recorded hashes. It cannot authenticate the evidence that it reads. `trusted: true` in a verdict means that these checks passed, not that the run is authentic. Treat the supplement as evidence from honest runs on the pinned source, not as tamper-resistant proof.

## Status

The retained evidence inventory has 22 controls attempts: 15 passed and 7 aborted. Five baseline invocations remain: two aborted before measurement, one complete attempt with an original analysis invalidated by signed-versus-clamped lag handling, and the two repetitions with archived `profile_meets_target` verdicts. The superseded 77.2 ms observation is not part of these results. The two warm-up reconciliation aborts were measurement-script asynchronous wait races; they do not prove an Access defect. All retained raw files remain unchanged. The supplement analyzer reported seven `pass` verdicts for the pinned-source runs.

TKT-489 read-back on 2026-12-03: description SHA-256 `c8afef36fb440a699c65fcd7944b429de51f8c1e8c4d2a445194b0fdcb9b77be`, status `Backlog`, blocked by TKT-492. The owner updated its description on the board; [TKT-489-amendment.md](TKT-489-amendment.md) is the superseded September draft.
