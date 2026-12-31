#!/usr/bin/env bash
# Sourced by scripts/smoke-journal.sh and scripts/smoke-lifecycle.sh, never executed.
# It proves that the packaged verifiers reject real PostgreSQL damage. All damage goes to a copy of
# the service database, on the same PostgreSQL server. The live database is only read, so its
# services continue to write, and no restore step exists that could lose their rows (TKT-254, TKT-261).
# Needs: postgres_id, compose and the database passwords (from smoke.sh, which also sets the shell options).

tamper_psql() { docker exec "$postgres_id" psql -q -v ON_ERROR_STOP=1 -U postgres -d "$1" -c "$2" >/dev/null; }

# tamper_copy <service> copies the live database once. pg_dump reads one snapshot, so the copy is
# consistent while the service writes. CREATE DATABASE ... TEMPLATE cannot copy the live database,
# because it needs a source without connections.
tamper_copy() {
  tamper_psql postgres "DROP DATABASE IF EXISTS ${1}_tamper_base WITH (FORCE)"
  tamper_psql postgres "CREATE DATABASE ${1}_tamper_base OWNER $1"
  docker exec "$postgres_id" bash -euo pipefail -c \
    'pg_dump -U postgres "$1" | psql -q -v ON_ERROR_STOP=1 -U postgres -d "$1_tamper_base" >/dev/null' bash "$1"
}

# tamper_case <service> makes a new copy for one case, so a case cannot see the damage of another.
tamper_case() {
  tamper_psql postgres "DROP DATABASE IF EXISTS ${1}_tamper_case WITH (FORCE)"
  tamper_psql postgres "CREATE DATABASE ${1}_tamper_case OWNER $1 TEMPLATE ${1}_tamper_base"
}

# tamper_verify <service> runs the packaged verifier in the live container, against the case copy.
tamper_verify() {
  case "$1" in
    payments) compose exec -T \
      -e DATABASE_URL="postgres://payments:${PAYMENTS_DB_PASSWORD}@postgres:5432/payments_tamper_case" \
      payments /app verify-journal ;;
    access) compose exec -T \
      -e DATABASE_URL="postgres://access:${ACCESS_DB_PASSWORD}@postgres:5432/access_tamper_case?sslmode=disable" \
      access /app verify-lifecycle ;;
    *) echo "smoke: no verifier for service '$1'" >&2; return 2 ;;
  esac
}

# expect_clean_copy <service> is the control: an undamaged copy must verify clean. Without it, a bad
# copy could be the reason for each failure below.
expect_clean_copy() {
  tamper_case "$1"
  tamper_verify "$1"
}

# expect_tamper_found <service> <case> <reason> <sql> damages a new copy and requires that the
# verifier fails WITH THAT REASON. A failure alone is not enough: a stopped container or an
# unreachable database also gives one.
expect_tamper_found() {
  local out
  tamper_case "$1"
  tamper_psql "${1}_tamper_case" "$4"
  out=$(tamper_verify "$1" 2>&1) && {
    echo "smoke: the $1 verifier accepted this damage: $2" >&2
    exit 1
  }
  case "$out" in
    *"$3"*) ;;
    *) echo "smoke: the $1 verifier failed on '$2', but not with '$3': $out" >&2
       exit 1 ;;
  esac
}
