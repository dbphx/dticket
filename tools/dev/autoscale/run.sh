#!/usr/bin/env bash
# pnpm dev:autoscale: simulated buyers (k6, tools/loadtest/journey/journey.js) against the dev-hpa stack on OrbStack's
# Kubernetes; records the HPA / pod counts every 10 s while load goes 100 -> 1000 -> 3000 VU; after k6 ends waits (at most
# SCALEDOWN_WAIT_S, default 600) for every HPA to be back at 1 pod; then checks the data (verify.mjs) and prints a summary.
# Starts the stack with `pnpm dev:k8s:up` and stops it with `pnpm dev:k8s:down` at the end (KEEP_UP=1 leaves it up).
# Never touches compose: no container stopped, nothing flushed. Results: tools/dev/autoscale/results/<timestamp>/.
# Exit code 0 only when every criterion holds (gate.mjs: pods, data, k6); otherwise 1.
# Knobs (env): VU1 VU2 VU3 (100/1000/3000), STAGE_S (180), DOWN_S (120), CAPACITY (12000), QTY (2), SCALEDOWN_WAIT_S.
set -euo pipefail
cd "$(dirname "$0")/../../.."

CTX=orbstack
NS=dticket
HERE=tools/dev/autoscale
STAMP=$(date +%Y%m%d-%H%M%S)
OUT="$HERE/results/$STAMP"
mkdir -p "$OUT"
OUT_ABS="$(pwd)/$OUT"
k() { kubectl --context "$CTX" "$@"; }
pg_commerce() { docker exec dticket-full-pg-commerce-1 psql -U dticket -d commerce -At -c "$1"; } # commerce's own database
log() { echo "[autoscale $(date +%H:%M:%S)] $*"; }

[ "${APP_ENV:-}" != production ] && [ "${NODE_ENV:-}" != production ] || { echo "dev:autoscale refuses to run in production" >&2; exit 1; }
SAMPLER_PID=""; SESSION=""
cleanup() {
  [ -z "$SAMPLER_PID" ] || { kill "$SAMPLER_PID" 2>/dev/null; wait "$SAMPLER_PID" 2>/dev/null; } || true
  if [ -n "$SESSION" ]; then node "$HERE/prep.mjs" end "$SESSION" >/dev/null 2>&1 || true; SESSION=""; fi
  if [ "${KEEP_UP:-0}" != 1 ]; then log "pnpm dev:k8s:down"; bash "$HERE/down.sh" || true; fi
}
trap cleanup EXIT

bash "$HERE/up.sh"
# OrbStack publishes the LoadBalancer ports a little after the rollout: wait until the gateway and the facade answer
for u in http://localhost:18080/wr/v1/status http://localhost:18081/admin/v1/waiting-room/sessions http://localhost:14020/dev/token; do
  for i in $(seq 1 60); do
    code=$(curl -s -o /dev/null -m 3 -w '%{http_code}' -H 'x-dev-staff: 00000000-0000-4000-8000-00000000b001' "$u" || true)
    [ "$code" != 000 ] && break
    sleep 2
  done
  [ "$code" != 000 ] || { echo "dev:autoscale: $u not reachable" >&2; exit 1; }
done
ORDERS_BEFORE=$(pg_commerce 'SELECT count(*) FROM commerce.orders')
log "commerce.orders before: $ORDERS_BEFORE"

PREP=$(node "$HERE/prep.mjs")
echo "$PREP" > "$OUT/run.json"
SESSION=$(node -p "JSON.parse(process.argv[1]).sessionId" "$PREP")
SLUG=$(node -p "JSON.parse(process.argv[1]).slug" "$PREP")
SHOW_ID=$(node -p "JSON.parse(process.argv[1]).showId" "$PREP")
TT_ID=$(node -p "JSON.parse(process.argv[1]).ttId" "$PREP")
CAPACITY=$(node -p "JSON.parse(process.argv[1]).capacity" "$PREP")
log "event $SLUG show $SHOW_ID capacity $CAPACITY session $SESSION"

