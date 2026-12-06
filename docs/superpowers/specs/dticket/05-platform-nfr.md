# 05 — Nền tảng & yêu cầu phi chức năng (Platform / NFR)

> Ngày: 2026-11-15 · Trạng thái: bản nháp chờ duyệt
>
> **Đã thay thế phần nền tảng (ghi 2026-12-06, GO-API-141).** §1–§4 (monorepo Node 24 / NestJS / Prisma / BullMQ / Turborepo, Terraform AWS: ECS Fargate, RDS, hai nhóm ElastiCache `redis-core` / `redis-cache`, CloudFront; CI/CD và migration `prisma migrate deploy` không có down) **không còn đúng**. Thực tế: backend Go, migration goose có Down thật (`cmd/migrate -down-to`), một Redis (`noeviction`, TLS), job queue trên Postgres (`internal/jobs`), Kafka + outbox, k8s Job `migrate` / `kafkatopics`, GCP (`deploy/k8s/overlays/prod-gcp`, spec `../2026-12-03-scalable-deploy-gcp-design.md`). Xem [`docs/system/operations.md`](../../../system/operations.md) và [`architecture.md`](../../../system/architecture.md). Mục tiêu NFR (tải đỉnh, SLO, bảo mật §5–§6 trở đi) vẫn là căn cứ, nhưng chi tiết công cụ trong đó có thể cũ.
> Spec nền: `../2026-11-15-dticket-design.md` (gọi tắt **master**). Master thắng khi mâu thuẫn; tài liệu này chỉ thêm chi tiết. Bất đồng nằm ở §10.
> Liên quan: `01-catalog-inventory.md` (tồn kho, phòng chờ), `02-orders-payments.md` (đơn, IPN, đối soát), `03-tickets-checkin.md` (QR, PWA soát vé), `04-frontend-apps.md` (web/admin/checkin, identity). Tài liệu này **không** định nghĩa lại API, schema hay luồng nghiệp vụ của các phân hệ đó — chỉ nêu yêu cầu hạ tầng/NFR mà chúng phải đáp ứng.

---

## 0. Tóm tắt quyết định của tài liệu này

| # | Quyết định | Lý do ngắn |
|---|---|---|
| P1 | Node.js **24 LTS**, pnpm 10, Turborepo 2, TypeScript 5.x `strict` | LTS đang Active tại thời điểm viết; một runtime cho mọi app |
| P2 | Test runner **Vitest** cho mọi package/app (NestJS qua `unplugin-swc`), **Playwright** cho E2E, **k6** cho tải | Một runner, nhanh, ESM-native |
| P3 | Mỗi môi trường một **AWS account** (Organizations): `tooling` (ECR, CI OIDC), `staging`, `prod`; `perf` dựng tạm khi load test | Cô lập quyền và chi phí |
| P4 | **PgBouncer** (transaction mode, ≥ 1.21, bật `max_prepared_statements`) chạy như ECS service, thay vì RDS Proxy | Di động sang cloud VN; tránh session pinning với Prisma prepared statements |
| P5 | ElastiCache **cluster mode disabled**, **hai replication group**: `redis-core` (`noeviction`: BullMQ, phòng chờ, khoá) và `redis-cache` (`allkeys-lru`: cache, rate limit, ISR cache) | BullMQ yêu cầu `noeviction`; tránh hash-tag phức tạp của cluster mode; dữ liệu phòng chờ không được bị evict |
| P6 | Khoá ký QR Ed25519 **không ký qua KMS từng vé**; private key lưu trong Secrets Manager (mã hoá bằng KMS CMK riêng), chỉ task `worker` giải mã và ký in-memory | Quota KMS asymmetric (~300 req/s) không đủ cho đỉnh phát vé; di động |
| P7 | Triển khai **ECS native blue/green** cho `api`, `web`, `admin`; **rolling** cho `worker` | Rollback tức thì cho đường có traffic |
| P8 | Migration **expand/contract**, chạy `prisma migrate deploy` bằng **one-off ECS task** trước khi deploy; không có down-migration | App N-1 luôn chạy được trên schema N |
| P9 | Quan sát: **OpenTelemetry** → ADOT collector → CloudWatch Logs / X-Ray / Amazon Managed Prometheus + Managed Grafana; **Sentry** cho lỗi FE/BE | Dữ liệu ở cùng region; OTel giữ khả năng đổi backend |
| P10 | **Deploy freeze** tự động từ T-24h đến T+6h quanh mỗi đợt mở bán bật phòng chờ | Không thay đổi hệ thống khi đang chịu tải |

---

## 1. Monorepo & công cụ

### 1.1 Cấu trúc (bổ sung cho master §3)

```
apps/            api · worker · web · admin · checkin            (theo master)
packages/        db · contracts · domain · ui · config            (theo master)
                 platform   ← MỚI (đề xuất §10): env loader (zod), logger (pino), OTel bootstrap,
                              feature-flag client, Redis/BullMQ connection factory
tools/
  mock-payment-provider/   ← MỚI: giả lập VNPay/MoMo (local, CI, staging, perf) — không deploy prod
  loadtest/                ← kịch bản k6 (§5.4)
infra/
  docker-compose.yml       môi trường local
  terraform/
    modules/  network · ecs-service · rds · redis · cdn-waf · ses · secrets · observability · pgbouncer
    envs/     tooling · staging · prod · perf
ops/
  runbooks/                runbook vận hành (§7.6)
```

Tên package npm: `@dticket/<tên thư mục>` (ví dụ `@dticket/api`, `@dticket/db`).

### 1.2 Phiên bản & cấu hình chung

| Mục | Lựa chọn |
|---|---|
| Node | 24 LTS; ghim trong `.nvmrc` + `engines.node: ">=24 <25"`; image `node:24-bookworm-slim` |
| Package manager | pnpm 10 qua Corepack (`"packageManager": "pnpm@10.x.y"` ghim chính xác) |
| TypeScript | `strict: true`, `noUncheckedIndexedAccess`, `exactOptionalPropertyTypes`, `noImplicitOverride`; base ở `packages/config/tsconfig/base.json` |
| Module | ESM cho packages + Next.js; NestJS build bằng SWC |
| Lint | ESLint 9 flat config (`packages/config/eslint`): `typescript-eslint` type-checked, `eslint-plugin-import` (cấm import chéo module NestJS ngoài service public — xem master §3 "ranh giới module", thực thi bằng `no-restricted-imports`/`eslint-plugin-boundaries`), `@next/eslint-plugin-next` |
| Format | Prettier 3 (chạy riêng, không qua ESLint) |
| Git hooks | `lefthook`: pre-commit = prettier + eslint trên file staged; commit-msg = commitlint |
| Commit | **Conventional Commits**; `scope` = tên app/package (`feat(api): ...`, `fix(db): ...`, `chore(infra): ...`); `BREAKING CHANGE:` bắt buộc khi đổi contracts không tương thích |
| Branch | trunk-based: `main` luôn deploy được; nhánh ngắn `feat/*`, `fix/*`; squash merge |
| Versioning | Không publish package; ảnh Docker gắn tag = git SHA |

### 1.3 Turborepo task graph (`turbo.json`)

| Task | `dependsOn` | Cache | Ghi chú |
|---|---|---|---|
| `db:generate` | — | có (input: `packages/db/prisma/**`) | sinh Prisma client |
| `build` | `^build`, `db:generate` | có (`dist/**`, `.next/**` trừ `.next/cache`) | |
| `typecheck` | `^build`, `db:generate` | có | `tsc --noEmit` |
| `lint` | `^build` | có | |
| `test` | `db:generate` | có | unit, không cần Docker |
| `test:integration` | `db:generate` | **không** | Testcontainers |
| `dev` | `db:generate` | không, `persistent: true` | |
| `e2e` | `build` | không | chạy ở root qua Playwright |

Remote cache: Vercel Remote Cache hoặc tự host (`ducktors/turborepo-remote-cache` trên S3) — chọn tự host trên S3 account `tooling`.

### 1.4 Script ở root `package.json`

```jsonc
{
  "scripts": {
    "infra:up":        "docker compose -f infra/docker-compose.yml up -d --wait",
    "infra:down":      "docker compose -f infra/docker-compose.yml down",
    "infra:reset":     "docker compose -f infra/docker-compose.yml down -v && pnpm infra:up",
    "dev":             "turbo run dev",                      // mọi app; một app: pnpm dev --filter=@dticket/api
    "build":           "turbo run build",
    "db:generate":     "turbo run db:generate",
    "db:migrate":      "pnpm --filter @dticket/db exec prisma migrate dev",     // tạo + áp migration (local)
    "db:migrate:deploy":"pnpm --filter @dticket/db exec prisma migrate deploy", // CI / one-off task
    "db:seed":         "pnpm --filter @dticket/db run seed",                    // SEED_PROFILE=minimal|demo|load
    "db:reset":        "pnpm --filter @dticket/db exec prisma migrate reset --force",
    "db:studio":       "pnpm --filter @dticket/db exec prisma studio",
    "test":            "turbo run test",
    "test:integration":"turbo run test:integration",
    "e2e":             "playwright test -c e2e/playwright.config.ts",
    "e2e:ui":          "playwright test -c e2e/playwright.config.ts --ui",
    "load":            "k6 run tools/loadtest/run.js",                          // K6_SCENARIO=browse|queue|hold-ga|hold-seat|ipn
    "lint":            "turbo run lint",
    "typecheck":       "turbo run typecheck",
    "format":          "prettier --write .",
    "format:check":    "prettier --check .",
    "check":           "turbo run lint typecheck test"                          // chạy trước khi mở PR
  }
}
```

Lệnh developer thường dùng:

| Việc | Lệnh |
|---|---|
| Cài đặt lần đầu | `corepack enable && pnpm install && pnpm infra:up && pnpm db:migrate && SEED_PROFILE=demo pnpm db:seed` |
| Chạy mọi app | `pnpm dev` |
| Chạy một app | `pnpm dev --filter=@dticket/api` (app + package phụ thuộc: `--filter=@dticket/web...`) |
| Test tất cả (unit) | `pnpm test` |
| Test integration | `pnpm test:integration` (cần Docker) |
| Test một file | `pnpm --filter @dticket/api exec vitest run src/inventory/hold.service.spec.ts` |
| Test theo tên | `pnpm --filter @dticket/domain exec vitest run -t "promo stacking"` |
| Lint / typecheck | `pnpm lint` / `pnpm typecheck` |
| E2E | `pnpm e2e` (yêu cầu `pnpm infra:up` + app chạy, hoặc dùng `webServer` của Playwright) |
| Load test local (nhỏ) | `K6_SCENARIO=hold-ga K6_VUS=200 pnpm load` |

