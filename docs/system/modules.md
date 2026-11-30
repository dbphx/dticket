# Module backend (`backend/internal/*`)

Mỗi mục ghi bốn thứ: package làm gì, API chính, ai gọi nó, bảng nó sở hữu và bất biến nó giữ. Chi tiết luồng ở [flows.md](flows.md).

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
- **API:** `Add(ctx, tx, aggregate, type, payload)`, id là UUIDv7.
- **Bảng:** `outbox`.
- **Bên đọc:**
  - controller phòng chờ đọc `order.paid`;
  - (`catalog.show.cancelled` / `catalog.event.cancelled` là fact cho dịch vụ khác; huỷ đơn do job `orders.cancel_show`.)

### `api`
- **Trách nhiệm:** `Config`/`LoadConfig` (`config.go`, xem [operations.md](operations.md)), router, `RenderError`, `BuyerAuth` (verify JWT identity, kiểm block marker, claim `phone_verified`).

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
- **Trách nhiệm:** marker chặn khách trong Redis, nạp lại từ PG mỗi 2 s, nên mất Redis không làm mở khoá cho ai.
- **Ai dùng:** BuyerAuth, queue (join, redeem), nút "chặn khách" của risk.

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

### `wr/*` (phòng chờ, binary `cmd/queue`)
| Package | Việc |
|---|---|
| `core` | logic thuần: phanh, trạng thái, lỗi (`WR_*`) |
| `store` | khoá Redis và các script Lua |
| `pg` | ghi bền `waiting_room_*` |
| `httpapi` | route `/wr/v1/*` (join có Turnstile, redeem, status, me, release: rời trang mua vé trả suất ngay, spec 06 §7.5a), admin, internal. Mọi route nhận `q` (mặc định `main`; sai thì 400 `WR_QUEUE_INVALID`); `status?event=<uuid>` trả trạng thái hàng đang phục vụ sự kiện (`q` và `event` cùng lúc thì 400). Chỉ `main` và hàng sống có bundle (snapshot 1 s), hàng lạ thì OFF / 409 `WR_OFF`. Cache nginx của status khoá theo `q` và `event`; status chỉ nhận query đúng dạng chuẩn (khác thì 400) |
| `controller` | supervisor dò hàng sống mỗi 2 s và chạy một role (leader, tick, opening, reconcile 5 s, cờ bot, recovery) cho mỗi hàng cộng `main`; role của hàng đã kết thúc còn chạy thêm 10 phút. Order consumer chạy một lần (role main, một cursor). Sức khoẻ api và độ trễ writer chỉ theo `main` |
| `keys` | ký admission JWT và ticket |
| `adapters` | Turnstile, access-token verifier, staff auth, metrics |
| `apihealth` | api ghi sức khoẻ route đặt vé để controller phanh |
| `admin` | API admin phiên: registry store theo hàng, thao tác trên hàng của chính session; danh sách session qua mọi hàng (`?eventId=`); chặn khách thu hồi ở mọi hàng sống |
| `config` | env của queue |

