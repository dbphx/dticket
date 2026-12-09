# Database per Service — Design

Date: 2026-12-09 · Ticket: GO-API-147 · Plan: `docs/superpowers/plans/2026-12-09-db-per-service.md`

## 1. Intent

Today every service has its own schema and role, but they all live in one Postgres database `dticket` (schemas
`identity, catalog, commerce, waitingroom, ticketing, notification`, plus the legacy `public`). Isolation holds
only because of grants (`TestServiceRolesIsolated`), and a handful of rollback modes still read across schemas.
One database also means one failure domain, one connection budget and one maintenance window for everything.

Target: **one database per service**, each owned by its service role, each placeable on any Postgres instance by
DSN alone. Prod runs three Cloud SQL instances:

| Instance | Prod name | Databases | Why together |
|---|---|---|---|
| A | `dticket-pg-commerce` | `commerce` | hot path: inventory, holds, orders, payments. Must stay one DB: oversell guarantees rely on single-DB transactions and CHECK constraints. |
| B | `dticket-pg-wrcat` | `waitingroom`, `catalog` | sale-day read/write burst on the queue; catalog's direct sale-lock DSN |
| C | `dticket-pg-core` | `identity`, `ticketing`, `notification`, `kratos_customer`, `kratos_staff` | steady, low-rate (the two Ory Kratos databases: architecture v2 §11, §3.6 here) |

This table is the **canonical database list** (eight databases). `docs/superpowers/specs/2026-12-09-architecture-v2-design.md`
§11 refers to it; a database added later is added here first.

## 2. Goals / non-goals

Goals
- Each service connects to its own database `<svc>` as `svc_<svc>`; no role can `CONNECT` to another service's database.
- Moving a database to another instance = dump/replicate + change its DSNs. No code change.
- Dev compose mirrors prod: three Postgres containers (same `postgres:16-alpine` image), PgBouncer routes by
  database name, catalog's sale lock goes straight to instance B.
- Each service's schema is rebuilt from a squashed **baseline** chain that provably equals today's schema.
- Existing dev data moves with zero loss (backup first, ENDED waiting-room sessions kept, no volume removal).

Non-goals
- No change to the HTTP / gRPC / Kafka contracts or to any table's shape.
- ClickHouse eventlog, Redis, Kafka: untouched.
- No cross-database queries, FDW, or dblink — ever. Data between services keeps flowing outbox → Kafka → projection.
- Read replicas, per-service Cloud SQL tiers tuning beyond the starting values below.

## 3. Decisions

### 3.1 Keep the schema name inside each database (validated)

Database `commerce` contains schema `commerce` (and an empty, locked `public`). Alternatives considered:

| Option | Verdict |
|---|---|
| **A. Schema `<svc>` inside DB `<svc>`** | **Chosen.** Zero SQL change: code and triggers use qualified names (`waitingroom.event_availability`, `commerce.outbox`, `waitingroom.emit_revocation()` with `SET search_path = pg_catalog`); role default `search_path=<svc>` (migration 00030) and `platform.VerifySearchPath` stay valid; `pg_dump -n <svc>` / logical replication `FOR TABLES IN SCHEMA <svc>` map 1:1; the six baselines can also be applied into **one** test database (distinct schema names), which keeps the 49 integration-test files' fixtures working. |
| B. Tables in `public` of each DB | Rewrites every qualified name and the trigger functions, breaks the one-test-DB option, and invites accidental reliance on `public`. Rejected. |
| C. Keep one DB, more instances via logical replication | Not database-per-service. Rejected. |

Inside each new database: `REVOKE ALL ON SCHEMA public FROM PUBLIC`; the service's objects (incl. the `citext`
extension, which already lives in schema `identity` since 00022) are in schema `<svc>`.

### 3.2 Baselines: squash per service

