# Kiến trúc và tiến trình

Từ plan services-split (GO-API-77…93, 30/11–01/12/2026) backend là sáu dịch vụ Go trên đường mua, cộng eventlog (GO-API-131) ngoài đường mua, sau một gateway nginx. Lý do và cái giá: [ADR](adr/2026-11-30-services-split.md). Bản vẽ trực quan: artifact "dticket" (private) https://claude.ai/artifact/JReMQG8MBUSEpMLqqbrgM3 (mục kiến trúc đã vẽ lại theo bản tách).

## Sơ đồ

```mermaid
flowchart LR
  B[Người mua<br/>apps/web · waiting-page] -->|HTTPS :8080| GW[gateway nginx<br/>service web]
  S[Staff<br/>apps/admin] -->|:8081 loopback| GW
  GW -->|/wr/v1/*, /admin/v1/waiting-room/*| QH[queue-http]
  GW -->|/v1/auth/*, /v1/me, /v1/me/account, /v1/me/password| ID[identity]
  GW -->|/v1/events*, /v1/admin/*| CAT[catalog]
  GW -->|/v1/me/orders*, /v1/payments/*, /v1/shows/:id/seats, /v1/admin/risk-flags*, /v1/admin/sales*| COM[commerce ×N]
  GW -->|/v1/admin/emails*| NOT[notification]
  GW -->|/v1/me/tickets*, /v1/checkin/*, :8081 …/checkin/*| TIK[ticketing]
  GW -->|/checkin/ PWA tĩnh| PWA[apps/checkin]
  PWA -.->|ký request bằng khoá thiết bị| GW
  CAT -->|gRPC: SaleState, SaleControl, InventoryAdmin, Report| COM
  NOT -->|gRPC: OrderQuery| COM
  COM -->|gRPC: GetBuyerProfile khi projection thiếu/cũ| ID
  QH -->|gRPC: CustomerAdmin, ListLockedCustomers| ID
  QC[queue-controller]
  COM <-->|guard, van 2, rate limit| R[(Redis 7)]
  QH --- R
  QC --- R
  ID & CAT & COM & QC & TKT[ticketing] -->|relay outbox| K[(Kafka)]
  K -->|consumer group| COM & CAT & QC & TKT & NOT
  ID & CAT & COM & QH & QC & TKT & NOT -->|database riêng, role riêng| PGB[PgBouncer<br/>transaction] --> PG[(3 instance Postgres 16<br/>commerce · waitingroom+catalog · identity+ticketing+notification)]
  CAT -->|sale lock, nối thẳng instance B| PG
  COM & QH & ID -->|audit, acks=1, mất được| K
  K -->|group eventlog| EL[eventlog<br/>compose only] --> CH[(ClickHouse)]
  GW -->|/v1/admin/trace| EL
  CAT -->|presign, xử lý ảnh| S3[(Kho S3)]
  B -->|GET /media/…| CDN[CDN] --> S3
  COM <-->|tạo GD, query, hoàn / IPN| PAY[VNPay · MoMo · Mock]
  COM -->|siteverify checkout| TS[Turnstile]
  QH -->|siteverify join| TS
```

## Bản đồ dịch vụ

| Dịch vụ | Binary | Package chính | Database (schema trùng tên) / role | HTTP qua gateway | gRPC phục vụ | Sản xuất (topic) | Tiêu thụ (group) |
|---|---|---|---|---|---|---|---|
| gateway | image `web` (nginx + 3 app Vite) | – | – | :80 buyer, :8081 backoffice, :3000 queue admin, :4020 facade dev | – | – | – |
| identity | `cmd/identity` | `identity`, `blocklist` (bên ghi) | `identity` (C) / `svc_identity` | `/v1/auth/*`, `= /v1/me`, `/v1/me/account`, `/v1/me/password`, `/dev/*` (chỉ :4020) | `ProfileService.GetBuyerProfile`, `CustomerAdminService.{Block,Unblock}Customer`, `ListLockedCustomers` | customer-state | – |
| catalog | `cmd/catalog` | `catalog`, `catalogadmin` (trừ e-mail, risk), `media`, `htmlsafe` | `catalog` (B) / `svc_catalog` | `/v1/events*`, `/v1/admin/*` (trừ e-mail, risk-flags, sales) | chỉ `grpc.health.v1` (`CatalogQueryService` có proto, chưa phục vụ: chưa ai gọi) | event-state, catalog.event | `catalog.availability` |
| commerce | `cmd/commerce` (`cmd/api` là alias, log WARN, bỏ ở Task 17) | `commerce/app`, `orders`, `orders/saleproj`, `inventory`, `inventory/admin`, `inventory/availability`, `payments`, `guard`, `risk`, `idempotency`, `ratelimit`, `commerce/commercehttp`, `wr/apihealth` (bên ghi) | `commerce` (A) / `svc_commerce` | `/v1/me/orders*`, `/v1/payments/*`, `~ ^/v1/shows/[^/]+/seats$`, `/v1/admin/risk-flags*`, `/v1/admin/sales*` (:8081) | `SaleStateService`, `SaleControlService`, `InventoryAdminService`, `ReportService`, `OrderQueryService` | commerce.order, commerce.payment, commerce.availability | `commerce.catalog-projection`, `commerce.customer-projection`, `commerce.wr-projection` |
| waiting-room | `cmd/queue` (`WR_ROLE=http` \| `controller`) | `wr/*` | `waitingroom` (B) / `svc_waitingroom` | `/wr/v1/*`, `/admin/v1/waiting-room/*` (:8081), `/internal/*` | – | session-state, revocation (relay ở controller) | `waitingroom.orders`, `waitingroom.availability`, `waitingroom.event-state` (controller) |
| ticketing | `cmd/ticketing` | `tickets` | `ticketing` (C) / `svc_ticketing` | `^~ /v1/me/tickets` (Vé của tôi) | – (9024 dành sẵn) | ticketing.ticket | `ticketing`, `ticketing.show-schedule` |
| notification | `cmd/notification` | `notification`, `notification/admin`, `mail` | `notification` (C) / `svc_notification` | `/v1/admin/emails*` (:8081; commerce là backup) | – (9025 dành sẵn) | notification.email (khai báo, chưa ghi) | `notification` |
| eventlog (GO-API-131; chỉ compose, k8s là đợt 3: `/v1/admin/trace` trả 502 trên k8s) | `cmd/eventlog` | `eventlog`, `platform/pii` | không dùng Postgres; ClickHouse database `eventlog` | `/v1/admin/trace` (:8081) | – | – | `eventlog` (10 topic domain + topic audit) |

