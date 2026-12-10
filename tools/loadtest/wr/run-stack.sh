#!/usr/bin/env bash
# Starts the load-test ("bench") stack: pg-commerce / pg-wrcat / pg-core + pgbouncer (:6432, the svc_* DSNs of .env.example) + redis + kafka (+ kafka-init topics) + nginx (bench config) in docker, then the Go
# services: queue-http :3000 and :3001 and one queue-controller (backend/bin/queue), identity :4021 (backend/bin/identity:
# the buyer tokens through POST /dev/token, the JWKS the api and the queue verify, gRPC :9021, health :9121;
# IDENTITY_DATABASE_URL from .env.example, role svc_identity), catalog :4022 (backend/bin/catalog: the public
# catalog, the backoffice API the k6 setup creates its event with, gRPC :9022, health :9122; CATALOG_DATABASE_URL,
# role svc_catalog), commerce :4023 (backend/bin/commerce: orders, payments, gRPC :9023, health :9020;
# COMMERCE_DATABASE_URL, role svc_commerce) and ticketing (backend/bin/ticketing,
# :4024 (/v1/me/tickets) + health :9124: tickets from order.paid; TICKETING_DATABASE_URL from .env.example, role svc_ticketing) and
# notification (backend/bin/notification, :4025 + health :9125: the ticket e-mail from tickets.issued;
# NOTIFICATION_DATABASE_URL from .env.example, role svc_notification; commerce's gRPC :9023 for resends).
# APP_ENV=development (the queue's mock adapters need it), LOG_LEVEL=warn.
# PIDs go to tools/loadtest/wr/.stack/pids, logs to tools/loadtest/wr/results/logs/.
# Stop everything with tools/loadtest/wr/stop-stack.sh.
# WR_HTTP_PORTS (default "3000 3001") picks the replicas' ports; nginx's queue_http upstream follows it. The
# start refuses when one of the host ports is taken and fails when a started process has died (stack-lib.sh).
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../.." && pwd)"
WR="$ROOT/tools/loadtest/wr"
STACK="$WR/.stack"
LOGS="$WR/results/logs"
export DOCKER_HOST="${DOCKER_HOST:-unix://$HOME/.orbstack/run/docker.sock}"
COMPOSE=(docker compose -f "$ROOT/docker-compose.yml" -f "$WR/docker-compose.bench.yml" --profile dev) # nginx: profile dev
HTTP_PORTS="${WR_HTTP_PORTS:-3000 3001}"

cd "$ROOT"
# compose project dticket (no -p, the repo directory): never start it over a legacy database with live data
bash "$ROOT/tools/dev/db-split/guard.sh" dticket
mkdir -p "$STACK" "$LOGS"
if [[ -s "$STACK/pids" ]]; then
  echo "bench stack already running ($STACK/pids exists); run stop-stack.sh first" >&2
  exit 1
fi
source "$WR/stack-lib.sh"
# the host processes' ports (queue-http public + internal, catalog and commerce public + internal + gRPC): a replica that cannot bind
# exits, and whatever already holds the port would serve its share of nginx's upstream
host_ports=()
for p in $HTTP_PORTS; do host_ports+=("$p" "$((p + 90))"); done
ports_free "${host_ports[@]}" 4021 9021 9121 4022 9022 9122 4023 9020 9023 4024 9124 4025 9125 || exit 1
# nginx's queue_http upstream = the replicas started here (WR_HTTP_PORTS), not a fixed :3000/:3001
upstream_conf "$WR/nginx.bench.conf" $HTTP_PORTS >"$STACK/nginx.bench.conf"
export WR_NGINX_CONF="$STACK/nginx.bench.conf"

echo "== keys, build"
pnpm -s keys:dev >/dev/null
pnpm -s build >/dev/null              # turbo build (waiting-page dist served by nginx)
# SKIP_BUILD=1 skips the go build (A/B runs); BIN_DIR (default backend/bin) is where the binaries are started from
if [[ -z "${SKIP_BUILD:-}" ]]; then
  (cd "$ROOT/backend" && go build -o bin/ ./cmd/queue ./cmd/identity ./cmd/catalog ./cmd/commerce ./cmd/ticketing ./cmd/notification)   # → backend/bin/{queue,identity,catalog,commerce,ticketing,notification}
