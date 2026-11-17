# Go Queue Port Implementation Plan (Plan 1 of 2)

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Replace the TypeScript waiting-room service (`apps/queue` + `packages/wr-core`) with a Go service that is wire-compatible: same HTTP contract, same Redis keys and Lua, same PG schema, same env vars, same key formats.

**Architecture:** One Go module at `backend/`. `cmd/queue` runs as `WR_ROLE=http` or `WR_ROLE=controller` exactly like `apps/queue/src/main.ts`. Each TS module is ported to a Go package with the same responsibilities; behaviour is defined by the TS source and its tests, which are ported alongside. The TS `api-stub`, `admission-guard`, `mock-identity` and the waiting page keep running unchanged against the Go queue in this plan (they are the interop check); Plan 2 ports them.

**Tech Stack:** Go 1.26, `net/http` + `github.com/go-chi/chi/v5`, `github.com/jackc/pgx/v5` (pgxpool), `github.com/redis/go-redis/v9`, `github.com/golang-jwt/jwt/v5` (EdDSA), `log/slog`, `github.com/caarlos0/env/v11`, `github.com/pressly/goose/v3`, `github.com/stretchr/testify`, `github.com/testcontainers/testcontainers-go` (postgres + redis modules).

**Spec:** `docs/superpowers/specs/2026-11-17-go-backend-design.md` (this plan covers its §5 steps 1–3). Behavioural authority for the queue itself: `docs/superpowers/specs/dticket/06-waiting-room.md` and the rulings in `docs/superpowers/plans/2026-11-15-waiting-room-rulings.md`. Where the TS code and spec 06 disagree, the TS code wins (it encodes the rulings); note the disagreement in the task report.

## Global Constraints

- Go module path `github.com/dticket/backend`, `go 1.26` in `backend/go.mod`. All Go code lives under `backend/`.
- No ORM. SQL is ported verbatim from `apps/queue/src/pg/repo.ts` (placeholders `$1…` stay).
- The 36 files in `apps/queue/src/redis/lua/` are moved (git mv) to `backend/internal/wr/store/lua/` and loaded with `//go:embed`; their contents do not change. `common.lua` is prepended exactly as `store.ts` does today.
- Redis key names are produced by `wrKeys(qid)` in `packages/wr-core/src/keys.ts`; the Go port must produce byte-identical names (prefix `wr:${qid}:`, no hash tag in this plan).
- HTTP routes, status codes, JSON field names, `null` vs absent fields, error codes (`WrErrorCode` + `HTTP_STATUS`), headers (`Cache-Control` on `/wr/v1/status`, `Retry-After`, cookies) are identical to the TS service. JSON numbers that are `null` in TS stay `null` (use pointers, never `omitempty` on a field TS always sends).
- Env vars and defaults are those in `apps/queue/src/config.ts` and `.env.example` (`WR_ROLE`, `PORT`/`QUEUE_HTTP_PORT`, `DATABASE_URL`, `REDIS_URL`, `PG_POOL_MAX` 25 http / 10 controller, `PG_CONNECT_TIMEOUT_MS` 3000 http, `INTERNAL_TOKEN`, `ADMIN_ENABLED`, `TRUST_PROXY_HOPS`, `TRUST_PROXY_CIDRS`, `TRUST_CLOUDFRONT_HEADER`, `WR_TICKET_KEYS`, `WR_TICKET_ACTIVE_KID`, `WR_TICKET_COMPROMISED_KIDS`, `WR_ADMISSION_KEYS`, `WR_ADMISSION_ACTIVE_KID`, `IDENTITY_*`, `*_MODE`, `TURNSTILE_SECRET`, `LOG_LEVEL`, `NODE_ENV`). Go reads `.env.example`, `.env`, `.env.local` from the repo root in that order only when `cmd/queue` is started with `-envfile` (dev); production reads the process env only.
- Ticket token = TS `signTicket` format (base64url JSON payload `.` base64url HMAC-SHA256); admission JWT = EdDSA, `iss=dticket-wr`, `aud=dticket-api`, `kid` header, same claims as `AdmissionClaims`. A token minted by either implementation verifies in the other (golden vectors in Task 2/3).
- Logs: `log/slog` JSON to stdout, level from `LOG_LEVEL` (default `info`).
- Integration tests use build tag `int` and testcontainers (`postgres:16-alpine`, `redis:7-alpine --maxmemory-policy noeviction`). Run with `DOCKER_HOST=unix://$HOME/.orbstack/run/docker.sock`. Unit tests have no tag.
- Commit message format: `GO-<task> <type>(<scope>): <summary>` ending with the attribution trailer `Co-Authored-By: Claude Opus 5.5 <noreply@anthropic.com>`.
- Do not delete any TS code in this plan; Plan 2 deletes it after the benchmark.

