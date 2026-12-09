#!/usr/bin/env bash
# wr-stress runner against the RUNNING compose stack (`pnpm full:up`, project dticket-full): no bench stack of its
# own (tools/loadtest/wr/run-stack.sh binds :8080 / :3000 too and must not run beside it).
#
#   tools/loadtest/wr-stress/run.sh <scenario.js> [k6 args]      env passed to k6: Q SHOW_ID TT_ID SID and any of
#                                                               VUS N RATE DUR POLL_S … (see each scenario's header)
# Writes results/<run>.{k6.log,summary.json,json.gz,res.log,stats.log,analysis.txt}. res.log samples every 2 s: docker stats
# of the compose containers, Redis INFO (clients, ops/s, memory, rejected connections), pg_stat_activity by state
# and the queue's /live counters (SID set).
set -uo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../.." && pwd)"
DIR="$ROOT/tools/loadtest/wr-stress"
RES="$DIR/results"
mkdir -p "$RES"
script="${1:?usage: run.sh <scenario.js> [k6 args]}"; shift
name="$(basename "$script" .js)"
run="$name-$(date +%Y%m%d-%H%M%S)${RUN_TAG:+-$RUN_TAG}"
K6_IMAGE="${K6_IMAGE:-grafana/k6:0.54.0}"
REDIS=(docker exec dticket-full-redis-1 redis-cli --tls --cacert /tls/ca.pem -a "${REDIS_PASSWORD:-dticket-redis-dev}" --no-auth-warning)
# the backends of every service database, per instance (database per service, GO-API-147)
PG_INSTANCES=(pg-commerce pg-wrcat pg-core)

(
  while true; do
    ts=$(date +%s)
    docker stats --no-stream --format "$ts stats {{.Name}} cpu={{.CPUPerc}} mem={{.MemUsage}}" $(docker ps --filter name=dticket-full -q) 2>/dev/null
  done
) >"$RES/$run.stats.log" 2>&1 &
statsampler=$!
(
  while true; do
    ts=$(date +%s)
    if [[ -n "${Q:-}" ]]; then # the queue's own counters, straight from Redis (maxActive check: zcard active)
      echo "$ts q active=$("${REDIS[@]}" zcard "wr:$Q:active" 2>/dev/null) serving=$("${REDIS[@]}" get "wr:$Q:serving" 2>/dev/null) issued=$("${REDIS[@]}" get "wr:$Q:issued" 2>/dev/null) leader=$("${REDIS[@]}" get "wr:$Q:leader" 2>/dev/null) state=$("${REDIS[@]}" hget "wr:$Q:cfg" state 2>/dev/null) brake=$("${REDIS[@]}" hget "wr:$Q:cfg" brakeFactor 2>/dev/null) stats[$((ts-1))]=$("${REDIS[@]}" hgetall "wr:$Q:stats:$((ts-1))" 2>/dev/null | paste -sd, -)"
    fi
    "${REDIS[@]}" info all 2>/dev/null | tr -d '\r' | grep -E '^(connected_clients|blocked_clients|instantaneous_ops_per_sec|used_memory_human|rejected_connections|total_commands_processed|evicted_keys|used_cpu_sys|used_cpu_user):' | sed "s/^/$ts redis /"
    for inst in "${PG_INSTANCES[@]}"; do
      docker exec "dticket-full-$inst-1" psql -U dticket -d postgres -X -A -t -F' ' \
        -c "select '$ts pg $inst', datname, usename, coalesce(state,'-'), count(*) from pg_stat_activity where datname is not null and datname <> 'postgres' group by 2,3,4 order by 2,3,4" 2>/dev/null
    done
    # pgbouncer pools: clients waiting for a server connection and the longest wait (svc_waitingroom is shared by
    # every queue-http / queue-controller on this data layer, the k8s dev stack's too)
    docker exec -e PGPASSWORD=dticket dticket-full-pg-commerce-1 psql -h pgbouncer -p 6432 -U dticket -d pgbouncer -X -A -t -F' ' -c 'SHOW POOLS' 2>/dev/null \
      | awk -v ts="$ts" '$2 ~ /^svc_(waitingroom|commerce)$/ {print ts, "pgb", $2, "cl_active=" $3, "cl_waiting=" $4, "sv_active=" $7, "sv_idle=" $10, "maxwait_s=" $14 "." sprintf("%06d", $15)}'
    if [[ -n "${SID:-}" ]]; then
      curl -s -m 2 -H 'x-dev-staff: 00000000-0000-4000-8000-00000000b001' "http://127.0.0.1:3000/admin/v1/waiting-room/sessions/$SID/live" \
        | sed "s/^/$ts live /"; echo
    fi
    sleep 2
  done
) >"$RES/$run.res.log" 2>&1 &
sampler=$!
trap 'kill $sampler $statsampler 2>/dev/null' EXIT

k6env=()
for v in $(env | grep -E '^(Q|SHOW_ID|TT_ID|SID|VUS|N|RATE|DUR|POLL_S|TOKEN_OFFSET|TOKENS_FILE|BOTS|REAL|SPAM|BUYERS|SPAM_SLEEP_MS|STATUS_RPS|ME_RPS|ME_S|ORDERED|START|HOLD|MODE|OPEN_AT_S|MAX_WAIT_S|PER_IP|HOLD|ORDER|KEEP|STEP|INTERNAL_TOKEN|EXTRA)=' | cut -d= -f1); do
  k6env+=(-e "$v=${!v}")
done
echo "== run $run"
started=$(date +%s)
docker run --rm -i --name "k6-$run" --label dticket.loadtest=wr-stress --add-host=host.docker.internal:host-gateway \
  --ulimit nofile=200000:200000 -v "$DIR:/scripts" -w /scripts "${k6env[@]}" "$K6_IMAGE" run --quiet \
  --summary-export "/scripts/results/$run.summary.json" --out "json=/scripts/results/$run.json.gz" \
  "$@" "/scripts/$name.js" >"$RES/$run.k6.log" 2>&1
rc=$?
echo "== k6 exit $rc after $(( $(date +%s) - started )) s"
grep -v '^\s*$' "$RES/$run.k6.log" | tail -n 60
node "$DIR/analyze.mjs" "$RES/$run.json.gz" | tee "$RES/$run.analysis.txt"
echo "== results: $RES/$run.*"
exit $rc