Mọi dịch vụ đọc JWT người mua bằng JWKS của identity (`platform/jwks`: cache 5 phút, kid lạ refetch tối đa 1 lần/30 s, identity chết vẫn dùng khoá đã cache thêm 1 giờ); không gọi identity theo từng request.

### Cổng

| Tiến trình | HTTP (route) | gRPC | Nội bộ (`/healthz`, `/readyz`, `/metrics`) |
|---|---|---|---|
| identity | 4021 (`IDENTITY_HTTP_ADDR`) | 9021 (`IDENTITY_GRPC_ADDR`) | 9121 (`IDENTITY_INTERNAL_ADDR`) |
| catalog | 4022 (`CATALOG_HTTP_ADDR`) | 9022 (`CATALOG_GRPC_ADDR`) | 9122 (`CATALOG_INTERNAL_ADDR`) |
| commerce | 4023 (`API_PORT`) | 9023 (`API_GRPC_ADDR`) | 9020 (`API_INTERNAL_ADDR`) |
| ticketing | 4024 (`TICKETING_HTTP_ADDR`) | – (9024 dành sẵn) | 9124 (`TICKETING_INTERNAL_ADDR`) |
| notification | 4025 (`NOTIFICATION_HTTP_ADDR`) | – (9025 dành sẵn) | 9125 (`NOTIFICATION_INTERNAL_ADDR`) |
| eventlog | 4026 (`EVENTLOG_HTTP_ADDR`) | – | 9126 (`EVENTLOG_INTERNAL_ADDR`) |
| clickhouse | native `clickhouse:9000` (host `127.0.0.1:19000`), HTTP `clickhouse:8123` (host `127.0.0.1:18123`); chỉ eventlog nối tới | | |
| queue-http | 3000 (`QUEUE_HTTP_PORT`) | – | 3090 (`WR_HTTP_INTERNAL_ADDR`) |
| queue-controller | – | – | 3100 (`WR_CONTROLLER_METRICS_PORT`) |
| kafka | `kafka:9092` trong mạng compose, host `127.0.0.1:19092` (listener EXTERNAL cho công cụ); cả hai là SASL_SSL (TLS bằng CA dev, SASL PLAIN), như Managed Kafka của prod; controller 9093 và inter-broker 9095 là plaintext nội bộ | | |
| pgbouncer | `pgbouncer:6432` (host `127.0.0.1:6432`): mọi dịch vụ nối Postgres qua đây ở chế độ transaction, mỗi database một route tường minh tới đúng instance (tên lạ bị từ chối); owner (`cmd/migrate`, công cụ) và `CATALOG_SALE_LOCK_DATABASE_URL` nối thẳng `pg-<instance>:5432` | | |
| pg-commerce / pg-wrcat / pg-core | `pg-*:5432` trong mạng compose; host `127.0.0.1:5441` / `5442` / `5443` (cho owner, công cụ, `psql`) | | |

Compose không publish cổng gRPC và cổng nội bộ ra host. Cổng nội bộ không bao giờ đi qua gateway. k8s: `deploy/k8s/README.md`.

## Gọi đồng bộ (gRPC)

Lớp chung: `platform/grpcx`. Interceptor: recovery → otel → kiểm deadline → caller → allowlist → log → ánh xạ lỗi. Lỗi mang `ErrorInfo{Reason = mã HTTP cũ, metadata http_status, details}` + `RetryInfo`, nên envelope `{"error":{code,message,details}}` và mã HTTP qua hop không đổi (`grpcx.HTTPError`, `api.RenderGRPCError`).