## Review Focus

1. Client disconnects mid-`/wr/v1/redeem` (request context cancelled after the Redis reservation): the PG admission INSERT and commit must still complete or roll back exactly as TS does — never use the request `ctx` for the post-reservation PG/Redis writes. Test in Task 6.
2. JSON shape drift (`seq: null` vs `0` vs missing, `admission: null`, `message: {vi:null,en:null}`): the waiting page breaks silently. Golden JSON comparison test in Task 6.
3. Units: ms vs s (TTL args to Lua, `Retry-After` seconds vs `retryAfterMs`, Redis `TIME`). Each store method's test asserts the TTL/score written. Task 4.
4. Graceful shutdown: SIGTERM must stop accepting, flush `TicketWriter`, release leader/open locks, exit within 15 s (`SHUTDOWN_TIMEOUT_MS`). Test in Task 10.
5. Redis restart/failover drops the script cache: every Lua call must survive `NOSCRIPT` (go-redis `Script.Run` falls back to EVAL). Test in Task 4 with `SCRIPT FLUSH` between calls.

---

### Task 1: Go module, platform, migrations

**Files:**
- Create: `backend/go.mod`, `backend/Makefile` (targets `test`, `test-int`, `build`, `lint` = `go vet ./...`)
- Create: `backend/internal/platform/log.go`, `pg.go`, `redis.go`, `envfile.go`
- Create: `backend/migrations/00001_waiting_room.sql`, `00002_admin.sql` (goose format; bodies copied from `packages/db/prisma/migrations/*/migration.sql`), `backend/migrations/embed.go`
- Create: `backend/cmd/migrate/main.go`
- Create: `backend/internal/testkit/testkit.go` (testcontainers helpers)
- Test: `backend/migrations/migrate_int_test.go`, `backend/internal/platform/envfile_test.go`

**Interfaces:**
- Produces: `platform.NewLogger(level string) *slog.Logger`; `platform.NewPGPool(ctx, url string, maxConns int32, connectTimeout time.Duration) (*pgxpool.Pool, error)`; `platform.NewRedis(url string) (*redis.Client, error)`; `platform.LoadEnvFiles(paths ...string) error` (does not override already-set vars); `migrations.Up(ctx, url string) error`; `testkit.StartPG(t) string` (URL, migrated), `testkit.StartRedis(t) string` (URL); both register `t.Cleanup`.

- [ ] **Step 1:** Write `TestMigrationsMatchPrisma` (int): start PG, run `migrations.Up`, assert tables `waiting_room_session`, `waiting_room_ticket`, `waiting_room_admission`, `waiting_room_revocation`, `waiting_room_serving_log`, `waiting_room_open_batch`, `waiting_room_flag`, `outbox`, `waiting_room_outbox_cursor`, `audit_log` exist with the same columns (query `information_schema.columns`; expected column list taken from the two SQL files). Write `TestLoadEnvFilesDoesNotOverride` (unit).
- [ ] **Step 2:** Run `cd backend && go test ./... && go test -tags int ./migrations/...` → FAIL (packages missing).
- [ ] **Step 3:** Implement. Goose runs with the embedded FS and table `goose_db_version`. `cmd/migrate` reads `DATABASE_URL` (default `postgres://dticket:dticket@localhost:5432/dticket`).
- [ ] **Step 4:** Run the same commands → PASS. Also run `go run ./cmd/migrate` against a scratch DB created from the compose PG (`createdb` via `docker compose exec postgres`), then `pg_dump --schema-only` diff against a DB migrated by `pnpm db:migrate`: only Prisma's `_prisma_migrations` / goose's `goose_db_version` may differ.
- [ ] **Step 5:** Commit `GO-1 feat(backend): go module, platform, goose migrations`.

