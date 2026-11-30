# Vận hành

## Biến môi trường

Nguồn: `backend/internal/api/config.go` cho api, `backend/internal/wr/config/config.go` cho queue, và `.env.example`.

**Quy tắc chung:** `DevEnv` đúng khi `APP_ENV` là `development` hoặc `test` (và `NODE_ENV` khác `production`). Mọi tiện ích dev đều bị `LoadConfig` **từ chối** khi không ở DevEnv, nên tiến trình sẽ không khởi động.

### api: cốt lõi
| Biến | Mặc định | Ghi chú |
|---|---|---|
| `API_PORT` (tên cũ `API_STUB_PORT`) | 4023 | từ GO-API-85; cổng 4020 là facade nginx (dev/compose) |
| `IDENTITY_MODE` | `remote` | `remote`: identity chạy ở `cmd/identity`, api không mount route identity; `inprocess`: rollback (api chạy identity). Giá trị `mock`/`real` của queue trong file env chung được đọc là `remote` |
| `IDENTITY_JWKS_URL` | `http://localhost:4021/v1/auth/.well-known/jwks.json` | JWKS của identity; cache 5 phút, kid lạ refetch tối đa 1 lần/30 s, identity chết vẫn dùng khoá cũ thêm 1 giờ |
| `IDENTITY_GRPC` | `localhost:9021` (remote) | gRPC identity: fallback `customer_proj`, chặn khách từ cờ rủi ro; queue cũng đọc biến này |
| `IDENTITY_GRPC_SERVER_NAME` | `identity` (api dial chính nó khi inprocess: `commerce`) | tên chứng chỉ mTLS client chờ; rollback inprocess dưới mTLS đặt `commerce` cho api và queue |
| `DATABASE_URL`, `REDIS_URL` | – | bắt buộc |
| `WR_JWKS_URL` | `http://localhost:$QUEUE_HTTP_PORT/wr/v1/.well-known/jwks.json` | dùng để verify admission JWT |
| `API_TASK_COUNT` | 1 | số task api chia nhau `holdRate` khi Redis chết |
| `PG_MAX_CONNS` | 10 | pool cho request |
| `WORKER_PG_MAX_CONNS` | 8 (tối thiểu 2) | pool cho job runner; nên ≥ batch của queue bận nhất (8) |
| `RISK_PG_MAX_CONNS` | 2 (tối thiểu 1) | pool risk, cũng là giới hạn số đánh giá chạy đồng thời |
| `TRUST_PROXY_HOPS` / `TRUST_PROXY_CIDRS` | 0 | IP client; dev đặt 1 cho nginx. Ảnh hưởng tới luật `IP_FANOUT_ORDER` |
| `LOG_LEVEL`, `APP_ENV` | | |

Mỗi task api mở tối đa 10 + 8 + 2 = **20 kết nối PG**. Khi đặt `max_connections` hoặc PgBouncer, cộng thêm queue: `PG_POOL_MAX` mặc định 25 cho role http, 10 cho role controller, nhân với số replica. Công thức có trong `.env.example` (khoảng dòng 97–112).

### identity (`cmd/identity`, GO-API-85) và staff
Từ GO-API-85 các biến dưới đây thuộc `cmd/identity` (HTTP `IDENTITY_HTTP_ADDR` :4021, gRPC `IDENTITY_GRPC_ADDR` :9021, nội bộ `IDENTITY_INTERNAL_ADDR` :9121 cho `/healthz`, `/readyz`, `/metrics`; `IDENTITY_DATABASE_URL` role `svc_identity`, `search_path=identity`). Api chỉ kiểm tra chúng khi `IDENTITY_MODE=inprocess`.

| Biến | Mặc định | Ở prod |
|---|---|---|
| `IDENTITY_ISSUER` / `IDENTITY_AUDIENCE` | `dticket-identity` / `web` | |
| `IDENTITY_PRIVATE_JWK`, `IDENTITY_KID` | dev dùng khoá tạm | bắt buộc |
| `OTP_MODE` | `log` | chưa có provider thật (log là chế độ duy nhất) |
| `OTP_PEPPER` | dev có mặc định | bắt buộc |
| `IDENTITY_DEV=1` | tắt | bật `/dev/token`, `/dev/login`, `/dev/otp/last`, `POST /dev/customers/{id}/status`; **chỉ ở DevEnv** |
| `COOKIE_INSECURE=1` | tắt | chỉ ở DevEnv |

