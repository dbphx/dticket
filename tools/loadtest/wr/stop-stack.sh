#!/usr/bin/env bash
# Stops the bench stack started by run-stack.sh: the Go services (SIGTERM, then SIGKILL after 15 s),
# any k6 container still running, and the docker compose services (stop: never down, which would remove the
# network the stopped legacy postgres of project dticket references; tools/dev/db-split/README.md).
# KEEP_DOCKER=1 keeps the pg-* instances/redis/nginx up (e.g. to inspect PG after a run).
set -uo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../.." && pwd)"
WR="$ROOT/tools/loadtest/wr"
STACK="$WR/.stack"
export DOCKER_HOST="${DOCKER_HOST:-unix://$HOME/.orbstack/run/docker.sock}"

if [[ -f "$STACK/pids" ]]; then
  while read -r pid name; do
    if kill -0 "$pid" 2>/dev/null; then kill -TERM "$pid" && echo "TERM $name ($pid)"; fi
  done <"$STACK/pids"
  for _ in $(seq 1 30); do
    alive=0
    while read -r pid _; do kill -0 "$pid" 2>/dev/null && alive=1; done <"$STACK/pids"
    [[ $alive == 0 ]] && break
    sleep 0.5
  done
  while read -r pid name; do
    if kill -0 "$pid" 2>/dev/null; then kill -KILL "$pid" && echo "KILL $name ($pid)"; fi
  done <"$STACK/pids"
  rm -f "$STACK/pids"
fi
rm -f "$STACK/env"

# k6 containers started by run-scenario.sh carry this label
ids=$(docker ps -q --filter label=dticket.loadtest=wr)
[[ -n "$ids" ]] && docker rm -f $ids >/dev/null && echo "removed k6 container(s)"

if [[ "${KEEP_DOCKER:-0}" != "1" ]]; then
  docker compose -f "$ROOT/docker-compose.yml" -f "$WR/docker-compose.bench.yml" --profile dev stop # nginx: profile dev
fi
echo "bench stack stopped"