### 1.5 Local dev (`infra/docker-compose.yml`)

| Service | Image | Cổng | Mục đích |
|---|---|---|---|
| `postgres` | `postgres:16` | 5432 | DB chính; `shared_preload_libraries=pg_stat_statements` |
| `pgbouncer` | `edoburu/pgbouncer` (≥ 1.21) | 6432 | Giống prod (transaction mode); app local dùng 6432, migration dùng 5432 |
| `redis-core` | `redis:7` `--maxmemory-policy noeviction` | 6379 | BullMQ, phòng chờ |
| `redis-cache` | `redis:7` `--maxmemory-policy allkeys-lru` | 6380 | cache, rate limit |
| `s3` | `chrislusf/seaweedfs` (SeaweedFS) | 9000 | S3 (bucket `dticket-media-dev`, `dticket-uploads-dev` tạo bởi job `s3-init`) |
| `mailpit` | `axllent/mailpit` | 1025 SMTP / 8025 UI | Bắt mọi email |
| `mock-pay` | build từ `tools/mock-payment-provider` | 4010 | VNPay + MoMo giả lập |
| `otel-lgtm` (profile `obs`) | `grafana/otel-lgtm` | 3001/4317/4318 | Tuỳ chọn: xem trace/log local |

**Mock payment provider** (hợp đồng tham số/chữ ký do `02` sở hữu; mock phải qua cùng bộ contract test §9.3):
- Trang redirect giả lập với nút: *Thành công*, *Thất bại*, *Huỷ*, *Hết hạn*.
- Chế độ điều khiển qua query/header hoặc admin API của mock: IPN trễ N giây, IPN gửi trùng K lần, IPN đến **trước** return URL, IPN không bao giờ đến (để test đối soát), chữ ký sai, số tiền lệch.
- Ký bằng secret test giống thuật toán thật (VNPay HMAC-SHA512, MoMo HMAC-SHA256).
- Endpoint truy vấn giao dịch (tương đương `querydr` / MoMo `query`) để worker đối soát.
- Ở `perf`: chế độ "burst" bắn IPN hàng loạt theo tốc độ cấu hình.

---

## 2. Môi trường, cấu hình, secrets, feature flags

### 2.1 Môi trường

| Môi trường | Account | Mục đích | Cổng thanh toán | Dữ liệu | Quy mô |
|---|---|---|---|---|---|
| `local` | — | phát triển | `mock-pay` | seed | docker-compose |
| `ci` | GitHub runner | PR checks | `mock-pay` | seed/Testcontainers | ephemeral |
| `staging` | `staging` | tích hợp, UAT, demo ban tổ chức | VNPay sandbox, MoMo test **+** `mock-pay` (chọn theo flag) | seed `demo`, **không bao giờ** dữ liệu thật | tối thiểu (1 task/service, RDS single-AZ `db.t4g.medium`) |
| `perf` | `staging` (workspace riêng) | load test | `mock-pay` (sandbox không cho phép tải) | seed `load` | **giống prod on-sale**; dựng trước, huỷ sau |
| `prod` | `prod` | thật | VNPay/MoMo production | thật | §3.3 |

Domain: `dticket.vn` (web), `admin.dticket.vn`, `checkin.dticket.vn`, `api.dticket.vn`, `static.dticket.vn` (S3). Staging: `*.staging.dticket.vn`. Tên miền thật là giả định.

### 2.2 Cấu hình

- Mỗi app có `src/env.ts` gọi `loadEnv(schema)` từ `@dticket/platform`; schema zod khai báo **mọi** biến; app **fail-fast** khi thiếu/sai (log tên biến, không log giá trị).
- Biến phân loại: `APP_*` (không bí mật, SSM Parameter Store `/dticket/<env>/<app>/*`), `SECRET_*` (Secrets Manager). ECS task definition inject cả hai qua `secrets` (valueFrom ARN) — không đọc SDK lúc runtime trừ khoá QR (P6).
- `packages/contracts` không chứa env; FE chỉ nhận biến `NEXT_PUBLIC_*` đã được whitelist trong schema của từng Next app.
- `.env.example` sinh tự động từ schema (script `pnpm --filter @dticket/platform run env:example`), commit vào repo; `.env` local trong `.gitignore`.

### 2.3 Secrets

| Secret | Nơi lưu | Ai đọc (task role) | Xoay vòng |
|---|---|---|---|
| DB password app (`dticket_app`), migrator (`dticket_migrator`), reporting (`dticket_ro`) | Secrets Manager (RDS-managed rotation) | api/worker/pgbouncer; migrator task; reporting | 90 ngày, tự động |
| VNPay `hashSecret`, `tmnCode`; MoMo `accessKey`/`secretKey` | Secrets Manager | api, worker | khi đổi với cổng; hỗ trợ 2 secret song song khi chuyển |
| JWT signing key(s) | Secrets Manager (JSON nhiều `kid`) | api | 180 ngày, giữ key cũ đến hết TTL refresh |
| **QR Ed25519 private key** | Secrets Manager, mã hoá bằng CMK `alias/dticket-qr` (key policy chỉ cho `worker` task role `kms:Decrypt`) | **chỉ worker** | theo `03` (mỗi key có `kid`; public key phân phối cho thiết bị soát vé) |
| Turnstile secret, SMS API key, Sentry DSN (BE) | Secrets Manager | api/worker | khi cần |
| CI deploy | **không có key dài hạn**: GitHub OIDC → IAM role theo môi trường | GitHub Actions | — |

Quy tắc: không secret trong repo (gitleaks chặn ở pre-commit và CI); không secret trong log/Sentry (redact); dev local dùng secret giả trong `.env`.

### 2.4 Feature flags

- Tự xây đơn giản: bảng `feature_flag(key text pk, enabled bool, rules jsonb, updated_by, updated_at)`; client trong `@dticket/platform` cache in-process 10 giây + pub/sub Redis để làm mới tức thì. Sửa qua admin (quyền `ops:flags`), mọi thay đổi ghi `audit_log`. Interface tương thích OpenFeature để thay nhà cung cấp sau.
- Flag theo sự kiện (bật phòng chờ, tốc độ admission, giới hạn vé) **không** phải feature flag — thuộc cấu hình sự kiện của `01`.

| Flag (kill switch) | Mặc định | Dùng khi |
|---|---|---|
| `payments.vnpay.enabled` / `payments.momo.enabled` | on | cổng lỗi → ẩn phương thức, không tạo attempt mới |
| `checkout.turnstile.enforce` | on (prod) | Turnstile sự cố → chuyển chế độ chỉ log |
| `auth.phone_verification.required_for_high_demand` | on | |
| `tickets.email_pdf_attachment` | on | dưới tải: gửi email chỉ có link, PDF tạo sau |
| `catalog.search.enabled` | on | tắt tìm kiếm full-text khi DB nóng |
| `reporting.live_dashboard` | on | tắt/giảm tần suất dashboard realtime trong on-sale |
| `me.ticket_transfer.enabled` | off (P3) | |
| `site.read_only` | off | chế độ suy giảm §8.4: chỉ đọc, banner thông báo |

---

## 3. Hạ tầng AWS (Terraform)

### 3.1 Terraform

- Terraform ≥ 1.10, provider AWS ghim; state S3 (versioning, SSE-KMS) + `use_lockfile` native locking, một state/env.
- Module nội bộ ở `infra/terraform/modules`; `envs/<env>` chỉ truyền biến (kích thước, số task, domain).
- `terraform plan` chạy trên PR có thay đổi `infra/**` (comment kết quả); `apply` qua workflow có approval; `prod` apply không trong deploy freeze.
- Gắn tag bắt buộc: `app=dticket`, `env`, `owner`, `cost-center` (phục vụ Cost Explorer theo on-sale).

### 3.2 Mạng (VPC, mỗi env một VPC, `10.<env>.0.0/16`)

| Lớp subnet | 3 AZ (prod) / 2 AZ (staging) | Chứa | Route |
|---|---|---|---|
| public `/24` | a,b,c | ALB, NAT Gateway | IGW |
| private-app `/20` | a,b,c | ECS tasks (api, worker, web, admin, checkin, pgbouncer) | NAT (1/AZ ở prod, 1 chung ở staging) |
| private-data `/24` | a,b,c | RDS, ElastiCache | **không** ra internet |

- VPC endpoints (giảm NAT + giữ traffic nội bộ): gateway S3; interface ECR api/dkr, Secrets Manager, SSM, KMS, CloudWatch Logs, STS, SQS.
- Security groups theo nguyên tắc tối thiểu: ALB ← chỉ CloudFront managed prefix list; api ← ALB; pgbouncer ← api/worker; RDS ← pgbouncer, migrator, reporting; Redis ← api/worker/web.
- ALB chỉ nhận request có header bí mật `X-Origin-Verify` do CloudFront chèn (xoay qua Secrets Manager) — chặn bypass CDN/WAF.
- Outbound cố định qua NAT EIP — cung cấp IP này cho VNPay/MoMo nếu họ yêu cầu whitelist cho API truy vấn/hoàn tiền.

### 3.3 ECS Fargate services (prod)

| Service | CPU/RAM task | Min / max (thường) | Pre-scale on-sale | Scaling policy | Ghi chú |
|---|---|---|---|---|---|
| `api` | 1 vCPU / 2 GB | 3 / 20 | min **40**, max 80 | target tracking: `ALBRequestCountPerTarget` = 500, CPU 55% | ARM64 (Graviton); `stopTimeout` 30s, drain ALB 20s |
| `worker` | 1 vCPU / 2 GB | 2 / 10 | min 8, max 20 | step scaling theo custom metric `bullmq_waiting_jobs` (mỗi queue) | `stopTimeout` 120s: đóng worker BullMQ graceful |
| `web` | 1 vCPU / 2 GB | 3 / 15 | min 15, max 40 | CPU 55% + request count | Next.js standalone; ISR cache handler dùng `redis-cache` |
| `admin` | 0.5 vCPU / 1 GB | 2 / 4 | 2 | CPU 60% | chỉ sau WAF admin rules |
| `checkin` | 0.25 vCPU / 0.5 GB | 2 / 4 | 2 | CPU | chỉ phục vụ asset PWA; xem §10 đề xuất chuyển S3 static |
| `pgbouncer` | 1 vCPU / 2 GB | 2 / 2 | **4** | cố định | sau NLB nội bộ; `server_lifetime` ngắn + `dns_max_ttl` 15s để theo kịp failover RDS |
| `migrator` | 0.5 vCPU / 1 GB | one-off | — | — | cùng image `api`, command `migrate deploy` |

