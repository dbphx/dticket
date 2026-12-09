# Database per Service Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Every service owns its own Postgres database (`identity`, `catalog`, `commerce`, `waitingroom`, `ticketing`, `notification`) and role, placeable on any instance by DSN only; prod runs 3 Cloud SQL instances (A commerce · B waitingroom+catalog · C identity+ticketing+notification), dev compose mirrors it with 3 Postgres containers; the live dev data moves with zero loss.

**Architecture:** Schema name kept inside each database (`commerce.commerce.*`), so SQL, triggers and role `search_path` are unchanged. Each service's chain is squashed into a generated `00001_baseline.sql`, proven equal to the legacy chains by a `pg_dump --schema-only` diff. Cross-schema rollback modes and the `DATABASE_URL` fallback are removed; pools verify `current_database()`. `cmd/migrate` takes one owner DSN per service. PgBouncer routes by database name. Cutover = backup → quiesce → `pg_dump --data-only` per schema → `pg_restore` with `session_replication_role=replica` → `-verify-copy`.

**Tech Stack:** Go (pgx v5, goose v3, testcontainers-go), postgres:16-alpine (`pg_dump`/`pg_restore` inside containers), PgBouncer (existing `infra/pgbouncer` image), docker compose, kustomize, Cloud SQL Postgres 16 logical replication, Playwright.

**Spec:** `docs/superpowers/specs/2026-12-09-db-per-service-design.md`

## Global Constraints