# HPA sampler: ts_epoch,service,currentReplicas,desiredReplicas,cpu% ; plus the readable kubectl output
echo "ts,service,current,desired,cpu" > "$OUT/hpa.csv"
(
  while :; do
    now=$(date +%s)
    k -n "$NS" get hpa -o jsonpath='{range .items[*]}{.metadata.name},{.status.currentReplicas},{.status.desiredReplicas},{.status.currentMetrics[0].resource.current.averageUtilization}{"\n"}{end}' 2>/dev/null \
      | awk -F, -v t="$now" 'NF>=3 {print t","$1","$2","$3","$4}' >> "$OUT/hpa.csv" || true
    { echo "--- $(date +%H:%M:%S)"; k -n "$NS" get hpa --no-headers 2>/dev/null || true; k -n "$NS" top pods --no-headers 2>/dev/null || true; } >> "$OUT/hpa.log"
    sleep 10
  done
) &
SAMPLER_PID=$!

# the gateway from the k6 container: OrbStack's host.orb.internal reaches the LoadBalancer's published ports
log "k6 start (VU ${VU1:-100}/${VU2:-1000}/${VU3:-3000}, ${STAGE_S:-180}s per step, ${DOWN_S:-120}s down)"
K6_START=$(date +%s)
set +e
docker run --rm --ulimit nofile=1048576:1048576 -v "$(pwd)/tools/loadtest/journey:/scripts:ro" -v "$OUT_ABS:/out" \
  -e BASE=http://host.orb.internal:18080 -e FACADE=http://host.orb.internal:14020 -e SLUG="$SLUG" -e SHOW_ID="$SHOW_ID" -e TT_ID="$TT_ID" \
  -e VU1="${VU1:-100}" -e VU2="${VU2:-1000}" -e VU3="${VU3:-3000}" -e STAGE_S="${STAGE_S:-180}" -e DOWN_S="${DOWN_S:-120}" -e QTY="${QTY:-2}" \
  grafana/k6:0.54.0 run --quiet /scripts/journey.js 2>&1 | tee "$OUT/k6.log"
K6_RC=${PIPESTATUS[0]}
set -e
echo "$K6_RC" > "$OUT/k6.rc"
K6_END=$(date +%s)
log "k6 finished rc=$K6_RC after $((K6_END - K6_START))s"
node "$HERE/prep.mjs" end "$SESSION" >/dev/null 2>&1 || true; SESSION=""

# every HPA back to 1 pod?
WAIT=${SCALEDOWN_WAIT_S:-600}
MAXCUR=unknown
log "waiting up to ${WAIT}s for every HPA to be back at 1 pod"
while [ $(( $(date +%s) - K6_END )) -lt "$WAIT" ]; do
  MAXCUR=$(k -n "$NS" get hpa -o jsonpath='{range .items[*]}{.status.currentReplicas}{"\n"}{end}' | sort -n | tail -1)
  [ "$MAXCUR" = 1 ] && break
  sleep 10
done
sleep 12   # one more sample at the end
kill "$SAMPLER_PID" 2>/dev/null || true; wait "$SAMPLER_PID" 2>/dev/null || true; SAMPLER_PID=""
BACK1=$(( $(date +%s) - K6_END ))

log "data checks"
set +e
node "$HERE/verify.mjs" "$OUT/run.json" "$OUT/verify.json"
VERIFY_RC=$?
set -e
ORDERS_AFTER=$(node -p "JSON.parse(require('fs').readFileSync('$OUT/verify.json','utf8')).ordersTotalAfter")

echo
echo "=== dev:autoscale $STAMP ==="
echo "k6 end: HPA back at 1 pod after ${BACK1}s (limit ${WAIT}s)"
node "$HERE/summarize.mjs" "$OUT/hpa.csv" "$K6_END" "$OUT/pods.json"
grep -h K6_BRIEF "$OUT/k6.log" || true
node -e "const v=JSON.parse(require('fs').readFileSync('$OUT/verify.json','utf8'));console.log('tickets sold',v.ticketsSold+'/'+v.capacity,'| paid items',v.paidItems,'| issued',v.ticketsIssued,'| held',v.held,'| pending orders',v.pendingOrders);console.log('orders by status',JSON.stringify(v.ordersByStatus));console.log('invariant violations',v.violationCount);v.violations.slice(0,10).forEach(x=>console.log('  '+x))"
echo "commerce.orders before $ORDERS_BEFORE after $ORDERS_AFTER"
echo "results: $OUT"
echo
log "pass gate"
set +e
node "$HERE/gate.mjs" "$OUT" "$WAIT"
GATE_RC=$?
set -e
[ "$VERIFY_RC" = 0 ] || GATE_RC=1
exit "$GATE_RC"