- Scheduled scaling: Terraform/admin tạo `aws_appautoscaling_scheduled_action` theo lịch mở bán (T-60 phút nâng min, T+3h trả về). Fargate cần ~60–120s để thêm task → **không dựa vào reactive scaling lúc T0**.
- Yêu cầu tăng quota trước P2: Fargate vCPU on-demand (≥ 200 vCPU), ALB LCU reservation cho khung on-sale.
- Health check: `/healthz` (liveness, không chạm DB), `/readyz` (DB qua pgbouncer + redis-core ping < 200ms).

### 3.4 RDS PostgreSQL 16

| Thuộc tính | Giá trị |
|---|---|
| Engine | PostgreSQL 16.x, Multi-AZ (1 standby đồng bộ) |
| Instance thường | `db.r7g.large` (2 vCPU, 16 GB) |
| Instance on-sale | `db.r7g.2xlarge` (8 vCPU, 64 GB); nâng **T-48h** (gây failover ~60–120s — làm ngoài giờ cao điểm, trước freeze), hạ T+48h. Nếu load test cho CPU > 60% → `db.r7g.4xlarge` |
| Storage | gp3 400 GB (baseline 12.000 IOPS, 500 MB/s), autoscaling tới 1 TB |
| Pooling | PgBouncer transaction mode (P4); `default_pool_size` 120 tới primary |
| Read replica | 1 × `db.r7g.large` cho `reporting` + export (master §3 ngoại lệ reporting); replica lag alert > 30s |
| Tham số chính | `max_connections` 1000; `idle_in_transaction_session_timeout` 10s; `statement_timeout` (role app) 5s, (role reporting) 60s; `lock_timeout` (role app) 2s; `log_min_duration_statement` 200ms; `pg_stat_statements` bật; `track_io_timing` on |
| Bảo vệ | Encryption at rest KMS; TLS bắt buộc (`rds.force_ssl=1`); deletion protection; Performance Insights 7 ngày (miễn phí) |
| Backup | §8.2 |

Role DB: `dticket_migrator` (DDL), `dticket_app` (DML, **không** DDL; `audit_log` chỉ `INSERT`/`SELECT`), `dticket_ro` (SELECT trên view reporting, chạy trên replica).

### 3.5 ElastiCache (P5)

| Replication group | Engine | Node thường → on-sale | Topology | `maxmemory-policy` | Nội dung |
|---|---|---|---|---|---|
| `redis-core` | Redis OSS 7.1 | `cache.r7g.large` → `cache.r7g.xlarge` | 1 primary + 1 replica, Multi-AZ, auto-failover | `noeviction` | BullMQ (prefix `bull`), phòng chờ (`01`), khoá ngắn hạn, kết quả idempotency nóng (bản chính ở PG theo `02`) |
| `redis-cache` | Redis OSS 7.1 | `cache.r7g.large` → `cache.r7g.xlarge` | 1 primary + 2 replica (đọc từ replica cho cache) | `allkeys-lru` | cache catalog/sơ đồ ghế, rate-limit counters, Next.js ISR cache, session phụ |

Lý do không dùng cluster mode: BullMQ trên Redis Cluster đòi mọi key của một queue cùng hash slot (`{queue}` prefix) → một queue nóng vẫn dồn về một shard, không được lợi; thêm rủi ro Lua multi-key. Tải ước tính (§5) dưới ~100k ops/s mỗi group — một primary `r7g.xlarge` (enhanced I/O multiplexing) đáp ứng. Mất Redis-core khi failover: job BullMQ có thể mất vài giây gần nhất → chấp nhận được vì outbox relay re-enqueue sự kiện chưa ack và sweeper hold 30s (master §5.3, D9). Phòng chờ khi failover: theo `06-waiting-room.md` §9.1 (mọi failover đều đối soát từ PG; không ai mất vị trí, không cấp admission trùng). Controller nhận sự kiện ElastiCache qua SNS.

### 3.6 S3, CloudFront, WAF, Route53, ACM, SES, KMS

**S3**
| Bucket | Nội dung | Truy cập |
|---|---|---|
| `dticket-<env>-assets` | ảnh sự kiện, sơ đồ ghế tĩnh (JSON có version) | public qua CloudFront OAC |
| `dticket-<env>-private` | PDF vé, export báo cáo | presigned URL ≤ 15 phút |
| `dticket-<env>-audit` | bản sao audit log, Object Lock (compliance mode) | chỉ ghi bởi worker |
| `dticket-<env>-backups` | `pg_dump` logic hàng tuần (§8.2) | chỉ role backup |

Mọi bucket: Block Public Access, SSE-KMS, versioning; lifecycle §6.10.

**CloudFront** (một distribution/host): behaviors
- `/_next/static/*`, `static.*`: cache 1 năm (immutable, hash tên file).
- HTML trang sự kiện (`web`): cache theo `s-maxage` từ Next (ISR); invalidation khi admin publish/sửa sự kiện (do `01`/`04` phát event, worker gọi invalidation).
- `/v1/public/*` (catalog, sơ đồ ghế, availability): micro-cache **1–5 giây** theo header `Cache-Control` do api trả; cache key không gồm cookie.
- `/v1/me/*`, `/v1/admin/*`, `/v1/checkin/*`, `/v1/webhooks/*`: không cache, forward đủ header.
- Origin Shield bật (ap-southeast-1) để gộp miss khi bão truy cập.

**WAF (WebACL gắn CloudFront)** — thứ tự ưu tiên:

| # | Rule | Phạm vi | Hành động |
|---|---|---|---|
| 1 | Allow IP set cổng thanh toán (VNPay/MoMo công bố) | `/v1/webhooks/*` | allow (vẫn verify chữ ký ở app) |
| 2 | Chặn `/v1/webhooks/*` từ IP khác | `/v1/webhooks/*` | block (ban đầu **count** 2 tuần để xác nhận danh sách IP) |
| 3 | Admin IP allowlist (tuỳ chọn, bật bằng biến Terraform) | host `admin.*` | block nếu ngoài list |
| 4 | AWS `AmazonIpReputationList`, `KnownBadInputs`, `CommonRuleSet` (loại `SizeRestrictions_BODY` cho upload admin) | tất cả | block |
| 5 | `AnonymousIpList` | đường mua (`/v1/me/*` giữ chỗ/đơn, join phòng chờ) | count → challenge (VPN hợp lệ vẫn qua được) |
| 6 | Bot Control **Common** | tất cả | block bot xấu, cho verified bots (Google) vào catalog |
| 7 | Bot Control **Targeted** (scope-down) | join phòng chờ, giữ chỗ, OTP | challenge/CAPTCHA |
| 8 | Rate-based / IP (5 phút) | toàn site: 3.000; OTP: 20; join queue: 60; giữ chỗ: 120 | block 5 phút |
| 9 | Body > 64 KB trên `/v1/me/*`, `/v1/public/*` | | block |

Lưu ý quan trọng: nhà mạng di động VN dùng **CGNAT** — rất nhiều người dùng chung một IP. Giới hạn theo IP ở WAF phải rộng; giới hạn chặt nằm ở tầng ứng dụng theo tài khoản/thiết bị (§6.4). Không geo-block mặc định (có khách nước ngoài).

**Route53/ACM**: hosted zone `dticket.vn`; ACM cert ở `us-east-1` cho CloudFront và `ap-southeast-1` cho ALB; DNSSEC bật; CAA record chỉ cho Amazon.

**SES**: domain identity với DKIM (Easy DKIM), SPF, DMARC `p=quarantine` → `reject` sau 1 tháng; MAIL FROM riêng `mail.dticket.vn`. Xin production access và **tăng sending rate ≥ 100 email/giây** trước on-sale lớn (mặc định sau duyệt chỉ ~14/s). Configuration set → bounce/complaint qua SNS → SQS → worker cập nhật suppression list (do `03` xử lý thông báo).

**KMS**: CMK riêng: `alias/dticket-rds`, `alias/dticket-s3`, `alias/dticket-secrets`, `alias/dticket-qr` (P6, key policy hẹp nhất, CloudTrail theo dõi mọi `Decrypt`). Rotation tự động hằng năm cho CMK đối xứng.

### 3.7 Ước tính chi phí (USD/tháng, ap-southeast-1, giá niêm yết, làm tròn — chỉ để lập ngân sách)

| Hạng mục | Steady state (prod) | Ngày on-sale (cộng thêm, ~1 ngày nâng cấp + 2 ngày RDS lớn) |
|---|---|---|
| ECS Fargate (≈ 15 task ARM thường) | 450 | +60 (≈ 80 task × 8h) |
| RDS Multi-AZ r7g.large + gp3 400 GB + backup | 650 | +40 (r7g.2xlarge × 4 ngày chênh lệch) |
| RDS read replica r7g.large | 220 | — |
| ElastiCache 2 group (5 node r7g.large) | 900 | +30 |
| PgBouncer + NLB nội bộ | 40 | +5 |
| ALB (+ LCU reservation ngày on-sale) | 40 | +50 |
| NAT Gateway ×3 + data | 150 | +20 |
| CloudFront (data + request, ~2 TB/tháng thường) | 200 | +150 (50k người × ~3 MB + polling) |
| WAF + Bot Control (Common + Targeted scope-down) | 120 | +100 (~60M request kiểm tra) |
| CloudWatch / AMP / AMG / X-Ray | 300 | +80 |
| SES, Secrets, KMS, Route53, S3 | 80 | +20 |
| Sentry (SaaS, Team) | 30–80 | (quota event) |
| **Tổng** | **≈ 3.200** | **≈ +550 mỗi đợt mở bán lớn** |
| Staging (tối thiểu) | ≈ 500 | — |
| `perf` (dựng ~2 ngày/lần test) | — | ≈ 300/lần |

Tối ưu sau: Savings Plan Compute (−20–30% Fargate), Reserved cho RDS/ElastiCache steady (−30–40%), Valkey thay Redis OSS (−20% ElastiCache — §10).

### 3.8 Data residency (master §8) & tính di động

- Trạng thái: **chưa có xác nhận pháp lý** về việc lưu dữ liệu cá nhân người mua VN tại Singapore. Việc phải làm ở P0: (1) tư vấn pháp lý; (2) lập **hồ sơ đánh giá tác động chuyển dữ liệu ra nước ngoài** và gửi Bộ Công an (A05) trong hạn luật định nếu giữ AWS SG; (3) quyết định trước P1 go-live.
- Nguyên tắc giữ di động (áp dụng ngay, bất kể quyết định):