- The current chains move, unchanged, to `backend/migrations/legacy/` (package `legacy`: `000NN_*.sql` →
  `legacy/public/`, `<svc>/` → `legacy/<svc>/`). They are used only by (a) the schema-equivalence test, (b) the
  deprecated legacy mode of `cmd/migrate` until prod cutover, (c) their existing data-move tests. A follow-up
  ticket deletes them after prod cutover.
- New chain per service: `backend/migrations/<svc>/00001_baseline.sql`, goose table `<svc>.goose_db_version` (same
  name as today). Generated, not hand-written: `go test -tags int ./migrations/legacy -run TestGenerateBaselines
  -update` builds a fresh legacy DB (all chains), runs `pg_dump --schema-only --no-owner -n <svc>` inside the test
  container, and writes the file after normalising: drop `SET`/`set_config`/`\restrict`/comment lines, strip
  `FOR ROLE dticket` from `ALTER DEFAULT PRIVILEGES`, wrap `$$`-bodied statements in `StatementBegin/End`, prepend
  `CREATE ROLE svc_<svc> NOLOGIN` (if absent), `ALTER ROLE svc_<svc> SET search_path = <svc>`, the schema grants,
  and `REVOKE ALL ON SCHEMA public FROM PUBLIC`. `-- +goose Down` always refuses (`RAISE EXCEPTION 'the baseline
  is not reversible: drop the database'`): an empty database is dropped as a whole, a non-empty one is never
  dropped by a migration.
- The baseline file is **never edited by hand** after generation. Any fix (e.g. a missing primary key found by
  `TestEveryTableHasReplicaIdentity`) is a forward migration `migrations/<svc>/00002_*.sql`, so
  `TestBaselineMatchesLegacy` (which applies version 1 only) stays a pure equivalence proof.
- Final legacy versions the baselines represent (pinned in the test and the cutover preflight): public 31,
  identity 3, catalog 3, commerce 13, waitingroom 6, ticketing 8, notification 3.
- Freeze: after the baseline commit, no new file may be added under `migrations/legacy/` (test
  `TestLegacyChainFrozen` pins the file list). New migrations go to `migrations/<svc>/00002_*` onward.

### 3.3 What happens to `public` and its data

After 00031, `public` holds only legacy bookkeeping: `outbox`, `inbox`, `job`, `periodic_lease`, `audit_log`,
`goose_db_version` (every service table moved out in 00019–00029). It is **not** migrated to any new database:
- Preflight gate: `public.outbox` has no unpublished row and `public.job` has no pending row (both were handed
  over by 00024/00028); otherwise the cutover stops.
- The old `dticket` database is kept intact and read-only (`ALTER DATABASE dticket SET
  default_transaction_read_only = on`) as the archive and rollback source: dev keeps the old `postgres` container
  and its volume (stopped, compose profile `legacy`); prod keeps the old instance 14 days, then a final
  `pg_dump -Fc` to the backup bucket before deletion (owner decision at that time).

### 3.4 Cross-database rollback modes are removed

Every mode that reads or writes another service's schema becomes a **startup error** naming the replacement
(same pattern as `INVENTORY_ADMIN=inprocess` / `AVAILABILITY_SOURCE=tables` in `internal/api/catalog_config.go`):