**Đăng nhập mật khẩu (2026-11-29):** không có biến môi trường mới; các hằng số nằm trong code (`internal/identity`). Cần Redis (limiter fail closed: Redis lỗi thì `password/login` trả 503).
- **Giới hạn thất bại, cửa sổ trượt 15 phút:** 5 cho mỗi tên đăng nhập (khoá `identity:pw:fail:user:<HMAC(pepper,"username",tên đã chuẩn hoá)>`, dùng chung mọi IP và mọi cách viết, và dùng chung với `currentPassword` sai của `PUT /v1/me/password`), 20 cho mỗi IP (`identity:pw:fail:ip:<ip|/64>`). Chạm giới hạn → `429 RATE_LIMITED` + `Retry-After`, trước mọi việc băm. Mở khoá sớm: xoá hai khoá Redis đó; OTP vẫn đăng nhập được trong lúc bị khoá.
- **Dò tên đăng nhập:** `PUT /v1/me/account` trả `USERNAME_TAKEN` tối đa 30 lần mỗi giờ cho mỗi khách (khoá `identity:acct:taken:<customerId>`, cửa sổ trượt, chỉ đếm câu trả lời `USERNAME_TAKEN`); quá mức → `429 RATE_LIMITED` + `Retry-After` trước khi tra cứu, Redis lỗi → 503. Mở sớm: xoá khoá đó.
- **Pool argon2id:** `2 × GOMAXPROCS` lần băm đồng thời cho cả đăng nhập, đặt và đổi mật khẩu; mỗi lần `m=19 MiB`, nên bộ nhớ đỉnh khoảng `2 × GOMAXPROCS × 19 MiB` mỗi task api. Chờ chỗ tối đa 2 giây, hết thì 503 `SERVICE_UNAVAILABLE` + `Retry-After` (log WARN khi chờ chỗ); lượt bị 503 không tính là thất bại. Nhiều 503 liên tục nghĩa là cần thêm CPU hoặc replica, không phải tăng giới hạn.
- **Log:** thất bại đăng nhập ở INFO với `username_masked` (`a***`) và IP, không bao giờ có mật khẩu; hash lưu hỏng hoặc quá cận ở ERROR (người dùng vẫn nhận 401 chung).
- **Giới hạn đã biết:** đổi mật khẩu thu hồi phiên khác nhưng access token cũ sống tới 15 phút. Migration 00015 và 00016 cần chạy trước khi bản api mới nhận lưu lượng.
| `STAFF_AUTH_MODE` | `real` | `real` hiện trả 401 cho mọi request (RBAC spec 04 chưa có); `mock` (header `X-Dev-Staff`) chỉ ở DevEnv |

### api: thanh toán
| Biến | Ghi chú |
|---|---|
| `PAYMENT_METHODS` | danh sách `MOCK\|VNPAY\|MOMO`; dev mặc định MOCK, nơi khác mặc định rỗng; MOCK bị từ chối ngoài DevEnv |
| `PAYMENT_PUBLIC_BASE_URL` | origin công khai cho return và IPN; bắt buộc https ngoài dev (dev là `http://localhost:8080`) |
| `MOCK_SECRET` | khoá HMAC của form IPN mock |
| `VNPAY_TMN_CODE`, `VNPAY_HASH_SECRET`, `VNPAY_PAY_URL`, `VNPAY_API_URL` | sandbox: `sandbox.vnpayment.vn` |
| `MOMO_PARTNER_CODE`, `MOMO_ACCESS_KEY`, `MOMO_SECRET_KEY`, `MOMO_ENDPOINT` | sandbox: `test-payment.momo.vn` |

Phí giao dịch nằm trong bảng `payment_method_config`, không lấy từ env.

### api: email vé
| Biến | Mặc định | Ghi chú |
|---|---|---|
| `SMTP_HOST` | trống | trống thì dùng `LogSender`: không gửi thật, mail được giữ ở `LOGGED`, api log cảnh báo khi khởi động |
| `SMTP_PORT` | 587 | 1–65535; STARTTLS nếu server hỗ trợ |
| `SMTP_USER`, `SMTP_PASSWORD` | trống | PLAIN auth chỉ khi có `SMTP_USER` |
| `SMTP_FROM` | `DTicket <no-reply@dticket.local>` | phải parse được, không có CR/LF |

Nguồn: `api/config.go`, khối chú thích trong `.env.example`; compose truyền `${SMTP_*:-}` vào api, không có container mail.

**Đọc mail ở dev (`LOGGED`):** không có hộp thư. Xem trong backoffice mục "Email đã gửi" (`#/emails`, kèm nội dung html và text), hoặc `SELECT to_addr, subject, status, attempts, last_error FROM email_message ORDER BY created_at DESC;` hoặc `GET /v1/admin/emails/{id}` (header `X-Dev-Staff` khi `STAFF_AUTH_MODE=mock`). Log chỉ có to (che phần trước `@`, dạng `n***@example.com`), subject và message id; `last_error` cũng che địa chỉ. Mail `FAILED` gửi lại bằng nút "Gửi lại" (đơn `PAID` hoặc `FULFILLED`, mail không đang `QUEUED`; nếu không thì `409 ORDER_NOT_PAID` / `EMAIL_QUEUED`).

### api: chống bot
| Biến | Mặc định | Ghi chú |
|---|---|---|
| `CHECKOUT_TURNSTILE` | `off` ở dev, `enforce` ở nơi khác | `off` bị từ chối ngoài DevEnv. **Chỉ bật `enforce` ở prod sau khi web checkout mới (Task 12) đã deploy**; trước đó phải dùng `log` |
| `TURNSTILE_MODE` | `mock` ở dev | `mock` nhận token `"pass"`; `real` cần `TURNSTILE_SECRET` |
| `RISK_BLOCK_SCORE` | 80 | |

### api: media
| Biến | Ghi chú |
|---|---|
| `S3_ENDPOINT`, `S3_PUBLIC_ENDPOINT`, `S3_REGION`, `S3_ACCESS_KEY`, `S3_SECRET_KEY`, `S3_USE_SSL`, `S3_BUCKET` | `S3_BUCKET` là bucket media |
| `S3_UPLOAD_BUCKET` | bucket private nhận upload thô (key `uploads/{id}`). Bắt buộc và phải khác `S3_BUCKET`; thiếu hoặc trùng thì media bị tắt kèm lý do trong log. Dev: `dticket-uploads-dev` (SeaweedFS, f325cd3) |
| `MEDIA_PUBLIC_BASE_URL` | origin CDN; dev là `http://localhost:8090` |

