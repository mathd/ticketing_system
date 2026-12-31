#!/usr/bin/env bash
# Smoke stage lifecycle: isolated compose project (own name + shifted ports),
# trap-based teardown, logs dumped on startup failure.
# Default: host-built artifacts via compose.smoke.yaml (fast path; binaries
# from `make build-gate-linux`, web application dist directories from `make build-ts`).
# SMOKE_HERMETIC=1: in-Docker builds plus the shared smoke cadence, used by
# the hermetic-smoke workflow and available locally.
set -euo pipefail
SECONDS=0

ROOT="$(cd "$(dirname "$0")/.." && pwd)"

# ---- Parts (ADR-086) ----
# make check assigns the four parts to three projects (ADR-095). CI selects
# one part per job. Standalone make smoke can still run all parts together.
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
# SMOKE_ALL_PARTS is the one list. scripts/check-workflows.mjs reads it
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
# Only the local gate supplies a group argument. Keep the part list above
# authoritative and reject any new part until it has a local assignment.
stack=smoke
native_dir=
if [ "$#" -gt 0 ]; then
  native_dir="$ROOT/bin/native"
  selected=()
  for part in $SMOKE_PARTS; do
    case "$part" in
      services-inventory|services-rest) group=services ;;
      e2e|e2e-slow) group=$part ;;
      *) echo "smoke: no local group for $part" >&2; exit 2 ;;
    esac
    if [ "$group" = "$1" ]; then selected+=("$part"); fi
  done
  SMOKE_PARTS="${selected[*]}"
  [ -n "$SMOKE_PARTS" ] || { echo "smoke: empty group $1" >&2; exit 2; }
  case "$1" in
    services) stack=smoke-services ;;
    e2e-slow) stack=smoke-slow ;;
  esac
  if [ -n "${SMOKE_COMPOSE_PROJECT:-}" ] && [ "$stack" != smoke ]; then
    SMOKE_COMPOSE_PROJECT="$SMOKE_COMPOSE_PROJECT-$stack"
  fi
fi
echo "$stack: started $(date -u +%FT%TZ), parts: $SMOKE_PARTS"

# Project name, ports and runtime credentials, isolated per checkout.
# Shared with scripts/browser.sh so the two stacks cannot pick the same ports —
# the browser gate's first, per-ticket copy of these lines hardcoded 18099,
# which is this stack's own gateway port at slot 19 (TKT-228). The reasoning
# behind each half of the isolation lives in that file.
. "$ROOT/scripts/stack-env.sh" "$stack" "$native_dir"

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
  if smoke_part e2e || smoke_part e2e-slow; then
    [ -f "$ROOT/web/scanner/dist/index.html" ] || { echo "smoke: missing web/scanner/dist — run 'make build-ts'" >&2; exit 1; }
    [ -f "$ROOT/web/storefront/dist/server/entry.mjs" ] || { echo "smoke: missing web/storefront/dist — run 'make build-ts'" >&2; exit 1; }
    [ -f "$ROOT/web/backoffice/dist/server/entry.mjs" ] || { echo "smoke: missing web/backoffice/dist — run 'make build-ts'" >&2; exit 1; }
  fi
  COMPOSE_FILES+=(-f "$ROOT/compose.smoke.yaml")
fi

for profile in services-inventory services-rest; do
  if smoke_part "$profile"; then COMPOSE_FILES+=(--profile "$profile"); fi
done
compose() { docker compose -p "$PROJECT" "${COMPOSE_FILES[@]}" "$@"; }
# The recovery-held PostgreSQL for the Access suite (TKT-557). It is owned by
# this run's exact label and captured id; see the helper for the rules.
. "$ROOT/scripts/smoke-recovery.sh"
# Join every worker even when one fails. On a foreground failure, EXIT
# still waits for them before removing their databases.
workers=()
wait_for_workers() {
  local pid status=0
  for pid in "${workers[@]}"; do
    wait "$pid" || status=$?
  done
  workers=()
  return "$status"
}
cleanup() {
  wait_for_workers || true
  recovery_preclean || true
  compose down -v --remove-orphans >/dev/null 2>&1 || true
}
trap 'cleanup; echo "$stack: elapsed ${SECONDS}s including teardown"' EXIT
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