| Thành phần | Trên AWS | Trên cloud VN (Viettel IDC / FPT Cloud — cần xác minh danh mục dịch vụ cụ thể) | Ràng buộc thiết kế |
|---|---|---|---|
| Compute | ECS Fargate | Kubernetes managed (hoặc VM + Docker Compose/Nomad) | Chỉ dùng container OCI + env; không Lambda/Step Functions trong đường nghiệp vụ |
| Postgres | RDS | Managed PostgreSQL 16 của nhà cung cấp hoặc tự vận hành (Patroni) | Không dùng extension chỉ có ở RDS; pooling bằng PgBouncer (P4) |
| Redis | ElastiCache | Managed Redis/Valkey hoặc tự vận hành Sentinel | Không cluster mode (P5) |
| Object storage | S3 | Object storage tương thích S3 | Chỉ dùng S3 API chuẩn (SeaweedFS local chứng minh) |
| CDN/WAF | CloudFront + WAF | CDN trong nước (VNCDN, Viettel CDN) + WAF; hoặc giữ CDN quốc tế chỉ cho asset tĩnh không có PII | Bot Control/Turnstile: Turnstile là SaaS độc lập, giữ được |
| Email | SES | SMTP của nhà cung cấp trong nước | Bọc sau interface (master §10) |
| Secrets/KMS | Secrets Manager + KMS | Vault (tự host) hoặc KMS của nhà cung cấp | Code chỉ thấy env + interface `SecretSource`; khoá QR load in-memory (P6) |
| Quan sát | CloudWatch/AMP/X-Ray | Grafana LGTM tự host | OTel làm chuẩn (P9) |

Chi phí chuyển ước tính: viết lại Terraform module (~2–3 tuần), không đổi code ứng dụng ngoài adapter.

---

## 4. CI/CD (GitHub Actions)

### 4.1 PR checks (`.github/workflows/pr.yml`) — bắt buộc xanh để merge

| Job | Nội dung | Thời gian mục tiêu |
|---|---|---|
| `setup` | pnpm cache + Turbo remote cache; `turbo run ... --filter=...[origin/main]` (chỉ phần bị ảnh hưởng) | |
| `quality` | `format:check`, `lint`, `typecheck`, commitlint tiêu đề PR | < 4 phút |
| `unit` | `pnpm test` (coverage `packages/domain` ≥ 90% lines, gate) | < 5 phút |
| `integration` | `pnpm test:integration` (Testcontainers PG 16 + Redis 7 trên runner) | < 10 phút |
| `db-migration` | `prisma migrate diff` (schema ↔ migration khớp); **squawk** lint SQL (cấm lock nặng, `ADD COLUMN ... NOT NULL` không default, index không `CONCURRENTLY` trên bảng nóng); áp toàn bộ migration lên DB trống | < 3 phút |
| `contracts` | sinh OpenAPI; `oasdiff breaking` so với `main` → fail nếu breaking mà không có label `api-breaking` | < 2 phút |
| `security` | gitleaks, `osv-scanner` (lockfile), CodeQL (JS/TS), license check (cấm GPL/AGPL trong runtime deps) | song song |
| `build-images` | build Docker mọi app bị ảnh hưởng (không push), Trivy scan (fail HIGH/CRITICAL có fix) | < 8 phút |
| `e2e-smoke` | docker-compose + app build, Playwright **smoke** (mua GA với mock-pay thành công) | < 10 phút |
| `terraform` | chỉ khi `infra/**` đổi: `fmt`, `validate`, `tflint`, `checkov`, `plan` (staging & prod, comment vào PR) | |

Nightly (`nightly.yml`): full E2E, contract test với **sandbox thật** VNPay/MoMo (§9.3), ZAP baseline scan vào staging, `osv-scanner` toàn repo, Renovate đẩy PR cập nhật dependency (gộp minor/patch theo tuần).

### 4.2 Pipeline deploy (`deploy.yml`, trigger: merge vào `main`)

```
build & push image (mỗi app, tag = SHA, ký cosign, SBOM) → ECR (account tooling, replicate sang prod region DR)
   │
   ▼  staging (tự động)
check freeze? (không áp cho staging)
→ run migrator one-off task (prisma migrate deploy) → chờ exit 0
→ deploy api, web, admin, checkin (blue/green) + worker (rolling)
→ post-deploy: Playwright smoke vào staging + synthetic API check
   │
   ▼  prod (GitHub Environment "production": 1 approver, chỉ giờ hành chính trừ hotfix)
check deploy freeze (§4.5) → migrator task → deploy cùng digest đã chạy ở staging
→ bake 10 phút với alarm gate → hoàn tất hoặc auto-rollback
```

- **Cùng image digest** đi từ staging lên prod; không build lại.
- Thứ tự an toàn: migrator (expand) → `worker` → `api` → `web/admin/checkin`.

### 4.3 Chiến lược migration (expand/contract)

| Quy tắc | Chi tiết |
|---|---|
| Tương thích ngược | Mọi migration trong release N phải chạy được với code N-1 (vì blue/green có hai bản chạy song song, và rollback app không rollback DB) |
| Đổi tên/kiểu cột | 3 release: (1) thêm cột mới + ghi kép, (2) backfill bằng job worker theo batch 1.000 dòng + đọc từ cột mới, (3) xoá cột cũ |
| Thêm `NOT NULL` | thêm nullable → backfill → `ADD CONSTRAINT ... NOT VALID` → `VALIDATE CONSTRAINT` (release sau) |
| Index | `CREATE INDEX CONCURRENTLY` trong migration file riêng chỉ chứa câu đó (xác nhận Prisma không bọc transaction cho file này; nếu có, dùng script migrator riêng) |
| Khoá | Đầu mỗi migration: `SET lock_timeout = '3s'; SET statement_timeout = '60s';` — thất bại thì retry, không làm nghẽn bảng nóng (`ticket_type`, `show_seat`, `order`) |
| Backfill dữ liệu lớn | không trong migration; job worker idempotent, có tiến độ |
| Down migration | không viết; sửa lỗi bằng migration tiến (forward-fix); thảm hoạ dữ liệu → PITR (§8.2) |
| Chạy | one-off ECS task `migrator` (role `dticket_migrator`, kết nối **thẳng** RDS, không qua PgBouncer — cần advisory lock của Prisma); timeout 15 phút; log vào CloudWatch |

### 4.4 Deploy & rollback

| Service | Kiểu | Bake / gate | Rollback |
|---|---|---|---|
| `api`, `web`, `admin`, `checkin` | ECS native blue/green, chuyển 100% sau test listener pass | 10 phút; alarm gate: 5xx > 1%, p95 > 2× baseline, `oversell_detected` | Tự động khi alarm; thủ công: `gh workflow run rollback.yml -f service=api -f to=<sha>` (chuyển traffic về target group cũ, < 1 phút) |
| `worker` | rolling, `minimumHealthyPercent` 100, circuit breaker + auto-rollback | metric `job_failed_rate` | deploy lại task def trước |
| `pgbouncer` | rolling từng task | | |

Graceful shutdown bắt buộc: api ngừng nhận request khi SIGTERM, hoàn tất request đang chạy (≤ 25s); worker ngừng lấy job mới, chờ job đang chạy (≤ 110s), job dở dang phải idempotent khi chạy lại.

### 4.5 Deploy freeze quanh on-sale

- Nguồn sự thật: lịch mở bán trong catalog (`01`). Endpoint nội bộ `GET /v1/admin/ops/deploy-freeze` (token CI riêng, quyền `ops:read`) trả các cửa sổ `[sale_start - 24h, sale_start + 6h]` của suất bật phòng chờ hoặc sức chứa ≥ 5.000.
- Job `check-freeze` trong `deploy.yml` (prod) và workflow Terraform prod fail nếu đang trong cửa sổ.
- Override: label `freeze-override` + 2 approver (1 là on-call lead) + ghi lý do vào PR; chỉ cho hotfix sửa sự cố đang diễn ra.
- Trong freeze cũng cấm: đổi tham số RDS/Redis, đổi WAF rule (trừ thêm block IP khẩn cấp), xoay secret thủ công.

---

## 5. Hoạch định năng lực (capacity planning)

### 5.1 Mô hình tải đỉnh (master §1: 50.000 đồng thời, ~3.000 đơn/phút = **50 đơn/s**)

| Giả định | Giá trị |
|---|---|
| Tỉ lệ người được vào checkout → thanh toán thành công | 70% |
| Admission rate phòng chờ (cấu hình `06`, van 1) | **≈ 70 người/s** (4.200/phút) |
| Thời gian trung bình trong checkout | ~4 phút → ~17.000 người đang checkout đồng thời |
| Người trong phòng chờ | ~33.000 (thiết kế cho 200.000), poll `/wr/v1/status` mỗi 3 s **qua CDN** (`06` §7.1) |
| Vé/đơn trung bình | 2,5 → **125 vé phát/s** |
| Số lần thử giữ chỗ/người được vào | 1,5 (xung đột ghế → thử lại) |

### 5.2 Ngân sách request theo trang

| Trang / hành động | Request | Phục vụ bởi | Origin RPS đỉnh |
|---|---|---|---|
| Trang chủ / danh sách sự kiện | HTML + ~25 asset + 1 API catalog | CloudFront (HTML ISR, asset immutable, API micro-cache 5s) | ~0 (cache hit) |
| Chi tiết sự kiện | HTML + asset + 1 availability | CloudFront; availability micro-cache 2s | < 50 |
| Phòng chờ: join | 1 POST (Turnstile) | queue-http → redis-core (+ batch PG 1 s) | burst ~ 5.000/s trong 10s đầu (giới hạn theo tài khoản, Turnstile; WAF chỉ challenge theo IP) |
| Phòng chờ: poll | 1 GET / 3 s / người | **CloudFront** (Origin Shield) → queue-http | CDN ~11.000–67.000 req/s; origin **< 50** |
| Sơ đồ ghế | JSON hình học tĩnh (S3, version) + trạng thái ghế (delta) | hình học: CDN; trạng thái: api, micro-cache 1s mỗi show-section | ~200 (sau cache) |
| Giữ chỗ | 1 POST | api → PG (đường nóng `01`) | **~105**, burst 300 |
| Tạo đơn + khởi tạo thanh toán | 1–2 POST | api → PG | ~70 |
| Return URL + trang kết quả | 1 GET + poll trạng thái đơn mỗi 2s tối đa 30s | api → PG (đọc theo PK) | ~150 |
| IPN | 1 POST / giao dịch | api → PG | ~50 steady, burst **500** |
| "Vé của tôi" | 1 GET | api → PG | ~100 |

**Mục tiêu CDN offload ≥ 90% request và ≥ 97% byte** trong khung on-sale. Tổng origin đỉnh ≈ **5.000 RPS** (burst join ~8.000) → api 40 task × ~200 RPS/task (ngưỡng an toàn của NestJS 1 vCPU cho handler I/O-bound) đủ với dư địa ~60%.

