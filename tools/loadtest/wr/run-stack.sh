#!/usr/bin/env bash
# Starts the load-test ("bench") stack: postgres + redis + nginx (bench config) in docker, then the
# services: queue-http :3000 and :3001 and one queue-controller from the Go binary (backend/bin/queue,
# `go build`), the api :4020 from the Go binary (backend/bin/api: identity, which issues the buyer tokens,
# and orders). WR_QUEUE_IMPL=ts runs the TypeScript queue (apps/queue/dist/main.mjs) instead;
# WR_API_IMPL=ts runs the TypeScript api-stub (apps/api-stub/dist/main.mjs) plus mock-identity :4010 from
# bundled JavaScript (node <pkg>/dist/main.mjs), and points the queue / api-stub / gen-tokens at :4010.
# NODE_ENV=development (production refuses the mock adapters), LOG_LEVEL=warn.
# PIDs go to tools/loadtest/wr/.stack/pids, logs to tools/loadtest/wr/results/logs/.
# Stop everything with tools/loadtest/wr/stop-stack.sh.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../.." && pwd)"
WR="$ROOT/tools/loadtest/wr"
STACK="$WR/.stack"
LOGS="$WR/results/logs"
export DOCKER_HOST="${DOCKER_HOST:-unix://$HOME/.orbstack/run/docker.sock}"
COMPOSE=(docker compose -f "$ROOT/docker-compose.yml" -f "$WR/docker-compose.bench.yml" --profile dev) # nginx: profile dev
HTTP_PORTS="${WR_HTTP_PORTS:-3000 3001}"
QUEUE_IMPL="${WR_QUEUE_IMPL:-go}"
API_IMPL="${WR_API_IMPL:-go}"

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
(cd "$ROOT/backend" && go build -o bin/ ./cmd/queue ./cmd/api)   # Go queue, api → backend/bin/

echo "== docker (postgres, redis, nginx bench config)"
"${COMPOSE[@]}" up -d --wait --force-recreate nginx postgres redis
pnpm -s db:migrate

ENVFILES=(--env-file-if-exists="$ROOT/.env.example" --env-file-if-exists="$ROOT/.env" --env-file-if-exists="$ROOT/.env.local")
export NODE_ENV=development LOG_LEVEL=warn
if [[ "$API_IMPL" == "ts" ]]; then
  # buyer tokens from tools/mock-identity: every process (and gen-tokens via the .stack/env file) uses it
  export IDENTITY_JWKS_URL=http://localhost:4010/.well-known/jwks.json MOCK_IDENTITY_JWKS=http://localhost:4010/.well-known/jwks.json
  export IDENTITY_ISSUER=mock-identity IDENTITY_AUDIENCE=dticket
  echo "IDENTITY_URL=http://127.0.0.1:4010" >"$STACK/env"
else
  # the Go api issues buyer tokens (IDENTITY_DEV=1 for POST /dev/token, from .env.local)
  echo "IDENTITY_URL=http://127.0.0.1:4020" >"$STACK/env"
fi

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

start_go() { # binary, name, env... (the Go binaries load the same env files themselves with -envfile)
  local bin="$1" name="$2"; shift 2
  env "$@" "$ROOT/backend/bin/$bin" -envfile -root "$ROOT" >"$LOGS/$name.log" 2>&1 </dev/null &
  echo "$! $name" >>"$STACK/pids"
}

echo "== services (queue: $QUEUE_IMPL, api: $API_IMPL)"
[[ "$API_IMPL" == "ts" ]] && start mock-identity "$ROOT/tools/mock-identity" PORT=4010 -- dist/main.mjs
if [[ "$QUEUE_IMPL" == "ts" ]]; then
  for p in $HTTP_PORTS; do
    start "queue-http-$p" "$ROOT/apps/queue" WR_ROLE=http PORT="$p" QUEUE_HTTP_PORT="$p" -- dist/main.mjs
  done
  start queue-controller "$ROOT/apps/queue" WR_ROLE=controller -- dist/main.mjs
else
  for p in $HTTP_PORTS; do
    start_go queue "queue-http-$p" WR_ROLE=http PORT="$p" QUEUE_HTTP_PORT="$p"
  done
  start_go queue queue-controller WR_ROLE=controller
fi
if [[ "$API_IMPL" == "ts" ]]; then
  start api-stub "$ROOT/apps/api-stub" API_STUB_PORT=4020 -- dist/main.mjs
else
  start_go api api API_PORT=4020
fi

wait_http() { # url, label
  for _ in $(seq 1 60); do
    if curl -fsS -o /dev/null "$1" 2>/dev/null; then echo "   up: $2"; return 0; fi
    sleep 0.5
  done
  echo "!! $2 did not come up ($1); see $LOGS" >&2
  return 1
}
[[ "$API_IMPL" == "ts" ]] && wait_http http://127.0.0.1:4010/.well-known/jwks.json mock-identity
for p in $HTTP_PORTS; do wait_http "http://127.0.0.1:$p/wr/v1/.well-known/jwks.json" "queue-http :$p"; done
wait_http http://127.0.0.1:8080/wr/v1/status "nginx :8080 → queue-http"
# the api answers 401 without a token: any HTTP answer means it is listening
ok=0
for _ in $(seq 1 60); do curl -s -o /dev/null http://127.0.0.1:4020/v1/me/orders/x && { ok=1; break; }; sleep 0.5; done
[[ $ok == 1 ]] || { echo "!! api ($API_IMPL) did not come up" >&2; exit 1; }
echo "   up: api ($API_IMPL)"
[[ "$API_IMPL" == "ts" ]] || wait_http http://127.0.0.1:4020/v1/auth/.well-known/jwks.json "api identity"
sleep 2
grep -q "controller.* started" "$LOGS/queue-controller.log" && echo "   up: queue-controller"

echo "== bench stack running"
cat "$STACK/pids"