| Caller → dịch vụ | RPC | Deadline | Retry |
|---|---|---|---|
| catalog → commerce | `SaleStateService.{StopSale,ResumeSale,CancelEvent,CancelShow}` (trước tx của catalog) | 6 s | không (admin bấm lại; lệnh idempotent) |
| catalog → commerce | `SaleControlService.ApplyEventState` (sau commit của catalog), `GetAppliedVersions` (job drift) | 6 s / 2 s | ghi: không (Kafka là lưới) |
| catalog → commerce | `InventoryAdminService.*` (sức chứa, ghế, xoá loại vé, đếm ghế đã giữ/bán theo venue, `GetInventory`), `ReportService.GetEventSales` | ghi 6 s, đọc 2 s | chỉ đọc |
| notification → commerce | `OrderQueryService.GetOrderStatus` (gửi lại e-mail) | 300 ms | có (UNAVAILABLE) |
| commerce → identity | `ProfileService.GetBuyerProfile` (chỉ khi `customer_proj` thiếu hoặc cũ hơn claim `cv`), `CustomerAdminService.BlockCustomer` (nút "Chặn khách" của risk) | 300 ms / 6 s | đọc có, ghi không |
| queue → identity | `CustomerAdminService.{Block,Unblock}Customer` (admin), `ListLockedCustomers` (mỗi 2 s, lỗi giữ tập cũ) | 6 s / 1 s | chỉ đọc |

Retry chỉ cho đọc idempotent: tối đa 3 lần, 50→200 ms, chỉ `UNAVAILABLE`. Server từ chối request thiếu deadline ngoài dev. Xác thực: dev/compose plaintext trong mạng nội bộ, header `x-dticket-caller` (dev chỉ log khi lệch allowlist); prod mTLS (`GRPC_TLS_CERT/KEY/CA`, SAN = tên dịch vụ, sai thì `PERMISSION_DENIED`). Allowlist: `backend/internal/platform/grpcx/authz.go`. `x-dticket-actor` mang nhân viên của thao tác admin; bên nhận tự ghi audit của mình.

**Không có gRPC trên đường mua.** `POST /v1/me/orders`, thanh toán, IPN chỉ dùng Redis, PG của commerce và Turnstile, như trước khi tách. Hop có điều kiện duy nhất là fallback `GetBuyerProfile`.

## Bất đồng bộ (Kafka)

