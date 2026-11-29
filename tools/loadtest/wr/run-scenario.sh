#!/usr/bin/env bash
# pnpm load wr-<scenario> [extra k6 args]
#
# Runs one k6 scenario in Docker (grafana/k6, pinned) against the bench stack (run-stack.sh):
#   1. regenerates tokens.json (access tokens live 15 min) with TOKENS customers, from the stack's issuer;
#   2. samples CPU/memory of every process (docker stats + ps) every 2 s into results/<run>.resources.log;
#   3. runs k6 with --summary-export results/<run>.summary.json and --out json=results/<run>.json.gz;
#      wr-redis-failover also runs `pnpm dev:failover --flush` FAILOVER_AT_S seconds in;
#   4. runs analyze.mjs (post-hoc assertions: PG, per-second rates) → results/<run>.analysis.json.
#
# Env: K6_VUS, K6_DURATION (→ k6 -e VUS / DURATION, seconds), TOKENS, any WR_* / RATE / ... passed to k6
# with -e (see each scenario's header), K6_NET=compose (k6 joins the compose network and hits nginx
# directly instead of host.docker.internal:8080), WR_MAX_S (watchdog, default 1500 s).
set -uo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../.." && pwd)"
WR="$ROOT/tools/loadtest/wr"
RES="$WR/results"
export DOCKER_HOST="${DOCKER_HOST:-unix://$HOME/.orbstack/run/docker.sock}"
K6_IMAGE="${K6_IMAGE:-grafana/k6:0.54.0}"

name="${1:-}"; shift || true
name="${name#wr-}"
script="$WR/$name.js"
[[ -f "$script" ]] || { echo "usage: pnpm load wr-<prequeue-storm|open|steady|redeem-spike|hold-abuse|brake|redis-failover|checkout>" >&2; exit 2; }
[[ -s "$WR/.stack/pids" ]] || { echo "bench stack not running: tools/loadtest/wr/run-stack.sh" >&2; exit 2; }

case "$name" in
  prequeue-storm) def_tokens=$(( ${K6_VUS:-5000} + 100 )) ;;
  open) def_tokens=$(( ${K6_VUS:-5000} + ${K6_VUS:-5000} / 10 + 100 )) ;;
  steady) def_tokens=$(( ${K6_VUS:-10000} + 10 )) ;;
  checkout) def_tokens=1500 ;; # one customer per iteration: CAPACITY / QTY + the sold-out tail
  *) def_tokens=40000 ;;
esac
TOKENS="${TOKENS:-$def_tokens}"

mkdir -p "$RES"
run="$name-$(date +%Y%m%d-%H%M%S)${RUN_TAG:+-$RUN_TAG}"
echo "== run $run (tokens $TOKENS)"
# token issuer of the running stack (run-stack.sh: identity :4021) and the api's own listener (backoffice setup)
if [[ -z "${IDENTITY_URL:-}" && -f "$WR/.stack/env" ]]; then IDENTITY_URL="$(sed -n 's/^IDENTITY_URL=//p' "$WR/.stack/env")"; fi
if [[ -z "${API:-}" && -f "$WR/.stack/env" ]]; then API="$(sed -n 's/^API=//p' "$WR/.stack/env")"; export API; fi
(cd "$ROOT" && IDENTITY_URL="${IDENTITY_URL:-http://127.0.0.1:4021}" npx tsx "$WR/gen-tokens.ts" "$TOKENS") || exit 1

# --- resource sampler ---
pids=$(awk '{print $1}' "$WR/.stack/pids" | paste -sd, -)
(
  while true; do
    ts=$(date +%s)
    docker stats --no-stream --format "$ts docker {{.Name}} cpu={{.CPUPerc}} mem={{.MemUsage}}" 2>/dev/null
    ps -o pid=,pcpu=,rss= -p "$pids" 2>/dev/null | while read -r p c r; do
      echo "$ts ps $(awk -v p="$p" '$1==p{print $2}' "$WR/.stack/pids") cpu=$c% rss=$((r / 1024))MiB"
    done
    sleep 2
  done
) >"$RES/$run.resources.log" 2>&1 &
sampler=$!

# --- k6 ---
k6env=()
for v in $(env | grep -E '^(WR_|RATE|HOLD_RATE|CAPACITY|BUCKETS|QTY|PAY=|API=|CUSTOMERS|HOLD_P95_MS|MAX_DURATION|RAMP_S|DURATION_S|POLL_S|PER_VU|LATE|OPEN_AT_S|BOT_|FAILOVER_AT_S|INJECT_|PHASE_S|WARM_S|SETTLE_S|CHECK_N|MAX_ACTIVE|TOKEN_OFFSET)' | cut -d= -f1); do
  k6env+=(-e "$v=${!v}")
done
[[ -n "${K6_VUS:-}" ]] && k6env+=(-e "VUS=$K6_VUS")
[[ -n "${K6_DURATION:-}" ]] && k6env+=(-e "DURATION=$K6_DURATION")
INTERNAL_TOKEN="${INTERNAL_TOKEN:-$(grep -h '^INTERNAL_TOKEN=' "$ROOT/.env.local" "$ROOT/.env.example" 2>/dev/null | tail -1 | cut -d= -f2-)}"
k6env+=(-e "INTERNAL_TOKEN=$INTERNAL_TOKEN")

net=(--add-host=host.docker.internal:host-gateway)
base="http://host.docker.internal:8080"
if [[ "${K6_NET:-}" == "compose" ]]; then
  net+=(--network dticket_default)
  base="http://nginx"
fi

started=$(date +%s)
docker run --rm -i --name "k6-$run" --label dticket.loadtest=wr "${net[@]}" \
  --ulimit nofile=200000:200000 \
  -v "$WR:/scripts" -e BASE="$base" -e QUEUE=http://host.docker.internal:3000 "${k6env[@]}" \
  "$K6_IMAGE" run --quiet \
  --summary-export "/scripts/results/$run.summary.json" \
  --out "json=/scripts/results/$run.json.gz" \
  "$@" "/scripts/$name.js" >"$RES/$run.k6.log" 2>&1 &
k6pid=$!

# watchdog (ruling 11: kill a run that hangs well past its plan)
( sleep "${WR_MAX_S:-1500}"; docker rm -f "k6-$run" >/dev/null 2>&1 && echo "WATCHDOG: k6-$run killed after ${WR_MAX_S:-1500}s" >>"$RES/$run.k6.log" ) &
watchdog=$!

if [[ "$name" == "redis-failover" ]]; then
  at="${FAILOVER_AT_S:-90}"
  ( sleep "$at"; cd "$ROOT" && { echo "$(date +%s) FAILOVER: pnpm dev:failover --flush"; pnpm -s dev:failover --flush; } >>"$RES/$run.failover.log" 2>&1 ) &
fi

wait "$k6pid"; rc=$?
kill "$watchdog" "$sampler" 2>/dev/null
wait 2>/dev/null
echo "== k6 exit $rc after $(( $(date +%s) - started )) s"
tail -n 120 "$RES/$run.k6.log" | grep -v '^\s*$' | tail -n 80

(cd "$ROOT" && node "$WR/analyze.mjs" "$name" "$RES/$run") || echo "analyze failed"
echo "== results: $RES/$run.{summary.json,json.gz,k6.log,resources.log,analysis.json}"
exit "$rc"