### Task 2: wr/core

**Files:**
- Create: `backend/internal/wr/core/{types,errors,keys,retry,shuffle,stepper,brake,ticket}.go`
- Test: one `_test.go` per file, ported from `packages/wr-core/test/*.test.ts` (all 28 cases)
- Create: `backend/internal/wr/core/testdata/golden.json` + `tools/dev/wr-golden.ts` (generates it from the TS functions)

**Interfaces:**
- Produces: `type WrState string` + consts `StateOff…StateRecovering`; `type SessionState string`; `ToWrState(SessionState) WrState`; `type EntryStatus string`; `type ErrorCode string`, `HTTPStatus map[ErrorCode]int`, `type WrError struct{Code ErrorCode; Details map[string]any}` (implements `error`); `type Keys struct{…}` with one string field per `wrKeys` property (same names, PascalCase) and `NewKeys(qid string) Keys`; `RetryAfterMs(backlog, effRate float64, rand func() float64) int`; `SeededShuffle[T any](items []T, seed []byte) []T`; `ComputeStep(StepInput) int`, `ComputeRedeemRatio(redeems, called, sinceOpenSec float64) float64`, `ComputeBacklog(called60, redeems60, ratio float64) float64`; `NextBrake(prev BrakeState, h *Health, nowMs int64) BrakeState`; `TicketPayload`, `TicketKeyring{ActiveKid string; Keys map[string][]byte; Compromised map[string]bool}`, `SignTicket(TicketPayload, TicketKeyring) (string, error)`, `VerifyTicket(token string, TicketKeyring) (TicketPayload, error)`.

- [ ] **Step 1:** Write `tools/dev/wr-golden.ts` that prints JSON: `wrKeys('main')`, `seededShuffle([0..19], Buffer.from('00112233…','hex'))`, 5 `computeStep` cases, a ticket signed with a fixed key and payload. Run `pnpm tsx tools/dev/wr-golden.ts > backend/internal/wr/core/testdata/golden.json`.
- [ ] **Step 2:** Port the 28 TS test cases and add `TestGoldenKeys`, `TestGoldenShuffle`, `TestGoldenStep`, `TestGoldenTicketVerifies`, `TestGoTicketMatchesTSBytes` (Go-signed token for the golden payload equals the TS token byte for byte).
- [ ] **Step 3:** `go test ./internal/wr/core/...` → FAIL.
- [ ] **Step 4:** Implement by porting each TS file.
- [ ] **Step 5:** `go test ./internal/wr/core/...` → PASS (28 ported + 5 golden).
- [ ] **Step 6:** Commit `GO-2 feat(wr-core): port core to go with ts golden vectors`.

### Task 3: config, keys, adapters

**Files:**
- Create: `backend/internal/wr/config/config.go` (port of `apps/queue/src/config.ts`)
- Create: `backend/internal/wr/keys/{ticket_keyring,admission_signer}.go`
- Create: `backend/internal/wr/adapters/{access_token,customer_directory,event_availability,metrics,order_events,redis_events,staff_auth,turnstile,adapters}.go`
- Test: ports of `apps/queue/test/http/config.test.ts` (9), `adapters/keys.test.ts` (6), `adapters/adapters.test.ts` (25); add `TestAdmissionJWTVerifiesWithJose` (int-free: verify a Go-minted admission JWT by running `node -e` with `jose` from the repo root; skip if `node` missing)