Thiếu hoặc sai cấu hình S3 không làm api dừng: media bị tắt, lý do được log khi khởi động, và route upload trả `503 MEDIA_UNAVAILABLE`.

### web (đọc lúc build)
- `VITE_TURNSTILE_SITE_KEY`: không đặt thì không hiện widget Turnstile.
- `VITE_PAYMENT_METHODS`: ví dụ `VNPAY,MOMO`. `pnpm pages:build` dùng `MOCK`.
- `VITE_PAYMENT_HOSTS`: danh sách host được phép redirect thanh toán. Mặc định là `sandbox.vnpayment.vn`, `pay.vnpay.vn`, `test-payment.momo.vn`, `payment.momo.vn`.

### queue
`QUEUE_HTTP_PORT` (3000), `WR_ROLE`, `INTERNAL_TOKEN`, `WR_TICKET_KEYS`, `WR_TICKET_ACTIVE_KID`, `WR_TICKET_COMPROMISED_KIDS`, `WR_ADMISSION_KEYS`, `WR_ADMISSION_ACTIVE_KID`, `IDENTITY_JWKS_URL/ISSUER/AUDIENCE`, `IDENTITY_MODE`, `TURNSTILE_MODE`, `METRICS_MODE`, `PG_POOL_MAX`, `PG_CONNECT_TIMEOUT_MS`, `TRUST_*`. Chi tiết trong `.env.example` và spec 06.

## Job và tác vụ định kỳ

Tất cả chạy trong tiến trình api, trên pool worker.

| Tên | Loại | Lease / batch | Lịch | Đăng ký ở |
|---|---|---|---|---|
| `hold.expire` | job | 30 s / 8 | hết hạn + 2 s | `orders/expire.go:46` |
| `payment.query` | job | 60 s / 8 | +2m, +5m, +15m, +60m | `payments/query.go:40` |
| `refund.execute` | job | 60 s / 4 | khi có refund | `payments/query.go:41` |
| `tickets.issue` | job | 60 s / 4 | khi đơn `PAID` (cùng tx) | `tickets/issue.go:50` |
| `email.send` | job | 60 s / 4 | sau `tickets.issue`; thử lại +1 phút / 5 phút / 15 phút / 1 giờ, tối đa 5 lần (chịu được SMTP chết cỡ một giờ) | `mail/service.go:58` |
| `media.process` | job | 2 phút / 1 | sau complete | `media/media.go:90` |
| `inventory.sweeper` | định kỳ | – | 30 s | `orders/expire.go:47` |
| `orders.cancel_show` | job | 5 phút / 4 | khi commerce huỷ suất / sự kiện (cùng tx lệnh, dedupe `cancel:<showId>`); lỗi → chờ backoff, không bao giờ bỏ | `orders/expire.go:52` |
| `payments.reconcile` | định kỳ (`EveryMax` lease 1 giờ) | – | mỗi giờ, chỉ thực sự chạy 03:00–09:00 VN, một lần mỗi ngày | `payments/reconcile.go:120` |
| `inventory.invariants` | định kỳ | – | 1 giờ | `payments/reconcile.go:124` |
| `idempotency.cleanup` | định kỳ | – | 1 giờ | `internal/commerce/app/app.go` |
| `risk.cleanup` | định kỳ | – | 1 giờ | `internal/commerce/app/app.go` |
| `media.abandoned` | định kỳ | – | 1 giờ | `media/media.go:91` |

Ghi chú:
- **Tác vụ định kỳ:** lease bằng `max(period, 2 phút)` trừ khi dùng `EveryMax`. Hết lease thì context của tác vụ bị huỷ. Với N instance, một tác vụ có thể chạy tối đa N lần mỗi chu kỳ, nên hàm phải idempotent.
- **`email.send`:** giao ít nhất một lần (chết giữa lúc SMTP nhận và lúc ghi `SENT` thì có thể gửi hai lần). Lỗi vĩnh viễn (5xx, địa chỉ hỏng) thành `FAILED` ngay. Mail `FAILED` không tự gửi lại, phải bấm "Gửi lại" ở backoffice.
- **Job hết lượt thử:** job chạy quá `max_attempts` bị đánh dấu xong kèm `last_error`. Job làm sập tiến trình nhiều lần thì bị đánh dấu "max attempts exceeded (crashed)".

## Cảnh báo

Repo **chưa có** endpoint `/metrics`. Các bộ đếm sau chỉ nằm trong bộ nhớ tiến trình:
- `inventory.CheckViolations`
- `ReconcileViolations`
- `IPNSignatureInvalid`
- `risk.EvalDropped`
- `ratelimit.FailOpen`

Vì vậy cảnh báo hiện phải dựa vào **log ERROR có `alert=P1`**: vi phạm bất biến, lỗi kéo dài của consumer huỷ suất, refund kẹt. Ngoài ra có `payment_incident` (ví dụ `SIGNATURE_FAILURE_BURST` khi có hơn 10 chữ ký sai trong 5 phút, `REFUND_STALLED`). Đặt rule cảnh báo dựa trên log là điều kiện go-live.

## Điều kiện go-live

