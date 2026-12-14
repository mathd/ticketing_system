# ADR-035: Eight Go modules stay; a gate enforces one version per shared dependency

Date: 2026-07-28

## Status

Accepted

## Context

The repository has **eight** Go modules — five services, the gateway, `shared/go` and `smoke` —
under one `go.work`, in one repo, shipping as **one deploy unit** (ADR-001, ADR-002). Nothing here
is independently versioned or independently consumed by anyone. The 2026-07-25 architecture review
(recommendation R9) flagged the layout as cost without benefit, and pointed at visible dependency
drift as the evidence.

Measured at `d28caf1`, four dependencies were declared at two different versions, `smoke` being the
sole outlier in every case:

| Dependency | `smoke` | every other module declaring it |
|---|---|---|
| `github.com/gorilla/mux` | `v1.8.0` | `v1.8.1` |
| `golang.org/x/crypto` | `v0.54.0` | `v0.52.0` |
| `golang.org/x/sys` | `v0.47.0` | `v0.45.0` |
| `golang.org/x/text` | `v0.40.0` | `v0.37.0` |

The review also named `otel` and `kin-openapi` as drifted. They are not: they are declared by only
some modules (otel by 2 of 8, kin-openapi by 3 of 8), at **one** version each. A module that does
not import a package has no business pinning it — that is correct, not drift.

### What is actually broken — say it precisely

**This is declaration drift, not runtime drift.** Every supported build already resolves a single
MVS list, because every Go command in this repo discovers the root `go.work`:

- From `services/inventory`, `go list -m golang.org/x/text` reports **`v0.40.0`** — `smoke`'s
  version — while that module's own `go.mod` declares `v0.37.0`.
- The `Makefile`'s per-module `cd $$m && go test ./...` loops are **not** isolated builds; `cd` does
  not leave the workspace.
- `build/go.Dockerfile` copies `go.work` before building, so container builds resolve the same way.
- With `GOWORK=off`, the five services do not build at all: they never `require ticketing/shared`.

So no two deployed binaries are running different versions of anything today. What is broken is
that **the manifests no longer describe what is built**: a reviewer reading `services/access/go.mod`
sees `x/text v0.37.0` and cannot see that a bump in `smoke` moved access's actual build to `v0.40.0`.
The blast radius of a dependency change is invisible at the place a reviewer looks for it, and the
divergence becomes real the moment anything is built outside the workspace.

**And it does not self-heal.** `go mod tidy` run across all eight modules on the drifted tree was a
complete no-op: zero diff, all four drift groups intact. The repository was simultaneously *fully
tidy* and *fully drifted*. Normal maintenance would never have corrected it, and nothing in the gate
noticed. `go work sync` is the only Go-provided operation that aligns manifests to the workspace
build list.

## Possible Solutions

- **Option 1: Collapse to one `go.mod` at the repo root.**
    - Pros:
        - Drift becomes impossible **by construction** — one manifest, one version of everything.
          No check to write, no check to maintain, no way to regress.
        - Honest about the topology: one repo, one deploy unit, one dependency set.
        - Removes `go.work`, `go.work.sum` and eight `go.mod`/`go.sum` pairs.
    - Cons:
        - **61 changed paths.** A root module named `ticketing` maps `shared/go/domainevent` to
          `ticketing/shared/go/domainevent`, so all **28** files importing `ticketing/shared/...`
          need rewriting. Physically moving `shared/go` to `shared/` would preserve those imports,
          but 13 non-Go files reference the `shared/go` path — including `.github/dependabot.yml`,
          `.github/workflows/security.yaml`, the `Makefile`, `scripts/gate-selftest.sh`,
          `docs/architecture.md` and ADR-028/033/034 — so it trades 28 import edits for a larger,
          messier diff that also relocates a kernel two ADRs just placed.
        - Touches `.github/dependabot.yml` and all three workflows.
        - **Buys no runtime correctness today**, because the workspace already selects one graph.
        - A half-collapsed build is worse than either end state, so it cannot be staged.