### 5.3 Ước tính backend

| Tài nguyên | Ước tính đỉnh | Năng lực dự kiến | Ghi chú |
|---|---|---|---|
| PG write transactions | ~1.000 tx/s (hold 105, order 70, payment attempt 60, paid 50, ticket insert 125, outbox insert+relay ~400, idempotency ~200) | r7g.2xlarge thoải mái > 5.000 tx/s ngắn | Xác nhận bằng load test; CPU mục tiêu < 60% |
| PG read | ~2.000 qps (theo PK/index) | | catalog chủ yếu từ cache |
| **Một dòng `ticket_type` GA nóng** | ~105 hold + 50 chuyển sold + giải phóng hết hạn ≈ **180 UPDATE/s cùng dòng** | Row lock giữ ≤ 2–3ms nếu transaction ngắn → trần ~300–500/s | Yêu cầu tới `01`: transaction giữ chỗ chỉ gồm UPDATE + INSERT hold, không gọi mạng bên trong; admission rate là van điều chỉnh. Nếu vượt trần → xem §10 (chia bucket) |
| Ghế liền kề | xung đột cao ở hàng đầu; UPDATE `status='available'` thất bại nhanh, không chờ | | `01` nên khoá ghế theo thứ tự `id` để tránh deadlock |
| Kết nối PG | client→PgBouncer: api 40 × pool 15 = 600, worker 20 × 10 = 200; PgBouncer→PG: 120 (≈ 15 × vCPU) | `max_client_conn` 4.000; RDS `max_connections` 1.000 | Prisma `connection_limit=15`, `pgbouncer=true` không cần với ≥1.21 nếu bật prepared statements — xác nhận trong integration test |
| redis-core | join (đỉnh 5.000/s × ~6 op) + redeem/van 2 + controller + BullMQ (~500 job/s × ~15 op) ≈ **~40k op/s đỉnh ngắn, ~10k ổn định** | r7g.xlarge > 150k op/s | |
| redis-cache | rate limit 2 op × 5.000 rps + cache read ≈ **~20–30k op/s** | | |
| BullMQ | phát vé 125/s, email 50/s, hold-expiry timers ~105/s, outbox relay | worker 8–20 task | concurrency mỗi worker cấu hình theo queue |
| SES | ~50–60 email/s đỉnh | quota ≥ 100/s (§3.6) | |
| SMS OTP | tuỳ tỉ lệ đăng nhập mới; giới hạn nhà cung cấp — hỏi trước | | |

### 5.4 Kế hoạch load test (k6)

- **Môi trường** `perf`: Terraform workspace riêng, cùng kích thước prod on-sale, seed `load`, `mock-pay` chế độ burst, Turnstile test keys, WAF có IP set cho load generator (chỉ ở `perf`).
- **Generator**: k6 OSS chạy trên ECS Fargate cùng region, 10–12 task × ~5.000 VU (`--execution-segment`); xuất metric qua Prometheus remote-write về AMP; dashboard Grafana chung với metric hệ thống.
- **Lịch**: P1 trước go-live (quy mô 5.000 vé); P2 bắt buộc trước concert lớn đầu tiên; sau đó trước mỗi đợt mở bán > 10.000 vé hoặc khi đổi đường nóng.

| Scenario | Mô tả | Tải |
|---|---|---|
| `browse` | Bão xem trang chủ/chi tiết, qua CloudFront | ramp 0 → 50.000 VU trong 2 phút, giữ 10 phút |
| `queue` | Xem các kịch bản `wr-*` ở `06-waiting-room.md` §12.2 | theo `06` §12.2 (FIFO lệch ≤ ~10 s lượng người trong nhóm đã gọi) |
| `hold-ga` | Toàn bộ người được admit tranh một `ticket_type` GA capacity 30.000, qty 1–4 | admission 70/s → nâng dần tới 150/s để tìm trần |
| `hold-seat` | Tranh ghế liền kề: 80% chọn 2–4 ghế trong 500 ghế hàng đầu; thử lại khi `SEAT_UNAVAILABLE` | như trên |
| `checkout-e2e` | hold → order → redirect mock → IPN → poll kết quả → "Vé của tôi" | 50 đơn/s trong 20 phút |
| `ipn-burst` | Mock bắn 500 IPN/s trong 60s, 10% trùng, 5% đến trước return, 2% sau khi hold hết hạn | đường IPN + late payment (`02`) |
| `soak` | 30% tải đỉnh trong 2 giờ | rò rỉ bộ nhớ, kết nối, hàng đợi |
| `failover` | Trong lúc `checkout-e2e`: reboot RDS with failover; failover redis-core; kill 30% task api | khả năng phục hồi |

**Tiêu chí đạt (tất cả phải đúng):**

| Chỉ số | Ngưỡng |
|---|---|
| **Oversell** | **0** — kiểm bằng SQL bất biến sau test: `held_count + sold_count <= capacity` mọi `ticket_type`; không `show_seat` nào gắn > 1 vé hợp lệ; số vé phát = số `order_item` của đơn PAID/FULFILLED; `held_count` = tổng qty hold còn hiệu lực |
| Tiền ↔ vé | Mọi giao dịch mock thành công có đơn PAID hoặc hoàn tiền được ghi (late payment); 0 đơn PAID thiếu vé sau 2 phút |
| p95 / p99 latency | giữ chỗ ≤ 300ms / 800ms; tạo đơn ≤ 400ms / 1s; poll phòng chờ ≤ 100ms / 250ms; IPN ≤ 300ms / 1s; trang qua CDN TTFB ≤ 200ms |
| Lỗi | 5xx < 0,1%; lỗi nghiệp vụ (`SOLD_OUT`, `SEAT_UNAVAILABLE`) không tính lỗi |
| Tài nguyên | PG CPU < 60%, PgBouncer `cl_waiting` p95 < 50ms, Redis CPU < 50%, không có task api OOM |
| Hàng đợi | Phát vé: 99% trong 60s sau PAID; hold-expiry backlog < 30s |
| Failover | Gián đoạn ≤ 2 phút, không oversell, không mất đơn PAID |

---

## 6. Bảo mật

### 6.1 Chuẩn nền
- **OWASP ASVS 4.0.3 Level 2** cho api, web, admin, checkin. Checklist ASVS theo dõi trong `docs/security/asvs-l2.md` (tạo ở P0), review mỗi giai đoạn.
- Threat model (STRIDE) cho 4 luồng: mua vé, IPN, soát vé offline, admin hoàn tiền — làm ở P1, cập nhật P2.

### 6.2 Xác thực & phân quyền (chi tiết luồng ở `04`)

| Đối tượng | Cơ chế (theo master §6, D11) | Bổ sung NFR |
|---|---|---|
| Người mua | OTP email/SĐT, Google; JWT 15 phút + refresh cookie `HttpOnly; Secure; SameSite=Lax`, rotation + phát hiện tái dùng refresh | OTP 6 số, TTL 5 phút, tối đa 5 lần sai → khoá 15 phút; so sánh constant-time |
| Nhân viên admin | Bắt buộc TOTP; khuyến nghị WebAuthn/passkey | Session 8h, idle 30 phút; step-up (nhập lại TOTP) cho: hoàn tiền, export dữ liệu cá nhân, đổi giá/sức chứa khi đã mở bán, sửa role, sửa feature flag |
| Thiết bị soát vé | Đăng ký thiết bị bởi admin, token thiết bị gắn sự kiện + hết hạn (`03`) | Thu hồi từ xa |
| CI / máy-máy | GitHub OIDC, IAM role | không key dài hạn |

Phân quyền: RBAC ở `/v1/admin/*` bằng guard NestJS khai báo permission theo route (deny by default; test tự động đảm bảo mọi route admin có decorator permission). Người mua chỉ truy cập tài nguyên của mình — kiểm tra ownership ở tầng service (chống IDOR), có test integration cho từng endpoint `/v1/me/*`.

### 6.3 Kiểm tra đầu vào & đầu ra
- Mọi request body/query/params validate bằng zod schema từ `packages/contracts` (whitelist, strip field lạ); giới hạn độ dài chuỗi, mảng (`seat_ids` ≤ 10 theo master §9.3).
- SQL thuần (`$queryRaw`) chỉ dùng tagged template có tham số; cấm `$queryRawUnsafe` (lint rule).
- Upload ảnh (admin): kiểm MIME bằng magic bytes, ≤ 10 MB, xử lý lại bằng `sharp` (bỏ EXIF), lưu S3 với tên ngẫu nhiên.
- Header bảo mật (web/admin/checkin): CSP nghiêm ngặt có nonce, `frame-ancestors 'none'`, HSTS preload, `Referrer-Policy: strict-origin-when-cross-origin`, `Permissions-Policy` (camera chỉ cho checkin). CORS api chỉ cho origin đã biết.

### 6.4 Rate limiting (tầng ứng dụng, `redis-cache`, sliding window; trả `429` + `Retry-After`)

| Hành động | Theo IP | Theo tài khoản | Theo thiết bị (`device_id`) |
|---|---|---|---|
| Gửi OTP | 20/giờ | 5/giờ/đích (email/SĐT) | 10/giờ |
| Xác thực OTP | 30/giờ | 5 sai → khoá 15 phút | — |
| Join phòng chờ | WAF 300/5 phút, **challenge** (không block, vì CGNAT) | **5/phút; 1 bản ghi/tài khoản/session** (hàng chung) | luật `DEVICE_FANOUT` gắn cờ (`06` §8.2) |
| Giữ chỗ | 120/5 phút | 10/phút, 1 hold hiệu lực/suất | 10/phút |
| Tạo đơn/thanh toán | — | 5/phút | 5/phút |
| API public | 600/phút | — | — |
| Admin login | 20/giờ | 5 sai → khoá 30 phút + cảnh báo | — |

`device_id`: cookie first-party ký HMAC, tạo ở lần truy cập đầu; không dùng fingerprinting của bên thứ ba (giảm rủi ro dữ liệu cá nhân). Giới hạn theo IP rộng vì CGNAT (§3.6).