Trước khi bật thanh toán thật:
1. **Kiểm trên sandbox VNPay và MoMo:** cách mã hoá và ký; danh sách trường MoMo dùng để ký phản hồi; mã 91/01 (VNPay) và 42 (MoMo) có đúng nghĩa "chưa thu tiền" không; cổng có chống trùng `requestId` khi hoàn tiền không.
2. **Allowlist IP** của cổng, hoặc `limit_req` của nginx, trên `/v1/payments/`. IPN và return hiện không giới hạn tần suất ở edge.
3. **Rule cảnh báo** cho `alert=P1` (hoặc thêm endpoint `/metrics`).
4. **`CHECKOUT_TURNSTILE=enforce`** chỉ sau khi web mới đã deploy. Phải build web với `VITE_TURNSTILE_SITE_KEY`, nếu không mọi đơn sẽ bị 403.
5. **Cấu hình prod:** `SMTP_HOST` (và `SMTP_USER`/`SMTP_PASSWORD`/`SMTP_FROM` thật), nếu không mọi mail vé chỉ ở `LOGGED` và khách không nhận được vé; `PAYMENT_PUBLIC_BASE_URL` dùng https; khoá identity thật; `STAFF_AUTH_MODE` thật (RBAC chưa có); `S3_*` trỏ AWS S3 kèm CloudFront OAC, thay cho nginx CDN của dev. Với hai bucket: bucket media chỉ cho CloudFront đọc (OAC), bucket upload private hoàn toàn; đặt `S3_UPLOAD_BUCKET`; **CORS trên bucket upload** cho origin backoffice (method `PUT`, header `*`, expose `ETag`), vì ở dev việc này do `s3-init` làm (PutBucketCors) còn prod phải tự đặt; cân nhắc lifecycle rule trên bucket upload làm lớp dự phòng cho upload thô không xoá được; chính sách đọc ẩn danh của dev (`infra/s3/s3.json`) không áp dụng ở prod.
6. **Index:** nếu chạy trên một DB lớn đã có dữ liệu thì cân nhắc tạo index bằng `CREATE INDEX CONCURRENTLY` (`00009` hiện không dùng CONCURRENTLY).

## Runbook

