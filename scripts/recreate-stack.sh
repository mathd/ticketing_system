#!/usr/bin/env bash
# Deletes ALL data of one local Compose project, then starts a checkout on empty volumes. There is no backup.
# It starts its own checkout, or with --start-in another one, for example an older one that does not have this script.
# When to use it: docs/development.md, "Commerce and Inventory on kept data (TKT-699)".
set -euo pipefail
usage() { echo "usage: scripts/recreate-stack.sh <compose project> [--start-in <checkout>]" >&2; exit 2; }
stop() { echo "STOP: $1" >&2; exit 1; }
checkout=$(dirname "$0")/..
case $# in
  1) ;;
  # cd reads a lone "-" as the previous directory, which can be another checkout. "./-" is a directory with that name.
  3) if [ "$2" != "--start-in" ] || [ -z "$3" ] || [ "$3" = "-" ]; then usage; fi; checkout=$3 ;;
  *) usage ;;
esac
project=$1
case $project in '' | -*) usage ;; esac
CDPATH="" cd -- "$checkout"
files=(-f compose.yaml -f compose.direct-ports.yaml)
# The explicit project wins over COMPOSE_PROJECT_NAME and over the name in compose.yaml.
compose() { docker compose -p "$project" "${files[@]}" "$@"; }

# The project that `make up` of this checkout uses must be the argument: COMPOSE_PROJECT_NAME of the environment or of .env
# can change it. So the next ordinary start uses the volumes that this script checked.
check_project() {
  local config
  config=$(docker compose "${files[@]}" config --no-interpolate) ||
    stop "Docker Compose could not read the project of $PWD, so nothing was deleted."
  [[ $config =~ ^name:\ \"?([a-z0-9_-]+)\"?$'\n' ]] ||
    stop "the output of Docker Compose has no project name for $PWD, so nothing was deleted."
  [ "${BASH_REMATCH[1]}" = "$project" ] ||
    stop "$PWD uses the Compose project ${BASH_REMATCH[1]}, and the argument is $project, so nothing was deleted. Correct the argument or COMPOSE_PROJECT_NAME."
}
# Each docker command reads the context again, so a change of the context selects another daemon with other data.
daemon_id() { docker info --format '{{.ID}}'; }
check_daemon() {
  local now
  now=$(daemon_id) || stop "the Docker daemon did not give its ID, so $1."
  [ "$now" = "$daemon" ] || stop "the Docker daemon is now '$now' and was '$daemon', so $1."
}

daemon=$(daemon_id) || stop "the Docker daemon did not give its ID, so nothing was deleted."
[ -n "$daemon" ] || stop "the Docker daemon has no ID, so nothing was deleted."
# Two times: the bootstrap writes .env, and a failure there can lose COMPOSE_PROJECT_NAME (TKT-731).
check_project
./scripts/env-bootstrap.sh
check_project
# The build comes before the teardown: a failed build deletes nothing, and the start follows the volume check at once.
compose build

check_daemon "nothing was deleted"
echo "Deleting all data of the Compose project $project on the Docker daemon $daemon, to start $PWD."
# An orphan, such as a container of `docker compose run`, could write to the new databases.
compose down -v --remove-orphans
# A teardown can succeed and keep a volume that another container uses. Bash compares the names itself: when a tool such as
# grep fails, its status looks like "not found".
volumes=$(docker volume ls -q)
for name in pgdata natsdata; do
  if [[ $'\n'$volumes$'\n' == *$'\n'"${project}_$name"$'\n'* ]]; then
    stop "volume ${project}_$name exists, so nothing was started. A container of another project uses it, or something made it again. Correct that and run this command again."
  fi
done
check_daemon "nothing was started. Run this command again"
compose up -d --wait