| Switch (where) | Removed value | Code removed |
|---|---|---|
| `CUSTOMER_SOURCE` (`internal/api/config.go`) | `table` | `orders` table source (`internal/orders/customerproj.go` read of `identity.customer`), `customerSource` branch in `internal/commerce/app/app.go` |
| `SALE_STATE_SOURCE` (`api/config.go`) | `catalog` | `catalog.SaleFromCatalog` paths: `internal/orders/create.go` (catalog.show/event/ticket_type), `internal/orders/list.go` joins, `internal/guard/queues.go` `showFromCatalog` |
| `GUARD_QUEUE_SOURCE` (`api/config.go`) | `wrpg` | `internal/guard/queueproj.go` waitingroom.* directory; Makefile `test-int` second run |
| `IDENTITY_MODE` (`api/config.go`) | `inprocess` | identity module + `blocklist.TableSource` in commerce app |
| `TICKETING_MODE` / `NOTIFICATION_MODE` (`api/config.go`) | `inprocess` | in-process `tickets.Run`, `notification.Run`, `mail.ApplyIssued` hook, `emailRoutes` inprocess branch |
| `WR_ORDER_EVENTS` (`internal/wr/config/config.go`) | `outbox` | `adapters.PgOutboxSource` (`order_events.go`), outbox `CarriedOrders` join in `internal/wr/pg/repo.go` |
| `WR_AVAILABILITY_SOURCE` / `AVAILABILITY_SOURCE` (wr config) | `tables` | `adapters.PgEventAvailability` (`event_availability_pg.go`) |
| `commerce -check-projection` | one owner DSN | `saleproj.Drift` becomes `Drift(ctx, catalog, commerce *pgxpool.Pool)`: two reads, compared in Go |

Also removed: `backend/migrations/ops/*.sql` (all five, incl. `grant-all-dev.sql`), `migrations.OpsFS`,
`testkit.ApplyOps`, the `TestGrant*Rollback` tests, and the **`DATABASE_URL` fallback** of every service
(`cmd/identity`, `cmd/ticketing`, `cmd/notification`, `internal/commerce/app`, `internal/api/catalog_config.go`,
`internal/wr/config`): each service requires its own `<SVC>_DATABASE_URL`. Rollback from now on is "previous
image + same DSNs" (code) or "DSN back to the old database" (only before the new one took writes, §6).

New guard, one definition (the plan uses the same):
`platform.VerifyDatabase(ctx context.Context, pool *pgxpool.Pool, want string, dev bool) error`. `want` is the
**service's own constant** (`app.Schema` in `internal/commerce/app`, `api.CatalogSchema` in `internal/api/catalog_config.go`, `identity.Schema`, `tickets.Schema`, `notification.Schema`, `config.Schema` in `internal/wr/config` — never derived from the DSN, which could not
catch a wrong DSN), passed by each service for every pool it opens (request, worker, risk, sale lock).
`current_database()` must equal `want`; with `dev` (`platform.IsDevelopment`) a name starting with `dticket_test`
(the combined test DB) is also accepted. No other exception: the per-service images never serve the legacy
`dticket` database (dev switches all services at once, §6.1; prod is provisioned fresh, §6.2). Only if the
live-prod path of §6.2 is taken does `PG_LEGACY_DATABASE=dticket` add `dticket` as an accepted name during the
per-service cutover; it is removed by the follow-up ticket.

### 3.5 Roles and database ACL

Per instance, the migration owner is the instance's `dticket` user (Cloud SQL built-in user, `cloudsqlsuperuser`;
superuser in compose). Each database is owned by `dticket`. `migrate -create-databases` (idempotent, run on the
maintenance DB `postgres` of each instance): `CREATE DATABASE <svc>` if absent, `CREATE ROLE svc_<svc> NOLOGIN`
if absent, `REVOKE CONNECT, TEMPORARY ON DATABASE <svc> FROM PUBLIC`, `GRANT CONNECT ON DATABASE <svc> TO
svc_<svc>`. A role exists only on the instance of its database (dev and prod), so cross-instance access is
impossible by construction and cross-database access on one instance is refused by the ACL.

### 3.6 Registry: service databases and external databases

`migrations.Databases` lists all eight databases of §1 with a kind:

| Kind | Databases | Created by `-create-databases` | Schema owned by | goose chain | `-service=all` |
|---|---|---|---|---|---|
| `Service` | the six of §3.2 | DB, role `svc_<svc>`, ACL | `dticket` (schema `<svc>`, `public` locked) | `migrations/<svc>/` | applies it |
| `External` | `kratos_customer`, `kratos_staff` | DB, role `svc_<db>`, ACL, then `GRANT USAGE, CREATE ON SCHEMA public TO svc_<db>` (no ownership transfer: on PG16 a non-superuser `cloudsqlsuperuser` cannot `ALTER … OWNER TO` a role it cannot `SET ROLE` to) | `dticket`; Ory's migrations, running as `svc_<db>`, own the tables they create in `public` | none: `kratos migrate sql -e --yes` (Ory phase) | skips it; `-service=kratos_customer` → exit 2 "external database: migrated by its own tool" |

Env: `KRATOS_CUSTOMER_OWNER_DATABASE_URL`, `KRATOS_STAFF_OWNER_DATABASE_URL` (owner, direct `:5432`, only for
`-create-databases`). Ory's own DSN (`DSN` in Secret `dticket-kratos-{customer,staff}`) is
`postgres://svc_kratos_customer:PW@C_IP:5432/kratos_customer?sslmode=require` — direct, not through the pooler.
Roles are `NOLOGIN` when created; the login password comes from `SVC_DB_PASSWORD` via `SeedRoles` in dev and from
Secret Manager in prod (`ALTER ROLE … LOGIN PASSWORD` in `ops/runbooks/gcp-setup.md` §4.2, like the other six).
`-create-databases` handles an external entry **only when its owner env is set**, so P0 costs two registry entries
and two `TestDatabasesIsolated` rows: dev compose sets both URLs in P0 (empty databases on `pg-core`), prod adds
them to Secret `dticket-migrate` in the Ory phase — the same mechanism, no new tooling. No dticket service holds
a DSN to them; PgBouncer has no route to them.

## 4. Topology

### 4.1 Dev compose

| Service | Data | Host port | Databases |
|---|---|---|---|
| `pg-commerce` (A) | named volume `pg-commerce` | `127.0.0.1:5441` | `commerce` |
| `pg-wrcat` (B) | named volume `pg-wrcat` | `127.0.0.1:5442` | `waitingroom`, `catalog` |
| `pg-core` (C) | named volume `pg-core` | `127.0.0.1:5443` | `identity`, `ticketing`, `notification`, `kratos_customer`, `kratos_staff` (empty until the Ory phase) |
| `postgres` (legacy) | its existing anonymous volume, untouched | none | `dticket` (read-only archive) — profile `legacy` |

