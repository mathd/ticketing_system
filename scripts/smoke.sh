#!/usr/bin/env bash
# Smoke stage lifecycle: isolated compose project (own name + shifted ports),
# trap-based teardown, logs dumped on startup failure.
# Default: host-built artifacts via compose.smoke.yaml (fast path; binaries
# from `make build-gate-linux`, web application dist directories from `make build-ts`).
# SMOKE_HERMETIC=1: in-Docker builds plus the shared smoke cadence, used by
# the hermetic-smoke workflow and available locally.
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"

# ---- Parts (ADR-086) ----
# The stage has four parts. SMOKE_PARTS selects them; the default `all` runs every
# part on ONE stack, which is what the local `make check` does. CI runs each part in
# its own job, on its own stack, so the parts run at the same time (check.yaml).
#   services-inventory  inventory's DB-backed service tests
#   services-rest       the DB-backed service tests of commerce, access, catalog and
#                       payments, and the payments_store_smoke journal checks
#   e2e                 the smoke/ module, without the tests in SMOKE_SLOW_TESTS, then
#                       the post-suite integrity checks (journal, lifecycle trail,
#                       pin reconciliation)
#   e2e-slow            only the tests in SMOKE_SLOW_TESTS
# Both e2e parts provision the stack credentials first.
# `none` starts no stack: CI's static job runs `make check-all` with it.
#
# SMOKE_ALL_PARTS is the one list. scripts/check-check-workflow-trigger.sh reads it
# and refuses a check.yaml that does not run every part in a job of its own.
SMOKE_ALL_PARTS="services-inventory services-rest e2e e2e-slow"
# The slow tests: they wait on Grafana evaluation intervals, Prometheus rate()
# windows or a timed load window, and must not share a stack with other traffic.
# They are a filter on test NAMES, so the two e2e parts are exact complements:
# `-run R` and `-skip R` with one R select disjoint sets whose union is every test.
# A name here that matches no test would make e2e-slow run nothing and pass, so the
# part refuses to pass unless each name below reports `--- PASS`.
SMOKE_SLOW_TESTS=(
  TestCheckoutAlertFiresAndResolves
  TestCheckoutDashboardProvisionedAndLive
  TestOnsaleLoadProof
  TestNATSServiceCannotWidenItsOwnPluralDurable
)
SMOKE_SLOW_PATTERN="^($(IFS='|'; echo "${SMOKE_SLOW_TESTS[*]}"))\$"

case "${SMOKE_PARTS:=all}" in
  all) SMOKE_PARTS=$SMOKE_ALL_PARTS ;;
  none) echo "smoke: SMOKE_PARTS=none, no stack started"; exit 0 ;;
esac
for part in $SMOKE_PARTS; do
  case " $SMOKE_ALL_PARTS " in
    *" $part "*) ;;
    *) echo "smoke: unknown part '$part' in SMOKE_PARTS; the parts are: $SMOKE_ALL_PARTS, all, none" >&2; exit 2 ;;
  esac
done
smoke_part() { case " $SMOKE_PARTS " in *" $1 "*) return 0 ;; *) return 1 ;; esac; }
echo "smoke: parts: $SMOKE_PARTS"

# Project name, ports and runtime credentials, isolated per checkout.
# Shared with scripts/browser.sh so the two stacks cannot pick the same ports —
# the browser gate's first, per-ticket copy of these lines hardcoded 18099,
# which is this stack's own gateway port at slot 19 (TKT-228). The reasoning
# behind each half of the isolation lives in that file.
. "$ROOT/scripts/stack-env.sh" smoke

# The load-proof override (pg_stat_statements preload, TKT-82) applies to every
# smoke stack — hermetic or fast path — so the gate's on-sale profile can always
# report the claim_history INSERT overhead.
# compose.direct-ports.yaml republishes what compose.yaml stopped publishing
# because this suite drives the staff and internal surfaces directly,
# and connects to PostgreSQL, NATS and Prometheus from the host.
COMPOSE_FILES=(-f "$ROOT/compose.yaml" -f "$ROOT/compose.direct-ports.yaml" -f "$ROOT/compose.onsale-load.yaml" -f "$ROOT/compose.smoke-cadence.yaml")
if [ "${SMOKE_HERMETIC:-0}" != "1" ]; then
  for b in catalog inventory commerce payments access gateway; do
    [ -x "$ROOT/bin/gate/$b" ] || { echo "smoke: missing bin/gate/$b — run 'make smoke' (or 'make build-gate-linux')" >&2; exit 1; }
  done
  [ -f "$ROOT/web/scanner/dist/index.html" ] || { echo "smoke: missing web/scanner/dist — run 'make build-ts'" >&2; exit 1; }
  [ -f "$ROOT/web/storefront/dist/server/entry.mjs" ] || { echo "smoke: missing web/storefront/dist — run 'make build-ts'" >&2; exit 1; }
  [ -f "$ROOT/web/backoffice/dist/server/entry.mjs" ] || { echo "smoke: missing web/backoffice/dist — run 'make build-ts'" >&2; exit 1; }
  COMPOSE_FILES+=(-f "$ROOT/compose.smoke.yaml")
fi