**Interfaces:**
- Consumes: `core.TicketKeyring`, `core.WrError`.
- Produces: `config.Load(env map[string]string) (Config, error)` with fields mirroring `AppConfig`; `keys.LoadTicketKeyring(Config) (core.TicketKeyring, error)`; `keys.AdmissionSigner` with `Sign(ctx, AdmissionClaims) (string, error)`, `JWKS() []byte`, `ActiveKid string`; consts `AdmissionIssuer = "dticket-wr"`, `AdmissionAudience = "dticket-api"`; one Go interface per TS adapter interface in `adapters/index.ts` (same method names, PascalCase) plus the mock/real constructors selected by `*_MODE`, and `adapters.DevEventsPath` pointing at `tools/dev/events.json` resolved from the repo root.

- [ ] **Step 1:** Port the 40 test cases + the jose interop test.
- [ ] **Step 2:** `go test ./internal/wr/config/... ./internal/wr/keys/... ./internal/wr/adapters/...` → FAIL.
- [ ] **Step 3:** Implement. JWKS fetch for access tokens: cache keyed by `kid`, refresh on unknown kid at most once per 30 s (as TS `access-token.ts`).
- [ ] **Step 4:** Same command → PASS.
- [ ] **Step 5:** Commit `GO-3 feat(queue): config, signing keys, adapters`.

### Task 4: Redis store

**Files:**
- Move: `apps/queue/src/redis/lua/*.lua` → `backend/internal/wr/store/lua/` (git mv; update `store.ts` to read from the new path so the TS service keeps working until Plan 2)
- Create: `backend/internal/wr/store/{store,hash,scripts}.go`
- Test: ports of `apps/queue/test/redis/{join,redeem,leave,leader,controller-store}.int.test.ts` (60 cases), plus `TestScriptsSurviveScriptFlush`, `TestTTLUnits`

**Interfaces:**
- Consumes: `core.Keys`, `core.EntryStatus`, `core.WrState`.
- Produces: `store.New(rdb *redis.Client, qid string) *Store` with one method per public `WrStore` method (same names PascalCase, `ctx context.Context` first, TS `Promise<T>` → `(T, error)`, `null` → pointer or `ok bool`); types `Entry`, `JoinOutcome`, `RedeemOutcome`, `PendingAdmission`, `WrCfg`, `CfgPatch` (pointer fields), `Counters`, `RestoreTicket`, `RestoreAdmission`, `RestoreRevocation`, `Gap`, `OpenSeal`, `StatsField`; `ErrNotLeader`; consts `EntryTTLS = 86400`, `WriterLagStaleMs = 30000`, `RvcTTLMs = 86400000`; `CfgToHash`, `HashToCfg`, `EntryToHash`.

- [ ] **Step 1:** Port the 60 test cases. `TestScriptsSurviveScriptFlush`: call `Join`, run `SCRIPT FLUSH`, call `Join` again → second call succeeds. `TestTTLUnits`: after `Join`, `PTTL` of the entry key is within (86_399_000, 86_400_000].
- [ ] **Step 2:** `go test -tags int ./internal/wr/store/...` → FAIL.
- [ ] **Step 3:** Implement with `redis.NewScript(common + body)`; argument order exactly as `store.ts`.
- [ ] **Step 4:** Same command → PASS. Also `pnpm -F @dticket/queue test` still passes (TS reads moved Lua).
- [ ] **Step 5:** Commit `GO-4 feat(queue): redis store with shared lua`.

### Task 5: PG repo and ticket writer

**Files:**
- Create: `backend/internal/wr/pg/{types,repo,ticket_writer}.go`
- Test: ports of `apps/queue/test/pg/{repo,ticket-writer}.int.test.ts` (26 cases)