### 6.5 Chống bot / phe vé
| Biện pháp | Áp dụng |
|---|---|
| Cloudflare Turnstile | join phòng chờ, gửi OTP, giữ chỗ (token server-verify, một lần dùng; checkout: 07 §8.1) |
| Giới hạn mua | theo đơn (≤ 10), theo tài khoản/suất, theo SĐT/suất — cấu hình ở `01`/`02`; NFR: kiểm ở server trong cùng transaction tạo hold |
| Xác minh SĐT | bắt buộc trước khi join phòng chờ với suất gắn cờ "high demand"; một SĐT ↔ một tài khoản; chặn đầu số ảo/OTP-farm theo danh sách |
| Velocity rules (worker, gần realtime) | > N tài khoản cùng `device_id`/IP/24h; nhiều đơn cùng thông tin thanh toán do cổng trả (mã ngân hàng + 4 số cuối nếu có); email dùng một lần (danh sách domain) → gắn cờ, chặn mua hoặc yêu cầu xác minh thêm, **không** tự huỷ đơn đã trả tiền (admin review) |
| Admission token | gắn `account_id`, ký EdDSA, TTL 15 phút, dùng nhiều lần trong hạn nhưng giới hạn bởi van 2 (`holdBudget`, `holdRate`) — `06` §5.2, §7.9 |
| Bot Control WAF | §3.6 |

### 6.6 Webhook / IPN
- Verify chữ ký mỗi provider (VNPay HMAC-SHA512 trên tham số đã sắp xếp; MoMo HMAC-SHA256 theo thứ tự trường quy định) — so sánh constant-time; từ chối nếu thiếu/sai, log + metric `ipn_signature_invalid_total` (alert khi > 0 liên tục).
- Kiểm `amount`, `order ref`, `merchant code` khớp với `payment_attempt`; idempotent theo mã giao dịch provider (chi tiết `02`).
- Lớp mạng: WAF allowlist IP provider (§3.6). Không tin return URL — chỉ IPN hoặc truy vấn chủ động mới chuyển đơn sang PAID (`02`).

### 6.7 Secrets & khoá
§2.3. Bổ sung: khoá QR chỉ tồn tại trong bộ nhớ worker; heap dump/core dump tắt trên container; mọi `kms:Decrypt` với `alias/dticket-qr` → CloudTrail → alert nếu principal khác worker role.

### 6.8 Ghi log kiểm toán (audit)
- Bảng `audit_log` append-only (`dticket_app` chỉ có INSERT/SELECT): `id, at, actor_type(staff|customer|system|device), actor_id, action, resource_type, resource_id, ip, user_agent, before jsonb, after jsonb, reason, correlation_id`.
- Bắt buộc ghi: đăng nhập admin (thành công/thất bại), mọi thay đổi sự kiện/giá/sức chứa, hoàn tiền, thay đổi role/flag, export dữ liệu, xem chi tiết PII khách (danh sách đơn có SĐT đầy đủ), override soát vé thủ công.
- Worker xuất hằng giờ sang S3 `audit` (Object Lock, 2 năm). Admin có màn hình tra cứu (quyền `audit:read`).

### 6.9 Chuỗi cung ứng & kiểm thử bảo mật
- Renovate + `osv-scanner` + Trivy; ghim lockfile; `pnpm` `onlyBuiltDependencies` whitelist (chặn postinstall lạ).
- Image: base distroless/slim, chạy non-root, read-only root FS, ký cosign, SBOM lưu ECR.
- ZAP baseline nightly vào staging.
- **Pentest bên thứ ba** (web + api + admin + checkin PWA + logic mua vé/race condition) **trước đợt mở bán lớn đầu tiên (P2)**; retest lỗi High/Critical trước ngày mở bán. Pentest lặp lại hằng năm và khi thay đổi lớn.

### 6.10 PCI DSS — phạm vi SAQ A (master §8)
- Không form thẻ trên domain của mình; chỉ redirect sang trang của VNPay/MoMo (không iframe nhúng → không cần bảo vệ trang thanh toán nhúng).
- Điều kiện duy trì SAQ A (PCI DSS v4.0.1): xác nhận trang khởi tạo redirect không bị chèn script — CSP nghiêm ngặt + SRI cho script bên thứ ba trên trang checkout, theo dõi thay đổi script (CSP report-uri → Sentry); TLS 1.2+; quản lý nhà cung cấp (lưu AOC của cổng thanh toán); quy trình ứng cứu sự cố.
- Hằng năm tự điền SAQ A; không lưu PAN/CVV dưới mọi hình thức (kể cả log — rule redact cho chuỗi dạng số thẻ).

### 6.11 Bảo vệ dữ liệu cá nhân (NĐ 13/2023, Luật BVDLCN hiệu lực 01/01/2026) — **cần tư vấn pháp lý xác nhận các mốc thời hạn**

**Data inventory**

| Nhóm dữ liệu | Trường | Nguồn | Mục đích | Cơ sở xử lý | Lưu tại | Thời hạn lưu |
|---|---|---|---|---|---|---|
| Tài khoản người mua | email, SĐT, họ tên, Google sub | khách | đăng nhập, gửi vé, CSKH | đồng ý + thực hiện hợp đồng | PG | đến khi xoá TK; TK không hoạt động 3 năm → ẩn danh |
| Đơn hàng & thanh toán | đơn, item, số tiền, mã giao dịch, mã ngân hàng, 4 số cuối (nếu provider trả) | hệ thống/cổng | thực hiện hợp đồng, kế toán | nghĩa vụ pháp lý | PG | **10 năm** (chứng từ kế toán) — sau khi xoá TK thì tách khỏi danh tính (giữ tên/email trên chứng từ chỉ nếu luật kế toán/hoá đơn yêu cầu) |
| Vé & soát vé | ticket, scan time, cổng, thiết bị | hệ thống | kiểm soát ra vào | hợp đồng | PG, IndexedDB thiết bị | 2 năm (thiết bị: xoá sau sự kiện + 7 ngày, `03`) |
| Chống gian lận | IP, `device_id`, user agent, cờ velocity | hệ thống | an ninh | lợi ích chính đáng/nghĩa vụ an ninh mạng | PG, redis | 12 tháng |
| Marketing | đồng ý nhận tin, lịch sử mở email | khách | tiếp thị | **đồng ý riêng, không mặc định** | PG | đến khi rút đồng ý |
| Nhân viên | email, tên, TOTP secret (mã hoá), audit | nội bộ | vận hành | hợp đồng lao động | PG | nghỉ việc + 2 năm |
| Log ứng dụng/trace | trace id, user id (pseudonym), IP rút gọn | hệ thống | vận hành | lợi ích chính đáng | CloudWatch, Sentry | 30 ngày (log), 14 ngày (trace), 90 ngày (Sentry) |
| Audit log | §6.8 | | | nghĩa vụ | PG + S3 WORM | 2 năm |

Không thu thập dữ liệu nhạy cảm ở MVP. Vé định danh P3 (nếu cần CCCD) phải đánh giá lại vì có thể thuộc nhóm nhạy cảm/tăng nghĩa vụ.

**Yêu cầu hệ thống**
| Yêu cầu | Thiết kế |
|---|---|
| Đồng ý | Checkbox tách bạch (điều khoản / xử lý dữ liệu / marketing), không tick sẵn; lưu `consent_record(customer_id, purpose, version, granted_at, withdrawn_at, ip)`; đổi chính sách → hỏi lại |
| Thông báo | Trang chính sách quyền riêng tư (VI/EN), có version |
| Quyền chủ thể | "Tài khoản của tôi": xem, tải dữ liệu (JSON), sửa, rút đồng ý, yêu cầu xoá; admin có hàng đợi xử lý yêu cầu, SLA hiển thị |
| Xoá / ẩn danh | Job `pdp-anonymize` (worker, chạy hằng đêm + theo yêu cầu): thay PII bằng giá trị ẩn danh (`deleted+<hash>@invalid`, SĐT null), giữ khoá ngoại và dữ liệu tài chính; xoá khỏi redis/S3 export; ghi `audit_log`. Vé còn hiệu lực cho sự kiện tương lai → cảnh báo khách trước khi xoá. Thời hạn xử lý yêu cầu xoá theo luật (NĐ 13 quy định 72 giờ — xác nhận lại theo Luật mới) |
| Backup | Dữ liệu đã xoá tồn tại trong backup đến hết vòng đời backup (35 ngày); khi restore phải chạy lại `pdp-anonymize` trên danh sách yêu cầu xoá đã lưu |
| Chuyển dữ liệu ra nước ngoài | Danh sách bên xử lý ngoài VN: AWS (SG), Sentry, Cloudflare Turnstile, Google (OAuth), SES — đưa vào hồ sơ đánh giá tác động (§3.8) |
| DPIA | Hồ sơ đánh giá tác động xử lý dữ liệu cá nhân lập trước go-live P1, lưu sẵn để cơ quan kiểm tra |
| Vi phạm dữ liệu | Thông báo **Bộ Công an (A05) trong 72 giờ** kể từ khi phát hiện; runbook `ops/runbooks/data-breach.md`: khoanh vùng → đánh giá phạm vi (truy vấn audit/CloudTrail) → thông báo cơ quan theo mẫu → thông báo chủ thể nếu cần → postmortem |
| Người phụ trách | Chỉ định bộ phận/nhân sự bảo vệ dữ liệu cá nhân (yêu cầu tổ chức, không phải hệ thống) |

---

## 7. Quan sát hệ thống (observability)

### 7.1 Kiến trúc
- `@dticket/platform/otel` khởi tạo OTel Node SDK (auto-instrument HTTP, NestJS, Prisma, ioredis, BullMQ — propagate context qua job data) cho api/worker và Next.js server (`instrumentation.ts`).
- Mỗi ECS task có sidecar **ADOT collector** → traces: X-Ray; metrics: Amazon Managed Prometheus; logs: stdout JSON → CloudWatch Logs (awslogs driver). Dashboard: Amazon Managed Grafana. Alert: Grafana alerting → PagerDuty/Opsgenie (on-call) + Slack/Zalo nhóm vận hành.
- Sampling trace: 10% mặc định, 100% cho request lỗi và đường mua (hold/order/payment/IPN) qua tail sampling ở collector; on-sale: 5% cho poll phòng chờ.
- **Sentry**: web/admin/checkin (browser + Next server) và api/worker; release = git SHA, source map upload trong CI (không public); `sendDefaultPii: false`, scrub email/SĐT; session replay **tắt** trên trang có PII. Sentry là xử lý ngoài VN → §6.11.

### 7.2 Log có cấu trúc (pino JSON)