compose() { docker compose -p "$PROJECT" "${COMPOSE_FILES[@]}" "$@"; }
# The recovery-held PostgreSQL for the Access suite (TKT-557). It is owned by
# this run's exact label and captured id; see the helper for the rules.
. "$ROOT/scripts/smoke-recovery.sh"
# The captured recovery container goes first (its logs are kept on a failure),
# then any container a hard-killed earlier run of THIS checkout left with the
# exact label, then the stack. EXIT also runs on INT and TERM (the traps below
# exit), so every path removes the container and its anonymous volume.
cleanup() {
  local status=$?
  recovery_remove_owned "$status"
  recovery_preclean || true
  compose down -v --remove-orphans >/dev/null 2>&1 || true
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

# Pre-clean, between the trap install and `up`: a hard-killed previous run
# (SIGKILL, crashed daemon, killed CI runner) never fires the trap and leaves
# its volumes behind; `compose up` would then reuse the already-migrated
# same-revision pgdata and the gate would "prove" the clean-clone bootstrap
# against schema an earlier run applied — silently voiding
# TestMigrationsAppliedOutOfBand (ADR-022). The full `down` matters, not just
# volume removal: the kill also leaves the one-shot migrate jobs as Exited-0
# containers that a plain `up` would reuse, so a volume-only pre-clean would
# recreate pgdata that nothing migrates. Scoped to this worktree's project
# name, so a sibling's running stack is untouched (TKT-70).
cleanup

if ! compose up -d --build --wait; then
  echo "--- compose up failed; recent logs: ---"
  compose logs --tail 50
  exit 1
fi

# ---- Part services-rest (commerce, access, catalog; payments is further down) ----
# The part blocks are not indented, so that their history stays readable.
if smoke_part services-rest; then
cd "$ROOT/services/commerce"
# The commerce store tests claim and retire completion_outbox rows directly, and the
# live commerce service runs an outbox drainer that polls the same table. Pointed at
# the service's own database they would race it: the drainer can claim and retire a row
# a test just seeded, so the test either fails intermittently or "passes" having proved
# nothing. Give them their own database — they exercise store functions directly and
# need no running service. Migrations run inside the tests (see storeSmokeDB).
# Separate -c flags: psql wraps a multi-statement -c in a transaction, and DROP/CREATE
# DATABASE cannot run inside one.
docker exec "$(compose ps -q postgres)" psql -U postgres -v ON_ERROR_STOP=1 \
  -c "DROP DATABASE IF EXISTS commerce_store_smoke" \
  -c "CREATE DATABASE commerce_store_smoke OWNER commerce" >/dev/null
# A SECOND database, for ./internal/mailer (TKT-226). The reason payments needed one for
# ./internal/api applies here and is now load-bearing rather than theoretical:
# `go test ./internal/...` runs packages CONCURRENTLY, and ./internal/mailer is the second
# package that calls store.Migrate. Two goose runs against one database race, and the
# loser dies on "column ... already exists" mid-migration. Sharing would also let the
# mailer's drainer — which claims the whole claimable set, not rows it seeded — retire
# mail_outbox rows a store test just enqueued.
docker exec "$(compose ps -q postgres)" psql -U postgres -v ON_ERROR_STOP=1 \
  -c "DROP DATABASE IF EXISTS commerce_mailer_smoke" \
  -c "CREATE DATABASE commerce_mailer_smoke OWNER commerce" >/dev/null
# A THIRD database, for ./internal/bulkrefund (TKT-198). The block above fixed the mailer
# and did NOT generalize: ./internal/bulkrefund (TKT-159) was already the third package
# calling store.Migrate and kept sharing commerce_store_smoke, so the two raced on every
# gate run — a different ~30-test subset failing each time on "relation ... already
# exists", which reads as flakiness rather than as one cause. The package-local sync.Once
# in each helper serializes nothing: these are separate, concurrent test binaries.
# TestCommerceSmokeDatabasesAreIsolated now fails if a fourth package starts sharing.
docker exec "$(compose ps -q postgres)" psql -U postgres -v ON_ERROR_STOP=1 \
  -c "DROP DATABASE IF EXISTS commerce_bulkrefund_smoke" \
  -c "CREATE DATABASE commerce_bulkrefund_smoke OWNER commerce" >/dev/null
# A FOURTH database, for ./internal/api (TKT-167). Commerce's first DB-backed test under
# internal/api — the exchange-resume suite, which needs a handler AND a database at once.
# The rule the three blocks above learned the hard way applies unchanged: `go test
# ./internal/...` runs packages concurrently, so a fourth store.Migrate caller sharing
# commerce_store_smoke races the others' migrations. It also shares no TABLE state: the
# resume tests settle exchanges, and ./internal/store has a test that counts
# `completion_outbox` rows for subject `order.exchanged` across the whole table — sharing
# a database made that count 6 instead of 1, which reads as a product defect in the
# outbox's deterministic id rather than as two suites in one schema.
docker exec "$(compose ps -q postgres)" psql -U postgres -v ON_ERROR_STOP=1 \
  -c "DROP DATABASE IF EXISTS commerce_api_smoke" \
  -c "CREATE DATABASE commerce_api_smoke OWNER commerce" >/dev/null
# A FIFTH, for ./internal/refundoutcome (TKT-525): the operator-outcome coordinator drives
# the store, the refund service, the reversal reconciler and the bulk runner together, so it
# migrates its own database by the same rule as the four above. Its cross-service tests also
# reach this stack's REAL payments service, through COMMERCE_REFUNDOUTCOME_PAYMENTS_URL and
# _TOKEN below (TestCommerceSmokeReachesRealPayments fails when they are missing).
docker exec "$(compose ps -q postgres)" psql -U postgres -v ON_ERROR_STOP=1 \
  -c "DROP DATABASE IF EXISTS commerce_refundoutcome_smoke" \
  -c "CREATE DATABASE commerce_refundoutcome_smoke OWNER commerce" >/dev/null
# A SIXTH, for ./internal/exchangeabandon (TKT-498, D21): the settled-exchange abandonment
# drives the store and its own stubbed Access, payments and inventory, and migrates its own
# database by the same rule as the five above.
docker exec "$(compose ps -q postgres)" psql -U postgres -v ON_ERROR_STOP=1 \
  -c "DROP DATABASE IF EXISTS commerce_exchangeabandon_smoke" \
  -c "CREATE DATABASE commerce_exchangeabandon_smoke OWNER commerce" >/dev/null
# No -run filter: every smoke test in this package is part of the gate. An allowlist
# means a newly added test silently never runs and the gate still passes green — which
# is exactly what happened to this file's first six tests.
# ./internal/... rather than ./internal/store, for the same reason inventory uses it
# (TKT-80): a DB-backed test added under ./internal/api would otherwise silently never
# run while the gate stayed green — the allowlist defect this file already records three
# times. Nothing lives there for commerce yet; the widening closes the hole before it is
# dug (TKT-156).
COMMERCE_TEST_DATABASE_URL="postgres://commerce:${COMMERCE_DB_PASSWORD}@localhost:${POSTGRES_PORT}/commerce_store_smoke" \
COMMERCE_BULKREFUND_TEST_DATABASE_URL="postgres://commerce:${COMMERCE_DB_PASSWORD}@localhost:${POSTGRES_PORT}/commerce_bulkrefund_smoke" \
COMMERCE_MAILER_TEST_DATABASE_URL="postgres://commerce:${COMMERCE_DB_PASSWORD}@localhost:${POSTGRES_PORT}/commerce_mailer_smoke" \
COMMERCE_MIGRATION_TEST_DATABASE_URL="postgres://postgres:${POSTGRES_PASSWORD}@localhost:${POSTGRES_PORT}/postgres" \
COMMERCE_API_TEST_DATABASE_URL="postgres://commerce:${COMMERCE_DB_PASSWORD}@localhost:${POSTGRES_PORT}/commerce_api_smoke" \
COMMERCE_REFUNDOUTCOME_TEST_DATABASE_URL="postgres://commerce:${COMMERCE_DB_PASSWORD}@localhost:${POSTGRES_PORT}/commerce_refundoutcome_smoke" \
COMMERCE_REFUNDOUTCOME_PAYMENTS_URL="http://localhost:${PAYMENTS_PORT}" \
COMMERCE_REFUNDOUTCOME_PAYMENTS_TOKEN="$SMOKE_PAYMENTS_INTERNAL_TOKEN" \
COMMERCE_EXCHANGEABANDON_TEST_DATABASE_URL="postgres://commerce:${COMMERCE_DB_PASSWORD}@localhost:${POSTGRES_PORT}/commerce_exchangeabandon_smoke" \
go test -tags smoke -count=1 ./internal/...

cd "$ROOT/services/access"
# No -run filter, for the same reason as commerce and catalog above: an allowlist
# means a newly added test silently never runs while the gate still passes green.
# This block carried one until TKT-67, and it was the last one left — lines 48
# and 59 above had already recorded the defect twice.
#
# ./internal/... rather than ./internal/store (TKT-162). The narrower path was the
# SAME defect wearing a different shape: an allowlist by package instead of by
# test name. services/access/internal/api has carried smoke tests since TKT-105
# and not one of them has ever run here — three were failing on main when this was
# found, invisibly, because the gate never executed the package. TKT-162 added
# more api-tier tests, which would have been dark on arrival.
#
# ACCESS_RECOVERY_TEST_DATABASE_URL (TKT-557, ADR-085 §8 ticket 0, D28): the
# availability ledger admits connect-time SQLSTATE 57P03 as a pre-decision 503,
# and ADR-085 requires a real database for that ledger. A failed start fails
# the run here; the tests refuse to skip or to fall back to a simulation. Only
# this suite gets the URL, and the container is removed as soon as it is done.
recovery_start
ACCESS_MIGRATION_TEST_DATABASE_URL="postgres://postgres:${POSTGRES_PASSWORD}@localhost:${POSTGRES_PORT}/postgres" \
ACCESS_RECOVERY_TEST_DATABASE_URL="$RECOVERY_DSN" \
go test -tags smoke -count=1 ./internal/...
recovery_remove_owned 0

cd "$ROOT/services/catalog"
# No -run filter, for the same reason as commerce above: an allowlist means a newly
# added test silently never runs while the gate still passes green. This block used to
# carry one, and it had already stranded two tests that never ran once merged —
# TestDirectArchiveRacingFestivalPublishCannotDesync and
# TestGetPublishedFestivalOrdersDaysAcrossEventsChronologically (TKT-53's scoped-read test).
#
# ./internal/... rather than ./internal/store, closing the hole BEFORE it is dug.
# Access carried the narrow path while its ./internal/api tests accumulated, and
# three of them were failing on main for weeks because the gate never executed the
# package (TKT-162). A package allowlist is the same defect as a test-name
# allowlist, and it is invisible in exactly the same way: the gate stays green
# because it never looked.
#
# What this costs today, stated because "it changes nothing" was the first and
# wrong version of this comment: catalog has NO smoke-tagged tests outside
# ./internal/store, so the widening adds no coverage now and re-runs
# ./internal/api's and ./internal/events' ordinary tests inside the smoke stage —
# about 12 seconds. That is the price of not having to remember this the day
# someone adds services/catalog/internal/api/*_smoke_test.go, which is the day it
# would otherwise silently not run.
CATALOG_MIGRATION_TEST_DATABASE_URL="postgres://postgres:${POSTGRES_PASSWORD}@localhost:${POSTGRES_PORT}/postgres" \
go test -tags smoke -count=1 ./internal/...
fi # part services-rest (commerce, access, catalog)

# ---- Part services-inventory ----
if smoke_part services-inventory; then
cd "$ROOT/services/inventory"
# No -run filter, for the same reason as commerce, catalog and access above: an allowlist
# means a newly added test silently never runs while the gate still passes green. This
# block was the last one carrying one (TKT-77 removed it).
# ./internal/... (not just ./internal/store): the seat-hold handler's DB-backed smoke
# tests live in ./internal/api (TKT-80), and scoping to ./internal/store would silently
# skip them — the exact allowlist defect the notes above warn about.
# ./cmd/inventory: the check-claim-history-sequence (TKT-295) and reprocess-quarantine (TKT-326)
# command smoke tests drive the production command registry against a real schema.
INVENTORY_MIGRATION_TEST_DATABASE_URL="postgres://postgres:${POSTGRES_PASSWORD}@localhost:${POSTGRES_PORT}/postgres" \
go test -tags smoke -count=1 ./internal/... ./cmd/inventory
fi # part services-inventory

# ---- Part services-rest (payments and the payments_store_smoke journal checks) ----
if smoke_part services-rest; then
cd "$ROOT/services/payments"
# The journal fault-injection matrix (TKT-56 Slice 4). Its own database, for the same
# reason commerce has one and then some: the packaged-binary checks further down
# deliberately CORRUPT the live payments journal, so sharing it would make these tests
# race a fixture that is being broken on purpose.
# ./internal/... rather than ./internal/store: package-scoping strands a newly added
# test exactly the way a -run filter does, which is the defect the four blocks above
# each record.
docker exec "$(compose ps -q postgres)" psql -U postgres -v ON_ERROR_STOP=1 \
  -c "DROP DATABASE IF EXISTS payments_store_smoke" \
  -c "CREATE DATABASE payments_store_smoke OWNER payments" >/dev/null
# ./internal/api gets its OWN database (TKT-156). Two reasons, either sufficient:
# Journal.Verify scans the WHOLE journal_entries table, so the store suite can only
# verify a database in which every entry is signed by a key its ring knows — an
# api-package append under any other key fails seven unrelated store tests. And
# `go test ./internal/...` runs packages CONCURRENTLY, so an api-package append can
# land mid-scan of a store test's whole-table verification.
docker exec "$(compose ps -q postgres)" psql -U postgres -v ON_ERROR_STOP=1 \
  -c "DROP DATABASE IF EXISTS payments_api_smoke" \
  -c "CREATE DATABASE payments_api_smoke OWNER payments" >/dev/null
# A THIRD database, migrated only part-way on purpose (TKT-217): the legacy-capture
# backfill test stops at 0003, writes a capture under the pre-ledger schema, then
# applies 0004. It cannot share a database with suites that expect a fully migrated one.
docker exec "$(compose ps -q postgres)" psql -U postgres -v ON_ERROR_STOP=1 \
  -c "DROP DATABASE IF EXISTS payments_legacy_smoke" \
  -c "CREATE DATABASE payments_legacy_smoke OWNER payments" \
  -c "DROP DATABASE IF EXISTS payments_legacy_malformed_smoke" \
  -c "CREATE DATABASE payments_legacy_malformed_smoke OWNER payments" >/dev/null
# Two MORE, for the same reason and by the same rule (TKT-257): the migration-0006 tests
# stand the schema up at 0005, seed rows in the pre-0006 shape, then apply 0006 and check
# what it did to them — and the down test rolls the schema BACK. Neither can share a
# database with suites that expect a fully migrated one. They are provisioned here, as
# superuser, rather than created by the tests: the `payments` role has no CREATEDB, which
# is how the first attempt failed in CI while passing every local check.
docker exec "$(compose ps -q postgres)" psql -U postgres -v ON_ERROR_STOP=1 \
  -c "DROP DATABASE IF EXISTS payments_migration_smoke" \
  -c "CREATE DATABASE payments_migration_smoke OWNER payments" \
  -c "DROP DATABASE IF EXISTS payments_migration_down_smoke" \
  -c "CREATE DATABASE payments_migration_down_smoke OWNER payments" \
  -c "DROP DATABASE IF EXISTS payments_compensation_smoke" \
  -c "CREATE DATABASE payments_compensation_smoke OWNER payments" \
  -c "DROP DATABASE IF EXISTS payments_migration_0007_smoke" \
  -c "CREATE DATABASE payments_migration_0007_smoke OWNER payments" >/dev/null
PAYMENTS_MIGRATION_TEST_DATABASE_URL="postgres://payments:${PAYMENTS_DB_PASSWORD}@localhost:${POSTGRES_PORT}/payments_migration_smoke" \
PAYMENTS_MIGRATION_DOWN_TEST_DATABASE_URL="postgres://payments:${PAYMENTS_DB_PASSWORD}@localhost:${POSTGRES_PORT}/payments_migration_down_smoke" \
PAYMENTS_COMPENSATION_TEST_DATABASE_URL="postgres://payments:${PAYMENTS_DB_PASSWORD}@localhost:${POSTGRES_PORT}/payments_compensation_smoke" \
PAYMENTS_MIGRATION_0007_TEST_DATABASE_URL="postgres://payments:${PAYMENTS_DB_PASSWORD}@localhost:${POSTGRES_PORT}/payments_migration_0007_smoke" \
PAYMENTS_LEGACY_TEST_DATABASE_URL="postgres://payments:${PAYMENTS_DB_PASSWORD}@localhost:${POSTGRES_PORT}/payments_legacy_smoke" \
PAYMENTS_LEGACY_MALFORMED_TEST_DATABASE_URL="postgres://payments:${PAYMENTS_DB_PASSWORD}@localhost:${POSTGRES_PORT}/payments_legacy_malformed_smoke" \
PAYMENTS_TEST_DATABASE_URL="postgres://payments:${PAYMENTS_DB_PASSWORD}@localhost:${POSTGRES_PORT}/payments_store_smoke" \
PAYMENTS_API_TEST_DATABASE_URL="postgres://payments:${PAYMENTS_DB_PASSWORD}@localhost:${POSTGRES_PORT}/payments_api_smoke" \
go test -tags smoke -count=1 ./internal/...

cd "$ROOT"
# ADR-016 §Decision 8 / COS C3: the PACKAGED binary verifies a journal whose entries
# span TWO signing keys. The rotation test above leaves exactly such a chain behind in
# payments_store_smoke; this runs the real CLI over it with v2 active and v1 retired.
# Without this, "verify-journal verifies a multi-key journal" would be an argument about
# a library call — the gate's own journal is signed under one key forever, and
# verify-concurrent-append cannot append under a second (its fact id is a literal, so a
# re-run replays 8/8 and fails its own new==1 guard).
# Guard the fixture both checks below depend on. The mixed-key chain is left behind by
# TestJournalRotationKeepsHistoryVerifiable; if that test is ever renamed, skipped or given
# a cleanup, the positive check still passes — a single-key journal verifies fine under a
# superset ring — and the negative one then fails with a retired-key message that
# misdiagnoses the real cause. Assert the fixture directly instead.
mixed_kids=$(docker exec "$(compose ps -q postgres)" psql -U postgres -d payments_store_smoke -tAc \
  "SELECT count(DISTINCT key_id) FROM journal_entries")
# Validate before comparing. Inside an `if` condition set -e is suspended, and
# `[ "$x" -lt 2 ]` on empty or non-numeric input prints an error and evaluates FALSE — so
# a broken psql invocation would sail past a guard whose whole purpose is to fail closed.
case "$mixed_kids" in
  ''|*[!0-9]*) echo "smoke: could not count key ids in payments_store_smoke (got: '$mixed_kids')" >&2; exit 1 ;;