fi

echo "== docker (pg-commerce, pg-wrcat, pg-core, pgbouncer, redis, kafka + topics, nginx bench config)"
"${COMPOSE[@]}" up -d --wait --force-recreate nginx pg-commerce pg-wrcat pg-core pgbouncer redis kafka
"${COMPOSE[@]}" run --build --rm kafka-init   # topics (idempotent; --build: the topic table is compiled in)
pnpm -s db:seed   # migrations + the dev seed (the show / ticket type the order scenarios buy)

export NODE_ENV=development APP_ENV=development LOG_LEVEL=warn
# identity issues buyer tokens (IDENTITY_DEV=1 for POST /dev/token, from .env.local); the api / queue verify
# them through identity's JWKS (:4021, overriding an older .env.local's :4020). API is the backoffice the k6
# setup creates its event through: catalog's own listener (:4022)
echo "IDENTITY_URL=http://127.0.0.1:4021" >"$STACK/env"
echo "API=http://host.docker.internal:4022" >>"$STACK/env"
export IDENTITY_JWKS_URL=http://localhost:4021/v1/auth/.well-known/jwks.json IDENTITY_GRPC=localhost:9021

start_go() { # binary, name, env... (the Go binaries load .env.example/.env/.env.local themselves with -envfile)
  local bin="$1" name="$2"; shift 2
  env "$@" "${BIN_DIR:-$ROOT/backend/bin}/$bin" -envfile -root "$ROOT" >"$LOGS/$name.log" 2>&1 </dev/null &
  echo "$! $name" >>"$STACK/pids"
}

echo "== services"
for p in $HTTP_PORTS; do
  # each replica's internal listener (/readyz, /metrics) on its own port: 3090, 3091, ...
  start_go queue "queue-http-$p" WR_ROLE=http PORT="$p" QUEUE_HTTP_PORT="$p" WR_HTTP_INTERNAL_ADDR=":$((p + 90))"
done
start_go queue queue-controller WR_ROLE=controller
start_go identity identity IDENTITY_HTTP_ADDR=:4021 IDENTITY_GRPC_ADDR=:9021 IDENTITY_INTERNAL_ADDR=:9121
start_go catalog catalog CATALOG_HTTP_ADDR=:4022 CATALOG_GRPC_ADDR=:9022 CATALOG_INTERNAL_ADDR=:9122
start_go commerce commerce API_PORT=4023
start_go ticketing ticketing TICKETING_HTTP_ADDR=:4024 TICKETING_INTERNAL_ADDR=:9124
start_go notification notification NOTIFICATION_HTTP_ADDR=:4025 NOTIFICATION_INTERNAL_ADDR=:9125

wait_http() { # url, label
  for _ in $(seq 1 60); do
    if curl -fsS -o /dev/null "$1" 2>/dev/null; then echo "   up: $2"; return 0; fi
    sleep 0.5
  done
  echo "!! $2 did not come up ($1); see $LOGS" >&2
  return 1
}
for p in $HTTP_PORTS; do wait_http "http://127.0.0.1:$p/wr/v1/.well-known/jwks.json" "queue-http :$p"; done
wait_http http://127.0.0.1:8080/wr/v1/status "nginx :8080 → queue-http"
wait_http http://127.0.0.1:4021/v1/auth/.well-known/jwks.json "identity :4021"
wait_http http://127.0.0.1:9121/readyz "identity internal :9121"
wait_http http://127.0.0.1:4022/healthz "catalog :4022"
wait_http http://127.0.0.1:4023/healthz "commerce :4023"
wait_http http://127.0.0.1:9124/readyz "ticketing internal :9124"
wait_http http://127.0.0.1:9125/readyz "notification :9125"
sleep 2
grep -q "controller.* started" "$LOGS/queue-controller.log" && echo "   up: queue-controller"
# every process still running (one that died on a bind error leaves its port to whoever answered wait_http)
pids_alive "$STACK/pids" || { echo "!! see $LOGS; stop with stop-stack.sh" >&2; exit 1; }

echo "== bench stack running"
cat "$STACK/pids"
