#!/usr/bin/env bash
# Deletes ALL data of one local Compose project, then starts this checkout on empty volumes. There is no backup.
# With --no-start it starts nothing: use that before a start from an older checkout, which does not have this script.
# When to use it: docs/development.md, "Commerce and Inventory on kept data (TKT-699)".
set -euo pipefail
cd "$(dirname "$0")/.."
usage() { echo "usage: scripts/recreate-stack.sh <compose project> [--no-start]" >&2; exit 2; }
if [ $# -lt 1 ] || [ $# -gt 2 ] || [ -z "$1" ]; then usage; fi
if [ $# -eq 2 ] && [ "$2" != "--no-start" ]; then usage; fi
project=$1
files=(-f compose.yaml -f compose.direct-ports.yaml)
# The explicit project wins over COMPOSE_PROJECT_NAME and over the name in compose.yaml.
compose() { docker compose -p "$project" "${files[@]}" "$@"; }

./scripts/env-bootstrap.sh
# The project that `make up` of this checkout uses: COMPOSE_PROJECT_NAME of the environment or of .env can change it. This
# script deletes only that project, so that the next ordinary start uses the volumes that it checked.
config=$(docker compose "${files[@]}" config --no-interpolate) ||
  { echo "STOP: Docker Compose could not read the project of this checkout, so nothing was deleted." >&2; exit 1; }
if ! [[ $config =~ ^name:\ \"?([a-z0-9_-]+)\"?$'\n' ]]; then
  echo "STOP: the output of Docker Compose has no project name, so nothing was deleted." >&2
  exit 1
fi
if [ "${BASH_REMATCH[1]}" != "$project" ]; then
  echo "STOP: this checkout uses the Compose project ${BASH_REMATCH[1]}, and the argument is $project, so nothing was deleted. Correct the argument or COMPOSE_PROJECT_NAME." >&2
  exit 1
fi

compose down -v
# A teardown can succeed and keep a volume that another container uses. Bash compares the names itself: when a tool such as
# grep fails, its status looks like "not found".
volumes=$(docker volume ls -q)
for name in pgdata natsdata; do
  if [[ $'\n'$volumes$'\n' == *$'\n'"${project}_$name"$'\n'* ]]; then
    echo "STOP: volume ${project}_$name still exists, so nothing was started. Remove the container that uses it and run this command again." >&2
    exit 1
  fi
done
if [ $# -eq 2 ]; then
  echo "The volumes of $project are gone, and nothing was started."
  exit 0
fi
compose up -d --build --wait