# The service suites call only the real Payments service. Compose starts
# its PostgreSQL and migration job through depends_on.
targets=()
if ! smoke_part e2e && ! smoke_part e2e-slow; then
  if smoke_part services-rest; then targets+=(payments access-catalog-test-db); fi
  if smoke_part services-inventory; then targets+=(inventory-test-db); fi
fi
if ! compose up -d --build --wait "${targets[@]}"; then
  echo "--- compose up failed; recent logs: ---"
  compose logs --tail 50
  exit 1
fi

echo "$stack: stack ready after ${SECONDS}s"

# Docker supplies an unused loopback port for each accepting test server.
test_db_url() {
  local address
  address=$(compose port "$1" 5432)
  if [[ ! $address =~ ^127\.0\.0\.1:[0-9]+$ ]]; then
    echo "smoke: unexpected PostgreSQL address for $1: $address" >&2
    return 1
  fi
  echo "postgres://postgres:${POSTGRES_PASSWORD}@$address/postgres"
}

# The init script created an empty database for each service. Only these
# test servers use it as a template. Run the real command on the host so
# this also works when the packaged Linux binaries cannot run here.
prepare_template() {
  local server=$1 service=$2 url=$3
  compose exec -T "$server" psql -v ON_ERROR_STOP=1 -U postgres -d "$service" -c 'CREATE SCHEMA fixture'
  DATABASE_URL="${url%/*}/$service?sslmode=disable&search_path=fixture" service_cli "$service" migrate
  compose exec -T "$server" psql -v ON_ERROR_STOP=1 -U postgres -c "ALTER DATABASE $service ALLOW_CONNECTIONS false"
}

# ADR-094: discover all smoke packages in this service, including new ones
# outside internal/store. Run each whole package with the service's own DSNs.
service_tests() {
  local selected start=$SECONDS
  local -a packages
  selected=$(node "$ROOT/scripts/go-test-packages.mjs" "$1")
  read -r -a packages <<< "$selected"
  go test -tags smoke -count=1 "${packages[@]}"
  echo "smoke: $1 passed in $((SECONDS - start))s"
}

# Never run these on the application server in parallel. Tests count
# cluster-wide lock waiters and the load proof uses pg_stat_statements.
if smoke_part services-inventory; then
  (
    cd "$ROOT/services/inventory"
    db_url=$(test_db_url inventory-test-db)
    prepare_template inventory-test-db inventory "$db_url"
    INVENTORY_MIGRATION_TEST_DATABASE_URL="$db_url" \
    INVENTORY_MIGRATION_TEST_DATABASE_URL_TEMPLATE=inventory service_tests inventory
  ) &
  workers+=("$!")
fi

if smoke_part services-rest; then
  (
    db_url=$(test_db_url access-catalog-test-db)
    cd "$ROOT/services/access"
    # ACCESS_RECOVERY_TEST_DATABASE_URL (TKT-557, ADR-085 §8 ticket 0, D28): the
    # availability ledger admits connect-time SQLSTATE 57P03 as a pre-decision 503,
    # and ADR-085 requires a real database for that ledger. A failed start fails
    # the run here; the tests refuse to skip or to fall back to a simulation. Only
    # this suite gets the URL, and the container is removed as soon as it is done.
    trap 'recovery_remove_owned "$?"' EXIT
    prepare_template access-catalog-test-db access "$db_url"
    recovery_start
    ACCESS_MIGRATION_TEST_DATABASE_URL_TEMPLATE=access \
    ACCESS_MIGRATION_TEST_DATABASE_URL="$db_url" \
    ACCESS_RECOVERY_TEST_DATABASE_URL="$RECOVERY_DSN" \
    service_tests access
    recovery_remove_owned 0

    cd "$ROOT/services/catalog"
    prepare_template access-catalog-test-db catalog "$db_url"
    CATALOG_MIGRATION_TEST_DATABASE_URL_TEMPLATE=catalog \
    CATALOG_MIGRATION_TEST_DATABASE_URL="$db_url" \
    service_tests catalog
  ) &
  workers+=("$!")
fi

