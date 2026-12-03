# Scalable Deploy (dev 1 node gần prod, prod GCP) Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Cùng code và manifest chạy dev 1 node toàn open source đi đúng các đường kết nối của prod (pooler, Redis TLS+AUTH, Kafka TLS+SASL), và prod GCP scale bằng HPA mà không bán vượt, không thu / hoàn tiền / phát vé hai lần.

**Architecture:** Postgres đi qua pooler chế độ transaction (dev PgBouncer tự build, prod Cloud SQL managed pooling); `search_path` đặt theo role. commerce đếm replica sống bằng heartbeat trong PG thay cho `API_TASK_COUNT` cố định. Redis và Kafka có TLS + xác thực ở cả dev và prod. Compose mặc định 1 replica, file override cho nhiều replica (chaos, test scale). k8s có `overlays/dev` và `overlays/prod-gcp` (HPA).

**Tech Stack:** Go (pgx v5, go-redis v9, franz-go), docker compose, PgBouncer (alpine package), Redis 7, apache/kafka 4.4 KRaft, nginx, kustomize, Playwright.

**Spec:** `docs/superpowers/specs/2026-12-03-scalable-deploy-gcp-design.md`

## Global Constraints

- Khác biệt dev / prod chỉ ở cấu hình; không nhánh code `if prod`.
- Không lệnh nào xoá volume dữ liệu dev (`down -v`, `volume rm`); `pnpm full:up` sau mỗi task giữ nguyên dữ liệu (số dòng `commerce.orders` trước = sau).
- Không kéo image bên thứ ba mới. Chỉ được: image đang có trong `docker-compose.yml`, và `alpine` chính thức (cho PgBouncer). Kubernetes của OrbStack được bật cho Task 11–12 (người dùng đồng ý); không dùng kind / minikube.
- Test Go hiện có (testkit chạy container plaintext riêng) phải xanh mà không cần TLS / SASL: biến mới không đặt ⇒ hành vi cũ.
- Biến môi trường mới: `REDIS_CA_FILE`, `KAFKA_TLS`, `KAFKA_CA_FILE`, `KAFKA_SASL_MECHANISM` (`""` | `PLAIN`), `KAFKA_SASL_USERNAME`, `KAFKA_SASL_PASSWORD`, `CATALOG_SALE_LOCK_DATABASE_URL`. Mỗi biến ghi vào `.env.example` và `docs/system/operations.md`.
- DSN của service qua pooler mang `target_session_attrs=read-write`; `DATABASE_URL` (owner, migrate, rollback inprocess) và `CATALOG_SALE_LOCK_DATABASE_URL` nối thẳng Postgres.
- Heartbeat: ghi mỗi **5 s**, đếm instance thấy trong **15 s**, tối thiểu 1; PG lỗi ⇒ dùng `API_TASK_COUNT` (mặc định 1).
- HPA prod: gateway 2–6, queue-http 2–10, commerce 2–10, identity 2–6, catalog 2–6, ticketing 2–6, notification 2–6; queue-controller cố định 2, không HPA.
- Vùng GCP `asia-southeast1`; GKE Autopilot; Kafka prod SASL PLAIN qua TLS.
- Dev password cố định: Redis `dticket-redis-dev`; Kafka user `dticket` / `dticket-kafka-dev`.
- Commit message: `GO-API-<n> <type>(<scope>): <mô tả>`, n bắt đầu từ 110, tăng một mỗi task. Không commit `go.work.sum`, `.idea/`, `.claude/`, `docs/superpowers/production-100k.html`. Không push.

## Review Focus

1. `pnpm dev` (tiến trình chạy trên máy, đọc `.env.example`) phải nối được PgBouncer `localhost:6432`, Redis TLS với CA `.dev/tls/ca.pem`, Kafka SASL_SSL `127.0.0.1:19092` — test: bước smoke `pnpm dev` ở Task 6.
2. Pool chạy schema khác role (commerce `TICKETING_MODE=inprocess`, `NOTIFICATION_MODE=inprocess`, identity inprocess) dùng owner DSN: nếu ai trỏ nó qua pooler phải bị từ chối với lời nhắn rõ — test `TestNewPGPool_RefusesSearchPathMismatch` (Task 1) kiểm cả nội dung lời nhắn.
3. Guard trên đường nóng không được đợi PG để đếm replica — test `TestCounter_CountNeverQueries` (Task 3).
4. Pod bị giết để lại heartbeat cũ: không được tính sau 15 s — test `TestCounter_ExpiresStale` (Task 3).
5. Công cụ chạm thẳng Redis / Kafka / PG (`e2e/chaos/harness.ts`, `e2e/security/sec.ts`, `tools/dev/order-paid.ts`, healthcheck compose) phải theo TLS / xác thực mới — kiểm ở Task 4, 5 (grep + chạy `pnpm e2e:chaos` ở Task 8).