- `ops/runbooks/waiting-room-local.md`: vận hành phòng chờ ở máy dev.
- **Rollback ticketing về in-process (GO-API-82):** khi dịch vụ `ticketing` hỏng (vé không được phát), dừng hẳn nó rồi chuyển api: `docker compose -p dticket-full --profile full up -d --scale ticketing=0` (k8s: `replicas: 0`), sau đó khởi động lại api với `TICKETING_MODE=inprocess` (có thể thêm `NOTIFICATION_MODE=inprocess` để email không phụ thuộc Kafka; khi đó làm theo mục rollback notification bên dưới, gồm scale notification về 0): `TICKETING_MODE=inprocess docker compose -p dticket-full --profile full up -d --no-deps api`. Api khi đó tự chạy consumer `ticketing`, job `tickets.issue` trên `ticketing.job` và relay của `ticketing.outbox`; payments ghi snapshot + job vào schema ticketing ngay trong tx thanh toán. Chạy song song cả hai không gây vé trùng (khoá `order_state`, `ON CONFLICT order_item_id`) nhưng thừa, nên luôn scale ticketing về 0. Quay lại: `TICKETING_MODE=service`, rồi scale ticketing về 1. Kiểm tra: `dticket_outbox_pending{schema="ticketing"}` về 0, `dticket_ticketing_stale_order_event_total` không tăng bất thường, DLQ `dticket.dlq.ticketing.v1` rỗng.
- **Rollback notification về in-process (GO-API-83):** khi dịch vụ `notification` hỏng (email vé không được tạo/gửi, hoặc trang "Email đã gửi" lỗi), dừng hẳn nó rồi chuyển api: `docker compose -p dticket-full --profile full up -d --scale notification=0` (k8s: `replicas: 0`), sau đó `NOTIFICATION_MODE=inprocess docker compose -p dticket-full --profile full up -d --no-deps api`. Api khi đó chạy consumer `notification` (`tickets.issued`), job `email.send` trên `notification.job` (SMTP theo `SMTP_*` của api, hoặc `LOGGED`) và tự phục vụ `/v1/admin/emails*`, trạng thái đơn đọc thẳng từ `orders`. **Gateway không cần sửa:** upstream `notification` trong cả hai `nginx.conf` có api làm server `backup`, nên khi notification bị scale về 0 (kết nối lỗi) nginx chuyển `/v1/admin/emails*` sang api. Khi api ở `NOTIFICATION_MODE=service` mà notification không với tới được, api trả `503 SERVICE_UNAVAILABLE` (`Retry-After: 1`, log WARN, counter `dticket_notification_backup_hits_total` tăng: đặt alert khi > 0), sau xác thực staff. Muốn ép route về api ngay cả khi notification còn chạy thì đổi `proxy_pass http://notification;` thành `proxy_pass http://api_stub;` trong `location /v1/admin/emails` rồi build lại/reload `web`. Chỉ được có **một** nơi gửi mail: luôn scale notification về 0 trước (chạy song song không gửi trùng vì `email_message` UNIQUE(order_id) và mỗi job chỉ một runner nhận, nhưng hai nơi phục vụ route và hai cấu hình SMTP). Kết hợp với `TICKETING_MODE=inprocess` thì email được xếp ngay trong tx phát vé, không phụ thuộc Kafka. Quay lại: `NOTIFICATION_MODE=service` cho api, rồi scale notification về 1. Kiểm tra: DLQ `dticket.dlq.notification.v1` rỗng (khi deploy cuốn chiếu, api cũ ghi `public.email_message` thất bại và bản ghi có thể vào DLQ: replay bằng `cmd/kafkatopics dlq-replay -group notification`, consumer chống trùng theo đơn), `notification.job` không còn `email.send` tồn đọng, resend trả 503 `SERVICE_UNAVAILABLE` nghĩa là notification không gọi được gRPC commerce (`COMMERCE_GRPC_ADDR`, api `API_GRPC_ADDR` :9023).
- **Projection khách hàng (GO-API-84):** `POST /v1/me/orders` đọc người mua từ `commerce.customer_proj` (consumer `commerce.customer-projection` nạp từ `identity.customer.state`, topic `dticket.identity.customer-state.v1`, group **chặn** khi lỗi, `alert=P1`, metric `dticket_kafka_consumer_blocked`). Chỉ gọi gRPC `identity.v1.ProfileService/GetBuyerProfile` (deadline 300 ms) khi chưa có dòng hoặc dòng có `version` nhỏ hơn claim `cv` của access token; đếm ở `dticket_customer_proj_fallback_total{reason="miss|stale"}` (k6: < 0.1 % số hold). Identity không trả lời → `503 SERVICE_UNAVAILABLE` (`Retry-After: 1`, `dticket_customer_proj_fallback_errors_total`), không bao giờ tạo đơn khi không biết trạng thái khách. Token cũ không có `cv` được coi là 0. Chặn khách tăng version nhưng token phát trước lúc chặn mang `cv` cũ nên không ép fallback: trong khoảng trễ relay (< 1 s) lệnh chặn được giữ bởi BuyerAuth (marker Redis, tập locked từ PG), và identity không cấp token mới cho khách bị khoá. Khách có sẵn trước tính năng: từ GO-API-85 migration `identity/00002` tự ghi một sự kiện trạng thái cho mỗi khách khi deploy (lô 1000, không tăng version, chạy lại vô hại); `cmd/identity -backfill-customer-state` vẫn còn để chạy tay khi cần. Rollback: `CUSTOMER_SOURCE=table` cho api (đọc thẳng `identity.customer`; role không phải owner cần `backend/migrations/ops/grant-identity-to-commerce.sql`; consumer vẫn chạy nên quay lại `projection` không cần nạp lại). Kiểm tra: `SELECT count(*) FROM commerce.customer_proj` gần bằng `customer`, consumer lag về 0.
- **Trạng thái bán của sự kiện (GO-API-86, GO-API-87):** mỗi lần admin ghi event / show / loại vé, catalog tăng `event.state_version` và ghi snapshot `catalog.event.state` (topic compact `dticket.catalog.event-state.v1`); sau khi commit, route admin đẩy ngay snapshot đó sang commerce (`SaleControlService/ApplyEventState`, trong api, 6 s) rồi mới trả lời; consumer `commerce.catalog-projection` (**chặn** khi lỗi, `alert=P1`, không DLQ) áp lại sau (no-op, `already_applied`). Đẩy lỗi → catalog vẫn trả 2xx kèm `details.propagation = "pending"` (log WARN), Kafka áp khi commerce sống lại. Ngừng bán / mở lại / huỷ sự kiện / huỷ suất là lệnh của commerce (`SaleStateService`): lệnh chạy và commit **trước** transaction của catalog (khoá `sale_event` → `sale_show` FOR UPDATE, `lock_timeout 5s`, chờ mọi hold đang chạy; xếp job `orders.cancel_show` cho mỗi suất bị huỷ). Lệnh lỗi → admin nhận `503` (`SERVICE_UNAVAILABLE` hoặc `ADMIN_BUSY_RETRY`), catalog không đổi; lặp lại lệnh là no-op. `SALE_STATE_SOURCE=projection` (mặc định từ GO-API-87): giữ chỗ, đơn, thanh toán và guard khoá / đọc `commerce.sale_event` → `sale_show` FOR SHARE, nên ngay khi lệnh ngừng bán / huỷ trả lời thì mọi hold sau đó bị từ chối (không có cửa sổ). Job `orders.cancel_show` quyết định theo `commerce.sale_*` lúc chạy (sự kiện huỷ → mọi đơn của sự kiện theo `orders.event_id`, kể cả suất tạo trong lúc huỷ; suất huỷ → đơn của suất): PENDING_PAYMENT → nhả hold + CANCELLED, PAID / PARTIALLY_REFUNDED → refund `SALE_CANCELLED`; chạy lại vô hại; một đơn lỗi → log ERROR `alert=P1`, job lùi lịch (backoff) và không bao giờ bị bỏ. **Rollback:** `SALE_STATE_SOURCE=catalog` cho api (đường mua đọc lại bảng catalog; job `orders.cancel_show` đợi, lùi lịch, tới khi bảng catalog cũng thấy lệnh huỷ — sau 10 lần liên tiếp log `alert=P1`: lặp lại lệnh huỷ của admin). Consumer cũ `orders.cancel` đã bỏ; migration 00024 xoá cursor `orders.cancel`, xếp lại các job `orders.cancel_show` đã xong (no-op của GO-API-86) và tạo index `orders_event_status`. Deploy: dừng api cũ trước migration (compose làm vậy). Job `catalog.projection.drift` (60 s, chạy trong catalog từ GO-API-89) tìm sự kiện commerce áp chậm, đẩy lại snapshot và xuất `dticket_projection_drift` (số sự kiện vẫn trễ; bỏ qua event đổi trong 30 s gần nhất); khác 0 kéo dài → kiểm tra commerce / lag consumer; lệch sale_state → lặp lại lệnh admin (`commerce -check-projection` so cả sale_state). `cmd/migrate -backfill-event-state` (compose và `pnpm db:seed` đã chạy) ghi snapshot cho mọi event và áp ngay vào projection; chạy lại vô hại.
- **Tồn kho tách khỏi catalog (GO-API-88):** catalog giữ **định nghĩa** loại vé (`catalog_ticket_type_def`: mã, tên, giá, kiểu, khu, trạng thái, thời gian bán, giới hạn mỗi đơn; snapshot `catalog.event.state` mang chúng kèm `initialCapacity` / `inventoryBuckets`), commerce giữ **tồn kho** (`ticket_type` = dòng tồn kho có bản sao cột định nghĩa do projection cập nhật, `ticket_type_bucket`, `show_seat`, `show_section`). Dòng tồn kho của loại vé mới do projection tạo lần đầu thấy (push sau commit). Backoffice gọi `InventoryAdminService` / `ReportService` của commerce: sức chứa / số ngăn (`SetCapacity` chạy **trước** transaction của catalog; khoá `sale_event` → `sale_show` FOR UPDATE, chờ hold đang chạy, `lock_timeout` + `statement_timeout` 5 s → `503 ADMIN_BUSY_RETRY`, `Retry-After: 2`; `409 CAPACITY_BELOW_COMMITTED` giữ nguyên `details`), xoá loại vé (`DeleteTicketType` trước, rồi xoá định nghĩa), tạo / gán ghế (`MaterializeSeats` nhận layout + `show_section` + view box; `AssignSeats`), đổi sơ đồ (`CountCommittedSeatsByVenue` → `SEATMAP_IN_USE`), số liệu trang admin (`GetInventory`, `GetEventSales`; lỗi → trang vẫn trả, có `degraded: true`). Lệnh commerce xong mà transaction catalog lỗi → lặp lại thao tác (idempotent). `INVENTORY_ADMIN=grpc` (mặc định; trong api là gọi loopback tới chính `:9023`, caller `catalog`; dưới mTLS cần `CATALOG_GRPC_TLS_CERT` / `CATALOG_GRPC_TLS_KEY` SAN `catalog`) | `inprocess` (rollback). Số vé còn lại công khai: commerce đăng `inventory.availability` mỗi 500 ms (lease `inventory.availability`, chỉ các suất có `ticket_type` / `ticket_type_bucket` / `show_seat` đổi `updated_at`, nhìn lại 10 s) lên topic compact `dticket.commerce.availability.v1`; consumer `catalog.availability` (DLQ sau 5 lần) ghi `catalog.availability_proj` (giữ `as_of` mới nhất); trang sự kiện đọc ở đó khi `AVAILABILITY_SOURCE=projection` (mặc định, trễ ≤ ~1 s) | `tables` (rollback: đọc thẳng bộ đếm). `GET /v1/shows/{id}/seats` và `/v1/admin/risk-flags*` thuộc commerce (nginx upstream `commerce`; rollback tới GO-API Task 12: trỏ về `api_stub`). Migration 00025 backfill định nghĩa từ `ticket_type`, bỏ FK `show_seat.seat_id → seat` (suất giữ bản sao ghế; nhập lại sơ đồ xoá hẳn ghế cũ), thêm `sale_show.venue_id`. Deploy: dừng api cũ trước migration.
- **Catalog tách ra, api thành commerce (GO-API-89):** `cmd/catalog` (HTTP :4022, gRPC :9022 chỉ health, health/metrics :9122; role `svc_catalog`, `search_path=catalog`) phục vụ `/v1/events*`, backoffice `/v1/admin/*` (trừ e-mail và risk flag), ảnh bìa (`media.process`, `media.abandoned`), relay `catalog.outbox`, consumer `catalog.availability`. `cmd/commerce` (bản cũ `cmd/api`, :4023 / gRPC :9023 / :9020; role `svc_commerce`, `search_path=commerce`) giữ đơn, thanh toán, tồn kho, guard, risk, relay `commerce.outbox` (`dt-seq-src=commerce`). `cmd/api` còn là alias của commerce một bản phát hành (log WARN). Migration 00026 chuyển bảng sang schema `catalog` / `commerce` (`catalog_ticket_type_def` → `catalog.ticket_type`; `commerce.ticket_type` là dòng tồn kho), bỏ các FK giữa hai schema; `catalog/00002` và `commerce/00002` chuyển job đang chờ, lease, audit và dòng outbox chưa gửi; `commerce.outbox_seq` đặt trên `max(public.outbox.seq) + 1 000 000`. Catalog gọi commerce qua gRPC (caller `catalog`, `COMMERCE_GRPC_ADDR`): ngừng bán / mở lại / huỷ (commerce trước; commerce không với tới → 503, catalog không đổi), đẩy snapshot, sức chứa / ghế / số liệu. Khoá tuần tự lệnh bán của một sự kiện (advisory lock) nằm trong tiến trình catalog, trên pool riêng (`CATALOG_SALE_LOCK_PG_MAX_CONNS`, 4), không giữ kết nối của request. **Drift:** catalog chạy job `catalog.projection.drift` (60 s, có lease): so `event.state_version` của mọi sự kiện chưa ENDED (bỏ qua sự kiện đổi trong 30 s gần nhất) với version commerce đã áp (`SaleControlService/GetAppliedVersions`), đẩy lại snapshot đã commit của sự kiện bị trễ (tự chữa các phản hồi `propagation: pending`); số sự kiện vẫn trễ sau khi đẩy lại là `dticket_projection_drift` (khác 0 → log ERROR `alert=P1`: kiểm tra commerce / gRPC, Kafka `commerce.catalog-projection`). `commerce -check-projection` (DSN owner, so trực tiếp hai schema, thoát 1 khi có drift) vẫn dùng được để kiểm tra tay. Snapshot `order.paid`: thông tin hiển thị lấy từ projection của commerce (địa chỉ = tên tỉnh/thành của venue, migration 00027 điền cho các dòng cũ); projection chưa có thông tin → vẫn thanh toán, trường hiển thị rỗng, log WARN + `dticket_order_snapshot_incomplete_total`. Migration 00026 giao các job cũ đang chờ trong `public.job`: `tickets.issue` → `ticketing.job` (kèm snapshot + `order_state` dựng từ đơn), `email.send` → `notification.job`; job của queue không còn ai chạy → migration dừng, báo tên queue. **Rollback (sau Task 12, image trước Task 12 không chạy được trên schema mới):** (1) dừng catalog và commerce; (2) `cmd/migrate -down-service=commerce` rồi `-down-service=catalog` (Down 00002 chuyển mọi dòng outbox — cả lịch sử đã publish, giữ seq / published_at —, job, periodic_lease, audit_log, inbox về bảng public; `public.outbox_seq` được nâng lên trên các seq đó); (3) goose Down chuỗi legacy về 25 (00027, rồi 00026: bảng, kiểu enum, FK về lại public); (4) chạy image trước (api). Mất: `commerce.sale_show.name` (bản sao, snapshot sau điền lại). Không quay lại: các job `tickets.issue` / `email.send` 00026 đã giao cho ticketing / notification (hai service đó chạy chúng). `SALE_STATE_SOURCE=catalog` chỉ là rollback của Task 10 (trước Task 12). `INVENTORY_ADMIN=inprocess` không còn (catalog từ chối khởi động). Deploy: dừng api cũ trước migration.
- **Identity tách thành dịch vụ (GO-API-85):** `cmd/identity` (HTTP :4021, gRPC :9021, nội bộ :9121) giữ `/v1/auth/*`, `/v1/me`, `/v1/me/account`, `/v1/me/password`, `/dev/*`; nginx định tuyến các đường dẫn đó tới upstream `identity` ở cả :80 và facade :4020 (bảng route cũ của api cho e2e, tools, k6), còn `/v1/me/orders*` và phần còn lại tới api (:4023). Bảng `customer`, `session`, `otp_challenge` (và extension `citext`) nằm ở schema `identity` (migration 00022; FK `orders_customer_id_fkey`, `risk_flag_customer_id_fkey` đã bỏ). Api và queue xác thực token qua JWKS của identity (cache 5 phút, kid lạ refetch tối đa 1 lần/30 s, identity chết vẫn dùng khoá đã cache thêm 1 giờ; không gọi identity theo từng request). Tập khách bị khoá cho BuyerAuth: api đọc `commerce.customer_proj`, queue gọi `CustomerAdminService/ListLockedCustomers` mỗi 2 s (lỗi thì giữ tập cũ), marker Redis `id:blocked:{cid}` do identity đặt khi chặn. Chặn/mở khách (trang phòng chờ, "Chặn khách" của cờ rủi ro) đi qua `CustomerAdminService` (6 s, không retry tự động; identity không trả lời → 503, không có gì thay đổi). Dev: `POST /dev/customers/{id}/status` thay cho `UPDATE customer`.
- **Rollback identity về api (GO-API-85):** (1) dừng identity: `docker compose -p dticket-full --profile full up -d --scale identity=0` (k8s: `replicas: 0`); (2) nếu api không chạy bằng owner: `psql -f backend/migrations/ops/grant-identity-to-commerce.sql`; (3) `IDENTITY_MODE=inprocess CUSTOMER_SOURCE=table IDENTITY_GRPC=api:9023 IDENTITY_GRPC_SERVER_NAME=commerce docker compose -p dticket-full --profile full up -d --no-deps api queue-http` (api chạy identity trên pool `search_path=identity`, đăng ký `ProfileService` + `CustomerAdminService` trên :9023, relay `identity.outbox`; queue gọi gRPC của api). Với mTLS (prod) `IDENTITY_GRPC_SERVER_NAME=commerce` là **bắt buộc** cho cả api và queue: api phục vụ dịch vụ identity bằng chứng chỉ `commerce` của nó, mặc định client chờ tên `identity` nên bắt tay TLS thất bại (queue không làm mới được tập khách bị khoá, chặn/mở khách trả 503). Ở dev/compose (plaintext) biến này vô hại; (4) nginx: đổi `server identity:4021` của upstream `identity` thành `api:4023` rồi rebuild/reload `web` (tại chỗ: `docker compose … exec web sh -c "sed -i 's/server identity:4021 resolve/server api:4023 resolve/' /etc/nginx/nginx.conf && nginx -s reload"`). Kiểm tra: `/dev/token` qua :4020, `GET /v1/me` qua :8080, chặn khách từ trang phòng chờ rồi đơn của khách đó bị 403. Quay lại: `up -d identity`, `up -d --no-deps --force-recreate web`, `up -d --no-deps api queue-http` (không đặt các biến trên, kể cả `IDENTITY_GRPC_SERVER_NAME`), thu hồi grant (`REVOKE SELECT ON identity.customer FROM svc_commerce; REVOKE USAGE ON SCHEMA identity FROM svc_commerce;`). Token vẫn hợp lệ qua cả hai chiều vì identity và api dùng cùng `IDENTITY_PRIVATE_JWK`. Deploy tiến: migration trước, identity trước api.
- **Rollback schema dịch vụ (GO-API-81):** `cmd/migrate -down-service=<schema>` đưa chuỗi migration của một schema về 0. Rollback chuỗi legacy xuống dưới `00018` cần làm bước đó trước cho mọi schema đã chạy migration sau `00001_init`. `00018` Down từ chối (không đổi gì) khi bất kỳ bảng nào trong 6 schema còn dữ liệu: nó không bao giờ xoá dữ liệu. Role `dticket` có `search_path = public, commerce, …`; bảng trùng tên (`outbox`, `inbox`, `job`, `periodic_lease`, `audit_log`) nên ghi rõ schema trong psql.
- Chưa có runbook riêng cho checkout và thanh toán. Cần viết từ [flows.md](flows.md) và bảng sự cố ở spec 07 §8.

