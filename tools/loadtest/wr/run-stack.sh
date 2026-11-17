#!/usr/bin/env bash
# Starts the load-test ("bench") stack: postgres + redis + nginx (bench config) in docker, then the
# services: queue-http :3000 and :3001 and one queue-controller from the Go binary (backend/bin/queue,
# `go build`), mock-identity :4010 and api-stub :4020 from bundled JavaScript (node <pkg>/dist/main.mjs,
# no tsx, no watch). WR_QUEUE_IMPL=ts runs the TypeScript queue (apps/queue/dist/main.mjs) instead.
# NODE_ENV=development (production refuses the mock adapters), LOG_LEVEL=warn.
# PIDs go to tools/loadtest/wr/.stack/pids, logs to tools/loadtest/wr/results/logs/.
# Stop everything with tools/loadtest/wr/stop-stack.sh.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../.." && pwd)"
WR="$ROOT/tools/loadtest/wr"
STACK="$WR/.stack"
LOGS="$WR/results/logs"
export DOCKER_HOST="${DOCKER_HOST:-unix://$HOME/.orbstack/run/docker.sock}"
COMPOSE=(docker compose -f "$ROOT/docker-compose.yml" -f "$WR/docker-compose.bench.yml")
HTTP_PORTS="${WR_HTTP_PORTS:-3000 3001}"
QUEUE_IMPL="${WR_QUEUE_IMPL:-go}"

cd "$ROOT"
mkdir -p "$STACK" "$LOGS"
if [[ -s "$STACK/pids" ]]; then
  echo "bench stack already running ($STACK/pids exists); run stop-stack.sh first" >&2
  exit 1
fi

echo "== keys, build"
pnpm -s keys:dev >/dev/null
pnpm -s build >/dev/null              # turbo build (waiting-page dist served by nginx)
node "$WR/build.mjs"                  # bundles queue (TS), api-stub, mock-identity into dist/main.mjs
(cd "$ROOT/backend" && go build -o bin/ ./cmd/queue)   # Go queue → backend/bin/queue

echo "== docker (postgres, redis, nginx bench config)"
"${COMPOSE[@]}" up -d --wait --force-recreate nginx postgres redis
pnpm -s db:migrate

ENVFILES=(--env-file-if-exists="$ROOT/.env.example" --env-file-if-exists="$ROOT/.env" --env-file-if-exists="$ROOT/.env.local")
export NODE_ENV=development LOG_LEVEL=warn

start() { # name, cwd, env..., -- node args...
  local name="$1" dir="$2"; shift 2
  local envs=()
  while [[ "$1" != "--" ]]; do envs+=("$1"); shift; done
  shift
  pushd "$dir" >/dev/null
  # env execs node, so $! is the node process itself
  env ${envs[@]+"${envs[@]}"} node "${ENVFILES[@]}" "$@" >"$LOGS/$name.log" 2>&1 </dev/null &
  echo "$! $name" >>"$STACK/pids"
  popd >/dev/null
}

start_go() { # name, env... (the Go queue loads the same env files itself with -envfile)
  local name="$1"; shift
  env "$@" "$ROOT/backend/bin/queue" -envfile -root "$ROOT" >"$LOGS/$name.log" 2>&1 </dev/null &
  echo "$! $name" >>"$STACK/pids"
}

echo "== services (queue: $QUEUE_IMPL)"
start mock-identity "$ROOT/tools/mock-identity" PORT=4010 -- dist/main.mjs
if [[ "$QUEUE_IMPL" == "ts" ]]; then
  for p in $HTTP_PORTS; do
    start "queue-http-$p" "$ROOT/apps/queue" WR_ROLE=http PORT="$p" QUEUE_HTTP_PORT="$p" -- dist/main.mjs
  done
  start queue-controller "$ROOT/apps/queue" WR_ROLE=controller -- dist/main.mjs
else
  for p in $HTTP_PORTS; do
    start_go "queue-http-$p" WR_ROLE=http PORT="$p" QUEUE_HTTP_PORT="$p"
  done
  start_go queue-controller WR_ROLE=controller
fi
start api-stub "$ROOT/apps/api-stub" API_STUB_PORT=4020 -- dist/main.mjs

wait_http() { # url, label
  for _ in $(seq 1 60); do
    if curl -fsS -o /dev/null "$1" 2>/dev/null; then echo "   up: $2"; return 0; fi
    sleep 0.5
  done
  echo "!! $2 did not come up ($1); see $LOGS" >&2
  return 1
}
wait_http http://127.0.0.1:4010/.well-known/jwks.json mock-identity
for p in $HTTP_PORTS; do wait_http "http://127.0.0.1:$p/wr/v1/.well-known/jwks.json" "queue-http :$p"; done
wait_http http://127.0.0.1:8080/wr/v1/status "nginx :8080 → queue-http"
# api-stub answers 401 without a token: any HTTP answer means it is listening
ok=0
for _ in $(seq 1 60); do curl -s -o /dev/null http://127.0.0.1:4020/v1/me/orders/x && { ok=1; break; }; sleep 0.5; done
[[ $ok == 1 ]] || { echo "!! api-stub did not come up" >&2; exit 1; }
echo "   up: api-stub"
sleep 2
grep -q "controller.* started" "$LOGS/queue-controller.log" && echo "   up: queue-controller"

echo "== bench stack running"
cat "$STACK/pids"