---

### Task 1: `search_path` theo role + pool khoá ngừng bán nối thẳng

**Files:**
- Create: `backend/migrations/00030_role_search_path.sql`
- Modify: `backend/internal/platform/pg.go` (`NewPGPool`)
- Modify: `backend/internal/api/catalog_config.go`, `backend/cmd/catalog/main.go:115`
- Test: `backend/internal/platform/pg_int_test.go`, `backend/internal/api/catalog_config_test.go`

**Interfaces:**
- Produces: `platform.VerifySearchPath(ctx context.Context, pool *pgxpool.Pool, want string) error`; `CatalogConfig.SaleLockDatabaseURL string` (env `CATALOG_SALE_LOCK_DATABASE_URL`, mặc định = `DatabaseURL`, cùng luật search_path).

- [ ] **Step 1: Write the failing tests** (`pg_int_test.go`, testkit Postgres)
  - `TestNewPGPool_AcceptsRoleDefault`: role test có `ALTER ROLE … SET search_path = s1`, DSN `search_path=s1` ⇒ `NewPGPool` trả pool, không lỗi.
  - `TestNewPGPool_RefusesSearchPathMismatch`: giả lập pooler bỏ tham số khởi động — pool của role đó với DSN **không** mang `search_path` và không qua `NewPGPool` (để kết nối nhận mặc định của role `s1`), rồi gọi `VerifySearchPath(ctx, pool, "s2")` ⇒ lỗi chứa `search_path is "s1", want "s2"` và chứa `connect directly`.
  - `catalog_config_test.go`: `TestCatalogConfig_SaleLockURL` — không đặt env ⇒ bằng `DatabaseURL`; đặt với `search_path=public` ⇒ lỗi như `CATALOG_DATABASE_URL`.
- [ ] **Step 2: Run, expect FAIL** — `cd backend && go test ./internal/platform/ -run TestNewPGPool -tags integration` (dùng cách chạy test integration hiện có của repo) và `go test ./internal/api/ -run TestCatalogConfig_SaleLockURL`.
- [ ] **Step 3: Implement**
  - Migration (chuỗi legacy): với mỗi `s` trong `identity, catalog, commerce, waitingroom, ticketing, notification`: `ALTER ROLE svc_<s> SET search_path = <s>`; Down: `ALTER ROLE … RESET search_path`. Bỏ qua role không tồn tại.
  - `NewPGPool`: sau `Ping`, gọi `VerifySearchPath(ctx, pool, sp)` (sp như hiện tính). `VerifySearchPath` chạy `SHOW search_path`, so sánh sau khi bỏ dấu `"` và khoảng trắng; sai ⇒ `fmt.Errorf("pg search_path is %q, want %q: behind a transaction pooler the role default applies (ALTER ROLE … SET search_path); a pool on another schema must connect directly", got, want)`.
  - Catalog: đọc `CATALOG_SALE_LOCK_DATABASE_URL`, kiểm search_path như `DatabaseURL`; `cmd/catalog/main.go:115` tạo `lpool` từ URL này.
- [ ] **Step 4: Run, expect PASS** (cùng lệnh Step 2), rồi `cd backend && go test ./...` xanh.
- [ ] **Step 5: Migrate DB dev và commit**
  - `docker compose -p dticket-full --profile full run --build --rm migrate` (giữ volume); kiểm `SELECT rolname, rolconfig FROM pg_roles WHERE rolname LIKE 'svc_%'` có `search_path=…`.
  - `git commit -m "GO-API-110 feat(platform): search_path per service role, verified at pool start; catalog sale lock DSN"`

### Task 2: PgBouncer trong compose, mọi service đi qua pooler

**Files:**
- Create: `infra/pgbouncer/Dockerfile`, `infra/pgbouncer/pgbouncer.ini`, `infra/pgbouncer/userlist.txt`
- Modify: `docker-compose.yml` (service `pgbouncer`, DSN của mọi service), `.env.example`

**Interfaces:**
- Consumes: Task 1 (role search_path, `CATALOG_SALE_LOCK_DATABASE_URL`).
- Produces: endpoint dev `pgbouncer:6432` (container) / `127.0.0.1:6432` (máy).

