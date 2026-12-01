# Kiến trúc và tiến trình

## Sơ đồ

```mermaid
flowchart LR
  B[Người mua<br/>apps/web · waiting-page] -->|HTTPS :8080| E[nginx edge<br/>service web]
  S[Staff<br/>apps/admin] -->|:8081 loopback| E
  E -->|/wr/v1/*| QH[queue-http ×2]
  E -->|/v1/*| API[api]
  E -->|/v1/admin/* chỉ :8081| API
  QC[queue-controller ×2<br/>1 leader] --- R
  QH --> R[(Redis 7)]
  QH -->|batch 1 s| PG[(Postgres 16)]
  QC --> PG
  API -->|tx, khoá dòng| PG
  API -->|guard, rate limit, blocklist| R
  API -->|presign, xử lý ảnh| S3[(Kho S3<br/>dev: SeaweedFS, prod: S3)]
  B -->|GET /media/…| CDN[nginx CDN :8090] --> S3
  S -.->|PUT presigned| S3
  API <-->|tạo GD, query, hoàn ≤10 s / IPN| GW[VNPay · MoMo · Mock]
  B -.->|redirect payUrl| GW
  API -->|siteverify ≤2 s| TS[Cloudflare Turnstile]
```

Có một bản vẽ trực quan hơn ở artifact "dticket Runtime Map": https://claude.ai/artifact/7A6XUjfeEu8uknJDyCBPfd (private). Lưu ý, artifact ghi `media` phục vụ `GET /media` qua api; thực tế ảnh đi thẳng kho S3 → CDN, api không có route `/media`.

## Service trong `docker-compose.yml`

| Service | Profile | Image | Cổng host | Vai trò |
|---|---|---|---|---|
| `postgres` | luôn chạy | `postgres:16-alpine` | 5432 | dữ liệu chính |
| `redis` | luôn chạy | `redis:7-alpine`, `noeviction` | 6379 | hàng chờ, van 2, rate limit, blocklist |
| `s3`, `s3-init` | luôn chạy | `${S3_IMAGE}`, mặc định `chrislusf/seaweedfs:3.97@sha256:bb05…` | 127.0.0.1:9000 (S3 API) | kho ảnh S3 dev (`weed server -s3`, không preallocate). `s3-init` tạo hai bucket (`dticket-uploads-dev` private + CORS, `dticket-media-dev` đọc ẩn danh) và 9 ảnh seed |
| `cdn` | luôn chạy | `nginx:1.27-alpine` + `infra/cdn/nginx.conf` | 127.0.0.1:8090 | CDN giả: chỉ `GET/HEAD /media/YYYY/MM/<uuid>(.jpg\|.png\|_wN.jpg)`, cache 365 ngày |
| `nginx` | `dev` | `nginx:1.27-alpine` + `infra/local/nginx.conf` | 127.0.0.1:8080, :8081 | edge cho `pnpm dev`; upstream là tiến trình chạy trên máy |
| `keys` | `full` | `dticket-keys:local` | – | sinh `.env.local` (khoá JWT, ticket key) |
| `migrate` | `full` | `dticket-migrate:local` | – | migration và seed (`-seed`) |
| `queue-http` | `full` | `dticket-queue:local`, `WR_ROLE=http` | – | 2 replica |
| `queue-controller` | `full` | `dticket-queue:local`, `WR_ROLE=controller` | – | 2 replica, một con giữ leader lock |
| `kafka`, `kafka-init` | luôn chạy | `apache/kafka:4.4.0@sha256:833b…`, `dticket-kafkatopics:local` | 127.0.0.1:19092 | sự kiện giữa các dịch vụ; `kafka-init` tạo topic |
| `identity` | `full` | `dticket-identity:local` | – | đăng nhập, `/v1/me*`, JWKS, `/dev/*` (dev) |
| `catalog` | `full` | `dticket-catalog:local` | – | catalog công khai, API backoffice catalog |
| `commerce` | `full` | `dticket-commerce:local` | – | 2 replica: đơn, thanh toán, tồn kho, guard; relay outbox và job định kỳ có lease |
| `ticketing` | `full` | `dticket-ticketing:local` | – | phát vé từ `order.paid` |
| `notification` | `full` | `dticket-notification:local` | – | e-mail vé, `/v1/admin/emails*` |
| `web` | `full` | `dticket-web:local` (nginx có sẵn 3 app Vite) | 127.0.0.1:8080, :8081, :3000, :4020 | edge; :4020 là facade dev |

Nguồn: `docker-compose.yml`. CDN dev proxy tới `s3:8333/dticket-media-dev`.

## Listener của edge (`infra/compose/nginx.conf`, `infra/local/nginx.conf`)

Bảng route cuối (GO-API-92), được `tools/gateway/routes.test.mjs` kiểm với router của mọi dịch vụ:

- **`:80` (host :8080), buyer edge**
  - `/wr/v1/*` → `queue_http` (`/wr/v1/status` cache 1 s).
  - `/v1/auth/`, `= /v1/me`, `/v1/me/account`, `/v1/me/password` → `identity`.
  - `^~ /v1/me/orders`, `/v1/payments/`, `~ ^/v1/shows/[^/]+/seats$` → `commerce`.
  - `/v1/events` → `catalog`.
  - `^~ /v1/admin/` và mọi `/v1/` khác → **404**. `/dev/*` không có ở đây.
  - Các trang `/`, `/login`, `/signup`, `/account`, `/events`, `/events/{slug}`, `/checkout/{slug}`, `/payment-result`, `/waiting` phục vụ file tĩnh; đường dẫn lạ → 404 (không bao giờ là trang chờ).
- **`:8081`, backoffice, chỉ bind 127.0.0.1**
  - `/backoffice/` phục vụ SPA staff. Có CSP.
  - `/v1/admin/emails` → `notification` (commerce là backup), `/v1/admin/risk-flags` → `commerce`, `/v1/admin/` còn lại → `catalog` (body tối đa 3 MB cho `PUT /v1/admin/venues/{id}/seatmap`).
  - `/admin/v1/waiting-room/` → `queue_http`.
- **`:3000`**: queue-http, dùng cho admin API phòng chờ và công cụ dev.
- **`:4020`** (chỉ dev/compose, loopback): `/dev/` → `identity`, rồi bảng :80 và :8081 gộp lại; đường dẫn khác → 404.

Admin chỉ mở trên loopback từ commit 812f46d. Buyer edge không đặt CSP; Turnstile cần `challenges.cloudflare.com` nếu sau này thêm CSP.

## Binary

| Binary | File | Nội dung |
|---|---|---|
| `cmd/api` | `backend/cmd/api/main.go` | Đọc config (`internal/api/config.go`). Mở 3 pool PG: request (`PG_MAX_CONNS`, 10), worker (`WORKER_PG_MAX_CONNS`, 8), risk (`RISK_PG_MAX_CONNS`, 2). Mở các Redis client (guard, identity, rate limit). Mount module HTTP: identity, catalog, catalogadmin (backoffice), orders, payments, guard, wr/admin hook. Đăng ký job `tickets.issue` và `email.send` (module `tickets`, `mail`). Chạy `jobs.Runner` cùng tiến trình (xem [operations.md](operations.md#job-và-tác-vụ-định-kỳ)). |
| `cmd/queue` | `backend/cmd/queue/main.go` | `WR_ROLE=http`: API công khai `/wr/v1` (join, redeem, status, me, JWKS), route admin và internal, cấp admission JWT (Ed25519, có claim `iatMs`). `WR_ROLE=controller`: vòng tick do leader điều khiển (`wr/controller`). |
| `cmd/migrate` | `backend/cmd/migrate` | goose up (`backend/migrations`); `-seed` chạy `migrations/seed/*.sql` (chỉ dev). |
| `cmd/keys` | `backend/cmd/keys` | sinh khoá dev ra `-out`. |

Các việc của queue-controller (`backend/internal/wr/controller/`):

- leader lock (`leader.go`);
- tick gọi số và tự phanh theo sức khoẻ api (`tick.go`, `wr/apihealth`);
- mở bán (`opening.go`);
- đối chiếu Redis → `waiting_room_ticket` mỗi 5 s (`reconcile.go`);
- đọc outbox `order.paid` để nhả chỗ checkout (`order_consumer.go`, đọc `payload->>'customerId'`);
- luật gắn cờ bot của phòng chờ (`flags.go`);
- khôi phục sau sự cố (`recovery.go`).

## Kho dữ liệu và việc của từng kho

| Kho | Giữ gì | Không giữ gì |
|---|---|---|
| Postgres | tồn kho (`ticket_type`, `ticket_type_bucket`, `show_seat`, `hold`, `customer_show_quota`), đơn, lượt thanh toán, hoàn tiền, idempotency, `job`, `outbox`, `periodic_lease`, catalog, identity, phòng chờ (bản bền), risk, media | – |
| Redis | trạng thái hàng chờ, van 2 (`holdBudget`, `holdRate`), token bucket rate limit, cache marker chặn khách, rate limit OTP | **không giữ số vé** (spec 07 D1). Mất Redis không làm sai tồn kho. |
| Kho S3 (dev: SeaweedFS; prod: S3), hai bucket: upload thô và media | ảnh gốc đã encode lại và các cỡ w480/w960/w1600 | dữ liệu nghiệp vụ |

## Dịch vụ ngoài

- **VNPay, MoMo:** tạo giao dịch, querydr/query, hoàn tiền. IPN và return đi vào buyer edge ở `/v1/payments/{provider}/ipn|return`. Mỗi lần gọi cổng có timeout tối đa 10 s.
- **Mock:** cổng giả, chỉ bật ở dev/test (`PAYMENT_METHODS` chứa `MOCK`). Có trang `/v1/payments/mock/pay`.
- **Cloudflare Turnstile:** kiểm tra khi vào hàng chờ (queue-http) và khi tạo đơn (api, action `checkout`). siteverify có timeout 2 s.
- **SMTP:** mail vé (`email.send`) đi qua `SMTP_HOST`; chưa đặt thì chỉ ghi log (`LOGGED`). Chưa chọn nhà cung cấp, chưa có bounce hay complaint.
- **SMS/email OTP:** `OTP_MODE=log` ở dev. Adapter thật chưa xác minh trong tài liệu này.
