#!/usr/bin/env bash
# Deletes ALL data of one local Compose project, then starts this checkout on empty volumes. There is no backup.
# When to use it: docs/development.md, "Commerce and Inventory on kept data (TKT-699)".
set -euo pipefail
cd "$(dirname "$0")/.."
project=${1:?usage: scripts/recreate-stack.sh <compose project>}
# The explicit project wins over COMPOSE_PROJECT_NAME and over the name in compose.yaml.
compose() { docker compose -p "$project" -f compose.yaml -f compose.direct-ports.yaml "$@"; }

./scripts/env-bootstrap.sh
compose down -v
# A teardown can succeed and keep a volume that another container uses.
volumes=$(docker volume ls -q)
for name in pgdata natsdata; do
  if grep -Fqx "${project}_$name" <<<"$volumes"; then
    echo "STOP: volume ${project}_$name still exists, so nothing was started. Remove the container that uses it and run this command again." >&2
    exit 1
  fi
done
compose up -d --build --wait