- [ ] **Step 1: Build image** — Dockerfile `FROM alpine:3.20`, `apk add --no-cache pgbouncer`, chạy bằng user `pgbouncer`, `EXPOSE 6432`. ini: `listen_addr=0.0.0.0`, `listen_port=6432`, `pool_mode=transaction`, `[databases] * = host=postgres port=5432`, `auth_type=scram-sha-256`, `auth_file=/etc/pgbouncer/userlist.txt`, `max_client_conn=2000`, `default_pool_size=20`, `max_prepared_statements=200`, `ignore_startup_parameters=extra_float_digits`. userlist: `dticket`/`dticket` và mỗi `svc_*`/`dticket-svc-dev` (mật khẩu dev, đã có trong `.env.example`).
- [ ] **Step 2: Compose** — service `pgbouncer` không profile (chạy cho cả `dev` và `full`), `depends_on: postgres healthy`, `ports: ["127.0.0.1:6432:6432"]`, healthcheck `pg_isready -h 127.0.0.1 -p 6432`. Mọi `*_DATABASE_URL` của service (compose và `.env.example`) đổi sang `@pgbouncer:6432` / `@localhost:6432` + `&target_session_attrs=read-write`. `DATABASE_URL` (owner) và `CATALOG_SALE_LOCK_DATABASE_URL` (`svc_catalog`, cổng 5432) nối thẳng. Service phụ thuộc `pgbouncer` thay vì `postgres`.
- [ ] **Step 3: Verify**
  - `SELECT count(*) FROM commerce.orders` ghi lại; `pnpm full:up`; cùng câu lệnh ⇒ bằng nhau.
  - `docker compose -p dticket-full exec pgbouncer psql -h 127.0.0.1 -p 6432 -U svc_commerce -c 'SHOW search_path' dticket` ⇒ `commerce`.
  - `pnpm e2e -- e2e/checkout.spec.ts` xanh; log các service không có `prepared statement` / `search_path` lỗi.
- [ ] **Step 4: Commit** — `GO-API-111 feat(dev): PgBouncer (transaction mode) in front of Postgres for every service`

### Task 3: Đếm replica commerce bằng heartbeat

**Files:**
- Create: `backend/migrations/commerce/00005_instance_heartbeat.sql`, `backend/internal/commerce/instances/instances.go`
- Modify: `backend/internal/guard/valve.go:39-40,260`, `backend/internal/guard/guard.go:72-73,157`, `backend/internal/commerce/app/app.go` (wiring, job dọn dẹp)
- Test: `backend/internal/commerce/instances/instances_int_test.go`, `backend/internal/guard/valve_test.go`

**Interfaces:**
- Produces:
  - `type Options struct { Every, Window time.Duration; Fallback int; Now func() time.Time }` (mặc định 5 s, 15 s, 1)
  - `func New(pool *pgxpool.Pool, instanceID string, o Options) *Counter`
  - `func (c *Counter) Run(ctx context.Context)` — mỗi `Every`: upsert heartbeat của mình, đếm `seen_at > now() - Window`, lưu kết quả vào atomic
  - `func (c *Counter) Count() int` — chỉ đọc atomic; chưa đếm được lần nào, hoặc lần đếm tốt cuối cũ hơn `2×Window` ⇒ `Fallback`; luôn ≥ 1
  - `func (c *Counter) Cleanup(ctx context.Context) error` — xoá dòng `seen_at < now() - 1h`
  - guard: `HoldValveOptions.TaskCount func() int` và `Deps.TaskCount func() int` thay `ApiTaskCount int` (nil ⇒ 1)

- [ ] **Step 1: Write the failing tests**
  - `TestCounter_CountsLiveInstances`: hai `Counter` (id `a`, `b`) cùng pool, chạy một vòng ⇒ cả hai `Count() == 2`.
  - `TestCounter_ExpiresStale`: chèn dòng `seen_at = now() - 20s` id `old` ⇒ `Count() == 1` (chỉ mình).
  - `TestCounter_FallbackOnError`: pool đã đóng, `Fallback: 3` ⇒ `Count() == 3`.
  - `TestCounter_CountNeverQueries`: sau một vòng, đóng pool rồi gọi `Count()` 1000 lần ⇒ trả số cũ, không lỗi, không chặn (đo < 10 ms tổng).
  - `TestHoldValve_LocalRateUsesTaskCount`: breaker mở, `HoldRate: 8`, `TaskCount: func() int { return 4 }` ⇒ trong 1 s đầu cấp đúng 2 hold, cái thứ 3 bị từ chối.
- [ ] **Step 2: Run, expect FAIL** — `cd backend && go test ./internal/commerce/instances/ ./internal/guard/ -run 'TestCounter|TestHoldValve_LocalRateUsesTaskCount'`
- [ ] **Step 3: Implement**
  - Migration: `CREATE TABLE commerce.instance_heartbeat (instance_id text PRIMARY KEY, seen_at timestamptz NOT NULL)`; quyền theo default privileges sẵn có.
  - `valve.go:260`: `rate := lim.HoldRate / math.Max(1, float64(v.taskCount()))`.
  - `app.go`: id = hostname + `-` + 8 ký tự hex ngẫu nhiên; `Fallback: cfg.ApiTaskCount`; `go counter.Run(ctx)`; `runner.Every("instances.cleanup", time.Hour, counter.Cleanup)`; truyền `counter.Count` vào guard.
