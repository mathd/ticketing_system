# ADR-035: Eight Go modules stay; a gate enforces one version per shared dependency

Date: 2026-07-28

## Status

Superseded by [ADR-093](./ADR-093-one-go-module.md), 2026-12-29: the Go code is one module, and the checks below do not
exist any more.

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

### Amendment (TKT-663, 2026-12-14): cross-directory Go dependency grouping

**Status: grouping decided, hosted proof pending (COS 6 open; procedure applied to #657-#661 on 2026-12-19, TKT-682).**

The Dependabot bullet in Consequences below deferred grouping until "real friction". That
friction occurred two times. This amendment records the grouping decision. The ADR status above
does not change.

#### Evidence

- **Goose wave, 2026-12-01.** Dependabot opened five PRs that bump `github.com/pressly/goose/v3`
  from 3.30.1 to 3.30.2, one for each service: #564 access, #566 catalog, #568 commerce,
  #569 inventory and #570 payments. Each PR changed only the `go.mod` and `go.sum` of its
  service. Each PR failed `gate-static` at `check-dep-drift` (run 46748825606: access at v3.30.2,
  the four other services at v3.30.1). All five PRs were closed at 2026-12-06T04:34Z. TKT-657
  (`d29b6bf1`, #592) applied the update by hand.
- **Current wave, 2026-12-14.** 33 Dependabot PRs are open. 22 of them are Go PRs: #608, #610,
  #611, #613, #614 and #616 to #632. Dependabot opened one PR for each dependency in each
  directory: access 5, catalog 5, commerce 4, inventory 4, payments 1, `shared/go` 3, gateway 0.
  All 22 PRs fail checks. `check-dep-drift` fails on #629 (`oapi-codegen/runtime`: payments at
  v1.10.0, four services at v1.9.1; run 48161370460) and on #608 (`otel` family: access at
  v1.48.0, the other modules at v1.47.0; run 48161074475). TKT-668 applies these updates by hand.
- **Manifest classification at `b889a629`.** Run from the repository root:

  ```bash
  python3 - <<'EOF'
  import json, subprocess, collections
  mods = "shared/go gateway services/access services/catalog services/commerce services/inventory services/payments smoke".split()
  decl = collections.defaultdict(dict)
  for m in mods:
      d = json.loads(subprocess.check_output(["go", "mod", "edit", "-json", m + "/go.mod"]))
      for r in d.get("Require") or []:
          decl[r["Path"]][m] = "I" if r.get("Indirect") else "D"
  shared = {p: v for p, v in decl.items() if len(v) >= 2}
  print("shared", len(shared))
  for kind, pred in (("all-direct", lambda t: t == {"D"}), ("mixed", lambda t: len(t) > 1), ("all-indirect", lambda t: t == {"I"})):
      sel = {p: v for p, v in sorted(shared.items()) if pred(set(v.values()))}
      print(kind, len(sel))
  EOF
  ```

  Output:

  ```text
  shared 54
  all-direct 7
  mixed 16
  all-indirect 31
  ```

  - **54** dependencies are declared in two or more modules. The count includes direct and
    `// indirect` `Require` rows, because `check-dep-drift` compares both.
  - **7** are direct in each module that declares them: `github.com/getkin/kin-openapi`
    (7 modules), `github.com/go-chi/chi/v5` (5), `github.com/jackc/pgx/v5` (6),
    `github.com/nats-io/nats.go` (5), `github.com/oapi-codegen/runtime` (5),
    `github.com/pressly/goose/v3` (5), and the internal `ticketing/shared` (6). Dependabot does not
    update `ticketing/shared`, so **6** of the 7 are external.
  - **16** are direct in some modules and `// indirect` in others: 11 OpenTelemetry modules,
    `github.com/felixge/httpsnoop`, `github.com/google/uuid`,
    `github.com/oapi-codegen/nethttp-middleware`, `golang.org/x/crypto` and `golang.org/x/net`.
    Example: `go.opentelemetry.io/otel` is direct in `shared/go`, access, catalog, commerce and
    inventory, and `// indirect` in gateway and payments.
  - **31** are `// indirect` in each module that declares them.

#### Options