# Commerce calls the real Payments service. Finish both before e2e.
if smoke_part services-rest; then
cd "$ROOT/services/commerce"
postgres_id=$(compose ps -q postgres)
# The commerce store tests claim and retire completion_outbox rows directly, and the
# live commerce service runs an outbox drainer that polls the same table. Pointed at
# the service's own database they would race it: the drainer can claim and retire a row
# a test just seeded, so the test either fails intermittently or "passes" having proved
# nothing. Give them their own database — they exercise store functions directly and
# need no running service. Migrations run inside the tests (see storeSmokeDB).
# Separate -c flags: psql wraps a multi-statement -c in a transaction, and DROP/CREATE
# DATABASE cannot run inside one.
docker exec "$postgres_id" psql -U postgres -v ON_ERROR_STOP=1 \
  -c "DROP DATABASE IF EXISTS commerce_store_smoke" \
  -c "CREATE DATABASE commerce_store_smoke OWNER commerce" >/dev/null
# A SECOND database, for ./internal/mailer (TKT-226). The reason payments needed one for
# ./internal/api applies here and is now load-bearing rather than theoretical:
# `go test ./internal/...` runs packages CONCURRENTLY, and ./internal/mailer is the second
# package that calls store.Migrate. Two goose runs against one database race, and the
# loser dies on "column ... already exists" mid-migration. Sharing would also let the
# mailer's drainer — which claims the whole claimable set, not rows it seeded — retire
# mail_outbox rows a store test just enqueued.
docker exec "$postgres_id" psql -U postgres -v ON_ERROR_STOP=1 \
  -c "DROP DATABASE IF EXISTS commerce_mailer_smoke" \
  -c "CREATE DATABASE commerce_mailer_smoke OWNER commerce" >/dev/null
# A THIRD database, for ./internal/bulkrefund (TKT-198). The block above fixed the mailer
# and did NOT generalize: ./internal/bulkrefund (TKT-159) was already the third package
# calling store.Migrate and kept sharing commerce_store_smoke, so the two raced on every
# gate run — a different ~30-test subset failing each time on "relation ... already
# exists", which reads as flakiness rather than as one cause. The package-local sync.Once
# in each helper serializes nothing: these are separate, concurrent test binaries.
# TestCommerceSmokeDatabasesAreIsolated now fails if a fourth package starts sharing.
docker exec "$postgres_id" psql -U postgres -v ON_ERROR_STOP=1 \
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
docker exec "$postgres_id" psql -U postgres -v ON_ERROR_STOP=1 \
  -c "DROP DATABASE IF EXISTS commerce_api_smoke" \
  -c "CREATE DATABASE commerce_api_smoke OWNER commerce" >/dev/null
# A FIFTH, for ./internal/refundoutcome (TKT-525): the operator-outcome coordinator drives
# the store, the refund service, the reversal reconciler and the bulk runner together, so it
# migrates its own database by the same rule as the four above. Its cross-service tests also
# reach this stack's REAL payments service, through COMMERCE_REFUNDOUTCOME_PAYMENTS_URL and
# _TOKEN below (TestCommerceSmokeReachesRealPayments fails when they are missing).
docker exec "$postgres_id" psql -U postgres -v ON_ERROR_STOP=1 \
  -c "DROP DATABASE IF EXISTS commerce_refundoutcome_smoke" \
  -c "CREATE DATABASE commerce_refundoutcome_smoke OWNER commerce" >/dev/null
# A SIXTH, for ./internal/exchangeabandon (TKT-498, D21): the settled-exchange abandonment
# drives the store and its own stubbed Access, payments and inventory, and migrates its own
# database by the same rule as the five above.
docker exec "$postgres_id" psql -U postgres -v ON_ERROR_STOP=1 \
  -c "DROP DATABASE IF EXISTS commerce_exchangeabandon_smoke" \
  -c "CREATE DATABASE commerce_exchangeabandon_smoke OWNER commerce" >/dev/null
