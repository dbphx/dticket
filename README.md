# dticket

Ticketing with a virtual waiting room. Backend in Go (`backend/`: `cmd/queue`, `cmd/api`, `cmd/migrate`,
`cmd/keys`), buyer web and waiting page in Vite (`apps/web`, `apps/waiting-page`). Local operations:
`ops/runbooks/waiting-room-local.md`.

## Run locally

- `pnpm dev`: postgres, redis and nginx (`:8080`) in docker (`docker compose --profile dev`), the Go
  binaries on the host. Stop with Ctrl-C, then `docker compose --profile dev down`.
- `pnpm load:stack` / `pnpm load:stop`: the load-test stack (`tools/loadtest/wr/README.md`).

## Tests

- Go: `cd backend && make test` (unit), `make test-int` (testcontainers, OrbStack), `make lint` (`go vet`).
- Frontends: `pnpm build`, `pnpm test` (vitest in `apps/web`, `apps/waiting-page`).
- E2E: `pnpm e2e` (Playwright) against a running `pnpm dev`.

## Compose (whole stack in containers)

```bash
pnpm full:up     # docker compose -p dticket-full --profile full up -d --build --wait
curl -s 'localhost:8080/v1/events?status=on_sale' | jq '.items | length'   # 2 (seeded)
pnpm exec playwright test --project=web apps/web/e2e/buy-flow.spec.ts
pnpm full:down   # add -v to drop its data and dev keys
```

- Services: `keys` and `migrate` (one-shots: dev keys into the `keys` volume, goose `Up` + `-seed`),
  `queue-http` ×2, `queue-controller` ×2 (one logs `became leader`), `api`, `web` (nginx with both Vite
  apps, `infra/compose/nginx.conf`), postgres, redis.
- Own project name `dticket-full`, so its volumes never touch the `pnpm dev` data. It uses the same host
  ports (`:8080`, `:5432`, `:6379`, `127.0.0.1:3000` admin, `127.0.0.1:4020` api dev routes): stop
  `pnpm dev` and `docker compose --profile dev stop` first.
- Local only: the web image is built with `pnpm pages:build` (`VITE_DEV_TOKEN_FRAGMENT=1`, the dev
  `#token=` hand-off) and the api runs with `APP_ENV=development`, `IDENTITY_DEV=1`, `OTP_MODE=log`.
- Images: `backend/Dockerfile` (`--build-arg BIN=queue|api|migrate|keys`, distroless static nonroot,
  12–16 MB), `apps/web/Dockerfile` (nginx alpine, ~50 MB). Both use the repo root as build context.