- **Option G (chosen): one `go-shared` group in the `gomod` block**, with
  `group-by: dependency-name` and `patterns: ["*"]`.
    - Pros:
        - One PR for each dependency, across the directories. It is not one PR for all
          dependencies, so a failed update stays isolated and is easy to revert.
        - For the 6 external all-direct dependencies, the prediction is one PR that changes each
          declaring module and passes `check-dep-drift`. This prediction is not proven.
        - Four added lines in one configuration file. No code change and no gate change.
    - Cons:
        - For the 16 mixed dependencies, the prediction is that the PR still needs a
          `go work sync` commit.
- **Option G plus `allow: [{dependency-type: all}]` (rejected for now).**
    - Pros: for `gomod`, the documented `all` value also includes the dependencies of direct
      dependencies. It can possibly update the `// indirect` rows that keep the mixed
      dependencies apart.
    - Cons: it can also open update PRs for the 31 all-indirect shared dependencies, and for
      7 more dependencies that are `// indirect` in only one module (6 in catalog, 1 in smoke, at
      `b889a629` and at this change). The PR volume is a risk: the classification cannot show how
      many update PRs GitHub would open. Its interaction with `group-by: dependency-name` and
      `patterns` on hosted runs is unverified.
- **A CI bot that pushes `go work sync` commits to Dependabot PRs (rejected for now).**
    - Pros: it can align the mixed dependencies without a person.
    - Cons: it adds a new CI surface that can write to PR branches. That is outside the scope of
      this change.
- **Status quo (rejected).** Dependabot continues to open one PR for each dependency in each
  directory. Each update of a shared dependency then fails the gate. The Goose wave is the
  observed example: five failed PRs for one release.

The follow-up trigger for the two "rejected for now" options is: **the first hosted grouped PR
for a mixed dependency (for example `otel`) still needs a fix-up commit.**

#### Decision

**Option G.** `.github/dependabot.yml` adds this key to the `gomod` block only:

```yaml
    groups:
      go-shared:
        group-by: dependency-name
        patterns: ["*"]
```

The `npm`, `github-actions`, `docker` and `docker-compose` blocks do not change. There is no
`multi-ecosystem-groups` key. This change adds no gate script and no Make target.
`scripts/check-go-dependency-drift.sh` does not change: it continues to compare all `Require`
rows, direct and `// indirect`.

#### What this claims — and against whom

Stated in ADR-021's register:

- **Closed (predicted, not proven until COS 6):** an update of an all-direct shared external
  dependency arrives as one cross-directory PR that changes each module that declares it.
- **Adversary:** none. The claim applies to honest Dependabot runs only. It is not a security
  boundary and not an integrity boundary.
- **Not closed:** the 16 mixed dependencies, which include the `otel` family. Before the first
  hosted run, a PR was predicted to change only the directories that declare the dependency
  directly, and thus to fail `check-dep-drift` until a `go work sync` commit aligns the
  `// indirect` rows. The four mixed-dependency PRs of 2026-12-15 showed this (TKT-682): #658
  (`golang.org/x/net`), #660 (otelslog) and #661 (otelhttp) also changed the `// indirect` rows
  of the dependency in directories that do not declare it directly (for example `gateway`). #660
  and #661 passed `check-dep-drift` with one Dependabot commit. #658 and #659
  (`golang.org/x/crypto`) failed it: a companion module (`x/crypto`, `x/sys` or `x/text`) is
  declared in a directory that does not declare the updated dependency, and that directory kept
  the old companion version. These are observations of these four PRs only. Security updates are
  also outside `group-by: dependency-name`, which applies to version updates only.
- **Unproven:** hosted grouping is **UNPROVEN**. Two hosted Dependabot `gomod` runs used this
  configuration: run 49411773380 (2026-12-14, update job 1790688193) and run 49646796753
  (2026-12-15, update job 1793236942). #657 to #661 were opened during the second run; that this
  job opened them is an inference from timing and dependency names. The COS 6 procedure was
  inconclusive for the PRs of both runs: S-10 for #645, and TKT-682 for #657 to #661 (see
  "Hosted proof result" below). No document in this repository may say that grouping works
  before COS 6 is met.

#### Dependabot behaviour: documented, observed, unverified