**Interfaces:**
- Consumes: `core.SessionState`.
- Produces: `pg.NewRepo(pool *pgxpool.Pool) *Repo` with one method per public `WrRepo` method (same names PascalCase, `ctx` first; the optional `c` client argument becomes a `pg.Querier` interface satisfied by `*pgxpool.Pool` and `pgx.Tx`); row types `SessionRow`, `NewSession`, `AdmissionRow`, `TicketRow`, `OpenBatchRow`, `RevokedAdmission`, `OutboxCursor`; `pg.NewTicketWriter(repo *Repo, log *slog.Logger) *TicketWriter` with `Enqueue(sessionID string, row TicketRow)`, `Size() int`, `LagMs() int64`, `Flush(ctx) error`, `Start()`, `Stop(ctx) error` (same batching and interval constants as TS).

- [ ] **Step 1:** Port the 26 cases.
- [ ] **Step 2:** `go test -tags int ./internal/wr/pg/...` → FAIL.
- [ ] **Step 3:** Implement; SQL strings copied from `repo.ts`.
- [ ] **Step 4:** → PASS.
- [ ] **Step 5:** Commit `GO-5 feat(queue): pg repo and ticket writer`.

### Task 6: Queue HTTP

**Files:**
- Create: `backend/internal/wr/httpapi/{server,request,errors,queue_service,queue_routes,status,internal_routes,flag_recorder,backlog,writer_lifecycle}.go`
- Test: ports of `apps/queue/test/http/{api,heal,internal}.int.test.ts` (54 cases), plus `TestRedeemSurvivesClientCancel`, `TestGoldenJSONShapes`

**Interfaces:**
- Consumes: Tasks 2–5.
- Produces: `httpapi.NewServer(deps Deps) http.Handler` where `Deps` mirrors `apps/queue/src/http/deps.ts`; routes `POST /wr/v1/join`, `GET /wr/v1/me`, `DELETE /wr/v1/me`, `POST /wr/v1/redeem`, `GET /wr/v1/status`, `GET /wr/v1/.well-known/jwks.json`, `POST /internal/redis-events`, `POST /internal/dev/health` (non-production only); client IP resolution identical to `request.ts`.

- [ ] **Step 1:** Port the 54 cases. `TestRedeemSurvivesClientCancel`: cancel the request context right after the store reservation (hook in `Deps`), then assert the admission row exists in PG or the reservation was rolled back — never a reservation without a row after 5 s. `TestGoldenJSONShapes`: for status, join (PRE and WAITING), me, redeem, and each error code, the response JSON key set and `null`s equal fixtures recorded from the TS service (`backend/internal/wr/httpapi/testdata/*.json`, recorded by running the TS int test helpers once; script `tools/dev/record-wr-fixtures.ts`).
- [ ] **Step 2:** `go test -tags int ./internal/wr/httpapi/...` → FAIL.
- [ ] **Step 3:** Implement on chi. Post-reservation work uses `context.WithoutCancel(r.Context())` with the 3 s PG timeout (`HTTP_PG_QUERY_TIMEOUT_MS`).
- [ ] **Step 4:** → PASS.
- [ ] **Step 5:** Commit `GO-6 feat(queue): http api`.

### Task 7: Controller tick

**Files:**
- Create: `backend/internal/wr/controller/{leader,tick,status_builder,flags,session_cfg,jobs,order_consumer,controller}.go`
- Test: ports of `apps/queue/test/controller/{leader,tick,status,flags,order-consumer}.int.test.ts` + `flags.test.ts` (59 cases)

**Interfaces:**
- Consumes: Tasks 2–5.
- Produces: `controller.New(deps Deps) *Controller` with `Start(ctx) error`, `Stop(ctx) error`, `IsLeader() bool`; tick interval 1 s, leader TTL and renew constants as in `leader.ts`; the injectable clock `func() time.Time` used everywhere the TS uses `this.clock()`.

- [ ] **Step 1:** Port the 59 cases.
- [ ] **Step 2:** `go test -tags int ./internal/wr/controller/...` → FAIL.
- [ ] **Step 3:** Implement by porting `tick.ts` and friends; one goroutine per loop, all stopped by `Stop`.
- [ ] **Step 4:** → PASS.
- [ ] **Step 5:** Commit `GO-7 feat(queue): controller tick loop`.