- Never commit `go.work.sum`, `.idea/`, `.claude/`, `.dev/`, `.env`, `docs/superpowers/production-100k.html`, anything in `docs/system/diagrams`. Stage by explicit path (`git add <paths>`), never `git add -A` / `.`.
- No new third-party docker images (only images already in `docker-compose.yml`; `postgres:16-alpine` for all three instances).
- No `docker compose down -v`, no `docker volume rm`, no Redis `FLUSH*`, no Kafka topic / consumer-group / log deletion. The legacy `postgres` container and its anonymous volume are never removed.
- Back up before any data move (`.dev/backups/…`, verified with `pg_restore -l`). Never delete ENDED waiting-room sessions (`waitingroom.waiting_room_session` rows of any state are copied and counted).
- The live dev stack (`-p dticket-full`, and `dticket` if present) is not restarted on new images between Task 6 and Task 8; Task 6–7 verification uses a throwaway project `-p dticket-split`.
- VNPay secret only in `.env` (never in compose, `.env.example`, docs, tests).
- Integration tests: build tag `int` (`go test -tags int ./...`); `go test ./...` must stay green without Docker.
- Commit message: `GO-API-147 <type>(<scope>): <description>` + blank line + `Co-Authored-By: Claude Fable 5.2 <noreply@anthropic.com>`. Do not push.
- Pinned legacy versions (the baselines' source of truth): public 31, identity 3, catalog 3, commerce 13, waitingroom 6, ticketing 8, notification 3.
- New env names (document in `.env.example` + `docs/system/operations.md`): `IDENTITY_OWNER_DATABASE_URL`, `CATALOG_OWNER_DATABASE_URL`, `COMMERCE_OWNER_DATABASE_URL`, `WAITINGROOM_OWNER_DATABASE_URL`, `TICKETING_OWNER_DATABASE_URL`, `NOTIFICATION_OWNER_DATABASE_URL`, `KRATOS_CUSTOMER_OWNER_DATABASE_URL`, `KRATOS_STAFF_OWNER_DATABASE_URL` (external databases, spec §3.6), `LEGACY_DATABASE_URL` (cutover only), `PG_INSTANCE` (metrics label); `PG_LEGACY_DATABASE` only if the live-prod path of spec §6.2 is taken (Task 9).
- The canonical database list is spec §1 (eight databases: six service, two external Ory Kratos).

## Review Focus

1. Baseline ≠ real schema (constraint / index / default ACL / trigger lost) — `TestBaselineMatchesLegacy` (Task 2) and the live-DB diff in `split.sh` preflight (Task 8).
2. Triggers fire during the copy and re-emit outbox events — `TestSplitCopy` asserts outbox counts equal (Task 8).
3. Sequences not advanced in the new DB — `VerifyCopy` sequence check, `TestSplitCopy` (Task 8).
4. Hidden cross-DB SQL masked by the combined test DB — `TestNoForeignSchemaSQL` (Task 5), `StartServiceDBs` smokes (Task 4), e2e on `dticket-split` (Task 7).
5. DSN mix-up (fallback, sale lock on wrong instance, PgBouncer route) — `VerifyDatabase` with the service's own constant at every pool start, `TestServicesRefuseForeignDatabase` (Task 6), fallback removal (Task 5), `tools/k8s/manifests.test.mjs` (Tasks 6, 9).

---

### Task 1: Move the legacy chains; schema-dump harness

No behaviour change: `UpAll` & co. read the same SQL from its new place.

**Files:**
- Move: `backend/migrations/000NN_*.sql` → `backend/migrations/legacy/public/`; `backend/migrations/{identity,catalog,commerce,waitingroom,ticketing,notification}/*` → `backend/migrations/legacy/<svc>/` (`git mv`, contents unchanged).
- Move: `backend/migrations/embed.go` logic (`UpAll`, `Up`, `adoptPrisma`, `DownService`, `DownTo`, `Seed`, `SeedRoles`) → `backend/migrations/legacy/legacy.go` (package `legacy`); `backend/migrations/*_int_test.go` → `backend/migrations/legacy/`.
- Keep: `backend/migrations/embed.go` as a thin re-export (`UpAll = legacy.UpAll` …) so `cmd/migrate`, `internal/testkit/pg.go`, `internal/catalog/handler_int_test.go`, `internal/wr/adapters/event_availability_proj_int_test.go` compile unchanged.
- Create: `backend/migrations/schemadump/schemadump.go`, `schemadump_int_test.go`.

**Interfaces:**
- `schemadump.Dump(ctx context.Context, c testcontainers.Container, db, schema string) (string, error)` — runs `pg_dump --schema-only --no-owner -n <schema> -U dticket -d <db>` via `c.Exec`, returns `Normalize(out)`.
- `schemadump.Normalize(dump string) string` — drops `--` comments, blank lines, `SET …;`, `SELECT pg_catalog.set_config(…)`, `\restrict`/`\unrestrict` lines; rewrites `ALTER DEFAULT PRIVILEGES FOR ROLE dticket IN SCHEMA` → `ALTER DEFAULT PRIVILEGES IN SCHEMA`.
- `schemadump.Facts(ctx, conn *pgx.Conn, schema string) (string, error)` — sorted text of `pg_extension` in schema, `pg_db_role_setting` for `svc_<schema>`, `pg_default_acl` for schema.

- [ ] **Step 1: Failing tests** (`schemadump_int_test.go`, tag `int`): `TestNormalizeStripsNoise` (unit, no tag: input with `\restrict abc`, `SET x;`, comments → only DDL); `TestDumpDetectsDiff` — one container, DBs `a`, `b`, both `legacy.UpAll`; `Dump(a, "commerce") == Dump(b, "commerce")`; then `ALTER TABLE commerce.orders ALTER COLUMN status DROP DEFAULT` on `b` → dumps differ.
- [ ] **Step 2: Run, expect FAIL** — `cd backend && go test ./migrations/schemadump/ && go test -tags int ./migrations/schemadump/`.
- [ ] **Step 3: Implement** the move (`git mv`) and `schemadump`. `legacy.FS` embeds `public/*.sql`; `legacy.Schemas` the six `legacy/<svc>` FS.
- [ ] **Step 4: Verify** — `cd backend && go build ./... && go test ./... && go test -tags int ./migrations/... ./internal/testkit/...` green (moved tests unchanged).
- [ ] **Step 5: Commit** — `git add backend/migrations` → `GO-API-147 refactor(migrations): legacy chains under migrations/legacy; schemadump harness`. (trailer: `Co-Authored-By: Claude Fable 5.2 <noreply@anthropic.com>`)

### Task 2: Per-service baselines, proven equal

**Files:**
- Create: `backend/migrations/<svc>/00001_baseline.sql` + `embed.go` (`Schema`, `FS`) for each of the six services (generated).
- Create: `backend/migrations/services.go` — the new registry (spec §3.6).
- Create: `backend/migrations/legacy/baseline_int_test.go`.

**Interfaces:**
- `type Kind int` (`KindService`, `KindExternal`); `type Database struct{ Name string; Kind Kind; FS fs.FS /* nil for external */ }`; `func (d Database) Role() string { return "svc_" + d.Name }`; `func (d Database) OwnerEnv() string` (`strings.ToUpper(d.Name) + "_OWNER_DATABASE_URL"`).
- `migrations.Databases` = the eight of spec §1 in order identity, catalog, commerce, waitingroom, ticketing, notification, kratos_customer, kratos_staff; `migrations.Services()` = the `KindService` subset (what `-service=all` applies).
- `migrations.UpService(ctx context.Context, d Database, ownerURL string) error` and `migrations.UpServiceTo(ctx, d, ownerURL string, version int64) error` — refuse `KindExternal` (`ErrExternalDatabase`: "migrated by its own tool"); `CREATE SCHEMA IF NOT EXISTS <svc>` then goose Up with store `<svc>.goose_db_version`, search_path `<svc>`. Refuses when `public.goose_db_version` exists (`ErrLegacyDatabase`, message names `ops/runbooks/db-split.md`).
- Baseline header (before the dump body): `CREATE ROLE svc_<svc> NOLOGIN` if absent (DO block), `ALTER ROLE svc_<svc> SET search_path = <svc>`, `REVOKE ALL ON SCHEMA <svc> FROM PUBLIC`, `GRANT USAGE, CREATE ON SCHEMA <svc> TO svc_<svc>`, default privileges as 00018, `REVOKE ALL ON SCHEMA public FROM PUBLIC`. Down: always `RAISE EXCEPTION 'the baseline is not reversible: drop the database'` (spec §3.2).

- [ ] **Step 1: Failing tests** (`baseline_int_test.go`, tag `int`):
  - `TestGenerateBaselines` (writes files only with `-update`; without it, asserts the committed file equals what would be generated).
  - `TestBaselineMatchesLegacy` — per service: DB `legacy` via `legacy.UpAll`; DB `fresh_<svc>` via `migrations.UpServiceTo(…, 1)` (the baseline alone, never later migrations); `schemadump.Dump` equal and `schemadump.Facts` equal (diff printed on failure).
  - `TestBaselinesComposable` — all six `UpService` into one DB; repeat run applies nothing.
  - `TestNoCrossSchemaDependency` — in the legacy DB: no `pg_constraint` FK, `pg_depend` edge (types, functions, sequences owned-by) from a service schema to another service schema or `public`.
  - `TestEveryTableHasReplicaIdentity` — on a DB at the chain's **head** (`UpService`): every table in the six schemas has a PK or `REPLICA IDENTITY FULL/INDEX` (needed by logical replication, spec §6.2).
  - `TestBaselineDownRefuses` — goose down from version 1 fails with `not reversible`; the schema is intact.
  - `TestLegacyChainFrozen` — file list of `legacy/` equals the pinned list (versions per Global Constraints).
  - `TestUpServiceRefusesLegacyDB` — `UpService` on a `legacy.UpAll` DB → `errors.Is(err, ErrLegacyDatabase)`.
- [ ] **Step 2: Run, expect FAIL** — `cd backend && go test -tags int ./migrations/legacy/ -run 'Baseline|CrossSchema|ReplicaIdentity|Frozen|RefusesLegacy|DownRefuses'`.
- [ ] **Step 3: Implement** `UpService`, the generator (inside `TestGenerateBaselines`, `-update` flag), run `go test -tags int ./migrations/legacy -run TestGenerateBaselines -update`, review each generated file by eye (no `OWNER TO`, no `dticket` literal, `$$` bodies wrapped in `-- +goose StatementBegin/End`). The generated baseline is never edited by hand. If `TestEveryTableHasReplicaIdentity` names a table without a key, add `backend/migrations/<svc>/00002_replica_identity.sql` (a primary key where a natural one exists, else `REPLICA IDENTITY FULL`); `TestBaselineMatchesLegacy` is unaffected because it stops at version 1. The legacy chains stay frozen; the live-source fix (`ALTER TABLE … REPLICA IDENTITY FULL` before the publication) is a runbook line, only needed on the live-prod path (Task 9).
- [ ] **Step 4: Verify** — same command PASS; `go test ./...` green.
- [ ] **Step 5: Commit** — `git add backend/migrations/{identity,catalog,commerce,waitingroom,ticketing,notification} backend/migrations/services.go backend/migrations/legacy/baseline_int_test.go` → `GO-API-147 feat(migrations): per-service baselines proven equal to the legacy chains`. (trailer: `Co-Authored-By: Claude Fable 5.2 <noreply@anthropic.com>`)

### Task 3: `cmd/migrate` per-service mode

**Files:**
- Modify: `backend/cmd/migrate/main.go`, `main_test.go`.
- Create: `backend/migrations/bootstrap.go` (`CreateDatabases`), `backend/migrations/seed.go`.
- Split: `backend/migrations/seed/dev.sql` → `seed/catalog.sql` (category, venue, media_asset, event, show, catalog ticket_type definitions) and `seed/commerce.sql` (commerce inventory rows); `seed/roles-dev.sql` takes the role list from `dticket.svc_roles`.

**Interfaces:**
- `type ServiceDSNs map[string]string` (database name → owner URL); `func ServiceDSNsFromEnv(env map[string]string) (ServiceDSNs, error)` reads `Database.OwnerEnv()` for all eight registry entries (unset ones are absent).
- `func pickMode(env) (mode string, err error)` — `"services"` if any owner URL, `"legacy"` if only `DATABASE_URL`, error if both.
- `migrations.CreateDatabases(ctx, dsns ServiceDSNs) error` — for every registry entry present in `dsns`, per distinct instance (host:port), on dbname `postgres`: `CREATE DATABASE` (outside tx), role NOLOGIN if absent, `REVOKE CONNECT, TEMPORARY ON DATABASE … FROM PUBLIC`, `GRANT CONNECT … TO svc_<db>`; for `KindExternal` also `GRANT USAGE, CREATE ON SCHEMA public TO svc_<db>` (connected to that DB; no `ALTER SCHEMA … OWNER TO`, which a non-superuser cannot do on PG16 without `SET` on the role). Idempotent. A selected `KindService` entry without its owner URL is an error (as `-service`); a `KindExternal` entry without one is skipped (prod adds the Ory URLs in the Ory phase).
- `migrations.SeedService(ctx, svc, ownerURL string) error` (catalog, commerce have files; others no-op); `migrations.SeedRoles(ctx, url, password string, roles ...string) error` — dev gives every role on that instance LOGIN, the two `svc_kratos_*` included (Ory's dev DSN uses `SVC_DB_PASSWORD`).
- Flags: `-service` (default `all` = the six `KindService` entries; naming an external one → exit 2 `external database: migrated by its own tool`), `-create-databases`, `-seed`, `-backfill-event-state` (pools from `CATALOG_`/`COMMERCE_OWNER_DATABASE_URL`), `-down-to=N -service=<svc>`; `-down-service` refused in services mode. Legacy mode = today's code path via `legacy`, prints `DEPRECATED: legacy monolith mode (DATABASE_URL)`.

- [ ] **Step 1: Failing tests** — `main_test.go`: `TestPickMode` (both set → error; none → legacy default URL as today); `TestServiceDSNsFromEnv_MissingSelected` (`-service=commerce` without `COMMERCE_OWNER_DATABASE_URL` → error naming it); `TestServiceFlagRefusesExternal` (`-service=kratos_staff` → exit-2 error). `backend/migrations/bootstrap_int_test.go`: `TestCreateDatabasesIdempotent` (eight URLs, twice; `has_database_privilege('svc_catalog','commerce','CONNECT')` false, own true; `kratos_customer`'s `public` owned by `svc_kratos_customer`; with the two Kratos URLs unset they are not created); `TestCreateDatabasesAsNonSuperuser` — the same run as a role `migrator` with only `CREATEDB CREATEROLE` (no superuser; Cloud SQL's `cloudsqlsuperuser` shape) succeeds, and `svc_kratos_staff` can then create a table in `public` of `kratos_staff`; `TestSeedPerServiceThenBackfill` (create + up + seed catalog & commerce + backfill → `commerce.sale_event` count = seeded events).
- [ ] **Step 2: Run, expect FAIL** — `cd backend && go test ./cmd/migrate/ && go test -tags int ./migrations/ -run 'CreateDatabases|SeedPerService'`.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Verify** — same PASS; `go build ./cmd/migrate`; legacy mode against a testcontainer still works (`TestUpAllFreshAndRepeat` in `legacy` green).
- [ ] **Step 5: Commit** — `git add backend/cmd/migrate backend/migrations/bootstrap.go backend/migrations/bootstrap_int_test.go backend/migrations/seed.go backend/migrations/seed` → `GO-API-147 feat(migrate): one owner DSN per service database; create-databases; per-database seed`. (trailer: `Co-Authored-By: Claude Fable 5.2 <noreply@anthropic.com>`)

### Task 4: Testkit on baselines; isolation across databases

**Files:**
- Modify: `backend/internal/testkit/pg.go`.
- Create: `backend/migrations/isolation_int_test.go` (replaces `TestServiceRolesIsolated`, `TestSchemaLocalSequences` moves with it; the legacy one is deleted from `legacy/schemas_int_test.go`).
- Modify: the 2 users of `testkit.LegacyURL` → a local helper in `migrations/legacy`.

**Interfaces:**
- `testkit.StartPG(t) string` — same signature, same `TestSearchPath`; DB name `dticket_test`; applies the six baselines via `migrations.UpService` (one DB).
- `type ServiceDBs struct{ owner map[string]string }`; `testkit.StartServiceDBs(t testing.TB) *ServiceDBs` — one container, `migrations.CreateDatabases` for all eight + `UpService` per `KindService` entry + `SeedRoles` with `ServicePassword`; `(*ServiceDBs).Owner(svc) string`, `(*ServiceDBs).Service(t, svc) string` (role `svc_<svc>`, `search_path=<svc>`).
- Removed: `testkit.LegacyURL` (moved), `testkit.ApplyOps` stays until Task 5.

- [ ] **Step 1: Failing test** `TestDatabasesIsolated` over all eight registry entries: for each role r and DB d: `pgx.Connect` as r to d — own DB succeeds; any other DB fails with `pgconn.PgError.Code == "42501"`; for a service DB `SHOW search_path` = `<svc>` and `CREATE TABLE public.x()` fails `42501`; for an external DB `CREATE TABLE public.x()` succeeds (`USAGE, CREATE` on `public`).
- [ ] **Step 2: Run, expect FAIL** — `cd backend && go test -tags int ./migrations/ -run TestDatabasesIsolated`.
- [ ] **Step 3: Implement**; run the whole int suite.
- [ ] **Step 4: Verify** — `cd backend && go test -tags int ./...` green (49 `StartPG` files unchanged), `make test-int` green.
- [ ] **Step 5: Commit** — `git add backend/internal/testkit/pg.go backend/migrations/isolation_int_test.go backend/migrations/legacy` → `GO-API-147 test(testkit): baselines in the test DB; per-service databases and cross-database isolation`. (trailer: `Co-Authored-By: Claude Fable 5.2 <noreply@anthropic.com>`)

### Task 5: Remove cross-database rollback modes and the DATABASE_URL fallback

**Files:**
- Modify: `backend/internal/api/config.go` (`CUSTOMER_SOURCE`, `SALE_STATE_SOURCE`, `GUARD_QUEUE_SOURCE`, `IDENTITY_MODE`, `TICKETING_MODE`, `NOTIFICATION_MODE`), `backend/internal/wr/config/config.go` (`WR_ORDER_EVENTS`, `WR_AVAILABILITY_SOURCE`/`AVAILABILITY_SOURCE`, `DATABASE_URL` fallback), `backend/internal/api/catalog_config.go` (fallback), `backend/internal/commerce/app/app.go`, `backend/cmd/identity/main.go:107`, `backend/cmd/ticketing/main.go:78`, `backend/cmd/notification/main.go:75`.
- Delete code: `internal/orders/customerproj.go` table source, `internal/blocklist/source.go` `TableSource`, `catalog.SaleFromCatalog` branches (`internal/orders/create.go`, `internal/orders/list.go`, `internal/guard/queues.go`), wrpg directory (`internal/guard/queueproj.go`), `internal/wr/adapters/order_events.go` `PgOutboxSource`, `internal/wr/adapters/event_availability_pg.go`, outbox `CarriedOrders` (`internal/wr/pg/repo.go`), controller wiring (`internal/wr/controller/controller.go`, `order_consumer.go`); their tests; `backend/migrations/ops/` (5 files), `OpsFS`, `testkit.ApplyOps`; Makefile `test-int` wrpg line.
- Modify: `internal/orders/saleproj/drift.go` → two pools; `app.go` `runCheckProjection` reads `CATALOG_OWNER_DATABASE_URL` + `COMMERCE_OWNER_DATABASE_URL`.
- Create: `backend/internal/archtest/foreign_schema_test.go`.

**Interfaces:**
- Removed values → `fmt.Errorf("%s=%s was removed with database-per-service (GO-API-147): services read each other only through their projections; rollback = previous image (docs/system/operations.md)")`.
- `saleproj.Drift(ctx context.Context, catalog, commerce *pgxpool.Pool) (map[string]int, error)` — same keys (`DriftMissing`, `DriftVersion`, `DriftDescriptive`, `DriftSaleState`), same `DriftSettle`.
- `archtest.Vocabulary(fsys ...fs.FS) map[string]string` — `<schema>.<object>` → schema, extracted from the six `00001_baseline.sql` (and later chain files) by matching `CREATE (TABLE|VIEW|MATERIALIZED VIEW|SEQUENCE|TYPE|FUNCTION|INDEX) <schema>.<name>`; the only names the scan knows.
- `archtest.Owner` map: package path prefix → service (`internal/orders`, `internal/guard`, `internal/payments`, `internal/inventory` … → commerce; `internal/wr` → waitingroom; `internal/catalog*` → catalog; `internal/identity` → identity; `internal/tickets` → ticketing; `internal/notification`, `internal/mail` → notification; shared packages (`internal/platform`, `outbox`, …) → none, must use unqualified names).

- [ ] **Step 1: Failing tests** — config tests: each removed value → error containing `was removed with database-per-service` (`TestLoadConfig_RemovedRollbackModes`, table-driven in `internal/api` and `internal/wr/config`); `TestLoadConfig_NoDatabaseURLFallback` per service (only `DATABASE_URL` set → error naming `<SVC>_DATABASE_URL`); `TestNoForeignSchemaSQL` (scans non-test `.go` under `internal/` and `cmd/` with `go/parser`; a string literal containing a `Vocabulary` name not preceded by a letter, digit or `.`, not followed by a letter, digit, `_`, `.` or `-`, and whose schema ≠ the package owner → fail with file:line); `TestNoForeignSchemaSQL_IgnoresNonRelations` (fixture literals `"dticket.commerce.order.v1"`, `"/dticket.commerce.v1.SaleStateService/Get"`, a consumer-group id, the event types `"catalog.event.state"` (`internal/tickets/schedule.go:28`) and `"identity.customer.state"` (`internal/platform/outboxrelay/routes.go:41`) → no finding; `"SELECT 1 FROM catalog.event"` in a commerce-owned fixture package → finding); `drift_int_test.go` on `StartServiceDBs` (catalog DB + commerce DB) reproduces the existing drift cases.
- [ ] **Step 2: Run, expect FAIL** — `cd backend && go test ./internal/api/ ./internal/wr/config/ ./internal/archtest/ ./cmd/... && go test -tags int ./internal/orders/saleproj/`.
- [ ] **Step 3: Implement** the deletions; `rg -n 'SaleFromCatalog|TableSource|PgOutboxSource|PgEventAvailability|wrpg|ApplyOps|OpsFS|grant-.*\.sql|inprocess' backend` returns only the refusal messages and docs links.
- [ ] **Step 4: Verify** — `cd backend && go vet ./... && go test ./... && go test -tags int ./...` green.
- [ ] **Step 5: Commit** — `git add` the modified/deleted paths explicitly (`git add -u backend` is allowed only after `git status --short backend` shows nothing outside the listed files) → `GO-API-147 refactor(services): remove cross-database rollback modes and the DATABASE_URL fallback`. (trailer: `Co-Authored-By: Claude Fable 5.2 <noreply@anthropic.com>`)

### Task 6: Compose with three instances, PgBouncer routes, VerifyDatabase

**Files:**
- Modify: `docker-compose.yml` (services `pg-commerce`, `pg-wrcat`, `pg-core` with named volumes, ports `127.0.0.1:5441/5442/5443`, `max_connections` 150 / 150 / 200 (`pg-core`, spec §4.1), healthchecks; `postgres` → `profiles: ["legacy"]`, no host port; every service DSN; `migrate` env = the eight owner URLs (the two Kratos ones create empty databases on `pg-core`), command `["-create-databases", "-service=all", "-seed", "-backfill-event-state"]`, depends on the three), `docker-compose.scale.yml` (DSN overrides if any), `infra/pgbouncer/pgbouncer.ini` (explicit `[databases]`, spec §4.1; drop global `max_db_connections`), `infra/pgbouncer/entrypoint.sh` (unchanged roles), `.env.example`, `tools/dev/autoscale/up.sh`, `tools/k8s/manifests.test.mjs`, `package.json` (`db:migrate`, `db:seed` use owner URLs from `.env.example`).
- Modify: `backend/internal/platform/pg.go` (`VerifyDatabase`), `backend/internal/platform/pg_int_test.go`; the pool constructors of every service, each passing its own constant: `internal/commerce/app/app.go` (`pool`, `wpool`, `rpool`; `app.Schema`), `cmd/catalog/main.go` (request, worker and sale-lock pools, `api.CatalogSchema`), `cmd/identity/main.go`, `cmd/ticketing/main.go`, `cmd/notification/main.go`, `cmd/queue/main.go` (`config.Schema`).
- Create: `backend/internal/commerce/app/database_int_test.go`, `backend/cmd/catalog/database_int_test.go`.

**Interfaces:**
- `platform.VerifyDatabase(ctx context.Context, pool *pgxpool.Pool, want string, dev bool) error` — the same definition as spec §3.4: `want` is the caller's service constant, never the DSN's dbname; `current_database()` = `want`, or (`dev`) prefix `dticket_test`; error `pg database is %q, want %q: check <SVC>_DATABASE_URL`. Not called inside `NewPGPool` (it does not know the service).

- [ ] **Step 1: Failing tests** — `TestVerifyDatabase` (pool on `commerce` of `StartServiceDBs`: `want` `commerce` ok; `want` `catalog` → error; DB `dticket_test` accepted only with `dev`); `TestServicesRefuseForeignDatabase` — commerce `app.Run` with `COMMERCE_DATABASE_URL` = svc-role URL of the **catalog** DB (role granted CONNECT for the test) returns an error containing `want "commerce"`; catalog with `CATALOG_SALE_LOCK_DATABASE_URL` pointing at the `waitingroom` DB refuses likewise; manifests test: compose/up.sh DSNs — service DSN host `pgbouncer:6432` with path `/<svc>`, sale lock `@pg-wrcat:5432/catalog`, owner URLs direct to the right instance per spec table, no DSN path `/dticket` left outside the `legacy` profile.
- [ ] **Step 2: Run, expect FAIL** — `cd backend && go test -tags int ./internal/platform/ ./internal/commerce/app/ ./cmd/catalog/ -run 'VerifyDatabase|RefuseForeignDatabase'` and `node --test tools/k8s/manifests.test.mjs`.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Verify on a throwaway project** (live stack untouched): `docker compose -p dticket-split --profile full up -d --build --wait --scale kafka-init=0 && docker compose -p dticket-split --profile full run --build --rm kafka-init`; `docker compose -p dticket-split exec pg-wrcat psql -U dticket -d postgres -Atc "SELECT datname FROM pg_database ORDER BY 1"` lists `catalog waitingroom`; `psql "postgres://svc_catalog:dticket-svc-dev@localhost:6432/commerce"` refused; all services healthy. Then `docker compose -p dticket-split --profile full down` (no `-v`; named volumes of the throwaway project stay — owner may delete them later by hand).
- [ ] **Step 5: Commit** — `git add docker-compose.yml docker-compose.scale.yml infra/pgbouncer/pgbouncer.ini .env.example tools/dev/autoscale/up.sh tools/k8s/manifests.test.mjs package.json backend/internal/platform/pg.go backend/internal/platform/pg_int_test.go backend/internal/commerce/app backend/cmd/catalog backend/cmd/identity backend/cmd/ticketing backend/cmd/notification backend/cmd/queue` → `GO-API-147 feat(compose): three Postgres instances, PgBouncer routes per database, pools verify their database`. (trailer: `Co-Authored-By: Claude Fable 5.2 <noreply@anthropic.com>`)

### Task 7: e2e and tools address one database each

**Files:**
- Modify: `e2e/chaos/harness.ts` (`psql(sql: string, db: ServiceDb = 'commerce')`; `ServiceDb` → compose service `pg-commerce|pg-wrcat|pg-core` and `-d <db>`), `e2e/security/sec.ts` (line ~341 join split: commerce `ticket_type` then catalog `show`/`event`), `e2e/checkout-fixtures.ts` (venue/event/show inserts → `catalog`; inventory → `commerce`), `tools/dev/order-paid.ts` (`COMMERCE_OWNER_DATABASE_URL`), `tools/loadtest/wr-stress/invariants-check.mjs`, `tools/loadtest/wr-stress/pg-activity.sh`, `tools/dev/autoscale/{smoke,verify}.mjs`, `tools/invariants/invariants.test.mjs` (new rule: every `psql(` call in e2e names a db when its SQL qualifies a non-commerce schema; no SQL string names two service schemas).

- [ ] **Step 1: Failing test** — `node --test tools/invariants/invariants.test.mjs` with the new rule fails on today's code.
- [ ] **Step 2: Implement**; `rg -n "dticket-full-postgres-1|-d', 'dticket'|/dticket\b" e2e tools` empty (except backup/legacy references).
- [ ] **Step 3: Verify** on `dticket-split`: `E2E_COMPOSE_PROJECT=dticket-split pnpm e2e` and `pnpm e2e:chaos` (scale stack on `dticket-split`) green; then `down` without `-v`.
- [ ] **Step 4: Commit** — `git add e2e tools` (paths listed above only) → `GO-API-147 test(e2e): one database per psql call; no cross-schema joins in tools`. (trailer: `Co-Authored-By: Claude Fable 5.2 <noreply@anthropic.com>`)

### Task 8: Dev data cutover

**Files:**
- Create: `backend/migrations/verifycopy.go`, `backend/migrations/verifycopy_int_test.go`, `tools/dev/db-split/split.sh`, `tools/dev/db-split/backup.sh`, `tools/dev/db-split/README.md` (short: usage only).
- Modify: `backend/cmd/migrate/main.go` (`-verify-copy`, `-service` narrowing).

**Interfaces:**
- `migrations.VerifyCopy(ctx context.Context, legacyURL string, dsns ServiceDSNs, services []string) (Report, error)`; `type Report struct{ Mismatches []Mismatch; Tables, Sequences int }`; `type Mismatch struct{ Service, Object, Check string; Legacy, New string }`. Checks per spec §6.3 (row counts, sequence `last_value` ≥, sessions by state incl. ENDED, commerce counters, orders by status, unpublished outbox, customers by status).
- `split.sh -p <project> [--dry-run]` — steps 1–7 of spec §6.1; every docker call is `docker compose -p "$P" …`; aborts on the first failing step (`set -euo pipefail`); writes `.dev/backups/db-split-<ts>/{globals.sql,dticket.dump,counts-before.json,verify.json}`; refuses if any target table has rows; copy uses `PGOPTIONS='-c session_replication_role=replica' pg_restore --data-only --single-transaction` executed inside the target container against `postgres:5432` (source) via pipe; never runs `down -v`, `volume rm`, `DELETE`, `TRUNCATE`.

- [ ] **Step 1: Failing test** `TestSplitCopy` (tag `int`): legacy DB (`legacy.UpAll` + seed) with ENDED + ACTIVE sessions, an unpublished `commerce.outbox` row, `nextval` advanced on `commerce.outbox` seq; copy via the same `pg_dump`/`pg_restore` commands as `split.sh` (container exec) into `StartServiceDBs`; `VerifyCopy` → zero mismatches and `waitingroom.outbox` count unchanged (no trigger fired); then `UPDATE` one copied row → mismatch reported.
- [ ] **Step 2: Run, expect FAIL** — `cd backend && go test -tags int ./migrations/ -run TestSplitCopy`.
- [ ] **Step 3: Implement**; `bash -n tools/dev/db-split/*.sh`; `split.sh -p dticket-split --dry-run` on the Task 6 throwaway project (seeded legacy container started with `--profile legacy`) prints the plan and passes preflight.
- [ ] **Step 4: Run on the live stack** — `tools/dev/db-split/split.sh -p dticket-full`; check `verify.json` has no mismatches, ENDED session count equals `counts-before.json`; then `pnpm full:up`; `pnpm e2e` smoke subset green; `docker compose -p dticket-full ps postgres` shows the legacy container stopped (not removed). Repeat for `-p dticket` only if `docker compose -p dticket ps -a postgres` lists one.
- [ ] **Step 5: Commit** — `git add backend/migrations/verifycopy.go backend/migrations/verifycopy_int_test.go backend/cmd/migrate/main.go tools/dev/db-split` → `GO-API-147 feat(ops): dev cutover to per-service databases with backup and copy verification`. (trailer: `Co-Authored-By: Claude Fable 5.2 <noreply@anthropic.com>`)

### Task 9: k8s prod-gcp and the prod runbook

**Decision first (spec §6.2):** check whether prod holds data (`gcloud sql instances list`; if `dticket-pg` exists, `SELECT count(*) FROM commerce.orders` and `identity.customer`). Empty or absent → **provision fresh**: the three instances are created empty by `gcp-setup.md` §4 and the migrate Job; `ops/runbooks/db-split.md` is **not** written and `PG_LEGACY_DATABASE` is not added. Live → also write the runbook below and add `PG_LEGACY_DATABASE` (accepted by `VerifyDatabase` only while set; removed by the follow-up ticket).

**Files:**
- Modify: `deploy/k8s/overlays/prod-gcp/config.yaml` (DSN samples per instance A/B/C, `PG_INSTANCE` per service ConfigMap), `deploy/k8s/base/jobs/migrate.yaml` (args `["-create-databases", "-service=all", "-backfill-event-state"]`, comment), `deploy/k8s/README.md` (Secret table: `dticket-migrate` = six `<SVC>_OWNER_DATABASE_URL`), `deploy/k8s/overlays/dev-hpa/*` if a DSN appears, `tools/k8s/manifests.test.mjs`, `ops/runbooks/gcp-setup.md` §4 (three instances, C at `max_connections=300`, flags, roles per instance incl. `svc_kratos_*` LOGIN created with the Ory phase, budgets per spec §4.3).
- Create (live-prod path only): `ops/runbooks/db-split.md` — spec §6.2 as an executable checklist: logical-decoding flag, publication per schema (excluding `goose_db_version`), `REPLICA IDENTITY` fixes from Task 2, subscription, per-service window order (notification → ticketing → identity → catalog → waitingroom → commerce), sequence `setval` script, `migrate -verify-copy -service=<svc>`, Secret swap, reverse subscription for 24 h (forward subscription dropped first, `origin = none`, `copy_data = false`), rollback per service, old instance kept 14 days, caveats to confirm with `gcloud` (`session_replication_role`, managed pooling on N-2).

- [ ] **Step 1: Failing test** — manifests test: every prod `*_DATABASE_URL` sample path is `/<svc>` and host is the instance placeholder of spec §1 (`A_IP` commerce; `B_IP` catalog, waitingroom, sale lock `:5432`; `C_IP` identity, ticketing, notification); migrate Job args contain `-create-databases`; README lists `<SVC>_OWNER_DATABASE_URL` for `dticket-migrate` and no `DATABASE_URL`.
- [ ] **Step 2: Run, expect FAIL** — `node --test tools/k8s/manifests.test.mjs`.
- [ ] **Step 3: Implement**; `kubectl kustomize deploy/k8s/overlays/prod-gcp >/dev/null` succeeds.
- [ ] **Step 4: Verify** — manifests test PASS.
- [ ] **Step 5: Commit** — `git add deploy/k8s tools/k8s/manifests.test.mjs ops/runbooks/gcp-setup.md` (+ `ops/runbooks/db-split.md` on the live path) → `GO-API-147 feat(deploy): three Cloud SQL instances, per-database secrets, prod split runbook`. (trailer: `Co-Authored-By: Claude Fable 5.2 <noreply@anthropic.com>`)

### Task 10: System docs

**Files:**
- Modify: `docs/system/architecture.md` (topology), `docs/system/data-model.md` (database per service, schema inside), `docs/system/operations.md` (env tables: owner URLs, removed modes, "Cờ khởi động và rollback" + "Rollback theo dịch vụ" + "Rollback schema" rewritten for per-database; "Kết nối Postgres" budgets per instance; "Reset DB dev" per instance, never `down -v`), `docs/system/testing.md` (`StartPG` vs `StartServiceDBs`, equivalence test, `-update`), `docs/system/decisions.md` (ADR line: database per service, schema kept inside). Not `docs/system/diagrams/*`.

- [ ] **Step 1:** `rg -n 'grant-.*\.sql|CUSTOMER_SOURCE=table|SALE_STATE_SOURCE=catalog|GUARD_QUEUE_SOURCE=wrpg|WR_ORDER_EVENTS=outbox|=tables|_MODE=inprocess|/dticket\?' docs/system ops` → only "removed" mentions remain.
- [ ] **Step 2:** `node --test tools/k8s/manifests.test.mjs tools/invariants/invariants.test.mjs` green (they read docs).
- [ ] **Step 3: Commit** — `git add docs/system/architecture.md docs/system/data-model.md docs/system/operations.md docs/system/testing.md docs/system/decisions.md` → `GO-API-147 docs(system): database per service`. (trailer: `Co-Authored-By: Claude Fable 5.2 <noreply@anthropic.com>`)

## Follow-up (separate ticket, after prod cutover)

Delete `backend/migrations/legacy/` (chains, data-move tests, legacy mode of `cmd/migrate`, `LEGACY_DATABASE_URL`, `PG_LEGACY_DATABASE`, `-verify-copy`), the `legacy` compose profile, and the old Cloud SQL instance after its final archive dump.