Named volumes fix a latent risk: the old `postgres` service has no named volume (image `VOLUME`), so its data
lives in an anonymous volume. `max_connections`: `pg-commerce` and `pg-wrcat` 150, `pg-core` 200 (room for Ory
Kratos' direct connections, architecture v2 §11.2). Healthcheck `pg_isready` per container.

PgBouncer (`infra/pgbouncer/pgbouncer.ini`): the wildcard `* = host=postgres` goes; explicit routes, so an
unknown database name is refused:

```
[databases]
commerce     = host=pg-commerce port=5432 dbname=commerce     max_db_connections=60
waitingroom  = host=pg-wrcat    port=5432 dbname=waitingroom  max_db_connections=40
catalog      = host=pg-wrcat    port=5432 dbname=catalog      max_db_connections=30
identity     = host=pg-core     port=5432 dbname=identity     max_db_connections=25
ticketing    = host=pg-core     port=5432 dbname=ticketing    max_db_connections=25
notification = host=pg-core     port=5432 dbname=notification max_db_connections=10
```

`[users]` caps stay (commerce 20, waitingroom 20, catalog 15, identity 15, ticketing 15, notification 5,
dticket 5); global `max_db_connections` is removed (per-database caps above). Service DSNs:
`postgres://svc_<svc>:…@pgbouncer:6432/<svc>?search_path=<svc>&target_session_attrs=read-write`.
`CATALOG_SALE_LOCK_DATABASE_URL=postgres://svc_catalog:…@pg-wrcat:5432/catalog?search_path=catalog`.
Owner DSNs (migrate, seed, backfill, audit): `<SVC>_OWNER_DATABASE_URL=postgres://dticket:dticket@pg-<inst>:5432/<svc>`.
`.env.example` (host-run `pnpm dev`) uses `localhost:6432/<svc>` and `localhost:544{1,2,3}/<svc>`.

### 4.2 Prod (GCP)

- Three Cloud SQL Postgres 16 instances, private IP only, regional HA, PITR, managed connection pooling
  (`pool_mode=transaction`, `max_prepared_statements=200`) on each. No Cloud SQL Auth Proxy (not used today:
  private IP + `sslmode=require`; unchanged).
- Starting sizes (tune after k6 staging): A Enterprise Plus `db-perf-optimized-N-8`; B Enterprise Plus
  `db-perf-optimized-N-4`; C Enterprise Plus `db-perf-optimized-N-2` (Enterprise Plus everywhere so every
  instance has managed pooling — verify edition support with `gcloud`, ops/runbooks/gcp-setup.md caveats).
- Secrets: each service Secret keeps its key name; only host/db change, e.g.
  `COMMERCE_DATABASE_URL=postgres://svc_commerce:PW@A_IP:6432/commerce?search_path=commerce&target_session_attrs=read-write&sslmode=require`,
  `CATALOG_SALE_LOCK_DATABASE_URL=postgres://svc_catalog:PW@B_IP:5432/catalog?search_path=catalog&sslmode=require`.
  Secret `dticket-migrate`: `DATABASE_URL` removed, six `<SVC>_OWNER_DATABASE_URL` (direct `:5432`) added (the
  two `KRATOS_*_OWNER_DATABASE_URL` join in the Ory phase, §3.6).
- `deploy/k8s/base/jobs/migrate.yaml` args: `-create-databases -service=all -backfill-event-state`. `-service`
  defaults to `all` everywhere (compose, k8s, `pnpm db:*`); the manifests spell it out.
- NetworkPolicy: unchanged (no egress rules on Postgres today).

### 4.3 Connection budgets per instance (starting values)

Client side (pool per pod × HPA max, from docs/system/operations.md "Kết nối Postgres"):
A: commerce 20 × 10 = 200. B: queue-http 25 × 10 + queue-controller 10 × 2 + catalog 14 × 6 = 354. C: identity
10 × 6 + ticketing 8 × 6 + notification 8 × 6 = 156.

| Instance | `max_connections` | Pooler real conns (per role) | Direct | Headroom |
|---|---|---|---|---|
| A | 300 | `svc_commerce` 150 | migrate/tools 10 | superuser 3, ops ~137 |
| B | 300 | `svc_waitingroom` 100, `svc_catalog` 60 | sale lock 4 × 6 = 24, migrate/tools 10 | ~100 |
| C | 300 | `svc_identity` 50, `svc_ticketing` 40, `svc_notification` 25 (115) | migrate/tools 10; Ory Kratos 79 from its phase (architecture v2 §11.2) | ~95 |

C is created at 300 in P0 (a flag, no cost) so the Ory phase needs no instance restart.
Dev: PgBouncer per-db caps above sum per instance A 60, B 70, C 60, plus direct (sale locks 4 × up to 4 catalog
processes = 16 on B; Ory Kratos on C from its phase; migrate, tests, psql).

## 5. `cmd/migrate` CLI

Mode is chosen by environment:

- **Per-service mode** (any `<SVC>_OWNER_DATABASE_URL` set): `-service=all|<svc>[,<svc>…]` applies each
  service's new chain to its own DSN (`migrations.UpService(ctx, svc, url)`; creates schema `<svc>` first so
  goose's table can exist). Missing DSN for a selected service → exit 2. Refuses a target that looks legacy
  (`public.goose_db_version` exists) with "legacy monolith database: see ops/runbooks/db-split.md".
- `-create-databases`: §3.5 / §3.6 for every registry entry whose owner URL is set, on each distinct instance
  (maintenance DB derived by replacing the dbname with `postgres`).
- `-seed` (APP_ENV dev/test only, unchanged rule): seed is split per database — `seed/catalog.sql`,
  `seed/commerce.sql` (today's `seed/dev.sql` split by table owner); `SVC_DB_PASSWORD` → `SeedRoles(ctx, url, pw,
  roles…)` per instance for the roles living there.
- `-backfill-event-state`: unchanged logic; catalog pool from `CATALOG_OWNER_DATABASE_URL`, commerce pool from
  `COMMERCE_OWNER_DATABASE_URL` (search_path pinned as today).
- `-down-to=N -service=<svc>`: as today, per database, for versions above 1. `-down-service` is removed (the
  baseline's Down always refuses, §3.2).
- `-verify-copy` (new, cutover): needs `LEGACY_DATABASE_URL` + the owner DSNs; prints JSON, exit 1 on any
  mismatch (§6.3).
- **Legacy mode** (only `DATABASE_URL` set): today's behaviour from package `legacy`, with a deprecation warning.
  Both kinds set → exit 2. Removed by the follow-up ticket after prod cutover.

## 6. Data cutover

### 6.1 Dev (`tools/dev/db-split/split.sh -p <project>`; run for `dticket-full`, and for `dticket` if its
`postgres` container exists)

1. **Preflight** (read-only): legacy versions == §3.2 pins; `public.outbox` unpublished = 0, `public.job` pending
   = 0; schema diff per service: `pg_dump --schema-only --no-owner -n <svc>` of the live DB vs a scratch DB built
   from the baseline (run inside `pg-commerce` against `postgres:5432`) must be empty — catches drift the fresh
   legacy build cannot see.
2. **Backup**: `pg_dumpall` (globals) + `pg_dump -Fc dticket` to `.dev/backups/db-split-<UTC ts>/`; check
   `pg_restore -l` succeeds and sizes > 0; record per-table row counts (`counts-before.json`). Abort on failure.
3. **Quiesce**: `docker compose stop` the Go services and `migrate` (not Postgres, Redis, Kafka, nginx). No
   writer remains; relays stop with their outbox rows intact.
4. Start `pg-commerce pg-wrcat pg-core` only; run `migrate -create-databases -service=all` (no seed).
5. **Copy** per service: `pg_dump -Fc --data-only -n <svc> --exclude-table=<svc>.goose_db_version` from legacy,
   `pg_restore --data-only --single-transaction` into the new DB with `PGOPTIONS='-c
   session_replication_role=replica'` so triggers (`waitingroom.emit_session_state`/`emit_revocation`,
   `ticketing.ticket_change_xid`, outbox key fill) do not fire and FKs are not re-checked. Target must have no
   rows before (refuse otherwise). Sequence `setval`s come with the data dump.
