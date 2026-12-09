# dticket: tài liệu hệ thống

Bộ tài liệu này dùng để ai mở lại repo (người hay agent) nắm được toàn cảnh mà không phải đọc lại lịch sử chat. Tài liệu viết theo code ở commit `6345bdf` (nhánh `main`, 01/12/2026), rà lại theo `e7cad24` (nhánh `feat/scalable-deploy`, 06/12/2026, GO-API-141). Chỗ nào chưa kiểm chứng được thì ghi rõ "chưa xác minh".

## Tổng quan

dticket là hệ thống bán vé sự kiện:

- **Người mua:** xếp hàng trong phòng chờ, giữ chỗ vé GA hoặc ghế, rồi thanh toán qua VNPay hoặc MoMo.
- **Staff:** quản lý sự kiện, suất, loại vé, sơ đồ ghế và ảnh cover qua backoffice.

Backend viết bằng Go, từ plan services-split (GO-API-77…93, 30/11–01/12/2026) chia thành sáu dịch vụ trên đường mua, cộng eventlog ngoài đường mua (bảy binary), sau một gateway nginx:

| Dịch vụ (binary) | Vai trò |
|---|---|
| identity (`cmd/identity`) | đăng nhập, phiên, JWKS, hồ sơ người mua, khoá khách |
| catalog (`cmd/catalog`) | catalog công khai, backoffice sự kiện / suất / loại vé / sơ đồ, ảnh cover |
| commerce (`cmd/commerce`; `cmd/api` là alias cũ) | đơn, giữ chỗ, tồn kho, thanh toán, hoàn tiền, guard, risk |
| waiting-room (`cmd/queue`, role `http` và `controller`) | phòng chờ |
| ticketing (`cmd/ticketing`) | phát vé từ `order.paid` |
| notification (`cmd/notification`) | e-mail vé, trang "Email đã gửi" |
| eventlog (`cmd/eventlog`, GO-API-131) | bản sao sự kiện Kafka vào ClickHouse để truy vết, trang "Truy vết"; không nằm trên đường mua; chỉ có trong compose, k8s là đợt 3 ([modules.md](modules.md), [operations.md](operations.md)) |

Đồng bộ giữa dịch vụ bằng gRPC (không có trên đường mua), bất đồng bộ bằng Kafka qua outbox của từng dịch vụ. Bản vẽ: `docs/system/diagrams/dticket-diagrams.html` (gộp mọi sơ đồ; nguồn JSON ở `.dev/backup/diagrams/`), artifact "dticket" (private) https://claude.ai/artifact/JReMQG8MBUSEpMLqqbrgM3. Quyết định và cái giá: [ADR 2026-11-30](adr/2026-11-30-services-split.md).

Phân vai dữ liệu:

- **Postgres** là trọng tài duy nhất về tồn kho, đơn và tiền. Ba instance, **mỗi dịch vụ một database** (schema trùng tên bên trong) và một role chỉ nối được database của mình; không SQL chéo database.
- **Redis** chỉ điều tiết lưu lượng: hàng chờ, van 2, rate limit, cache chặn khách. Guard (commerce) và phòng chờ dùng chung khoá theo hợp đồng `contracts/wrredis`.
- **Kafka** chở sự kiện và snapshot trạng thái giữa dịch vụ; không là nguồn đúng (sự kiện còn trong outbox).
- **Kho S3 + CDN** giữ ảnh. Dev dùng SeaweedFS (hai bucket: upload private và media đọc công khai); prod là GCS (API tương thích S3, khoá HMAC) + Cloud CDN.

## Mục lục

| File | Nội dung |
|---|---|
| [architecture.md](architecture.md) | bản đồ dịch vụ, cổng, gRPC, topic Kafka, consumer group, quy tắc ngừng bán / huỷ, gateway, kho dữ liệu, sơ đồ |
| [modules.md](modules.md) | package theo dịch vụ; từng package `backend/internal/*`: trách nhiệm, API chính, bảng sở hữu, bất biến |
| [flows.md](flows.md) | luồng đặt vé, thanh toán, huỷ, hết hạn, hoàn tiền, đối soát, ghế, media, slug, chống bot, thứ tự khoá, sự kiện giữa dịch vụ (outbox, relay, consumer, projection) |
| [data-model.md](data-model.md) | database, schema và role (một database mỗi dịch vụ, GO-API-147), chuỗi hiện hành `migrations/<svc>/` (baseline + tiến) và chuỗi legacy đóng băng (00001–00031 và theo schema), ClickHouse của eventlog, projection, ràng buộc chống bán vượt, enum trạng thái |
| [operations.md](operations.md) | biến môi trường theo dịch vụ, kết nối Postgres qua pooler, số replica commerce, scale và graceful shutdown, cờ khởi động và rollback, deploy, job, metric và rule cảnh báo, khoảng trống đã biết, điều kiện go-live, reset DB dev |
| [decisions.md](decisions.md) | các quyết định đã chốt và chỗ lệch khỏi spec |
| [idempotency.md](idempotency.md) | rà soát mọi điểm ghi khi chạy N replica hoặc chạy lại: route, consumer, job, relay, gRPC, trạng thái trong tiến trình; chỗ đã sửa và chỗ cần quyết định |
| [testing.md](testing.md) | các tầng test, test chập chờn, kết quả trên stack thật, test của bản tách |
| [adr/2026-11-30-services-split.md](adr/2026-11-30-services-split.md) | ADR tách dịch vụ |
| `ops/runbooks/` | `relay-backlog.md`, `dlq-replay.md`, `projection-rebuild.md`, `kafka-outage.md`, `waiting-room-local.md`, `eventlog.md`, `payments.md`, `gate-day.md`, `gcp-setup.md` |