Sources, read as raw Markdown on 2026-12-14:
[Dependabot options reference](https://docs.github.com/en/code-security/reference/supply-chain-security/dependabot-options-reference)
and
[Optimizing the creation of pull requests for Dependabot version updates](https://docs.github.com/en/code-security/tutorials/secure-your-dependencies/optimizing-pr-creation-version-updates).

**Documented:**

- `directories` lists the manifest directories, relative to the repository root.
- A `groups` identifier must start and end with a letter. It can contain letters, pipes,
  underscores and hyphens. `go-shared` is valid.
- Without `groups`, Dependabot opens one PR for each dependency that needs an update. A dependency
  that matches no group rule gets its own PR.
- `group-by: dependency-name` creates "a single pull request for each dependency update across
  all specified directories, rather than separate pull requests per directory". Its limits: all
  directories use the same package ecosystem; it applies to version updates only; "If
  directories have incompatible version constraints for a dependency, Dependabot will create
  separate pull requests".
- `patterns` and `exclude-patterns` accept `*` as a wildcard. A group without `update-types`
  includes all SemVer levels.
- Without `allow`, "All dependencies explicitly defined in a manifest are kept up to date by
  version updates". In `allow`, `dependency-type` accepts `direct` ("All explicitly defined
  dependencies"), `indirect` (supported for `gomod`) and `all` (for `gomod`, also the
  dependencies of direct dependencies). `production` and `development` are not supported for
  `gomod`.
- In `groups`, `dependency-type` accepts only `development` or `production`, and `gomod` is not
  in its list of supported package managers.
- `open-pull-requests-limit` defaults to 5 open version-update PRs. Security-update PRs have a
  separate, fixed limit of 10.

**Observed, not documented:**

- The sampled PR titles did not target the `// indirect`-only declarations. At `b889a629`,
  gateway declared no external dependency directly, and no Dependabot PR title (182 PRs on
  2026-12-14) names `/gateway`. No `otel` PR names `/services/payments`, where `otel` is
  `// indirect`. After `b889a629`, TKT-664 made `go.opentelemetry.io/otel/sdk` and
  `go.opentelemetry.io/otel/trace` direct in `gateway/go.mod` (see the TKT-664 amendment below).
  The root `go.opentelemetry.io/otel` stays `// indirect` in gateway.
- A PR title does not show each row that the PR changes. #608 targets `go.opentelemetry.io/otel`
  in `/services/access`. It also raised the `// indirect` `go.opentelemetry.io/otel/log` of access
  (`services/access/go.mod:51` at `b889a629`) to v1.48.0. The `gate-static` log of run
  49378363264 (head `e181a81c`) shows access at v1.48.0 and the other modules at v1.47.0 for that
  dependency. Thus Dependabot can change an `// indirect` row in the module that a PR targets.
- On ungrouped PRs, the queue distribution agrees with an `open-pull-requests-limit` that acts
  per directory: 22 `gomod` PRs are open with the default limit of 5, and access and catalog
  have exactly 5 each. This is an inference from the counts. The counts do not show how GitHub
  counts PRs against the limit.

**Unverified:**

- Whether Dependabot `gomod` reads or ignores `go.work`.
- Whether the merge of this configuration change starts a Dependabot run immediately.
- Whether Dependabot closes the older ungrouped PRs when the group appears.
- Whether one cross-directory grouped PR counts once against `open-pull-requests-limit`.
- Whether `allow` with `dependency-type: all` and name patterns updates `// indirect`-only
  declarations correctly.

**Observed after the first hosted grouped run (TKT-682, 2026-12-19):**

- A grouped PR can change the `// indirect` rows of a directory that does not declare the
  dependency directly. #658, #660 and #661 did, for example in `gateway`.
- A hosted grouped PR for an all-direct dependency passed `check-dep-drift`: #657
  (`github.com/getkin/kin-openapi` v0.154.0 in seven directories), `gate-static` job 152909217345
  of run 49647036611, head `8c865764`. The mixed-dependency PRs #660 and #661 also passed it with
  one Dependabot commit. This does not meet COS 6: check 1 has no source for #657 (see "Hosted
  proof result" below).

#### Local evidence limit

`make check` does not read `.github/dependabot.yml`, and no script in this repository reads it.
`scripts/check-go-dependency-drift.sh` reads only the `go.mod` `Require` rows. Thus the TKT-663
COS 3 check is the only local evidence for the configuration file:

- PyYAML loads the file, and `jsonschema` validates it (Draft 7) against the SchemaStore schema
  `https://www.schemastore.org/dependabot-2.0.json` (52,583 bytes, SHA-256
  `891027089ecaeaf235ba78fa6ec255542a49465e6cb71ffb92606a2d9edbc1ea` on 2026-12-14): 0 errors.
- A negative control (`group-by: bogus` in a scratch copy) fails with
  `'dependency-name' was expected`.
- The `gomod` `directories` set is equal to `GO_MODULES` in the `Makefile`, with a leading `/`
  (8 entries, no duplicates).
- The file bytes are equal to the base bytes plus the four lines above. The other four ecosystem
  blocks are byte-identical.

SchemaStore is a community schema. It is not the validator that GitHub runs. A valid result does
not prove hosted behaviour.

#### Open condition: hosted proof (COS 6)

A candidate PR meets COS 6 only when all of these read-only checks pass, in this order.
Checks 1 and 2 decide eligibility. Only an eligible PR, which is a confirmed Dependabot
version-update PR created after the configuration merge, can accept the decision or make it
fail.

1. **Origin is a version update.** A Dependabot version-update job opened the PR, not a
   security-update job. The repository's Dependabot "Recent update jobs" for `gomod` link the PR
   from a version-update entry, or the PR body or labels identify it as a version update. If the
   job type is not known, COS 6 stays open for this PR (no accept, no revert).
2. **Created after the configuration merge.** `gh pr view <N> --json createdAt,author,commits,files`
   shows `createdAt` later than the merge time of the TKT-663 PR and author `app/dependabot`. A
   PR created before that merge did not run under this configuration. COS 6 stays open for it
   (no accept, no revert), also when it shows a drift failure. Example: #629, whose drift is
   recorded under Evidence above.
3. **Same dependency in two or more manifests.** `gh pr diff <N>` shows the same all-direct
   dependency (kin-openapi, chi/v5, pgx/v5, nats.go, oapi-codegen/runtime or goose/v3) bumped to
   the same version in the `go.mod` of two or more module directories.
4. **The drift line is in the gate log of this PR, and `gate-static` passed.** From
   `gh pr checks <N>`, take the `gate-static` link. Then `gh run view --job <job-id> --log` shows
   `go dependency drift: none across 8 module(s)` for the PR head SHA (the run's `headSha`
   equals the PR's `headRefOid`; the job checks out a merge commit). Also, the `gate-static` job
   for that same head SHA has the conclusion `success`. The drift line alone is not sufficient:
   `check-ci-static` runs `check-all` (`Makefile:33` and `Makefile:40-41`), and `check-all` runs
   more stages after `check-dep-drift`.

There are three outcomes:

- **(a) Met.** All four checks pass, and every commit of the PR is by Dependabot. Then update
  the status line of this amendment.
- **(b) Decision fails.** An eligible PR (checks 1 and 2 pass) for an all-direct dependency
  needed a `go work sync` commit. The evidence is one of these: a `check-dep-drift` failure that
  names that dependency on the original Dependabot head SHA, or a later commit by another author
  whose diff only aligns that dependency's declarations and `go.sum` lines across the modules.
  Then revert the `groups` key and amend this ADR.
- **(c) Inconclusive; COS 6 stays open.** All other cases: a PR created before the configuration
  merge, a later commit by another author that is not such a sync repair, a missing or
  unreadable log, a setup failure or a cancellation before `check-dep-drift`, a `gate-static`
  failure in a later, unrelated stage after a clean drift line, an unknown job type, a security
  update, or a mixed-dependency PR (for example `otel`). A mixed-dependency PR
  that needs a sync commit is the residual stated above. It triggers the follow-up options, not
  a revert.

A hand-made update (TKT-668 or another) and a PR with a pushed fix-up commit never meet COS 6.
The follow-up ticket for COS 6 uses this procedure, with the same eligibility rule for
acceptance and for revert.

#### Hosted proof result (TKT-682, 2026-12-19)

The procedure above ran read-only on the five `gomod` PRs that Dependabot opened on 2026-12-15
between 21:04:28Z and 21:05:22Z. That run 49646796753 (update job 1793236942) opened them is an
inference from the timing and the dependency names: no named source links a PR to the job. The TKT-663 configuration merged at 2026-12-14T22:43:40Z
(#637, `a075da8c`). Each PR has one commit, by Dependabot.

| PR | Dependency | Class | Head | Check 1 | Check 2 | Check 3 | Check 4 (`gate-static`) | Outcome |
|---|---|---|---|---|---|---|---|---|
| #657 | kin-openapi v0.154.0, 7 directories | all-direct | `8c865764` | unknown | pass | pass | pass: run 49647036611, job 152909217345, drift `none`, `success` | (c) |
| #658 | `golang.org/x/net` v0.65.0 | mixed | `451a6ea5` | unknown | pass | fail | fail: run 49647097064, job 152909440560 | (c) |
| #659 | `golang.org/x/crypto` v0.61.0 | mixed | `be69a235` | unknown | pass | fail | fail: run 49647128574, job 152909548027 | (c) |
| #660 | otelslog v0.21.1 | mixed | `c3933ba6` | unknown | pass | fail | pass: run 49647176728, job 152909710191, drift `none`, `success` | (c) |
| #661 | otelhttp v0.73.0 | mixed | `48850f67` | unknown | pass | fail | pass: run 49647213591, job 152909839670, drift `none`, `success` | (c) |

Check 1 for each PR: the labels are `dependencies` and `go`, and the PR body does not give the
job type. The Dependabot "Recent update jobs" list was not inspected. Thus no source that check 1
names gives the job type, and each PR has outcome (c). Supporting evidence, which cannot pass
check 1: the log of run 49646796753 has the job definition `"command":"version"`,
`"security-updates-only":false` and `"security-advisories":[]`. It logs `Creating a pull request
for 'go-shared/github.com/getkin/kin-openapi'` at 21:04:20 and the `create_pull_request` call at
21:04:26, two seconds before #657 `createdAt` (21:04:28Z), without a PR number. On 2026-12-19
the repository API field `security_and_analysis.dependabot_security_updates.status` read
`disabled`.

Causes of the failures:

- **#659 `gate-static`.** Drift on `golang.org/x/sys` and `golang.org/x/text`: gateway, payments
  and shared/go stayed at v0.50.0 and v0.44.0, the other five modules went to v0.51.0 and
  v0.45.0. `x/crypto` v0.61.0 requires the new companions, and the PR changed only the five
  directories that declare `x/crypto`.
- **#658 `gate-static`.** Drift on `x/crypto`, `x/sys` and `x/text`, with smoke alone at the old
  versions. `x/net` v0.65.0 requires the new companions, and `smoke/go.mod` declares them but not
  `x/net`.
- **`gate-selftest` on #658 and #659.** The self-test baseline is the checked-out merge commit,
  which had the drift and lag above. Its two clean-baseline controls, the drift control after
  the lag seed and case 8g failed. Each seeded case still failed as expected. The self-test has
  no defect.
- **#658 smoke parts and `tree=changed-during-run`.** Reproduced at merge commit `f9b472ab` in
  two fresh clones: `make build-gate-linux` (smoke path) and `make generate` (static path) each
  add the `golang.org/x/net` v0.64.0 and `golang.org/x/term` v0.49.0 `go.mod` checksums to
  `go.work.sum`. The smoke tests passed; the tree change failed the parts.
- **#660 `govulncheck (services/inventory)`.** Job 152913747419 could not download
  `golang.org/x/vuln@v1.10.0`: `sum.golang.org` returned a stream error (`INTERNAL_ERROR`). The
  scanner did not run. This is not an advisory finding.

The follow-up trigger above is met: #658 is the first hosted grouped PR for a mixed dependency
that needs a fix-up commit.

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
- **Dependabot now generates gate failures, by design.** `.github/dependabot.yml` first ran
  `gomod` weekly over all eight module directories without a `groups:` key. Dependabot then opened
  one PR for each dependency in each directory. A bump to a dependency that a sibling also
  declares fails `check-dep-drift` until the sibling is raised too. The fix on such a PR is a
  follow-up `go work sync` commit, and the checker's failure message says so. Grouping was left
  out of the original change, to be decided against real friction. That friction occurred, and
  the "Amendment (TKT-663, 2026-12-14)" section above adds the `go-shared` cross-directory
  group. Mixed dependencies (direct in some modules, `// indirect` in others) can still need a
  fix-up commit ("Hosted proof result", TKT-682, above). Grouping decided, hosted proof pending:
  hosted grouping is not proven until COS 6 of that amendment is met.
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