esac
if [ "$mixed_kids" -lt 2 ]; then
  echo "smoke: payments_store_smoke holds $mixed_kids key id(s); the rotation test's mixed-key fixture is missing" >&2
  exit 1
fi
# These four literals are OWNED by services/payments/internal/store/journal_smoke_test.go
# (smokeKIDv1/smokeKIDv2/smokeKeyv1/smokeKeyv2) — the rotation test there writes the
# mixed-kid journal this verifies. TestSmokeJournalKeyLiteralsMatchScript reads this file
# and fails if the two sets drift, so edit both or neither (TKT-117).
compose exec -T \
  -e DATABASE_URL=postgres://payments:${PAYMENTS_DB_PASSWORD}@postgres:5432/payments_store_smoke \
  -e JOURNAL_KEY_ID=smoke-v2 \
  -e JOURNAL_SIGNING_KEY=smoke-journal-key-v2-0123456789 \
  -e JOURNAL_HISTORICAL_KEYS=smoke-v1=c21va2Utam91cm5hbC1rZXktdjEtMDEyMzQ1Njc4OQ \
  payments /app verify-journal
# ...and the retirement consequence is real: the same journal with v1 dropped from the
# ring must FAIL, or "an unknown key id is a verification failure" is untested at the
# CLI where operators actually meet it.
#
# Assert the DIAGNOSTIC, not merely a non-zero exit. "It failed" is satisfied by a typo'd
# flag, an unreachable database, a missing binary, or an unrelated pre-existing
# corruption — every one of which would let this check pass while proving nothing about
# retirement. Only the unknown-key message proves the retired key is why.
retired_out=$(compose exec -T \
  -e DATABASE_URL=postgres://payments:${PAYMENTS_DB_PASSWORD}@postgres:5432/payments_store_smoke \
  -e JOURNAL_KEY_ID=smoke-v2 \
  -e JOURNAL_SIGNING_KEY=smoke-journal-key-v2-0123456789 \
  payments /app verify-journal 2>&1) && {
  echo "smoke: verify-journal accepted a journal signed under a retired key" >&2
  exit 1
}
case "$retired_out" in
  *'unknown key id "smoke-v1"'*) ;;
  *) echo "smoke: verify-journal failed, but not because of the retired key: $retired_out" >&2
     exit 1 ;;