### Task 8: Opening and recovery

**Files:**
- Create: `backend/internal/wr/controller/{opening,recovery}.go`
- Test: ports of `opening.int.test.ts` (16) and `recovery.int.test.ts` (12)

**Interfaces:**
- Consumes: Task 7 `Controller`, `core.SeededShuffle`.
- Produces: `controller.EntryRestorer` (used by `cmd/queue` http role as in `main.ts`), opening job wired into `Controller`.

- [ ] **Step 1:** Port 28 cases.
- [ ] **Step 2:** `go test -tags int ./internal/wr/controller/...` → FAIL on the new cases.
- [ ] **Step 3:** Implement.
- [ ] **Step 4:** → PASS (all controller tests).
- [ ] **Step 5:** Commit `GO-8 feat(queue): crash-safe opening and recovery`.

### Task 9: Admin API

**Files:**
- Create: `backend/internal/wr/admin/{service,routes}.go`
- Test: ports of `apps/queue/test/admin/admin.int.test.ts` (23) and `controller/admin-sync.int.test.ts` (11)

**Interfaces:**
- Consumes: Tasks 4–8.
- Produces: routes under `/admin/v1/waiting-room/sessions` (`GET /`, `POST /`, `GET /:id`, `PATCH /:id`, `POST /:id/actions/:action`, `POST /:id/revoke`, `GET /:id/live`, `GET /:id/report`, `GET /:id/flags`, `POST /:id/flags/:flagId/dismiss`) mounted by `httpapi.NewServer` when `ADMIN_ENABLED`.

- [ ] **Step 1:** Port 34 cases.
- [ ] **Step 2:** `go test -tags int ./internal/wr/admin/... ./internal/wr/controller/...` → FAIL.
- [ ] **Step 3:** Implement.
- [ ] **Step 4:** → PASS.
- [ ] **Step 5:** Commit `GO-9 feat(queue): admin api`.

### Task 10: `cmd/queue`, dev wiring, end-to-end gates

**Files:**
- Create: `backend/cmd/queue/main.go`
- Modify: root `package.json` scripts `dev` (queue processes become `go run ./backend/cmd/queue -envfile` with `WR_ROLE=http` / `controller`; `db:migrate` becomes `go run ./backend/cmd/migrate`), `tools/loadtest/wr/run-stack.sh` (build `backend/bin/queue` with `go build`, start it instead of `apps/queue/dist/main.mjs`)
- Modify: `ops/runbooks/waiting-room-local.md` (commands)
- Create: `docs/benchmarks/2026-11-17-waiting-room-go-local.md`
- Test: `backend/cmd/queue/shutdown_int_test.go`

**Interfaces:**
- Consumes: everything above.

- [ ] **Step 1:** Write `TestShutdownFlushesWriter` (int): start the http role in-process, join 50 customers, send SIGTERM-equivalent (`cancel()` of the run context), assert process returns within 15 s and all 50 tickets are in PG.
- [ ] **Step 2:** Run → FAIL. Implement `main.go` (port of `main.ts`: roles, pools, signals, 15 s timeout). Run → PASS.
- [ ] **Step 3:** Start the stack with `pnpm dev`; run `pnpm e2e` → all Playwright specs pass against the Go queue (TS api-stub and mock-identity unchanged).
- [ ] **Step 4:** Run `VUS=1000 k6` `ccu.js` via `tools/loadtest/wr/run-scenario.sh ccu` → 1000/1000 admitted, `order_ok` 1000, 0 HTTP 5xx.
- [ ] **Step 5:** Run the 7 bench scenarios with `pnpm load:stack` + `pnpm load <scenario>`; write the comparison table (TS numbers from `docs/benchmarks/2026-11-15-waiting-room-local.md` vs Go) into the new benchmark doc.
- [ ] **Step 6:** Commit `GO-10 feat(queue): go entrypoint, dev wiring, e2e and bench`.