**Hàng đợi theo sự kiện (2026-11-28):**
- Session tạo kèm `eventId` chạy trong hàng `queue_id = eventId` (uuid viết thường), nếu không thì `main`. Mỗi hàng một session sống; nhiều hàng sự kiện chạy song song với `main`.
- **Resolve(event) (2026-11-29):** hàng của sự kiện nếu có session `state <> 'ENDED'`; không thì ungated (guard cho qua, `status?event=E` trả OFF với `qid = E`, `opensAt` null). Không bao giờ rơi về `main`; `pg.ResolveQueue` chỉ trả `main` khi `eventID` rỗng.
- **Hàng của sự kiện chưa mở (2026-11-29, GO-API-58):** sự kiện có session riêng `state <> 'ENDED'` mà `prequeue_at > now()` → guard từ chối mọi đơn `409 SALES_CLOSED {reason:"QUEUE_NOT_OPEN", prequeueAt, opensAt}`, dù cửa sổ bán của loại vé đã mở và dù `main` đang sống hay tắt (cùng cache 1 s / cũ tối đa 30 s với Resolve). `status?event=E` khi đó trả status của chính E (OFF kèm `opensAt`), không phải của `main`; trang chờ hiện "Hàng chờ chưa mở. Mở lúc …" và không chuyển đi. Session đã lên lịch của `main` không chặn.
- **Công tắc phòng chờ (2026-11-29, GO-API-74):** `wr/admin/gate.go` (`Gate`, `GateOn`, `GateOff`), `wr/pg/admin.go` (`GateEventRow` share-lock event, `LiveEventSession`, `EndEventSessions`), `catalogadmin` `endGate` (huỷ sự kiện/suất cuối tắt cổng cùng tx). Route trên queue-http: `GET /admin/v1/waiting-room/events/{id}` (`{on, session, live:{waiting, activeAdmissions, carried, maxActive, unavailable?}}`; Redis lỗi thì `200` từ PG, `unavailable:true`), `POST …/on` (body tuỳ chọn `maxActive|rate|burst|admissionTtlS`), `POST …/off`. Mã lỗi: `404 EVENT_NOT_FOUND`, `409 EVENT_NOT_SELLABLE {status}`, `409 CONFLICT {reason:"GATE_SWITCHING"}`.
- **Người đã có đơn (carried, GO-API-71/73):** `pg.CarriedOrders(qid, sessionID)` (đơn `PENDING_PAYMENT`, hold ACTIVE chưa hết hạn, `o.event_id = E`, và carried trừ khi `admission_jti` là admission còn sống của session hiện tại: jti rỗng, của session cũ hoặc đã nhả/hết hạn/thu hồi vẫn là carried, nên bật→tắt→bật không cho mua gấp đôi `maxActive`; `ORDER BY expires_at DESC`, tối đa 100.000; `main` trả rỗng). Controller `syncCarried` mỗi nhịp sau `PruneActive` và trước chuyển trạng thái; Lua `sync_carried` ghi `carry:{orderId}` vào `active` và tập đôi `wr:{qid}:carried` (cùng score), `counters.lua` đếm bằng hai ZCOUNT, `prune_active` dọn cả hai, `clear_carried` xoá khi DRAINING → OFF/ENDED hoặc nhịp không còn session sống. Recovery cũng đồng bộ carried. `maxActive` tính cả carried; DRAINING → OFF chỉ chờ người được admit. PG lỗi: member giữ, hết hạn theo score.
- Order consumer nhả đúng admission đã thanh toán (`admissionJti` trong outbox) trong hàng của nó; fallback theo customer chỉ ở `main`. Failover Redis báo cho mọi hàng sống.
- Ticket và admission mang `qid` thật.

Spec: `06-waiting-room.md`.

## Catalog và backoffice

### `catalog`
- **Route công khai:**
  - `GET /v1/events`.
  - `GET /v1/events/{slug}`: slug cũ trả `301` với `Location` và body `{code:"EVENT_MOVED", slug}`.
  - `GET /v1/shows/{id}/seats`: đọc bản chụp `show_section` và `show.seatmap_view_box`.
- **Số vé còn lại:** cộng số ở `ticket_type` với số ở các bucket.
- **`LockForSale(ctx, tx, showID) (SaleState, error)`:** khoá event rồi show `FOR SHARE`. Là bước đầu của mọi tx giữ chỗ, thanh toán, huỷ, hết hạn. `SaleState.Closed()` cho biết suất hoặc sự kiện đã huỷ; `SaleState.Stopped` (từ `event.sale_stopped_at`) cho biết admin đã ngừng bán. Stopped làm `LockForSale` trả `ErrSalesClosed` (đơn mới bị `409 SALES_CLOSED {reason:"STOPPED"}`), nhưng `Closed()` vẫn false nên thanh toán, huỷ và hoàn tiền của đơn có sẵn không bị chặn.