Trường bắt buộc: `ts, level, service, env, version, trace_id, span_id, correlation_id, msg`. Trường ngữ cảnh khi có: `customer_id, staff_id, device_id, event_id, show_id, ticket_type_id, hold_id, order_id, payment_attempt_id, provider, provider_txn_id, idempotency_key, job_name, job_id`.
- `correlation_id`: **luôn do server sinh** cho mỗi request (request id của chi, `auditlog.RequestID`; GO-API-131). Header `X-Request-Id` client gửi không bao giờ thành request id (nó là khoá truy vết, client không được chọn): giá trị hợp lệ (≤ 64 ký tự) chỉ được giữ ở `attrs.client_request_id` của bản ghi audit `http`, không đánh index. Id này có trong log request của dịch vụ và trong bản ghi audit; hiện **không** trả lại trong response, chưa truyền vào job hay outbox.
- Redact: `email`, `phone`, `authorization`, `cookie`, `otp`, chữ ký/secret provider, chuỗi giống số thẻ. Không log body request mặc định.
- Mức: `info` cho chuyển trạng thái đơn/vé (một dòng/chuyển), `warn` cho lỗi nghiệp vụ bất thường, `error` cho lỗi hệ thống.

### 7.3 Metric nghiệp vụ (Prometheus naming)

| Metric | Loại | Nhãn |
|---|---|---|
| `inventory_capacity`, `inventory_sold`, `inventory_held` | gauge | `show_id`, `ticket_type_id` |
| `oversell_detected` | gauge (0/1) | `show_id`, `ticket_type_id` |
| `hold_attempts_total` | counter | `result=ok|sold_out|seat_taken|limit|error` |
| `hold_expiry_backlog_seconds` | gauge | (tuổi hold hết hạn lâu nhất chưa giải phóng) |
| `orders_total` | counter | `status` |
| `payment_attempts_total` | counter | `provider`, `result` |
| `payment_success_ratio` | recording rule 5 phút | `provider` |
| `ipn_received_total`, `ipn_signature_invalid_total` | counter | `provider` |
| `ipn_lag_seconds` | histogram | thời gian từ tạo attempt → IPN |
| `pending_payment_unresolved` | gauge | đơn PENDING_PAYMENT quá hạn chưa đối soát |
| `late_payment_total` | counter | `outcome=reclaimed|refunded` |
| `ticket_issue_latency_seconds` | histogram | PAID → ticket phát |
| `email_send_total`, `email_bounce_total` | counter | `template` |
| `queue_waiting_users`, `queue_admitted_total` | gauge/counter | `show_id` |
| `queue_admission_lag_seconds` | gauge | thực tế so với nhịp admission cấu hình |
| `bullmq_waiting_jobs`, `bullmq_failed_total`, `bullmq_oldest_job_age_seconds` | gauge/counter | `queue` |
| `outbox_unpublished`, `outbox_oldest_age_seconds` | gauge | |
| `checkin_scans_total` | counter | `result=ok|duplicate|invalid_sig|wrong_event`, `gate` |
| `checkin_device_last_sync_seconds` | gauge | `device_id` |
| `ratelimit_blocked_total`, `turnstile_failed_total` | counter | `action` |

### 7.4 Bất biến & alert

**Oversell detector** (defence in depth, ngoài cơ chế D4): job worker mỗi 30 giây (và sau mỗi giao dịch PAID theo lô) chạy truy vấn bất biến ở §5.4 trên primary; nếu vi phạm → `oversell_detected=1` → **page ngay** (P1). Đề xuất thêm ràng buộc DB (§10).

| Alert | Điều kiện | Mức |
|---|---|---|
| Oversell | `oversell_detected == 1` hoặc vi phạm "1 ghế > 1 vé hợp lệ" | **P1 page ngay** |
| Payment success rate giảm | `payment_success_ratio` < 70% trong 5 phút, hoặc giảm > 20 điểm so với 1h trước (theo provider) | P1 |
| IPN lag | p95 `ipn_lag_seconds` > 120s trong 5 phút, hoặc 0 IPN trong 3 phút khi có > 20 attempt | P1 |
| Chữ ký IPN sai | `ipn_signature_invalid_total` > 10/5 phút | P2 (có thể tấn công) |
| Đơn PAID chưa có vé | `ticket_issue_latency` p99 > 120s hoặc có đơn PAID > 5 phút chưa FULFILLED | P1 |
| Hold expiry backlog | `hold_expiry_backlog_seconds` > 60s | P1 (ghế bị "kẹt" → mất doanh thu) |
| Admission lag | `queue_admission_lag_seconds` > 15s trong 2 phút | P1 trong on-sale |
| Outbox | `outbox_oldest_age_seconds` > 60s | P2 |
| BullMQ failed | `bullmq_failed_total` tăng > 50/5 phút cho queue bất kỳ | P2 |
| API | 5xx > 1% (5 phút) hoặc p95 giữ chỗ > 500ms | P1 trong on-sale / P2 ngoài |
| DB | CPU > 75% 5 phút; `cl_waiting` PgBouncer > 0 kéo dài 1 phút; replica lag > 30s; storage < 20% | P1/P2 |
| Redis | memory redis-core > 70% (noeviction → ghi lỗi khi đầy); CPU > 70% | P1 |
| Thiết bị soát vé | thiết bị đang mở > 15 phút chưa sync khi có mạng | P3 (thông báo trưởng cổng) |
| Chứng chỉ, quota SES, bounce rate > 4% | | P2/P3 |

Mức: P1 = page 24/7 (trong on-sale: ack ≤ 5 phút); P2 = page giờ hành chính / Slack ngoài giờ; P3 = ticket.

### 7.5 Dashboard
1. **On-sale live** (màn hình lớn ngày mở bán): người chờ, nhịp admission, hold/s theo kết quả, đơn/phút, tỉ lệ thanh toán theo provider, IPN lag, tồn kho còn lại theo hạng, oversell (0), 5xx, p95 các đường nóng, PG CPU/conns, Redis ops.
2. **Payments**: attempt → success funnel, IPN lag, đơn treo, late payment, đối soát.
3. **Platform**: ECS tasks/CPU/mem, ALB, PgBouncer, RDS (Performance Insights link), Redis, BullMQ, outbox.
4. **Check-in** (ngày sự kiện): scan/phút theo cổng, tỉ lệ duplicate/invalid, thiết bị chưa sync.
5. **Security**: WAF block theo rule, rate limit, Turnstile fail, OTP fail, login admin thất bại.

### 7.6 Runbook ngày mở bán (outline — `ops/runbooks/on-sale.md`)

| Mốc | Việc |
|---|---|
| T-14 ngày | Load test `perf` đạt §5.4 với cấu hình sự kiện thật (sức chứa, sơ đồ); xác nhận quota (Fargate, SES, SMS, ALB LCU); báo VNPay/MoMo lịch và lưu lượng dự kiến, lấy hotline kỹ thuật |
| T-7 ngày | Đóng băng tính năng cho sự kiện; review cấu hình phòng chờ/giới hạn mua (`01`); diễn tập runbook (game day) |
| T-48h | Nâng RDS/Redis size; kiểm tra replica; snapshot thủ công |
| T-24h | **Deploy freeze bắt đầu**; xác nhận scheduled scaling; test end-to-end trên prod với sự kiện ẩn + giao dịch thật giá trị nhỏ (hoàn lại) |
| T-2h | War room: Incident Commander, DB/infra, payments liaison, app on-call, CSKH/truyền thông; kiểm dashboard, alert route |
| T-60 phút | Scale tăng chạy; warm cache trang sự kiện (gọi trước qua CloudFront); kiểm `/readyz` mọi task |
| T-15 phút | Mở phòng chờ (pre-queue theo `01`); theo dõi join rate |
| T0 | Bắt đầu admission; IC theo dõi: PG CPU, hold latency, payment ratio — **van điều chỉnh chính là admission rate** |
| T0 → T+3h | Quyết định theo playbook dưới; ghi timeline |
| T+3h / T+48h | Trả scale; hạ size DB (T+48h); báo cáo đối soát; postmortem nếu có sự cố |

Playbook nhanh:
| Triệu chứng | Hành động đầu tiên |
|---|---|
| PG CPU > 75% hoặc hold p95 > 500ms | Giảm admission rate 30%; tắt `reporting.live_dashboard`, `catalog.search.enabled` |
| Oversell alert | Dừng admission sự kiện đó; xác định đơn thừa; **không** tự huỷ — IC quyết định hoàn tiền + liên hệ khách; điều tra |
| Một cổng thanh toán lỗi / tỉ lệ thành công tụt | Tắt flag provider; kéo dài thời gian giữ chỗ cho đơn đang chờ (nếu `02` hỗ trợ); liên hệ hotline |
| IPN lag cao | Bật đối soát chủ động tần suất cao (truy vấn trạng thái giao dịch, `02`) |
| Redis-core failover | Theo dõi phòng chờ phục hồi; outbox/sweeper sẽ tự bù job |
| Email chậm/đầy quota | Tắt `tickets.email_pdf_attachment`; vé vẫn có trong "Vé của tôi" |
| WAF chặn nhầm người thật | Chuyển rule đó sang `count`/`challenge` (được phép trong freeze) |
| API sập hoàn toàn | Bật `site.read_only` + trang tĩnh thông báo từ CloudFront (§8.4); dừng admission |

---

## 8. Độ tin cậy

### 8.1 SLO

| SLO | Mục tiêu | SLI | Cửa sổ |
|---|---|---|---|
| Khả dụng luồng mua (giữ chỗ, tạo đơn, khởi tạo thanh toán, IPN, kết quả đơn) | **99,9%** trong khung on-sale; 99,5% ngoài | request không 5xx / tổng (lỗi nghiệp vụ tính là thành công) + synthetic check mỗi phút | theo đợt on-sale / 30 ngày |
| Latency giữ chỗ | p95 ≤ 300ms | histogram ALB/app | như trên |
| Catalog (qua CDN) | 99,95% | CloudFront 5xx rate | 30 ngày |
| Phát vé | 99% vé phát ≤ 60s sau PAID; 99,9% ≤ 5 phút | `ticket_issue_latency_seconds` | 30 ngày |
| Email vé | 99% gửi ≤ 5 phút sau phát | | 30 ngày |
| **Soát vé** | **100% xác thực được khi offline** (thiết bị đã sync danh sách/khoá trước giờ mở cổng — `03`); quét ≤ 1s | test trước sự kiện + `checkin_scans_total` | mỗi sự kiện |
| Đúng đắn | **0 oversell, 0 đơn PAID không vé** | bất biến §7.4 | tuyệt đối — không có error budget |

Error budget: nếu tháng trước vượt budget luồng mua → ưu tiên việc độ tin cậy trước tính năng mới cho sự kiện lớn kế tiếp.

### 8.2 Backup, PITR