esac
fi # part services-rest (payments)

# ---- Parts e2e and e2e-slow: everything from here to the end of the file ----
if ! smoke_part e2e && ! smoke_part e2e-slow; then
  echo "smoke: parts $SMOKE_PARTS passed (no e2e part selected)"
  exit 0
fi
cd "$ROOT"

# TKT-190: provision the back-office staff account the sign-in smoke tests use,
# through the REAL CLI against the REAL migrated schema — the same path an
# operator follows. The password is generated per run and never written to the
# log or to a file; it reaches the CLI on stdin (never argv, which would put it
# in the container's process table) and the test process through the environment.
# TKT-197: one account per role, so the smoke suite can prove the matrix REFUSES
# rather than only that it admits. A single admin account can only ever show the
# allow path, which is the half that fails safe.
SMOKE_STAFF_IDENTIFIER="smoke-staff@example.test"
SMOKE_STAFF_PASSWORD=$(od -An -tx1 -N24 /dev/urandom | tr -d ' \n')
SMOKE_BOXOFFICE_IDENTIFIER="smoke-boxoffice@example.test"
SMOKE_BOXOFFICE_PASSWORD=$(od -An -tx1 -N24 /dev/urandom | tr -d ' \n')
SMOKE_FINANCE_IDENTIFIER="smoke-finance@example.test"
SMOKE_FINANCE_PASSWORD=$(od -An -tx1 -N24 /dev/urandom | tr -d ' \n')
export SMOKE_STAFF_IDENTIFIER SMOKE_STAFF_PASSWORD \
       SMOKE_BOXOFFICE_IDENTIFIER SMOKE_BOXOFFICE_PASSWORD \
       SMOKE_FINANCE_IDENTIFIER SMOKE_FINANCE_PASSWORD