- **Option 2: Keep the eight modules; fail the gate when two declare different versions.**
    - Pros:
        - **21 changed paths**, 14 of them mechanical `go.mod`/`go.sum` alignment.
        - Preserves ADR-002's five binaries, ADR-022's per-binary `migrate` entrypoints and Compose
          jobs, ADR-009's catalog-owned `tool` directive, and the `shared/go` kernel location that
          ADR-033/034 established.
        - No Dockerfile, Compose, workflow, `go.work` or import-path change at all. All twelve
          Compose `PKG` build args stay valid.
        - Reversible: deleting one script, one Make prerequisite and four documentation paragraphs
          undoes it.
    - Cons:
        - A check to maintain, and a failure mode (drift) that remains *possible* rather than
          *unrepresentable*.
        - Dependabot will now open PRs that fail the gate — see Consequences.

- **Option 3: Do nothing.**
    - Pros: zero diff.
    - Cons: the measurement above shows the drift is invisible to every existing tool, is preserved
      by `go mod tidy`, and grew unnoticed. "Nothing notices" is the defect.

## Decision

**Option 2.** The eight modules stay. `scripts/check-go-dependency-drift.sh` runs as a `make check`
prerequisite and fails when any dependency declared by two or more modules carries more than one
version. The four drifted declarations were realigned with `go work sync`.

The check reads manifests only, through `go mod edit -json` — no package loading, no downloads, no
workspace resolution. Eight modules parse in ~0.2s, so the ~2min gate TKT-42 bought is not spent
here. A dependency declared by exactly one module is ignored: forcing every module to pin what it
does not import would fight `go mod tidy` and misdescribe package ownership.

Rejected as the implementation: **`go work sync && git diff --exit-code`**, which mirrors the
existing `check-generate` idiom in two lines and runs in 0.19s warm. It loses on three measured
counts — it took ~5 minutes on a cold module cache and can require the network; it mutates the
working tree during the gate; and `git diff` cannot see the untracked `gateway/go.sum` that
`go work sync` creates.

Collapse is not rejected forever. Reconsider it if a module ever needs to be independently
consumed or versioned, or if the check's maintenance cost exceeds the 61-path move.

### Amendment (TKT-265, 2026-08-21): the vertical direction is now gated too

The decision above closes **horizontal** drift — two modules declaring different versions of the
same dependency. It is silent on the **vertical** direction, and that silence was a real gap:
MVS can raise a *selected* version through a transitive requirement without any `go.mod` line
changing, leaving every manifest internally consistent while describing a build that is not what
happens. `go mod tidy` does not correct it, and the horizontal checker cannot see it — the
versions agree with each other, they just all agree on the wrong number.

Measured at `afa333f4`, on a tree where `make check` was green: **14 lagging declarations across
seven modules** — `x/crypto` v0.54.0 (selected v0.55.0) in six, `x/text` v0.40.0 (selected v0.41.0)
in seven, `x/net` v0.56.0 (selected v0.58.0) in `shared/go`.

`scripts/check-go-build-list-lag.sh` now runs as a second `make check` prerequisite and fails when
a module declares a version **below** the one the workspace selects. Absent is not lagging: a
module that does not declare a dependency at all remains correct, for the same reason the
horizontal check ignores single-module declarations.

**It is a separate script, and it is NOT offline.** The horizontal checker's contract is
manifest-only and offline (`go mod edit -json` never resolves the workspace); this one must
resolve the build list, so it uses `go list -m`, which walks the module graph and **cannot run
under `GOPROXY=off` on a cold cache** (measured: 0.18s warm; 22s and ~315MB on a cold cache with
network; fails outright offline). Folding the two together would falsify the horizontal checker's
stated contract, so they stay separate.

That cost is smaller than it first appears, which is why the trade was taken: **`make check`
already requires the network on a cold machine** — its first prerequisite is
`deps: pnpm install --frozen-lockfile`, whose own comment reads *"clean clone needs nothing
pre-installed"*, and `check-generate` then runs `go tool oapi-codegen`. What is spent here is one
script's offline capability, not the gate's. No CI job, Make target or developer document in this
repo sets `GOPROXY=off` or depends on an air-gapped run.