Mỗi dịch vụ ghi sự kiện vào `outbox` của schema mình trong cùng tx với thay đổi; relay của dịch vụ đó (một leader mỗi schema) gửi lên Kafka. Chi tiết luồng, envelope và quy tắc consumer: [flows.md](flows.md#16-sự-kiện-giữa-các-dịch-vụ).

### Topic

Tạo bởi `cmd/kafkatopics ensure` (idempotent; compose one-shot `kafka-init`, k8s Job `kafkatopics`), `auto.create.topics.enable=false`. Nguồn: `backend/internal/platform/kafkax/topics.go`, route của relay ở `backend/internal/platform/outboxrelay/routes.go`.

| Topic | Key | Sự kiện | Partition dev / prod | Giữ | Sản xuất |
|---|---|---|---|---|---|
| `dticket.commerce.order.v1` | orderId | `order.created`, `order.paid`, `order.cancelled`, `order.expired`, `order.late_payment_refunded`, `order.refunded`, `order.partially_refunded`, `fulfilment.requested`, `fulfilment.revert_requested` (lệnh của saga tới ticketing, `FulfilmentCommand`) | 6 / 12 | 7 ngày | commerce |
| `dticket.commerce.fulfilment.v1` | orderId | `fulfilment.completed`, `fulfilment.failed`, `fulfilment.reverted`, `fulfilment.revert_refused` (`FulfilmentReply`: trả lời của ticketing cho saga) | 3 / 6 | 7 ngày | ticketing (group đọc `commerce.saga-replies`) |
| `dticket.commerce.payment.v1` | orderId | `refund.approved`, `refund.completed`, `refund.failed`, `payment.attempt_failed`, `payment.incident_opened` | 3 / 6 | 7 ngày | commerce (chưa ai đọc) |
| `dticket.commerce.availability.v1` | showId | `inventory.availability` (snapshot, `asOf` ms) | 3 / 6 | compact | commerce, publisher định kỳ 500 ms (không qua outbox) |
| `dticket.catalog.event-state.v1` | eventId | `catalog.event.state` (snapshot đầy đủ, `version`) | 3 / 6 | compact, `min.compaction.lag.ms` 1 h | catalog |
| `dticket.catalog.event.v1` | eventId | `catalog.event.cancelled`, `catalog.show.cancelled`, `catalog.event.sale_stopped`, `catalog.event.sale_resumed` (fact) | 3 / 6 | 7 ngày | catalog (chưa ai đọc) |
| `dticket.identity.customer-state.v1` | customerId | `identity.customer.state` (snapshot, `version`) | 3 / 6 | compact | identity |
| `dticket.ticketing.ticket.v1` | orderId | `tickets.issued` | 3 / 6 | 7 ngày | ticketing |
| `dticket.notification.email.v1` | orderId | `email.sent`, `email.failed` | 3 / 6 | 7 ngày | notification (khai báo, chưa ghi; route `NotificationRoutes` đã có, relay chưa nối) |
| `dticket.waitingroom.session-state.v1` | queueId | `waitingroom.session.state` (snapshot, `epoch` + `version`) | 3 / 6 | compact | waiting-room |
| `dticket.waitingroom.revocation.v1` | queueId | `waitingroom.admission.revoked`, `waitingroom.customer.revoked` | 3 / 6 | 7 ngày | waiting-room |
| `dticket.log.audit.v1` (GO-API-131 giai đoạn 2) | khoá truy vết: orderId, không có thì customerId, không có thì requestId | bản ghi audit `http`, `gateway`, `limit` (`dticket.events.v1.AuditRecord`, header `dt-event-type: audit.<kind>`) | 6 / 12 | 7 ngày | commerce, queue-http, identity: **ghi thẳng** bằng `platform/auditlog` (`acks=1`, không qua outbox, có thể mất bản ghi khi Kafka chết) |
| `dticket.dlq.<group>.v1` | key gốc | bản ghi gốc + `dt-dlq-topic/partition/offset/error` | 1 / 3 | 30 ngày | consumer (group có DLQ) |

Không gửi: `inventory.hold.*`, `inventory.sold.*`, `catalog.show.rescheduled` (route rỗng: đánh dấu `published_at`, `topic = NULL`; giờ mới của suất đi bằng `catalog.event.state`, ticketing đọc nó qua group `ticketing.show-schedule`). Dev RF 1; prod RF 3, `min.insync.replicas=2`.

### Consumer group

| Group | Dịch vụ | Topic | Hiệu ứng (một tx PG, rồi commit offset) | Lỗi lặp lại |
|---|---|---|---|---|
| `ticketing` | ticketing | commerce.order | `order.paid` → `ticketing.order_snapshot` + `inbox` + job `tickets.issue`; hoàn / huỷ → `ticketing.order_state` | DLQ sau 5 lần, `alert=P1` |
| `ticketing.show-schedule` | ticketing | catalog.event-state | upsert `ticketing.show_schedule` (giờ bắt đầu của suất) khi `version` mới hơn | **chặn**, `alert=P1` (cũ thì "Vé của tôi" / hạn thiết bị dùng giờ trong snapshot đơn) |
| `notification` | notification | ticketing.ticket | `tickets.issued` → `email_message` (`ON CONFLICT (order_id) DO NOTHING`) + job `email.send` | DLQ sau 5 lần, `alert=P1` |
| `commerce.catalog-projection` | commerce | catalog.event-state | `ApplyEventState` (version guard; chỉ cột mô tả) | **chặn**, `alert=P1` |
| `commerce.customer-projection` | commerce | identity.customer-state | upsert `customer_proj` khi `version` mới hơn | **chặn**, `alert=P1` |
| `commerce.wr-projection` | commerce | waitingroom.session-state, waitingroom.revocation | `wr_queue` (guard `(epoch, version)`), `wr_revocation` | **chặn**, `alert=P1` |
| `waitingroom.orders` | queue-controller | commerce.order | `order.paid` → kết thúc admission (Lua `rv:{jti}` + `ZREM` + `USED_UP`; `released_at` + `revoked_at`; GO-API-106); `order.*` → `waitingroom.carried_order` | DLQ sau 5 lần (xấu nhất: chờ admission hết hạn ≤ 900 s) |
| `waitingroom.availability` | queue-controller | commerce.availability, catalog.event-state | `waitingroom.event_availability` (guard `asOf` / version) | DLQ sau 5 lần |
| `waitingroom.event-state` | queue-controller | catalog.event-state | `waitingroom.event_state`; CANCELLED / ENDED → kết thúc phiên sống | **chặn**, `alert=P1` |
| `catalog.availability` | catalog | commerce.availability | `catalog.availability_proj` (guard `asOf`) | DLQ sau 5 lần |
| `commerce.saga-replies` | commerce | commerce.fulfilment | trả lời `fulfilment.*` của ticketing cho saga đơn hàng (khai báo topic và DLQ trước; consumer chưa chạy) | DLQ sau 5 lần (`dticket.dlq.commerce.saga-replies.v1`) |
| `eventlog` | eventlog (×N) | cả 10 topic domain và `dticket.log.audit.v1` (không đọc DLQ), từ đầu topic | một batch mỗi member gộp mọi partition (20 000 bản ghi, 32 MiB hoặc 1 s) → một insert vào ClickHouse `eventlog.events`; **commit offset sau khi insert được xác nhận** | insert lỗi: thử lại mãi với back-off, không commit, không chặn dịch vụ nào khác; bản ghi không giải mã được → `eventlog.rejected`, đi tiếp |

Group chặn không có DLQ vì bỏ qua một bản ghi là sai nghiệp vụ (bỏ một lệnh huỷ = bán suất đã huỷ, bỏ một lệnh khoá = khách bị khoá vẫn mua). Runbook: `ops/runbooks/projection-rebuild.md`, `dlq-replay.md`.

## Nhất quán: ngừng bán và huỷ

**Trước khi tách:** admin huỷ / tạm dừng / ngừng bán khoá `event` (rồi `show`) `FOR UPDATE`, hold khoá `FOR SHARE`. Lệnh admin chờ mọi tx giữ chỗ đang chạy, và mọi hold bắt đầu sau commit thấy trạng thái mới.

**Sau khi tách (ruling "commerce sở hữu trạng thái bán"):**
1. Ngừng bán, mở lại, huỷ sự kiện, huỷ suất là **lệnh** catalog gửi tới `commerce.SaleStateService` **trước** khi đổi bảng của mình. Commerce khoá `sale_event` → `sale_show` FOR UPDATE (`lock_timeout 5s`), ghi cờ, xếp `orders.cancel_show` cho suất bị huỷ trong cùng tx, commit rồi mới trả lời. Catalog sau đó ghi trạng thái của mình và phát sự kiện. Hai lệnh của cùng sự kiện bị tuần tự hoá bằng advisory lock trong catalog (pool riêng `CATALOG_SALE_LOCK_PG_MAX_CONNS`).
2. Commerce không với tới hoặc bận → admin nhận 503 (`SERVICE_UNAVAILABLE` / `ADMIN_BUSY_RETRY`), không gì đổi. Lặp lại lệnh là no-op.
3. Đảm bảo giữ nguyên so với trước, đối với commerce: lệnh chờ hold đang chạy, hold sau đó bị từ chối (`409 SALES_CLOSED`), không cửa sổ. Tồn kho không bao giờ rời commerce nên không bán vượt.

**Chỗ yếu đi (ghi rõ):**
- **Dữ liệu mô tả** (tên, giá, giờ, giới hạn, trạng thái tạm dừng của loại vé, loại vé mới) do catalog commit trước rồi mới đẩy snapshot sang commerce (`ApplyEventState`, 6 s), Kafka áp lại sau. Giữa hai lúc đó (thường vài ms; tới 6 s; không giới hạn nếu catalog không gọi được commerce mà người mua vẫn tới được commerce) hold dùng giá trị cũ. Trước khi tách, tạm dừng loại vé và đổi giá là nguyên tử với khoá sự kiện; nay không.
- Đẩy lỗi → catalog đã commit và vẫn trả 2xx kèm `details.propagation = "pending"` (log WARN). Kafka áp khi commerce sống lại; job drift của catalog đẩy lại mỗi 60 s và xuất `dticket_projection_drift`.
- **Lệnh commerce xong mà tx của catalog lỗi** → commerce đã ngừng bán / huỷ mà catalog chưa ghi: drift loại `sale_state`. Admin lặp lại thao tác.
- **Catalog phụ thuộc commerce:** commerce chết → ngừng bán / huỷ / sức chứa / ghế trả 503.

## Service trong `docker-compose.yml`

| Service | Profile | Image | Cổng host | Vai trò |
|---|---|---|---|---|
| `pg-commerce` | luôn chạy | `postgres:16-alpine`, `max_connections=150`, volume `pg-commerce` | 127.0.0.1:5441 | instance A: database `commerce` (đường nóng: tồn kho, hold, đơn, thanh toán; một database để chống bán vượt bằng giao dịch và CHECK trong một DB) |
| `pg-wrcat` | luôn chạy | như trên, `max_connections=150`, volume `pg-wrcat` | 127.0.0.1:5442 | instance B: `waitingroom`, `catalog` (và các kết nối nối thẳng của sale lock catalog) |
| `pg-core` | luôn chạy | như trên, `max_connections=200`, volume `pg-core` | 127.0.0.1:5443 | instance C: `identity`, `ticketing`, `notification`, cùng `kratos_customer`, `kratos_staff` (rỗng tới pha Ory) |
| `postgres` (legacy) | `legacy` | `postgres:16-alpine`, volume ẩn danh cũ | không | database monolith `dticket` cũ, **dừng, chỉ đọc, không bao giờ xoá**: kho lưu và nguồn rollback dữ liệu dev ([operations.md](operations.md#rollback-theo-dịch-vụ)) |
| `pgbouncer` | luôn chạy | `dticket-pgbouncer:local` (PgBouncer 1.22, `infra/pgbouncer`) | 127.0.0.1:6432 | pooler chế độ transaction trước ba instance (route theo tên database), `max_prepared_statements=200`; cả `pnpm dev` và `full` đi qua đây (giống Cloud SQL managed pooling ở prod) |
| `devtls` | luôn chạy (one-shot) | `dticket-devtls:local` (`backend/cmd/devtls`) | – | ghi CA dev và chứng chỉ server vào `./.dev/tls` (git-ignored; file có sẵn thì giữ); Redis và Kafka đọc từ đây, dịch vụ đọc CA qua `REDIS_CA_FILE` / `KAFKA_CA_FILE` |
| `redis` | luôn chạy | `redis:7-alpine`, `noeviction`, chỉ TLS + `requirepass` | 6379 | hàng chờ, van 2, rate limit, marker chặn khách; cổng plaintext tắt, như Memorystore với in-transit encryption |
| `kafka`, `kafka-init` | luôn chạy | `apache/kafka:4.4.0@sha256:833b…` (KRaft, 1 broker, SASL_SSL), `dticket-kafkatopics:local` | 127.0.0.1:19092 | sự kiện giữa dịch vụ; `kafka-init` chạy `kafkatopics ensure` (`pnpm dev` / `full:up` chạy nó riêng sau `up --wait`) |
| `s3`, `s3-init` | luôn chạy | `${S3_IMAGE}`, mặc định `chrislusf/seaweedfs:3.97@sha256:bb05…` | 127.0.0.1:9000 | kho ảnh S3 dev; `s3-init` tạo hai bucket (`dticket-uploads-dev` private + CORS, `dticket-media-dev` đọc ẩn danh) và 9 ảnh seed |
| `cdn` | luôn chạy | `nginx:1.27-alpine` + `infra/cdn/nginx.conf` | 127.0.0.1:8090 | CDN giả: chỉ `GET/HEAD /media/YYYY/MM/<uuid>(.jpg\|.png\|_wN.jpg)`, cache 365 ngày, proxy tới `s3:8333/dticket-media-dev` |
| `nginx` | `dev` | `nginx:1.27-alpine` + `infra/local/nginx.conf` | 127.0.0.1:8080, :8081, :4020 | gateway cho `pnpm dev`; upstream là tiến trình trên máy |
| `keys` | `full` | `dticket-keys:local` | – | sinh `.env.local` (khoá JWT, ticket key) |
| `migrate` | `full` | `dticket-migrate:local` | – | `-create-databases -service=all` (tạo database, role, ACL rồi áp chuỗi của từng dịch vụ trên DSN owner của nó), seed (`-seed`), `-backfill-event-state` |
| `queue-http` | `full` | `dticket-queue:local`, `WR_ROLE=http` | – | 1 replica (2 với `docker-compose.scale.yml`) |
| `queue-controller` | `full` | `dticket-queue:local`, `WR_ROLE=controller` | – | 1 replica (2 với `docker-compose.scale.yml`), một leader lock (tick); consumer và relay chạy ở cả hai (group / lease) |
| `identity` | `full` | `dticket-identity:local` | – | |
| `catalog` | `full` | `dticket-catalog:local` | – | |
| `commerce` | `full` | `dticket-commerce:local` | – | 1 replica (3 với `docker-compose.scale.yml`); số replica đang sống do heartbeat Postgres đếm, `API_TASK_COUNT` chỉ là giá trị dự phòng |
| `ticketing` | `full` | `dticket-ticketing:local` | – | |
| `notification` | `full` | `dticket-notification:local` | – | |
| `clickhouse` | `full`, `eventlog` | `clickhouse/clickhouse-server:26.8.54.12-alpine@sha256:0837…` (dòng LTS 26.8; cùng image với `testkit.ClickHouseImage`) | 127.0.0.1:19000 (native), 127.0.0.1:18123 (HTTP) | kho log sự kiện (database `eventlog`); một node, volume `clickhouse`, user `eventlog` + mật khẩu (`CLICKHOUSE_PASSWORD`, mặc định dev `dticket-clickhouse-dev`), tối đa 1 GiB RAM, tắt mọi bảng `system.*_log` (`infra/clickhouse/config.xml`) |
| `eventlog` | `full` | `dticket-eventlog:local` | – | 1 replica (2 với `docker-compose.scale.yml`), `mem_limit` 320 MB; group `eventlog` → ClickHouse; `/v1/admin/trace` sau gateway :8081 |
| `web` | `full` | `dticket-web:local` | 127.0.0.1:8080, :8081, :3000, :4020 | gateway; :3000 / :4020 (facade dev) chỉ có ở image `BUILD_MODE=dev` (`infra/compose/nginx-mode/dev/`), image prod chỉ :80 và :8081 |

Compose mặc định chạy **một replica** mỗi dịch vụ (máy dev 1 node). `docker-compose.scale.yml` là override cho chaos / scale: commerce ×3, queue-http ×2, queue-controller ×2, eventlog ×2 (`pnpm full:up:scale`, rồi `pnpm e2e:chaos` / `pnpm e2e:scale`). Nginx của `web` nạp `real_ip.conf` và `upstreams.conf` (include; k8s thay bằng ConfigMap).

Không dịch vụ nào có `depends_on` lên Kafka: Kafka chết thì dịch vụ vẫn khởi động và phục vụ, sự kiện nằm trong outbox. Mỗi dịch vụ nối **database của mình** bằng role của mình (`<SVC>_DATABASE_URL=postgres://svc_<schema>:…@pgbouncer:6432/<schema>?search_path=<schema>&target_session_attrs=read-write`, mật khẩu dev `SVC_DB_PASSWORD`, mặc định `dticket-svc-dev`) và kiểm `current_database()` lúc mở pool; sale lock của catalog đi thẳng `pg-wrcat:5432/catalog`. Stack này giống prod (ba instance Cloud SQL A / B / C); spec `docs/superpowers/specs/2026-12-09-db-per-service-design.md` §4. Khởi động bằng `pnpm full:up:scale` (`pnpm full:up` chạy commerce 1 replica); cả hai chạy `tools/dev/db-split/guard.sh` trước ([operations.md](operations.md#reset-db-dev)).

`pnpm dev` chạy 7 tiến trình trên máy (`concurrently`: queue http, queue controller, catalog, commerce, identity, ticketing, notification, đều `-envfile`) sau gateway `nginx` profile `dev`.

## Gateway (`infra/compose/nginx.conf`, `infra/local/nginx.conf`, bench `tools/loadtest/wr/nginx.bench.conf`)

Bảng route cuối (GO-API-92), được `tools/gateway/routes.test.mjs` (`pnpm test:gateway`) kiểm với router của mọi dịch vụ (`go run ./backend/cmd/routes -json`) trên từng listener của cả ba file:

- **`:80` (host :8080), buyer edge**
  - `/wr/v1/*` → `queue_http` (`/wr/v1/status` cache 1 s).
  - `/v1/auth/`, `= /v1/me`, `/v1/me/account`, `/v1/me/password` → `identity`.
  - `^~ /v1/me/orders`, `/v1/payments/`, `~ ^/v1/shows/[^/]+/seats$` → `commerce`.
  - `/v1/events` → `catalog`.
  - `^~ /v1/me/tickets`, `^~ /v1/checkin/` (thiết bị soát vé) → `ticketing`; `= /v1/checkin/enroll` giới hạn 10 r/phút mỗi IP (burst 5), vượt → `429 RATE_LIMITED` (JSON).
  - `^~ /v1/admin/` và mọi `/v1/` khác → **404**. `/dev/*` không có ở đây.
  - Các trang `/`, `/login`, `/signup`, `/account`, `/events`, `/events/{slug}`, `/checkout/{slug}`, `/payment-result`, `/tickets` ("Vé của tôi", QR vẽ ở client, bản sao offline trong localStorage `dt_my_tickets_v1` gắn với chủ (sub của access token), xoá khi đăng nhập / đăng xuất; service worker `/tickets-sw.js` scope `/tickets`, `Cache-Control: no-cache`), `/me/tickets` ("Quản lý vé": cùng `tickets.html`, thêm tab Đơn hàng; cùng service worker, scope `/me/tickets`), `/waiting` phục vụ file tĩnh; đường dẫn lạ → 404 (không bao giờ là trang chờ).
  - `/checkin/` → PWA soát vé tĩnh (`apps/checkin/dist` baked vào image `web` tại `/usr/share/nginx/checkin`; dev: mount `apps/checkin/dist`); `= /checkin/`, `/checkin/sw.js`, `manifest.webmanifest` là `no-cache`; `/checkin` → 302 `/checkin/`.
- **`:8081`, backoffice, chỉ bind 127.0.0.1**
  - `/backoffice/` phục vụ SPA staff. Có CSP.
  - `~ ^/v1/admin/(shows/[^/]+/(checkin|attendees)|checkin/)` → `ticketing` (cổng, thiết bị soát vé; regex nên thắng prefix `/v1/admin/`).
  - `/v1/admin/emails` → `notification` (commerce là server `backup`), `/v1/admin/trace` → `eventlog` (không có backup: eventlog chết thì chỉ trang Truy vết lỗi), `/v1/admin/risk-flags` và `/v1/admin/sales` → `commerce`, `/v1/admin/` còn lại → `catalog` (body tối đa 3 MB cho `PUT /v1/admin/venues/{id}/seatmap`).
  - `/admin/v1/waiting-room/` → `queue_http`.
- **`:3000`**: queue-http, dùng cho admin API phòng chờ và công cụ dev.
- **`:4020`** (chỉ dev/compose, loopback): `/dev/` → `identity`, rồi bảng :80 và :8081 gộp lại; đường dẫn khác → 404. e2e, tools và k6 (`API`) gọi qua đây.

Upstream không giữ keepalive (kết nối cache tới replica bị SIGKILL không nhận RST); `proxy_next_upstream error timeout`, 2 lần thử. Admin chỉ mở trên loopback từ commit 812f46d. Buyer edge không đặt CSP; Turnstile cần `challenges.cloudflare.com` nếu sau này thêm CSP.

## Vé QR và soát vé

```mermaid
flowchart LR
  K[(Kafka order.paid / refunded)] --> T[ticketing consumer]
  T -->|ký Ed25519, TICKET_SIGNING_KEYS| TK[(ticketing.ticket + qr_payload)]
  TK -->|GET /v1/me/tickets| W[Vé của tôi<br/>QR vẽ ở client + bản sao offline]
  A[Admin tab Soát vé] -->|cổng, mã enroll| TK
  D[PWA /checkin/<br/>IndexedDB, khoá ECDSA không xuất được] -->|enroll, bootstrap, sync 5 s, scans ≤ 200| TK
  D -.->|verify Ed25519 offline bằng khoá công khai trong bootstrap| D
  TK -->|outbox ticket.voided, ticket.checked_in, checkin.duplicate_detected| K
```

- **Một nguồn sự thật:** ticketing. Thiết bị quét quyết định tại chỗ (offline được); server xếp lại bằng first-scan-wins khi thiết bị gửi lên.
- **Khoá ký:** private key chỉ có ở ticketing (env). Thiết bị chỉ nhận khoá công khai (`bootstrap.keys`, kèm `status`) nên ai cũng verify được nhưng không ký được. Rò khoá private = giả vé hàng loạt: xoay khoá bằng kid mới (cũ thành `RETIRED`, vẫn verify được vé đã phát). Thu hồi (`REVOKED`) hiện chưa có công cụ phát lại vé (`tickets.reissue-by-kid` hoãn).
- **Thiết bị:** enroll bằng mã 8 ký tự một lần (15 phút), nhận token 32 byte (lưu SHA-256) và gắn với khoá công khai P-256 của máy; token bị chép mà không có khoá → `DEVICE_SIGNATURE_INVALID`. `expires_at` = giờ bắt đầu muộn nhất của show + 18 h (không có vé: + 24 h).
- **Cổng vào (gate)** là cấu hình (hạng vé + khu được phép), server **không** chặn theo cổng; máy đọc luật từ bootstrap và báo `SAI KHU`.
- Cổng nội bộ: ticketing public `:4024`, health / metrics `:9124`.

## Binary khác

| Binary | Nội dung |
|---|---|
| `cmd/migrate` | chế độ theo dịch vụ (đặt `<SVC>_OWNER_DATABASE_URL`): `-service=all\|<svc>[,<svc>…]` áp chuỗi `backend/migrations/<svc>/` (baseline + migration tiến) lên database của từng dịch vụ (bảng `<svc>.goose_db_version`); `-create-databases` (database, role `svc_<svc>`, ACL, kể cả hai database ngoài của Kratos khi biến owner của chúng được đặt); `-seed` (chỉ dev), `-backfill-event-state`, `-down-to=N -service=<svc>`; cho cutover dev: `-schema-scratch`, `-verify-schema=DIR`, `-verify-copy` (cần `LEGACY_DATABASE_URL`). Chế độ monolith cũ (chỉ `DATABASE_URL`) còn lại, deprecated ([operations.md](operations.md#rollback-schema)) |
| `cmd/kafkatopics` | `ensure [-env]`, `list`, `dlq-replay -group <g> [-offset N]` |
| `cmd/routes` | in bảng route của mọi router dịch vụ (`-json`), cho `routes.test.mjs` |
| `cmd/keys` | sinh khoá dev ra `-out` |

Việc của queue-controller (`backend/internal/wr/controller/`): leader lock; tick gọi số và tự phanh theo sức khoẻ route đặt vé (`wr/apihealth`, commerce ghi); mở bán; đối chiếu Redis → `waiting_room_ticket` mỗi 5 s; luật gắn cờ bot; khôi phục sau sự cố; đồng bộ carried từ `waitingroom.carried_order`; ba consumer Kafka và relay `waitingroom.outbox`.

## Kho dữ liệu

| Kho | Giữ gì | Không giữ gì |
|---|---|---|
| Postgres | **một database mỗi dịch vụ** trên ba instance (A `commerce`; B `waitingroom` + `catalog`; C `identity` + `ticketing` + `notification`), schema trùng tên bên trong (bảng chi tiết ở [data-model.md](data-model.md)); mỗi schema có `outbox`, `inbox`, `job`, `periodic_lease`, `audit_log` riêng; `public` của mỗi database rỗng và khoá | không SQL, FDW hay dblink chéo database: role chỉ `CONNECT` được database của mình, `TestNoForeignSchemaSQL` chặn tên quan hệ ngoại ở code. Dữ liệu giữa dịch vụ chỉ qua outbox → Kafka → projection |
| Redis | trạng thái hàng chờ, van 2 (`holdBudget`, `holdRate`), token bucket rate limit, marker chặn khách, rate limit OTP / mật khẩu, cfg và dấu `armed` của cổng | **không giữ số vé** (spec 07 D1). Mất Redis không làm sai tồn kho |
| Kafka | sự kiện và snapshot trạng thái giữa dịch vụ | không là nguồn đúng: mọi sự kiện còn trong outbox ≥ 7 ngày sau khi gửi |
| ClickHouse (database `eventlog`, GO-API-131) | bản sao chỉ-ghi-thêm của sự kiện domain (payload đã che e-mail / số điện thoại / tên người / mã vé, bỏ trường bí mật), 400 ngày; bản ghi audit: request HTTP và từ chối / cờ (90 ngày), lần gọi và callback cổng thanh toán (400 ngày), không có body, token, chữ ký; bản ghi không giải mã được (`rejected`) | **không là nguồn đúng**, không dùng để đối soát tiền (trang Đối soát đọc Postgres). Mất cả volume: dựng lại được phần Kafka còn giữ (7 ngày; topic compact: trạng thái mới nhất) |
| Kho S3 (dev SeaweedFS, prod S3), hai bucket | ảnh gốc đã encode lại và các cỡ w480/w960/w1600 | dữ liệu nghiệp vụ |

**Redis dùng chung (ngoại lệ có chủ ý):** guard của commerce chạy Lua của phòng chờ và đọc khoá theo hàng (`cfg`, `boot`, `e:{cid}`, `rv`, `rvc`, `bucket2`, `stats`, `armed`); commerce ghi sức khoẻ route cho phanh của controller. Hợp đồng: `internal/contracts/wrredis` (phòng chờ sở hữu), golden test hai phía.

## Dịch vụ ngoài

- **VNPay, MoMo** (commerce): tạo giao dịch, querydr/query, hoàn tiền. IPN và return vào buyer edge ở `/v1/payments/{provider}/ipn|return`. Mỗi lần gọi cổng có timeout tối đa 10 s.
- **Mock:** cổng giả, chỉ bật ở dev/test (`PAYMENT_METHODS` chứa `MOCK`). Có trang `/v1/payments/mock/pay`.
- **Cloudflare Turnstile:** khi vào hàng chờ (queue-http, action `wr-join`; `wr-redeem` khi phiên strict / khách bị gắn cờ) và khi tạo đơn (commerce, action `checkout`). siteverify có timeout 2 s, kiểm `hostname` theo `TURNSTILE_HOSTNAMES` (`wr/adapters/adapters.go`). Cloudflare sập: breaker theo đa số phiếu probe của các queue-http, chỉ join fail open ([flows.md](flows.md) §15 bước 0, spec 06 §8.1).
- **SMTP** (notification): mail vé (`email.send`) qua `SMTP_HOST`; chưa đặt thì chỉ ghi log (`LOGGED`). Chưa chọn nhà cung cấp, chưa có bounce hay complaint.
- **SMS/email OTP** (identity): `OTP_MODE=log` là chế độ duy nhất; chưa có provider thật.