### `catalogadmin` (chỉ trên listener :8081)
- **Phạm vi:** CRUD sự kiện, suất, loại vé; vòng đời publish, start-sale, cancel; audit trước và sau.
- **Sức chứa có bucket** (`capacity.go`, 07 §5.2): khoá mọi bucket, chia lại, không cho xuống dưới số đã giữ cộng đã bán (`CAPACITY_BELOW_COMMITTED`). Đổi số bucket chỉ khi chưa ai giữ hay mua (`BUCKETS_CHANGE_NEEDS_EMPTY`).
- **Sơ đồ ghế** (`seatmap.go`, `seats.go`): `ParseSeatMap` định dạng `seatmap/v1`. Import `PUT /v1/admin/venues/{id}/seatmap` (có `?dryRun`), export `GET`, `POST /v1/admin/shows/{id}/seats/materialize` (chỉ khi sự kiện DRAFT), `.../assign`.
- **Vé theo khu (zone):** trong sơ đồ, một khu có `"zone": true` chỉ có hình dạng, không có ghế (migration 00012).
  - Loại vé GA có `zoneCode` để bán khu đó theo số lượng. Kho vé vẫn là GA.
  - Trang mua vé vẽ các khu trên sơ đồ; khách bấm khu rồi chọn số lượng.
  - Admin có kiểu vé "Theo khu" khi thêm loại vé.
  - Dữ liệu mẫu: `pnpm dev:seed-seated` tạo thêm `fan-meeting-zones` (12 khu).
- **Phòng chờ, khi trang mua vé đủ người:** redeem trả `WR_BUSY` kèm `details.reason`.
  - `CHECKOUT_FULL` (kèm `maxActive`, thử lại sau ít nhất 2 giây): trang chờ hiện "Sắp tới lượt bạn: trang mua vé đang đủ N người" thay vì "Đến lượt bạn".
  - `RATE`: van giới hạn số người vào mỗi giây.
- **Danh sách sự kiện ở phòng chờ** (`status.events`) đọc từ catalog (`PgEventAvailability`): các sự kiện đang bán hoặc vừa hết vé, gắn nhãn AVAILABLE / LOW (còn ≤ 10%) / SOLD_OUT. File `tools/dev/events.json` chỉ còn dùng trong test.
- **Trang quản lý theo sự kiện** (backoffice `#/events/{id}?tab=…`): gồm 8 tab Tổng quan, Thông tin, Thời gian & suất diễn, Loại vé & giá, Sơ đồ ghế, Phòng chờ, Giới hạn mua, Chống bot.
  - Tab Phòng chờ gọi `/admin/v1/waiting-room/*` của queue-http, qua proxy trên :8081.
  - Phiên phòng chờ có `eventId` (migration 00011). Từ 2026-11-28 mỗi sự kiện có hàng riêng (`queue_id = eventId`), chạy song song với `main`.
  - **Từ 2026-11-29 tab là một công tắc** (`apps/admin/src/waitingroom.ts`): `button[role=switch]` bật/tắt qua `…/events/{id}/on|off` (xác nhận trong trang, không `window.confirm`); khi bật có form Cài đặt (Số người mua cùng lúc, Tốc độ vào, Burst, Thời gian được mua) gửi PATCH session chỉ các trường đổi, đổi tốc độ quá 50% hỏi lại rồi gửi `confirm:true`; số liệu `GET …/events/{id}` làm mới mỗi 3 giây (chuỗi `setTimeout`, không chồng lượt, dừng khi tab ẩn hoặc rời trang), `live.unavailable` hiện "Không đọc được số liệu trực tiếp." mà công tắc vẫn dùng được; `409 GATE_SWITCHING` tải lại tab. Đã bỏ form tạo/lên lịch session, các nút action, danh sách session đã kết thúc và cảnh báo `main` đang sống. Thẻ Tổng quan hiện "Phòng chờ: Đang bật/Đang tắt".
  - Trang web công khai: chi tiết sự kiện có `id`; link phòng chờ mang `&event=`; trang chờ đọc `event`, poll `status?event=`, gửi `?q=` (bỏ khi `main`), ticket `dt_wr_ticket:<qid>` và kênh `dt-wr:<qid>` (`main` giữ `dt_wr_ticket`, `dt-wr`).
  - `admissionTtlS` (thời gian được ở trong trang mua vé) sửa được bằng PATCH; giá trị mới áp dụng cho người vào từ lúc sửa. Lỗi cũ (từ GO-API-38, sửa GO-API-75): PATCH `admissionTtlS` trả 500 vì cột `admission_ttl_s` thiếu trong whitelist cột PG (`sessionPatchColumns`).
  - **Web (2026-11-29):** `admissionForEvent` chỉ nhận admission có `qid` đúng id sự kiện; `clearAdmissionForEvent` còn xoá admission `main` hoặc cũ, giữ admission của sự kiện khác. Trang chờ có `GateOffWatch` (`view.ts`): đã thấy hàng sống rồi status OFF thì hiện "Phòng chờ đã tắt — bạn có thể mua ngay." và sau `GATE_OFF_NOTICE_MS` (1,5 s) sang checkout; reset khi đổi hàng.