- [ ] **Step 4: Run, expect PASS**, rồi `go test ./...` xanh.
- [ ] **Step 5: Commit** — `GO-API-112 feat(guard): live commerce replica count by PG heartbeat replaces fixed API_TASK_COUNT`

### Task 4: Chứng chỉ dev + Redis TLS và AUTH

**Files:**
- Create: `backend/cmd/devtls/main.go`, `backend/cmd/devtls/main_test.go`
- Modify: `backend/internal/platform/redis.go`, `backend/internal/commerce/app/app.go:232,717-733`, `cmd/identity/main.go:318`, `cmd/queue/main.go:214`, config của identity / commerce / queue (`REDIS_CA_FILE`), `docker-compose.yml` (service `devtls`, `redis`), `.env.example`, `.gitignore` (`.dev/`), `e2e/chaos/harness.ts`, `e2e/security/sec.ts`, `tools/dev/order-paid.ts` nếu gọi Redis
- Test: `backend/internal/platform/redis_test.go`

**Interfaces:**
- Produces:
  - `devtls -out <dir> [-force]`: ghi `ca.pem`, `ca-key.pem`, `server.pem`, `server-key.pem`, `server-bundle.pem` (khoá + chuỗi chứng chỉ, cho Kafka PEM keystore). ECDSA P-256, SAN `localhost`, `127.0.0.1`, `redis`, `kafka`, `pgbouncer`, hạn 825 ngày. File đã có ⇒ giữ nguyên (trừ `-force`). Từ chối khi `APP_ENV=production`. Quyền file 0644 (chỉ dev).
  - `platform.ParseRedisURL(url, caFile string) (*redis.Options, error)`: `rediss://` + caFile ⇒ `TLSConfig` với `RootCAs` từ file, `ServerName` = host; `redis://` ⇒ bỏ qua caFile.
  - `RedisTuning.CAFile string`; `NewRedis(url string, t RedisTuning)`; `NewRedisNoRetry` và `newGuardRedis` dùng `ParseRedisURL`.

- [ ] **Step 1: Write the failing tests**
  - `TestParseRedisURL_TLSWithCA`: CA tạm (sinh trong test) + `rediss://:pw@redis:6379/0` ⇒ `opt.TLSConfig.RootCAs != nil`, `ServerName == "redis"`, `Password == "pw"`.
  - `TestParseRedisURL_PlainIgnoresCA`: `redis://localhost:6379` + caFile ⇒ `TLSConfig == nil`.
  - `TestParseRedisURL_MissingCAFile`: `rediss://…` + file không tồn tại ⇒ lỗi chứa đường dẫn.
  - `TestDevTLS_ChainVerifies`: chạy `run` vào thư mục tạm ⇒ `server.pem` verify được với `ca.pem` cho tên `redis`, `kafka`, `localhost`; chạy lần hai không đổi file.
- [ ] **Step 2: Run, expect FAIL** — `cd backend && go test ./internal/platform/ ./cmd/devtls/`
- [ ] **Step 3: Implement** như Interfaces. Compose:
  - `devtls` (không profile): build `backend/Dockerfile` `BIN=devtls`, bind mount `./.dev/tls:/out`, chạy một lần.
  - `redis`: `depends_on: devtls completed_successfully`, mount `./.dev/tls:/tls:ro`, command `redis-server --maxmemory-policy noeviction --port 0 --tls-port 6379 --tls-cert-file /tls/server.pem --tls-key-file /tls/server-key.pem --tls-ca-cert-file /tls/ca.pem --tls-auth-clients no --requirepass ${REDIS_PASSWORD:-dticket-redis-dev}`; healthcheck `redis-cli --tls --cacert /tls/ca.pem -a … ping`.
  - `REDIS_URL` = `rediss://:dticket-redis-dev@redis:6379/0` (container) / `rediss://:dticket-redis-dev@localhost:6379/0` (máy); `REDIS_CA_FILE` = `/tls/ca.pem` (container, mount `./.dev/tls:/tls:ro` vào service dùng Redis) / `.dev/tls/ca.pem` (máy).
  - Sửa các công cụ chạm Redis trực tiếp (grep `redis-cli`, `6379` trong `e2e/`, `tools/`).
- [ ] **Step 4: Verify**: test Step 1 xanh; `go test ./...` xanh; `pnpm full:up` healthy, số đơn giữ nguyên; `pnpm e2e -- e2e/checkout.spec.ts` xanh; `redis-cli -p 6379 ping` không TLS bị từ chối.
- [ ] **Step 5: Commit** — `GO-API-113 feat(dev): dev CA (cmd/devtls); Redis over TLS with a password, like Memorystore`

### Task 5: Kafka TLS + SASL PLAIN

