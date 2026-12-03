# Waiting page e2e (Playwright, chromium)

Runs against the whole local stack; the tests never start it.

1. `pnpm dev` must be running (compose: postgres, redis, nginx :8080; queue http :3000 + controller; the
   identity (`backend/bin/identity` :4021, reached through the nginx api facade :4020), `IDENTITY_DEV=1` from `pnpm keys:dev`: buyer tokens from `POST /dev/token`,
   OTP codes from `GET /dev/otp/last`; `pnpm dev` also seeds the catalog with `pnpm db:seed`). Docker commands use `DOCKER_HOST` from your environment (e.g.
   OrbStack: `DOCKER_HOST=unix:///Users/<you>/.orbstack/run/docker.sock`).
2. nginx serves `apps/waiting-page/dist` (/waiting) and `apps/web/dist` (/login, /events, /events/{slug},
   /checkout/{slug}). `pnpm e2e` builds both first (`pnpm pages:build`); if you run `playwright test`
   directly, build them yourself. Projects: `waiting` (this dir) and `web` (apps/web/e2e, the buy flow).
   A signed-out waiting page goes to the web `/login?next=`; `loginVia` skips the OTP form with a
   `/dev/token` token handed over as `#token=` (the buy-flow spec drives the real OTP form).
3. `pnpm e2e` (prefix with `DOCKER_HOST=…` if needed: W16b runs `docker compose exec redis redis-cli --tls --cacert /tls/ca.pem -a $REDIS_PASSWORD FLUSHALL`; Redis is TLS-only, default password `dticket-redis-dev`).

The global setup fails fast with a clear message when the stack is not reachable.

Notes
- The tests end every live session and create their own; do not run them against a stack you care about.
- W16b pauses the queue controller (SIGSTOP/SIGCONT, found via `lsof`) to keep the post-FLUSHALL outage
  visible; it is skipped on Windows or without `lsof`.
- The page shows "Đang kết nối lại…" only once the status `updatedAt` is over 15 s old (or a poll gets no
  body): short outages are bridged by the edge's stale-if-error copy, as spec 06 §7.1 intends.
