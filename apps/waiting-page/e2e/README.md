# Waiting page e2e (Playwright, chromium)

Runs against the whole local stack; the tests never start it.

1. `pnpm dev` must be running (compose: postgres, redis, nginx :8080; queue http :3000 + controller; the
   Go api :4020 with identity, `IDENTITY_DEV=1` from `pnpm keys:dev`: buyer tokens from `POST /dev/token`,
   the login page at `/dev/login`). Docker commands use `DOCKER_HOST` from your environment (e.g.
   OrbStack: `DOCKER_HOST=unix:///Users/<you>/.orbstack/run/docker.sock`).
2. nginx serves `apps/waiting-page/dist`. `pnpm e2e` builds it first (`pnpm -F @dticket/waiting-page build`);
   if you run `playwright test` directly, build it yourself.
3. `pnpm e2e` (prefix with `DOCKER_HOST=…` if needed: W16b runs `docker compose exec redis redis-cli FLUSHALL`).

The global setup fails fast with a clear message when the stack is not reachable.

Notes
- The tests end every live session and create their own; do not run them against a stack you care about.
- W16b pauses the queue controller (SIGSTOP/SIGCONT, found via `lsof`) to keep the post-FLUSHALL outage
  visible; it is skipped on Windows or without `lsof`.
- The page shows "Đang kết nối lại…" only once the status `updatedAt` is over 15 s old (or a poll gets no
  body): short outages are bridged by the edge's stale-if-error copy, as spec 06 §7.1 intends.