**Files:**
- Create: `backend/internal/platform/kafkax/security.go`, `backend/internal/platform/kafkax/security_test.go`
- Modify: `kafkax/producer.go:17-51`, `kafkax/consumer.go:31,152,434,462`, `cmd/kafkatopics/main.go:45-77`, config Kafka của mọi service (notification, ticketing, identity, catalog, commerce, queue), `docker-compose.yml` (`kafka`, `kafka-init`), `.env.example`, công cụ gọi Kafka trực tiếp trong `e2e/`, `tools/`

**Interfaces:**
- Consumes: Task 4 (`.dev/tls/server-bundle.pem`, `ca.pem`).
- Produces:
  - `type Security struct { TLS bool; CAFile string; SASLMechanism string; Username, Password string }`
  - `func SecurityFromEnv(env map[string]string) (Security, error)` — `KAFKA_TLS` (`true`/`false`, trống = false), `KAFKA_CA_FILE`, `KAFKA_SASL_MECHANISM` (`""` | `PLAIN`, khác ⇒ lỗi), `KAFKA_SASL_USERNAME`, `KAFKA_SASL_PASSWORD`; `PLAIN` mà không TLS ⇒ lỗi; `PLAIN` thiếu user/password ⇒ lỗi
  - `func (s Security) Opts() ([]kgo.Opt, error)` — `kgo.DialTLSConfig` (RootCAs từ CAFile nếu có), `kgo.SASL(plain.Auth{…}.AsMechanism())`
  - `ProducerConfig.Security`, `ConsumerConfig.Security` (zero value = plaintext như cũ); mọi `kgo.NewClient` trong kafkax nhận `Opts()`

- [ ] **Step 1: Write the failing tests** — `TestSecurityFromEnv` (bảng: trống ⇒ zero; TLS + PLAIN đủ ⇒ ok; PLAIN không TLS ⇒ lỗi; cơ chế `SCRAM` ⇒ lỗi; thiếu password ⇒ lỗi), `TestSecurity_OptsCount` (zero ⇒ 0 opt; TLS+PLAIN ⇒ 2 opt), `TestSecurity_BadCAFile` (lỗi chứa đường dẫn).
- [ ] **Step 2: Run, expect FAIL** — `cd backend && go test ./internal/platform/kafkax/ -run TestSecurity`
- [ ] **Step 3: Implement** + compose kafka:
  - Listener cho client: `INTERNAL://:9092` và `EXTERNAL://:19092` đều `SASL_SSL`; giữ một listener `BROKER://:9095` `PLAINTEXT` chỉ cho inter-broker (`KAFKA_INTER_BROKER_LISTENER_NAME: BROKER`, không quảng bá ra ngoài); controller giữ nguyên.
  - `sasl.enabled.mechanisms=PLAIN`; JAAS PLAIN user `dticket`/`dticket-kafka-dev` qua biến `KAFKA_LISTENER_NAME_<L>_PLAIN_SASL_JAAS_CONFIG`; keystore PEM `/tls/server-bundle.pem`, truststore `/tls/ca.pem`; mount `./.dev/tls:/tls:ro`, `depends_on: devtls`.
  - Healthcheck dùng file client properties có SASL_SSL.
  - Service và `kafka-init`: `KAFKA_TLS=true`, `KAFKA_CA_FILE=/tls/ca.pem`, `KAFKA_SASL_MECHANISM=PLAIN`, user/password dev; `.env.example` tương tự với `.dev/tls/ca.pem`.
- [ ] **Step 4: Verify** — test xanh; `go test ./...` xanh (testkit Kafka plaintext không đổi); `pnpm full:up` healthy, `kafka-init` thành công; `pnpm e2e -- e2e/checkout.spec.ts` xanh (đơn PAID có vé ⇒ order.paid → ticketing đi qua SASL_SSL); số đơn giữ nguyên.
- [ ] **Step 5: Commit** — `GO-API-114 feat(kafka): TLS + SASL PLAIN for every client and the dev broker`

### Task 6: Compose 1 replica mặc định, override nhiều replica, IP thật ở gateway

**Files:**
- Create: `docker-compose.scale.yml`
- Modify: `docker-compose.yml` (bỏ `deploy.replicas: 2` của queue-http, queue-controller, commerce; bỏ `API_TASK_COUNT: "2"`), `package.json` (`full:up:scale`, `e2e:chaos` ghi chú cần stack scale), `infra/compose/nginx.conf` (real_ip), `e2e/chaos/README.md`

**Interfaces:**
- Produces: `pnpm full:up:scale` = `full:up` với `-f docker-compose.yml -f docker-compose.scale.yml`; override: commerce 3, queue-http 2, queue-controller 2.