provision_staff() { # identifier password role
  printf '%s' "$2" | compose exec -T catalog /app provision-staff \
    --organizer-id 00000000-0000-0000-0000-000000000001 \
    --identifier "$1" --role "$3" >/dev/null
}
provision_staff "$SMOKE_STAFF_IDENTIFIER"     "$SMOKE_STAFF_PASSWORD"     admin
provision_staff "$SMOKE_BOXOFFICE_IDENTIFIER" "$SMOKE_BOXOFFICE_PASSWORD" box_office
provision_staff "$SMOKE_FINANCE_IDENTIFIER"   "$SMOKE_FINANCE_PASSWORD"   finance

# The scan routes admit only ENROLLED devices, so the suite pairs
# one gate per run exactly as an operator would — through the CLI, reading the
# token off its output. It is printed once and never recoverable, which is the
# property being exercised as much as it is a constraint on this script.
# TKT-272 reads the DEVICE ID off the same output. The abuse telemetry names
# the device an operator would revoke, so the test needs the identity the
# enrolment actually created — inferring it from the token is impossible by
# design (the token is stored hashed).
scanner_enrolment=$(compose exec -T access /app enrol-scanner \
  00000000-0000-0000-0000-000000000001 "smoke gate")
SMOKE_SCANNER_TOKEN=$(printf '%s' "$scanner_enrolment" | sed -n 's/^  X-Scanner-Token: //p' | tr -d '\r')
SMOKE_SCANNER_DEVICE_ID=$(printf '%s' "$scanner_enrolment" \
  | sed -n 's/^access enrol-scanner: device \([0-9a-f-]*\) .*/\1/p' | tr -d '\r')
