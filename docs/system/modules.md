# Module backend (`backend/internal/*`)

Mỗi mục ghi bốn thứ: package làm gì, API chính, ai gọi nó, bảng nó sở hữu và bất biến nó giữ. Chi tiết luồng ở [flows.md](flows.md).

## Package theo dịch vụ (từ plan services-split)

Một module Go (`github.com/dticket/backend`), mỗi dịch vụ một binary. Một package chỉ được dùng bảng của schema dịch vụ chạy nó (role PG chặn phần còn lại). Bảng dịch vụ đầy đủ: [architecture.md](architecture.md#bản-đồ-dịch-vụ).

| Dịch vụ (binary) | Package | Schema |
|---|---|---|
| identity (`cmd/identity`) | `identity`, `blocklist` (marker Redis, bên ghi) | `identity` |
| catalog (`cmd/catalog`) | `catalog`, `catalogadmin` (trừ e-mail và risk), `media`, `htmlsafe` | `catalog` |
| commerce (`cmd/commerce`, alias `cmd/api`; khởi tạo ở `commerce/app`) | `orders`, `orders/saleproj`, `inventory`, `inventory/admin`, `inventory/availability`, `payments`, `guard`, `risk`, `idempotency`, `ratelimit`, `commerce/commercehttp`, `wr/apihealth` (bên ghi) | `commerce` |
| waiting-room (`cmd/queue`) | `wr/*` | `waitingroom` |
| ticketing (`cmd/ticketing`) | `tickets`, `checkin` (soát vé: cổng, thiết bị, quét, CSV) | `ticketing` |
| notification (`cmd/notification`) | `notification`, `notification/admin`, `mail` | `notification` |
| eventlog (`cmd/eventlog`, GO-API-131) | `eventlog`, `platform/pii` | không có schema Postgres; ClickHouse database `eventlog` |
| dùng chung | `platform/*`, `pgerr`, `jobs`, `outbox`, `api` (config, router, `RenderError`, `BuyerAuth`), `contracts/wrredis`, `testkit` | – |

Các rollback `*_MODE=inprocess` cho commerce chạy luôn package của dịch vụ khác (`tickets`, `mail`, `identity`) trên pool `search_path` của schema đó, nên cần DSN owner ([operations.md](operations.md#cờ-khởi-động-và-rollback)).

## Nền tảng

### `platform`
- **Trách nhiệm:** đọc env và `.env` (`envfile.go`), tạo pool PG (`NewPGPool`), Redis, logger, healthcheck, kiểm text (`ValidText`, `PlainText`: cấm NUL và ký tự điều khiển), cờ prod/dev (`IsDevelopment`).
- **Quy tắc:** mọi giá trị không phải `development|test` đều coi là production.

### `pgerr`
- **API:** `Code(err)`, `Constraint(err)`, `Is(err, code, constraint)`, `TxRetry[T](ctx, pool, hot, fn)`.
- **Hành vi của `TxRetry`:**
  - Khi `hot=true`, đầu tx đặt `SET LOCAL lock_timeout='2s', statement_timeout='5s'`.
  - Chỉ retry `40P01` và `55P03`, tối đa 2 lần, mỗi lần mở tx mới.
  - Luôn có deferred rollback, nên panic không làm treo tx.

### `jobs`
- **Trách nhiệm:** hàng đợi job trên bảng `job` và runner cho tác vụ định kỳ (07 §4.4).
- **API:** `Enqueue(ctx, tx, queue, dedupeKey, payload, runAt)` ghi trong tx nghiệp vụ, `ON CONFLICT (dedupe_key) DO NOTHING`. `NewRunner(pool, log)`, `Handle(queue, h, lease, batch)`, `Every(name, period, fn)`, `EveryMax(name, period, maxRun, fn)`, `Run(ctx)`, `ErrRetryAt{At}`.
- **Bất biến:**
  - Claim bằng một CTE `FOR UPDATE SKIP LOCKED`.
  - Mỗi lần finish có fencing `AND attempts=$claimed AND done_at IS NULL`.
  - Job trong một batch chạy song song, mỗi handler bị cắt khi hết lease (lease cũng là timeout cứng của handler).
  - Job chạy quá `max_attempts` bị đưa vào dead-letter.
  - Tác vụ định kỳ giữ dòng `periodic_lease`, không giữ kết nối trong lúc chạy.
  - Handler phải idempotent và an toàn khi bị gọi đồng thời.
- **Bảng:** `job`, `periodic_lease`.

### `outbox`
- **API:** `Add(ctx, tx, aggregate, key, type, payload)`, id là UUIDv7, `seq` từ sequence của schema. Gọi **sau** khi đã khoá dòng aggregate của `key` (static test kiểm).
- **Bảng:** `outbox` của schema đang chạy (`id`, `seq`, `aggregate`, `key`, `type`, `payload`, `traceparent`, `created_at`, `published_at`, `topic`, `parked_at`, `parked_reason`; index `outbox_unpublished (seq) WHERE published_at IS NULL`).
- **Bên đọc:** chỉ relay của dịch vụ đó ([flows.md](flows.md#161-outbox-và-relay)). Rollback `WR_ORDER_EVENTS=outbox` cho phòng chờ poll `commerce.outbox` (`order.paid`).

### `platform/proxyaddr`, `platform/reqinfo`
- `proxyaddr`: IP client sau proxy tin cậy (đi ngược `X-Forwarded-For`), dùng chung queue và identity.
- `reqinfo`: IP client + `X-Device-Hash` của request; phòng chờ và checkout (orders, risk) dùng chung để IP / thiết bị cùng nghĩa trong hai bảng cờ.

### `platform/kafkax`, `platform/outboxrelay`
- **`kafkax`:** producer idempotent đồng bộ, consumer group (commit sau hiệu ứng, thử 5 lần, DLQ hoặc chặn, `StartLookback`), bảng topic và `EnsureTopics`, `ReplayDLQ`, helper `inbox`. Metric `dticket_kafka_consumer_blocked{group}`, `dticket_kafka_dlq_total{group}`, `dticket_kafka_consumer_retries_total{group}`.
- **`outboxrelay`:** relay một leader mỗi schema, bảng route theo schema (`routes.go`), park, `Cleanup`. Metric `dticket_outbox_pending`, `_oldest_pending_seconds`, `_unrouted`, `_parked` (`{schema}`, chỉ leader xuất), `dticket_relay_published_total{topic}`.

### `platform/grpcx`, `platform/jwks`, `platform/health`, `platform/metrics`, `platform/tracing`
- **`grpcx`:** server (chuỗi interceptor, deadline bắt buộc ngoài dev, allowlist `authz.go`, mTLS `GRPC_TLS_*`), client `Dial` (retry đọc), lỗi `Error` / `HTTPError` mang envelope HTTP qua hop. `TestErrorReasonsMapped` bắt mọi mã `RenderError` phải có trong bảng ánh xạ.
- **`jwks`:** cache JWKS Ed25519 (5 phút, kid lạ refetch tối đa 1 lần/30 s, stale-if-error 1 giờ). Dùng cho token người mua (JWKS identity) và admission (JWKS queue).
- **`health`:** `/healthz`, `/readyz` (chỉ PG là phụ thuộc chết; Redis, Kafka chỉ báo), `/metrics`, trên cổng nội bộ của mỗi dịch vụ.
- **`metrics`:** registry Prometheus dùng chung. **`tracing`:** OpenTelemetry, chỉ xuất khi đặt `OTEL_EXPORTER_OTLP_ENDPOINT`.

### `contracts/wrredis`
- **Trách nhiệm:** hợp đồng khoá Redis và Lua dùng chung giữa phòng chờ (chủ) và guard của commerce (`cfg`, `boot`, `e:{cid}`, `rv`, `rvc`, `bucket2`, `stats`, `armed`, `hold_budget.lua`, sức khoẻ route). Golden test ở cả hai phía.

### `api`
- **Trách nhiệm:** `Config`/`LoadConfig` của commerce (`config.go`), `CatalogConfig` (`catalog_config.go`), `LoadIdentityConfig`, xem [operations.md](operations.md); router, `RenderError`, `RenderGRPCError`, `BuyerAuth` (verify JWT qua JWKS của identity, kiểm block marker và tập locked, claim `phone_verified`, `cv`).

### `htmlsafe`
- **Trách nhiệm:** allowlist HTML cho `description_html` của sự kiện, dùng cả khi ghi lẫn khi đọc công khai.

## Danh tính, chặn khách, phòng chờ

### `identity`
- **Trách nhiệm:** đăng nhập OTP qua email hoặc SMS, **đăng nhập tên đăng nhập + mật khẩu (2026-11-29)**, hồ sơ và tài khoản người mua, refresh cookie `dt_rt` (HttpOnly, SameSite=Strict), JWKS, logout. Route `/dev/token|login|otp/last` chỉ có ở dev.
- **Mật khẩu (`password.go`):** `HashPassword(ctx, plain)` và `VerifyPassword` (argon2id, PHC chặt: đúng `v=19` và đúng ba tham số `m,t,p`, trong cận `m ≤ 65536, t ≤ 4, p ≤ 4`; so sánh `subtle.ConstantTimeCompare`), `CheckPasswordPolicy`, `NormalizeUsername`, `dummyHash` (tính ở `New`). Mọi lần băm hoặc kiểm đi qua `argonSem`, `2 × GOMAXPROCS` chỗ, chờ tối đa 2 giây rồi `503` (`errUnavailable`), chỗ trả lại bằng `defer`.
- **Route (`handler.go`, `profile.go`):** `POST /v1/auth/password/login` (limiter `identity:pw:fail:user:<HMAC>` 5 và `…:ip:<ip|/64>` 20, cửa sổ 15 phút, thất bại tính trước, lỗi không phải sai mật khẩu thì hoàn lại; fail closed khi Redis lỗi), `GET/PATCH /v1/me`, `PUT /v1/me/account` (một lần, khoá hàng `customer`; `USERNAME_TAKEN` tối đa 30/giờ/khách, `identity:acct:taken:<customerId>`, quá mức 429 trước khi tra cứu), `PUT /v1/me/password` (thu hồi các phiên khác, `revoke_reason = 'logout_all'`; ngoại lệ đặt lại sau OTP ≤ 15 phút, một lần cho mỗi lần đăng nhập OTP). Chi tiết lỗi và giới hạn: spec 04 §7.1–7.2.
- **Email:** `customer.email` là định danh đăng nhập, chỉ do OTP email / Google ghi và đã xác minh. Email hồ sơ ở `customer.contact_email` (PATCH, `emailIfUnset`), không bao giờ thành đăng nhập. `orders` lấy email người mua từ `COALESCE(contact_email, email)`; `risk` vẫn hiện email đăng nhập. Dùng chung quy tắc email ở `platform.NormalizeEmail` (identity không import được `orders`). `api.SessionID(ctx)` trả claim `sid`.
- **Giới hạn đã biết:** access token của phiên bị thu hồi vẫn sống tới 15 phút ở các route khác, nhưng `PUT /v1/me/password`, `PATCH /v1/me` và `PUT /v1/me/account` kiểm session còn sống (`sessionAlive`, không thì 401); `/dev/token` không có hàng session nên không đổi được mật khẩu.
- **Dev:** `/dev/token` upsert luôn dòng `customer`, với `DevPhone` tổng hợp và `phone_verified_at` khi được yêu cầu.
- **Bảng:** `customer` (thêm `username`, `password_hash`, `password_set_at`, `profile_completed_at` ở 00015; `contact_email` ở 00016), `session` (`auth_method` có thêm `'password'`), `otp_challenge`.

### `blocklist`
- **Trách nhiệm:** marker chặn khách trong Redis (`id:blocked:{cid}`, identity đặt khi khoá) và tập khách bị khoá nạp lại mỗi 2 s qua `LockedSource`, nên mất Redis không làm mở khoá cho ai. Commerce: `commerce.customer_proj`; queue: `CustomerAdminService/ListLockedCustomers` (lỗi giữ tập cũ).
- **Ai dùng:** BuyerAuth (commerce), queue (join, redeem). Nút "chặn khách" của risk và trang phòng chờ gọi `CustomerAdminService.BlockCustomer` của identity.

### `guard`
- **Trách nhiệm:** AdmissionGuard của `POST /v1/me/orders` (06 §7.9): chọn hàng → state → token → verify → revocation → van 2 cho mỗi admission → van 2 toàn cục (Lua atomic).
- **Hàng theo sự kiện (2026-11-28):**
  - Guard đọc body đơn (cùng giới hạn 1 MiB như handler, vượt thì 413), lấy `showId` → `eventId` (cache 30 s; show lạ cache 1 s), rồi Resolve(event) (cache 1 s) ra `qid`. Resolve cũ dùng được tối đa 30 s, quá thì 503.
  - State, van 2 và danh sách thu hồi tính theo từng `qid`. Admission có `qid` khác hàng đã Resolve (claim thiếu coi là `main`) thì 403 `ADMISSION_INVALID`.
  - `ADMISSION_REQUIRED` kèm `queueUrl = /waiting?return=/checkout/{slug}&event={eventId}`.
  - **Một sự kiện chỉ bị gác bởi hàng của chính nó (2026-11-29, GO-API-73):** không có session chưa `ENDED` thì đơn qua không cần admission; `main` chỉ quyết định đơn có body không đọc được `showId`.
  - **Cửa sổ go-live (2026-11-29):** PG đã chỉ hàng của sự kiện nhưng cfg Redis của hàng còn `OFF` thì `503 INVENTORY_BUSY {retryAfterS:1}` bất kể `main` (không rơi về `main`, không cho qua không hàng). Cửa sổ kết thúc (Redis `OFF` trước khi PG `ENDED`) cũng ~1 giây 503. Hàng chưa mở: xem mục `wr/*` bên dưới (`QUEUE_NOT_OPEN`).
- **API:** `Middleware`, `AdmissionJti(ctx)`, `AdmissionIssuedAt(ctx)` (ưu tiên `iatMs`).
- **Hành vi khi Redis lỗi:** lỗi kết nối thì dùng fallback trong tiến trình; OOM thì đóng (fail closed).
- **Nguồn PG (GO-API-91, `queueproj.go`):** `GUARD_QUEUE_SOURCE=projection` đọc `commerce.wr_queue` / `wr_revocation` (consumer `commerce.wr-projection`); `wrpg` (rollback) đọc thẳng `waitingroom.waiting_room_*`. Show → event đọc `commerce.sale_show`. Khi projection không có phiên sống: đọc cfg Redis + dấu `armed` để không mở cửa ([flows.md](flows.md#165-phòng-chờ--commerce)). Job `guard.revocation.cleanup` mỗi giờ.
- **Bảng:** `wr_queue`, `wr_revocation`.

### `wr/*` (phòng chờ, binary `cmd/queue`)
| Package | Việc |
|---|---|
| `core` | logic thuần: phanh, trạng thái, lỗi (`WR_*`) |
| `store` | khoá Redis và các script Lua |
| `pg` | ghi bền `waiting_room_*` |
| `httpapi` | route `/wr/v1/*` (join có Turnstile `wr-join`; redeem có thách `wr-redeem` khi phiên strict / khách bị gắn cờ / join đã fail open; breaker Cloudflare theo phiếu probe của các replica trong Redis `wr:turnstile:votes`, gauge mỗi pod, giới hạn 256 siteverify đang chạy mỗi tiến trình: `turnstile.go`, `turnstile_breaker.go`, GO-API-132; redeem, status, me, release: rời trang mua vé trả suất ngay, spec 06 §7.5a), admin, internal. Mọi route nhận `q` (mặc định `main`; sai thì 400 `WR_QUEUE_INVALID`); `status?event=<uuid>` trả trạng thái hàng đang phục vụ sự kiện (`q` và `event` cùng lúc thì 400). Chỉ `main` và hàng sống có bundle (snapshot 1 s), hàng lạ thì OFF / 409 `WR_OFF`. Cache nginx của status khoá theo `q` và `event`; status chỉ nhận query đúng dạng chuẩn (khác thì 400) |
| `controller` | supervisor dò hàng sống mỗi 2 s và chạy một role (leader, tick, opening, reconcile 5 s, cờ bot, recovery) cho mỗi hàng cộng `main`; leader tự dừng (PG không ghi được / writer trễ > 30 s) và tự chạy lại sau `WR_AUTO_RESUME_HEALTHY_S` khoẻ, không đụng dừng thủ công, đăng báo cáo sức khoẻ mỗi tick (`auto_resume.go`, GO-API-136); role của hàng đã kết thúc còn chạy thêm 10 phút. Sức khoẻ api và độ trễ writer chỉ theo `main`. Ngoài tick (mọi tiến trình controller, GO-API-90/91): consumer `waitingroom.orders`, `waitingroom.availability`, `waitingroom.event-state`, relay `waitingroom.outbox`, dọn carried mỗi giờ. `WR_ORDER_EVENTS=outbox` (rollback): order consumer cũ poll `commerce.outbox` (một cursor, role main) |
| `keys` | ký admission JWT và ticket |
| `adapters` | Turnstile, access-token verifier, staff auth, metrics; projection Kafka: `order_events_kafka.go` (`waitingroom.orders` → nhả admission, `carried_order`), `event_availability_proj.go`, `event_state_proj.go`; bản đọc bảng cho rollback (`PgOutboxSource`, `PgEventAvailability`) |
| `apihealth` | api ghi sức khoẻ route đặt vé để controller phanh |
| `admin` | API admin phiên: khối `health` trên GET gate / session (`health.go`, GO-API-136); registry store theo hàng, thao tác trên hàng của chính session; danh sách session qua mọi hàng (`?eventId=`); chặn khách thu hồi ở mọi hàng sống |
| `config` | env của queue |

**Hàng đợi theo sự kiện (2026-11-28):**
- Session tạo kèm `eventId` chạy trong hàng `queue_id = eventId` (uuid viết thường), nếu không thì `main`. Mỗi hàng một session sống; nhiều hàng sự kiện chạy song song với `main`.
- **Resolve(event) (2026-11-29):** hàng của sự kiện nếu có session `state <> 'ENDED'`; không thì ungated (guard cho qua, `status?event=E` trả OFF với `qid = E`, `opensAt` null). Không bao giờ rơi về `main`; `pg.ResolveQueue` chỉ trả `main` khi `eventID` rỗng.
- **Hàng của sự kiện chưa mở (2026-11-29, GO-API-58):** sự kiện có session riêng `state <> 'ENDED'` mà `prequeue_at > now()` → guard từ chối mọi đơn `409 SALES_CLOSED {reason:"QUEUE_NOT_OPEN", prequeueAt, opensAt}`, dù cửa sổ bán của loại vé đã mở và dù `main` đang sống hay tắt (cùng cache 1 s / cũ tối đa 30 s với Resolve). `status?event=E` khi đó trả status của chính E (OFF kèm `opensAt`), không phải của `main`; trang chờ hiện "Hàng chờ chưa mở. Mở lúc …" và không chuyển đi. Session đã lên lịch của `main` không chặn.
- **Công tắc phòng chờ (2026-11-29, GO-API-74; sửa GO-API-91):** `wr/admin/gate.go` (`Gate`, `GateOn`, `GateOff`, dấu `armed`), `wr/pg/admin.go` (`GateEventRow` share-lock `waitingroom.event_state`, `LiveEventSession`, `EndEventSessions`). Huỷ / kết thúc sự kiện tắt cổng qua consumer `waitingroom.event-state` (catalog không còn `endGate`). Route trên queue-http: `GET /admin/v1/waiting-room/events/{id}` (`{on, session, live:{waiting, activeAdmissions, carried, maxActive, unavailable?}}`; Redis lỗi thì `200` từ PG, `unavailable:true`), `POST …/on` (body tuỳ chọn `maxActive|rate|burst|admissionTtlS`), `POST …/off`. Mã lỗi: `404 EVENT_NOT_FOUND`, `409 EVENT_NOT_SELLABLE {status}`, `409 CONFLICT {reason:"GATE_SWITCHING"}`.
- **Người đã có đơn (carried, GO-API-71/73):** `pg.CarriedOrders(qid, sessionID)` (đơn `PENDING_PAYMENT`, hold ACTIVE chưa hết hạn, `o.event_id = E`, và carried trừ khi `admission_jti` là admission còn sống của session hiện tại: jti rỗng, của session cũ hoặc đã nhả/hết hạn/thu hồi vẫn là carried, nên bật→tắt→bật không cho mua gấp đôi `maxActive`; `ORDER BY expires_at DESC`, tối đa 100.000; `main` trả rỗng). Controller `syncCarried` mỗi nhịp sau `PruneActive` và trước chuyển trạng thái; Lua `sync_carried` ghi `carry:{orderId}` vào `active` và tập đôi `wr:{qid}:carried` (cùng score), `counters.lua` đếm bằng hai ZCOUNT, `prune_active` dọn cả hai, `clear_carried` xoá khi DRAINING → OFF/ENDED hoặc nhịp không còn session sống. Recovery cũng đồng bộ carried. `maxActive` tính cả carried; DRAINING → OFF chỉ chờ người được admit. PG lỗi: member giữ, hết hạn theo score.
- Order consumer kết thúc đúng admission đã thanh toán (`admissionJti` trong `order.paid`) trong hàng của nó: `rv:{jti}`, ra khỏi `active`, entry `USED_UP`, PG `released_at` + `revoked_at` (GO-API-106: mua xong muốn mua tiếp thì xếp hàng lại); fallback theo customer chỉ ở `main`. Failover Redis báo cho mọi hàng sống.
- **Bảng (schema `waitingroom`):** `waiting_room_*`, `carried_order`, `event_availability`, `event_state`, cùng `outbox`, `inbox`, `job`, `periodic_lease`, `audit_log` của schema.
- Ticket và admission mang `qid` thật.

Spec: `06-waiting-room.md`.

## Catalog và backoffice

### `catalog`
- **Route công khai:**
  - `GET /v1/events`.
  - `GET /v1/events/{slug}`: slug cũ trả `301` với `Location` và body `{code:"EVENT_MOVED", slug}`.
  - `GET /v1/shows/{id}/seats` **thuộc commerce** từ GO-API-88 (`commerce/commercehttp`, đọc `commerce.show_seat` / `show_section` và view box).
- **Số vé còn lại:** `AVAILABILITY_SOURCE=projection` (giá trị duy nhất từ Task 12) đọc `catalog.availability_proj` (consumer `catalog.availability`, trễ ≤ ~1 s); `tables` bị từ chối khi khởi động (`svc_catalog` không đọc được bộ đếm của commerce).
- **`LockForSale(ctx, tx, showID) (SaleState, error)`** (package `catalog`, chạy trong commerce): khoá dòng bán rồi dòng suất `FOR SHARE` qua `SaleSource` (`projection`: `commerce.sale_event` → `sale_show`; `catalog`: bảng catalog, rollback trước Task 12). Là bước đầu của mọi tx giữ chỗ, thanh toán, huỷ, hết hạn. `SaleState.Closed()` cho biết suất hoặc sự kiện đã huỷ; `SaleState.Stopped` cho biết đã ngừng bán (lệnh `SaleStateService`). Stopped làm `LockForSale` trả `ErrSalesClosed` (đơn mới bị `409 SALES_CLOSED {reason:"STOPPED"}`), nhưng `Closed()` vẫn false nên thanh toán, huỷ và hoàn tiền của đơn có sẵn không bị chặn. Dòng giữ chỗ (version 0 / trạng thái NULL) coi là không bán.
- **Bảng (schema `catalog`):** `category`, `venue`, `venue_section`, `seat`, `event`, `event_slug_history`, `show`, `ticket_type` (định nghĩa), `media_asset`, `availability_proj`, cùng `outbox`, `inbox`, `job`, `periodic_lease`, `audit_log`.

### `orders/saleproj` (commerce)
- **Trách nhiệm:** trạng thái bán của sự kiện trong commerce: `commerce.sale_event`, `sale_show` (+ cột định nghĩa của `commerce.ticket_type`). `SaleStateService` (lệnh ngừng bán / mở lại / huỷ, chỉ nó ghi cột trạng thái bán; xếp `orders.cancel_show`), `SaleControlService` (`ApplyEventState`: cột mô tả, version guard; `GetAppliedVersions`), consumer `commerce.catalog-projection`, `Drift` (cho `commerce -check-projection`).
- **Bất biến:** `ApplyEventState` không ghi đè giá trị trạng thái bán do lệnh ghi; chỉ điền khi tạo dòng hoặc cột còn NULL; `CANCELLED` không quay lại. Ngân sách khoá: `lock_timeout` + `statement_timeout` 5 s → `ADMIN_BUSY_RETRY`.

### `inventory/admin`, `inventory/availability` (commerce)
- **`admin`:** `InventoryAdminService` (`SetCapacity`, `MaterializeSeats`, `AssignSeats`, `DeleteTicketType`, `CountCommittedSeatsByVenue`, `GetInventory`) và `ReportService.GetEventSales`, gọi từ catalog. Khoá `sale_event` → `sale_show` FOR UPDATE như admin cũ.
- **`availability`:** publisher `inventory.availability` mỗi 500 ms (lease, chỉ suất đổi), topic compact; không qua outbox.

### `catalogadmin` (catalog, chỉ trên listener :8081)
- **Phạm vi:** CRUD sự kiện, suất, loại vé (định nghĩa); vòng đời publish, start-sale, cancel; audit trước và sau. Mỗi ghi tăng `event.state_version`, ghi snapshot `catalog.event.state` và đẩy sang commerce sau commit ([flows.md](flows.md#164-sự-kiện-catalog--commerce)). Ngừng bán / mở lại / huỷ gọi `SaleStateService` trước tx của mình (advisory lock theo sự kiện trên pool `CATALOG_SALE_LOCK_PG_MAX_CONNS`). Job `catalog.projection.drift` (`drift.go`).
- **Sức chứa có bucket** (07 §5.2): từ GO-API-88 chạy ở commerce (`InventoryAdminService.SetCapacity`, trước tx catalog): khoá mọi bucket, chia lại, không cho xuống dưới số đã giữ cộng đã bán (`CAPACITY_BELOW_COMMITTED`). Đổi số bucket chỉ khi chưa ai giữ hay mua (`BUCKETS_CHANGE_NEEDS_EMPTY`). Ghế (`MaterializeSeats`, `AssignSeats`) và kiểm `SEATMAP_IN_USE` (`CountCommittedSeatsByVenue`) cũng ở commerce; bảng ghế của venue vẫn ở catalog (`show_seat` là bản sao, không còn FK tới `seat`, nhập lại sơ đồ xoá hẳn ghế cũ).
- **Sơ đồ ghế** (`seatmap.go`, `seats.go`): `ParseSeatMap` định dạng `seatmap/v1`. Import `PUT /v1/admin/venues/{id}/seatmap` (có `?dryRun`), export `GET`, `POST /v1/admin/shows/{id}/seats/materialize` (chỉ khi sự kiện DRAFT), `.../assign`.
- **Vé theo khu (zone):** trong sơ đồ, một khu có `"zone": true` chỉ có hình dạng, không có ghế (migration 00012).
  - Loại vé GA có `zoneCode` để bán khu đó theo số lượng. Kho vé vẫn là GA.
  - Trang mua vé vẽ các khu trên sơ đồ; khách bấm khu rồi chọn số lượng.
  - Admin có kiểu vé "Theo khu" khi thêm loại vé.
  - Dữ liệu mẫu: `pnpm dev:seed-seated` tạo thêm `fan-meeting-zones` (12 khu).
- **Phòng chờ, khi trang mua vé đủ người:** redeem trả `WR_BUSY` kèm `details.reason`.
  - `CHECKOUT_FULL` (kèm `maxActive`, thử lại sau ít nhất 2 giây): trang chờ hiện "Sắp tới lượt bạn: trang mua vé đang đủ N người" thay vì "Đến lượt bạn".
  - `RATE`: van giới hạn số người vào mỗi giây.
- **Danh sách sự kiện ở phòng chờ** (`status.events`) đọc projection `waitingroom.event_availability` (từ GO-API-90; rollback `WR_AVAILABILITY_SOURCE=tables` đọc bảng catalog + commerce qua `PgEventAvailability`): các sự kiện đang bán hoặc vừa hết vé, gắn nhãn AVAILABLE / LOW (còn ≤ 10%) / SOLD_OUT. File `tools/dev/events.json` chỉ còn dùng trong test.
- **Trang quản lý theo sự kiện** (backoffice `#/events/{id}?tab=…`): gồm 8 tab Tổng quan, Thông tin, Thời gian & suất diễn, Loại vé & giá, Sơ đồ ghế, Phòng chờ, Giới hạn mua, Chống bot.
  - Tab Phòng chờ gọi `/admin/v1/waiting-room/*` của queue-http, qua proxy trên :8081.
  - Phiên phòng chờ có `eventId` (migration 00011). Từ 2026-11-28 mỗi sự kiện có hàng riêng (`queue_id = eventId`), chạy song song với `main`.
  - **Từ 2026-11-29 tab là một công tắc** (`apps/admin/src/waitingroom.ts`): `button[role=switch]` bật/tắt qua `…/events/{id}/on|off` (xác nhận trong trang, không `window.confirm`); khi bật có form Cài đặt (Số người mua cùng lúc, Tốc độ vào, Burst, Thời gian được mua) gửi PATCH session chỉ các trường đổi, đổi tốc độ quá 50% hỏi lại rồi gửi `confirm:true`; số liệu `GET …/events/{id}` làm mới mỗi 3 giây (chuỗi `setTimeout`, không chồng lượt, dừng khi tab ẩn hoặc rời trang), `live.unavailable` hiện "Không đọc được số liệu trực tiếp." mà công tắc vẫn dùng được; `409 GATE_SWITCHING` tải lại tab. Đã bỏ form tạo/lên lịch session, các nút action, danh sách session đã kết thúc và cảnh báo `main` đang sống. Thẻ Tổng quan hiện "Phòng chờ: Đang bật/Đang tắt".
  - Trang web công khai: chi tiết sự kiện có `id`; link phòng chờ mang `&event=`; trang chờ đọc `event`, poll `status?event=`, gửi `?q=` (bỏ khi `main`), ticket `dt_wr_ticket:<qid>` và kênh `dt-wr:<qid>` (`main` giữ `dt_wr_ticket`, `dt-wr`).
  - `admissionTtlS` (thời gian được ở trong trang mua vé) sửa được bằng PATCH; giá trị mới áp dụng cho người vào từ lúc sửa. Lỗi cũ (từ GO-API-38, sửa GO-API-75): PATCH `admissionTtlS` trả 500 vì cột `admission_ttl_s` thiếu trong whitelist cột PG (`sessionPatchColumns`).
  - **Web (2026-11-29):** `admissionForEvent` chỉ nhận admission có `qid` đúng id sự kiện; `clearAdmissionForEvent` còn xoá admission `main` hoặc cũ, giữ admission của sự kiện khác. Trang chờ có `GateOffWatch` (`view.ts`): đã thấy hàng sống rồi status OFF thì hiện "Phòng chờ đã tắt — bạn có thể mua ngay." và sau `GATE_OFF_NOTICE_MS` (1,5 s) sang checkout; reset khi đổi hàng.
- **Thời gian mua vé** (web checkout): khách vào qua phòng chờ sẽ thấy đồng hồ đếm hạn token vào cửa.
  - Hết giờ khi chưa có đơn: nếu còn vé thì khách được đưa về trang sự kiện `/events/{slug}?expired=1`, trang báo "Hết thời gian mua vé" (cờ bị xoá khỏi URL). Không tự xếp hàng lại: khách bấm "Mua vé" nếu muốn mua tiếp và nhận số mới. Nếu hết vé thì chỉ báo hết vé.
  - `ADMISSION_EXPIRED` từ server khi bấm "Đặt vé" được xử lý giống hệt.
- **Chọn sơ đồ cho sự kiện** (`venues.go`): sơ đồ ghế đi theo địa điểm, nên chọn địa điểm khi thêm suất diễn là chọn sơ đồ.
  - `POST /v1/admin/venues {name, provinceCode}` tạo địa điểm mới, chưa có sơ đồ.
  - `PATCH /v1/admin/venues/{id} {name?, provinceCode?}` đổi tên / tỉnh. Tên và tỉnh nằm trong snapshot của mọi sự kiện có suất ở đó (commerce chép vào `sale_show`, `order.paid` / vé / e-mail đọc ở đó), nên cùng tx khoá các sự kiện chưa ENDED ↑ id, rồi venue `FOR UPDATE`, rồi phát lại state của từng sự kiện (version + 1, outbox sau khoá) và đẩy sau commit. Đừng sửa `venue` bằng SQL: snapshot sẽ giữ giá trị cũ.
  - `GET /v1/admin/catalog/options` trả kèm `seats` và `sections` (số ghế và số khu còn hiệu lực) cho từng địa điểm.
  - `GET /v1/admin/events/{id}` trả cho mỗi suất `sections[]` (`code`, `name`, `color`, `seats`, `assigned`, `ticketTypes`), lấy từ `show_section`.
  - Backoffice: dropdown địa điểm ghi rõ "sơ đồ N ghế, K khu" hoặc "không sơ đồ (vé đứng)", có xem trước sơ đồ, và tự tạo ghế khi thêm suất. Gán loại vé bằng cách tick các khu.
- **Slug** (`slug.go`): đổi được trừ khi CANCELLED hoặc ENDED. Slug cũ vào `event_slug_history`. Có advisory xact lock theo hashtext, xếp theo giá trị hash. Trùng thì `SLUG_TAKEN`.
- **Cover:** route media `presign`, `complete`, `get`. Publish bắt buộc có cover READY (`COVER_REQUIRED`).
- **Ngừng bán:** `POST /v1/admin/events/{id}/stop-sale` (`ON_SALE → SOLD_OUT` cộng `sale_stopped_at`) và `/resume-sale` (ngược lại; `SOLD_OUT` không có cờ thì `409 INVALID_STATE_TRANSITION`). Lệnh `SaleStateService.StopSale` / `ResumeSale` chạy ở commerce trước. Audit `CATALOG_EVENT_STOP_SALE` / `CATALOG_EVENT_RESUME_SALE`. Public: `SOLD_OUT`, `onSale=false`.
- **Email vé:** route `GET /v1/admin/emails` (lọc `orderId`, `eventId`, `status`; chỉ có `limit` ≤ 200, không phân trang), `GET /v1/admin/emails/{id}` (kèm html, text), `POST /v1/admin/emails/{id}/resend` (đơn phải `PAID` hoặc `FULFILLED`, nếu không `409 ORDER_NOT_PAID`; mail đang `QUEUED` thì `409 EMAIL_QUEUED`; gọi `mail.EnqueueResend` với dedupe key mới) chuyển sang `notification/admin` từ GO-API-83; trạng thái đơn hỏi `commerce.OrderQueryService/GetOrderStatus` (commerce không trả lời → 503 chỉ ở resend).
- **Cờ bot:** `GET /v1/admin/risk-flags`, `POST …/{id}/dismiss|action` chuyển sang commerce (`commerce/commercehttp`) từ GO-API-88.
- **Đối soát bán vé** (GO-API-129, `commerce/commercehttp/sales.go`, chỉ đọc, backoffice `#/sales`): `GET /v1/admin/sales` (mỗi dòng một `order_item` = một vé, kèm người mua và attempt đã trả của đơn; keyset `cursor`, `limit` ≤ 200), `GET /v1/admin/sales/summary`, `GET /v1/admin/sales/export.csv` (BOM, chặn công thức kể cả sau khoảng trắng đầu ô và dấu full-width, tối đa 50 000 dòng, vượt thì `422 EXPORT_TOO_LARGE`).
  - Lọc: `eventId`, `showId`, `provider`, `method`, `status`, `from` / `to` (RFC 3339, `from ≤ t < to`), `q` (khớp chính xác mã đơn, e-mail, SĐT, `provider_txn_id` hoặc `provider_ref`; không quét `%x%`).
  - Mặc định là mọi đơn từng được trả (`paid_at IS NOT NULL`), xếp và lọc ngày theo `paid_at`. `status` = `PENDING_PAYMENT` / `EXPIRED` / `CANCELLED` thì xếp theo `created_at` và bắt buộc có `eventId` hoặc `showId`. Trang `#/sales` không có ngày trên đường dẫn thì tự lọc 30 ngày gần nhất (giờ Việt Nam); `range=all` (xoá hai ô ngày) mới xem mọi thời gian. Có `q` mà ngày vẫn là mặc định (người dùng chưa chọn ngày) thì trang gửi không kèm `from` / `to`: tìm trong mọi thời gian. API không tự giới hạn ngày.
  - Tiền của đơn là tiền của attempt đã trả (`orders.paid_attempt_id`). `gatewayAmount` là tổng số tiền của các giao dịch được ghi nhận cho đơn, không phải toàn bộ sao kê. Tiền cổng thu qua attempt khác (trả trùng, trả muộn, bán đã huỷ: `SUCCEEDED` nhưng không phải attempt đã trả; `AMOUNT_MISMATCH`) nằm ở `otherPayments` (theo cổng, kèm refund của chúng: xong / đang chờ / từ chối; lọc ngày theo `succeeded_at`). `gatewayCollectedAmount` = `gatewayAmount` + `otherPayments`.
  - `q` trùng một attempt không phải attempt đã trả thì dòng có `matchedAttempt` (`isPaidAttempt: false`); không lọc `status` thì `q` tìm được cả đơn chưa từng PAID nhưng attempt đó đã thu tiền.
  - Hoàn tiền có hai con số: `totals.refundedAmount` là `orders.refunded_amount` của các đơn thanh toán trong kỳ (hoàn ngày nào cũng tính); `refundsInPeriod` là các dòng `refund` theo ngày hoàn (`completed_at` trong kỳ; chưa xong thì theo `created_at`). `netAmount` = tổng thu − `refundedAmount`. `paymentFeeAmount` là phí khách trả (đã nằm trong tổng thu); `providerFeeEstimateAmount` là `provider_fee_estimate` (ước tính phí cổng, bằng 0 khi cấu hình phương thức không có phí).
  - Chỉ đọc bảng của commerce (`orders`, `order_item`, `payment_attempt`, `refund`, `ticket_type`, `sale_event`, `sale_show`), trong tx READ ONLY với `statement_timeout` 10 s (dựng CSV 60 s); quá hạn `503 REPORT_TIMEOUT`. CSV dựng xong trong bộ nhớ rồi mới gửi (có `Content-Length`): lỗi giữa chừng là lỗi JSON, không có tệp thiếu dòng với mã 200.
  - Mỗi tiến trình commerce chỉ dựng cùng lúc 2 tệp CSV (mỗi tệp giữ vài chục MB và một kết nối DB tới 60 s trên pod cũng phục vụ checkout / IPN); lần thứ ba nhận ngay `503 EXPORT_BUSY`, `Retry-After: 10`, không xếp hàng, không ghi audit.
  - Attempt `AMOUNT_MISMATCH` trong `otherPayments` tính ngày theo `created_at` của refund `AMOUNT_MISMATCH` của nó (cùng tx ghi nhận sai số tiền), không theo `updated_at` của attempt.
  - Hai chỗ danh sách và `otherPayments` lệch nhau khi dùng `q`: (1) `q` kèm `provider=`: đơn chưa từng PAID tìm thấy qua một attempt không phải attempt đã trả sẽ rớt khỏi danh sách (lọc `provider` ở danh sách là theo attempt đã trả, đơn này không có) nhưng vẫn nằm trong `otherPayments` (lọc theo chính attempt đó). (2) `q` kèm `from` / `to`: danh sách lọc đơn chưa từng PAID theo `created_at` của đơn, còn `otherPayments` lọc theo `succeeded_at` của attempt, nên cùng một khoảng ngày có thể có ở bên này mà không có ở bên kia.
  - Chỉ lần xuất CSV ghi `audit_log` (`SALES_EXPORT`, sau khi dựng xong tệp); đọc danh sách / tổng hợp không ghi nhật ký. Chưa phân quyền theo ban tổ chức: nhân viên nào đăng nhập cũng xem được mọi sự kiện (như các route admin khác, chờ spec 04).
- **Khoá:** đường admin của catalog chỉ khoá bảng của catalog; mọi khoá tồn kho / trạng thái bán nằm ở commerce (`sale_event`, `sale_show` FOR UPDATE, `lock_timeout 5s`; quá hạn `503 ADMIN_BUSY_RETRY`, `Retry-After: 2`).

### `media`
- **Luồng:** presign → trình duyệt PUT → complete → job `media.process` → READY hoặc FAILED. Store dùng S3 API (`minio-go`): SeaweedFS ở dev, AWS S3 ở prod. Hai bucket: bucket upload (private, nhận PUT presigned vào `uploads/{id}`) và bucket media (chỉ chứa ảnh đã xử lý, CDN đọc).
- **Job xử lý ảnh:**
  - Kiểm magic bytes khớp mime đã ký.
  - Giới hạn ≤ 40 MP sau `DecodeConfig`, mỗi cạnh từ 320×180 tới 8000.
  - Encode lại để bỏ EXIF, tạo cỡ w480/w960/w1600, không phóng to.
  - Ngân sách scratch là 128 MiB mỗi cỡ; vượt thì dùng ApproxBiLinear.
  - Mỗi instance chạy 1 job một lúc (batch 1), đỉnh bộ nhớ khoảng 340 MB.
- **Dọn rác:** tác vụ `media.abandoned` mỗi giờ: PENDING quá 24 h thì FAILED `MEDIA_ABANDONED` và xoá upload thô. Cùng tác vụ đó thử xoá lại upload thô của các dòng READY/FAILED đã xong từ 10 phút đến 7 ngày mà object còn tồn tại (`SweepRaw`, best effort).
- **Kiểm kích thước:** job so kích thước stat và độ dài body thật với `media_asset.bytes` đã ký; lệch thì FAILED `MEDIA_INVALID`. Kiểm này không phụ thuộc store (SeaweedFS và S3 cũng đã chặn ở chữ ký `Content-Length`).
- **Đua với dọn rác:** trước khi ghi biến thể, job kiểm lại dòng còn PENDING. Nếu `UPDATE … WHERE status='PENDING'` cuối cùng không ảnh hưởng dòng nào và dòng không phải READY thì các biến thể vừa ghi bị xoá (`DeleteMedia`) và log WARN.
- **Bảng:** `media_asset`.

## Bán vé

### `inventory` (lõi chống bán vượt)
- **API:**
  - `CreateHold(ctx, tx, HoldRequest{OrderID, ShowID, CustomerID, Items, SeatIDs, TTL, Limit}) (Hold, error)`
  - `ConvertHoldToSold(ctx, tx, holdID, orderID) (bool, error)`
  - `ReleaseHold(ctx, tx, holdID, reason) (bool, error)`
  - `Reacquire(ctx, tx, showID, orderID, customerID, items) (bool, error)`, có SAVEPOINT, all-or-nothing
  - `ReleaseSold(ctx, tx, orderID, restock)`: cả đơn, **không idempotent**, người gọi phải chặn bằng transition của đơn
  - `CheckInvariants(ctx, q)` chạy `invariants.sql`
  - `InitBuckets`
  - `CheckViolations` (counter)
- **Không bao giờ** tự BEGIN, không khoá event, show hay orders.
- **Thứ tự khoá bên trong:** quota → hold → ticket_type/bucket (↑ id, bucket_no) → show_seat (↑ id).
- **Ghế:** CTE `FOR UPDATE SKIP LOCKED`. Chọn ghế tốt nhất (`best.go`): tìm dãy liền nhau theo `pos_in_row` có tính lối đi, tối đa 3 ứng viên, mỗi ứng viên trong một SAVEPOINT.
- **Lỗi:** `*inventory.Error{Status, Code, Details}` (SOLD_OUT, INSUFFICIENT_QUANTITY{remaining}, SEAT_UNAVAILABLE{unavailableSeatIds}, SEATS_NOT_AVAILABLE_TOGETHER, QUANTITY_LIMIT_EXCEEDED{scope,limit,used}, ACTIVE_ORDER_EXISTS{orderId}, SALES_CLOSED, …), `ErrBusy` cho 55P03 và 57014.
- **Bảng:** `hold`, `hold_line`, `customer_show_quota`, `ticket_type_bucket`, `show_seat`. Counter ở `ticket_type`.

### `idempotency`
- **API:** `NewStore(pool)`, `LookupMiddleware` (đặt trước guard, replay không tốn lượt), `BeginMiddleware`, `FromContext`, `(*Store).CompleteTx(ctx, tx, e, status, body)` gọi cuối tx nghiệp vụ khi 2xx và đặt header `X-Idempotency-Completed: 1`, `Complete` (4xx, tx riêng), `Release` (5xx hoặc panic), `Skip(w)`, `ErrNotOwned`, `DeleteExpired`, `HashBody[Ignoring]`.
- **Bất biến:**
  - Lease token cột `lease`, cộng route và hash body trong mọi câu WHERE ghi, nên request cũ không đè được request đã tiếp quản.
  - Key dài tối đa 64 ký tự và phải là `PlainText`.
  - Hash body ở dạng JSON chuẩn hoá, bỏ qua `turnstileToken`.
- **Bảng:** `idempotency_key`.

### `orders`
- **Route:**
  - `POST /v1/me/orders` (thứ tự middleware ở [flows.md](flows.md#1-tạo-đơn-giữ-chỗ)).
  - `GET /v1/me/orders` (danh sách đơn của khách, keyset, cursor mờ, `limit` ≤ 50, rate limit `order.list`; [flows.md §4b](flows.md#4b-quản-lý-vé-danh-sách-đơn-của-khách-go-api-144)).
  - `GET /v1/me/orders/{id}` (OrderView có payments và refunds).
  - `POST /v1/me/orders/{id}/cancel`, khi đơn không ở trạng thái chờ thì `ORDER_NOT_PENDING`.
- **Id tất định:** `OrderID(customerId, key)`, `AttemptID`, `ProviderRef` là UUIDv5.
- **Hàm khác:** `PriceOrder` (hàm thuần, có property test), `Transition`/`TransitionBy` (`UPDATE … WHERE status = ANY($from)` cộng history; **người gọi phải giữ orders FOR UPDATE**), `LockOrder`, `ShowOfOrder`, `LoadView`, `OnHoldExpiring`.
- **Job và tác vụ:** `hold.expire`, `inventory.sweeper`, `orders.cancel_show` (huỷ đơn khi commerce huỷ suất / sự kiện).
- **Khách (GO-API-84, `customerproj.go`):** đọc `commerce.customer_proj`, fallback `GetBuyerProfile` ([flows.md](flows.md#1-tạo-đơn-giữ-chỗ) bước 8); consumer `commerce.customer-projection`.
- **Bảng:** `orders`, `order_item`, `order_status_history`, `customer_proj`.

### `payments`
- **Provider:** `Provider` (VNPay HMAC-SHA512, MoMo HMAC-SHA256, Mock HMAC chỉ ở dev).
- **Route:** `POST /v1/me/orders/{id}/payments` (nhận `buyerEmail` tuỳ chọn: ASCII in được, ≤ 254, lưu vào `orders.buyer_email` trong tx tạo attempt, nằm trong hash idempotency), `GET|POST /v1/payments/{provider}/ipn`, `GET …/return`, `GET /v1/payments/mock/pay`.
- **`Apply(ctx, VerifiedResult)`:** con đường duy nhất làm đổi trạng thái thanh toán.
- **Worker:** `payment.query`, `refund.execute`. Tác vụ `payments.reconcile`, `inventory.invariants`.
- **Hàm khác:** `MaskCard` (giữ tối đa 6 số đầu và 4 số cuối), `CheckMoneyInvariants`.
- **Bất biến:**
  - SUCCEEDED và AMOUNT_MISMATCH là trạng thái cuối.
  - `order.paid` chỉ ghi qua transition có điều kiện; cùng tx đó enqueue `tickets.issue`.
  - `refund_auto_uq` cộng `ON CONFLICT` đảm bảo hoàn tiền tự động chỉ một lần cho mỗi cặp (attempt, kind).
  - So chữ ký constant-time, kiểm số tiền, ref và merchant.
  - Mỗi callback được log vào `payment_callback_log` trước khi verify.
  - Lượt thanh toán EXPIRED vẫn được hỏi lại cổng.
- **Bảng:** `payment_attempt`, `payment_callback_log`, `payment_incident`, `payment_method_config`, `refund`, `refund_item`, `refund_batch`.

### `tickets` (ticketing)
- **Consumer `ticketing`** (`consumer.go`, topic `dticket.commerce.order.v1`, DLQ): `order.paid` → `order_snapshot` (từ `OrderSnapshot` của sự kiện) + `inbox` + job `tickets.issue` (dedupe `tickets.issue:{orderId}`) trong một tx; sự kiện hoàn / huỷ → `order_state` (so `dt-seq` trong cùng `dt-seq-src`; bản cũ → WARN + `dticket_ticketing_stale_order_event_total`). Khi `TICKETING_MODE=inprocess` (rollback) commerce ghi snapshot + job vào schema ticketing ngay trong tx thanh toán.
- **Job:** `tickets.issue` (lease 60 s, batch 4), `tickets.sign_missing` (60 s).
- **`HandleIssue`:** một tx; khoá `order_state`, đơn không `PAID` thì không làm gì. Chèn một `ticket` cho mỗi item ACTIVE (`ON CONFLICT (order_item_id) DO NOTHING`); mã trùng thì thử lại tối đa 8 lần; ghi outbox `tickets.issued` (mang mã vé, e-mail, nội dung hiển thị). Chạy lại hay chạy song song vẫn một bộ vé. Mail do notification làm từ `tickets.issued` (mục `mail`).
- **Dọn:** `tickets.retention` mỗi giờ (sau 30 ngày): xoá snapshot của đơn cuối chưa có vé; đơn đã có vé chỉ bỏ `buyerEmail` / `buyerName` (PII), giữ phần hiển thị cho "Vé của tôi"; giữ `order_state` cuối làm bia mộ (phát lại DLQ không phát vé cho đơn đã hoàn). Migration 00028 giao nốt job `tickets.issue` cũ; job không có đơn → chờ, `last_error` ghi `alert=P1`, ticketing log `alert=P1` mỗi lần chạy.
- **HTTP công khai** (`tickets/http`, `TICKETING_HTTP_ADDR` :4024, gateway `^~ /v1/me/tickets`): `GET /v1/me/tickets?upcoming=true|false` (mặc định true: show bắt đầu sau now − 6 h, sớm trước; false: các show còn lại, mới trước) nhóm vé theo show, vé VOID không có `qr`; `GET /v1/me/tickets/{id}` (vé người khác → `404 TICKET_NOT_FOUND`). Token người mua kiểm cục bộ qua JWKS identity, không blocklist. `Cache-Control: no-store`.
- **Soát vé — thiết lập** (`internal/checkin`, cùng router; bảng `checkin_gate`, `checkin_device`, migration ticketing/00005): staff (`adapters.StaffAuth`, `STAFF_AUTH_MODE`; ghi `audit_log`) quản lý cổng `GET/POST /v1/admin/shows/{id}/checkin/gates`, `PATCH/DELETE …/gates/{gateId}` (xoá bị chặn `409 GATE_IN_USE` khi còn máy PENDING/ACTIVE) và thiết bị `POST/GET /v1/admin/shows/{id}/checkin/devices` (mã enroll 8 ký tự Crockford, 15 phút, lưu SHA-256, dùng một lần), `PATCH /v1/admin/checkin/devices/{id}`, `POST …/{id}/revoke`. Thiết bị: `POST /v1/checkin/enroll {enrollCode, publicKey (JWK P-256), appVersion}` → token 32 byte (chỉ trả một lần, lưu SHA-256), `expires_at` = giờ bắt đầu muộn nhất của show (theo snapshot các vé) + 18 h, không có vé thì + 24 h; mọi route khác ký: `Authorization: Device <token>`, `X-Device-Ts` (ms, ±5 phút), `X-Device-Sig` = ECDSA P-256 raw r‖s base64url trên `method\npath?query\nts\nhex(sha256(body))`; sai → `401 DEVICE_SIGNATURE_INVALID`, máy REVOKED/hết hạn → `401 DEVICE_REVOKED`. Chữ ký đã thấy bị từ chối trong 10 phút (cache trong tiến trình, không chia sẻ giữa replica). `POST /v1/checkin/heartbeat` cập nhật pin / số scan chờ / phiên bản app.
- **Soát vé — đồng bộ, quét, dashboard** (`internal/checkin`, migration ticketing/00006: `checkin_scan`, `checkin_scan_rejected`, cột `ticket.change_xid` + trigger): thiết bị `GET /v1/checkin/bootstrap` (gzip; mọi vé của show mọi trạng thái, cổng, khoá, `syncSeq`, không PII), `GET /v1/checkin/sync?since=<syncSeq>` (con trỏ là `xmin` của snapshot, không phải `change_seq`: trả vé có `change_xid >= since`, nên giao dịch commit muộn với seq thấp không bị bỏ sót; một vé có thể về hai lần, thiết bị ghi đè), `GET /v1/checkin/tickets/{id}`, `GET /v1/checkin/lookup?code=`, `POST /v1/checkin/scans {scans:[≤200]}` (idempotent theo `id` UUIDv7; mỗi scan một transaction, khoá `order_state` → `ticket` → `checkin_scan`; first-scan-wins theo `scannedAt`, hoà theo `id`; kẻ thua `DUPLICATE, conflict=true`; outbox `ticket.checked_in`, `checkin.duplicate_detected` → `dticket.ticketing.ticket.v1`; máy bị thu hồi → 401 và cả body vào `checkin_scan_rejected`). Chuỗi ký dùng request-target đúng như gửi (path + `?` + query thô). Staff: `GET /v1/admin/shows/{id}/checkin/stats|anomalies|scans.csv`, `GET /v1/admin/shows/{id}/attendees.csv` (BOM UTF-8, chống CSV injection; `buyer_email` trống sau 30 ngày vì snapshot đã xoá email).
- **`NewCode`:** 10 ký tự Crockford base32 từ `crypto/rand`, không thiên lệch.
- **QR và khoá ký** (`tickets/qr`, `packages/qr`, GO-API-97): payload nhị phân big-endian `fmt 0x01 ‖ flags (bit0 = ghế) ‖ kid u16 ‖ ticket_id 16 B ‖ show_id 16 B ‖ ticket_type_no u16 ‖ version u8 ‖ issued_at u32 ‖ seat_len u8 (≤ 24) ‖ seat_label UTF-8 ‖ sig 64 B`; `sig` = Ed25519 trên `"dticket/qr/v1" ‖ phần trước sig`; chuỗi QR = `DT1:` + base45 (RFC 9285), dài tối đa 202 ký tự (`MaxTextLen`; Parse từ chối chuỗi dài hơn trước khi giải mã). QR không chứa giờ diễn, giá hay tên. Go và TS dùng chung `backend/internal/tickets/qr/testdata/vectors.json` (vector hợp lệ và vector sai kèm mã lỗi `MALFORMED`, `BAD_SIGNATURE`, `UNKNOWN_KID`). Khoá chỉ nạp từ env: `TICKET_SIGNING_KEYS` = JSON `[{"kid":1,"privateJwk":{kty OKP, crv Ed25519, x, d}}]`, `TICKET_SIGNING_ACTIVE_KID`; khoá công khai được upsert vào `ticketing.ticket_signing_key(kid smallint, public_key, status ACTIVE|RETIRED|REVOKED, …)` lúc khởi động (`SyncSigningKeys`, khoá bảng `SHARE ROW EXCLUSIVE`: kid active → ACTIVE, ACTIVE cũ → RETIRED, kid REVOKED không thể là active, khoá đã biết mà public key khác bị từ chối trừ ở dev, kid > 32767 bị từ chối vì cột smallint). Dev: `pnpm keys:dev` (`tools/dev/keys-dev.ts`) hoặc `cmd/keys`; compose service `keys` ghi `.env.local`, ticketing chạy `-envfile -root /keys`. `Signer` không bao giờ in khoá (`String`/`GoString`/`Format`). Ngoài dev, ticketing **không khởi động** nếu thiếu khoá; ở dev chỉ WARN, job `tickets.issue` lỗi và thử lại (không bao giờ lưu vé chưa ký).
- **Trạng thái vé và void** (`tickets/void.go`, migration ticketing/00004): `VALID → CHECKED_IN`, `VALID → VOID`, `CHECKED_IN → VOID` **chỉ** khi `void_reason = SHOW_CANCELLED` (log `alert=P1`). Lý do: `REFUND`, `SHOW_CANCELLED`, `ADMIN` (CHECK). Consumer `order.refunded` / `order.partially_refunded` (mang `orderItemIds`, `refundKind`) void trong cùng tx với `order_state`: `SALE_CANCELLED` → `SHOW_CANCELLED`, loại khác → `REFUND`; hoàn tiền một vé đã vào cổng thì **vé giữ CHECKED_IN** và log P1 "refund of a checked-in ticket"; payload hoàn không giải mã được thì `order_state` vẫn áp, vé không void, log P1 "refund applied to order_state but its tickets not voided; void them by hand". `partially_refunded` không có item id: không void, WARN. Mỗi đổi trạng thái lấy `nextval('ticketing.ticket_change_seq')` vào `change_seq` và ghi outbox `ticket.voided` (key `orderId`). `UNIQUE (order_item_id) WHERE status IN ('VALID','CHECKED_IN')`. Thứ tự khoá: `order_state` FOR UPDATE → `ticket` theo id tăng → `checkin_scan`.
- **Job `tickets.sign_missing`** (`backfill.go`, 60 s, lease, batch 500, `SKIP LOCKED`, không khoá `order_state`): ký vé cũ chưa có `qr_payload`, điền chủ / loại / ghế từ snapshot còn lại. Vé quá 30 ngày đã mất snapshot trước GO-API-98 được ký thiếu ghế / chủ / `ticket_type_no` = 0: **backfill từ commerce trước khi lên prod** (điều kiện go-live).
- **"Vé của tôi"** (`apps/web/tickets.html`, `src/tickets-page.ts`, `qr-render.ts`, `my-tickets-store.ts`, `tickets-sw.ts`): hai tab "Sắp tới" / "Đã qua" (past tải lần đầu mở tab); QR vẽ SVG ở client (qrcode-generator 1.4.4, mode alphanumeric, ECC M, quiet zone 4); vé VOID hiện "Vé đã huỷ" không QR, CHECKED_IN hiện giờ vào; "Phóng to QR" mở hộp thoại trắng toàn màn hình. Bản sao offline `localStorage dt_my_tickets_v1 = {owner, data, savedAt}` (chỉ tab "Sắp tới"), `owner` = `sub` của token; bản của tài khoản khác hoặc không có owner bị xoá, tab không có token vẫn hiện bản sao (cần cho offline tại cổng, ruling Task 4). Xoá bản sao khi đăng nhập, đăng xuất, và khi 401. Bản sao có thể còn hiện QR của vé đã bị void từ lúc lưu tới lúc online lại (thiết bị soát vé mới là nơi quyết định). Service worker `/tickets-sw.js` scope `/tickets`: precache shell, network-first (fallback shell khi mạng lỗi hoặc 5xx), `/v1/*` không bao giờ cache. Link "Xem vé và mã QR" trong e-mail dùng `WEB_BASE_URL`.
- **PWA soát vé** (`apps/checkin`, `@dticket/checkin`, vanilla TS + Vite, base `/checkin/`; dùng `@dticket/qr` để verify offline): `scan.ts` (`decide`: 8 kiểm tra theo thứ tự, mã nhập tay, debounce 3 s theo `ticket_id`, UUIDv7 đơn điệu), `api.ts` (ký request bằng khoá ECDSA P-256 **không xuất được** lưu trong IndexedDB), `store.ts` (IndexedDB `meta`, `keys`, `tickets`, `scans_outbox`, `scans_local`, `scans_rejected`; không có PII), `commit.ts` (ghi outbox + lịch sử + trạng thái vé trong **một** transaction **trước** khi hiện OK; ghi lỗi → màn đỏ "KHÔNG LƯU ĐƯỢC"), `sync.ts` (xem flows §17), `camera.ts` + `decode.worker.ts` (getUserMedia 1280×720, cắt giữa 60 %, ~10 fps, Worker: `BarcodeDetector` hoặc `jsqr`; đèn pin, Wake Lock, tắt camera sau 60 s rảnh), `sw.ts` (precache toàn bộ file build, version = hash nội dung; API không cache). `window.__dtScan` chỉ có khi build không phải production hoặc `VITE_CHECKIN_TEST_HOOK=1`; `pnpm pages:build` bật cờ (image web của compose); **image web prod phải build KHÔNG có cờ** (`bundle.test.ts` kiểm).
- **Admin "Soát vé"** (`apps/admin/src/checkin.ts`, tab của từng sự kiện, theo suất): cổng (thêm / sửa / xoá; hạng vé và khu cho phép), thiết bị (mã enroll to + QR SVG `DTENROLL:{code}` + đếm ngược 15 phút, bảng thiết bị, thu hồi có xác nhận), số liệu + bất thường + thiết bị đọc lại mỗi 5 s (lỗi thì giữ số cũ, dòng "Không tải được số liệu lúc hh:mm:ss, đang thử lại"), nút CSV.
- **Chưa có (hoãn):** PDF vé, PIN ca (`operator_label` luôn null), SSE + Redis cho dashboard (poll `stats` 5 s thay thế), re-entry, tra cứu theo SĐT, chuyển nhượng vé, QR động, Wallet, job `tickets.reissue-by-kid` (chỉ verify được khoá `RETIRED`), "SAI SUẤT" kèm ngày / địa điểm, xoá dữ liệu thiết bị khi hết hạn + 24 h. Đơn không chuyển sang `FULFILLED`; scan chỉ quyết theo trạng thái vé, không hỏi trạng thái đơn.
- **Bảng (schema `ticketing`):** `ticket`, `order_snapshot`, `order_state`, `ticket_signing_key`, `checkin_gate`, `checkin_device`, `checkin_scan`, `checkin_scan_rejected`.

### `mail`, `notification` (notification)
- **Consumer `notification`** (`mail/consumer.go`, topic `dticket.ticketing.ticket.v1`, DLQ): `tickets.issued` có e-mail hợp lệ → render, chèn `email_message` (`event_id`, `ticket_codes`) `ON CONFLICT (order_id) DO NOTHING` + `inbox`, chỉ khi chèn được mới enqueue `email.send`.
- **Job:** `email.send` (lease 60 s, batch 4).
- **`Sender`:** `LogSender` (khi không đặt `SMTP_HOST`: trạng thái `LOGGED`, log có to, subject, message id, **không** có thân thư) và `SMTPSender` (`net/smtp`: dial 10 s, I/O 30 s hoặc deadline của ctx nếu sớm hơn; STARTTLS nếu server có; PLAIN auth chỉ khi có `SMTP_USER`; thư multipart text + html base64, subject mã hoá Q).
- **`HandleSend`:** dòng không còn `QUEUED` thì xong. Thành công → `SENT`/`LOGGED` + `sent_at`. Lỗi tạm thời (dial, SMTP 4xx, quá deadline lease) → `attempts+1`, `last_error` (cắt 500 byte), `ErrRetryAt` với `mail.RetryDelay` (1 phút, 5 phút, 15 phút, 1 giờ; riêng email.send, không dùng `jobs.Backoff`); lần thứ 5 → `FAILED`. Lỗi vĩnh viễn (`mail.Permanent`: SMTP 5xx, địa chỉ nhận không parse được, CR/LF trong header) → `FAILED` ngay, không thử lại. Chỉ `context.Canceled` (tắt runner) để nguyên dòng. Đơn không bị đụng tới khi mail lỗi.
- **Giao ít nhất một lần:** không giữ khoá dòng trong lúc gửi; nếu tiến trình chết sau khi SMTP nhận thư mà trước khi ghi `SENT` thì mail có thể gửi hai lần.
- **Nội dung:** tiếng Việt, kèm tên sự kiện, suất, giờ (ICT), địa điểm, từng vé (loại, ghế/khu, mã), mã đơn, tổng tiền. `OneLine` gộp mọi xuống dòng trong tiêu đề và các trường một dòng.
- **Bảng (schema `notification`):** `email_message`.

### `eventlog`, `platform/pii` (eventlog, GO-API-131 giai đoạn 1–2)
- **Trách nhiệm:** bản sao chỉ-ghi-thêm của mọi sự kiện domain trên Kafka, và từ giai đoạn 2 của các bản ghi audit (`http`, `gateway`, `limit`; mục [`platform/auditlog`](#platformauditlog-go-api-131-giai-đoạn-2)), vào ClickHouse để truy vết sự cố (giao dịch lỗi, trả hai lần, vé phát hai lần, dấu hiệu bot). **Không** nằm trên đường mua, **không** là nguồn đúng (Postgres quyết định tiền, tồn kho, vé). Thiết kế: `docs/superpowers/specs/2026-12-04-eventlog-clickhouse-design.md`.
- **Consumer `eventlog`** (`eventlog/consumer.go`, `eventlog/member.go`): group `eventlog` đọc 10 topic domain của `kafkax.Topics` và topic audit `dticket.log.audit.v1` (không đọc các topic DLQ: bản sao của bản ghi đã có) từ đầu topic. **Một batch cho cả member, gộp mọi partition nó giữ**: ghi bằng **một** insert khi đủ 20 000 bản ghi, hoặc 32 MiB, hoặc sau 1 s (`EVENTLOG_BATCH_ROWS`, `EVENTLOG_BATCH_BYTES`, `EVENTLOG_FLUSH_MS`), tức tối đa khoảng một insert mỗi giây mỗi member (ClickHouse cần ít insert, mỗi insert lớn; bản đầu ghi một insert mỗi partition). **Offset chỉ commit sau khi ClickHouse xác nhận insert**, và mỗi partition chỉ commit tới offset cao nhất mà insert đó chứa. Insert lỗi → thử lại với back-off (200 ms, 1 s, 5 s, rồi 15 s mãi), member **không poll thêm** trong lúc đó (Kafka là bộ đệm, giữ 7 ngày; bộ nhớ bị chặn bởi batch + tối đa 16 MiB client đã fetch), không commit, không crash. Partition bị thu hồi (rebalance): insert đang chạy bị cắt, phần của partition đó được ghi đúng một lần (≤ 5 s) rồi commit, không ghi được thì bỏ và không commit (chủ mới đọc lại); phần còn lại của batch ghi tiếp. Partition bị mất (`lost`): bỏ, không bao giờ commit. Tắt dịch vụ: ghi phần đang giữ một lần rồi commit. Giao ít nhất một lần; trùng thì bảng tự gộp.
- **Một dòng hỏng không chặn partition:** thời điểm ngoài khoảng `DateTime64(3)` lưu được (1900–2299) → `rejected` ngay lúc giải mã. Insert lỗi được chia hai loại (`eventlog/rowerr.go`): **lỗi về nội dung một dòng** (client không encode được dòng, hoặc ClickHouse trả một mã trong danh sách cho phép: 6, 26, 27, 38, 41, 53, 69, 70, 72, 117, 131, 321, 349, 407, 469 — các lớp parse / kiểu / giá trị ngoài miền / vi phạm constraint) và **sự cố kho** (mọi thứ khác: `TOO_MANY_PARTS` 252, `MEMORY_LIMIT_EXCEEDED` 241, 202, 159/160, 209/210, hết đĩa 243, mất bảng 60/81, readonly 164, mã lạ, lỗi mạng, quá hạn). Sự cố kho chỉ được thử lại với back-off, **không bao giờ** loại dòng hay commit. Sau 3 lần liên tiếp lỗi về dòng, `member.isolate` chia đôi batch để tìm dòng bị từ chối; một dòng chỉ bị chuyển sang `rejected` khi **đứng một mình nó lỗi hai lần cùng mã, và giữa hai lần có một insert vào `events` thành công**: dòng cuối cùng mà một insert `events` đã được xác nhận của chính member này ghi, ghi lại lần nữa (bản trùng tự gộp). Chỉ insert vào `events` mới là bằng chứng (insert vào `rejected` không nói gì về `events`: schema lệch khi rolling deploy đổi kiểu cột hay thêm CONSTRAINT sẽ từ chối mọi dòng, kể cả dòng bằng chứng → không dòng nào bị loại). Member chưa từng ghi dòng nào vào `events`, hoặc bằng chứng lỗi → không loại, coi như sự cố, thử lại. Ngân sách một lần tìm: 2·log2(n)+16 insert, cộng 2·log2(n)+4 cho mỗi dòng đã chứng minh hỏng, trần 1 024 insert, và 2 phút; lần tìm dừng sớm vẫn **giữ các dòng đã chứng minh** (chúng sang `rejected` cùng insert được xác nhận kế tiếp), nên lần tìm nào cũng tiến, batch 20 000 dòng có vài dòng hỏng nằm xa nhau không bị tìm mãi; mỗi insert thăm dò lấy khoá riêng và bị cắt bởi revoke / lost / tắt dịch vụ như insert thường. Dòng bị chuyển giữ **nguyên payload đã che** (tối đa 1 MiB), key Kafka, mã và nội dung lỗi của kho. Dòng `rejected` mà chính nó bị kho từ chối thì được ghi tối giản (topic, partition, offset, lý do; bỏ key, type, payload).
- **Giải mã** (`eventlog/decode.go`): value là protojson; kiểu lấy từ header `dt-schema` (hoặc `outboxrelay.Schemas[dt-event-type]`) và parse bằng type sinh ra từ proto để rút khoá. Thời điểm = header `dt-occurred-at` (không có thì timestamp của bản ghi), `service` = đoạn thứ hai của tên topic. Kiểu sự kiện chưa biết vẫn được lưu (payload, topic / partition / offset, thời gian) với khoá rỗng. Value không phải một JSON object, hoặc không khớp schema đã nêu → một dòng `eventlog.rejected` kèm lý do, consumer đi tiếp. Tombstone (value rỗng của topic compact) bỏ qua, offset vẫn tiến.

  | Kiểu (message) | Khoá được rút |
  |---|---|
  | `order.created` (`OrderCreated`) | `order_id`, `customer_id`, `show_id`, `event_id`, `admission_jti` |
  | `order.paid` (`OrderPaid`) | như trên + `attempt_id` (= `paid_attempt_id`), `order_code` (từ snapshot), `seat_id` khi đơn có đúng một ghế |
  | `order.cancelled`, `order.expired` | `order_id`, `customer_id`, `show_id` |
  | `order.refunded`, `order.partially_refunded`, `order.late_payment_refunded` (`OrderRefunded`) | `order_id`, `customer_id`, `show_id`, `attempt_id` |
  | `refund.approved` / `completed` / `failed` (`RefundEvent`) | `order_id`; `status=FAILED` cho `refund.failed` |
  | `payment.attempt_failed`, `payment.incident_opened` (`PaymentEvent`) | `order_id`, `attempt_id`, `error_code` (= `result_code`); `status=FAILED` cho `attempt_failed` |
  | `tickets.issued` (`TicketsIssued`) | `order_id`, `order_code`, `customer_id`, `event_id`, `show_id`, `ticket_id` khi đúng một vé |
  | `ticket.voided`, `ticket.checked_in`, `checkin.duplicate_detected` | `ticket_id`, `order_id`, `show_id` |
  | `email.sent`, `email.failed` (`EmailEvent`; hiện chưa dịch vụ nào ghi) | `order_id`, `status` |
  | `catalog.event.state` (`EventState`) | `event_id`, `status` |
  | `catalog.event.*`, `catalog.show.cancelled` (`CatalogFact`) | `event_id`, `show_id` |
  | `identity.customer.state` (`CustomerState`) | `customer_id`, `status` |
  | `waitingroom.session.state` (`SessionState`) | `queue_id`, `event_id`, `status` (= `state`) |
  | `waitingroom.admission.revoked`, `waitingroom.customer.revoked` (`Revocation`) | `queue_id`, `customer_id`, `admission_jti` (= `jti`) |
  | `inventory.availability` (`Availability`) | `show_id`, `event_id` |

  Thêm message mới vào proto mà chưa thêm vào `keys()` thì `TestKeysCoverEveryEventMessage` đỏ.

  **Bản ghi audit** (topic `dticket.log.audit.v1`, message `dticket.events.v1.AuditRecord`, `auditKeys` trong `decode.go`): mỗi bản ghi thành một dòng `events` với `source` = `kind` của nó, `service` = dịch vụ ghi (không phải đoạn tên topic), và mọi cột id nó mang (`request_id`, `order_id`, `customer_id`, `attempt_id`, `provider`, `provider_txn_id`, `provider_ref`, `admission_jti`, `queue_id`, `event_id`, `show_id`, `ip` (chuẩn hoá như khi tra cứu), `device_hash`, `duration_ms`). Nhờ đó tra theo `txn`, `requestId`, `ip`, `deviceHash` có dữ liệu, và dòng thời gian của một đơn xen kẽ sự kiện domain với request và lần gọi cổng của đơn đó.

  | `source` | `type` | `status` | `error_code` | Giữ |
  |---|---|---|---|---|
  | `http` | `POST /v1/me/orders` (method + route pattern) | mã HTTP (`201`) | `code` của khung lỗi | 90 ngày |
  | `gateway` | `vnpay.ipn` (cổng viết thường + thao tác: `create`, `query`, `refund`, `refund_query`, `ipn`, `return`) | kết quả (`SUCCESS`, `FAILED`, `PENDING`, `ERROR`, trạng thái hoàn tiền; với callback là kết quả ghi vào `payment_callback_log`: `APPLIED`, `DUPLICATE`, `REJECTED_SIGNATURE`…) | mã kết quả của cổng | 400 ngày |
  | `limit` | tên luật (`wr.account_limit`, `guard`, `turnstile`, `wr.flag.<RULE>`, `risk.flag.<RULE>`…) | `REFUSED` / `FLAGGED` / `PASS` / `FAIL` / `UNAVAILABLE` | mã trả cho client (nếu có) | 90 ngày |

  Topic audit chỉ nhận `AuditRecord` (header nói gì cũng vậy); `kind` lạ → `rejected` (`schema_mismatch`), không lưu dưới một `source` mà TTL không biết; bản ghi audit nằm trên topic domain cũng bị từ chối. Payload đi qua `pii.Mask` thêm một lần ở eventlog (đã che ở producer).
- **Che dữ liệu cá nhân** (`platform/pii`, dùng lại cho producer ở giai đoạn 2; quyết định ghi ở spec, mục "Retention and personal data"): trước khi lưu payload (kể cả payload của `rejected`):
  - e-mail → `a***@domain`; số điện thoại → `***` + 3 số cuối; **tên người** (`fullName`, `buyerName`, … : khoá có từ `name` đi với `full` / `buyer` / `customer` / `holder` …) → chữ cái đầu (`Nguyen Van A` → `N. V. A.`); tên sự kiện, suất, địa điểm, loại vé giữ nguyên;
  - bỏ trường mà khoá (bỏ hoa thường và dấu phân cách) **chứa** `token` / `secret` / `password` / `passwd` / `signature` / `cookie` / `authorization` / `credential` / `apikey` / `privatekey` / `securehash` / `creditcard` / `cardnumber` (`accessToken`, `passwordhash`, `clientsecret`, `vnp_SecureHash`), và từ giai đoạn 2 `accesskey` / `bearer` / `hashkey` / `signingkey` (MoMo `accessKey`); hoặc có **nguyên một từ** ngắn `otp` / `pin` / `card` / `pwd` / `cvv` / `cvc`, và từ giai đoạn 2 `jwt` / `sid` / `nonce` / `salt` / `hmac` / `mac` / `sig` (tách từ theo camelCase, `_`, `-`: `otpCode`, `card_number` bị bỏ; `notPaid`, `shipping`, `discard`, `signal`, `inside` thì không). Bỏ thừa được chấp nhận (`tokenizer`, `secretary`); khoá của mọi message sự kiện và của bản ghi giai đoạn 2 (`admissionJti`, `orderCode`, `idempotencyKey`, `deviceHash`…) được test giữ lại (`TestDeniedKeepsTheEventKeys`);
  - **dữ liệu HTTP** (`pii.MaskHTTP`, chỉ producer audit dùng): bỏ thêm khoá đúng bằng `code` (mã uỷ quyền OAuth; trong sự kiện domain `code` là nhãn nên `pii.Mask` giữ), `sessionId` / `session_id` (phiên đăng nhập; id phiên phòng chờ trong sự kiện domain được giữ), `authCode`; giá trị là URL thì bỏ userinfo, fragment và mọi tham số query có tên bị cấm (URL thanh toán VNPay mang `vnp_SecureHash`). Header `Authorization`, `Cookie`, `Set-Cookie` bị bỏ theo tên;
  - **một luật giữ** (`keepKeys`): `signatureValid` (kết quả kiểm chữ ký của bản ghi `gateway`) được giữ dù có từ `signature`, **chỉ khi giá trị là boolean** và chỉ đúng tên đó (`signatureValue`, `validSignature` vẫn bị bỏ; chuỗi dưới tên `signatureValid` bị bỏ). Test: `TestSignatureValidIsKeptAsABoolean`;
  - **theo đường dẫn** (`pii.Rule`): `tickets[].code` (mã vé của `tickets.issued`, app soát vé nhận mã gõ tay nên nó là thông tin vào cổng) → chỉ giữ 3 ký tự cuối (`*******2WT`). `orderCode`, `zoneCode`, mã loại vé không phải thông tin vào cổng nên giữ. Danh sách rule: `maskRules` trong `eventlog/decode.go`, kèm kết quả rà soát mọi message sự kiện;
  - văn bản tự do (chuỗi có khoảng trắng): che e-mail và số điện thoại Việt Nam đứng riêng; chuỗi không có khoảng trắng (id, mã giao dịch) không bao giờ bị coi là số điện thoại;
  - id, mã đơn và IP giữ nguyên (là khoá tra cứu).
- **Schema ClickHouse** (`eventlog/schema/NNNN_*.sql`, nhúng trong binary, áp lúc khởi động, ghi vào `eventlog.schema_version`; mọi lệnh `IF NOT EXISTS`, nhiều replica chạy cùng lúc vẫn đúng): `events` (`ReplacingMergeTree`, `PARTITION BY toYYYYMM(ts)`, `ORDER BY (toDate(ts), source, type, ts, topic, partition, offset)`, bloom filter trên `order_id`, `order_code`, `customer_id`, `provider_txn_id`, `provider_ref`, `request_id`, `admission_jti`, `device_hash`, `ip`, `seat_id` (v1) và `ticket_id`, `attempt_id` (v2, cho tra cứu `id`); payload `ZSTD(3)`), `rejected` (`ORDER BY (topic, partition, offset)`). Bảng `rejected` có TTL theo nguồn như `events` (bản ghi của topic audit không phải `audit.gateway`: ngắn; còn lại: dài). TTL không nằm trong file SQL: mỗi lần khởi động dịch vụ so TTL của bảng với `EVENTLOG_TTL_SHORT_DAYS` (90: dòng `http` / `limit` của giai đoạn 2) và `EVENTLOG_TTL_LONG_DAYS` (400: dòng còn lại và `rejected`), khác thì `ALTER TABLE … MODIFY TTL … SETTINGS materialize_ttl_after_modify = 0` (chỉ đổi metadata, **không** sinh mutation viết lại toàn bảng; dòng cũ theo TTL mới khi part của nó được merge lần tới; hai replica cùng khởi động thì lần đổi thứ hai là vô hại). Đọc dùng `FINAL` (truy vết) hoặc `uniqExact(topic, partition, offset)` (đếm).
- **API** (`eventlog/trace.go`): `GET /v1/admin/trace?orderId|orderCode|txn|customerId|requestId|jti|deviceHash|ip&from&to&limit`, chỉ trên listener backoffice, staff auth như các route admin khác. `requestId` nhận thêm dấu `/` (request id của chi có dạng `host/ngẫu-nhiên-000001`); `txn` khớp cả `provider_txn_id` lẫn `provider_ref`. Thêm `id=<uuid>` cho UUID chưa rõ loại: một truy vấn tìm nó ở `order_id` / `customer_id` / `ticket_id` / `attempt_id`, và `matched` trong câu trả lời nói nó khớp cột nào. Ít nhất một mã (nhiều mã thì AND); `from` / `to` RFC 3339, mặc định 30 ngày gần nhất, `from` bắt buộc với `ip` / `deviceHash`; `limit` 1–1000 (mặc định 200). Trả `items` theo thời gian tăng dần (`ts`, `source`, `service`, `type`, `topic`, `partition`, `offset`, `status`, `errorCode`, các cột id, `payload` đã che), `truncated`, `from`, `to`, `links` (các `orderIds`, `orderCodes`, `customerIds`, `attemptIds`, `ticketIds` có trong kết quả). `orderCode` đi một bước: tìm `order_id` của các sự kiện mang mã đó (`order.paid`, `tickets.issued`) rồi trả mọi sự kiện của đơn; không lan sang đơn khác của cùng khách. Mọi giá trị là tham số ràng buộc phía server (`{name:Type}`), không ghép vào SQL. Sai tham số → `400 VALIDATION_FAILED` (`details.issues`); ClickHouse không tới được, quá hạn (3 s ở request, `max_execution_time` 2 s ở server) hay quá tải → `503 EVENTLOG_UNAVAILABLE` + `Retry-After: 5`; lỗi khác của truy vấn → `500 INTERNAL` (nguyên nhân chỉ nằm trong log, không gửi cho client). Mỗi lần tra cứu ghi một dòng log `trace lookup` có `staff` và các tham số (ai tra ai), cho tới khi topic audit của giai đoạn 2 đảm nhận.
- **Metric** (cổng nội bộ `:9126/metrics`): `dticket_eventlog_insert_stuck_seconds` (tuổi bản ghi cũ nhất đang giữ chưa ghi được; 0 khi không giữ gì), `dticket_eventlog_rows_inserted_total{topic}`, `dticket_eventlog_rejected_total{topic,reason}` (`not_json`, `schema_mismatch`, `time_out_of_range`, `store_refused`, `payload_omitted`), `dticket_eventlog_skipped_total{topic}`, `dticket_eventlog_insert_errors_total`, `dticket_eventlog_batch_seconds` (histogram), `dticket_eventlog_committed_offset{topic,partition}`, `dticket_eventlog_lag_records{topic,partition}`. `/readyz`: Kafka và ClickHouse trả lời.
- **Backoffice:** trang `#/trace` "Truy vết" (`apps/admin/src/trace.ts`): một ô tìm + loại mã (tự nhận diện mã đơn `DT…`, IP, UUID → tra theo `id` (đơn / khách / vé / lần thanh toán) và hiện "Mã này khớp theo: …", còn lại → mã giao dịch cổng), khoảng ngày, dòng thời gian (giờ Việt Nam đến mili giây, dịch vụ, tên sự kiện tiếng Việt, trạng thái), payload JSON mở ra dạng text. Bản ghi audit hiện theo nguồn: `http` → method + route, "HTTP 201 · 34 ms" (từ 400 trở lên tô đỏ); `gateway` → thao tác bằng chữ ("Cổng báo kết quả (IPN)", "Tạo giao dịch tại cổng"…), cổng · kết quả · mã kết quả · "chữ ký hợp lệ" / "CHỮ KÝ SAI" · thời gian; `limit` → tên luật bằng chữ ("Vượt giới hạn theo tài khoản ở phòng chờ", "Gắn cờ ở phòng chờ: DEVICE_FANOUT"…) · từ chối / gắn cờ / đạt. Trên bảng có **bộ lọc theo nguồn** (Sự kiện nghiệp vụ / Yêu cầu HTTP / Cổng thanh toán / Chặn - gắn cờ, kèm số dòng; ẩn hiện tại chỗ, không gọi lại API). Ô tìm tự nhận request id theo dạng `host/xxx-000001`. Dòng của "Đối soát bán vé" và "Email đã gửi" có link "Truy vết" theo id đơn; mỗi khách ở "Cờ chống bot" có link theo id khách.
- **Chưa làm (giai đoạn 3):** sự kiện tồn kho, `GET /v1/admin/trace/checks`, manifest k8s.

### `platform/auditlog` (GO-API-131 giai đoạn 2)
- **Trách nhiệm:** thư viện ghi bản ghi audit của commerce, queue-http và identity lên topic `dticket.log.audit.v1` (delete, 7 ngày, 6 / 12 partition; key = khoá truy vết: `orderId`, không có thì `customerId`, không có thì `requestId`). **Không bao giờ nằm trên đường nó mô tả:** `Emit(ctx, Record)` chỉ đặt một con trỏ vào hàng đợi trong bộ nhớ (mặc định 10 000), không chặn, không trả lỗi, không panic ra ngoài (có `recover`). Bản ghi **có thể mất** (thiết kế): cái gì không được mất thì đi qua outbox.
- **Flusher:** một goroutine mỗi tiến trình lấy bản ghi khỏi hàng đợi, mã hoá (`AuditRecord` → protojson), che (`pii.MaskHTTP`), cắt (mỗi map tham số ≤ 4 KiB, user agent ≤ 256 ký tự, cả bản ghi ≤ 24 KiB) rồi đưa cho **client Kafka riêng** (không dùng chung với outbox relay hay consumer nào) bằng `TryProduce`: `acks=1` (leader), linger 200 ms, lz4, bộ đệm client = cỡ hàng đợi, mỗi bản ghi chờ tối đa 15 s. TLS / SASL lấy từ `KAFKA_*` của dịch vụ (`kafkax.Security`). Tắt dịch vụ: flush tối đa 2 s.
- **Rơi bản ghi:** hàng đợi đầy (`queue_full`), Kafka không nhận kịp hoặc bộ đệm client đầy (`kafka`), không mã hoá được (`encode`), quá lớn (`too_large`), chưa gửi xong lúc tắt (`shutdown`: mọi bản ghi đã nhận mà chưa được broker xác nhận khi `Close` kết thúc, đếm đúng một lần, kèm dòng log `audit log closed … not_delivered_at_shutdown=N`), panic trong thư viện (`panic`), bản ghi `limit` vượt trần của luật (`limit_capped`) → đếm ở `dticket_auditlog_dropped_total{reason}` và **một dòng WARN mỗi phút** (`audit records dropped`, kèm số theo lý do). Metric khác: `dticket_auditlog_emitted_total`, `dticket_auditlog_produced_total`, `dticket_auditlog_queue_length`.
- **Giới hạn bộ nhớ và chống ngập:** hàng đợi bị chặn theo **số bản ghi** (10 000) **và theo byte** (kích thước ước lượng của bản ghi đang chờ ≤ `AUDITLOG_MAX_BUFFER_BYTES`, mặc định 32 MiB); client Kafka cũng vậy (`MaxBufferedRecords`, `MaxBufferedBytes` cùng giá trị): tối đa khoảng 2 × 32 MiB mỗi tiến trình. Bản ghi `limit` có **trần theo luật và kết quả** (token bucket 50 bản ghi / giây mỗi tiến trình cho mỗi bộ luật + trạng thái + `attrs.limit`; kết quả không từ chối gì (`PASS` / `OK`) chỉ 10 / giây; vượt thì bỏ, đếm `limit_capped`): một đợt Turnstile `PASS` không chiếm chỗ của `FAIL`, từ chối của poll đơn (`order.get`) không chiếm chỗ của `order.create` / `payment.create`: một khách poll dồn dập hay một đợt từ chối không thể làm đầy hàng đợi mà bản ghi đơn hàng / thanh toán dùng chung. Bản ghi không có khoá truy vết (không đơn, không khách, không request id) được gửi với key rỗng thật (nil) để Kafka rải đều partition.
- **Cấu hình:** `AUDITLOG_ENABLED` (mặc định `true` ở development / test; ở production **mặc định tắt**, bật thì phải có `AUDITLOG_HASH_SALT` ≥ 16 ký tự), `AUDITLOG_HASH_SALT`, `AUDITLOG_QUEUE_SIZE` (10 000), `AUDITLOG_KAFKA_BROKERS` (mặc định `KAFKA_BROKERS` của dịch vụ). Tắt = `Emit` và middleware không làm gì, không tạo client Kafka.
- **Middleware HTTP** (`auditlog.Middleware`): gắn trong `api.NewServer` (`Deps.Audit`, giữa request log và recoverer: panic đã được recoverer trả 500 vẫn được ghi) cho commerce và identity, và trong router của queue-http (`wr/httpapi/server.go`, sau `auditlog.RequestID`). Một bản ghi `http` mỗi request **sau khi handler trả về**: method, **route pattern** (không phải đường dẫn thô), mã HTTP, mã lỗi (đọc `code` trong ≤ 256 byte đầu của **riêng response lỗi**), thời gian, request id (**luôn do server sinh**: `auditlog.RequestID` thay cho `middleware.RequestID` của chi ở cả ba dịch vụ, xoá `X-Request-Id` client gửi trước khi chi đọc; request id là khoá truy vết nên client không được chọn. Giá trị client gửi, nếu ≤ 64 ký tự và chỉ gồm chữ, số, `. _ : / -`, được giữ ở `attrs.client_request_id` của bản ghi `http`), `customerId` (chỉ từ access token đã verify: `BuyerAuth.Middleware`, `authenticate` của queue-http, hoặc kết quả đăng nhập thành công), các id handler biết (`auditlog.With(ctx, key, value)`: `order_id`, `attempt_id`, `admission_jti`, `queue_id`, `show_id`…), IP client **do chính dịch vụ suy ra** (hàm `ClientIP` truyền vào: `reqinfo.ClientIP` / `proxyaddr`), `X-Device-Hash`, user agent, hash của `Idempotency-Key`. **Không bao giờ ghi body request / response**, không ghi header. Chi phí trên request: một struct nhỏ + một wrapper response trước handler, một lần đặt vào hàng đợi sau handler; không I/O. Request `GET` không thể là route được ghi (`auditlog.Candidate`: sơ đồ ghế, catalogue, danh sách vé) đi thẳng qua, không cấp phát gì. Ngoại lệ: `GET /v1/me/orders/{id}` (trang kết quả poll) được cho vào middleware dù **không** có bản ghi `http`, vì nó có giới hạn theo khách và bản ghi `limit` của một khách poll quá mức phải mang khách, request id, IP, thiết bị. Handler panic mà chưa ghi gì (queue-http không có recoverer bên trong) được ghi là `500`, không phải `200`; panic vẫn đi tiếp. Bản ghi tạo trong một request (`gateway`, `limit`) mang giờ lúc nó xảy ra, bản ghi `http` mang giờ bắt đầu request; hai bản ghi cùng mili giây được xếp theo offset Kafka (bản ghi `gateway` của một IPN có thể đứng ngay trước dòng `http` của chính IPN đó).
- **Route được ghi** (`auditlog.Logged`, test `TestAuditLoggedRoutes` so với bảng route thật):
  - commerce: `POST /v1/me/orders`, `POST /v1/me/orders/{id}/cancel`, `POST /v1/me/orders/{id}/payments`, `GET|POST /v1/payments/{provider}/ipn`, `GET /v1/payments/{provider}/return`, `GET /v1/payments/mock/pay` (dev), và mọi lệnh ghi backoffice (`POST /v1/admin/risk-flags/{id}/action|dismiss`, `POST /v1/admin/emails/{id}/resend`);
  - identity: `POST /v1/auth/otp/request`, `/otp/verify`, `/password/login`, `/refresh`, `/logout`, `PATCH /v1/me`, `PUT /v1/me/account`, `PUT /v1/me/password`;
  - queue-http: `POST /wr/v1/join`, `/redeem`, `/release`, `GET|DELETE /wr/v1/me`, và mọi lệnh ghi `/admin/v1/waiting-room/*`.
  - **Không ghi** (khối lượng, hoặc không đổi gì): `/healthz`, `GET /wr/v1/status` (poll), JWKS, catalogue và mọi `GET` khác (kể cả `GET /v1/me/orders/{id}` mà trang kết quả poll, `GET /v1/shows/{id}/seats`, các `GET` backoffice), `/dev/*`, `/internal/*`. Hệ thống không có route "hold" riêng: giữ chỗ nằm trong `POST /v1/me/orders`. catalog, ticketing, notification, eventlog chưa gắn middleware (lệnh ghi backoffice của catalog chưa có bản ghi `http`).
- **Bản ghi `gateway`** (`payments/audit.go`): mọi lần gọi ra cổng: `auditedCreate` (`CreateAttempt`), `auditedQuery` (job `payment.query`, đối soát, và truy vấn ở return URL), `auditedRefund` cho `refund` và `refund_query` (job `refund.execute`); mọi callback vào: `auditCallback` ở cuối handler IPN và return (sau khi đã quyết định câu trả lời). Mang: cổng, thao tác, `providerRef`, `providerTxnId`, mã kết quả, `signatureValid` (callback và câu trả lời có kiểm chữ ký), thời gian, `attemptId`, `orderId` (với callback: lấy từ attempt mà `Apply` khoá, qua `auditlog.With`), tham số gửi / nhận đã bỏ chữ ký, khoá bí mật và số thẻ; URL chỉ còn scheme + host + path.
- **Bản ghi `limit`:** giới hạn theo tài khoản của queue-http (`wr.account_limit`: `limitAccount`; `wr.join_limit`: `rateLimitJoin`), từ chối của guard (`guard`: `guard.Middleware` → `auditRefusal`, kèm `reason` `MISMATCH` / `REVOKED` / `QUEUE_NOT_OPEN` / lý do của valve; `INVENTORY_BUSY` không ghi vì là guard tự đóng), giới hạn theo khách của commerce (`rate_limit`: `ratelimit.Limiter.Middleware`), chặn theo điểm rủi ro (`risk.block`: `riskGate`), cờ (`wr.flag.<RULE>`: `FlagRecorder.detach`; `risk.flag.<RULE>`: `risk.Service.Record`), kết quả Turnstile (`turnstile`: join / redeem của queue-http, checkout của commerce; `PASS` / `FAIL` / `UNAVAILABLE`), giới hạn đăng nhập / OTP của identity (`identity.rate_limit`: `Module.fail` khi 429). **429 do nginx ở biên trả không tới dịch vụ nên không có trong log này** (xem access log của nginx); không chuyển log nginx vào đây.
- **Che ở producer:** e-mail / số điện thoại mà request nói tới (đăng nhập, xin OTP) **không rời tiến trình**: chỉ có `subjectHash` = HMAC-SHA256(khoá = `AUDITLOG_HASH_SALT`, giá trị đã chuẩn hoá: chữ thường; số điện thoại chỉ còn chữ số, `+84` / `84` → `0`) cắt còn 128 bit (32 ký tự hex), cùng một người cho cùng một hash; `Idempotency-Key` cũng chỉ còn hash. IP được giữ (cần cho việc tìm bot). Mọi thứ còn lại qua `pii.MaskHTTP`.

### `risk`
- **Trách nhiệm:** luật gắn cờ bot ở checkout (`rules.go`: các hàm thuần và bảng điểm), lưu cờ, tính điểm, chặn.
- **API:** `EvaluateCheckout`, `EvaluatePaid`, `Record` (advisory xact lock, mỗi luật chỉ tính một lần), `Score`, `Blocked`, `Dismiss`, `Action` (chặn khách qua blocklist), `CleanupCheckoutEvents`.
- **Pool:** đánh giá chạy bất đồng bộ trên pool riêng. Số việc đồng thời tối đa bằng `RISK_PG_MAX_CONNS`, vượt thì bỏ và đếm `EvalDropped`.
- **Bảng:** `risk_flag`, `risk_checkout_event`.

### `ratelimit`
- **Trách nhiệm:** token bucket theo khách trên Redis, giờ lấy từ Redis `TIME`.
- **Giới hạn:** `order.create` 10/phút, `payment.create` 10/phút, `order.get` 2/s; vượt thì `429 RATE_LIMITED` kèm `Retry-After`.
- **Khi Redis lỗi:** cho request đi qua, log WARN và đếm counter.

### `testkit`
- **Trách nhiệm:** testcontainers cho Postgres 16, Redis 7, Kafka, ClickHouse (`StartClickHouse`: cùng image với compose; `Stop` / `Start` giữ dữ liệu và địa chỉ, để test "kho log mất rồi có lại") và kho S3. `StartS3` chạy SeaweedFS 3.97 (image khoá digest, ghi đè bằng `S3_IMAGE`) với hai bucket; `StartMinio` đã bỏ (f325cd3).