## Reset DB dev

Các migration đã bị sửa trực tiếp, nên volume cũ sẽ báo lỗi thiếu cột (`42703`).
- **Full stack:** `pnpm full:down -v`, sau đó `pnpm full:up`. Bước `migrate -seed` chạy tự động.
- **Dev stack:** `docker compose --profile dev down -v`, sau đó `pnpm dev` (lệnh này đã gồm `db:seed`).
- **Seed** (`backend/migrations/seed/dev.sql`): sự kiện mẫu đã có ảnh cover, phương thức MOCK.
- **Bật/tắt phòng chờ của một sự kiện ở dev stack (2026-11-29):** sự kiện mới seed chưa có phòng chờ, khách mua thẳng. Bật bằng backoffice (`http://localhost:8081/backoffice/`, mã nhân viên UUID bất kỳ khi `STAFF_AUTH_MODE=mock`) → sự kiện → tab "Phòng chờ" → công tắc, hoặc bằng curl vào queue-http (`:3000`, header `X-Dev-Staff: <uuid bất kỳ>`): `curl -X POST -H 'X-Dev-Staff: <uuid>' -H 'Content-Type: application/json' -d '{"maxActive":1}' http://localhost:3000/admin/v1/waiting-room/events/<eventId>/on` (và `…/off`; `GET …/events/<eventId>` xem trạng thái và số liệu). Sự kiện phải `PUBLISHED` hoặc `ON_SALE`, không thì `409 EVENT_NOT_SELLABLE`. Cổng không tự tắt; tắt tay, hoặc huỷ sự kiện. Phải có controller chạy (`pnpm dev` đã gồm) thì cổng mới chuyển sang ACTIVE. `pnpm full:down -v` xoá mọi cổng.
- **Sự kiện có sơ đồ ghế:** `pnpm dev:seed-seated` tạo "Hoà nhạc Mùa Đông" (`/events/hoa-nhac-mua-dong`) ở Nhà hát Hoà Bình: 272 ghế, 3 khu VIP / Thường / Ban công. Script đi qua admin API như staff làm tay, chạy lại nhiều lần được. Sơ đồ nằm ở `tools/dev/seatmaps/nha-hat-hoa-binh.json` và cũng dùng được để thử upload trong backoffice.
- **Sự kiện demo có ảnh thật (GO-API-72):** `pnpm dev:seed-seated` chạy `tools/dev/seed-demo.ts` ở cuối (chạy riêng được: `pnpm dev:seed-demo`). Script upload 8 ảnh trong `tools/dev/covers/` (nguồn và giấy phép ở `CREDITS.md`) qua presign, PUT, `media.process` rồi đặt `coverMediaId`: hai sự kiện có sơ đồ đổi ảnh placeholder, thêm 6 sự kiện GA (concert, EDM, kịch, hài độc thoại, bóng đá giao hữu, indie). Ảnh của `tools/dev/covers/` có nguồn, tác giả và giấy phép (Unsplash License) trong `tools/dev/covers/CREDITS.md`, mỗi dòng theo tên file. Script không bật phòng chờ cho sự kiện nào. Cần queue worker chạy để ảnh READY. Chạy lại nhiều lần được; sự kiện đã mở bán chỉ được thay ảnh khi còn ảnh placeholder của dev seed. Lệnh reset đầy đủ: `pnpm full:down -v && pnpm full:up && pnpm dev:seed-seated`.
- **Đăng nhập trên dev stack (2026-11-29):** `/login` có tab "Tên đăng nhập" và tab "Số điện thoại". Tài khoản seed không có mật khẩu, nên lần đầu phải đi tab SĐT hoặc `/signup`: SĐT → OTP (dev hiện `devCode` kèm nút "Điền mã") → form "Thông tin tài khoản" (tên đăng nhập `[a-z][a-z0-9._]{2,29}`, mật khẩu 8–72 ký tự có chữ và số, không trùng tên đăng nhập hay SĐT). Sau đó đăng xuất rồi đăng nhập bằng tên đăng nhập + mật khẩu ở tab đầu. Quên mật khẩu: tab SĐT với `reset=1` ("Quên mật khẩu?"), OTP, rồi đặt mật khẩu mới ở `/account#password` không cần mật khẩu cũ (trong 15 phút). Token `/dev/token` không đổi được mật khẩu (không có hàng session). Muốn thử lại một khoá: xoá khoá `identity:pw:fail:*` trong Redis dev.
- **Tài khoản người mua (dev):** `/signup` (SĐT, rồi form tài khoản) hoặc `/login`. Khi `IDENTITY_DEV=1` và `OTP_MODE=log`, response của `otp/request` có `devCode` và trang hiện mã OTP kèm nút "Điền mã". Chưa đăng nhập thì nút "Mua vé" chuyển sang trang đăng nhập.