if [ -z "$SMOKE_SCANNER_TOKEN" ]; then
  echo "smoke: could not enrol a scanner device — every scan would 401" >&2
  exit 1
fi
if [ -z "$SMOKE_SCANNER_DEVICE_ID" ]; then
  echo "smoke: enrolled a device but could not read its id — TKT-272's telemetry assertion needs it" >&2
  exit 1
fi
export SMOKE_SCANNER_TOKEN
export SMOKE_SCANNER_DEVICE_ID

# TKT-240: enrol one reseller through the REAL CLI, the same path an operator
# follows. The token is printed once on stdout (everything else goes to stderr)
# and is not recoverable, which is the property being exercised as much as it is
# a constraint on this script. The channel matches the allocation the partner
# smoke tests create.
SMOKE_PARTNER_RESELLER_ID="00000000-0000-0000-0000-000000000240"
SMOKE_PARTNER_CHANNEL="reseller-smoke"
SMOKE_PARTNER_TOKEN=$(compose exec -T commerce /app enrol-reseller \
  00000000-0000-0000-0000-000000000001 "$SMOKE_PARTNER_RESELLER_ID" \
  "$SMOKE_PARTNER_CHANNEL" "smoke reseller" 2>/dev/null | tr -d '\r')
if [ -z "$SMOKE_PARTNER_TOKEN" ]; then
  echo "smoke: could not enrol a reseller credential — every partner call would 401" >&2
  exit 1
fi
export SMOKE_PARTNER_TOKEN SMOKE_PARTNER_CHANNEL SMOKE_PARTNER_RESELLER_ID

# TKT-276: the operator path end to end, through the REAL CLI — enrol, list, take the
# id from the listing, revoke it, and see the revocation in a re-list. That id round
# trip is the point: revoke-reseller takes a credential id, and before list-resellers
# there was no supported way to obtain one after the one-time token print.
#
# A THROWAWAY credential, deliberately not the one above: SMOKE_PARTNER_TOKEN is
# consumed by four downstream suites (partner_reserve, partner_api,
# channel_registry_lookup), and revoking it here would 401 all of them.
SMOKE_THROWAWAY_RESELLER_ID="00000000-0000-0000-0000-000000000276"
SMOKE_THROWAWAY_TOKEN=$(compose exec -T commerce /app enrol-reseller \
  00000000-0000-0000-0000-000000000001 "$SMOKE_THROWAWAY_RESELLER_ID" \
  "reseller-smoke-revoke" "smoke throwaway" 2>/dev/null | tr -d '\r')
if [ -z "$SMOKE_THROWAWAY_TOKEN" ]; then
  echo "smoke: could not enrol the throwaway reseller credential" >&2
  exit 1
fi
SMOKE_RESELLER_LISTING=$(compose exec -T commerce /app list-resellers \
  00000000-0000-0000-0000-000000000001 2>/dev/null | tr -d '\r')
# Assert the listing found the row BEFORE asserting the token is absent from it. An
# empty or failed listing trivially satisfies "the token does not appear", so without
# this the redaction check would pass while proving nothing.
SMOKE_THROWAWAY_CRED_ID=$(printf '%s\n' "$SMOKE_RESELLER_LISTING" \
  | grep " reseller_id=$SMOKE_THROWAWAY_RESELLER_ID " | sed -n 's/^id=\([^ ]*\).*/\1/p' | head -1)
