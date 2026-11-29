# Vận hành

## Biến môi trường

Nguồn: `backend/internal/api/config.go` cho api, `backend/internal/wr/config/config.go` cho queue, và `.env.example`.

**Quy tắc chung:** `DevEnv` đúng khi `APP_ENV` là `development` hoặc `test` (và `NODE_ENV` khác `production`). Mọi tiện ích dev đều bị `LoadConfig` **từ chối** khi không ở DevEnv, nên tiến trình sẽ không khởi động.

### api: cốt lõi
| Biến | Mặc định | Ghi chú |
|---|---|---|
| `API_PORT` (tên cũ `API_STUB_PORT`) | 4020 | |
| `DATABASE_URL`, `REDIS_URL` | – | bắt buộc |
| `WR_JWKS_URL` | `http://localhost:$QUEUE_HTTP_PORT/wr/v1/.well-known/jwks.json` | dùng để verify admission JWT |
| `API_TASK_COUNT` | 1 | số task api chia nhau `holdRate` khi Redis chết |
| `PG_MAX_CONNS` | 10 | pool cho request |
| `WORKER_PG_MAX_CONNS` | 8 (tối thiểu 2) | pool cho job runner; nên ≥ batch của queue bận nhất (8) |
| `RISK_PG_MAX_CONNS` | 2 (tối thiểu 1) | pool risk, cũng là giới hạn số đánh giá chạy đồng thời |
| `TRUST_PROXY_HOPS` / `TRUST_PROXY_CIDRS` | 0 | IP client; dev đặt 1 cho nginx. Ảnh hưởng tới luật `IP_FANOUT_ORDER` |
| `LOG_LEVEL`, `APP_ENV` | | |

Mỗi task api mở tối đa 10 + 8 + 2 = **20 kết nối PG**. Khi đặt `max_connections` hoặc PgBouncer, cộng thêm queue: `PG_POOL_MAX` mặc định 25 cho role http, 10 cho role controller, nhân với số replica. Công thức có trong `.env.example` (khoảng dòng 97–112).

### api: identity và staff
| Biến | Mặc định | Ở prod |
|---|---|---|
| `IDENTITY_ISSUER` / `IDENTITY_AUDIENCE` | `dticket-identity` / `web` | |
| `IDENTITY_PRIVATE_JWK`, `IDENTITY_KID` | dev dùng khoá tạm | bắt buộc |
| `OTP_MODE` | `log` | chưa có provider thật (log là chế độ duy nhất) |
| `OTP_PEPPER` | dev có mặc định | bắt buộc |
| `IDENTITY_DEV=1` | tắt | bật `/dev/token`, `/dev/login`, `/dev/otp/last`; **chỉ ở DevEnv** |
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
| `orders.cancel` | định kỳ | – | 5 s | `orders/expire.go:51` |
| `payments.reconcile` | định kỳ (`EveryMax` lease 1 giờ) | – | mỗi giờ, chỉ thực sự chạy 03:00–09:00 VN, một lần mỗi ngày | `payments/reconcile.go:120` |
| `inventory.invariants` | định kỳ | – | 1 giờ | `payments/reconcile.go:124` |
| `idempotency.cleanup` | định kỳ | – | 1 giờ | `cmd/api/main.go:213` |
| `risk.cleanup` | định kỳ | – | 1 giờ | `cmd/api/main.go:218` |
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
- **Projection khách hàng (GO-API-84):** `POST /v1/me/orders` đọc người mua từ `commerce.customer_proj` (consumer `commerce.customer-projection` nạp từ `identity.customer.state`, topic `dticket.identity.customer-state.v1`, group **chặn** khi lỗi, `alert=P1`, metric `dticket_kafka_consumer_blocked`). Chỉ gọi gRPC `identity.v1.ProfileService/GetBuyerProfile` (deadline 300 ms) khi chưa có dòng hoặc dòng có `version` nhỏ hơn claim `cv` của access token; đếm ở `dticket_customer_proj_fallback_total{reason="miss|stale"}` (k6: < 0.1 % số hold). Identity không trả lời → `503 SERVICE_UNAVAILABLE` (`Retry-After: 1`, `dticket_customer_proj_fallback_errors_total`), không bao giờ tạo đơn khi không biết trạng thái khách. Token cũ không có `cv` được coi là 0. Chặn khách tăng version nhưng token phát trước lúc chặn mang `cv` cũ nên không ép fallback: trong khoảng trễ relay (< 1 s) lệnh chặn được giữ bởi BuyerAuth (marker Redis, tập locked từ PG), và identity không cấp token mới cho khách bị khoá. Khách có sẵn trước tính năng: chạy một lần `go run ./backend/cmd/identity -envfile -backfill-customer-state` (lô 1000, mỗi lô một tx; không chạy thì đơn đầu tiên của mỗi khách đi fallback rồi tự nạp projection). Rollback: `CUSTOMER_SOURCE=table` cho api (đọc thẳng bảng `customer` như trước; consumer vẫn chạy nên quay lại `projection` không cần nạp lại). Kiểm tra: `SELECT count(*) FROM commerce.customer_proj` gần bằng `customer`, consumer lag về 0.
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
