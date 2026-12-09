#!/usr/bin/env bash
# guard.sh <project>: refuses to bring up the database-per-service compose stack (GO-API-147) for a compose project
# whose legacy monolith database still holds the live data. Run first by every script that starts the stack
# (package.json full:up, full:up:scale, dev, dev:k8s:up, e2e:chaos, e2e:scale; tools/loadtest/wr/run-stack.sh).
#
#   <project>-postgres-1 absent                               → pass (fresh clone, or the archive was retired)
#   running, database dticket default_transaction_read_only=on → pass (the cutover switched it: spec §6.1 step 7)
#   running, not read-only                                     → refuse: the data has not been copied yet
#   stopped (the flag cannot be read)                          → pass only when the cutover left its marker
#                                                                .dev/db-split/<project>.switched; else refuse
#
# Reads only: docker inspect, and `SHOW` through psql in the running legacy container. Never starts, stops or
# changes a container. DOCKER overrides the docker binary (tests).
set -euo pipefail
project=${1:?usage: guard.sh <compose project>}
docker=${DOCKER:-docker}
c="$project-postgres-1"
root="$(cd "$(dirname "$0")/../../.." && pwd)"
marker="$root/.dev/db-split/$project.switched"
how="run the cutover first: tools/dev/db-split/split.sh -p $project (tools/dev/db-split/README.md)"

running=$("$docker" inspect -f '{{.State.Running}}' "$c" 2>/dev/null) || exit 0
if [ "$running" = true ]; then
  ro=$("$docker" exec "$c" psql -U dticket -d dticket -Atc 'SHOW default_transaction_read_only' 2>/dev/null) || ro=unknown
  [ "$ro" = on ] && exit 0
  echo "db-split guard: $c holds the live data (database dticket default_transaction_read_only=$ro, not on):" \
    "the per-service stack would start on empty databases. $how" >&2
  exit 1
fi
[ -f "$marker" ] && exit 0
echo "db-split guard: $c exists but is stopped, so its read-only flag cannot be read. If it still holds the live" \
  "data, $how. If the cutover already switched it, start it (docker start $c; read-only, safe) and retry, or" \
  "restore the marker the cutover writes: $marker" >&2
exit 1