Two of the three grounds on which `go work sync && git diff --exit-code` was rejected above do
**not** apply to this check: it does not mutate the working tree, and it never consults `git`, so
untracked sum files cannot be invisible to it. The third ground — the untracked `gateway/go.sum` —
is now **historical**: that file was committed by this ADR's original change and is tracked today.

The non-mutation is **arranged, not inherent**, and this is worth stating because the first
implementation did not have it. Resolving the module graph makes Go write any checksums it learns
into `go.work.sum`; on a cold or incomplete cache that modifies a tracked file, which is exactly
the property the naive approach was rejected for. **`-mod=readonly` does not prevent it** — the
write targets the workspace sum file, which that flag does not govern. Both facts were established
by execution during review, after the first version of the checker mutated `go.work.sum` on a seeded
tree. The check therefore runs every `go list -m` against a **copy** of `go.work` (via `GOWORK`),
so any such write lands in a temporary directory that is discarded. A regression case in
`scripts/gate-selftest.sh` asserts the tree is unchanged after a run on a tree with an incomplete
cache.

**The version guarantee is scoped to unreplaced external modules.** A `replace` directive can make
the selected *version* match while the build links different source, so the check normally refuses
to report a verdict. The sole exception is an unversioned replacement whose target is the exact
directory of another module already named by this workspace and whose declared module path matches
the replacement path. The checker verifies both facts. Services use that exception for
`ticketing/shared` so their manifests also resolve with `GOWORK=off`; the workspace module itself,
not a second copy or version, remains the linked source.

The standalone-module check and the build-list check both compare their canonical argument paths
with `go work edit -json` before reporting a verdict. Missing, extra, and duplicate paths are
refused. `GO_MODULES` is hand-maintained, so without this comparison a ninth workspace module could
be omitted from the checks while both still reported success about the old eight-module subset.
The gate self-test adds exactly that ninth module without changing `GO_MODULES` and requires both
production checkers to fail.

`go work sync` remains the **repair** operation, not the enforcement one. The 14 lagging
declarations were realigned with it before the check was added; that realignment raised every
affected version to what the workspace already selected, lowered nothing, moved no major version,
and left the selected build list **byte-identical** (verified by diffing `go list -m all` across
the change). It has zero runtime effect — it makes the manifests describe a build that was already
happening. The indirect-requirement churn it also produced (`services/access` gaining seven
requirements, `services/commerce` gaining `gorilla/mux` and dropping `kr/pretty`) was committed
rather than left, so that a future `go work sync` does not regenerate an unexplained diff.

### What this guarantees — and against whom

Stated in ADR-021's register, because "the gate enforces one version" is exactly the kind of claim
that overreaches:

- **Closed:** an *honest* maintainer — or Dependabot — can no longer leave two modules declaring
  different versions of a shared dependency without the gate failing, **nor leave a module
  declaring a version below the one the workspace selects**. Both directions of accidental
  declaration drift are now loud at the commit that introduces them. The vertical half is closed
  only when the module graph can actually be resolved: an unresolvable graph, an unreadable
  manifest or a truncated parse **refuses to report a verdict** (exit 2) rather than reporting no
  lag.
- **Not closed, and not closeable here:** anyone editing a `go.mod` and the checker in the same
  commit. The check lives in the repo it checks; it constrains mistakes, not intent. The same
  applies to the workspace inputs — someone who edits `go.work` and the checker together can make
  the repository accept its own chosen answer. **An external `replace` directive is outside the
  guarantee** and makes the checker refuse a verdict. The local-workspace exception above is an
  identity check, not a version claim.
- **Not claimed:** that either check fixed a runtime version split. There has never been one.
  Both the original realignment and TKT-265's left the workspace build list **byte-identical** —
  verified by comparing `go list -m` before and after. Nor is it claimed that every selected
  dependency appears in every manifest: only a *declared* version below the selected one is
  rejected, and an absent declaration stays valid. Nor that the gate is offline — the vertical
  check needs the module cache or the network.

### Amendment (TKT-664, 2026-12-14): non-mutating go work sync idempotency check (not yet implemented)