- [ ] **Step 1: Nginx** — trong mỗi `server` của buyer edge và backoffice: `set_real_ip_from 172.16.0.0/12; set_real_ip_from 10.0.0.0/8; set_real_ip_from 192.168.0.0/16; set_real_ip_from 35.191.0.0/16; set_real_ip_from 130.211.0.0/22; real_ip_header X-Forwarded-For; real_ip_recursive on;`. `pnpm test:gateway` xanh.
- [ ] **Step 2: Compose + scripts** như Interfaces.
- [ ] **Step 3: Verify**
  - `pnpm full:up` ⇒ mỗi service 1 container; số đơn giữ nguyên; `pnpm e2e` xanh.
  - `pnpm full:up:scale` ⇒ commerce 3 container; log commerce cho thấy số replica đếm được = 3 trong ≤ 15 s.
  - Smoke `pnpm dev`: khởi động, mở trang sự kiện, đặt một đơn mock thành công (Review Focus 1).
- [ ] **Step 4: Commit** — `GO-API-115 feat(dev): one replica per service by default; docker-compose.scale.yml for chaos and scale runs; real client IP at the gateway`

### Task 7: Rà idempotency mọi service khi chạy N replica

Người dùng yêu cầu: mọi service phải idempotent, scale lên không được sai dữ liệu. Task này rà **mọi** điểm ghi dữ liệu có thể chạy song song hoặc chạy lại, và sửa chỗ hở bằng test trước.

**Files:**
- Create: `docs/system/idempotency.md` (bảng rà soát, một dòng mỗi điểm)
- Modify / Test: theo chỗ hở tìm được (mỗi chỗ một test thất bại trước khi sửa)

**Interfaces:**
- Consumes: Task 3 (heartbeat), stack nhiều replica của Task 6.

- [ ] **Step 1: Lập bảng rà soát** trong `docs/system/idempotency.md`, phủ đủ các loại điểm sau ở **mọi** service (identity, catalog, commerce, ticketing, notification, queue-http, queue-controller):
  - mọi route HTTP ghi dữ liệu (POST / PUT / PATCH / DELETE, kể cả admin và `/v1/checkin/*`);
  - mọi consumer Kafka (group, cách chống trùng: inbox, version, ràng buộc unique);
  - mọi job (`job` table) và tác vụ định kỳ (`runner.Every`, vòng lặp riêng);
  - mọi relay outbox;
  - mọi lệnh gRPC ghi dữ liệu (`SaleStateService`, `SaleControlService`, `InventoryAdminService`, `CustomerAdminService`…);
  - mọi trạng thái giữ trong bộ nhớ tiến trình mà nhiều replica sẽ mỗi nơi một bản (cache, bộ đếm, rate limiter cục bộ, LRU).

  Mỗi dòng: điểm (file:dòng), chạy lại / chạy song song thì điều gì bảo vệ (ràng buộc DB, `WHERE` có điều kiện, khoá, inbox, version, `Idempotency-Key`, lease), và kết luận **an toàn** / **hở**. Dòng nào kết luận an toàn phải chỉ ra được dòng code hoặc ràng buộc cụ thể, không ghi "có lẽ".
- [ ] **Step 2: Với mỗi dòng "hở"**: viết test thất bại tái hiện (chạy song song hai lần, hoặc chạy lại sau khi đã commit), sửa, chạy test xanh. Trạng thái trong bộ nhớ mà sai khi N replica (ví dụ một giới hạn chia đều như `API_TASK_COUNT`) thì sửa hoặc ghi rõ vì sao chấp nhận được.
- [ ] **Step 3: Verify** — `cd backend && go test ./...` xanh; `pnpm e2e` xanh trên `pnpm full:up`; bảng không còn dòng "hở" chưa xử lý (dòng chấp nhận có lý do ghi rõ, như mail vé "ít nhất một lần").
- [ ] **Step 4: Commit** — `GO-API-116 fix(idempotency): audit every write path for N replicas; close the gaps found`

### Task 8: Bộ test scale (bất biến khi chạy nhiều replica)

**Files:**
- Create: `e2e/scale/scale.spec.ts`, `e2e/scale/README.md`
- Modify: `playwright.config.ts` (project `scale`, chỉ chạy khi `E2E_SCALE=1`), `package.json` (`e2e:scale`), `backend/internal/payments/mock.go` (log INFO `mock refund call` kèm `refundRef` mỗi lần gọi)

**Interfaces:**
- Consumes: stack `pnpm full:up:scale` (Task 6), `e2e/checkout-fixtures.ts`, `tools/invariants/invariants.mjs`.

