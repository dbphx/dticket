# dticket

Ticketing with a virtual waiting room. Backend in Go (`backend/`: `cmd/queue`, `cmd/identity`, `cmd/catalog`, `cmd/commerce`, `cmd/ticketing`, `cmd/notification`, `cmd/migrate`,
`cmd/keys`), buyer web and waiting page in Vite (`apps/web`, `apps/waiting-page`). Local operations:
`ops/runbooks/waiting-room-local.md`.

## Run locally

- `pnpm dev`: the three Postgres instances, pgbouncer, redis and nginx (`:8080`) in docker (`docker compose --profile dev`), the Go
  binaries on the host. Stop with Ctrl-C, then `docker compose --profile dev stop` (never `down`:
  `docs/system/operations.md` "Reset DB dev").
- `pnpm load:stack` / `pnpm load:stop`: the load-test stack (`tools/loadtest/wr/README.md`).

## Tests

- Go: `cd backend && make test` (unit), `make test-int` (testcontainers, OrbStack), `make lint` (`go vet`).
- Frontends: `pnpm build`, `pnpm test` (vitest in `apps/web`, `apps/waiting-page`).
- E2E: `pnpm e2e` (Playwright) against a running `pnpm dev`.
- Against `pnpm full:up`: `pnpm e2e:checkout`, `pnpm e2e:security`, `pnpm e2e:chaos`; load: `pnpm load wr-checkout`.
- Status (2026-11-27): the dev object store is SeaweedFS (two buckets, GO-API-29). The first live run of every
  suite is green: admin 4/4, checkout 4/4, security 35/35, chaos CH-12/16/17/18, `pnpm e2e` 10/10, `make test-int`
  33/33, k6 `wr-checkout` PASS (1 000/1 000 sold, hold p95 44.7 ms, 0 5xx; `docs/benchmarks/2026-11-27-checkout-local.md`).
  It found 4 real bugs, fixed with regression tests: admin event lock wait (GO-API-24), event detail browser cache
  (GO-API-5), web re-reads past the browser cache (GO-API-31), locked customer answered PHONE_NOT_VERIFIED
  (GO-API-26). Details: `docs/system/testing.md`.

## Compose (whole stack in containers)

```bash
pnpm full:up     # docker compose -p dticket-full --profile full up -d --build --wait (then run --build --rm kafka-init: topics)
curl -s 'localhost:8080/v1/events?status=on_sale' | jq '.items | length'   # 2 (seeded)
pnpm exec playwright test --project=web apps/web/e2e/buy-flow.spec.ts
pnpm full:down   # a stop (never compose down: docs/system/operations.md "Reset DB dev")
```

- Services: `keys` and `migrate` (one-shots: dev keys into the `keys` volume, goose `Up` + `-seed`),
  `queue-http`, `queue-controller` (one replica each; `pnpm full:up:scale` runs 2 of each plus 3 commerce, one controller logs `became leader`), `commerce`, `web` (nginx with both Vite
  apps, `infra/compose/nginx.conf`), `pg-commerce` / `pg-wrcat` / `pg-core`, pgbouncer, redis.
- Own project name `dticket-full`, so its volumes never touch the `pnpm dev` data. It uses the same host
  ports (`:8080`, `:5441`–`:5443`, `:6432`, `:6379`, `127.0.0.1:3000` admin, `127.0.0.1:4020` api dev routes): stop
  `pnpm dev` and `docker compose --profile dev stop` first.
- Local only: the web image is built with `pnpm pages:build` (`VITE_DEV_TOKEN_FRAGMENT=1`, the dev
  `#token=` hand-off; production: `apps/web/Dockerfile --build-arg BUILD_MODE=prod`, i.e. `pnpm pages:build:prod`) and the api runs with `APP_ENV=development`, `IDENTITY_DEV=1`, `OTP_MODE=log`.
- Images: `backend/Dockerfile` (`--build-arg BIN=queue|api|migrate|keys`, distroless static nonroot,
  12–16 MB), `apps/web/Dockerfile` (nginx alpine, ~50 MB). Both use the repo root as build context.