COMMERCE_TEST_DATABASE_URL="postgres://commerce:${COMMERCE_DB_PASSWORD}@localhost:${POSTGRES_PORT}/commerce_store_smoke" \
COMMERCE_BULKREFUND_TEST_DATABASE_URL="postgres://commerce:${COMMERCE_DB_PASSWORD}@localhost:${POSTGRES_PORT}/commerce_bulkrefund_smoke" \
COMMERCE_MAILER_TEST_DATABASE_URL="postgres://commerce:${COMMERCE_DB_PASSWORD}@localhost:${POSTGRES_PORT}/commerce_mailer_smoke" \
COMMERCE_MIGRATION_TEST_DATABASE_URL="postgres://postgres:${POSTGRES_PASSWORD}@localhost:${POSTGRES_PORT}/postgres" \
COMMERCE_API_TEST_DATABASE_URL="postgres://commerce:${COMMERCE_DB_PASSWORD}@localhost:${POSTGRES_PORT}/commerce_api_smoke" \
COMMERCE_REFUNDOUTCOME_TEST_DATABASE_URL="postgres://commerce:${COMMERCE_DB_PASSWORD}@localhost:${POSTGRES_PORT}/commerce_refundoutcome_smoke" \
COMMERCE_REFUNDOUTCOME_PAYMENTS_URL="http://localhost:${PAYMENTS_PORT}" \
COMMERCE_REFUNDOUTCOME_PAYMENTS_TOKEN="$SMOKE_PAYMENTS_INTERNAL_TOKEN" \
COMMERCE_EXCHANGEABANDON_TEST_DATABASE_URL="postgres://commerce:${COMMERCE_DB_PASSWORD}@localhost:${POSTGRES_PORT}/commerce_exchangeabandon_smoke" \
service_tests commerce

cd "$ROOT/services/payments"
# The journal fault-injection matrix (TKT-56 Slice 4). Its own database, for the same
# reason commerce has one.
docker exec "$postgres_id" psql -U postgres -v ON_ERROR_STOP=1 \
  -c "DROP DATABASE IF EXISTS payments_store_smoke" \
  -c "CREATE DATABASE payments_store_smoke OWNER payments" >/dev/null
# ./internal/api gets its OWN database (TKT-156). Two reasons, either sufficient:
# Journal.Verify scans the WHOLE journal_entries table, so the store suite can only
# verify a database in which every entry is signed by a key its ring knows — an
# api-package append under any other key fails seven unrelated store tests. And
# `go test ./internal/...` runs packages CONCURRENTLY, so an api-package append can
# land mid-scan of a store test's whole-table verification.
docker exec "$postgres_id" psql -U postgres -v ON_ERROR_STOP=1 \
  -c "DROP DATABASE IF EXISTS payments_api_smoke" \
  -c "CREATE DATABASE payments_api_smoke OWNER payments" >/dev/null
# A THIRD database, migrated only part-way on purpose (TKT-217): the legacy-capture
# backfill test stops at 0003, writes a capture under the pre-ledger schema, then
# applies 0004. It cannot share a database with suites that expect a fully migrated one.
docker exec "$postgres_id" psql -U postgres -v ON_ERROR_STOP=1 \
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
docker exec "$postgres_id" psql -U postgres -v ON_ERROR_STOP=1 \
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
service_tests payments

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
mixed_kids=$(docker exec "$postgres_id" psql -U postgres -d payments_store_smoke -tAc \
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
fi # part services-rest (commerce and payments)

# ---- Parts e2e and e2e-slow: everything from here to the end of the file ----
if ! smoke_part e2e && ! smoke_part e2e-slow; then
  wait_for_workers
  # Verify the live journal that the cross-service Commerce tests wrote.
  if smoke_part services-rest; then compose exec -T payments /app verify-journal; fi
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
suite_seconds=$SECONDS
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

echo "$stack: end-to-end passed in $((SECONDS - suite_seconds))s"
wait_for_workers

# Slow tests write to their own stack. Verify its live data too. The
# regular group owns the damage cases and the published seat map fixtures.
if ! smoke_part e2e; then
  compose exec -T payments /app verify-journal
  compose exec -T access /app verify-lifecycle
  exit 0
fi

# Each check has its own databases. Resolve the server once and keep
# errexit active in each subshell so every failed assertion reaches wait.
postgres_id=$(compose ps -q postgres)
for check in journal lifecycle reconcile-pins; do
  ( . "$ROOT/scripts/smoke-$check.sh" ) &
  workers+=("$!")
done
wait_for_workers