- [ ] **Step 1: Viết 4 test** (dữ liệu riêng mỗi lần chạy: sự kiện mới, không cổng phòng chờ):
  1. `oversell: 200 buyers race for 50 seats` — 200 khách mua song song qua gateway (mỗi người 1 vé, trả bằng mock) ⇒ đúng 50 đơn PAID, `sold_count == 50`, `invariants.mjs` I1–I6 và M1–M3 không vi phạm.
  2. `duplicate IPN: one success sent 20 times at once` — cùng payload IPN thành công gửi song song 20 lần (gateway chia đều cho 3 replica) ⇒ đơn đúng một dòng chuyển `PAID` trong lịch sử trạng thái, đúng một dòng outbox `order.paid`, đúng một bộ vé trong `ticketing.ticket`.
  3. `duplicate create: same Idempotency-Key 10 times at once` ⇒ đúng một đơn; các phản hồi cùng `orderId`.
  4. `replica killed mid-flow` — 30 thanh toán và hoàn tiền (huỷ suất ⇒ `SALE_CANCELLED`) đang chạy, `docker kill` một replica commerce ⇒ khi yên: mỗi đơn tối đa một lần `PAID`, mỗi `(payment_attempt_id, kind)` tối đa một refund, mọi refund kết thúc `SUCCEEDED`, M1–M3 không vi phạm. Ghi chú trong test: mock gateway giữ trạng thái trong bộ nhớ từng replica, nên "cổng bị gọi hai lần" không đo được ở dev; chỉ kiểm phía DB.
- [ ] **Step 2: Chạy** — `pnpm full:up:scale && pnpm e2e:scale` ⇒ 4/4 xanh; chạy thêm `pnpm e2e:chaos` trên cùng stack ⇒ như trước (CH-15 skip).
- [ ] **Step 3: Commit** — `GO-API-117 test(scale): oversell, duplicate IPN, duplicate create and replica-kill invariants on three commerce replicas`

### Task 9: k8s overlays dev và prod-gcp

**Files:**
- Modify: `deploy/k8s/base/*/deployment.yaml` (bỏ `replicas`), `deploy/k8s/base/kustomization.yaml`, `tools/k8s/manifests.test.mjs`, `package.json` (`k8s:validate`)
- Create: `deploy/k8s/base/web/` (deployment, service, pdb, configmap: image `dticket/web`, cổng 80 / 8081), `deploy/k8s/overlays/dev/kustomization.yaml`, `deploy/k8s/overlays/prod-gcp/{kustomization.yaml,hpa.yaml,replicas.yaml,topology.yaml,serviceaccounts.yaml,gateway.yaml,config.yaml}`

**Interfaces:**
- Produces: `kubectl kustomize deploy/k8s/overlays/dev` và `…/prod-gcp` render được.

- [ ] **Step 1: Write the failing test rules** trong `manifests.test.mjs`:
  - base: không Deployment nào có `spec.replicas`.
  - dev: mọi Deployment `replicas: 1`, không có HPA.
  - prod-gcp: HPA đúng bảng Global Constraints (min/max, `averageUtilization` CPU 60); queue-controller `replicas: 2`, không HPA; mọi Deployment có `topologySpreadConstraints` theo `topology.kubernetes.io/zone`; ConfigMap có `KAFKA_TLS=true`, `KAFKA_SASL_MECHANISM=PLAIN`; mọi `*_DATABASE_URL` mẫu trong overlay chứa `target_session_attrs=read-write`.
  - Các luật cũ (probe, securityContext, PDB, maxUnavailable 0) áp cho `web`.
- [ ] **Step 2: Run, expect FAIL** — `pnpm k8s:validate`
- [ ] **Step 3: Implement** overlay. `gateway.yaml`: `Gateway` lớp `gke-l7-global-external-managed`, `HTTPRoute` → service `web`, `GCPBackendPolicy` gắn chính sách Cloud Armor tên giữ chỗ `dticket-armor`; tên miền / chứng chỉ là giá trị giữ chỗ. `serviceaccounts.yaml`: annotation `iam.gke.io/gcp-service-account: <svc>@PROJECT_ID.iam.gserviceaccount.com`. `resources` khởi đầu ghi chú "chỉnh sau k6 staging".
- [ ] **Step 4: Run, expect PASS** — `pnpm k8s:validate` (render cả base, dev, prod-gcp + test).
- [ ] **Step 5: Commit** — `GO-API-118 feat(k8s): dev and prod-gcp overlays (HPA, zone spread, Gateway API, Workload Identity)`

### Task 10: Runbook GCP và tài liệu

**Files:**
- Create: `ops/runbooks/gcp-setup.md`
- Modify: `docs/system/operations.md` (biến mới, pooler, heartbeat, công thức kết nối, compose 1 replica / scale, mục Khoảng trống), `docs/system/architecture.md` (bảng service compose: `pgbouncer`, `devtls`, TLS), `deploy/k8s/README.md` (overlays, Secret mới), `.env.example` (rà lại)