**Status: this check is not yet implemented.** This amendment records a decision only. No gate
stage, Make target, script or self-test case for it exists. Until the check lands, no gate
enforces that `go work sync` leaves a clean tree unchanged. The only check is manual: run
`go work sync` in a throwaway copy of the committed tree and make sure that
`git status --porcelain` prints nothing. A Backlog follow-up ticket tracks the implementation. Its
title is 'Implement the non-mutating go work sync gate check (TKT-664 decision 1)'. The orchestrator files
it when TKT-664 merges.

**Why.** This ADR names `go work sync` as the repair operation and says that it is idempotent
against a clean tree. TKT-664 found a tree where that was false and no gate check saw it.
`gateway/cmd/gateway/main_test.go` imports packages from `go.opentelemetry.io/otel/sdk` and
`go.opentelemetry.io/otel/trace`, but `gateway/go.mod` marked both modules `// indirect`. At
`b889a629` (Go 1.27.4), `go work sync` on a clean copy of the tree moved the two modules into the
first `require` block and changed no version and no other file. `check-dep-drift`,
`check-build-list-lag` and `check-go-standalone` passed before and after that change, because
none of them reads `// indirect` markers. TKT-664 applied the `go work sync` output to
`gateway/go.mod`.

**(a) Adopted design.** A future check copies the workspace module directories (the eight
`GO_MODULES`), `go.work` and `go.work.sum` to a temporary directory. It runs `go work sync` in
that copy. Then it compares each `go.mod`, each `go.sum`, `go.work` and `go.work.sum` in the copy
with the same file in the workspace. It does not write to the workspace.

- Exit `1`: one or more of these files is different.
- Exit `2` (refuse a verdict): the copy fails, the module-set validation fails, or `go work sync`
  fails. The check must call `scripts/check-go-workspace-module-set.py` with its own checker name
  before it reports a verdict, as the two existing module checks do.

The follow-up ticket must also keep the literal stage list of `check-all:`
([ADR-086](ADR-086-parallel-ci-gate-parts.md)). It must add a positive control, seeded failures
with exact exit statuses, and a non-mutation case to `scripts/gate-selftest.sh`.

**(b) Cost and dependencies.** Source: the TKT-664 shaping run at `b889a629`, Go 1.27.4,
2026-12-14.

- The copy of the module directories with `go.work` and `go.work.sum` took 0.05 s for 13 MB.
- `go work sync` in that copy took 0.8 s on a warm module cache.
- `go work sync` took 10.3 s with an empty `GOMODCACHE` and the network on. The module cache holds
  632 MB afterwards. No measurement of network bytes exists.
- The `go work sync` output was the same for `linux/amd64`, `darwin/arm64` and `windows/amd64`.

The check needs a warm module cache or network access to `GOPROXY`. This is the same class of
need as `check-build-list-lag`, and the gate already needs the network on a cold machine (see the
TKT-265 amendment above). Offline on a cold cache, `go work sync` cannot resolve the module graph,
so the check must refuse a verdict (exit `2`). It must not report "no difference".

**(c) Blind spot.** `go work sync` does not remove every extra `go.sum` line, so the check cannot
find every extra entry. Source: throwaway copies of `c9f91182` (Go 1.27.4), run during the
TKT-664 code review. A duplicate of an existing line (`shared/go/go.sum` line 91, added a second
time) stayed after `go work sync`, so the check does not see it. An entry for an unknown module
(`z.example/test v1.0.0`) and a line copied from `services/catalog/go.sum` into
`shared/go/go.sum` were removed, so the check sees them as a difference. Do not assume either
result for other kinds of extra entry until a test shows it. The TKT-664 shaping run at
`b889a629` also recorded that `go work sync` repaired three other seeds: an
`// indirect` marker added to a direct requirement in `services/access/go.mod`, one line removed
from a `go.sum`, and one line removed from `go.work.sum`. A seed that `go work sync` repairs is a
difference that the check sees.

**(d) Grounds of the old rejection.** The Decision section above rejected
`go work sync && git diff --exit-code` on three grounds. Two of them do not apply now:

- *Cold-cache cost.* The old figure was about 5 minutes (2026-07). The TKT-664 shaping run
  measured 10.3 s with an empty `GOMODCACHE` and the network on (`b889a629`, Go 1.27.4). The need
  for the network stays, and (b) above accepts it.
- *Untracked `gateway/go.sum`.* That file is tracked. It entered Git empty in July 2026
  (`b7131764`) and has 75 lines at `b889a629`. The 'created (empty)' text in Consequences below is
  historical; a note there says so.

The third ground, a change to the working tree during the gate, does not apply to the adopted
design, because the check runs `go work sync` in a temporary copy only.

**(e) Rejected alternatives.**

- *In-place `go work sync && git diff --exit-code`, with a check for new untracked files* (TKT-664
  decision 2). It is two or three lines and also takes about 0.8 s warm. `check-generate` already writes
  generated files in place, so the mutation objection is weaker than in 2026-07. It is still
  worse than the copy: a failed run leaves rewritten manifests in the working tree, the tree then
  differs from the tree digest that `scripts/gate.sh` recorded at the start, and `git diff` cannot
  see a new file without more handling. The follow-up ticket can change to this form at low cost
  if the owner prefers it.
- *Per-module `GOWORK=off GOPROXY=off go mod tidy -diff`* (TKT-664 decision 3). It finds the TKT-664
  defect and does not change the tree. But it cannot run offline on a cache that only
  `go list -deps -test -tags smoke ./...` filled: at `b889a629` (Go 1.27.4) it failed with
  `github.com/go-logr/logr@v1.2.2: module lookup disabled by GOPROXY=off` (exit 1). So it has no
  offline benefit over the adopted design. It also checks a per-module tidy result, not the
  workspace `go work sync` operation that this ADR names as the repair, and it does not replace
  the lag check.

**(f) Implementation status.** The check is not yet implemented. The idempotency of `go work sync`
stays unenforced by any gate until the follow-up ticket 'Implement the non-mutating go work sync
gate check (TKT-664 decision 1)' lands. The guarantees in "What this guarantees — and against whom" above
do not change with this amendment.

## Consequences

- `make check` gains a `check-dep-drift` stage before `lint`. CI is unchanged: it runs `make check`
  verbatim, so the gate and CI stay mirrored by construction (COS 3).
- `scripts/gate-selftest.sh` gains a seeded case — drop access's `otel` requirement to `v1.43.0`,
  assert the target fails — preceded by a **positive control** asserting the clean baseline passes.
  Without that control an always-failing checker would satisfy its own negative test. This is the
  first seed that mutates an existing file rather than adding one, which is why the control is new.
- **Dependabot now generates gate failures, by design.** `.github/dependabot.yml` runs `gomod`
  weekly over all eight module directories with no `groups:` key, so it opens one PR per module. A
  bump to a dependency a sibling also declares will fail `check-dep-drift` until the sibling is
  raised too. The fix on such a PR is a follow-up `go work sync` commit, and the checker's failure
  message says so. Dependabot grouping was deliberately **not** added in the same change: it is a
  separate judgement about update batching, and it should be made against real friction rather than
  a prediction of it.
- Realignment raised eight declarations (`gorilla/mux`, `x/crypto`, `x/mod`, `x/net`, `x/sync`,
  `x/sys`, `x/text`, `x/tools`) and added five test-only indirect requirements that `go work sync`
  pulls from the workspace build list (`go-spew`, `go-difflib`, `go-cmp`, `kr/pretty`,
  `rogpeppe/go-internal`). **No dependency changed major version** — no module path's `vN` suffix
  moved. All eight raises were to versions the workspace was *already* selecting.
- `gateway/go.sum` is created (empty — the gateway has no dependencies) and committed, so that
  `go work sync` is idempotent against a clean tree.
  *Historical note (TKT-664, 2026-12-14): this item describes the July 2026 change. The empty file
  entered Git in `b7131764`. At `b889a629` it is tracked and has 75 lines. No gate enforces the
  idempotency of `go work sync` yet; see the TKT-664 amendment above.*