| Thành phần | Cơ chế | Lưu giữ |
|---|---|---|
| RDS | automated backup + PITR (bước 5 phút), **cross-region automated backup replication** sang region DR (ví dụ `ap-southeast-3` — chịu cùng câu hỏi data residency §3.8) | 35 ngày |
| RDS snapshot thủ công | trước mỗi migration có nguy cơ + T-48h on-sale | 90 ngày |
| `pg_dump` logic | hằng tuần → S3 `backups` (mã hoá) — phục vụ di chuyển cloud và khôi phục cấp bảng | 12 tuần |
| S3 | versioning + cross-region replication cho `private`, `audit` | theo lifecycle |
| redis-core | snapshot hằng ngày (dữ liệu tạm thời; không dùng để khôi phục nghiệp vụ) | 3 ngày |
| Terraform state | S3 versioning | vô thời hạn |
| ECR | replication sang region DR | 90 ngày image cũ |

**Diễn tập khôi phục** hằng quý: restore PITR sang instance mới, chạy kiểm tra bất biến + `pdp-anonymize` replay, đo thời gian thực tế.

### 8.3 RPO / RTO & DR

| Kịch bản | RPO | RTO | Cách khôi phục |
|---|---|---|---|
| Mất một task / một AZ | 0 | ≤ 2 phút | Multi-AZ RDS failover tự động, Redis failover, ECS rải 3 AZ |
| Lỗi dữ liệu do bug/migration | ≤ 5 phút (điểm trước sự cố) | ≤ 2 giờ | PITR sang instance mới → so sánh → chuyển hoặc vá dữ liệu có chọn lọc |
| Mất region | ≤ 15 phút | ≤ 8 giờ | Pilot light: Terraform apply `prod-dr` ở region DR, restore từ backup replicated, image ECR replicated, đổi DNS. Không cam kết chạy on-sale trong lúc DR |
| Mất cổng thanh toán | — | tức thì (chuyển provider khác) | flag provider |
| Mất mạng tại venue | — | 0 | PWA offline (`03`) |

### 8.4 Chế độ suy giảm (degradation modes)

| Mức | Kích hoạt | Hành vi |
|---|---|---|
| D0 bình thường | | |
| D1 tải cao | PG CPU > 70% hoặc p95 vượt SLO | Giảm admission rate tự động (phòng chờ đọc metric, theo `01`) hoặc thủ công; tăng micro-cache public lên 10s; tắt search, dashboard realtime, gợi ý sự kiện |
| D2 tiết kiệm | email/SMS/PDF quá tải | Email không đính kèm PDF; SMS chỉ cho OTP; job không khẩn (báo cáo, export) tạm dừng (BullMQ pause theo queue) |
| D3 chỉ đọc | API ghi lỗi diện rộng / DB primary mất | `site.read_only`: web hiển thị catalog từ CDN (ISR stale-while-revalidate, `stale-if-error` 24h ở CloudFront), ẩn nút mua, banner; IPN vẫn nhận và ghi (nếu DB nhận ghi) hoặc trả lỗi để provider retry (provider có cơ chế gửi lại — xác nhận với `02`) |
| D4 API chết hoàn toàn | origin không phản hồi | CloudFront custom error page tĩnh (S3) cho mọi route động; catalog HTML vẫn phục vụ từ cache (`stale-if-error`); check-in tiếp tục offline |

---

## 9. Chiến lược kiểm thử toàn hệ thống

### 9.1 Kim tự tháp

| Tầng | Công cụ | Phạm vi | Nơi | Khi chạy | Mục tiêu |
|---|---|---|---|---|---|
| Unit | Vitest (+ `fast-check` property-based) | `packages/domain` (giá, giảm giá, phí, ký/verify QR, máy trạng thái), utils, React component (`@testing-library/react`) | `*.spec.ts` cạnh file | mọi PR | domain ≥ 90% lines; < 1 phút |
| Integration | Vitest + **Testcontainers** (PG 16, Redis 7, PgBouncer) | đường nóng SQL (`01`), repo Prisma, outbox, BullMQ processor, idempotency, RBAC guard, ownership `/v1/me/*` | `*.int.spec.ts` | mọi PR | mỗi endpoint có ít nhất 1 test happy + 1 authz |
| Concurrency | Vitest + Testcontainers | 500 hold song song vào GA capacity 100 → **đúng** 100 thành công; 200 request tranh 10 ghế liền kề → không ghế nào 2 hold; IPN trùng 20 lần song song → 1 chuyển PAID; hold hết hạn đồng thời với IPN đến | `*.race.spec.ts` | mọi PR chạm `inventory`/`orders`/`payments` | bắt buộc |
| Contract (payment) | Vitest | Vector chữ ký chuẩn (input → chữ ký mong đợi) cho VNPay/MoMo; fixtures IPN/return/query thật đã ẩn danh; **cùng bộ test chạy với `mock-pay` (mọi PR) và sandbox thật (nightly)** để mock không lệch | `packages/...` theo `02` | PR + nightly | sandbox fail → alert P3 |
| Contract (API) | `oasdiff` + test sinh từ zod schema | FE client ↔ BE | CI | mọi PR | không breaking ngoài ý muốn |
| Migration | CI job §4.1 | áp từ đầu; áp lên bản sao schema staging; squawk | | mọi PR chạm `packages/db` | |
| E2E | Playwright | mua GA; mua ghế; thanh toán thất bại → thử lại; IPN trễ/late payment; hết giờ giữ chỗ; "Vé của tôi"; admin tạo sự kiện → publish; soát vé offline (`context.setOffline(true)`) + quét trùng; i18n VI/EN; viewport mobile | `e2e/` | smoke mỗi PR, full nightly + trước deploy prod | flake rate < 2% (quarantine tự động) |
| Accessibility | `@axe-core/playwright` | trang mua chính | E2E | nightly | 0 lỗi critical |
| Load | k6 | §5.4 | `tools/loadtest` | trước on-sale lớn | §5.4 |
| Security | ZAP, pentest | §6.9 | | nightly / P2 | |
| Chaos/failover | k6 + AWS FIS | §5.4 `failover` | `perf` | trước P2, mỗi quý | |

Nguyên tắc: không mock Postgres cho logic tồn kho/đơn; mock chỉ ở biên ngoài (cổng thanh toán, SMS, email → Mailpit, Turnstile test key).

### 9.2 Dữ liệu test & seed

| Profile (`SEED_PROFILE`) | Nội dung | Dùng cho |
|---|---|---|
| `minimal` | 1 staff admin (TOTP secret cố định cho test), 1 venue nhỏ, 1 sự kiện GA | integration, CI |
| `demo` | 5 sự kiện (GA, có ghế 2.000 ghế, nhiều suất, mã giảm giá), khách mẫu, đơn ở mọi trạng thái | local, staging, E2E |
| `load` | venue 20.000 ghế + GA 30.000; 200.000 khách tổng hợp đã xác minh SĐT; token đăng nhập phát trước cho k6 | `perf` |

- Factory trong `packages/db/test/factories` (builder có giá trị mặc định hợp lệ), dùng chung cho integration và seed.
- Seed **idempotent** (upsert theo khoá tự nhiên), deterministic (seed ngẫu nhiên cố định).
- Dữ liệu cá nhân trong seed là giả (`faker` locale `vi`); số điện thoại dải test. **Không bao giờ** copy dữ liệu prod xuống môi trường thấp hơn; nếu cần dữ liệu thật để debug → dump đã chạy `pdp-anonymize`, phê duyệt và audit.
- Mỗi test integration chạy trong schema/DB riêng (template database clone) để chạy song song.

---

## 10. Đề xuất thay đổi spec nền

| # | Đề xuất | Mục trong master | Lý do |
|---|---|---|---|
| C1 | Thêm `packages/platform` (env zod, logger, OTel, feature-flag client, Redis/BullMQ factory) và thư mục `tools/` (`mock-payment-provider`, `loadtest`), `ops/runbooks` vào cây monorepo | §3 "Ứng dụng trong monorepo" | `packages/config` hiện chỉ là cấu hình lint/tsconfig; code runtime dùng chung cần chỗ riêng |
| C2 | Ghi rõ **PgBouncer** (transaction mode) trong sơ đồ kiến trúc, giữa api/worker và Postgres | §3, D10 | Giới hạn kết nối khi api scale 40+ task; di động sang cloud VN |
| C3 | D3/D9: Redis triển khai thành **hai instance logic** (`redis-core` noeviction cho BullMQ + phòng chờ; `redis-cache` LRU), cluster mode tắt; cân nhắc engine **Valkey** (tương thích, rẻ hơn ~20% trên ElastiCache) — cần xác nhận BullMQ hỗ trợ Valkey bản dùng | D3, D9, D10 | BullMQ bắt buộc `noeviction`; cache cần eviction |
| C4 | D7: ghi rõ khoá ký QR được giữ trong Secrets Manager mã hoá bởi KMS và ký in-memory ở worker, **không** gọi KMS Sign cho từng vé | D7 | Quota KMS asymmetric không đủ cho ~125 vé/s; di động |
| C5 | Thêm ràng buộc DB phòng thủ chiều sâu: `CHECK (held_count >= 0 AND sold_count >= 0 AND held_count + sold_count <= capacity)` trên `ticket_type`; unique partial index một vé hợp lệ cho mỗi `show_seat` mỗi suất (nếu `01`/`03` chưa có) | §5 | Biến oversell từ "phát hiện" thành "không thể xảy ra" ngay cả khi có bug ngoài đường UPDATE chuẩn |
| C6 | `checkin` (PWA) build dạng **static export** phục vụ từ S3 + CloudFront thay vì ECS service, nếu `04`/`03` không cần SSR | §3 | Offline-first, rẻ hơn, ít thành phần chết hơn trong ngày sự kiện |
| C7 | Thêm vào §9 giả định: quota SES ≥ 100 email/s, quota nhà cung cấp SMS cho đỉnh OTP, và hotline kỹ thuật VNPay/MoMo cho ngày mở bán — cần xác nhận ở P0 cùng thủ tục merchant | §8, §9 | Là điểm nghẽn ngoài tầm kiểm soát của hệ thống |
| C8 | §8: liệt kê các bên xử lý ngoài VN ngoài AWS (Sentry, Cloudflare Turnstile, Google OAuth) vào phạm vi đánh giá chuyển dữ liệu ra nước ngoài | §8 | Không chỉ hạ tầng chính mới là chuyển dữ liệu xuyên biên giới |
| C9 | §7 P0: thêm "tách AWS account theo môi trường + GitHub OIDC" và "load test `perf` dùng mock payment" (sandbox cổng không cho phép tải) | §7 | Chi phí cao nếu làm muộn |
| C10 | Nếu load test cho thấy một `ticket_type` GA nóng vượt trần ~300–500 UPDATE/s cùng dòng: cho phép `01` chia sức chứa thành N bucket con (vẫn là UPDATE có điều kiện trên Postgres, đúng D4) | D4, §5 | Phương án dự phòng, không đổi nguyên tắc |