- [ ] **Step 1: Runbook** từng bước `gcloud`, vùng `asia-southeast1`: project + API, VPC + Private Service Access, GKE Autopilot, Cloud SQL PG16 Enterprise Plus HA + managed connection pooling (`pool_mode=transaction`) + tạo role `svc_*` và chạy `cmd/migrate` nối thẳng, Memorystore Redis Standard (AUTH + in-transit encryption, lấy CA), Managed Kafka (3 zone) + service account + khoá cho SASL PLAIN + `kafkatopics ensure -env production`, GCS hai bucket + HMAC + CORS + Cloud CDN, Secret Manager → `kubectl create secret` cho từng `dticket-<svc>`, Workload Identity, `kubectl apply -k deploy/k8s/overlays/prod-gcp`, kiểm sau dựng (readyz, một đơn mock), failover thử (Cloud SQL `failover`, Memorystore `failover`) và việc cần quan sát. Mục "chưa kiểm trên GCP thật" ở đầu runbook: presigned PUT GCS qua minio-go.
- [ ] **Step 2: Docs** như Files; công thức: pool mỗi pod × HPA tối đa ≤ giới hạn client của pooler; kết nối thật 50 mỗi role `svc_*`.
- [ ] **Step 3: Verify** — `pnpm test:gateway`, `pnpm k8s:validate` xanh; link trong docs trỏ đúng file.
- [ ] **Step 4: Commit** — `GO-API-119 docs(ops): GCP setup runbook; operations, architecture and k8s docs for the scalable deploy`

### Task 11: Overlay `dev-hpa` trên Kubernetes của OrbStack

**Files:**
- Create: `deploy/k8s/overlays/dev-hpa/` (kustomization, hpa, config trỏ tới compose qua mạng host của OrbStack, image `dticket-*:local` với `imagePullPolicy: Never`), `tools/dev/autoscale/up.sh`, `tools/dev/autoscale/down.sh`
- Modify: `tools/k8s/manifests.test.mjs` (luật cho dev-hpa), `package.json` (`dev:k8s:up`, `dev:k8s:down`)

- [ ] **Step 1: Test luật** — dev-hpa: HPA gateway 1–3, queue-http 1–4, commerce 1–4, identity / catalog / ticketing / notification 1–2, queue-controller `replicas: 1` không HPA; mọi container `imagePullPolicy: Never`. `pnpm k8s:validate` FAIL trước khi có overlay.
- [ ] **Step 2: Bật Kubernetes của OrbStack** (`orb start k8s`) nếu context `orbstack` chưa có; kiểm metrics-server chạy (k3s có sẵn).
- [ ] **Step 3: Overlay + script** — `up.sh`: kiểm context `orbstack`, `kubectl apply -k`, chờ mọi Deployment sẵn sàng. `down.sh`: `kubectl delete -k` (không đụng compose, không đụng volume). Gateway của dev-hpa phục vụ ở cổng riêng (18080), không tranh cổng với compose `full`.
- [ ] **Step 4: Verify** — `pnpm k8s:validate` xanh; `pnpm dev:k8s:up` ⇒ mọi pod Ready; một đơn mock qua gateway dev-hpa thành công; `kubectl get hpa` hiện số liệu CPU (không `<unknown>`); `pnpm dev:k8s:down` dọn sạch.
- [ ] **Step 5: Commit** — `GO-API-120 feat(dev): dev-hpa overlay on OrbStack Kubernetes (real HPA against the compose data stack)`

### Task 12: Giả lập người dùng và lượt chạy tự scale

**Files:**
- Create: `tools/loadtest/journey/journey.js` (k6), `tools/dev/autoscale/run.sh`, `tools/dev/autoscale/README.md`
- Modify: `package.json` (`dev:autoscale`)

- [ ] **Step 1: Kịch bản k6** — hành trình: xem trang sự kiện → đăng nhập dev → join → chờ được gọi → redeem → `POST /v1/me/orders` → thanh toán mock (IPN) → `GET /v1/me/tickets`. Bậc tải 100 → 1000 → 3000 VU, mỗi bậc 3 phút, hạ về 0 trong 2 phút. Sự kiện riêng mỗi lượt, sức chứa nhỏ hơn số người mua.
- [ ] **Step 2: `run.sh`** — chạy k6 (`grafana/k6:0.54.0`) vào gateway dev-hpa; mỗi 10 s ghi `kubectl get hpa` và số pod ra `results/<thời điểm>/hpa.log`; cuối lượt chạy `invariants.mjs` và in tóm tắt: số pod tối đa từng service, số vé bán / sức chứa, số vi phạm.
- [ ] **Step 3: Verify** — `pnpm dev:autoscale`: commerce và queue-http đạt > 1 pod lúc tải cao và về 1 sau khi hạ tải trong ≤ 10 phút; 0 vi phạm bất biến; vé bán = sức chứa; không đơn PAID hai lần. Ghi kết quả vào README.
- [ ] **Step 4: Commit** — `GO-API-121 test(dev): simulated buyers drive HPA on dev-hpa; invariants hold while pods scale`