if [ -z "$SMOKE_THROWAWAY_CRED_ID" ]; then
  echo "smoke: list-resellers did not list the credential just enrolled — the operator has no path from enrol to revoke" >&2
  exit 1
fi
# The listing must never carry token material. It selects no token column, so this
# asserts that property at the boundary the value would actually cross on its way out.
# Here-strings, not pipes, into every `grep -q` below. Under pipefail, grep -q exits on
# the first match and the writer gets SIGPIPE, so the pipeline reports 141 although the
# line matched: a positive check then fails at random and a negative one (this token
# check) passes while the token is present (TKT-584).
if grep -qF "$SMOKE_THROWAWAY_TOKEN" <<<"$SMOKE_RESELLER_LISTING"; then
  echo "smoke: list-resellers printed the credential token" >&2
  exit 1
fi
if ! grep -q "^id=$SMOKE_THROWAWAY_CRED_ID .*revoked_at=<none>" <<<"$SMOKE_RESELLER_LISTING"; then
  echo "smoke: a live credential must list revoked_at=<none> before it is revoked" >&2
  exit 1
fi
compose exec -T commerce /app revoke-reseller "$SMOKE_THROWAWAY_CRED_ID" >/dev/null 2>&1 || {
  echo "smoke: revoke-reseller refused the id taken from list-resellers" >&2; exit 1; }
# Anchored at line start, and asserted POSITIVELY. Two reasons, both of which make
# an unanchored `grep ... | grep -qv` a check that can pass while the row is live:
# `id=<uuid> ` is also a substring of `reseller_id=<uuid> `, so the match can select a
# second row; and `grep -v` over several lines succeeds when ANY line lacks the pattern,
# so a neighbouring revoked row would satisfy it. Match the one row, require a real
# timestamp in revoked_at.
SMOKE_REVOKED_LISTING=$(compose exec -T commerce /app list-resellers \
  00000000-0000-0000-0000-000000000001 2>/dev/null | tr -d '\r')
if ! grep -Eq "^id=$SMOKE_THROWAWAY_CRED_ID .*revoked_at=[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}Z$" <<<"$SMOKE_REVOKED_LISTING"; then
  echo "smoke: the revoked credential still lists revoked_at=<none>, so an operator cannot see the revocation" >&2
  exit 1
fi

cd "$ROOT/smoke"
status=0
suite_start=$(date -u +%Y-%m-%dT%H:%M:%SZ)
# Both e2e parts: no filter, so TestMain also enforces the coverage gate over the
# whole suite. One part: an exact complement filter (see SMOKE_SLOW_TESTS). With
# -skip, TestMain still enforces the coverage gate, over the e2e part alone; with
# -run it does not, because a filtered run exercises a few operations by design.
suite_filter=()
if smoke_part e2e && ! smoke_part e2e-slow; then
  suite_filter=(-skip "$SMOKE_SLOW_PATTERN")
elif smoke_part e2e-slow && ! smoke_part e2e; then
  suite_filter=(-run "$SMOKE_SLOW_PATTERN")
fi
suite_out=$(mktemp)
SMOKE_STAFF_IDENTIFIER="$SMOKE_STAFF_IDENTIFIER" \
SMOKE_STAFF_PASSWORD="$SMOKE_STAFF_PASSWORD" \
SMOKE_BOXOFFICE_IDENTIFIER="$SMOKE_BOXOFFICE_IDENTIFIER" \
SMOKE_BOXOFFICE_PASSWORD="$SMOKE_BOXOFFICE_PASSWORD" \
SMOKE_FINANCE_IDENTIFIER="$SMOKE_FINANCE_IDENTIFIER" \
SMOKE_FINANCE_PASSWORD="$SMOKE_FINANCE_PASSWORD" \
SMOKE_CATALOG_STAFF_WRITE_TOKEN="$SMOKE_CATALOG_STAFF_WRITE_TOKEN" \
SMOKE_CATALOG_ORGANIZER_ASSERTION_SEED="$SMOKE_CATALOG_ORGANIZER_ASSERTION_SEED" \
SMOKE_CATALOG_ORGANIZER_ASSERTION_KID="$SMOKE_CATALOG_ORGANIZER_ASSERTION_KID" \
SMOKE_COMMERCE_STAFF_WRITE_TOKEN="$SMOKE_COMMERCE_STAFF_WRITE_TOKEN" \
SMOKE_INVENTORY_STAFF_WRITE_TOKEN="$SMOKE_INVENTORY_STAFF_WRITE_TOKEN" \
SMOKE_COMMERCE_CUSTOMER_ASSERTION_KEY="$SMOKE_COMMERCE_CUSTOMER_ASSERTION_KEY" \
SMOKE_COMMERCE_ORGANIZER_ASSERTION_PUBLIC_KEYS="$COMMERCE_ORGANIZER_ASSERTION_PUBLIC_KEYS" \
SMOKE_ACCESS_QR_SEED="$SMOKE_ACCESS_QR_SEED" \
SMOKE_SCANNER_TOKEN="$SMOKE_SCANNER_TOKEN" \
SMOKE_PARTNER_TOKEN="$SMOKE_PARTNER_TOKEN" \
SMOKE_PARTNER_CHANNEL="$SMOKE_PARTNER_CHANNEL" \
SMOKE_PARTNER_RESELLER_ID="$SMOKE_PARTNER_RESELLER_ID" \
SMOKE_PAYMENTS_INTERNAL_TOKEN="$SMOKE_PAYMENTS_INTERNAL_TOKEN" \
NATS_ADMIN_PASSWORD="$NATS_ADMIN_PASSWORD" \
NATS_CATALOG_PASSWORD="$NATS_CATALOG_PASSWORD" \
NATS_INVENTORY_PASSWORD="$NATS_INVENTORY_PASSWORD" \
NATS_COMMERCE_PASSWORD="$NATS_COMMERCE_PASSWORD" \
NATS_PAYMENTS_PASSWORD="$NATS_PAYMENTS_PASSWORD" \
NATS_ACCESS_PASSWORD="$NATS_ACCESS_PASSWORD" \
SMOKE_NATS_ADMIN_PASSWORD="$NATS_ADMIN_PASSWORD" \
SMOKE_NATS_CATALOG_PASSWORD="$NATS_CATALOG_PASSWORD" \
SMOKE_NATS_INVENTORY_PASSWORD="$NATS_INVENTORY_PASSWORD" \
SMOKE_NATS_COMMERCE_PASSWORD="$NATS_COMMERCE_PASSWORD" \
SMOKE_NATS_PAYMENTS_PASSWORD="$NATS_PAYMENTS_PASSWORD" \
SMOKE_NATS_ACCESS_PASSWORD="$NATS_ACCESS_PASSWORD" \
SMOKE_GATEWAY_URL=http://localhost:${GATEWAY_PORT} \
SMOKE_NATS_URL="nats://platform-admin:${NATS_ADMIN_PASSWORD}@localhost:${NATS_PORT}" \
SMOKE_PG=localhost:${POSTGRES_PORT} \
SMOKE_PROM_URL=http://localhost:${PROM_PORT} \
SMOKE_GRAFANA_URL=http://localhost:${GRAFANA_PORT} \
SMOKE_CATALOG_URL=http://localhost:${CATALOG_PORT} \
 SMOKE_INVENTORY_URL=http://localhost:${INVENTORY_PORT} \