- **Thời gian mua vé** (web checkout): khách vào qua phòng chờ sẽ thấy đồng hồ đếm hạn token vào cửa.
  - Hết giờ khi chưa có đơn: nếu còn vé thì khách được đưa về `/waiting?…&expired=1`; phòng chờ báo lý do, tự xếp lại vào hàng và cấp số mới. Nếu hết vé thì chỉ báo hết vé.
  - `ADMISSION_EXPIRED` từ server khi bấm "Đặt vé" được xử lý giống hệt.
- **Chọn sơ đồ cho sự kiện** (`venues.go`): sơ đồ ghế đi theo địa điểm, nên chọn địa điểm khi thêm suất diễn là chọn sơ đồ.
  - `POST /v1/admin/venues {name, provinceCode}` tạo địa điểm mới, chưa có sơ đồ.
  - `GET /v1/admin/catalog/options` trả kèm `seats` và `sections` (số ghế và số khu còn hiệu lực) cho từng địa điểm.
  - `GET /v1/admin/events/{id}` trả cho mỗi suất `sections[]` (`code`, `name`, `color`, `seats`, `assigned`, `ticketTypes`), lấy từ `show_section`.
  - Backoffice: dropdown địa điểm ghi rõ "sơ đồ N ghế, K khu" hoặc "không sơ đồ (vé đứng)", có xem trước sơ đồ, và tự tạo ghế khi thêm suất. Gán loại vé bằng cách tick các khu.
- **Slug** (`slug.go`): đổi được trừ khi CANCELLED hoặc ENDED. Slug cũ vào `event_slug_history`. Có advisory xact lock theo hashtext, xếp theo giá trị hash. Trùng thì `SLUG_TAKEN`.
- **Cover:** route media `presign`, `complete`, `get`. Publish bắt buộc có cover READY (`COVER_REQUIRED`).
- **Ngừng bán:** `POST /v1/admin/events/{id}/stop-sale` (`ON_SALE → SOLD_OUT` cộng `sale_stopped_at`) và `/resume-sale` (ngược lại; `SOLD_OUT` không có cờ thì `409 INVALID_STATE_TRANSITION`). Audit `CATALOG_EVENT_STOP_SALE` / `CATALOG_EVENT_RESUME_SALE`. Public: `SOLD_OUT`, `onSale=false`.
- **Email vé** (`emails.go`): `GET /v1/admin/emails` (lọc `orderId`, `eventId`, `status`; chỉ có `limit` ≤ 200, không phân trang), `GET /v1/admin/emails/{id}` (kèm html, text), `POST /v1/admin/emails/{id}/resend` (đơn phải `PAID` hoặc `FULFILLED`, nếu không `409 ORDER_NOT_PAID`; mail đang `QUEUED` thì `409 EMAIL_QUEUED`; gọi `mail.EnqueueResend` với dedupe key mới). Route nằm trong `catalogadmin`, không có package `admin` riêng.
- **Cờ bot:** `GET /v1/admin/risk-flags`, `POST …/{id}/dismiss|action`.
- **Khoá:** đường admin khoá event, show FOR UPDATE với `lock_timeout 5s`; quá hạn thì `503 ADMIN_BUSY_RETRY` kèm `Retry-After: 2`.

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
  - `GET /v1/me/orders/{id}` (OrderView có payments và refunds).
  - `POST /v1/me/orders/{id}/cancel`, khi đơn không ở trạng thái chờ thì `ORDER_NOT_PENDING`.
