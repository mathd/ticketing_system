#!/usr/bin/env bash
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
identity="$ROOT/scripts/stack-env.sh"

read -r first_slot first_project < <(bash "$identity" --identity /tmp/ticketing-stack-selftest-repeat smoke)
read -r repeat_slot repeat_project < <(bash "$identity" --identity /tmp/ticketing-stack-selftest-repeat smoke)
[ "$first_slot" = "$repeat_slot" ] && [ "$first_project" = "$repeat_project" ] || {
  echo "stack-env self-test: identical inputs produced different identities" >&2
  exit 1
}

seen_roots=()
seen_projects=()
collision_found=false
for ((i = 0; i <= 40; i++)); do
  checkout="/tmp/ticketing-stack-selftest-$i"
  read -r slot project < <(bash "$identity" --identity "$checkout" smoke)
  [[ $slot =~ ^[0-9]+$ ]] && [ "$slot" -ge 0 ] && [ "$slot" -lt 40 ] || {
    echo "stack-env self-test: invalid port slot: $slot" >&2
    exit 1
  }
  [[ $project =~ ^ticketing-smoke-[0-9a-f]{16}$ ]] || {
    echo "stack-env self-test: invalid Compose project name: $project" >&2
    exit 1
  }

  if [ -n "${seen_roots[$slot]:-}" ]; then
    [ "${seen_projects[$slot]}" != "$project" ] || {
      echo "stack-env self-test: slot collision reused project $project" >&2
      exit 1
    }
    collision_found=true
    break
  fi
  seen_roots[$slot]="$checkout"
  seen_projects[$slot]="$project"
done

$collision_found || {
  echo "stack-env self-test: 41 identities did not produce a slot collision" >&2
  exit 1
}

# The gate starts these three projects together, even if their hashes
# would assign the same slot. No stack can reuse another project's ports.
read -r main_slot main_project < <(bash "$identity" --identity "$ROOT" smoke)
read -r slow_slot slow_project < <(bash "$identity" --identity "$ROOT" smoke-slow)
read -r service_slot service_project < <(bash "$identity" --identity "$ROOT" smoke-services)
if (( main_slot >= 40 || slow_slot < 40 || slow_slot >= 80 || service_slot < 10000 || service_slot >= 10040 )) ||
   [[ $main_project == "$slow_project" || $main_project == "$service_project" || $slow_project == "$service_project" ]]; then
  echo "stack-env self-test: parallel gate projects must use distinct names and port ranges" >&2
  exit 1
fi

# A developer's Stripe key or retention must not reach an isolated stack.
(
  export STRIPE_SECRET_KEY=probe-value PAYMENTS_STATUS_REPLAY_RETENTION=1h
  . "$identity" selftest
  failed=0
  [ "$STRIPE_SECRET_KEY" = fake ] || {
    echo "stack-env self-test: STRIPE_SECRET_KEY = $STRIPE_SECRET_KEY, want fake" >&2
    failed=1
  }
  [ "$PAYMENTS_STATUS_REPLAY_RETENTION" = 24h ] || {
    echo "stack-env self-test: PAYMENTS_STATUS_REPLAY_RETENTION = $PAYMENTS_STATUS_REPLAY_RETENTION, want 24h" >&2
    failed=1
  }
  exit "$failed"
)

echo "stack-env self-test: stable identity, collision isolation and pinned payment settings verified"
