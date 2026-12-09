# Vận hành

Dịch vụ, cổng, topic và consumer group: [architecture.md](architecture.md). Luồng sự kiện: [flows.md](flows.md#16-sự-kiện-giữa-các-dịch-vụ). Lý do tách: [ADR](adr/2026-11-30-services-split.md). Manifest k8s, Secret và probe: `deploy/k8s/README.md`.

## Biến môi trường

Nguồn: `backend/internal/api/config.go` (commerce), `backend/internal/api/catalog_config.go` (catalog), `LoadIdentityConfig` + `backend/cmd/identity/main.go` (identity), `backend/cmd/ticketing/main.go`, `backend/cmd/notification/main.go`, `backend/internal/wr/config/config.go` (queue), và `.env.example`.

**Quy tắc chung:**
- `DevEnv` đúng khi `APP_ENV` là `development` hoặc `test` (và `NODE_ENV` khác `production`). Mọi tiện ích dev đều bị `LoadConfig` **từ chối** khi không ở DevEnv, nên tiến trình sẽ không khởi động.
- `-envfile` (dev) nạp `.env.example`, `.env`, `.env.local` ở gốc repo (biến của tiến trình thắng); prod chỉ đọc biến môi trường (k8s: ConfigMap `dticket-common`, ConfigMap và Secret `dticket-<svc>`).
- Mỗi dịch vụ nối **database của riêng mình** (database `<svc>` trên một trong ba instance, GO-API-147) bằng role `svc_<svc>` qua `<SVC>_DATABASE_URL` (bắt buộc: thiếu thì không khởi động; không dịch vụ nào đọc `DATABASE_URL`). Schema của dịch vụ vẫn trùng tên database và là `search_path` mặc định của role (`ALTER ROLE svc_<schema> SET search_path`, trong baseline). Lúc mở **mỗi** pool (request, job, risk, khoá lệnh bán) dịch vụ chạy `SELECT current_database()` và `SHOW search_path` rồi **từ chối khởi động** nếu database không phải của mình (`platform.VerifyDatabase`, hằng số của dịch vụ, không suy ra từ DSN) hoặc schema khác schema của mình. Qua pooler chế độ transaction, tham số `search_path` trong DSN không được giữ, nên không dựa vào nó. Các quy tắc pooler: [Kết nối Postgres](#kết-nối-postgres).

### Chung cho mọi dịch vụ
| Biến | Mặc định | Ghi chú |
|---|---|---|
| `APP_ENV`, `LOG_LEVEL` | | |
| `KAFKA_BROKERS` | `127.0.0.1:19092` | danh sách `host:port` phân cách dấu phẩy; compose `kafka:9092`; prod: địa chỉ bootstrap của Managed Kafka |
| `KAFKA_TLS` | trống (plaintext) | `true` bật TLS tới broker. Dev, compose và prod đều đặt `true` |
| `KAFKA_CA_FILE` | trống (CA hệ thống) | PEM CA của chứng chỉ broker. Dev: `.dev/tls/ca.pem` (compose `/tls/ca.pem`); prod (Managed Kafka, CA công cộng): để trống |
| `KAFKA_SASL_MECHANISM` | trống | chỉ nhận `PLAIN`; bắt buộc `KAFKA_TLS=true` cùng `KAFKA_SASL_USERNAME` và `KAFKA_SASL_PASSWORD` (thiếu thì từ chối khởi động). Prod: username = email service account, password = khoá service account (base64) |
| `KAFKA_SASL_USERNAME`, `KAFKA_SASL_PASSWORD` | – | thông tin SASL PLAIN. Dev: `dticket` / `dticket-kafka-dev`. Nằm trong Secret, không trong ConfigMap. Mọi tiến trình dùng Kafka đọc đủ bộ `KAFKA_*` này, kể cả `kafkatopics` và công cụ chạy từ máy dev (không đọc `-envfile`) |
| `REDIS_URL` | – | `redis://` hoặc `rediss://` (TLS + mật khẩu: `rediss://:<AUTH>@host:port/0`; Memorystore dùng cổng 6378). Mọi chỗ tạo client Redis đi qua `internal/platform` nên cùng hiểu `rediss://` |
| `REDIS_CA_FILE` | trống (CA hệ thống) | PEM CA ký chứng chỉ server của `rediss://`. Dev: `.dev/tls/ca.pem` (đường dẫn tương đối tính từ thư mục chạy tiến trình, thường là gốc repo; compose `/tls/ca.pem`); prod: CA của Memorystore mount từ ConfigMap `dticket-redis-ca` tại `/etc/dticket/redis-ca/ca.pem` |
| `REDIS_PASSWORD` | `dticket-redis-dev` | **chỉ của compose**: mật khẩu `requirepass` của container `redis` và phần mật khẩu trong `REDIS_URL` mà compose đặt cho dịch vụ. Dịch vụ không đọc biến này; chúng chỉ đọc `REDIS_URL`. Prod: mật khẩu AUTH nằm trong `REDIS_URL` của Secret |
| `GRPC_TLS_CERT`, `GRPC_TLS_KEY`, `GRPC_TLS_CA` | – | mTLS gRPC (chứng chỉ của chính dịch vụ, SAN = tên dịch vụ; queue dùng chứng chỉ `waiting-room`). **Bắt buộc ngoài dev** cho identity, catalog, commerce, notification, queue (ticketing không có gRPC) |
| `OTEL_EXPORTER_OTLP_ENDPOINT` | – | bật xuất trace OTLP; trống thì không xuất |
| `STAFF_AUTH_MODE` | `real` | catalog, commerce (risk), notification, queue. `real` hiện trả 401 cho mọi request (RBAC spec 04 chưa có); `mock` (header `X-Dev-Staff`) chỉ ở DevEnv |
| `TRUST_PROXY_HOPS` / `TRUST_PROXY_CIDRS` | 0 | IP client; dev/compose đặt 1 cho nginx. Ảnh hưởng tới luật `IP_FANOUT_ORDER` |

### Database mỗi dịch vụ (GO-API-147)
Spec: `docs/superpowers/specs/2026-12-09-db-per-service-design.md`. Tám database trên ba instance: A `commerce`; B `waitingroom`, `catalog`; C `identity`, `ticketing`, `notification`, `kratos_customer`, `kratos_staff`. Dev: container `pg-commerce` / `pg-wrcat` / `pg-core` (cổng host `127.0.0.1:5441` / `5442` / `5443`); prod: ba instance Cloud SQL ([gcp-setup.md](../../ops/runbooks/gcp-setup.md), mục 4).

| Biến | Ai đọc | Ghi chú |
|---|---|---|
| `COMMERCE_DATABASE_URL`, `WAITINGROOM_DATABASE_URL`, `CATALOG_DATABASE_URL`, `IDENTITY_DATABASE_URL`, `TICKETING_DATABASE_URL`, `NOTIFICATION_DATABASE_URL` | dịch vụ tương ứng | bắt buộc. Role `svc_<svc>`, database `<svc>`, qua pooler `:6432` (compose `pgbouncer:6432/<svc>`, `pnpm dev` `localhost:6432/<svc>`), kèm `search_path=<svc>&target_session_attrs=read-write` (prod thêm `sslmode=require`). DSN trỏ sai database thì dịch vụ không khởi động |
| `COMMERCE_OWNER_DATABASE_URL`, `WAITINGROOM_OWNER_DATABASE_URL`, `CATALOG_OWNER_DATABASE_URL`, `IDENTITY_OWNER_DATABASE_URL`, `TICKETING_OWNER_DATABASE_URL`, `NOTIFICATION_OWNER_DATABASE_URL` | `cmd/migrate`, công cụ | user `dticket` của instance, **nối thẳng** `:5432` tới database `<svc>` (dev: `localhost:544{1,2,3}/<svc>`, compose `pg-<instance>:5432/<svc>`). Đặt bất kỳ biến nào là `migrate` vào chế độ theo dịch vụ ([Rollback schema](#rollback-schema)). Không dịch vụ nào đọc lúc chạy. `commerce -check-projection` cần cả hai biến `CATALOG_OWNER_DATABASE_URL` và `COMMERCE_OWNER_DATABASE_URL` (đoạn ngay dưới bảng) |
| `KRATOS_CUSTOMER_OWNER_DATABASE_URL`, `KRATOS_STAFF_OWNER_DATABASE_URL` | `migrate -create-databases` | database ngoài (spec §3.6) `kratos_customer`, `kratos_staff` trên instance C, để dành cho pha Ory. Chỉ khi biến được đặt, `-create-databases` mới tạo database, role `svc_kratos_*` và ACL (không có goose chain: Ory tự migrate; `-service=kratos_customer` bị từ chối, exit 2 "external database"). Không dịch vụ dticket nào có DSN tới chúng, PgBouncer không có route. Compose đặt cả hai; prod thêm vào Secret `dticket-migrate` ở pha Ory |
| `LEGACY_DATABASE_URL` | `migrate -verify-copy`, `-verify-schema` | **chỉ lúc cutover dev** ([Reset DB dev](#reset-db-dev)): database monolith `dticket` cũ, chỉ đọc. Không bao giờ nằm trong cấu hình của một dịch vụ |
| `PG_INSTANCE` | mọi dịch vụ có pool | tên logic của instance chứa database của dịch vụ (`pg-commerce` / `pg-wrcat` / `pg-core`, cùng tên ở dev và prod). Là nhãn `pg_instance` của gauge pool `dticket_pg_pool_*` ([Metric chính](#metric-chính)). Trống: `unknown`, không bao giờ từ chối khởi động. Compose và ConfigMap k8s đặt; `.env.example` chỉ ghi chú (một file dùng chung cho mọi binary chạy trên máy) |

**Kiểm drift tay `-check-projection`:** hai database nên hai kết nối: so `commerce.sale_*` với bảng catalog trong Go (`saleproj.Drift(ctx, catalog, commerce)`), không còn một câu SQL chéo schema. Cần **cả hai** DSN owner (một biến thiếu hoặc trỏ sai database → thoát 2, mỗi pool cũng qua `VerifyDatabase`). Chạy trên máy dev (compose đang chạy, cổng host 5441 / 5442; `-envfile` nạp hai biến này từ `.env.example`):

```sh
cd backend && go build -o bin/ ./cmd/commerce && cd ..
./backend/bin/commerce -envfile -check-projection
# hoặc không nạp env file:
CATALOG_OWNER_DATABASE_URL=postgres://dticket:dticket@localhost:5442/catalog \
COMMERCE_OWNER_DATABASE_URL=postgres://dticket:dticket@localhost:5441/commerce \
  ./backend/bin/commerce -check-projection
```

In JSON số lượng lệch theo loại; thoát 0 = khớp, 1 = lệch, 2 = không chạy được. Prod: cùng lệnh trong pod / Job có hai DSN owner (nối thẳng `:5432`), ví dụ từ Secret `dticket-migrate`.

**Đã gỡ cùng GO-API-147** (không đặt lại; không có cách rollback nào còn dùng chúng). Giá trị bị gỡ làm dịch vụ **không khởi động**, lỗi có dạng `<TÊN>=<giá trị> was removed with database-per-service (GO-API-147): services read each other only through their projections; rollback = previous image` (`platform.RemovedMode`); giá trị lạ khác báo `<TÊN>: "<v>" is not <giá trị còn lại>`:

| Biến | Dịch vụ | Giá trị bị từ chối | Giá trị còn được nhận |
|---|---|---|---|
| `CUSTOMER_SOURCE` | commerce | `table` | `projection` |
| `SALE_STATE_SOURCE` | commerce | `catalog` | `projection` |
| `GUARD_QUEUE_SOURCE` | commerce | `wrpg` | `projection` |
| `IDENTITY_MODE` | commerce | `inprocess` | `remote` (và `mock` / `real` của queue, khi file env dùng chung) |
| `TICKETING_MODE` | commerce | `inprocess` | `service` |
| `NOTIFICATION_MODE` | commerce | `inprocess` | `service`, `kafka` |
| `AVAILABILITY_SOURCE` | catalog (và tên cũ của `WR_AVAILABILITY_SOURCE`) | `tables` | `projection` |
| `WR_AVAILABILITY_SOURCE` | queue-controller | `tables` | `projection` |
| `WR_ORDER_EVENTS` | queue-controller | `outbox` | `kafka` |
| `INVENTORY_ADMIN` | catalog | `inprocess` (từ trước, Task 12; lỗi riêng `INVENTORY_ADMIN=inprocess: commerce's inventory runs in cmd/commerce since …`, không phải thông điệp `RemovedMode`) | `grpc` |

Cũng đã gỡ: lựa chọn `DATABASE_URL` thay cho `<SVC>_DATABASE_URL` ở mọi dịch vụ (thiếu biến riêng là lỗi `<SVC>_DATABASE_URL is required`), thư mục `backend/migrations/ops/` (mọi script `grant-*.sql`), `migrate -down-service` ở chế độ theo dịch vụ. `DATABASE_URL` chỉ còn được `cmd/migrate` đọc, ở chế độ monolith cũ (deprecated, tới khi ticket theo dõi xoá chuỗi legacy).

### identity (`cmd/identity`)
| Biến | Mặc định | Ở prod |
|---|---|---|
| `IDENTITY_HTTP_ADDR` / `IDENTITY_GRPC_ADDR` / `IDENTITY_INTERNAL_ADDR` | `:4021` / `:9021` / `:9121` | |
| `IDENTITY_DATABASE_URL` | – | role `svc_identity`, database `identity` (instance C), `search_path=identity` |
| `IDENTITY_PG_MAX_CONNS` | 10 (tối thiểu 2) | |
| `REDIS_URL` | – | marker khoá, rate limit OTP / mật khẩu |
| `IDENTITY_ISSUER` / `IDENTITY_AUDIENCE` | `dticket-identity` / `web` | |
| `IDENTITY_PRIVATE_JWK`, `IDENTITY_KID` | dev dùng khoá tạm | bắt buộc. Xoay khoá: công bố khoá mới trong JWKS **trước** khi ký bằng nó (bên verify chỉ refetch kid lạ tối đa 1 lần/30 s) |
| `OTP_MODE` | `log` | chưa có provider thật (log là chế độ duy nhất) |
| `OTP_PEPPER` | dev có mặc định | bắt buộc |
| `IDENTITY_DEV=1` | tắt | bật `/dev/token`, `/dev/login`, `/dev/otp/last`, `POST /dev/customers/{id}/status`; **chỉ ở DevEnv** |
| `COOKIE_INSECURE=1` | tắt | chỉ ở DevEnv |

**Đăng nhập mật khẩu (2026-11-29):** không có biến môi trường mới; các hằng số nằm trong code (`internal/identity`). Cần Redis (limiter fail closed: Redis lỗi thì `password/login` trả 503).
- **Giới hạn thất bại, cửa sổ trượt 15 phút:** 5 cho mỗi tên đăng nhập (khoá `identity:pw:fail:user:<HMAC(pepper,"username",tên đã chuẩn hoá)>`, dùng chung mọi IP và mọi cách viết, và dùng chung với `currentPassword` sai của `PUT /v1/me/password`), 20 cho mỗi IP (`identity:pw:fail:ip:<ip|/64>`). Chạm giới hạn → `429 RATE_LIMITED` + `Retry-After`, trước mọi việc băm. Mở khoá sớm: xoá hai khoá Redis đó; OTP vẫn đăng nhập được trong lúc bị khoá.
- **Dò tên đăng nhập:** `PUT /v1/me/account` trả `USERNAME_TAKEN` tối đa 30 lần mỗi giờ cho mỗi khách (khoá `identity:acct:taken:<customerId>`, cửa sổ trượt, chỉ đếm câu trả lời `USERNAME_TAKEN`); quá mức → `429 RATE_LIMITED` + `Retry-After` trước khi tra cứu, Redis lỗi → 503. Mở sớm: xoá khoá đó.
- **Pool argon2id:** `2 × GOMAXPROCS` lần băm đồng thời cho cả đăng nhập, đặt và đổi mật khẩu; mỗi lần `m=19 MiB`, nên bộ nhớ đỉnh khoảng `2 × GOMAXPROCS × 19 MiB` mỗi task identity. Chờ chỗ tối đa 2 giây, hết thì 503 `SERVICE_UNAVAILABLE` + `Retry-After` (log WARN khi chờ chỗ); lượt bị 503 không tính là thất bại. Nhiều 503 liên tục nghĩa là cần thêm CPU hoặc replica, không phải tăng giới hạn.
- **Log:** thất bại đăng nhập ở INFO với `username_masked` (`a***`) và IP, không bao giờ có mật khẩu; hash lưu hỏng hoặc quá cận ở ERROR (người dùng vẫn nhận 401 chung).
- **Giới hạn đã biết:** đổi mật khẩu thu hồi phiên khác nhưng access token cũ sống tới 15 phút. Migration 00015 và 00016 cần chạy trước khi bản mới nhận lưu lượng.

### catalog (`cmd/catalog`)
| Biến | Mặc định | Ghi chú |
|---|---|---|
| `CATALOG_HTTP_ADDR` / `CATALOG_GRPC_ADDR` / `CATALOG_INTERNAL_ADDR` | `:4022` / `:9022` / `:9122` | gRPC chỉ có health |
| `CATALOG_DATABASE_URL` | – | role `svc_catalog`, database `catalog` (instance B; schema `catalog` là `search_path` của role); qua pooler, kèm `target_session_attrs=read-write` |
| `CATALOG_SALE_LOCK_DATABASE_URL` | = `CATALOG_DATABASE_URL` | DSN của pool khoá lệnh bán (`pg_try_advisory_lock` theo **phiên**, `catalogadmin/salestate.go`). **Phải nối thẳng Postgres** (`:5432`, không qua pooler): pooler chế độ transaction giao phiên cho client khác thì khoá không còn loại trừ. Cùng instance B với database `catalog`: dev `localhost:5442/catalog` / compose `pg-wrcat:5432/catalog`; prod: `B_IP:5432/catalog` (IP riêng của instance Cloud SQL), trong Secret `dticket-catalog`. Pool này cũng được kiểm `current_database()` = `catalog`. Để trống là rơi về DSN thường, tức là qua pooler: sai ngoài dev |
| `CATALOG_PG_MAX_CONNS` / `CATALOG_WORKER_PG_MAX_CONNS` / `CATALOG_SALE_LOCK_PG_MAX_CONNS` | 10 / 4 / 4 | pool request / job / advisory lock lệnh bán (không giữ kết nối của request) |
| `COMMERCE_GRPC_ADDR` | `localhost:9023` | lệnh bán, đẩy snapshot, tồn kho, số liệu |
| `COMMERCE_GRPC_SERVER_NAME` | `commerce` | tên chứng chỉ mTLS chờ |
| `AVAILABILITY_SOURCE` | `projection` | giá trị duy nhất được nhận; `tables` bị `LoadCatalogConfig` từ chối (`svc_catalog` không đọc được bộ đếm commerce, `42501`) |
| `INVENTORY_ADMIN` | `grpc` | `inprocess` bị từ chối khởi động từ Task 12 |
| `S3_ENDPOINT`, `S3_PUBLIC_ENDPOINT`, `S3_REGION`, `S3_ACCESS_KEY`, `S3_SECRET_KEY`, `S3_USE_SSL`, `S3_BUCKET` | | `S3_BUCKET` là bucket media |
| `S3_UPLOAD_BUCKET` | | bucket private nhận upload thô (key `uploads/{id}`). Bắt buộc và phải khác `S3_BUCKET`; thiếu hoặc trùng thì media bị tắt kèm lý do trong log. Dev: `dticket-uploads-dev` (SeaweedFS, f325cd3) |
| `MEDIA_PUBLIC_BASE_URL` | | origin CDN; dev là `http://localhost:8090` |

Thiếu hoặc sai cấu hình S3 không làm catalog dừng: media bị tắt, lý do được log khi khởi động, và route upload trả `503 MEDIA_UNAVAILABLE`.

### commerce (`cmd/commerce`; `cmd/api` là alias)
| Biến | Mặc định | Ghi chú |
|---|---|---|
| `API_PORT` (tên cũ `API_STUB_PORT`) | 4023 | |
| `API_GRPC_ADDR` / `API_INTERNAL_ADDR` | `:9023` / `:9020` | |
| `COMMERCE_DATABASE_URL` | – | role `svc_commerce`, database `commerce` (instance A), qua pooler, kèm `target_session_attrs=read-write` |
| `REDIS_URL` | – | bắt buộc |
| `IDENTITY_JWKS_URL` | `http://localhost:4021/v1/auth/.well-known/jwks.json` | JWKS của identity |
| `IDENTITY_GRPC` | `localhost:9021` | fallback `customer_proj`, chặn khách từ cờ rủi ro |
| `IDENTITY_GRPC_SERVER_NAME` | `identity` | tên chứng chỉ mTLS chờ |
| `WR_JWKS_URL` | `http://localhost:$QUEUE_HTTP_PORT/wr/v1/.well-known/jwks.json` | verify admission JWT |
| `API_TASK_COUNT` | 1 | **chỉ là giá trị dự phòng** của số replica commerce, dùng khi chưa đọc được số đếm thật từ Postgres (xem [Số replica commerce](#số-replica-commerce-heartbeat)). Đặt bằng số replica tối thiểu (k8s prod-gcp: 2); không cần bằng số replica đang chạy |
| `PG_MAX_CONNS` / `WORKER_PG_MAX_CONNS` / `RISK_PG_MAX_CONNS` | 10 / 8 (tối thiểu 2) / 2 (tối thiểu 1) | request / job runner (nên ≥ batch của queue bận nhất, 8) / risk (cũng là giới hạn số đánh giá đồng thời) |
| `PAYMENT_METHODS` | dev `MOCK`, nơi khác rỗng | `MOCK\|VNPAY\|MOMO`; MOCK bị từ chối ngoài DevEnv |
| `PAYMENT_PUBLIC_BASE_URL` | dev `http://localhost:8080` | origin công khai cho IPN, và cho return khi origin của khách không nằm trong `PAYMENT_RETURN_ORIGINS`; bắt buộc https ngoài dev |
| `PAYMENT_RETURN_ORIGINS` | dev `http://localhost:8080,http://127.0.0.1:8080,<PAYMENT_PUBLIC_BASE_URL>`; nơi khác rỗng (chỉ `PAYMENT_PUBLIC_BASE_URL`) | danh sách origin chính xác (`scheme://host[:port]`, không path, không wildcard; https ngoài dev) mà cổng được đưa trình duyệt về. URL return (VNPay `vnp_ReturnUrl`, MoMo `redirectUrl`, trang mock) theo `Origin` (không có hoặc `null` thì origin của `Referer`) của `POST /v1/me/orders/{id}/payments` nếu origin đó có trong danh sách, ngược lại là `PAYMENT_PUBLIC_BASE_URL`. Nhờ vậy khách bắt đầu ở `localhost:8080` quay về đúng `localhost:8080`, không về origin tunnel (phiên đăng nhập theo origin). URL IPN luôn là `PAYMENT_PUBLIC_BASE_URL`. Prod: đặt khi web có nhiều origin (ví dụ thêm `www.`) |
| `MOCK_SECRET` | | khoá HMAC của form IPN mock |
| `VNPAY_TMN_CODE`, `VNPAY_HASH_SECRET`, `VNPAY_PAY_URL`, `VNPAY_API_URL` | | sandbox: trang thanh toán hiện ở `sandbox.vnpaytest.vn` (`sandbox.vnpayment.vn` vẫn trả lời API) |
| `PAYMENT_UNCONFIRMED_AFTER` | `30m` (tối thiểu `1m`) | lượt hết hạn lâu chừng này mà chưa có kết quả từ cổng thì mở incident `PAYMENT_UNCONFIRMED` (ticket, log `alert=P3`) |
| `MOMO_PARTNER_CODE`, `MOMO_ACCESS_KEY`, `MOMO_SECRET_KEY`, `MOMO_ENDPOINT` | | sandbox: `test-payment.momo.vn` |
| `CHECKOUT_TURNSTILE` | `off` ở dev, `enforce` ở nơi khác | `off` bị từ chối ngoài DevEnv. **Chỉ bật `enforce` ở prod sau khi web checkout mới (GO-API-31) đã deploy**; trước đó dùng `log` |
| `TURNSTILE_MODE` / `TURNSTILE_SECRET` | `mock` ở dev | `mock` nhận token `"pass"` (và token giả của site key thử nghiệm Cloudflare); `real` cần `TURNSTILE_SECRET`; secret thử nghiệm của Cloudflare (`1x…`/`2x…`/`3x…AA`) bị từ chối ngoài DevEnv (GO-API-132) |
| `RISK_BLOCK_SCORE` | 80 | |
| cờ `*_MODE`, `*_SOURCE` | | [Cờ khởi động](#cờ-khởi-động-và-rollback) |

Phí giao dịch nằm trong bảng `payment_method_config`, không lấy từ env.

### ticketing (`cmd/ticketing`)
`TICKET_SIGNING_KEYS` (JSON `[{"kid":1,"privateJwk":{…Ed25519}}]`) và `TICKET_SIGNING_ACTIVE_KID` (**bắt buộc ngoài dev**: thiếu thì ticketing không khởi động; dev chỉ WARN và job phát vé thử lại; cấu hình một nửa là lỗi; dev sinh bằng `pnpm keys:dev`, k8s lấy từ Secret), `TICKETING_HTTP_ADDR` (`:4024`, route `/v1/me/tickets*`, `/v1/checkin/*`, `/v1/admin/shows/{id}/checkin/*`, `/v1/admin/checkin/*`), `STAFF_AUTH_MODE` (route admin soát vé; `mock` = `X-Dev-Staff` chỉ trong development / test, `real` trả 401 tới khi có spec 04), `TICKETING_INTERNAL_ADDR` (`:9124`, health / metrics), `IDENTITY_JWKS_URL` / `IDENTITY_ISSUER` / `IDENTITY_AUDIENCE` (token người mua, không có blocklist), `TICKETING_DATABASE_URL` (`svc_ticketing`, database `ticketing` trên instance C, `search_path=ticketing`), `TICKETING_PG_MAX_CONNS` (8, tối thiểu 2), `KAFKA_BROKERS`.

### notification (`cmd/notification`)
| Biến | Mặc định | Ghi chú |
|---|---|---|
| `NOTIFICATION_HTTP_ADDR` / `NOTIFICATION_INTERNAL_ADDR` | `:4025` / `:9125` | |
| `NOTIFICATION_DATABASE_URL` | – | `svc_notification`, database `notification` (instance C), `search_path=notification` |
| `NOTIFICATION_PG_MAX_CONNS` | 8 | |
| `COMMERCE_GRPC_ADDR` | `127.0.0.1:9023` | `GetOrderStatus` cho gửi lại e-mail (commerce chết → chỉ resend 503) |
| `SMTP_HOST` | trống | trống thì dùng `LogSender`: không gửi thật, mail được giữ ở `LOGGED`, log cảnh báo khi khởi động |
| `SMTP_PORT` | 587 | 1–65535; STARTTLS nếu server hỗ trợ |
| `SMTP_USER`, `SMTP_PASSWORD` | trống | PLAIN auth chỉ khi có `SMTP_USER` |
| `SMTP_FROM` | `DTicket <no-reply@dticket.local>` | phải parse được, không có CR/LF |
| `WEB_BASE_URL` | `http://localhost:8080` (dev/test) | origin web người mua; mail vé có link `{WEB_BASE_URL}/tickets` ("Xem vé và mã QR"); bắt buộc https ngoài dev/test (notification) |

Compose truyền `${SMTP_*:-}` vào notification; không có container mail.

**Đọc mail ở dev (`LOGGED`):** không có hộp thư. Xem trong backoffice mục "Email đã gửi" (`#/emails`, kèm nội dung html và text), hoặc `SELECT to_addr, subject, status, attempts, last_error FROM notification.email_message ORDER BY created_at DESC;` hoặc `GET /v1/admin/emails/{id}` (header `X-Dev-Staff` khi `STAFF_AUTH_MODE=mock`). Log chỉ có to (che phần trước `@`, dạng `n***@example.com`), subject và message id; `last_error` cũng che địa chỉ. Mail `FAILED` gửi lại bằng nút "Gửi lại" (đơn `PAID` hoặc `FULFILLED`, mail không đang `QUEUED`; nếu không thì `409 ORDER_NOT_PAID` / `EMAIL_QUEUED`). Người mua tạo bằng `/dev/token` không có e-mail nên không có `email_message`.

### eventlog (`cmd/eventlog`, GO-API-131)
| Biến | Mặc định | Ghi chú |
|---|---|---|
| `EVENTLOG_HTTP_ADDR` / `EVENTLOG_INTERNAL_ADDR` | `:4026` / `:9126` | route `/v1/admin/trace`; nội bộ: `/healthz`, `/readyz` (Kafka + ClickHouse), `/metrics` |
| `EVENTLOG_CLICKHOUSE_ADDR` | `127.0.0.1:19000` | giao thức native; compose: `clickhouse:9000` |
| `EVENTLOG_CLICKHOUSE_USER` / `EVENTLOG_CLICKHOUSE_PASSWORD` | `eventlog` / – | mật khẩu bắt buộc ngoài dev/test; compose lấy `CLICKHOUSE_USER` / `CLICKHOUSE_PASSWORD` (mặc định dev `dticket-clickhouse-dev`), cùng giá trị container `clickhouse` dùng để tạo user |
| `EVENTLOG_CLICKHOUSE_DATABASE` | `eventlog` | dịch vụ tự tạo database và bảng lúc khởi động |
| `EVENTLOG_CLICKHOUSE_TLS` | `false` | `true` cho ClickHouse quản lý (cổng 9440) |
| `EVENTLOG_TTL_SHORT_DAYS` / `EVENTLOG_TTL_LONG_DAYS` | 90 / 400 | thời hạn giữ: dòng `http` + `limit` (giai đoạn 2) / mọi dòng khác và `rejected`. Đổi rồi khởi động lại: dịch vụ `ALTER TABLE … MODIFY TTL` với `materialize_ttl_after_modify = 0` (không viết lại bảng; dòng cũ theo TTL mới khi part được merge). **Thời hạn theo quy định kế toán cần chốt trước prod.** |
| `EVENTLOG_BATCH_ROWS` / `EVENTLOG_BATCH_BYTES` / `EVENTLOG_FLUSH_MS` | 20000 / 33554432 (32 MiB) / 1000 | batch của cả member (gộp mọi partition) được ghi bằng một insert khi chạm một trong ba; rows và bytes cũng là mức bộ nhớ member giữ khi ClickHouse chết. Compose đặt `mem_limit: 320m`, `GOMEMLIMIT=200MiB` |
| `KAFKA_*`, `STAFF_AUTH_MODE`, `LOG_LEVEL` | như các dịch vụ khác | |

**Chạy:** `pnpm full:up` dựng luôn `clickhouse` và `eventlog`. Thêm vào stack đang chạy mà không đụng service khác: `docker compose -p dticket-full -f docker-compose.yml -f docker-compose.scale.yml --profile full up -d --build --wait --no-deps clickhouse eventlog web` (`web` chỉ khi nginx hoặc admin đổi). Chạy trên máy (`pnpm dev`): `docker compose --profile eventlog up -d clickhouse` rồi `go run ./backend/cmd/eventlog -envfile` (gateway dev trỏ `/v1/admin/trace` tới `host.docker.internal:4026`; không chạy thì route trả 502). Xem dữ liệu: `docker compose -p dticket-full exec clickhouse clickhouse-client --user eventlog --password dticket-clickhouse-dev`.

**Khi một phần chết** (bán vé không bị ảnh hưởng trong mọi trường hợp; eventlog không nằm trên đường mua):

| Chết | Hiện tượng | Tự hồi phục |
|---|---|---|
| ClickHouse | `dticket_eventlog_insert_errors_total` tăng, `dticket_eventlog_lag_records` tăng, log WARN "insert failed, retrying; offsets not committed"; `/v1/admin/trace` → `503 EVENTLOG_UNAVAILABLE`; `/readyz` của eventlog fail (container vẫn healthy: healthcheck là `/healthz`) | có: mỗi member giữ batch đang dở (≤ 20 000 bản ghi / 32 MiB, cộng tối đa 16 MiB client đã fetch), không poll thêm, thử lại mỗi ≤ 15 s; ClickHouse lên lại thì ghi tiếp rồi mới commit. Kafka giữ bản ghi 7 ngày: ClickHouse chết lâu hơn thì mất phần quá hạn của các topic `delete` |
| eventlog | trang Truy vết lỗi 502 / 503; lag của group `eventlog` tăng | có: khởi động lại đọc tiếp từ offset đã commit; phần đã insert mà chưa commit được ghi lại và bảng tự gộp |
| Kafka | eventlog chờ; không có gì mới để ghi. commerce / queue-http / identity: `dticket_auditlog_dropped_total{reason="kafka"}` tăng, một dòng WARN `audit records dropped` mỗi phút | sự kiện domain: có (nằm trong outbox, tới sau). **Bản ghi audit ghi trong lúc đó: mất** (chấp nhận trong thiết kế; đếm được ở metric) |

**Giữ dữ liệu:** TTL ở trên; ClickHouse xoá theo part khi merge (không tức thì). **Dung lượng** (đo ở dev 2026-12-04): 613 088 sự kiện ≈ 40 MiB trên đĩa sau khi gộp (~65 byte / sự kiện; payload 255 MiB nén còn 39 MiB). Ngay sau một lần đọc lại, volume lớn hơn vài lần cho tới khi ClickHouse gộp và dọn part cũ (~8 phút). Reset kho log, đọc lại từ đầu, kiểm không mất: [ops/runbooks/eventlog.md](../../ops/runbooks/eventlog.md).

**Bản ghi audit (giai đoạn 2, `platform/auditlog`)** của commerce, queue-http, identity:

| Biến | Mặc định | Ghi chú |
|---|---|---|
| `AUDITLOG_ENABLED` | `true` khi `APP_ENV` là development / test; **`false` ở production** | `false`: `Emit` và middleware HTTP không làm gì, không mở kết nối Kafka. Tắt nhanh ở compose: `AUDITLOG_ENABLED=false docker compose -p dticket-full -f docker-compose.yml -f docker-compose.scale.yml --profile full up -d --wait --no-deps commerce queue-http identity` |
| `AUDITLOG_HASH_SALT` | dev: một giá trị cố định | muối của hash e-mail / số điện thoại / `Idempotency-Key`. Production: bắt buộc (≥ 16 ký tự) khi bật, nếu không dịch vụ từ chối khởi động. Đổi muối thì hash trước và sau không còn so được với nhau |
| `AUDITLOG_QUEUE_SIZE` | 10000 | số bản ghi chờ mã hoá, và cũng là số bản ghi client Kafka được giữ khi broker chậm (bộ nhớ tối đa ≈ 2 × cỡ này × ~1 KB mỗi tiến trình) |
| `AUDITLOG_MAX_BUFFER_BYTES` | 33554432 (32 MiB) | trần byte của hàng đợi (ước lượng) và, riêng, của bộ đệm client Kafka: tối đa khoảng 2 × giá trị này mỗi tiến trình, dù bản ghi lớn tới đâu |
| `AUDITLOG_KAFKA_BROKERS` | `KAFKA_BROKERS` | broker riêng cho audit (hoặc để thử "Kafka của audit chết" mà không đụng broker chung) |

Bán vé không phụ thuộc vào nó: hàng đợi đầy hay Kafka chết thì bản ghi bị bỏ và đếm (`dticket_auditlog_dropped_total{reason}`: `queue_full`, `kafka`, `encode`, `too_large`, `shutdown`, `panic`), không request nào chờ hay lỗi. **Kiểm tải 2026-12-04** (compose scale, 3 commerce; k6 `tools/loadtest/journey/journey.js` 20 → 40 → 60 VU, ~2,5 phút, ~270 đơn mỗi lần; mỗi cấu hình chạy hai lần): tạo đơn p50 / p95 — bật 21,7 / 162,7 ms và 17,5 / 62,6 ms; tắt (`AUDITLOG_ENABLED=false` trên commerce) 28,4 / 423,6 ms và 19,5 / 86,9 ms; Kafka của audit không tới được (`AUDITLOG_KAFKA_BROKERS=192.0.2.1:9092` trên commerce) 33,1 / 1 253,8 ms và 18,2 / 83,7 ms. Không có 5xx từ dịch vụ ở lần nào. Chênh lệch giữa hai lần chạy cùng cấu hình (máy laptop dùng chung) lớn hơn chênh lệch giữa các cấu hình: phép đo này **không phát hiện** ảnh hưởng của audit log lên p95, và cũng không đủ chính xác để chứng minh là bằng 0. Khi Kafka của audit chết: mọi bản ghi của commerce bị bỏ sau 15 s (`dticket_auditlog_dropped_total{reason="kafka"}` = 1 755 và 1 911), không request nào lỗi. Bộ nhớ: tiến trình có client audit đang nối tốn thêm khoảng 30–35 MiB RSS mỗi replica (56–64 MiB so với 19–29 MiB). k8s: chưa đặt biến nào; pod chạy với mặc định (production: tắt) cho tới khi manifest của giai đoạn 3 thêm `AUDITLOG_ENABLED` và Secret `AUDITLOG_HASH_SALT`. **429 do nginx ở biên trả không tới dịch vụ nên không nằm trong log này.**

**k8s: chưa có (giai đoạn 3).** `upstream eventlog` đã có trong `deploy/k8s/components/web-upstreams/configmap.yaml` (commit afddb68), nên nginx khởi động được nhưng `/v1/admin/trace` trả 502 trên k8s. Còn thiếu: Deployment / Service / NetworkPolicy / HPA của eventlog trong `deploy/k8s/base`, ClickHouse ở prod (ClickHouse Cloud hay tự chạy trên GKE: quyết định còn mở), `AUDITLOG_ENABLED` + Secret `AUDITLOG_HASH_SALT` cho commerce / queue-http / identity, và Secret ClickHouse của eventlog.

### queue (`cmd/queue`)
`QUEUE_HTTP_PORT` (3000), `WR_ROLE`, `WR_HTTP_INTERNAL_ADDR` (`:3090`), `WR_CONTROLLER_METRICS_PORT` (3100), `WAITINGROOM_DATABASE_URL` (`svc_waitingroom`, database `waitingroom` trên instance B, `search_path=waitingroom`; bắt buộc), `INTERNAL_TOKEN`, `WR_TICKET_KEYS`, `WR_TICKET_ACTIVE_KID`, `WR_TICKET_COMPROMISED_KIDS`, `WR_ADMISSION_KEYS`, `WR_ADMISSION_ACTIVE_KID`, `IDENTITY_JWKS_URL/ISSUER/AUDIENCE`, `IDENTITY_GRPC` (`CustomerAdminService`), `IDENTITY_GRPC_SERVER_NAME`, `IDENTITY_MODE` (`mock|real`: adapter verify token của queue, **khác nghĩa** với `IDENTITY_MODE` của commerce; commerce đọc `mock`/`real` là `remote`), `TURNSTILE_MODE` (`real` ở prod), `TURNSTILE_SECRET` (Secret Manager; secret thử nghiệm Cloudflare bị từ chối ở production), `TURNSTILE_HOSTNAMES` (host được phép trong câu trả lời siteverify, danh sách phẩy; **bắt buộc ở production** khi `real`, không có mặc định; dev mặc định `localhost,127.0.0.1,dticket-dev.dcompa.online`), `METRICS_MODE`, `PG_POOL_MAX` (25 cho http, 10 cho controller), `PG_CONNECT_TIMEOUT_MS`, `TRUST_*`, `KAFKA_BROKERS`, `WR_ORDER_EVENTS` (chỉ `kafka`), `WR_ORDER_EVENTS_LOOKBACK` (`30m`, tối thiểu `15m`), `WR_AVAILABILITY_SOURCE` (biến riêng của queue, chỉ `projection`; trống thì đọc `AVAILABILITY_SOURCE` cũ), `WR_FLAG_CHALLENGE_SCORE` (điểm cờ bot tại đó redeem đòi Turnstile; mặc định tắt, dev có verifier mock thì 50), `WR_FLAG_CHALLENGE_PAGE_READY` (`true` mới cho bật với Turnstile thật), `WR_RL_ME` / `WR_RL_REDEEM` / `WR_RL_RELEASE` (giới hạn theo tài khoản, dạng `N/khoảng`), `WR_AUTO_RESUME_HEALTHY_S` (controller; mặc định 60, `0` = tắt: số giây nguyên nhân của một lần tự `hardPause` phải khoẻ liên tục trước khi controller tự gỡ, GO-API-136). Chi tiết trong `.env.example` và spec 06.

### web (đọc lúc build)
- `VITE_TURNSTILE_SITE_KEY`: site key Turnstile của checkout **và trang chờ** (GO-API-132; build arg cùng tên trong `apps/web/Dockerfile`). Không đặt thì không hiện widget: checkout không gửi token, trang chờ gửi token dev `pass` — với queue `TURNSTILE_MODE=real` **mọi join bị 403**. Dev: khoá thử nghiệm của Cloudflare ([testing.md](testing.md#turnstile-trên-trang-chờ-go-api-132)).
- `VITE_PAYMENT_METHODS`: ví dụ `VNPAY,MOMO`. `pnpm pages:build` dùng `MOCK`.
- `VITE_PAYMENT_HOSTS`: danh sách host được phép redirect thanh toán. Mặc định của bản production: `pay.vnpay.vn`, `payment.momo.vn`; bản dev / image local (`VITE_PAYMENT_SANDBOX=1`) thêm `sandbox.vnpayment.vn`, `sandbox.vnpaytest.vn`, `test-payment.momo.vn` (`apps/web/src/config.ts`).
- `VITE_PUBLIC_WEB_URL` (backoffice): origin của trang công khai cho link "Xem trang công khai"; trống thì lấy host bỏ `admin.`.
- Cờ dev / test (chỉ `pnpm pages:build`): `VITE_DEV_TOKEN_FRAGMENT=1` (trang chờ nhận token qua `#token=`), `VITE_CHECKIN_TEST_HOOK=1` (`window.__dtScan`), `VITE_PAYMENT_SANDBOX=1`.
- **Build production:** `pnpm pages:build:prod`, trong image là `apps/web/Dockerfile --build-arg BUILD_MODE=prod` (mặc định `dev` = image compose). Tắt mọi cờ dev; `tools/web/prod-build.mjs env` dừng build nếu `VITE_PAYMENT_METHODS` trống / có `MOCK` / có giá trị lạ, `VITE_TURNSTILE_SITE_KEY` trống hoặc là khoá thử nghiệm của Cloudflare, `VITE_PAYMENT_HOSTS` có host sandbox, hay URL trỏ `localhost`; sau build `verify` quét `dist/` của bốn app và dừng nếu còn `__dtScan`, dấu `VITE_DEV_TOKEN_FRAGMENT`, `VITE_PAYMENT_SANDBOX:"1"`, `MOCK` trong danh sách phương thức, khoá thử nghiệm, `localhost` / `127.0.0.1`, source map. `NODE_ENV` phải trống hoặc `production` (Vite lấy `import.meta.env.DEV` từ nó: `development` bật host sandbox, tắt service worker); `env` đọc cả `.env*` của từng app như Vite (`loadEnv`); build chạy với `NODE_ENV=production`. Mỗi app ghi `dist/.build-meta.json` (plugin `@dticket/config/vite-build-meta`: mode, `NODE_ENV`, `DEV`/`PROD`, mọi `VITE_*`); `verify --require-meta --strip-meta` kiểm nó rồi xoá, nên image prod không phục vụ file này; `verify` cũng tìm `{DEV:!0}` trong bundle. Kiểm một bản build bất kỳ: `node tools/web/prod-build.mjs verify [dist…]` (`pnpm pages:verify:prod` = `dist/` của bốn app).
- `ADMIN_MEDIA_ORIGIN`, `ADMIN_UPLOAD_ORIGIN`, `ADMIN_DEV_CDN_ORIGIN` (env lúc chạy của image web, không phải lúc build): origin trong CSP backoffice (img-src, connect-src; `infra/compose/nginx-templates/admin_csp.conf.template`). Mặc định là của compose dev (`http://localhost:8090`, `:9000`); image prod không khởi động nếu hai biến đầu không phải origin `https://` thật và bỏ `ADMIN_DEV_CDN_ORIGIN`.

### Giới hạn ở biên cho phòng chờ (web, GO-API-124)
Image web sinh giới hạn của `POST /wr/v1/join` và `POST /wr/v1/redeem` từ env lúc khởi động (`infra/compose/nginx-templates/`, giá trị mặc định là `ENV` trong `apps/web/Dockerfile`). Mỗi route có hai giới hạn:
- **Theo thiết bị** (IP thật + header `X-Device-Hash`; không có header thì theo IP): join `WR_EDGE_JOIN_RATE` 5 r/s, burst `WR_EDGE_JOIN_BURST` 20; redeem `WR_EDGE_REDEEM_RATE` 10 r/s, burst 40. Nhờ vậy nhiều người mua sau cùng một IP NAT của nhà mạng không dùng chung một giới hạn.
- **Theo IP** (header không lách được): join `WR_EDGE_JOIN_IP_RATE` 50 r/s, burst `WR_EDGE_JOIN_IP_BURST` 500; redeem `WR_EDGE_REDEEM_IP_RATE` 100 r/s, burst 1000. Con số này tính cho một đợt mở bán nóng (~1e5 người mua) mà khoảng 1 000 người chung một IP nhà mạng, mỗi người join một lần cộng vài lần thử lại trong một phút.

Vượt giới hạn: `429 RATE_LIMITED` (JSON) kèm `Retry-After: 1`. Trang chờ gửi `X-Device-Hash` (cùng mã thiết bị với trang checkout). Chạy tải từ một IP thì nâng các biến này cho lần chạy.

### Kết nối Postgres
Mọi dịch vụ nối Postgres **qua pooler ở chế độ transaction**, mỗi dịch vụ tới database của mình (GO-API-147). Dev và compose dùng PgBouncer (`pgbouncer:6432`, `infra/pgbouncer/pgbouncer.ini`): mỗi database một route tường minh tới đúng instance (`commerce` → `pg-commerce`; `waitingroom`, `catalog` → `pg-wrcat`; `identity`, `ticketing`, `notification` → `pg-core`), không có wildcard nên tên database lạ bị từ chối ngay lúc nối. Prod dùng Cloud SQL managed connection pooling (`:6432`) trên **từng** trong ba instance A / B / C.

**Quy tắc pooler** (code đã tuân theo; cấu hình nào vi phạm thì sai ngay cả khi test xanh):
- `pool_mode=transaction` và **`max_prepared_statements` > 0** (dev 200). pgx giữ chế độ mặc định (cache prepared statement theo giao thức), nên pooler phải hiểu prepared statement. Không đặt `default_query_exec_mode=exec` trong DSN: chế độ đó làm mất kiểu tham số (`jsonb` từ `map[string]any` lỗi `unknown type (OID 0)`).
- DSN của dịch vụ mang `target_session_attrs=read-write`. Lưu ý: điều kiện này chỉ được kiểm **một lần khi client mở kết nối tới pooler** (pooler trả lời thay Postgres), không kiểm từng transaction và không thấy kết nối thật phía sau. Thứ thật sự giữ ghi đúng primary sau failover là pooler: Cloud SQL managed pooling (và PgBouncer trỏ `host=postgres`) luôn nối tới endpoint primary của instance, failover thì kết nối thật cũ bị cắt và mở lại tới primary mới. `target_session_attrs` chỉ là lớp phòng thủ phụ.
- Schema đến từ role (`ALTER ROLE svc_<schema> SET search_path`), không từ tham số DSN; pool kiểm `SHOW search_path` lúc khởi động. PgBouncer đặt `ignore_startup_parameters = extra_float_digits,search_path`.
- **Mỗi pool kiểm `current_database()` lúc mở** (`platform.NewServicePGPool` → `VerifyDatabase`, `want` là hằng số database của dịch vụ: `app.Schema`, `api.CatalogSchema`, `identity.Schema`, `tickets.Schema`, `notification.Schema`, `config.Schema` của queue; pool request, job, risk và khoá lệnh bán đều qua đây). Database khác (ví dụ Secret prod trỏ nhầm `/commerce` cho catalog, hay `CATALOG_SALE_LOCK_DATABASE_URL` sang instance khác) thì **dịch vụ từ chối khởi động**: crash-loop thay vì ghi nhầm database. Trong dev, tên bắt đầu bằng `dticket_test` (database test gộp) cũng được nhận.
- **Nối thẳng Postgres `:5432`, không qua pooler:** `cmd/migrate` (sáu `<SVC>_OWNER_DATABASE_URL`), `CATALOG_SALE_LOCK_DATABASE_URL` (khoá advisory theo phiên của catalog, thẳng tới instance B nơi có database `catalog`) và mọi công cụ cần `SET` / `LISTEN` / khoá theo phiên. Code không có `LISTEN`/`NOTIFY` và không `SET` cấp phiên; advisory lock còn lại là `pg_advisory_xact_lock` (theo transaction, chạy được sau pooler).
- Transaction đang chạy lúc failover thì lỗi. Client gửi lại an toàn nhờ idempotency key, job và lease tự chạy lại; code không thêm retry. `/readyz` đỏ khi mất Postgres nên trong khoảng 60 đến 120 giây failover gateway trả 503.

**Công thức kích cỡ.** Mỗi replica commerce mở tối đa 10 + 8 + 2 = **20 kết nối** tới pooler; catalog 10 + 4 + 4 = 18 (4 của pool khoá nối thẳng Postgres, không tính vào pooler); identity 10; ticketing 8; notification 8; queue `PG_POOL_MAX` 25 (http) / 10 (controller). Hai giới hạn khác nhau, và từ GO-API-147 mỗi giới hạn tính **theo từng instance** (spec §4.3):
1. **Phía client của pooler** (`max_client_conn`): `Σ (pool mỗi pod × số pod tối đa của HPA) ≤ giới hạn client`. Tính theo HPA **tối đa**, không theo số replica đang chạy. Theo instance: **A** commerce 20 × 10 = **200**; **B** queue-http 25 × 10 + queue-controller 10 × 2 + catalog 14 × 6 = 250 + 20 + 84 = **354**; **C** identity 10 × 6 + ticketing 8 × 6 + notification 8 × 6 = 60 + 48 + 48 = **156**. Tổng 710, cộng chỗ cho migration và công cụ. Dev: `max_client_conn = 2000`.
2. **Phía Postgres (kết nối thật):** pooler gom client về một số kết nối thật **cho mỗi role**; **giới hạn này, không phải số pod, quyết định bao nhiêu câu lệnh chạy cùng lúc trên DB**. HPA thêm pod commerce chỉ thêm client xếp hàng ở pooler, không thêm đồng thời ở DB; client chờ quá `query_wait_timeout` (dev 10 s) nhận lỗi `08P01`, và dịch vụ trả **503 `SERVICE_UNAVAILABLE` + `Retry-After: 1`** (`pgerr.Unavailable`, cùng nhóm với hết hạn context, lỗi kết nối, SQLSTATE lớp `08`, `53300`, `57P01`/`57P02`/`57P03`) thay vì 500; client gửi lại cùng `Idempotency-Key`. Với mỗi instance, tổng các giới hạn theo role phải nằm dưới `max_connections` trừ `superuser_reserved_connections` và trừ các kết nối nối thẳng (catalog sale lock **4 × số pod catalog tối đa**, migrate, công cụ).
   - **Dev / compose** (`infra/pgbouncer/pgbouncer.ini`, `docker-compose.yml`): trần theo database `max_db_connections` (không còn trần toàn cục): `commerce` 60 (A); `waitingroom` 40 + `catalog` 30 (B, cộng 70); `identity` 25 + `ticketing` 25 + `notification` 10 (C, cộng 60). Trần theo role `max_user_connections`: `svc_commerce` 20, `svc_waitingroom` 20, `svc_catalog` 15, `svc_identity` 15, `svc_ticketing` 15, `svc_notification` 5, `dticket` 5 (số nhỏ hơn thắng). `max_connections` của container: `pg-commerce` 150, `pg-wrcat` 150, `pg-core` 200 (chỗ cho Ory Kratos nối thẳng ở pha Ory). Chỗ cho kết nối nối thẳng mỗi instance = `max_connections` − 3 (superuser) − trần pooler: A 150 − 3 − 60 = 87; B 150 − 3 − 70 = 77 (sale lock 4 × (1 catalog compose + tối đa 2 pod catalog của `dev-hpa` + 1 catalog `pnpm dev`) = 16, migrate, test, `psql`); C 200 − 3 − 60 = 137. Đo bằng `pnpm dev:autoscale` (2000 VU): nút thắt là ghi WAL của Postgres (`LWLock WALWrite`), không phải số kết nối; commerce 30 chậm hơn commerce 20 (thêm kết nối chỉ thêm tranh chấp). `server_idle_timeout` giữ mặc định 600 s: đặt 60 s làm pool đóng giữa các đợt tải và PgBouncer mở lại từng kết nối một, đợt sau phải xếp hàng. PgBouncer ghi file mật khẩu (`userlist.txt`) lúc khởi động từ `SVC_DB_PASSWORD` (mọi role `svc_*`) và `OWNER_DB_PASSWORD` (`infra/pgbouncer/entrypoint.sh`): đổi `SVC_DB_PASSWORD` thì chỉ cần recreate container `pgbouncer`, không sửa file nào.
   - **Prod** (ba instance Cloud SQL, mỗi cái `max_connections=300`; C đặt 300 ngay từ đầu để pha Ory khỏi khởi động lại): khởi đầu theo role, kết nối thật qua pooler: A `svc_commerce` 150; B `svc_waitingroom` 100 + `svc_catalog` 60; C `svc_identity` 50 + `svc_ticketing` 40 + `svc_notification` 25 (115). Nối thẳng: A migrate / công cụ 10; B sale lock 4 × 6 pod catalog (HPA tối đa) = 24 + migrate / công cụ 10; C migrate / công cụ 10 và Ory Kratos 79 từ pha Ory. Còn dư: A superuser 3 + vận hành ~137; B ~100; C ~95. Pooler chia kết nối thật theo thời gian dùng, nên số thật cần thường nhỏ hơn nhiều so với tổng pool phía client; chỉnh lại sau k6 trên staging. Kích cỡ instance, cờ pooler: [gcp-setup.md](../../ops/runbooks/gcp-setup.md) mục 4.

Pool nhỏ của job (`WORKER_PG_MAX_CONNS`, `RISK_PG_MAX_CONNS`) vẫn là kết nối client thật sự: đừng hạ dưới batch của queue bận nhất (xem bảng commerce). Ví dụ cũ (2 replica mỗi dịch vụ: 198 + dự phòng) ở `.env.example`, mục pool của commerce.

### Số replica commerce (heartbeat)
Guard của commerce chia `holdRate` cho số replica khi Redis chết. Số này **không còn cố định theo `API_TASK_COUNT`**: mỗi replica ghi một dòng vào `commerce.instance_heartbeat` mỗi 5 giây và đếm các dòng thấy trong 15 giây gần nhất (`internal/commerce/instances`; mỗi câu lệnh là một autocommit, an toàn sau pooler). `Count()` chỉ đọc một biến nguyên tử, không bao giờ chạm DB trong đường nóng; chưa có số đếm hoặc số cuối cũ hơn 30 giây thì dùng `API_TASK_COUNT` (dự phòng, ≥ 1). Log INFO `commerce replicas` kèm `count` mỗi khi số đổi; WARN `commerce replica heartbeat failed` khi ghi / đếm lỗi. Dòng cũ hơn 1 giờ bị tác vụ `instances.cleanup` xoá. HPA tăng giảm replica nên không phải sửa cấu hình nào; `API_TASK_COUNT` chỉ cần đặt bằng số tối thiểu (prod-gcp: 2).

### Scale trên compose và graceful shutdown
- `docker-compose.yml` chạy **một replica** mỗi dịch vụ (máy dev 1 node). `docker-compose.scale.yml` là override: commerce ×3, queue-http ×2, queue-controller ×2, eventlog ×2. `pnpm full:up:scale` dựng stack đó; `pnpm e2e:chaos` và `pnpm e2e:scale` cần nó (chạy trên `pnpm full:up` thì các assert nhiều replica đỏ). Mọi lệnh compose khác phải mang cả hai `-f` (`-p dticket-full -f docker-compose.yml -f docker-compose.scale.yml --profile full …`), nếu không compose hạ stack về 1 replica.
- **SIGTERM (HPA thu nhỏ, rollout) và job đang chạy:** commerce, identity, catalog, ticketing, notification nhận SIGTERM: ngừng nhận request và huỷ context của job runner; `Runner.Run` chờ các handler đang chạy trả về (tối đa `terminationGracePeriodSeconds: 30`, sau đó SIGKILL). `jobs.Runner.process` ghi kết quả bằng `context.WithoutCancel`, nên: handler hoàn tất → job `done`; handler trả `jobs.ErrRetryAt` → `locked_until` được xoá và job chạy lại đúng giờ đó; handler trả lỗi thường vì bị ngắt (`ctx.Err() != nil`) → runner **không nhả claim** (log WARN `job interrupted by shutdown`), job chỉ chạy lại khi lease hết. Lease theo queue: `orders.cancel_show` 5 phút, `media.process` 2 phút, `tickets.issue` / `payment.query` / `payment.refund` / `email.send` 1 phút, `hold.expire` 30 giây. Riêng `orders.cancel_show` có xử lý ngắt: `blocked()` thấy `ctx.Err() != nil` thì trả `ErrRetryAt{+1 s}` (log WARN `run interrupted, rescheduled`, các đơn đã đóng vẫn đóng), nên **scale-down êm không trễ hoàn tiền 5 phút**. Kết quả: HPA thu nhỏ trễ job tối đa bằng lease của queue đó (hold.expire 30 s, tickets / thanh toán / e-mail 1 phút, cả đối với handler chưa xử lý ngắt), và không bao giờ mất job hay chạy trùng (mọi handler idempotent: [idempotency.md](idempotency.md)).
- **Chết cứng (SIGKILL, OOM, node bị thu hồi, quá 30 s grace):** không có bước nhả nào; job đang giữ claim chờ hết lease. Với `orders.cancel_show` đó là **tới 5 phút trễ hoàn tiền** (`orders/expire.go:52`, e2e scale đã đo và phục hồi đúng). Tác vụ định kỳ (`runner.Every`, `jobs.go` `runEvery`) và relay outbox nhả lease khi shutdown êm; chết cứng thì chờ hết lease (relay 10 s, tác vụ định kỳ `max(chu kỳ, 2 phút)`).

### HPA thật ở dev: overlay `dev-hpa` trên Kubernetes của OrbStack
- **Dựng / hạ:** `orb start k8s` (một lần; bật k8s làm OrbStack khởi động lại Docker engine, các container compose không có restart policy sẽ dừng: `docker start` lại tại chỗ, dữ liệu giữ nguyên), `pnpm full:up` đang chạy, rồi `pnpm dev:k8s:up`; `pnpm dev:k8s:smoke` đặt một đơn mock trọn vòng (PAID → vé phát hành); `pnpm dev:k8s:down` chỉ xoá namespace `dticket` trong k8s (không đụng compose, không đụng volume).
- **Pod nối tới compose** qua tên miền container của OrbStack, phân giải được trong cluster: `pgbouncer.dticket-full.orb.local:6432/<svc>` (DSN dịch vụ, `target_session_attrs=read-write`), `pg-wrcat.dticket-full.orb.local:5432/catalog` (`CATALOG_SALE_LOCK_DATABASE_URL`), `redis.dticket-full.orb.local:6379` (TLS), `kafka.dticket-full.orb.local:9094` (listener `K8S` thêm vào kafka của compose, SASL_SSL, cùng user; quảng bá đúng tên đó, đổi bằng `KAFKA_K8S_ADVERTISED`). Chứng chỉ server của devtls mang thêm ba tên `*.dticket-full.orb.local`; devtls tự cấp lại chứng chỉ server khi thiếu SAN (giữ CA), sau đó restart redis và recreate kafka (giữ volume).
- **Cổng:** gateway của dev-hpa ở `localhost:18080` (buyer), `18081` (backoffice), `14020` (api facade): Service `web-local` kiểu LoadBalancer (OrbStack mở cổng LoadBalancer trên localhost), chạy song song compose (8080 / 8081 / 4020).
- **HPA:** web 1–3, queue-http 1–4, commerce 1–4, identity / catalog / ticketing / notification 1–2, CPU 60 %; queue-controller 1, không HPA; scale-down chờ 60 s. metrics-server không có sẵn trong k3s của OrbStack: `up.sh` áp `deploy/k8s/addons/metrics-server` (v0.8.0, ghim digest, `--kubelet-insecure-tls`) khi thiếu Metrics API.
- **Secret** do `up.sh` tạo từ volume `keys` của dticket-full (cùng khoá ký với compose) và `.dev/tls/ca.pem` (ConfigMap `dticket-dev-ca`); không commit. gRPC chạy plaintext như compose (development).

## Cờ khởi động và rollback

Đọc lúc khởi động (đổi = khởi động lại), kiểm trong `LoadConfig`. **Từ GO-API-147 (mỗi dịch vụ một database) không còn chế độ rollback xuyên database nào**: mọi cờ cho phép một dịch vụ đọc hay chạy thay schema của dịch vụ khác đã bị gỡ, vì schema đó nay nằm ở database khác (thậm chí instance khác). Giá trị bị gỡ và lỗi khởi động của chúng: bảng ở [Database mỗi dịch vụ](#database-mỗi-dịch-vụ-go-api-147). Các biến sau vẫn được đọc nhưng **chỉ còn một giá trị hợp lệ** (mặc định), không phải công tắc để đổi:

| Biến | Dịch vụ | Giá trị duy nhất | Ý nghĩa |
|---|---|---|---|
| `CUSTOMER_SOURCE` | commerce | `projection` | khách đọc từ `commerce.customer_proj`, miss / cũ thì gọi gRPC `GetBuyerProfile` |
| `SALE_STATE_SOURCE` | commerce | `projection` | trạng thái bán đọc từ `commerce.sale_event` / `sale_show` |
| `GUARD_QUEUE_SOURCE` | commerce | `projection` | guard đọc `commerce.wr_queue` / `wr_revocation` |
| `IDENTITY_MODE` | commerce | `remote` | identity là dịch vụ riêng (queue dùng cùng tên với `mock` / `real`, nghĩa khác) |
| `TICKETING_MODE`, `NOTIFICATION_MODE` | commerce | `service` (`NOTIFICATION_MODE` nhận thêm `kafka`) | vé và e-mail do ticketing / notification làm, qua Kafka |
| `AVAILABILITY_SOURCE`, `WR_AVAILABILITY_SOURCE` | catalog, queue-controller | `projection` | số vé còn lại từ projection |
| `WR_ORDER_EVENTS` | queue-controller | `kafka` | carried từ consumer `waitingroom.orders` |
| `INVENTORY_ADMIN` | catalog | `grpc` | tồn kho do commerce phục vụ qua gRPC |

Không còn script `backend/migrations/ops/*.sql` (grant chéo schema): `TestDatabasesIsolated` kiểm không role nào `CONNECT` được database của dịch vụ khác.

## Rollback theo dịch vụ

Compose: project `dticket-full`, profile `full`; service `commerce` (không còn `api`). k8s: `replicas: 0` thay cho `--scale …=0`.

**Không còn "rollback sang commerce"**: ticketing, notification và identity không chạy được trong tiến trình commerce nữa (cần pool tới database của dịch vụ khác). Rollback bây giờ có hai loại, tách theo thứ bị hỏng.

**1. Code: image trước của đúng dịch vụ đó, cùng DSN.** Mỗi dịch vụ có database riêng, nên đưa một dịch vụ về image cũ không đụng dữ liệu của dịch vụ khác; không phải đổi DSN hay cờ nào.
- k8s: deploy tag image trước cho đúng Deployment (một `kubectl rollout undo deployment/<svc>` hoặc đặt lại tag).
- compose: chạy lại image của commit trước (cách ở [Rollback schema](#rollback-schema), mục "Chạy image của một commit cũ") chỉ cho service đó, `--no-deps`. Giới hạn: image **trước GO-API-147** đọc `DATABASE_URL` / database `dticket` và các schema chéo, nên không chạy được trên stack ba instance; về trước mốc đó là rollback dữ liệu (mục 2), không phải rollback image.
- Migration forward-only theo dịch vụ (chuỗi `migrations/<svc>/00002_*` trở đi) có Down: image cũ cần schema cũ thì chạy `migrate -service=<svc> -down-to=N` trước ([Rollback schema](#rollback-schema)). Baseline `00001` không có Down.

**Khi một dịch vụ chết hoặc phải gỡ** (không có đường thay thế trong commerce; sự kiện chờ trong outbox + Kafka, và việc bán vé không dừng):
- **ticketing:** vé chưa phát cho tới khi ticketing chạy lại (`order.paid` nằm trong topic 7 ngày và outbox của commerce; job `tickets.issue` chạy khi consumer bắt kịp). "Vé của tôi" / soát vé 5xx trong lúc đó.
- **notification:** e-mail vé chậm (`email.send` chờ job); `/v1/admin/emails*` do upstream `backup` của nginx chuyển sang commerce, commerce trả `503 SERVICE_UNAVAILABLE` + `Retry-After: 1` (`dticket_notification_backup_hits_total` tăng).
- **identity:** đăng nhập / `/v1/me` lỗi; commerce dùng `customer_proj` còn có, miss thì `503` (không bao giờ tạo đơn khi không biết trạng thái khách); queue không làm mới được tập khách bị khoá. Xoay khoá: [Deploy](#deploy).
- **catalog / queue:** commerce không phụ thuộc đồng bộ vào catalog (projection) và guard còn dấu `armed` + cfg Redis khi queue chết (xem [flows.md](flows.md#16-sự-kiện-giữa-các-dịch-vụ)). Khôi phục projection: `ops/runbooks/projection-rebuild.md`.

**2. Dữ liệu: nguồn khôi phục nằm ngoài database mới.**
- **Dev:** container legacy `postgres` (profile `legacy`, database `dticket`) **dừng, chỉ đọc (`default_transaction_read_only=on`), không bao giờ bị xoá**, cùng volume ẩn danh của nó; và bản sao lưu `.dev/backups/db-split-<UTC ts>/` (`globals.sql`, `dticket.dump`, `counts-before.json` ghi trước khi sao chép; `globals-final.sql`, `dticket-final-readonly.dump` ghi sau khi chuyển chỉ đọc, trước khi dừng container) do `tools/dev/db-split/split.sh` / `backup.sh` ghi. Hai thứ này là sàn: dữ liệu chưa mất. Rollback có thứ tự (dừng stack mới bằng `pnpm full:down`, nay là `stop` chứ không `down`, bật container legacy, chờ `pg_isready`, gỡ cờ chỉ đọc **từ database `postgres`**, xoá dấu `.dev/db-split/<project>.switched`, chạy compose của commit trước GO-API-147) nằm ở `tools/dev/db-split/README.md`, mục "Roll back" (nguồn đúng, có lệnh; không chép lại ở đây để khỏi lệch). **Dữ liệu ghi vào ba instance mới từ lúc cutover không có trong database legacy và mất khi rollback.** Sau khi stack mới đã nhận ghi: chỉ tiến lên, hoặc reset rồi sao chép lại (README "Re-run after a failure": ba database `pg-*` phải reset trước lần cutover sau). Không `docker compose down`, có hay không `-v` ([Reset DB dev](#reset-db-dev)).
- **Prod:** PITR **theo từng instance** (nhật ký 7 ngày, sao lưu 14 ngày): khôi phục database hỏng ra instance clone rồi đổi DSN trong Secret của đúng dịch vụ đó (chỉ database trên instance đó bị ảnh hưởng: A = commerce; B = waitingroom + catalog; C = identity, ticketing, notification). Chưa diễn tập trên GCP thật ([gcp-setup.md](../../ops/runbooks/gcp-setup.md), mục "Chưa kiểm"). Tạo mới từ đầu (prod chưa có dữ liệu): `-create-databases -service=all` rồi `-backfill-event-state`.
- **Không có rollback chéo database.** Sao chép giữa database (cutover) chỉ làm một lần, bằng công cụ có kiểm `-verify-copy`.

### Rollback schema

Lệnh (`cmd/migrate`, chế độ theo dịch vụ: các `<SVC>_OWNER_DATABASE_URL` đã đặt; mỗi bước in phiên bản `cũ → đích` và từng migration được Down, rồi thoát). Mỗi dịch vụ có chuỗi riêng `backend/migrations/<svc>/` trong database `<svc>`, bảng `<svc>.goose_db_version`: `00001_baseline.sql` (schema đúng bằng chuỗi legacy cũ, sinh bằng máy) rồi các migration tiến (hiện commerce có `00002_replica_identity`, `00003_payment_methods`; các dịch vụ khác chỉ baseline).

| Lệnh | Làm gì |
|---|---|
| `migrate -service=<svc> -down-to=N` | chuỗi của một dịch vụ về phiên bản N ≥ 1 (cần `<SVC>_OWNER_DATABASE_URL`) |
| `migrate -create-databases -service=all` | tạo database, role `svc_<svc>`, ACL (idempotent), rồi áp chuỗi; chạy mỗi lần deploy |

`-down-to` đòi đúng **một** dịch vụ (`-service=all` hay nhiều tên: exit 2), từ chối N lớn hơn phiên bản hiện tại, từ chối N = 0: baseline `Down` luôn `RAISE EXCEPTION 'the baseline is not reversible: drop the database'`. Về trước baseline thì bỏ cả database (`DROP DATABASE`) rồi tạo lại, không bao giờ bằng migration. `-down-service` bị từ chối ở chế độ này.

Chế độ monolith cũ (chỉ `DATABASE_URL`, deprecated, in cảnh báo; đặt cả hai nhóm biến thì exit 2) còn cho chuỗi legacy `backend/migrations/legacy/` (đóng băng, `TestLegacyChainFrozen`): dùng cho cutover và test tương đương, xoá ở ticket theo dõi sau cutover prod.

Cách chạy: dev `COMMERCE_OWNER_DATABASE_URL=postgres://dticket:dticket@localhost:5441/commerce go run ./backend/cmd/migrate -service=commerce -down-to=2` (`.env.example` có đủ sáu URL; `pnpm db:migrate` / `db:seed` tự đặt); compose `docker compose -p dticket-full -f docker-compose.yml -f docker-compose.scale.yml --profile full run --rm migrate <cờ>` (service `migrate` đã có tám DSN owner; cờ thay cho `-create-databases -service=all -seed -backfill-event-state` mặc định); k8s: Job `migrate` (`deploy/k8s/base/jobs/migrate.yaml`, args `-create-databases -service=all -backfill-event-state`, Secret `dticket-migrate`).

Cờ cho cutover dev (`tools/dev/db-split/`, mỗi cờ chạy riêng, `-service` thu hẹp; cần `LEGACY_DATABASE_URL` cho monolith cũ, chỉ đọc): `-schema-scratch` (dựng `split_check_<svc>` ở baseline), `-verify-schema=DIR` (so `pg_dump --schema-only` của schema legacy với của baseline, JSON, exit 1 nếu lệch), `-verify-copy` (so số dòng, checksum, sequence và bất biến miền, JSON, exit 1 nếu lệch). Ngoài ra `-backfill-event-state` (catalog pool từ `CATALOG_OWNER_DATABASE_URL`, commerce pool từ `COMMERCE_OWNER_DATABASE_URL`) và `-seed` (chỉ `APP_ENV` development / test; `seed/<svc>.sql` cho từng database).

Chạy image của một commit cũ (compose): worktree của commit đó, cùng project `dticket-full` (cùng volume, cùng mạng, nên tên `pgbouncer`, `kafka`, `identity`… vẫn trỏ đúng), chỉ dựng các service được nêu, không kéo phụ thuộc (`--no-deps`: không chạy lại `migrate` của bản cũ):
```sh
git worktree add ../dticket-<commit> <commit>
docker compose -f ../dticket-<commit>/docker-compose.yml --project-directory ../dticket-<commit> -p dticket-full --profile full up -d --no-deps --build <service…>
```
Chỉ dùng cho commit **từ GO-API-147 trở đi** (cùng ba instance và DSN). Image có tag `:local` giống HEAD nên bị ghi đè; quay lại HEAD: ở gốc repo HEAD `docker compose -p dticket-full -f docker-compose.yml -f docker-compose.scale.yml --profile full up -d --build` (chạy `migrate` Up lại, dựng lại mọi image; **không** `--remove-orphans`: container legacy `postgres` thuộc một service ở profile bị tắt, và chưa kiểm compose có coi nó là mồ côi và xoá nó hay không, nên bỏ cờ cho chắc), rồi `git worktree remove ../dticket-<commit>`. k8s: deploy tag image của commit đó cho đúng các Deployment được nêu.

Các hướng dẫn rollback chuỗi legacy kiểu "về trước GO-API-89 / GO-API-91" (Down 00026 / 00029, `-down-service`) **đã gỡ cùng GO-API-147**: image trước các mốc đó không chạy được trên database mới, và schema legacy chỉ còn trong `backend/migrations/legacy/` cho test và cutover.

## Deploy

Thứ tự bắt buộc, rút từ các task (các mốc 00024…00029 trong mục 2 và 6 là lịch sử của chuỗi legacy, đã nằm trong baseline; compose làm sẵn bằng one-shot `migrate` trước các dịch vụ; k8s: Job `migrate`, Job `kafkatopics`, rồi rollout):

1. **`kafkatopics ensure`** trước bất kỳ dịch vụ nào dùng topic mới (compose `run --build --rm kafka-init`; thiếu `--build` thì image cũ không biết topic mới).
2. **Dừng bản cũ ghi vào bảng sắp chuyển trước migration:** `api` cũ trước 00024, 00025, 00026 (Task 10–12); queue (http, controller) và commerce cũ trước 00029 (Task 14). Image trước GO-API-89 không chạy được trên schema sau 00026; image trước GO-API-91 không chạy được sau 00029.
3. **Migration** (`cmd/migrate -create-databases -service=all`: tạo database / role / ACL rồi áp chuỗi của từng dịch vụ trên DSN owner của nó), rồi `-backfill-event-state` (idempotent). Job k8s `migrate` làm cả ba (`args: -create-databases -service=all -backfill-event-state`).
4. **identity trước commerce** (Task 8), **commerce trước queue-controller** (Task 13: mọi `order.created` từ đó mang `eventId` / `holdExpiresAt`; đơn do commerce cũ tạo sau lúc migration chép sẽ không được tính là carried tới khi hold hết hạn, ≤ 10 phút).
5. Lần chạy đầu của group `waitingroom.orders` chỉ đọc 30 phút gần nhất (`WR_ORDER_EVENTS_LOOKBACK`), không đọc lại 7 ngày.
6. **Deploy cuốn chiếu:** bản cũ và mới không được cùng chạy qua một ranh giới schema. Đã biết: api cũ (Task 9) có thể biến job huỷ được xếp lại thành no-op; api cũ ghi loại vé thì `hideAbsent` của bản mới ẩn nó; api cũ ghi `public.email_message` thì bản ghi vào DLQ `notification`. Luôn dừng bản cũ trước.
7. Xoay khoá ký identity: công bố khoá mới trong JWKS trước khi ký (cooldown refetch 30 s của bên verify).
8. **(lịch sử, chuỗi legacy `ticketing/00007`; nay nằm trong baseline) group `ticketing.show-schedule`** (fix wave sau GO-API-104): migration chỉ tạo bảng mới. Lần chạy đầu của group đọc `dticket.catalog.event-state.v1` từ đầu (compact) nên mọi suất có dòng sau vài giây; trước đó "Vé của tôi" và hạn thiết bị dùng giờ trong snapshot đơn như cũ. Kiểm: `SELECT count(*) FROM ticketing.show_schedule` ≈ số suất của catalog, lag group về 0.
9. **(lịch sử, chuỗi legacy `commerce/00010` / `00011`, GO-API-127; nay nằm trong baseline; nguyên tắc vẫn đúng với migration tiến sau này) chạy migration trước khi rollout commerce mới.** Code mới ghi vào `commerce.payment_gateway_health`, các cột `handback_since` và dùng các index mới; image cũ chạy được trên schema mới (chỉ thêm, không đổi). `00011` chạy không trong transaction và dựng index `pa_handed_back` bằng `CONCURRENTLY`: thanh toán vẫn ghi được trong lúc dựng.

### Cửa sổ deploy ticketing 00004 (lịch sử)

Lịch sử của chuỗi legacy (nay nằm trong baseline, không còn xảy ra trên database mới); bài học áp cho mọi migration tiến viết lại cả bảng. `migrations/legacy/ticketing/00004_ticket_model.sql` thêm cột có `DEFAULT nextval(...)` (viết lại cả bảng `ticketing.ticket`) và chạy `UPDATE issued_at` trên mọi dòng, **dưới ACCESS EXCLUSIVE** trong một transaction (`lock_timeout` 2 s chỉ áp cho lúc chờ khoá, không cho lúc chạy). Trong lúc đó mọi đọc / ghi `ticket` chờ: phát vé, hoàn tiền (void), "Vé của tôi". Ở quy mô hiện tại (vài chục nghìn vé) là vài giây. Với bảng hàng triệu dòng: chạy trong cửa sổ bảo trì ngoài giờ bán và **không trùng ngày diễn**, đo thời gian trên bản sao dữ liệu trước; nếu quá dài thì tách thành ADD COLUMN không default + backfill theo lô + SET DEFAULT.

## Job và tác vụ định kỳ

Tác vụ định kỳ lease bằng `max(period, 2 phút)` trừ khi dùng `EveryMax`; hết lease thì context bị huỷ. Với N instance, một tác vụ có thể chạy tối đa N lần mỗi chu kỳ, nên hàm phải idempotent. Job được claim `FOR UPDATE SKIP LOCKED`, chạy trên pool worker của dịch vụ đó, bảng `job` của schema đó.

| Dịch vụ | Tên | Loại | Lease / batch | Lịch | Đăng ký ở |
|---|---|---|---|---|---|
| commerce | `hold.expire` | job | 30 s / 8 | hết hạn + 2 s | `orders/expire.go` |
| commerce | `payment.query` | job | 60 s / 8 | +2m, +5m, +15m, +60m, rồi mỗi giờ tới +24h (rải trong 5 phút) | `payments/query.go` |
| commerce | `payments.unconfirmed` | định kỳ | – | 5 phút | `payments/unconfirmed.go` |
| commerce | `payments.gateway_alerts` | định kỳ | – | 1 phút: đóng `GATEWAY_API_DOWN` / `GATEWAY_NO_WORKER` khi đủ điều kiện, xoá số đếm cổng cũ hơn 1 giờ | `payments/gateway_health.go` |
| commerce | `refund.execute` | job | 60 s / 4 | khi có refund | `payments/query.go` |
| commerce | `orders.cancel_show` | job | 5 phút / 4 | khi lệnh huỷ (cùng tx, dedupe `cancel:<showId>`); lỗi → lùi lịch, không bao giờ bỏ | `orders/cancel_show.go` |
| commerce | `inventory.sweeper` | định kỳ | – | 30 s | `orders/expire.go` |
| commerce | `inventory.availability` | định kỳ (`EveryMax`) | – | 500 ms | `inventory/availability` |
| commerce | `payments.reconcile` | định kỳ (`EveryMax` lease 1 giờ) | – | mỗi giờ, chỉ thực sự chạy 03:00–09:00 VN, một lần mỗi ngày | `payments/reconcile.go` |
| commerce | `inventory.invariants` | định kỳ | – | 1 giờ | `payments/reconcile.go` |
| commerce | `idempotency.cleanup`, `risk.cleanup`, `guard.revocation.cleanup`, `outbox.cleanup` | định kỳ | – | 1 giờ | `commerce/app/app.go` |
| catalog | `media.process` | job | 2 phút / 1 | sau complete | `media/media.go` |
| catalog | `media.abandoned` | định kỳ | – | 1 giờ | `media/media.go` |
| catalog | `catalog.projection.drift` | định kỳ | – | 60 s | `catalogadmin/drift.go` |
| catalog | `outbox.cleanup` | định kỳ | – | 1 giờ | `cmd/catalog` |
| identity | dọn outbox | vòng lặp | – | 1 giờ | `cmd/identity` |
| ticketing | `tickets.issue` | job | 60 s / 4 | từ consumer `order.paid` | `tickets/issue.go` |
| ticketing | `tickets.retention`, `outbox.cleanup` | định kỳ | – | 1 giờ | `tickets/run.go` |
| ticketing | `tickets.sign_missing` | định kỳ | – | 60 s (lease; batch 500) | `tickets/backfill.go` |
| notification | `email.send` | job | 60 s / 4 | từ consumer `tickets.issued`; thử lại +1 / 5 / 15 phút / 1 giờ, tối đa 5 lần (chịu được SMTP chết cỡ một giờ) | `mail/service.go` |
| notification | `outbox.cleanup` | định kỳ | – | 1 giờ | `notification/run.go` |
| mọi dịch vụ có outbox | relay | lease `outbox.relay` | 10 s | liên tục | `platform/outboxrelay` |
| queue-controller | dọn `carried_order` | vòng lặp | – | 1 giờ | `cmd/queue` |

Ghi chú:
- **`email.send`:** giao ít nhất một lần (chết giữa lúc SMTP nhận và lúc ghi `SENT` thì có thể gửi hai lần). Lỗi vĩnh viễn (5xx, địa chỉ hỏng) thành `FAILED` ngay. Mail `FAILED` không tự gửi lại, phải bấm "Gửi lại" ở backoffice.
- **Job hết lượt thử:** job chạy quá `max_attempts` bị đánh dấu xong kèm `last_error`. Job làm sập tiến trình nhiều lần thì bị đánh dấu "max attempts exceeded (crashed)".
- Ghi admin của catalog luôn khoá `sale_event` FOR UPDATE qua push; dưới luồng hold dày có thể chờ tới 5 s rồi `ADMIN_BUSY_RETRY` (bấm lại).

## Số liệu và cảnh báo

Mỗi dịch vụ phục vụ `/metrics` (Prometheus), `/healthz`, `/readyz` trên cổng nội bộ ([architecture.md](architecture.md#cổng)); không bao giờ qua gateway. `/readyz` chỉ đỏ khi PG chết; Redis và Kafka chỉ được báo.

### Metric chính
| Metric | Nhãn | Ở đâu | Nghĩa |
|---|---|---|---|
| `dticket_eventlog_lag_records` | `topic`, `partition` | eventlog | bản ghi chưa lưu và commit (high watermark − offset đã commit, ở lần fetch gần nhất); tăng đều = ClickHouse hoặc eventlog có vấn đề ([runbook](../../ops/runbooks/eventlog.md)) |
| `dticket_eventlog_insert_errors_total` | – | eventlog | lần insert ClickHouse lỗi (được thử lại, chưa commit offset) |
| `dticket_eventlog_insert_stuck_seconds` | – | eventlog | giây kể từ khi bản ghi cũ nhất member đang giữ được poll mà chưa ghi được (0: không giữ gì; bình thường < 1–2 s). **Cảnh báo gợi ý:** `max(dticket_eventlog_insert_stuck_seconds) > 60` trong 2 phút → P2 (kho log đứng; bán vé không ảnh hưởng); kèm `absent(dticket_eventlog_insert_stuck_seconds)` 5 phút → eventlog không chạy. Cùng lúc eventlog ghi log ERROR `eventlog cannot store its batch` (`alert=P2`), mỗi phút một dòng |
| `dticket_eventlog_rejected_total` | `topic`, `reason` | eventlog | bản ghi vào `eventlog.rejected` thay vì `events`: `not_json` / `schema_mismatch` / `time_out_of_range` (lúc giải mã), `store_refused` (ClickHouse từ chối đúng dòng đó, đã kiểm chứng), `payload_omitted`. **Cảnh báo gợi ý:** `increase(dticket_eventlog_rejected_total{reason="store_refused"}[10m]) > 0` → P2 (bug ở decode / schema, cần xem và nạp lại tay) |
| `dticket_eventlog_rows_inserted_total`, `dticket_eventlog_batch_seconds` | `topic` / – | eventlog | dòng đã ghi; thời gian một lần insert |
| `dticket_auditlog_dropped_total` | `reason` | commerce, queue-http, identity | bản ghi audit bị bỏ: `queue_full` (flusher không kịp), `kafka` (broker không nhận trong 15 s hoặc bộ đệm client đầy), `encode`, `too_large`, `shutdown`, `panic`, `limit_capped` (bản ghi `limit` vượt 50 / giây của một luật: có đợt từ chối dồn dập, xem bản ghi `limit` còn lại để biết ai). Bình thường 0. **Cảnh báo gợi ý:** `increase(dticket_auditlog_dropped_total[10m]) > 0` → P3 (mất dữ liệu truy vết, bán vé không ảnh hưởng) |
| `dticket_auditlog_emitted_total`, `dticket_auditlog_produced_total`, `dticket_auditlog_queue_length` | – | commerce, queue-http, identity | bản ghi đã vào hàng đợi / đã được broker xác nhận / đang chờ mã hoá |
| `dticket_outbox_pending` | `schema` | leader relay | dòng chưa gửi (đã có route, chưa park) |
| `dticket_pg_pool_acquired_conns`, `_idle_conns`, `_total_conns`, `_max_conns` | `db`, `pg_instance`, `pool` | mọi dịch vụ có pool | gauge của pool pgx (`pgxpool.Stat`, đọc lúc scrape). `db` là database mà `VerifyDatabase` đã xác nhận, `pg_instance` là `PG_INSTANCE` (trống: `unknown`; không tên `instance` vì Prometheus dùng nhãn đó cho target), `pool` là tên pool trong dịch vụ: `main` (identity, ticketing, notification, queue), `request` / `worker` / `risk` (commerce), `request` / `worker` / `sale_lock` (catalog). Dùng `acquired / max` cho cảnh báo "kết nối gần hết" |
| `dticket_pg_pool_acquire_total`, `dticket_pg_pool_acquire_duration_seconds_total`, `dticket_pg_pool_empty_acquire_total` | `db`, `pg_instance`, `pool` | như trên | counter: số lần lấy kết nối, tổng giây chờ, số lần phải chờ vì không còn kết nối rảnh. `rate(duration) / rate(acquire)` là thời gian chờ pool trung bình; `rate(empty_acquire) > 0` kéo dài là pool quá nhỏ hoặc pooler chậm |
| `dticket_outbox_oldest_pending_seconds` | `schema` | leader relay | tuổi dòng chưa gửi cũ nhất (0 khi không có) |
| `dticket_outbox_parked` | `schema` | leader relay | dòng broker từ chối vĩnh viễn (key bị dừng) |
| `dticket_outbox_unrouted` | `schema` | leader relay | dòng loại chưa có route |
| `dticket_relay_published_total` | `topic` | relay | bản ghi đã gửi |
| `dticket_kafka_consumer_blocked` | `group` | consumer chặn | 1 khi một partition không qua được bản ghi lỗi |
| `dticket_kafka_dlq_total` | `group` | consumer có DLQ | bản ghi đã chuyển vào DLQ |
| `dticket_kafka_consumer_retries_total` | `group` | consumer | lần gọi handler lỗi được thử lại |
| `dticket_projection_drift` | – | catalog | sự kiện commerce vẫn chưa áp version đã commit sau khi đẩy lại |
| `dticket_projection_drift_check_failures_total` | – | catalog | lần job drift không đọc được commerce |
| `dticket_projection_sale_state_drift` | – | catalog | sự kiện có trạng thái bán (ngừng, huỷ, suất huỷ) khác giữa commerce và catalog sau khi hội tụ (catalog đi trước commerce: không tự sửa) |
| `dticket_customer_proj_fallback_total` | `reason` (`miss`, `stale`) | commerce | đơn phải hỏi identity |
| `dticket_customer_proj_fallback_errors_total` | – | commerce | fallback lỗi → 503 cho người mua |
| `dticket_wr_auto_hard_paused` | – | queue-controller | số hàng chờ (leader ở pod này) đang bị controller tự `hardPause` (PG không ghi được / ticket writer trễ), chờ tự tiếp tục. **Cảnh báo gợi ý:** `max(dticket_wr_auto_hard_paused) > 0` quá 5 phút → P1 (xem runbook dưới) |
| `dticket_wr_auto_resume_total` | – | queue-controller | lần controller tự gỡ `hardPause` của chính nó (audit `WR_AUTO_RESUME`) |
| `dticket_guard_gate_from_cfg_total` | – | commerce | guard lấy cổng từ cfg Redis / dấu armed vì projection chưa thấy |
| `dticket_order_snapshot_incomplete_total` | – | commerce | `order.paid` thiếu thông tin hiển thị |
| `dticket_notification_backup_hits_total` | – | commerce | request e-mail admin rơi vào backup khi notification chết |
| `dticket_ticketing_stale_order_event_total` | – | ticketing | sự kiện đơn cũ hơn `order_state` (bỏ) |
| `dticket_payment_unconfirmed_total{provider}` | – | commerce | số incident `PAYMENT_UNCONFIRMED` đã mở, theo cổng (có thể đã trừ tiền khách mà đơn hết hạn) |
| `dticket_payment_job_handbacks_total{op}` | – | commerce | job `payment.query` / `refund.execute` bị một pod thiếu cổng trả lại; `op` = `<CỔNG>.query`, `.refund` |
| `dticket_payment_gateway_errors_total{op}` | – | commerce | lần gọi cổng của worker bị lỗi; `op` = `<CỔNG>.query`, `.refund`, `.query_refund` |
| `dticket_inventory_check_violations_total`, `dticket_reconcile_violations_total`, `dticket_ipn_signature_invalid_total`, `dticket_risk_eval_dropped_total`, `dticket_ratelimit_fail_open_total` | – | commerce | các bộ đếm trước đây chỉ nằm trong bộ nhớ |

Lag của consumer group không có metric phía ứng dụng: lấy từ exporter phía broker, hoặc `kafka-consumer-groups.sh --describe --group <g>`.

### Rule cảnh báo
| Điều kiện | Mức | Runbook |
|---|---|---|
| `dticket_outbox_oldest_pending_seconds > 5` trong 1 phút | P2; `{schema="waitingroom"}` **P1** (guard dựa vào cfg / dấu armed) | `ops/runbooks/relay-backlog.md` |
| `absent(dticket_outbox_oldest_pending_seconds{schema=…})` cho `commerce`, `catalog`, `identity`, `ticketing`, `waitingroom` quá 1 phút (không leader relay nào sống: series biến mất) | P2 | relay-backlog |
| `dticket_outbox_parked > 0` | P1 | relay-backlog |
| `dticket_outbox_unrouted > 0` | P3 | relay-backlog |
| `dticket_kafka_consumer_blocked == 1` | P1 | `ops/runbooks/projection-rebuild.md` |
| `increase(dticket_kafka_dlq_total[5m]) > 0` | P2 (nên P1 cho `ticketing`, `notification`) | `ops/runbooks/dlq-replay.md` |
| `dticket_projection_drift > 0` trong 5 phút | P1 | projection-rebuild |
| `increase(dticket_projection_drift_check_failures_total[10m]) > 0` | P1 | projection-rebuild |
| `dticket_projection_sale_state_drift > 0` (và log `sale state differs between commerce and catalog`, kể cả khi đã hội tụ) | P1 | projection-rebuild |
| lag group (broker) > 0 quá 30 s cho `commerce.wr-projection`, `commerce.catalog-projection`, `waitingroom.event-state`, `ticketing.show-schedule` | P1 | projection-rebuild |
| `sum(rate(dticket_customer_proj_fallback_total[5m]))` vượt 0,1 % số đơn (k6 mục tiêu < 0,1 % số hold) | P3 | lag `commerce.customer-projection`, relay `identity` |
| `increase(dticket_customer_proj_fallback_errors_total[5m]) > 0` | P2 | identity / gRPC |
| `increase(dticket_guard_gate_from_cfg_total[5m]) > 0` | P3 | projection `wr_queue` chậm: relay `waitingroom`, `commerce.wr-projection` |
| `dticket_notification_backup_hits_total` tăng | P2 | rollback notification |
| `increase(dticket_order_snapshot_incomplete_total[1h]) > 0` | P3 | drift / projection bán |
| Kafka không trả lời, mọi schema tồn cùng lúc | P1 | `ops/runbooks/kafka-outage.md` |
| log ERROR `alert=P1` "gateway merchant API is failing" (incident `GATEWAY_API_DOWN`, một cho mỗi cổng). Mở khi, trong 5 phút gần nhất, mọi pod commerce cộng lại có **ít nhất 5 lần gọi cổng lỗi và không lần nào thành công**. Đóng khi, trong 5 phút gần nhất, có **ít nhất 1 lần thành công và không lần nào lỗi**. Số đếm dùng chung qua bảng `commerce.payment_gateway_health` | P1 | `ops/runbooks/payments.md` mục 5 |
| log ERROR `alert=P1` "no running worker has this gateway" (incident `GATEWAY_NO_WORKER`, một cho mỗi cổng). Mở khi một job tra cứu hoặc một refund bị trả lại suốt 30 phút. Đóng khi không còn lượt thanh toán hay refund nào của cổng đó đang bị trả lại | P1 | `ops/runbooks/payments.md` mục 6 |
| `increase(dticket_payment_unconfirmed_total{provider=…}[15m]) >= 5` | P1 | `ops/runbooks/payments.md` mục 1 |
| `increase(dticket_payment_unconfirmed_total{provider=…}[15m]) > 0` | P2 | `ops/runbooks/payments.md` mục 1 |
| `rate(dticket_payment_gateway_errors_total[5m]) > 0` kéo dài 15 phút | P2 | `ops/runbooks/payments.md` mục 5 |
| `increase(dticket_payment_job_handbacks_total[10m]) > 0` | P3 | `ops/runbooks/payments.md` mục 6 |

Không có bộ đếm "số đơn tạo" ở commerce, nên tỷ lệ fallback / đơn phải lấy mẫu số từ nơi khác (log truy cập gateway cho `POST /v1/me/orders` 201, hoặc `dticket_relay_published_total{topic="dticket.commerce.order.v1"}` làm cận trên).

### Log `alert=P1`
Ngoài metric, đặt rule trên log ERROR có `alert=P1` (điều kiện go-live): vi phạm bất biến, lỗi kéo dài của job `orders.cancel_show`, refund kẹt, partition bị chặn, bản ghi vào DLQ, dòng outbox bị park, job drift không đọc được commerce, `tickets.issue` không có đơn, và (vé / soát vé) **hoàn tiền một vé đã vào cổng** ("refund of a checked-in ticket", vé giữ CHECKED_IN), **vé CHECKED_IN bị void do huỷ suất** (SHOW_CANCELLED), **payload hoàn tiền không giải mã được** ("refund applied to order_state but its tickets not voided; void them by hand"), phát hoặc ký vé thất bại (không ký được thì vé không được lưu). **API của cổng thanh toán lỗi liên tục** (`GATEWAY_API_DOWN`) và **không pod nào có cổng** (`GATEWAY_NO_WORKER`), mỗi loại tối đa một incident đang mở cho mỗi cổng. Một lượt thanh toán chưa xác nhận (`PAYMENT_UNCONFIRMED`) chỉ là ticket: log WARN `alert=P3`, đếm theo cổng ở `dticket_payment_unconfirmed_total{provider}`. Ngoài ra có `payment_incident` (ví dụ `SIGNATURE_FAILURE_BURST` khi có hơn 10 chữ ký sai trong 5 phút, `REFUND_STALLED` với log `alert=P2`).

## Runbook

**Hàng chờ tự tạm dừng (`WR_AUTO_HARD_PAUSE`, GO-API-136).** Khi PG không ghi được ≥ 30 s (`reason` `PG_UNWRITABLE`) hoặc ticket writer trễ > 30 s (`WRITER_LAG`), leader controller đặt `hardPause`: không ai được gọi, không ai mất chỗ, trang chờ báo "tạm dừng do sự cố kỹ thuật, sẽ tự tiếp tục". Khi nguyên nhân khoẻ liên tục `WR_AUTO_RESUME_HEALTHY_S` (60 s; mỗi tick: một lệnh ghi PG thành công, không lệnh PG nào lỗi, lag ≤ 30 s; một tick lỗi là đếm lại), leader tự gỡ đúng như `resume` của admin (đặt `hard_pause_cleared_at`, trạng thái giữ nguyên) và ghi audit `WR_AUTO_RESUME`. Tab "Phòng chờ" của backoffice hiện dòng trạng thái ("Tạm dừng — chờ Postgres ổn định, tự tiếp tục lúc HH:MM:SS", "Mất kết nối Postgres", …) và nút **Tiếp tục gọi số** (`resume`; `409 CAUSE_PERSISTS` khi writer còn trễ, xác nhận để ép). `hard-pause` do admin bấm (`hard_pause_auto = false`, kể cả khi đè lên một lần tự dừng) **không bao giờ** tự gỡ: phải bấm tiếp tục. Lag là của các ticket writer còn sống: writer nào không báo trong 30 s (chết, scale xuống) bị bỏ qua, tức tính như lag 0, cho cả lần tự dừng lẫn lần tự tiếp tục; mọi writer cùng chết thì lag = 0 và hàng chờ vẫn tự tiếp tục khi PG khoẻ. `hard-pause` không được phép từ `DRAINING`, nên muốn chặn tự tiếp tục cho một hàng chờ đang `DRAINING` thì cách duy nhất là `WR_AUTO_RESUME_HEALTHY_S=0` cho queue-controller (tắt cho mọi hàng chờ; gỡ tay bằng `resume`). Kẹt quá vài phút sau khi PG đã ổn: xem log controller `auto-resume:` và `GET /admin/v1/waiting-room/sessions/{id}` → `health` (`pg: unknown` = không leader nào đang tick).

- `ops/runbooks/gate-day.md`: ngày diễn có soát vé: enroll / bootstrap thiết bị, offline, thu hồi máy mất, xuất CSV, giới hạn đã biết.
- `ops/runbooks/relay-backlog.md`: outbox tồn đọng, dòng park, loại chưa route.
- `ops/runbooks/dlq-replay.md`: bản ghi vào DLQ và phát lại.
- `ops/runbooks/projection-rebuild.md`: consumer bị chặn, drift catalog ↔ commerce, dựng lại projection.
- `ops/runbooks/kafka-outage.md`: Kafka chết, broker mất dữ liệu.
- `ops/runbooks/waiting-room-local.md`: vận hành phòng chờ ở máy dev (dựng stack theo các dịch vụ sau khi tách).
- `ops/runbooks/eventlog.md`: kho log sự kiện (ClickHouse + eventlog): lag, insert lỗi, bản ghi bị từ chối, reset kho và đọc lại, kiểm không mất dữ liệu.
- `ops/runbooks/payments.md`: mất IPN (`PAYMENT_UNCONFIRMED`), hoàn tiền kẹt (`REFUND_STALLED`, `MANUAL_REQUIRED`), trả hai lần (`DUPLICATE_PAYMENT`), duyệt refund lệch số tiền (`AMOUNT_MISMATCH`), API cổng chết, cách phát lại một kết quả thanh toán.

## Khoảng trống đã biết

Những điểm người vận hành phải biết (từ các minor để lại của plan tách; danh sách đầy đủ ở nhật ký SDD):
- **Hold p95 chỉ đo trên laptop.** Gate 50 ms của k6 `wr-checkout` được chấp nhận bằng ruling (Task 9, 10, 12, 14: so A/B với base vì nhiễu máy, base cũng vượt 50 ms trên cùng máy). Phải đo lại trên host staging ở Task 17 với mục tiêu tuyệt đối p95 ≤ 50 ms. Nguy cơ: tải nền của catalog trên PG dùng chung làm chậm hold.
- **Gauge pool: chưa có alert thật.** Series `dticket_pg_pool_*` đã xuất (mục [Metric chính](#metric-chính)) nhưng chưa có rule Prometheus / Cloud Monitoring nào trong repo dùng chúng; rule "kết nối > 80 %" và "pooler wait" của spec §8 còn phải viết ở bước dựng giám sát prod.
- **Ticket theo dõi sau cutover prod:** xoá `backend/migrations/legacy/` (chuỗi legacy, test chuyển dữ liệu, chế độ monolith của `cmd/migrate`, `LEGACY_DATABASE_URL`, `-verify-copy`), profile compose `legacy` và instance Cloud SQL cũ sau bản dump lưu trữ cuối. Chưa làm.
- **Thứ tự deploy** (mục [Deploy](#deploy)) là bắt buộc, không có kiểm tự động: chạy commerce cũ song song bản mới, hay queue-controller mới trước commerce mới, làm sai carried / job huỷ.
- **Bật cổng khi queue-controller chết:** dấu `armed` giữ cổng đóng (503) tới khi controller sống lại. Tắt cổng mà xoá dấu lỗi (chỉ WARN) → sự kiện còn bị gác tới khi projection thấy ENDED. Redis chết **và** projection chậm cùng lúc → guard chỉ còn projection (lỗi kép, mở được).
- **Lượt thu hồi khách cũ hơn 7 ngày** của một phiên còn sống không dựng lại được từ topic (`revocation` giữ 7 ngày).
- **Chaos CH-15** (mở bán lớn, Lua `assign_open` quá 3 s) vẫn `fixme`: cần ~10^5 người trong prequeue. Lần `pnpm e2e:chaos` trọn vẹn ở GO-API-94: 20 pass, CH-15 skip.
- **Dev:** `identity.DevPhone` (`+849` + 8 chữ số từ id) đụng nhau khi có ~10 000 khách dev (CH-10 từng 500 `customer_phone_key`); chỉ ở dev, reset DB khi gặp.
- `API_TASK_COUNT` chỉ còn là giá trị dự phòng của số replica commerce (số thật do heartbeat Postgres đếm, 15 s); nếu heartbeat không ghi / đọc được quá 30 s thì guard chia `holdRate` theo giá trị này.
- Job đang chạy khi pod bị giết cứng (SIGKILL, OOM, node thu hồi) chờ hết lease mới được nhận lại: `orders.cancel_show` tới 5 phút (hoàn tiền huỷ suất trễ tương ứng). Scale-down êm không bị trễ này ([Scale trên compose và graceful shutdown](#scale-trên-compose-và-graceful-shutdown)).
- Mock cổng thanh toán của dev giữ trạng thái hoàn tiền theo từng tiến trình, nên chaos / scale không chứng minh được việc gọi hoàn tiền lại sau khi pod chết không gọi cổng hai lần (GO-API-117): chỉ có ràng buộc DB `refund_auto_uq` và đọc code; phải kiểm trên sandbox thật ([gcp-setup.md](../../ops/runbooks/gcp-setup.md#11-kiểm-sau-khi-dựng)).
- k8s base: tag image `latest`, `resources` là giá trị giữ chỗ, Secret `dticket-migrate` có thể cần `SVC_DB_PASSWORD`.
- Log gRPC INFO mỗi lần gọi (`ListLockedCustomers` mỗi 2 s mỗi replica queue) gây ồn log.
- `cancelFails` của job huỷ đếm theo tiến trình và không giới hạn; `risk.Action` giữ khoá `risk_flag` trong lúc gọi gRPC (≤ 6 s).
- Đổi tên / tỉnh của venue chỉ qua `PATCH /v1/admin/venues/{id}` (phát lại state của các sự kiện chưa ENDED có suất ở đó). Sửa `catalog.venue` bằng SQL thì snapshot (và vé / e-mail) giữ giá trị cũ tới lần ghi admin kế tiếp.

## Vé QR và soát vé: vận hành

- **Khoá ký:** tạo cặp Ed25519 (`cmd/keys` hoặc `pnpm keys:dev` cho dev), đặt `TICKET_SIGNING_KEYS` + `TICKET_SIGNING_ACTIVE_KID` vào Secret của ticketing. Xoay: thêm kid mới vào `TICKET_SIGNING_KEYS` giữ khoá cũ (cũ thành `RETIRED`, vé cũ vẫn verify), đổi `ACTIVE_KID`, khởi động lại. Thiết bị nhận khoá mới ở lần `sync` kế tiếp. Không có job phát lại vé theo kid (hoãn).
- **Cổng và route:** ticketing public `:4024`, nội bộ `:9124`; gateway `^~ /v1/me/tickets`, `^~ /v1/checkin/`, `/checkin/` (PWA); backoffice `~ ^/v1/admin/(shows/[^/]+/(checkin|attendees)|checkin/)`. Giới hạn `/v1/checkin/enroll` chỉ ở nginx (10 r/phút/IP): sau LB phải đặt `real_ip` đúng, và nhiều máy sau một NAT của sân (cùng IP) có thể bị 429, thử lại sau 60 s.
- **Cờ:** `STAFF_AUTH_MODE` (`mock` chỉ dev/test), `WEB_BASE_URL` (notification; mail vé), không có cờ riêng cho soát vé. 
- **Build web prod:** image web phải build **không** có `VITE_CHECKIN_TEST_HOOK` (và không dùng `pnpm pages:build`, vốn bật cờ cho image compose): `apps/web/Dockerfile --build-arg BUILD_MODE=prod` (`pnpm pages:build:prod`), build dừng nếu bundle còn `__dtScan` ([web (đọc lúc build)](#web-đọc-lúc-build)).
- **Thu hồi / mất máy:** admin → tab "Soát vé" → Thu hồi. Máy nhận `DEVICE_REVOKED` ở lần gọi kế (cần online), gửi hết scan chưa gửi (server giữ ở `checkin_scan_rejected`, reason `DEVICE_REVOKED`, xét tay) rồi mới xoá dữ liệu; chưa gửi được thì giữ nguyên và hiện màn chặn "còn N lượt quét chưa gửi". Máy mất offline vẫn quét được tới khi có mạng hoặc hết `expires_at` (= max(giờ bắt đầu theo `show_schedule` + 18 h, lúc enroll + 24 h)). Dữ liệu trên máy không có PII nhưng có danh sách mã vé + chữ ký công khai; xoá dữ liệu sau hạn + 24 h chưa làm.
- **`attendees.csv`:** cột `buyer_email` trống với đơn có lần đổi trạng thái cuối quá 30 ngày (`tickets.retention` xoá e-mail khỏi snapshot; snapshot vẫn giữ cho phần hiển thị). Vé thường bán trước ngày diễn > 30 ngày nên vào ngày diễn phần lớn cột này trống: cần e-mail thì tra đơn ở admin đơn hàng (commerce). Đổi chính sách giữ e-mail (vd. tới hết suất + N ngày) là việc riêng.
- **Suất bị dời giờ:** "Vé của tôi" và hạn thiết bị theo `ticketing.show_schedule` (group `ticketing.show-schedule`). Group bị chặn hoặc lag thì cả hai dùng giờ trong snapshot đơn (giờ lúc mua): xem projection-rebuild. Thiết bị enroll trước khi dời giữ hạn cũ.
- **Dữ liệu cũ:** vé phát trước GO-API-98 mà snapshot đã bị xoá (> 30 ngày) không có ghế / chủ / hạng trong snapshot: backfill từ commerce trước go-live, không thì "Vé của tôi" hiện thiếu và QR không mang ghế.

## Điều kiện go-live

Trước khi bật thanh toán thật:
1. **Kiểm trên sandbox VNPay và MoMo:** cách mã hoá và ký; danh sách trường MoMo dùng để ký phản hồi; mã 91/01 (VNPay) và 42 (MoMo) có đúng nghĩa "chưa thu tiền" không; cổng có chống trùng `requestId` khi hoàn tiền không. Kết quả lần kiểm VNPay ngày 03/12/2026: [báo cáo](../superpowers/reports/2026-12-03-vnpay-sandbox.md). Còn thiếu cho VNPay:
   - **VNPay phải bật API `merchant_webapi` (querydr, refund) cho TMN.** Hiện sandbox trả `99 Unexpected error` (không ký) cho mọi request đủ trường. Không có API này thì không tra cứu được khi mất IPN và không hoàn tiền tự động được. Bật xong, chạy lại kịch bản 5, 6, 8, 9 của báo cáo (`tools/dev/vnpay/`).
   - **Tên host:** trang thanh toán sandbox hiện ở `sandbox.vnpaytest.vn`. Web chỉ cho phép host sandbox trong bản dev và image local (`VITE_PAYMENT_SANDBOX=1`, do `pnpm pages:build` đặt); bản build production mặc định chỉ có `pay.vnpay.vn` và `payment.momo.vn`. Host production (`pay.vnpay.vn`) và URL API production phải lấy từ hợp đồng / tài liệu VNPay gửi, đặt vào `VNPAY_PAY_URL`, `VNPAY_API_URL` và `VITE_PAYMENT_HOSTS` nếu khác mặc định.
   - **Đăng ký URL IPN** với VNPay cho TMN production: `https://<PAYMENT_PUBLIC_BASE_URL>/v1/payments/vnpay/ipn`. VNPay không gửi IPN tới URL chưa đăng ký, và trong lần kiểm, VNPay không gửi lại IPN đã lỡ.
   - **IP đi ra** của cụm (Cloud NAT) có thể phải được VNPay cho phép để gọi API.
   - **Hỏi VNPay: câu trả lời querydr `91` (không tìm thấy giao dịch) của hệ thống thật có ký (`vnp_SecureHash`) không.** Code chỉ tin câu trả lời có ký. Nếu `91` thật không ký, ta không bao giờ biết được "khách chưa trả": mỗi lần khách bỏ dở thanh toán sẽ thành một `PAYMENT_UNCONFIRMED` và chỉ đóng được bằng tay. Khi đó phải đổi cách xử lý trước go-live.
2. **Allowlist IP** của cổng, hoặc `limit_req` của nginx, trên `/v1/payments/`. IPN và return hiện không giới hạn tần suất ở edge.
3. **Rule cảnh báo** ở mục [Rule cảnh báo](#rule-cảnh-báo) và cho log `alert=P1`, kèm exporter lag của Kafka.
4. **`CHECKOUT_TURNSTILE=enforce`** chỉ sau khi web mới đã deploy. Phải build web với `VITE_TURNSTILE_SITE_KEY`, nếu không mọi đơn sẽ bị 403.
5. **Cấu hình prod:** `SMTP_HOST` (và `SMTP_USER`/`SMTP_PASSWORD`/`SMTP_FROM` thật) cho notification, nếu không mọi mail vé chỉ ở `LOGGED` và khách không nhận được vé; `PAYMENT_PUBLIC_BASE_URL` dùng https; khoá identity thật; `STAFF_AUTH_MODE` thật (RBAC chưa có); mTLS gRPC (`GRPC_TLS_*` mỗi dịch vụ, SAN = tên caller trong `grpcx.Allowlist`: tên dịch vụ, riêng hai Deployment queue dùng SAN `waiting-room`; SAN sai → `PERMISSION_DENIED`, client log `alert=P1`); Kafka RF 3, `min.insync.replicas=2` (`kafkatopics ensure -env production`); mật khẩu role `svc_*`; `S3_*` của catalog trỏ GCS qua API tương thích S3 (`S3_ENDPOINT=storage.googleapis.com`, khoá HMAC của service account), thay cho SeaweedFS của dev; **presigned PUT lên GCS qua minio-go chưa kiểm trên GCS thật**, phải chạy bài kiểm ở mục 7 của [gcp-setup.md](../../ops/runbooks/gcp-setup.md#7-gcs-và-cloud-cdn) trước khi chốt (không chạy được thì thêm store GCS riêng sau `media.Store`). Với hai bucket: bucket media được đọc **công khai** (`allUsers` `roles/storage.objectViewer`, ảnh đã xử lý là công khai theo thiết kế như dev) và phục vụ qua Cloud CDN backend bucket tại `MEDIA_PUBLIC_BASE_URL`; bucket upload private hoàn toàn; đặt `S3_UPLOAD_BUCKET`; **CORS trên bucket upload** cho origin backoffice (method `PUT`, header `*`, expose `ETag`), vì ở dev việc này do `s3-init` làm (PutBucketCors) còn prod phải tự đặt; cân nhắc lifecycle rule trên bucket upload làm lớp dự phòng cho upload thô không xoá được; chính sách đọc ẩn danh của dev (`infra/s3/s3.json`) không áp dụng ở prod.
6. **Index:** nếu chạy trên một DB lớn đã có dữ liệu thì cân nhắc tạo index bằng `CREATE INDEX CONCURRENTLY` (`00009` hiện không dùng CONCURRENTLY; `00024` dùng CONCURRENTLY nhưng không `lock_timeout`, nghi là nguyên nhân một lần `migrate` thoát 1 trên compose).
7. **Đo lại hold p95 trên staging** (Task 17) và chạy một lần `pnpm e2e:chaos` xanh trọn vẹn.
7a. **Turnstile ở phòng chờ (GO-API-132):** queue-http và queue-controller `TURNSTILE_MODE=real`, `TURNSTILE_SECRET` (secret thật từ tài khoản Cloudflare, Secret Manager), `TURNSTILE_HOSTNAMES` (host thật của site; thiếu thì queue không khởi động); image web **phải** build với `VITE_TURNSTILE_SITE_KEY` cùng cặp với secret (không có thì trang chờ gửi `pass` và mọi join bị từ chối); edge cho phép `https://challenges.cloudflare.com` ở `script-src` và `frame-src` nếu đặt CSP; theo dõi `dticket_wr_turnstile_breaker_open` (1 = đa số queue-http thấy Cloudflare sập, join không token đang fail open, xem spec 06 §8.1; **phiên `strict` lúc đó từ chối mọi redeem: chuyển sang `managed` để tiếp tục cho vào**), `dticket_wr_turnstile_local_unhealthy` (theo pod: 1 = probe của chính pod đó thấy Cloudflare sập, kèm log ERROR khi phiếu đổi; một pod lẻ = egress của pod hỏng, toàn cục vẫn đóng; chưa gắn vào readiness — có thể cho `/readyz` hỏng theo nó để rút pod đó, nhưng khi Cloudflare sập thật thì mọi pod cùng bị rút nên để tắt), `dticket_wr_turnstile_total{outcome=~".*fail_open|.*misconfigured"}` và `dticket_turnstile_misconfigured_total` (> 0 = secret sai, mọi join 503).
8. **Vé QR và soát vé:** khoá ký thật trong Secret (và bản sao lưu an toàn: mất khoá = không tạo vé mới ký được cùng kid); backfill vé cũ mất snapshot từ commerce; **thử camera trên Android tầm trung và iPhone thật (iOS Safari)** trước sự kiện thật đầu tiên (e2e chỉ chạy camera giả của Chrome); image web prod không có `VITE_CHECKIN_TEST_HOOK`; header bảo mật cho buyer edge :80 (CSP, `X-Content-Type-Options`, `Referrer-Policy`; có sẵn từ trước, chưa có ở bất kỳ conf nào, PWA và "Vé của tôi" chạy trên origin này); `STAFF_AUTH_MODE=real` + RBAC thật cho route soát vé (spec 04); `WEB_BASE_URL` https; đặt rule log P1 mới ở trên.
9. **Thách thức Turnstile cho khách bị gắn cờ ở phòng chờ (GO-API-124):** từ GO-API-132 trang chờ giải thách thức `wr-redeem` khi redeem trả `403 BOT_CHECK_FAILED {reason: FLAGGED}`, nhưng chỉ khi image web build với `VITE_TURNSTILE_SITE_KEY`. Đặt `WR_FLAG_CHALLENGE_SCORE` cùng `WR_FLAG_CHALLENGE_PAGE_READY=true` khi bản web đó đã deploy; thiếu `WR_FLAG_CHALLENGE_PAGE_READY=true` thì queue không khởi động với verifier thật.
10. **Hạ tầng GCP** ([gcp-setup.md](../../ops/runbooks/gcp-setup.md), danh sách go-live ở mục 13 của runbook): image `dticket/web` bản production (không `VITE_DEV_TOKEN_FRAGMENT`, không `VITE_CHECKIN_TEST_HOOK`, không facade dev); thay `LB_STATIC_IP` trong `overlays/prod-gcp/web-real-ip.yaml` bằng IP tĩnh đã đặt (còn nguyên chữ `LB_STATIC_IP` thì nginx của web không khởi động được và pod crash-loop); `CATALOG_SALE_LOCK_DATABASE_URL` nối thẳng `:5432`; Cloud SQL pooling `pool_mode=transaction` và `max_prepared_statements` > 0; role migrate có quyền `ALTER ROLE … SET`; thử hoàn tiền gọi lại sau khi pod chết trên sandbox cổng thanh toán (mock dev không chứng minh được); `pnpm e2e:scale` và `pnpm e2e:chaos` xanh trên `pnpm full:up:scale`.

## Reset DB dev

Dữ liệu dev nằm trong ba instance Postgres, mỗi instance một volume có tên (`pg-commerce`, `pg-wrcat`, `pg-core`), mỗi dịch vụ một database ([Database mỗi dịch vụ](#database-mỗi-dịch-vụ-go-api-147)). **Không bao giờ `docker compose down` (có hay không `-v`), `docker volume rm` hay xoá volume như một bước thường lệ** trên project có container legacy `postgres` (`dticket-full`, `dticket`): thiếu `-f` thì `down` xoá luôn container legacy đang dừng (Compose dựng project từ label của container) và volume ẩn danh của nó thành volume treo; có `-f` thì container còn nhưng network `<project>_default` mà nó trỏ tới bị xoá, `docker start` của nó hỏng. `-v` còn xoá cả ba volume `pg-*` cùng volume `keys`. Volume ẩn danh của container legacy là nguồn rollback dữ liệu duy nhất ([Rollback theo dịch vụ](#rollback-theo-dịch-vụ)). `pnpm full:down` là `docker compose -p dticket-full -f docker-compose.yml -f docker-compose.scale.yml --profile full stop`: dừng, giữ container, network và dữ liệu; `pnpm load:stop` cũng chỉ `stop`.

**Không `docker container prune`, `docker system prune` hay `docker volume prune`** trên máy còn giữ kho legacy: hai lệnh đầu xoá container legacy đang dừng, prune volume sau đó xoá volume ẩn danh của nó. **`.dev/` bị git bỏ qua**: `git clean -fdx` xoá cả dấu `.dev/db-split/<project>.switched` lẫn mọi bản sao lưu `.dev/backups/`; chép thư mục sao lưu ra ngoài repo nếu cần giữ lâu. Mất container rồi: `tools/dev/db-split/README.md` mục "Recover the legacy database if its container is gone".

- **Khởi động stack:** `pnpm full:up:scale` (commerce ×3, queue ×2, eventlog ×2; `pnpm full:up` thường chỉ chạy commerce 1 replica và không đủ cho `e2e:chaos` / `e2e:scale`). Cả hai, và `pnpm dev`, chạy trước `tools/dev/db-split/guard.sh <project>`: nó **từ chối** khởi động khi container legacy `<project>-postgres-1` vẫn giữ dữ liệu sống (database `dticket` chưa ở `default_transaction_read_only=on`), vì stack mới sẽ lên trên các database rỗng. Container đó dừng thì guard chỉ cho qua khi có dấu `.dev/db-split/<project>.switched` mà cutover ghi lại.
- **Container legacy `postgres`** (profile `legacy`, không cổng host, volume ẩn danh) sau cutover **đang dừng, chỉ đọc, không bao giờ bị xoá**: nó là kho lưu và nguồn rollback. Bật lại nó an toàn (chỉ đọc).
- **Cutover từ monolith cũ** (một lần cho mỗi project): `tools/dev/db-split/split.sh -p dticket-full [--dry-run]` (và `-p dticket` nếu có container `postgres`); sao lưu vào `.dev/backups/db-split-<UTC ts>/` trước khi sao chép; chi tiết, kiểm sau chạy và cách chạy lại: `tools/dev/db-split/README.md`.
- **Reset một dịch vụ** (chưa diễn tập trên stack thật): dừng dịch vụ đó cùng mọi replica (`docker compose -p dticket-full -f docker-compose.yml -f docker-compose.scale.yml --profile full stop <service>`; `<service>` = `commerce`, `queue-http` / `queue-controller`, …), bỏ riêng database của nó trên instance của nó (`docker compose -p dticket-full exec pg-<instance> psql -U dticket -d postgres -c 'DROP DATABASE <svc> WITH (FORCE)'`), rồi `docker compose -p dticket-full -f docker-compose.yml -f docker-compose.scale.yml --profile full run --rm migrate` (chạy lại idempotent cho cả sáu database: tạo lại cái vừa bỏ, áp baseline, seed, `-backfill-event-state`) và khởi động lại dịch vụ. Role `svc_<svc>` ở lại; database khác, Kafka và Redis không bị đụng. **Trạng thái của dịch vụ vừa reset mà lấy từ Kafka không được phát lại**, vì offset của consumer group đã commit (`commerce.customer_proj`, `wr_queue`, `wr_revocation`, `sale_event` / `sale_show`; `ticketing.order_snapshot`, `order_state`, `show_schedule`; `waitingroom.event_state`, `carried_order`, `event_availability`…): dựng lại theo `ops/runbooks/projection-rebuild.md` mục 3 (`-backfill-event-state` chỉ lo projection bán của commerce). Reset `waitingroom`: phiên sống còn trong Redis thành lệch với PG (hàng chờ, admission); xoá cấu hình cổng và khoá `wr:*` hoặc reset cả Redis dev.
- **Dev stack (`pnpm dev`):** các dịch vụ chạy trên máy qua `.env.example` (PgBouncer `localhost:6432/<svc>`, sale lock `localhost:5442/catalog`, owner `localhost:5441` / `5442` / `5443`); `pnpm dev` đã gồm `kafka-init` và `db:seed`.
- **Seed** (`backend/migrations/seed/catalog.sql`, `commerce.sql`, `roles-dev.sql`): mỗi database một file seed (`ON CONFLICT DO NOTHING`, chạy lại vô hại): sự kiện mẫu đã có ảnh cover, phương thức MOCK, mật khẩu dev của các role `svc_*` (đặt một lần mỗi instance cho các role sống ở đó).
- **psql:** một câu lệnh chỉ chạm **một** database; không có FDW / dblink, dữ liệu hai dịch vụ thì hai truy vấn. `docker compose -p dticket-full exec pg-commerce psql -U dticket -d commerce` (host: `psql postgres://dticket:dticket@localhost:5441/commerce`; `5442` cho `waitingroom` / `catalog`, `5443` cho `identity` / `ticketing` / `notification`). Đặt `search_path` về schema của database đó (`SET search_path = <svc>` hoặc `PGOPTIONS='-c search_path=<svc>'`); bảng `outbox`, `inbox`, `job`, `periodic_lease`, `audit_log` có ở mọi schema nên không viết trần khi nối nhiều chỗ.
- **Công cụ dev và e2e theo từng database:** `tools/dev/servicedb.mjs` (`ownerClient(pg, db)` trên `<DB>_OWNER_DATABASE_URL` hoặc mặc định cổng host 5441 / 5442 / 5443; `dockerPsql(db, sql)` qua `docker exec <COMPOSE_PROJECT>-<instance>-1`, mặc định `dticket-full`). Helper `psql(sql, db)` của e2e (`e2e/chaos/harness.ts`) cũng chọn đúng container và database; `tools/invariants/invariants.test.mjs` bắt SQL của e2e / tools gọi `psql` / `sqlValue` mà không nêu database, hoặc một câu chạm hai schema. Quy ước cho e2e: **đặt `E2E_COMPOSE_PROJECT` theo project đang chạy** (ví dụ `E2E_COMPOSE_PROJECT=dticket-full pnpm e2e --grep-invert 'FLUSHALL'`: **không bỏ `--grep-invert`**, vì `pnpm e2e` chạy W16b, mà W16b chạy `redis-cli FLUSHALL` trên Redis của stack đó, mất mọi trạng thái hàng chờ; `pnpm e2e:checkout`, `e2e:checkin`, `e2e:security`, `e2e:chaos`, `e2e:scale` đã đặt sẵn, `pnpm e2e` thuần thì không): thiếu nó thì helper `docker compose exec` (psql, redis) nhắm project `pnpm dev`, không phải stack `dticket-full`. Với stack khác (project nháp, cổng host dời) đặt thêm các origin `E2E_BASE_URL` (`http://localhost:8080`), `E2E_ADMIN_URL` (`:8081`), `E2E_QUEUE_URL` (`:3000`), `E2E_IDENTITY_URL` (`http://127.0.0.1:4020`), `E2E_CDN_URL` (`:8090`), `E2E_S3_URL` (`:9000`) và `E2E_COMPOSE_FILES` (`docker-compose.yml,docker-compose.scale.yml` cho stack scale). **Không chạy W16b (`pnpm e2e`, `apps/waiting-page/e2e`) và chaos CH-01 / CH-14 trên stack mà trạng thái Redis còn quan trọng**: chúng chạy `redis-cli FLUSHALL` trên Redis của project đã chọn.
- **Bật/tắt phòng chờ của một sự kiện ở dev stack (2026-11-29):** sự kiện mới seed chưa có phòng chờ, khách mua thẳng. Bật bằng backoffice (`http://localhost:8081/backoffice/`, mã nhân viên UUID bất kỳ khi `STAFF_AUTH_MODE=mock`) → sự kiện → tab "Phòng chờ" → công tắc, hoặc bằng curl vào queue-http (`:3000`, header `X-Dev-Staff: <uuid bất kỳ>`): `curl -X POST -H 'X-Dev-Staff: <uuid>' -H 'Content-Type: application/json' -d '{"maxActive":1}' http://localhost:3000/admin/v1/waiting-room/events/<eventId>/on` (và `…/off`; `GET …/events/<eventId>` xem trạng thái và số liệu). Sự kiện phải `PUBLISHED` hoặc `ON_SALE`, không thì `409 EVENT_NOT_SELLABLE` (trạng thái đọc từ `waitingroom.event_state`, trễ ~1 s sau thao tác ở backoffice; vừa tạo thì `503 EVENT_STATE_PENDING`). Cổng không tự tắt; tắt tay, hoặc huỷ sự kiện (consumer `waitingroom.event-state` kết thúc nó). Phải có controller chạy (`pnpm dev` đã gồm) thì cổng mới chuyển sang ACTIVE. Cổng bật nằm ở Postgres và Redis của dev; bỏ database `waitingroom` là xoá mọi cổng.
- **Sự kiện có sơ đồ ghế:** `pnpm dev:seed-seated` tạo "Hoà nhạc Mùa Đông" (`/events/hoa-nhac-mua-dong`) ở Nhà hát Hoà Bình: 272 ghế, 3 khu VIP / Thường / Ban công. Script đi qua admin API như staff làm tay, chạy lại nhiều lần được. Sơ đồ nằm ở `tools/dev/seatmaps/nha-hat-hoa-binh.json` và cũng dùng được để thử upload trong backoffice.
- **Sự kiện demo có ảnh thật (GO-API-72):** `pnpm dev:seed-seated` chạy `tools/dev/seed-demo.ts` ở cuối (chạy riêng được: `pnpm dev:seed-demo`). Script upload 8 ảnh trong `tools/dev/covers/` qua presign, PUT, `media.process` rồi đặt `coverMediaId`: hai sự kiện có sơ đồ đổi ảnh placeholder, thêm 6 sự kiện GA (concert, EDM, kịch, hài độc thoại, bóng đá giao hữu, indie). Ảnh có nguồn, tác giả và giấy phép (Unsplash License) trong `tools/dev/covers/CREDITS.md`, mỗi dòng theo tên file. Script không bật phòng chờ cho sự kiện nào. Cần catalog chạy (job `media.process`) để ảnh READY. Chạy lại nhiều lần được; sự kiện đã mở bán chỉ được thay ảnh khi còn ảnh placeholder của dev seed. Dựng lại dữ liệu mẫu trên stack đang chạy: `pnpm dev:seed-seated`.
- **Đăng nhập trên dev stack (2026-11-29):** `/login` có tab "Tên đăng nhập" và tab "Số điện thoại". Tài khoản seed không có mật khẩu, nên lần đầu phải đi tab SĐT hoặc `/signup`: SĐT → OTP (dev hiện `devCode` kèm nút "Điền mã") → form "Thông tin tài khoản" (tên đăng nhập `[a-z][a-z0-9._]{2,29}`, mật khẩu 8–72 ký tự có chữ và số, không trùng tên đăng nhập hay SĐT). Sau đó đăng xuất rồi đăng nhập bằng tên đăng nhập + mật khẩu ở tab đầu. Quên mật khẩu: tab SĐT với `reset=1` ("Quên mật khẩu?"), OTP, rồi đặt mật khẩu mới ở `/account#password` không cần mật khẩu cũ (trong 15 phút). Token `/dev/token` không đổi được mật khẩu (không có hàng session). Muốn thử lại một khoá: xoá khoá `identity:pw:fail:*` trong Redis dev.
- **Tài khoản người mua (dev):** `/signup` (SĐT, rồi form tài khoản) hoặc `/login`. Khi `IDENTITY_DEV=1` và `OTP_MODE=log`, response của `otp/request` có `devCode` và trang hiện mã OTP kèm nút "Điền mã". Chưa đăng nhập thì nút "Mua vé" chuyển sang trang đăng nhập. Dev: `POST /dev/customers/{id}/status` (qua :4020) thay cho `UPDATE customer`.
