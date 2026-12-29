#!/usr/bin/env bash
# Gate self-test: prove `make check` fails on seeded errors.
# Each seed runs in a disposable git worktree of HEAD (the developer's tree
# is never touched); cleanup is trap-based so interruption can't leave state.
# Each seed targets its own gate stage; `make check` aggregates all stages,
# so any stage failing fails the gate.
set -euo pipefail

ROOT="$(git rev-parse --show-toplevel)"
WORK="$(mktemp -d)"
cleanup() {
  git -C "$ROOT" worktree remove --force "$WORK/tree" >/dev/null 2>&1 || true
  rm -rf "$WORK"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

git -C "$ROOT" worktree add --detach "$WORK/tree" HEAD >/dev/null
cd "$WORK/tree"
# Real install (NOT a symlink to the main tree — pnpm running in the worktree
# would rewire the main tree's links); pnpm's shared store keeps this fast.
pnpm install --prefer-offline >/dev/null

fail_count=0
expect_fail() {
  local name="$1" target="$2"
  echo "=== selftest: $name (expect: make $target fails) ==="
  if make "$target" >/dev/null 2>&1; then
    echo "FAIL: make $target PASSED despite seeded error ($name)"
    fail_count=$((fail_count + 1))
  else
    echo "ok: make $target failed as expected"
  fi
  git checkout -- . && git clean -fdq --exclude=node_modules --exclude=bin
}

# Positive control for a stage whose seed mutates an existing file rather than
# adding one: a checker that always fails would satisfy its own expect_fail.
expect_pass() {
  local name="$1" target="$2"
  echo "=== selftest: $name (expect: make $target passes) ==="
  if make "$target" >/dev/null 2>&1; then
    echo "ok: make $target passed on the clean baseline"
  else
    echo "FAIL: make $target FAILED on the clean baseline ($name)"
    fail_count=$((fail_count + 1))
  fi
  git checkout -- . && git clean -fdq --exclude=node_modules --exclude=bin
}

expect_refusal() {
  local name="$1" expected="$2" output status=0
  shift 2
  echo "=== selftest: $name (expect: checker refuses with status 2) ==="
  output=$("$@" 2>&1) || status=$?
  if [ "$status" -ne 2 ]; then
    echo "FAIL: checker returned status $status, want 2 ($name)"
    printf '%s\n' "$output" | sed 's/^/  /'
    fail_count=$((fail_count + 1))
  elif ! printf '%s\n' "$output" | grep -Fq "$expected"; then
    echo "FAIL: checker did not report $expected ($name)"
    printf '%s\n' "$output" | sed 's/^/  /'
    fail_count=$((fail_count + 1))
  else
    echo "ok: checker refused $name"
  fi
}

# The port range deliberately has 40 stable slots. The project identity must
# remain distinct when two checkout paths land in the same slot, or one run's
# cleanup can remove the other run's containers and volumes.
./scripts/stack-env-selftest.sh

# 1. Go lint violation (govet printf)
cat > shared/httpx/seeded.go <<'EOF'
package httpx

import "fmt"

func seeded() string { return fmt.Sprintf("%d", "not-a-number") }
EOF
expect_fail "go lint" lint-go

# 2. Failing Go test
cat > shared/httpx/seeded_test.go <<'EOF'
package httpx

import "testing"

func TestSeededFailure(t *testing.T) { t.Fatal("seeded failure") }
EOF
expect_fail "go test" test-go

# 3. Go compile error (build stage — proves build-go fails before smoke
#    can ever package a broken binary.)
cat > shared/httpx/seeded.go <<'EOF'
package httpx

var seededBroken int = "not-a-number"
EOF
expect_fail "go build" build-go

# 4. TS lint violation (oxlint no-debugger)
cat > web/scanner/src/seeded.ts <<'EOF'
export function seeded(): void {
  debugger
}
EOF
expect_fail "ts lint" lint-ts

# 5. Failing vitest test
cat > web/scanner/src/seeded.test.ts <<'EOF'
import { expect, it } from 'vitest'
it('seeded failure', () => { expect(1).toBe(2) })
EOF
expect_fail "ts test" test-ts

# 6. TS type error (tsc, build stage)
cat > web/scanner/src/seeded.ts <<'EOF'
export const seeded: number = 'not a number'
EOF
expect_fail "ts build" build-ts

# 7. The import rule between the Go components (.golangci.yml, depguard; ADR-093).
#    This file compiles, so only that rule can refuse it.
cat > smoke/seeded.go <<'EOF'
package smoke

import _ "ticketing/shared/httpx"
EOF
expect_fail "go lint (smoke imports the code that it tests)" lint-go

# 9. A credential compose.yaml refuses to start without, that env-bootstrap.sh
#    never generates (TKT-227). TKT-244 shipped exactly this: `make up` died on
#    interpolation while `make check` stayed green, because the smoke path takes
#    its environment from scripts/stack-env.sh instead. The positive control is
#    not optional here — this seed mutates an existing file, so a checker that
#    always failed would satisfy its own expect_fail.
expect_pass "required stack env (clean baseline)" check-required-env
sed -i 's/ INVENTORY_STAFF_WRITE_TOKEN//' scripts/env-bootstrap.sh
expect_fail "required stack env (compose requires a variable nothing generates)" check-required-env

# 9b. Present-but-EMPTY is not generated. `${VAR:?}` rejects an
#     empty value exactly as it rejects an unset one, so a checker comparing only
#     NAMES passes here while `make up` still dies. Deleting a name (9 above)
#     cannot expose that, which is why this is its own seed.
printf '\nenv_set INVENTORY_STAFF_WRITE_TOKEN ""\n' >> scripts/env-bootstrap.sh
expect_fail "required stack env (a required credential generated empty)" check-required-env

# 9c. The OTHER required form. Compose supports `${VAR?msg}`
#     as well as `${VAR:?msg}`; a requirement written that way leaves the existing
#     matches intact, so MIN_REQUIRED stays satisfied and an ungenerated credential
#     escapes. Seeded as a NEW requirement rather than by rewriting an existing
#     one, so the floor cannot be what catches it.
sed -i 's|^\( *\)INVENTORY_STAFF_WRITE_TOKEN: \${INVENTORY_STAFF_WRITE_TOKEN:?|\1SELFTEST_UNGENERATED: ${SELFTEST_UNGENERATED?seeded by gate-selftest}\n\1INVENTORY_STAFF_WRITE_TOKEN: ${INVENTORY_STAFF_WRITE_TOKEN:?|' compose.yaml
expect_fail "required stack env (alternate \${VAR?} requirement form)" check-required-env

# 9d. The OPPOSITE failure, and the one a gate is least forgiven for: refusing a
#     VALID stack. Compose ignores a placeholder inside a YAML comment and treats
#     `$${VAR:?}` as a literal — both confirmed against `docker compose config`
#     with the variables unset. A checker that counted either would invent a
#     missing credential and fail the gate on a config that starts perfectly well.
#     This is an expect_PASS: the seed must change nothing.
sed -i '1i # a commented placeholder: ${SELFTEST_COMMENTED:?never a requirement}' compose.yaml
sed -i 's|^\( *\)INVENTORY_STAFF_WRITE_TOKEN: \${INVENTORY_STAFF_WRITE_TOKEN:?|\1SELFTEST_LITERAL: "$${SELFTEST_ESCAPED:?never a requirement}"\n\1INVENTORY_STAFF_WRITE_TOKEN: ${INVENTORY_STAFF_WRITE_TOKEN:?|' compose.yaml
expect_pass "required stack env (comments and \$\$-escapes are not requirements)" check-required-env

# 10. A repeated ADR number makes every bare reference to that number ambiguous.
#     Copy an existing ADR onto a number already taken to create the collision.
#     Positive control first: this stage reads a directory rather than a seeded
#     file, so a checker that always failed would satisfy its own expect_fail.
expect_pass "ADR numbers (clean baseline)" check-adr-numbers
cp docs/adr/ADR-064-presale-unlock-codes.md docs/adr/ADR-055-presale-unlock-codes.md
expect_fail "ADR numbers (two ADRs claim 055)" check-adr-numbers

# 10b. An ADR whose name carries no three-digit number is unreferenceable, and it
#      cannot collide, so the duplicate seed above cannot expose it. Its own seed.
cp docs/adr/ADR-064-presale-unlock-codes.md docs/adr/ADR-64-presale-unlock-codes.md
expect_fail "ADR numbers (an ADR with no three-digit number)" check-adr-numbers

# 11. A broken documentation cross-reference. ADR-062 linked to a filename ADR-010
#     never had, so the inherited locking decision was unreachable; no gate stage
#     resolved a link target, so it survived indefinitely. The seed reproduces that
#     exact shape — a real ADR citing a nonexistent sibling.
expect_pass "markdown links (clean baseline)" check-markdown-links
sed -i 's|ADR-010-postgres-claim-transaction.md)|ADR-010-nonexistent-file.md)|' \
  docs/adr/ADR-062-refund-reversal-reconciliation.md
expect_fail "markdown links (an ADR cites a file that does not exist)" check-markdown-links

# 11b. The angle-bracket spelling, which the review document uses for paths that
#      contain brackets. It is matched by a separate branch of the extractor, so
#      the plain-link seed above cannot show it works.
printf '\nA broken angle link [x](<docs/adr/ADR-000-nonexistent [id].md>)\n' >> docs/README.md
expect_fail "markdown links (broken angle-bracket target)" check-markdown-links

# 11c. The OPPOSITE failure, and the one a gate is least forgiven for: refusing
#      valid documentation. An external URL must never be fetched or resolved as a
#      path, and a pure anchor has no path at all. A checker that treated either as
#      a file would fail the gate on correct prose. expect_PASS: nothing changes.
printf '\nAn external [x](https://example.invalid/nope) and an anchor [y](#context).\n' >> docs/README.md
expect_pass "markdown links (external URLs and anchors are not paths)" check-markdown-links

# 12. The workflow guard. scripts/check-workflows.test.mjs has one case for each
#     rule, and the target runs it. These seeds prove only that the target fails
#     when a real file is wrong and when a test is.
expect_pass "workflows (clean baseline)" check-workflows
sed -i 's/^    if: always()$/    if: success()/' .github/workflows/check.yaml
expect_fail "workflows (the required check can be skipped)" check-workflows
sed -i "s/job.if !== 'always()'/false/" scripts/check-workflows.mjs
expect_fail "workflows (a rule of the guard is lost)" check-workflows

# 12b. The allowlist checker itself, on the real files: a pnpm mirror that is not
#      the allowlist's. The seed adds a GHSA that no reviewed entry names, so it
#      makes drift whatever the mirror holds today, empty or not.
expect_pass "scan allowlist (clean baseline)" check-scan-allowlist
python3 - <<'SEED'
p = 'pnpm-workspace.yaml'
s = open(p).read()
before = s
extra = '    - GHSA-2222-2222-2222\n'
if '  ignoreGhsas: []\n' in s:
    s = s.replace('  ignoreGhsas: []\n', '  ignoreGhsas:\n' + extra, 1)
else:
    assert '  ignoreGhsas:\n' in s, 'the mirror is not in the block form that sync writes'
    s = s.replace('  ignoreGhsas:\n', '  ignoreGhsas:\n' + extra, 1)
assert s != before, 'the seed did not apply; update it to the current file'
open(p, 'w').write(s)
SEED
expect_fail "scan allowlist (pnpm mirror drift)" check-scan-allowlist

# 13. The verdict of the parallel gate parts (ADR-086): gate-parts-verdict.sh reads
#     what GitHub ran. It is not a make target, so these seeds call it directly.
# needs_json JOB=RESULT ...: every part `success`, then each JOB=RESULT applied;
# RESULT `-` removes JOB. A job that is not a part is added.
needs_json() {
  python3 - "$@" <<'NEEDS'
import json
import sys

needs = {job: {"result": "success"} for job in (
    "gate-static", "gate-smoke-services-inventory", "gate-smoke-services-rest",
    "gate-smoke-e2e", "gate-smoke-e2e-slow")}
for change in sys.argv[1:]:
    job, result = change.split("=", 1)
    if result == "-":
        del needs[job]
    else:
        needs[job] = {"result": result}
print(json.dumps(needs))
NEEDS
}
expect_verdict() {
  local name="$1" want="$2" needs="$3" status=0
  echo "=== selftest: gate parts verdict ($name) (expect: $want) ==="
  ./scripts/gate-parts-verdict.sh "$needs" >/dev/null 2>&1 || status=$?
  if { [ "$want" = pass ] && [ "$status" -eq 0 ]; } || { [ "$want" = fail ] && [ "$status" -ne 0 ]; }; then
    echo "ok: gate parts verdict ($name) exited $status"
  else
    echo "FAIL: gate parts verdict ($name) exited $status, want $want"
    fail_count=$((fail_count + 1))
  fi
}
expect_verdict "every part succeeded" pass "$(needs_json)"
expect_verdict "a part failed" fail "$(needs_json gate-smoke-e2e=failure)"
expect_verdict "a part skipped" fail "$(needs_json gate-static=skipped)"
expect_verdict "a part cancelled" fail "$(needs_json gate-smoke-e2e-slow=cancelled)"
expect_verdict "a part missing" fail "$(needs_json gate-smoke-services-rest=-)"
expect_verdict "a job that is not a part" fail "$(needs_json gate-selftest=success)"
expect_verdict "no needs" fail '{}'
# The verdict reads its part list from smoke.sh: a new part with no result fails.
sed -i 's/^SMOKE_ALL_PARTS="services-inventory services-rest e2e e2e-slow"$/SMOKE_ALL_PARTS="services-inventory services-rest e2e e2e-slow e2e-extra"/' scripts/smoke.sh
expect_verdict "a smoke part with no result" fail "$(needs_json)"
git checkout -- scripts/smoke.sh

# 14. Every tracked generated API output must have a registry entry. Otherwise
#     deleting an entry stops regeneration and leaves the stale tracked file
#     outside the drift comparison.
expect_pass "generated API registry (clean baseline)" check-generate
python3 - <<'SEED'
p = 'scripts/generate-api.sh'
s = open(p).read()
needle = '  "typescript|services/access/api/openapi.yaml|web/scanner/src/access-api-types.gen.ts|"\n'
if s.count(needle) != 1:
    raise SystemExit('expected one scanner generator registry entry')
open(p, 'w').write(s.replace(needle, '', 1))
SEED
expect_fail "generated API registry (tracked output entry deleted)" check-generate

# 14b. Generated drift must be measured against HEAD, not the index. A contributor
#     can stage a contract and its regenerated clients before running the gate;
#     comparing only worktree to index calls that clean even though the generated
#     files are still absent from HEAD.
expect_pass "generated API drift (clean baseline)" check-generate
python3 - <<'SEED'
p = 'services/catalog/api/openapi.yaml'
s = open(p).read()
s = s.replace('    PublicChannelList:\n',
              '    SelftestGeneratedShape:\n'
              '      type: object\n'
              '      properties:\n'
              '        marker: { type: string }\n'
              '    PublicChannelList:\n', 1)
open(p, 'w').write(s)
SEED
make generate >/dev/null
git add services/catalog/api/openapi.yaml $(./scripts/generate-api.sh outputs)
expect_fail "generated API drift (staged contract and outputs)" check-generate

if [ "$fail_count" -gt 0 ]; then
  echo "gate-selftest: $fail_count seeded error(s) were NOT caught"
  exit 1
fi
echo "gate-selftest: all seeded errors caught"