SMOKE_COMMERCE_URL=http://localhost:${COMMERCE_PORT} \
SMOKE_PAYMENTS_URL=http://localhost:${PAYMENTS_PORT} \
SMOKE_ACCESS_URL=http://localhost:${ACCESS_PORT} \
SMOKE_COMPOSE_PROJECT="$PROJECT" \
go test -tags smoke -count=1 -v -timeout "${SMOKE_TEST_TIMEOUT:-10m}" "${suite_filter[@]}" ./... 2>&1 \
  | tee "$suite_out" || status=$?
# `|| status=$?` reads the status of the pipeline, which pipefail makes go test's.
# A slow test that no longer exists, or that was renamed, matches nothing: `-run`
# then runs no test and passes. So the e2e-slow part requires each name to pass.
if [ "$status" -eq 0 ] && smoke_part e2e-slow; then
  for name in "${SMOKE_SLOW_TESTS[@]}"; do
    if ! grep -q -- "--- PASS: $name (" "$suite_out"; then
      echo "smoke: slow test $name did not report --- PASS; SMOKE_SLOW_TESTS names a test that did not run" >&2
      status=1
    fi
  done
fi
rm -f "$suite_out"

# TKT-149 captures logs when the smoke module's Go tests fail.
# A generic 500 hides its cause in the service log. Keep the whole suite window
# because a failing test does not stop the suite, and later requests can evict
# its log line from a tail window. Select levelled slog records (JSON from the
# obs logger, text from the default slog logger) at ERROR or WARN since the
# suite started. Show the most recent 2000 and state the total. Bare unlevelled
# lines and non-Go services are covered only by the 50-line tail below.
# Print logs before cleanup tears down the stack and destroys them.
if [ "$status" -ne 0 ]; then
  echo "--- smoke go test failed (exit $status); recent service logs ---"
  logs_file=$(mktemp)
  if compose logs --no-color --timestamps --since "$suite_start" >"$logs_file" 2>&1; then
    matches=$(grep -cE '"level":"(ERROR|WARN)"|[0-9]{4}/[0-9]{2}/[0-9]{2} [0-9]{2}:[0-9]{2}:[0-9]{2} (ERROR|WARN) ' "$logs_file" || true)
    echo "--- error and warning slog records since $suite_start (all services): $matches, showing the last 2000 ---"
    grep -E '"level":"(ERROR|WARN)"|[0-9]{4}/[0-9]{2}/[0-9]{2} [0-9]{2}:[0-9]{2}:[0-9]{2} (ERROR|WARN) ' "$logs_file" | tail -n 2000 || true
  else
    echo "--- could not read service logs since $suite_start (compose logs failed); its output: ---"
    tail -n 50 "$logs_file" || true
  fi
  rm -f "$logs_file"
  echo "--- last 50 lines per service ---"
  compose logs --no-color --timestamps --tail 50 || true
  exit "$status"
fi

# The post-suite integrity checks below run in part e2e, not in e2e-slow alone.
# They need data that only the e2e tests write (reconcile-pins needs a published
# seat map; the slow tests use GA venues). On the local and hermetic runs both e2e
# parts share one stack, so the checks still read the data of the whole suite.
if ! smoke_part e2e; then
  echo "smoke: parts $SMOKE_PARTS passed (the post-suite integrity checks run in part e2e)"
  exit 0
fi

# The post-suite integrity checks, in this order. The journal section stops commerce
# and never restarts it, so a commerce-dependent check goes ABOVE the first source line.
# Access stays live through the lifecycle section. The pin section needs the published
# seat map that the e2e tests write. Keep each source line bare: inside if, !, && or ||,
# errexit stops working for the whole section.
. "$ROOT/scripts/smoke-journal.sh"
. "$ROOT/scripts/smoke-lifecycle.sh"
. "$ROOT/scripts/smoke-reconcile-pins.sh"