6. **Verify**: `migrate -verify-copy` (§6.3). Fail → stop; services still point at old config; nothing lost.
7. **Switch**: legacy DB `default_transaction_read_only=on`; `postgres` service stopped (moved to profile
   `legacy`, never removed); `pnpm full:up` with the new compose (migrate `-seed` is `ON CONFLICT DO NOTHING`:
   no-op on copied rows); smoke: `pnpm e2e` subset + `TestDatabasesIsolated`-style psql check.
8. Rollback (dev): before step 7's `full:up` succeeds → `git checkout` previous compose + start legacy; after the
   new stack took writes → roll forward only (or restore new DBs from step 5 again; the backup is the floor).

### 6.2 Prod

**Default path — provision fresh.** Go-live conditions are still open (`docs/system/operations.md`, "Điều kiện
go-live"), so production is expected to hold no data at P0. Then the three instances are created empty
(`ops/runbooks/gcp-setup.md` §4), the migrate Job runs `-create-databases -service=all -backfill-event-state`,
and none of the replication below is written or run. The first task of the prod phase checks this: if the old
`dticket-pg` instance does not exist or `commerce.orders` and `identity.customer` are empty, take this path.

**Only if prod is live at that time** (outline; full text then goes to `ops/runbooks/db-split.md`):

- DMS is instance-to-instance and cannot split schemas into databases: **not used**. Mechanism: per-service
  **logical replication** — source flag `cloudsql.logical_decoding=on` (restart, in a quiet window), publication
  `CREATE PUBLICATION split_<svc> FOR TABLES IN SCHEMA <svc>` on `dticket`, target DB built by `migrate
  -create-databases -service=<svc>`, `CREATE SUBSCRIPTION … WITH (copy_data = true)`. Every replicated table needs
  a PK/replica identity: `TestEveryTableHasReplicaIdentity` lists any table without one; on the live source the
  runbook runs `ALTER TABLE … REPLICA IDENTITY FULL` for it before the publication (the target gets its key from
  `migrations/<svc>/00002_*`, §3.2). Images run with `PG_LEGACY_DATABASE=dticket` during this window (§3.4).
  `goose_db_version` excluded from the publication (`FOR TABLE` list built from the schema minus it).
- Per-service cutover, one at a time (Kafka decouples them): notification → ticketing → identity (C), catalog →
  waitingroom (B, outside any sale/queue window), commerce (A) last, in a no-sale window with the gate closed.
  Each: lag 0 → scale service to 0 → final lag 0 → `setval` every sequence from source (logical replication does
  not carry sequences in PG16) → `migrate -verify-copy -service=<svc>` → swap Secret DSN → scale up → smoke.
- Rollback per service: before the new DB takes writes, swap the DSN back. Once it has, a **reverse**
  subscription (new → old) keeps the old DB current for 24 h: the forward subscription is dropped first, the
  reverse one is created with `origin = none` and `copy_data = false`, so the DSN swap back stays lossless; after
  24 h, roll forward only. Old instance kept 14 days.

### 6.3 `-verify-copy` checks

Per table (excluding goose tables): `count(*)` equal. Per sequence: new `last_value` ≥ legacy `last_value`.
Domain invariants: `waitingroom.waiting_room_session` counts grouped by `state` equal (ENDED included);
sums of every integer counter column of `commerce.ticket_type`, `commerce.ticket_type_bucket` and counts of `commerce.show_seat` by status equal; `commerce.orders` grouped by `status` equal;
unpublished outbox rows per schema equal; `identity.customer` count by `status` equal. Output JSON, exit 1 on mismatch.

## 7. Tests

- **Schema equivalence** (`migrations/legacy`, tag `int`): `TestBaselineMatchesLegacy` — for each service, DB X
  built from the legacy chains and DB Y from the new chain **at version 1** (the baseline alone); `pg_dump --schema-only --no-owner -n <svc>` (run
  inside the testcontainer, normalised: no comments/`SET`/`\restrict`) must be byte-equal; plus equal
  `pg_extension` rows in `<svc>`, `pg_db_role_setting` of `svc_<svc>`, and `pg_default_acl` for the schema.
- **No cross-schema dependency**: `TestNoCrossSchemaDependency` — in the legacy-built DB, no `pg_depend`/FK/type/
  function edge from schema `<svc>` to another service schema or to `public`.
- **Isolation**: `TestDatabasesIsolated` replaces `TestServiceRolesIsolated` — one container, all eight DBs of
  the registry: every `svc_x` connects to its own DB, and connecting to each other DB fails with SQLSTATE
  `42501`; for a `Service` DB `SHOW search_path` = `x` and `svc_x` cannot `CREATE` in `public`; for an `External`
  DB `svc_x` can `CREATE` in `public`.
- **Static**: `TestNoForeignSchemaSQL` (non-test `.go` under `internal/` **and** `cmd/`): the vocabulary is the
  set of real `<schema>.<object>` names (tables, views, sequences, types, functions) extracted from the six
  baseline files — not a regex over schema names, which would trip on topic names (`dticket.commerce.order.v1`),
  gRPC methods and consumer-group ids. A string literal containing such a name (preceded by neither a letter,
  digit nor `.`, and followed by none of letter, digit, `_`, `.`, `-` — so event types such as
  `"catalog.event.state"` and `"identity.customer.state"` are not relations) in a package owned by another service fails (package → owning service map; projections such as
  `commerce.customer_proj` belong to the reader). Guards against what the combined test DB would hide.
- **Testkit**: `StartPG` keeps its signature and search path but builds one DB `dticket_test` from the six
  baselines (composable, §3.1). New `StartServiceDBs(t) *ServiceDBs` (one container, six DBs, roles LOGIN) for
  isolation, `cmd/*` smoke and migrate tests.
- **Cutover**: `TestSplitCopy` (int) — legacy DB with seeded rows (incl. ENDED sessions, unpublished outbox rows,
  advanced sequences) → split steps via Go helpers → `VerifyCopy` passes; a tampered row makes it fail.
- e2e (`pnpm e2e`, `e2e:chaos`) on the new compose: `e2e/chaos/harness.ts` `psql(sql, db)` targets the right
  container/database; cross-schema joins in e2e/tools split into two queries.

## 8. Observability and backup

- Each pool already logs/exports pgxpool stats per service; add the `db` (database name) label and the instance
  name (`PG_INSTANCE`, ConfigMap) to the `/metrics` pool gauges.
- Prod per instance: automated backups + PITR (7 days logs, 14 days backups), Query Insights on, alerts:
  CPU > 80 % 10 min, connections > 80 % of `max_connections`, disk > 80 %, pooler wait > 1 s,
  replication lag (during cutover) > 30 s.
- Dev: `tools/dev/db-split/backup.sh` dumps each instance's databases to `.dev/backups/<ts>/` (git-ignored).

## 9. Risks

- Drift between the live DB and the legacy chains (Prisma era, manual fixes) → preflight live diff (§6.1.1).
- Trigger side effects during copy → `session_replication_role=replica`, outbox counts verified.
- Sequences behind → `setval` + verify.
- Cloud SQL: `session_replication_role` for `cloudsqlsuperuser` and managed pooling on Enterprise Plus N-2 must be
  confirmed with `gcloud` before the prod window (runbook caveat list).
- Combined test DB masks a cross-DB query → static test + `StartServiceDBs` smokes + e2e on real topology.
- Removing rollback modes removes the escape hatches used during the services split; acceptable because the
  projections are the default since the services split (plan 2026-11-30) and the hatches cannot work across databases anyway.

## 10. Review Focus (five likeliest failure modes)

1. **Baseline ≠ real schema** — a constraint, index, default privilege or trigger lost in squashing. Proof:
   `TestBaselineMatchesLegacy` + the live-DB diff in the cutover preflight.
2. **Triggers fire during the copy** and re-emit waiting-room/ticket events to the outbox → duplicate Kafka
   events. Proof: `TestSplitCopy` asserts outbox counts equal after copy.
3. **Sequence not advanced** in the new DB → PK collision or outbox ordering regression after resume. Proof:
   `-verify-copy` sequence check, covered by `TestSplitCopy`.
4. **Hidden cross-DB SQL** in a rarely used path (only reachable now that the combined test DB hides it) →
   `relation does not exist` in prod. Proof: `TestNoForeignSchemaSQL`, `StartServiceDBs` service smokes, e2e.
5. **DSN mix-up** (DATABASE_URL fallback, sale lock on the wrong instance, PgBouncer route typo) → writes to the
   wrong DB or an ineffective sale lock. Proof: `VerifyDatabase` with the service's constant at every pool start
   (incl. sale lock; `TestServicesRefuseForeignDatabase`), fallback removed, explicit PgBouncer routes,
   `tools/k8s/manifests.test.mjs` DSN assertions.