## Chạy ở máy dev

Docker chạy bằng OrbStack. Makefile của backend tự đặt `DOCKER_HOST=unix://$HOME/.orbstack/run/docker.sock`; shell thường cần export biến này trước.

| Lệnh | Làm gì |
|---|---|
| `pnpm dev` | sinh key dev, build 3 app web, `docker compose --profile dev up` (pg-commerce, pg-wrcat, pg-core, pgbouncer, redis, kafka, nginx, kho S3, CDN), `kafka-init`, seed DB, build Go và chạy queue-http, queue-controller, catalog, commerce, identity, ticketing, notification trên máy (không có eventlog / ClickHouse: profile `eventlog` hoặc `pnpm full:up`) |
| `pnpm full:up` / `pnpm full:down` | toàn bộ stack trong Docker, project `dticket-full`, profile `full`; `full:down` chỉ `stop` (không bao giờ `compose down`: [Reset DB dev](operations.md#reset-db-dev)) |
| `pnpm db:migrate` / `pnpm db:seed` | chạy migration, hoặc migration kèm seed (`APP_ENV=development`) |
| `cd backend && make test` | Go unit test |
| `cd backend && make test-int` | Go integration test (tag `int`, testcontainers) |
| `pnpm --filter web test`, `pnpm --filter admin test` | vitest của web và admin |
| `pnpm e2e`, `pnpm e2e:checkout`, `pnpm e2e:chaos`, `pnpm e2e:security` | Playwright; checkout, chaos và security là project bật thêm |
| `pnpm test:invariants`, `pnpm test:gateway`, `pnpm k8s:validate` | file bất biến dùng chung; bảng route gateway; manifest k8s |
| `pnpm pages:build:prod`, `pnpm pages:verify:prod`, `pnpm test:web-prod` | build frontend production (không cờ dev, dừng nếu thiếu / sai giá trị) và quét `dist/`; image: `apps/web/Dockerfile --build-arg BUILD_MODE=prod` |
| `cd backend && make proto-check` | buf lint, breaking, code sinh khớp |
| `pnpm load`, `pnpm load:stack` | k6 (`tools/loadtest/wr/`) |

`pnpm dev` và `pnpm full:up` dùng chung các cổng host (:8080, :8081, :5441, :5442, :5443, :6379, :19092, :3000, :4020, :9000, :8090). Không chạy hai lệnh này cùng lúc.

## Spec, plan, nhật ký

- **Spec:** `docs/superpowers/specs/dticket/01..07-*.md`. File 07 (`07-checkout-go.md`) là bản hiện thực checkout trên Go; §5 (thứ tự khoá) và 06 §6–§7 (consumer Kafka, guard) đã ghi bổ sung cho bản tách.
- **Plan tách dịch vụ:** `docs/superpowers/plans/2026-11-30-services-split.md`, GO-API-77 (plan) và GO-API-78…94 (Task 1–17). Nhật ký: `.superpowers/sdd/2026-11-30-services-split/progress.md` (git-ignore; các dòng `Ruling:`, minor để lại, brief và báo cáo từng task).
- **Plan checkout:** `docs/superpowers/plans/2026-11-25-checkout-and-event-admin.md`, gồm 12 task, GO-API-20 đến GO-API-31. Nhật ký: `.superpowers/sdd/2026-11-25-checkout-and-event-admin/progress.md`.
- **Các plan cũ hơn:** `docs/superpowers/plans/2026-11-15..18-*.md` (phòng chờ, port Go).

## Trạng thái (06/12/2026, HEAD `e7cad24`)

Đã xong và đã qua review:

- checkout (27/11): schema checkout, job queue trên Postgres và outbox, chống bán vượt GA / bucket / ghế, Idempotency-Key, đơn, thanh toán VNPay / MoMo / Mock, hoàn tiền tự động, đối soát, huỷ suất, slug 301, ảnh cover, chống bot, web checkout;
- đăng nhập mật khẩu, công tắc phòng chờ theo sự kiện (29/11);
- **tách dịch vụ (Task 1–16, 30/11–01/12):** proto / gRPC, Kafka + outbox relay, schema và role mỗi dịch vụ, ticketing, notification, identity, catalog, commerce, phòng chờ thành dịch vụ riêng; gateway cuối, compose theo dịch vụ, manifest k8s; tài liệu này.
- **vé QR, "Vé của tôi", soát vé** (GO-API-95…105): QR ký, PWA soát vé offline, CSV người tham dự; phát vé qua `order.paid` → Kafka → ticketing.
- **phòng chờ** (GO-API-106…109, 123, 124, 128): trả tiền xong là hết lượt, hàng theo sự kiện chỉ liệt kê sự kiện đó, brake theo tỉ lệ 5xx từng hàng, Redis treo lỗi trong 3 s, wr-stress.
- **database per service** (GO-API-147, spec `docs/superpowers/specs/2026-12-09-db-per-service-design.md`): mỗi dịch vụ một database trên ba instance (dev compose `pg-commerce` / `pg-wrcat` / `pg-core`, prod ba Cloud SQL), baseline `migrations/<svc>/00001_baseline.sql`, `VerifyDatabase` ở mọi pool, gỡ mọi rollback xuyên database (`*_MODE=inprocess`, `*_SOURCE`, `WR_ORDER_EVENTS=outbox`, `DATABASE_URL`), cutover dev `tools/dev/db-split/`, manifest k8s ba instance. Gauge pool `dticket_pg_pool_*` (nhãn `db`, `pg_instance`, `pool`) có trên `/metrics` ([operations.md](operations.md#metric-chính)). Còn treo: xoá `migrations/legacy/` sau cutover prod.
- **scalable-deploy** (GO-API-110…122, spec `2026-12-03-scalable-deploy-gcp-design.md`): `search_path` theo role (migration 00030), PgBouncer transaction mode (`infra/pgbouncer`), heartbeat replica commerce (`commerce/00005`, thay `API_TASK_COUNT`), Redis TLS + mật khẩu, Kafka TLS + SASL, compose một replica + `docker-compose.scale.yml`, overlay k8s `dev`, `dev-hpa` (OrbStack), `prod-gcp` (HPA, Gateway API, Workload Identity).
- **thanh toán** (GO-API-126, 127, 139): VNPay sandbox end-to-end, incident `PAYMENT_UNCONFIRMED` / `GATEWAY_API_DOWN` / `GATEWAY_NO_WORKER`, back-off refund (`commerce/00008`…`00011`), cổng trả trình duyệt về đúng origin được phép (`PAYMENT_RETURN_ORIGINS`).
- **đối soát bán vé** (GO-API-129): `GET /v1/admin/sales*`, trang `#/sales`, index `commerce/00012`.
- **eventlog + audit** (GO-API-131): `cmd/eventlog` → ClickHouse, `platform/auditlog`, trang `#/trace`; đợt 1–2 xong (compose).
- **Turnstile trước khi vào hàng + breaker** (GO-API-132), **tự chạy lại sau dừng kỹ thuật** (GO-API-136, `waitingroom/00005`).
- **UI** (GO-API-125, 130, 133…135, 137, 138): giao diện người mua / trang chờ / backoffice mới, font Nunito đóng gói, top bar + VI / EN của admin, mascot trên thanh tiến độ.

Còn treo:

- **Task 17** (xoá fallback, `cmd/api`): chỉ sau 14 ngày xanh ở staging với mọi cờ ở giá trị mới. Kèm đo lại hold p95 trên staging và một lần `pnpm e2e:chaos` xanh trọn vẹn.
- **eventlog trên k8s** (đợt 3): chưa có Deployment / Service / NetworkPolicy / ClickHouse; `upstream eventlog` đã có trong `web-upstreams`, nên `/v1/admin/trace` trả 502 trên k8s; audit tắt ở prod tới lúc đó.
- **GCP chưa dựng:** overlay `prod-gcp` có, hạ tầng thật (`ops/runbooks/gcp-setup.md`) chưa chạy.
- **Tìm kiếm sự kiện (Elasticsearch):** chỉ có spec `2026-12-03-event-search-design.md`, chưa code.
- **Chưa có:** RBAC staff (`STAFF_AUTH_MODE=real` trả 401 cho mọi request), nhà cung cấp OTP thật (`OTP_MODE=log` là chế độ duy nhất); xem [operations.md](operations.md).
- **Khoảng trống đã biết:** [operations.md](operations.md#khoảng-trống-đã-biết).
- **Điều kiện trước khi bật thanh toán thật:** [operations.md](operations.md#điều-kiện-go-live).