- **Id tất định:** `OrderID(customerId, key)`, `AttemptID`, `ProviderRef` là UUIDv5.
- **Hàm khác:** `PriceOrder` (hàm thuần, có property test), `Transition`/`TransitionBy` (`UPDATE … WHERE status = ANY($from)` cộng history; **người gọi phải giữ orders FOR UPDATE**), `LockOrder`, `ShowOfOrder`, `LoadView`, `OnHoldExpiring`.
- **Job và tác vụ:** `hold.expire`, `inventory.sweeper`, `orders.cancel_show` (huỷ đơn khi commerce huỷ suất / sự kiện).
- **Bảng:** `orders`, `order_item`, `order_status_history`.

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

### `tickets`
- **Job:** `tickets.issue` (lease 60 s, batch 4), enqueue bởi `payments.markPaid` trong cùng tx với `PAID` (dedupe `tickets.issue:{orderId}`).
- **`HandleIssue`:** một tx; `LockOrder`, đơn không `PAID` thì không làm gì. Chèn một `ticket` cho mỗi `order_item` ACTIVE (`ON CONFLICT DO NOTHING`); mã trùng thì thử lại tối đa 8 lần. Nếu đơn có `buyer_email` hợp lệ (kiểm lại bằng `orders.NormalizeBuyerEmail`): render mail, chèn `email_message` `ON CONFLICT (order_id) DO NOTHING`, và chỉ khi chèn được mới enqueue `email.send`. Chạy lại hay chạy song song vẫn một bộ vé và một mail.
- **`NewCode`:** 10 ký tự Crockford base32 từ `crypto/rand`, không thiên lệch.
- **Chưa có:** QR, PDF, chuyển đơn sang `FULFILLED`, thu hồi vé khi hoàn tiền. Soát vé sau này phải kiểm tra đơn còn `PAID`/`FULFILLED`.
- **Bảng:** `ticket`.

### `mail`
- **Job:** `email.send` (lease 60 s, batch 4).
- **`Sender`:** `LogSender` (khi không đặt `SMTP_HOST`: trạng thái `LOGGED`, log có to, subject, message id, **không** có thân thư) và `SMTPSender` (`net/smtp`: dial 10 s, I/O 30 s hoặc deadline của ctx nếu sớm hơn; STARTTLS nếu server có; PLAIN auth chỉ khi có `SMTP_USER`; thư multipart text + html base64, subject mã hoá Q).
- **`HandleSend`:** dòng không còn `QUEUED` thì xong. Thành công → `SENT`/`LOGGED` + `sent_at`. Lỗi tạm thời (dial, SMTP 4xx, quá deadline lease) → `attempts+1`, `last_error` (cắt 500 byte), `ErrRetryAt` với `mail.RetryDelay` (1 phút, 5 phút, 15 phút, 1 giờ; riêng email.send, không dùng `jobs.Backoff`); lần thứ 5 → `FAILED`. Lỗi vĩnh viễn (`mail.Permanent`: SMTP 5xx, địa chỉ nhận không parse được, CR/LF trong header) → `FAILED` ngay, không thử lại. Chỉ `context.Canceled` (tắt runner) để nguyên dòng. Đơn không bị đụng tới khi mail lỗi.
- **Giao ít nhất một lần:** không giữ khoá dòng trong lúc gửi; nếu tiến trình chết sau khi SMTP nhận thư mà trước khi ghi `SENT` thì mail có thể gửi hai lần.
- **Nội dung:** tiếng Việt, kèm tên sự kiện, suất, giờ (ICT), địa điểm, từng vé (loại, ghế/khu, mã), mã đơn, tổng tiền. `OneLine` gộp mọi xuống dòng trong tiêu đề và các trường một dòng.
- **Bảng:** `email_message`.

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
- **Trách nhiệm:** testcontainers cho Postgres 16, Redis 7 và kho S3. `StartS3` chạy SeaweedFS 3.97 (image khoá digest, ghi đè bằng `S3_IMAGE`) với hai bucket; `StartMinio` đã bỏ (f325cd3).
