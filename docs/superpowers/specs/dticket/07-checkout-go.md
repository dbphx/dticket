# 07 — Luồng bán vé trên backend Go: chống bán vượt, thanh toán, idempotency

Ngày: 2026-11-20. Trạng thái: **đã triển khai (GO-API-20…31)**, 2026-11-25 (mã task trong git là GO-API-20…31 vì 17–19 đã dùng cho backoffice; bảng §9 giữ đánh số thiết kế).

Khác với thiết kế khi triển khai:
- **Không mã giảm giá.** Mọi điểm gọi promotion là no-op (§9 dòng cuối). Vé: lúc viết spec này chưa phát vé; từ GO-API-60/61 và tách dịch vụ, vé do ticketing phát từ `order.paid` (GO-API-96…104). Đơn vẫn dừng ở `PAID`: `FULFILLED` không dùng (commerce không tiêu thụ `tickets.issued`, `orders/state.go`). Bất biến I5 vẫn bỏ qua (ghi 2026-12-06).
- **Kiểm thử tranh chấp 2 000 request** đồng thời trên một loại vé (integration test Go, Postgres thật) thay cho bài tải k6 ở môi trường dùng chung; script k6 `tools/loadtest/wr/checkout.js` (`pnpm load wr-checkout`; 100 VU, 1 000 vé GA, 8 bucket) có sẵn, kết quả chỉ ghi vào `docs/benchmarks/` khi đã chạy.
- **Sơ đồ ghế nhập bằng file JSON** (backoffice `PUT /v1/admin/venues/{id}/seatmap`, `geometry` = SVG path data) thay cho trình soạn sơ đồ; web vẽ SVG từ `GET /v1/shows/{id}/seats` (lưới theo khu/hàng khi thiếu toạ độ).
- **Object store ở dev là SeaweedFS** (`chrislusf/seaweedfs:3.97`, ghim digest; image MinIO chính thức không còn), hai bucket: `dticket-uploads-dev` (private, presigned PUT, CORS backoffice) và `dticket-media-dev` (ảnh đã xử lý, anonymous chỉ đọc object). **CDN ảnh ở dev là nginx** (`infra/cdn`) đặt trước bucket media, thay CloudFront. Production vẫn là S3 thật qua `S3_*`; không đường code nào phụ thuộc SeaweedFS.
- **Web checkout (GO-API-31):** chọn số lượng GA hoặc ghế trên sơ đồ → `POST /v1/me/orders` (Idempotency-Key theo ý định, sessionStorage, chỉ dùng lại khi thử lại sau lỗi mạng/5xx/`IDEMPOTENCY_IN_PROGRESS`), `X-Device-Hash` (id ngẫu nhiên trong localStorage), Turnstile managed (action `checkout`) khi bản build có `VITE_TURNSTILE_SITE_KEY`; chỉ chuyển tới `payUrl` cùng origin hoặc https trên host trong `VITE_PAYMENT_HOSTS` (mặc định sandbox.vnpayment.vn, pay.vnpay.vn, test-payment.momo.vn, payment.momo.vn; URL khác → báo lỗi, không tạo attempt mới); phương thức thanh toán lấy từ `VITE_PAYMENT_METHODS` lúc build (chưa có `GET /me/orders/{id}/payment-methods` của 02 §9.1); trang `/payment-result?orderId=` poll 2 s, tối đa 2 phút. Bất biến tồn kho I1–I4, I6 nằm ở một file `backend/internal/inventory/invariants.sql` (go:embed; e2e và bộ phân tích k6 đọc chính file đó qua `tools/invariants/invariants.mjs`). `OrderView` có thêm `refunds:[{kind,status}]`.

Spec này **không thay** `01-catalog-inventory.md` §3 (giữ chỗ) và `02-orders-payments.md` §1–§4 (đơn, thanh toán). Nó chốt cách hiện thực các spec đó trên backend Go (`backend/`), nơi `orders` hiện chỉ là stub (`internal/orders`, `POST /v1/me/orders` trả 201 ngay sau `AdmissionGuard`). Chỗ nào spec 01/02 giả định NestJS/BullMQ, spec này nêu cách làm tương đương và lý do. Mọi SQL giữ chỗ lấy nguyên từ 01 §3.4–§3.5.

## 0. Quyết định

| # | Quyết định | Lý do |
|---|---|---|
| D1 | **Postgres là trọng tài duy nhất về tồn kho.** Redis không giữ số vé. | Một nguồn sự thật, khôi phục được, có CHECK constraint làm lưới chặn cuối. Redis chỉ điều tiết lưu lượng (phòng chờ, van 2). |
| D2 | Chống bán vượt bằng **3 lớp độc lập**: CHECK constraint, `UPDATE … WHERE còn chỗ`, unique index. Mỗi lớp một mình đã đủ ngăn bán vượt; phòng chờ chỉ giảm tranh chấp, **không** tham gia tính đúng. | Một lớp sai (bug ứng dụng) vẫn bị lớp dưới chặn bằng lỗi, không bằng vé thừa. |
| D3 | `READ COMMITTED` + khoá dòng theo **thứ tự cố định toàn hệ thống** (02 §0.3, 01 §3.3). Không SERIALIZABLE. | Không retry 40001 hàng loạt khi flash sale; EvalPlanQual đủ đúng cho `UPDATE` có điều kiện. |
| D4 | Hàng đợi việc nền là **bảng `job` trong Postgres** (`FOR UPDATE SKIP LOCKED`), không BullMQ. | Enqueue **cùng transaction** với nghiệp vụ: không còn khe "commit xong nhưng chưa enqueue" (01 §3.6 phải bù bằng sweeper). Không thêm hạ tầng. |
| D5 | **ID tất định** từ khoá idempotency: `orderId = UUIDv5(ns_order, customerId ‖ Idempotency-Key)`, `attemptId = UUIDv5(ns_attempt, orderId ‖ key)`. | Request chạy lại sau crash tìm thấy đúng bản ghi đã commit, không cần bảng idempotency trả lời (§4.2). |
| D6 | **IPN / query server-to-server là nguồn sự thật** về tiền. Mọi đường đổi trạng thái thanh toán đi qua **một hàm** `payments.Apply` (02 §4.1). | Exactly-once nằm ở một chỗ. |
| D7 | Không bao giờ "trừ tiền mà không có vé": thanh toán muộn → `reacquire` hoặc **hoàn tiền tự động** (02 §4.4). | Anti-goal của sản phẩm. |
| D8 | Một đơn = một suất = một hold; ≤ 1 hold `ACTIVE` / (khách, suất). | 02 §0.5, 01 §3.1. Đơn giản hoá khoá và idempotency tự nhiên. |

## 1. Bất biến chống bán vượt

Mọi bất biến dưới phải đúng **sau mọi commit**. Lớp nào giữ bất biến nào:

| Bất biến | Lớp 1: schema (không thể vi phạm) | Lớp 2: câu lệnh có điều kiện | Lớp 3: đối soát |
|---|---|---|---|
| GA: `held + sold ≤ capacity` | `ticket_type_no_oversell`, `ticket_type_bucket_no_oversell` (CHECK) | `UPDATE … WHERE held_count+sold_count+$q <= capacity` (01 §3.4 bước 3) | 01 §8.3 I1 mỗi giờ |
| Ghế: một ghế ≤ một chủ | `show_seat.status` + CHECK `held ⇔ hold_id`, `sold ⇔ order_id` (01 §2.3) | CTE `… status='available' ORDER BY id FOR UPDATE SKIP LOCKED` (01 §3.4 bước 4a), đủ số dòng mới nhận | I4, I5 |
| Vé: ≤ 1 vé hiệu lực / ghế, / order_item | partial unique index của `tickets` (03) | — | I5 |
| ≤ 1 hold ACTIVE / (khách, suất) | `hold_one_active_per_customer_show` (partial unique) | — | — |
| Hạn mức vé / khách / suất | `customer_show_quota` CHECK `≥ 0` | `UPDATE … WHERE held+sold+$n <= $limit` (01 §3.4 bước 1) | I6 |
| Đơn ↔ hold 1─1 | `hold.order_id UNIQUE`, `orders.hold_id UNIQUE` | — | — |
| Đơn `PAID` ⇒ chỗ đã `sold` | — | `convertHoldToSold` / `reacquire` **cùng tx** với `transition → PAID` | I3 |
| Không hold / không `PAID` cho suất đã huỷ, sự kiện đã huỷ, loại vé tạm dừng | — | `catalog.LockForSale` (event, show `FOR SHARE`) + kiểm trạng thái **trong** tx giữ chỗ và trong `Apply` (§5.1); admin huỷ/tạm dừng khoá cùng dòng `FOR UPDATE` | consumer `catalog.*.cancelled` quét cả đơn tạo sau mốc huỷ (§5.1) |
| Sức chứa admin đổi không bao giờ < đã giữ + đã bán | CHECK `ticket_type_no_oversell`, `ticket_type_bucket_no_oversell` | khoá rồi kiểm (§5.2), kể cả từng bucket | I1 |
| Một lần thanh toán thành công ⇒ một lần chuyển `PAID` | `payment_attempt UNIQUE (provider, provider_ref)` | `transition` có `WHERE status = ANY($from)` | đối soát cổng (02 §4.5) |

Hệ quả: một bug ở lớp 2 (quên điều kiện) làm câu lệnh **lỗi 23514** thay vì bán vượt; ứng dụng map 23514 trên đường nóng thành `409 SOLD_OUT` và log ERROR + metric `inventory_check_violation_total` (đáng lẽ không bao giờ > 0).

Các thứ **không** dùng để chống bán vượt: số đếm Redis, cache tồn kho cho trang sự kiện (chỉ hiển thị, 01 §2.5), phòng chờ (06), van 2 (`hold_budget`, `bucket2`). Van 2 giới hạn **tốc độ tạo hold** để dòng `ticket_type` nóng không quá tải (01 §3.8); nó không biết còn bao nhiêu vé.

## 2. Thành phần Go

```
cmd/api
 ├─ internal/api                BuyerAuth (+ block marker, round 4), router
 ├─ internal/guard              AdmissionGuard, van 2 (đã có)
 ├─ internal/idempotency   NEW  middleware Idempotency-Key + bảng idempotency_key (02 §1.11)
 ├─ internal/inventory     NEW  CreateHold / ConvertHoldToSold / ReleaseHold / Reacquire / ReleaseSold (01 §3.2), nhận pgx.Tx
 ├─ internal/orders        NEW  (thay stub) pricing, OrderStateMachine, handler POST/GET /v1/me/orders, OnHoldExpiring
 ├─ internal/payments      NEW  Provider (VNPay, MoMo, Mock), Apply, IPN/return handler, query worker, refund worker
 ├─ internal/jobs          NEW  bảng job, Enqueue(tx,…), worker pool, leader-free (SKIP LOCKED)
 └─ internal/outbox        NEW  ghi outbox trong tx (bảng `outbox` đã có, 00001); relay cho consumer ngoài tiến trình
cmd/queue (đã có)              controller đọc outbox `order.paid` để nhả slot checkout (06 §7.6, đã chạy)
```

Quy tắc phụ thuộc: `orders` mở transaction và gọi `inventory`, `promotions`, `jobs`, `outbox` với **cùng `pgx.Tx`**. `inventory` không tự `BEGIN` cho đường đơn hàng và không gọi ngược `orders`/`payments` (trừ hook hết hạn, §6). `payments.Apply` gọi `inventory` và `orders` trong tx của nó, đúng thứ tự khoá.

Pool PG: đường nóng (`POST /v1/me/orders`, IPN) dùng pool riêng của api, `lock_timeout = 2s`, `statement_timeout = 5s` đặt bằng `SET LOCAL` đầu tx (01 §3.3). Worker dùng pool riêng (không tranh kết nối với request). Kích thước mặc định mỗi task api: `PG_MAX_CONNS` = 10 (request), `WORKER_PG_MAX_CONNS` = 8 (≥ batch của hàng đợi bận nhất: `hold.expire`, `payment.query` chạy tối đa 8 handler, mỗi handler giữ ≤ 1 kết nối), `RISK_PG_MAX_CONNS` = 2 → 20 kết nối/task; `max_connections` (hoặc pool PgBouncer của user app) ≥ số task api × 20 + kết nối của queue-http/controller + dự phòng (`.env.example`).

## 3. Luồng chính

### 3.1 Tạo đơn (giữ chỗ)

```
Buyer ──POST /v1/me/orders  Authorization, X-Admission-Token, Idempotency-Key, X-Device-Hash, {showId, items|seats, promoCode?, turnstileToken}
  BuyerAuth            401 / 403 ACCOUNT_BLOCKED (marker, ≤ 1 s)
  rate limit           429 RATE_LIMITED + Retry-After (10/phút/khách, §8.1)
  Turnstile            403 BOT_CHECK_FAILED / 503 BOT_CHECK_UNAVAILABLE (§8.1; sau idempotency lookup)
  risk score           403 BOT_CHECK_FAILED {reason: risk} (§8.1; một lần đọc theo index)
  AdmissionGuard       403 ADMISSION_* / 429 HOLD_BUDGET_EXCEEDED / 503 INVENTORY_BUSY (van 2)
  phone_verified       403 PHONE_NOT_VERIFIED (02 §3.1, D11)
  idempotency.Begin    (§4.1) → replay | 409 IN_PROGRESS | 422 KEY_REUSED | tiếp tục
  ── ngoài tx (chỉ đọc) ──
  orderId = UUIDv5(customerId ‖ key)                                    (D5)
  validate ticket types/cửa sổ bán/min-max (01 §3.4 "Trước SQL"; chỉ để lỗi sớm, KHÔNG phải điều kiện đúng)
  [promo] promotions.Validate (chỉ đọc)
  draft = PriceOrder(...)                                               (hàm thuần, 02 §2)
  ── BEGIN; SET LOCAL lock_timeout='2s', statement_timeout='5s' ──
  catalog.LockForSale(tx, showId)        event FOR SHARE → show FOR SHARE; event ∉ {ON_SALE, SOLD_OUT} hoặc show ≠ SCHEDULED → 409 SALES_CLOSED (§5.1)
  inventory.CreateHold(tx, {orderId, showId, customerId, items, seats}) (01 §3.4: quota → hold → ticket_type/bucket ↑id → show_seat ↑id;
                                          UPDATE ticket_type … AND status = 'ACTIVE' AND now() trong cửa sổ bán: kiểm loại vé dưới khoá dòng)
  INSERT orders(PENDING_PAYMENT, hold_id, amounts) + order_item + status_history
  [promo] promotions.Reserve(tx)                                        (khoá promotion cuối cùng)
  jobs.Enqueue(tx, "hold.expire", dedupe="hold:"+holdId, run_at=expires_at+2s)   (D4)
  outbox(tx, "order.created")
  idempotency.Complete(tx, 201, body)                                   (cùng tx, §4.1)
  COMMIT
←─ 201 {order, pricing, expiresAt}
```

Lỗi trong tx → `ROLLBACK` toàn bộ: không còn hold, không còn đơn, không còn job; khoá idempotency được lưu kết quả 4xx (bước Complete chạy trong tx **mới**, §4.1) hoặc thả ra cho 5xx.

Mã lỗi giữ nguyên 01 §5.4 / 02 §9.4: `SOLD_OUT`, `INSUFFICIENT_QUANTITY`, `SEAT_UNAVAILABLE {unavailableSeatIds}`, `QUANTITY_LIMIT_EXCEEDED`, `ACTIVE_ORDER_EXISTS {orderId}`, `SALES_CLOSED`, `PROMO_*`, `INVENTORY_BUSY` (503, `Retry-After: 1`). Chống bot (§8.1): `BOT_CHECK_FAILED` (403, `details.reason` = `turnstile` | `risk`), `BOT_CHECK_UNAVAILABLE` (503, `Retry-After: 2`), `RATE_LIMITED` (429, `Retry-After`).

`ACTIVE_ORDER_EXISTS` là đường tự phục hồi của client: khách mở hai tab, hay mất phản hồi mà không giữ khoá idempotency, nhận lại `orderId` của đơn đang chờ và tiếp tục thanh toán đơn đó thay vì tạo đơn mới.

Kiểm SĐT hai bước (GO-API-26): ngay sau BuyerAuth, claim `phone_verified` của access token (không đọc DB) phải `true`, nếu không `403 PHONE_NOT_VERIFIED` **trước** guard (khách chưa xác minh không tốn hold budget); sau guard, `customer.phone_verified_at IS NOT NULL` mới là kiểm có thẩm quyền. Thứ tự hiện thực: BuyerAuth → rate limit (§8.1) → claim `phone_verified` → idempotency lookup (hash bỏ qua `turnstileToken`) → Turnstile (§8.1) → điểm rủi ro (§8.1) → guard → `phone_verified_at` (DB) → idempotency Begin → handler.

Van 2 và giữ chỗ: mỗi lần gọi qua guard tốn 1 `holdsUsed` (≤ 6, 06 §7.9). Request **replay** idempotency (§4.1 bước 2) vẫn đi qua guard nhưng **không** tốn thêm budget: guard chạy sau `idempotency.Lookup` chỉ-đọc cho route này (thứ tự middleware: BuyerAuth → idempotency lookup → guard → handler). Lý do: retry do mạng không được làm khách hết lượt giữ chỗ.

### 3.2 Chọn phương thức và tạo lượt thanh toán

```
POST /v1/me/orders/{id}/payments {method}   Idempotency-Key
  idempotency.Begin
  attemptId = UUIDv5(orderId ‖ key); provider_ref = base32(attemptId)[:20]   (ổn định qua retry)
  BEGIN
    SELECT orders FOR UPDATE
    status ≠ PENDING_PAYMENT → 409 ORDER_NOT_PENDING
    attempt của chính key này đã FAILED (vd. CREATE_ERROR) → 409 PAYMENT_ATTEMPT_FAILED (khách chọn lại = key mới)
    now() ≥ hold.expires_at − 30s → 409 HOLD_ABOUT_TO_EXPIRE
    đã có attempt PENDING cùng method, chưa hết hạn ở cổng → trả lại payUrl của nó (không tạo mới)
    PriceOrder(method) → UPDATE orders SET payment_fee, total, pricing_locked=true
    INSERT payment_attempt(id=attemptId, CREATED, provider_ref, amount, expires_at=hold.expires_at)
      ON CONFLICT (id) DO NOTHING                                   (retry sau crash: dòng đã có)
    jobs.Enqueue(tx, "payment.query", dedupe=attemptId+":1", run_at=+2m)  (+5m, +15m, +60m nối tiếp)
  COMMIT
  payUrl = provider.CreatePayment(attempt)        NGOÀI tx; VNPay chỉ ký URL; MoMo gọi API, requestId = attemptId
     lỗi → attempt FAILED(CREATE_ERROR), 502 PAYMENT_PROVIDER_UNAVAILABLE (khách chọn lại)
  UPDATE payment_attempt SET status=PENDING, pay_url WHERE id=attemptId AND status='CREATED'
  idempotency.Complete
← 200 {attemptId, payUrl, amount, expiresAt}
```

Hạn trang cổng (`vnp_ExpireDate`, MoMo `expireTime`) = `hold.expires_at` để thanh toán muộn hiếm (02 §3.1). Gọi cổng ngoài transaction: không giữ khoá `orders` trong lúc chờ mạng.

Với MoMo (API tạo giao dịch có `requestId`/`orderId` phía cổng), dùng `orderId_cổng = provider_ref` và `requestId = attemptId`: cổng tự từ chối tạo trùng khi ta retry sau crash, ta đọc lại giao dịch bằng query.

### 3.3 Kết quả thanh toán

IPN, return URL, query worker và đối soát đều gọi `payments.Apply(ctx, VerifiedResult)` (02 §4.1, nguyên văn logic). Trong Go:

```go
func (s *Service) Apply(ctx context.Context, r VerifiedResult) (Outcome, error) {
    orderID, err := s.repo.OrderOfAttempt(ctx, r.Provider, r.ProviderRef) // không khoá
    if errors.Is(err, pgx.ErrNoRows) { return NotFound, nil }
    return txRetry(ctx, s.pool, func(tx pgx.Tx) (Outcome, error) {
        sale := catalog.LockForSale(tx, o.ShowID) // 0. event, show FOR SHARE (§5.1): đọc trạng thái dưới khoá
        o := lockOrder(tx, orderID)       // 1. orders FOR UPDATE
        a := lockAttempt(tx, r)           // 2. payment_attempt FOR UPDATE
        switch {
        case a.Status == Succeeded:            return Duplicate, nil
        case r.Outcome == Pending:             touchQueried(tx, a); return Duplicate, nil
        case r.Outcome == Failed:              return s.failed(tx, o, a, r)
        case r.Amount != a.Amount:             return s.amountMismatch(tx, o, a, r)
        }
        markSucceeded(tx, a, r)
        switch o.Status {
        case PendingPayment:
            if sale.Closed() {             // suất/sự kiện huỷ sau khi giữ chỗ: không bao giờ PAID
                s.inv.ReleaseHold(tx, o.HoldID, "SHOW_CANCELLED"); s.orders.Transition(tx, o, Cancelled, "SALE_CANCELLED")
                return s.autoRefund(tx, o, a, SaleCancelled)
            }
            if !s.inv.ConvertHoldToSold(tx, o.HoldID) { return s.late(tx, o, a) } // 3. inventory
            s.promo.Confirm(tx, o.ID)                                            // 4. promotion
            s.orders.Transition(tx, o, Paid, "PAYMENT_SUCCEEDED")
            outbox.Add(tx, "order.paid", {orderId, customerId, admissionJti})    // 06 §7.6 nhả slot checkout
            return Applied, nil
        case Expired:   return s.late(tx, o, a)             // reacquire hoặc hoàn tiền (02 §4.4)
        case Cancelled: return s.autoRefund(tx, o, a, LatePayment)
        default:        return s.autoRefund(tx, o, a, DuplicatePayment) // đơn đã PAID bằng attempt khác
        }
    })
}
```

`Apply` đọc `o.ShowID` không khoá để biết khoá dòng nào, rồi khoá theo thứ tự event → show → orders → attempt (§5). Loại vé `PAUSED` sau khi giữ chỗ **không** chặn thanh toán: hold đã giữ chỗ hợp lệ lúc tạo; tạm dừng chỉ chặn hold mới.

`txRetry` chỉ retry `40P01` (deadlock) và `55P03` (lock timeout) tối đa 2 lần; lỗi khác trả lên. IPN trả mã cổng theo bảng 02 §4.2 (VNPay `00/02/04/97/99`, MoMo `204/400/500`), xử lý trực tiếp trong request, mục tiêu < 2 s.

Sau `PAID`: outbox `order.paid` → (a) controller phòng chờ nhả slot checkout (đã có, `order_consumer.go`, đọc `payload->>'customerId'`); (b) `tickets` (03) phát vé, dedupe theo `order_item_id` (unique), outbox `tickets.issued` → ~~`orders` chuyển `PAID → FULFILLED` (`WHERE status='PAID'`)~~ **chưa làm** (2026-12-06): commerce không tiêu thụ `tickets.issued`, đơn ở `PAID`; `tickets.issued` chỉ dẫn tới mail vé (notification).

### 3.4 Huỷ, thất bại, hết hạn

- Khách huỷ (`POST /v1/me/orders/{id}/cancel`, idempotent theo trạng thái): `BEGIN; orders FOR UPDATE; status=PENDING_PAYMENT → ReleaseHold(CUSTOMER_CANCEL); promo release; CANCELLED; COMMIT`. Attempt `PENDING` còn sống ở cổng vẫn được query tiếp; nếu sau đó báo thành công → `Apply` đi nhánh `Cancelled` → hoàn tiền tự động.
- ≥ 5 attempt `FAILED` liên tiếp → `CANCELLED` trong `Apply` (02 §3.2).
- Hết hạn: §6.

## 4. Idempotency — bốn tầng

| Tầng | Bảo vệ | Cơ chế | Khi tầng trên mất |
|---|---|---|---|
| T1 API | retry của client (mạng, double-click, tab) | header `Idempotency-Key` + bảng `idempotency_key` (02 §1.11) | T2 |
| T2 Nghiệp vụ | hai request khác khoá cùng ý định | ID tất định (D5); `hold_one_active_per_customer_show`; `hold.order_id UNIQUE`; "trả lại attempt PENDING cùng method" | T3 |
| T3 Cổng thanh toán | IPN trùng, IPN + query đua nhau, retry gọi cổng | `UNIQUE(provider, provider_ref)`; khoá `orders`→`attempt`; `SUCCEEDED` là trạng thái cuối; `requestId` cổng = `attemptId` | đối soát |
| T4 Sự kiện / job | giao ít nhất một lần | `transition … WHERE status=ANY($from)` (0 dòng ⇒ no-op); consumer dedupe theo khoá tự nhiên; `job.dedupe_key UNIQUE` | đối soát |

### 4.1 T1: middleware `Idempotency-Key`

Áp cho: `POST /v1/me/orders`, `POST /v1/me/orders/{id}/payments`, `POST /v1/me/orders/{id}/cancel`, mọi POST admin có tác dụng tiền (refund). Thiếu header → `400 IDEMPOTENCY_KEY_REQUIRED`. Khoá: chuỗi ≤ 64 ký tự, `platform.PlainText` (không NUL, không ký tự điều khiển — bài học SEC-B1).

```
Begin(scope="customer:"+cid, key, route, hash=SHA-256(body chuẩn hoá JSON)):
  1. INSERT idempotency_key(scope,key,route,hash,IN_PROGRESS,locked_until=now()+30s,expires_at=now()+24h)
       ON CONFLICT (scope,key) DO NOTHING RETURNING
     → chèn được: tiếp tục xử lý
  2. conflict: SELECT …
       route/hash khác             → 422 IDEMPOTENCY_KEY_REUSED
       COMPLETED                   → replay nguyên status + body (+ header Idempotent-Replayed: true)
       IN_PROGRESS, chưa hết khoá  → 409 IDEMPOTENCY_IN_PROGRESS, Retry-After: 1
       IN_PROGRESS, hết khoá       → UPDATE … SET locked_until=now()+30s WHERE locked_until < now() RETURNING
                                     (giành được: chạy lại; không: 409)
Complete(status, body):
  2xx: UPDATE … COMPLETED trong CÙNG tx nghiệp vụ (kết quả và bản ghi idempotency commit nguyên tử)
  4xx: UPDATE … COMPLETED trong tx riêng sau ROLLBACK của tx nghiệp vụ
  5xx / panic / timeout: DELETE dòng (client thử lại với cùng khoá, chạy lại từ đầu)
```

Vì sao 2xx phải cùng tx: nếu commit nghiệp vụ xong rồi mới ghi COMPLETED ở tx sau, crash giữa hai bước để lại `IN_PROGRESS` → hết 30 s client chạy lại → T2 cứu (§4.2), nhưng cùng tx thì không cần dựa vào T2.

### 4.2 T2: chạy lại sau crash

Crash ở mọi điểm của §3.1, client retry cùng `Idempotency-Key`:

| Crash ở đâu | Trạng thái DB | Lần chạy lại |
|---|---|---|
| trước COMMIT | rollback sạch, khoá IN_PROGRESS | chờ hết khoá 30 s (hoặc 409) rồi chạy lại từ đầu |
| sau COMMIT, trước khi gửi phản hồi | đơn + hold + `idempotency_key COMPLETED` | replay 201 từ bảng |
| bảng idempotency mất / hết hạn 24 h | đơn đã có | `orderId` tất định: `CreateHold` đụng `hold.order_id UNIQUE` hoặc `INSERT orders` đụng PK → bắt `23505` trên đúng ràng buộc đó, đọc đơn `orderId` (của chính khách) và trả **200** `{order}` thay vì 201 |
| khách dùng **khoá khác** cho cùng ý định | đơn A đang `PENDING_PAYMENT` | `hold_one_active_per_customer_show` → `409 ACTIVE_ORDER_EXISTS {orderId: A}` |

Cùng lối cho `payments`: `attemptId` tất định, `INSERT … ON CONFLICT (id) DO NOTHING`, rồi đọc lại attempt; nếu đã `PENDING` có `pay_url` → trả lại; nếu kẹt `CREATED` (crash giữa COMMIT và gọi cổng) → gọi cổng lại với cùng `requestId` (VNPay: ký lại URL cùng `vnp_TxnRef` = `provider_ref`; MoMo: cổng trả "trùng requestId" → query để lấy `payUrl`).

### 4.3 T3: kết quả thanh toán đúng một lần

- Khoá `orders FOR UPDATE` tuần tự hoá IPN, query, đối soát, hết hạn, huỷ **của cùng đơn** (thứ tự khoá §5).
- `payment_attempt.status = SUCCEEDED` không bao giờ bị ghi đè; mọi kết quả sau đó cho attempt đó là `Duplicate`.
- `order.paid` chỉ được ghi trong nhánh `Transition(PendingPayment|Expired → Paid)`, câu `UPDATE … WHERE status = ANY($from)` chỉ thành công một lần.
- Hai attempt cùng thành công (hai tab, hai phương thức): attempt thứ hai đi nhánh `DuplicatePayment` → hoàn tiền tự động.
- Hoàn tiền tự động cũng idempotent: `refund UNIQUE (payment_attempt_id, kind)` cho các kind hệ thống; worker gọi cổng với `requestId = refund.id`, trước khi gọi lại sau lỗi thì **query trạng thái hoàn** ở cổng.

### 4.4 T4: job và sự kiện

```sql
CREATE TABLE job (
  id           bigserial PRIMARY KEY,
  queue        text NOT NULL,                 -- 'hold.expire' | 'payment.query' | 'refund.execute' | 'outbox.relay' | …
  dedupe_key   text UNIQUE,                   -- 'hold:<id>', '<attemptId>:<n>', 'refund:<id>'
  payload      jsonb NOT NULL,
  run_at       timestamptz NOT NULL,
  attempts     int NOT NULL DEFAULT 0,
  max_attempts int NOT NULL DEFAULT 10,
  locked_until timestamptz,
  last_error   text,
  done_at      timestamptz
);
CREATE INDEX job_due ON job (queue, run_at) WHERE done_at IS NULL;
```

- Enqueue: `INSERT … ON CONFLICT (dedupe_key) DO NOTHING` **trong tx nghiệp vụ**.
- Worker (mọi instance api, không cần leader): `SELECT … WHERE queue=$q AND done_at IS NULL AND run_at <= now() AND (locked_until IS NULL OR locked_until < now()) ORDER BY run_at LIMIT $n FOR UPDATE SKIP LOCKED` → `UPDATE locked_until = now()+$lease, attempts=attempts+1` → commit → xử lý ngoài tx → `done_at` hoặc `run_at = now()+backoff(attempts)`.
- Mọi handler job idempotent theo trạng thái nghiệp vụ (hold không `ACTIVE` ⇒ xong; attempt không `CREATED/PENDING` ⇒ xong).
- Dọn: `DELETE FROM job WHERE done_at < now() - interval '7 days'` mỗi giờ.

Consumer outbox: `tickets` dedupe theo `order_item_id`; controller phòng chờ đã có cursor `waiting_room_outbox_cursor`. Consumer mới dùng cùng mẫu cursor (`created_at, id`) + cửa sổ chồng lấn, như `order_events.go`.

## 5. Khoá và tranh chấp

Thứ tự khoá toàn hệ thống (02 §0.3, 01 §3.3, bổ sung `event`, `show` ở đầu), **mọi** đường (tạo đơn, thanh toán, hết hạn, huỷ, hoàn, admin):

```
event → show → orders → payment_attempt → customer_show_quota → hold → ticket_type / ticket_type_bucket (↑ id, bucket_no) → show_seat (↑ id) → promotion → promo_code → promo_customer_usage → refund
```

| Đường | event | show | còn lại |
|---|---|---|---|
| Tạo đơn (giữ chỗ) | `FOR SHARE` | `FOR SHARE` | quota → hold → ticket_type/bucket → show_seat → promotion |
| `payments.Apply`, hết hạn, khách huỷ | `FOR SHARE` | `FOR SHARE` | orders → attempt → khối inventory → promotion |
| Admin huỷ sự kiện / huỷ suất / dời lịch | `FOR UPDATE` | `FOR UPDATE` | — |
| Admin tạm dừng / sửa loại vé, đổi sức chứa | `FOR UPDATE` | `FOR UPDATE` | ticket_type (`FOR UPDATE`) → ticket_type_bucket ↑ bucket_no (`FOR UPDATE`) |

Tạo đơn không có `orders` để khoá trước (dòng chưa tồn tại) nên sau `show` đi thẳng tới `customer_show_quota`. Hiện thực hoá: `catalog.LockForSale` (đã có, `internal/catalog/salelock.go`, có test tuần tự hoá với admin huỷ); `internal/catalogadmin` khoá event → show → ticket_type `FOR UPDATE`.

**Sau khi tách dịch vụ (plan 2026-11-30-services-split, GO-API-86…89; [ADR](../../../system/adr/2026-11-30-services-split.md)):** catalog và commerce là hai dịch vụ, hai schema. Hai dòng đầu của thứ tự khoá là **dòng projection của commerce**, không còn là bảng của catalog:

```
commerce.sale_event → commerce.sale_show → orders → payment_attempt → customer_show_quota → hold
                    → ticket_type / ticket_type_bucket (↑ id, bucket_no) → show_seat (↑ id) → refund
```

| Đường (trong commerce) | `sale_event`, `sale_show` | còn lại |
|---|---|---|
| Tạo đơn, `Apply`, hết hạn, khách huỷ, job `orders.cancel_show` | `FOR SHARE` (`catalog.SaleSource` "projection", `SALE_STATE_SOURCE=projection`) | như bảng trên |
| Lệnh `SaleStateService` (ngừng bán, mở lại, huỷ sự kiện, huỷ suất) | `FOR UPDATE`, `lock_timeout 5s` | xếp `orders.cancel_show` trong cùng tx |
| `SaleControlService/ApplyEventState` (snapshot của catalog: tên, giá, giờ, trạng thái loại vé) | `FOR UPDATE`, `lock_timeout` + `statement_timeout 5s` | ticket_type ↑ id |
| `InventoryAdminService` (sức chứa, xoá loại vé, tạo / gán ghế) | `FOR UPDATE`, 5 s → `503 ADMIN_BUSY_RETRY` | ticket_type → bucket ↑ / show_seat ↑ |

`catalog.event` / `catalog.show` không còn nằm trong tx nào của commerce. Lệnh bán chạy ở commerce **trước** tx của catalog (catalog giữ một advisory lock theo sự kiện, pool riêng, để hai lệnh của cùng sự kiện không chồng nhau); commerce không với tới → admin nhận 503 và không gì đổi. Vì vậy §5.1 vẫn đúng nguyên văn với `sale_event` / `sale_show` thay cho `event` / `show`: lệnh huỷ chờ mọi hold đang chạy, và mọi hold sau đó thấy trạng thái mới. Chỉ dữ liệu mô tả mới yếu đi: catalog commit trước rồi đẩy snapshot (6 s), Kafka `commerce.catalog-projection` áp lại sau; giữa hai lúc đó hold dùng giá trị cũ (`details.propagation = "pending"` khi đẩy lỗi). Chi tiết: `docs/system/flows.md` §0, §16. Rollback `SALE_STATE_SOURCE=catalog` (đọc lại bảng catalog qua `backend/migrations/ops/grant-catalog-to-commerce.sql`) chỉ dùng được trên schema trước Task 12.

### 5.1 Huỷ / tạm dừng trong lúc đang bán (C1)

- `FOR SHARE` giữa các hold không tranh chấp nhau; admin huỷ (`FOR UPDATE`) chờ mọi tx giữ chỗ/thanh toán đang chạy commit, rồi đổi trạng thái. Mọi tx **sau** đó thấy trạng thái mới dưới khoá của chính nó ⇒ không hold mới, và `Apply` không chuyển `PAID` cho đơn của suất/sự kiện đã huỷ (nhánh `sale.Closed()` → nhả hold, `CANCELLED`, hoàn tiền tự động `SALE_CANCELLED`).
- Tạm dừng loại vé: `UPDATE ticket_type SET status='PAUSED'` khoá dòng loại vé; câu giữ chỗ GA (`… AND status='ACTIVE'`) và kiểm loại vé của ghế đánh giá lại trên phiên bản mới (EvalPlanQual) ⇒ không hold mới sau commit tạm dừng.
- (Từ GO-API-87 consumer này là job `orders.cancel_show`, do lệnh huỷ của commerce xếp trong cùng tx; quyết định theo `commerce.sale_*` lúc chạy, sự kiện huỷ → mọi đơn theo `orders.event_id`.) Consumer `catalog.show.cancelled` / `catalog.event.cancelled` (02 hoàn tiền, 03 VOID vé) chọn **mọi** đơn của suất ở `PENDING_PAYMENT`/`PAID`/`FULFILLED` tại lúc chạy (không chỉ đơn tạo trước mốc huỷ) và chạy lại được: không có cửa sổ "đơn tạo sau khi consumer đã chạy" vì không đơn nào tạo được sau commit huỷ.

### 5.2 Đổi sức chứa khi bật bucket (C2)

Khi `inventory_buckets > 1`, counter nằm ở `ticket_type_bucket` (01 §3.8), `ticket_type.held_count/sold_count` giữ 0 nên CHECK của `ticket_type` không bảo vệ gì. Đổi sức chứa (admin) là một tx:

```
BEGIN
  event FOR UPDATE → show FOR UPDATE → ticket_type FOR UPDATE            (§5, admin)
  SELECT … FROM ticket_type_bucket WHERE ticket_type_id=$tt ORDER BY bucket_no FOR UPDATE   -- MỌI bucket, ↑ bucket_no
  committed_i = held_i + sold_i;  C = Σ committed_i
  newCapacity < C → 409 CAPACITY_BELOW_COMMITTED {committed: C}
  phân lại: capacity_i := committed_i + phần dư (newCapacity − C) chia đều (số dư lẻ cho bucket nhỏ nhất)
            ⇒ capacity_i ≥ committed_i cho mọi i, Σ capacity_i = newCapacity
  UPDATE từng bucket; UPDATE ticket_type SET capacity = newCapacity
COMMIT
```

Không bucket nào xuống dưới `held_i + sold_i` (CHECK `ticket_type_bucket_no_oversell` là lưới cuối), tổng luôn bằng `capacity`. Giữ chỗ chỉ khoá một bucket (`SKIP LOCKED`) nên chờ tx đổi sức chứa ngắn rồi đọc bucket mới. Đã hiện thực (GO-API-24, `catalogadmin/capacity.go`, PATCH `/v1/admin/ticket-types/{id}`): với `inventory_buckets > 1` mọi bucket bị khoá `FOR UPDATE` ↑ `bucket_no` rồi phân lại như trên; dưới `Σ committed_i` → `409 CAPACITY_BELOW_COMMITTED {committed}`. `inventoryBuckets` (1..64, chỉ loại GA) chỉ đổi được khi `held + sold = 0` trên `ticket_type` và mọi bucket (01 §3.8), nếu không `409 BUCKETS_CHANGE_NEEDS_EMPTY {committed}`; khi đổi, các dòng bucket cũ bị xoá và tạo `n` dòng mới chia đều `capacity` (số dư cho `bucket_no` nhỏ nhất), `n = 1` thì không có dòng bucket. Số `held`/`sold` hiển thị (admin, trang công khai) và điều kiện xoá loại vé là `ticket_type.*_count + Σ bucket.*_count`. Ghế dùng `SKIP LOCKED` (thất bại nhanh thay vì xếp hàng). GA nóng dùng bucket (01 §3.8): bắt buộc khi tải dự kiến ≥ 60 UPDATE/s trên một loại vé.

Ngân sách tải: phòng chờ (06) đặt `rate` gọi số; van 2 (`holdRate`, mặc định 150 hold/s toàn cục) chặn trên số tx giữ chỗ. Quy tắc cấu hình cho một đợt mở bán: `holdRate ≤ Σ_ticket_type (60 × inventory_buckets)` trên các hạng nóng; dashboard so `inventory_lock_wait_ms` p95 < 20 ms.

## 6. Hết hạn giữ chỗ

Hai cơ chế, một processor (01 §3.6):

- **Job** `hold.expire` (dedupe `hold:<id>`) enqueue cùng tx tạo đơn, `run_at = expires_at + 2s`. Vì enqueue nguyên tử (D4), mất job chỉ còn do bug.
- **Sweeper** mỗi 30 s (bất kỳ instance nào; lease của tác vụ định kỳ trong bảng `periodic_lease` (`jobs.Runner.Every`), một instance chạy mỗi lượt): hold `ACTIVE` quá hạn > 5 s mà không có job chưa xong → chạy processor. Lưới an toàn, kỳ vọng 0 việc.

```
processor(holdId):
  hold không ACTIVE → xong;  expires_at > now() (DB) → dời run_at
  orders.OnHoldExpiring(holdId):
    (1) ngoài tx: attempt PENDING tạo < 20 phút → provider.Query (timeout 3 s) → Apply(QUERY)
        đơn thành PAID → SKIP_RELEASE
    (2) BEGIN; orders FOR UPDATE
        status ≠ PENDING_PAYMENT → COMMIT; SKIP_RELEASE
        attempt CREATED/PENDING đã hết hạn ở cổng → EXPIRED (attempt còn hạn giữ PENDING cho query;
        attempt EXPIRED chưa có kết quả cổng vẫn được chuỗi payment.query, return URL và đối soát hỏi tiếp)
        inventory.ReleaseHold(tx, holdId)   -- hold EXPIRED, trả counter/ghế/quota
        promotions.Release(tx); Transition → EXPIRED; outbox order.expired
        COMMIT; RELEASED
```

Nhả chỗ và đơn `EXPIRED` luôn cùng một transaction. Query cổng trước khi nhả (bước 1) biến phần lớn "IPN chậm" thành `PAID` đúng hạn thay vì thanh toán muộn.

## 7. Thanh toán muộn, sai số tiền, đối soát

Giữ nguyên 02 §4.2–§4.5, với các điểm hiện thực:

- **Muộn** (`EXPIRED` mà tiền về): `inventory.Reacquire` trong `SAVEPOINT`, all-or-nothing, vẫn kiểm `capacity` (không bán vượt kể cả khi đã nhận tiền). Thiếu chỗ → `refund(kind=LATE_PAYMENT, APPROVED)` + job `refund.execute` + email xin lỗi. Suất đã bắt đầu/huỷ → luôn hoàn.
- **Sai số tiền**: attempt `AMOUNT_MISMATCH`, đơn không đổi, `payment_incident` + refund chờ duyệt.
- **Đối soát** (tác vụ định kỳ `payments.reconcile`, lượt đầu trong [03:00, 09:00) Asia/Ho_Chi_Minh, lease `periodic_lease`): QUERY_SWEEP mọi attempt D-1/D-2 chưa có kết quả cổng — `CREATED`/`PENDING`, hoặc `EXPIRED` mà `result_source IS NULL` (tiền về sau khi hết giữ chỗ, mất IPN) → `Apply(RECONCILIATION)` (thành công trên attempt `EXPIRED` đi nhánh muộn); R2: attempt > 72 h vẫn `CREATED`/`PENDING`, hoặc `EXPIRED` chưa có kết quả cổng cuối cùng → cảnh báo P1, trừ khi câu trả lời gần nhất của cổng, nhận sau hạn của attempt, là mã pending nghĩa là chưa trả tiền (`payment_attempt.pending_code`, 00010; danh sách đặt cạnh ánh xạ kết quả của từng cổng: VNPay 91 không tìm thấy giao dịch / TransactionStatus 01 chưa hoàn tất, MoMo 1000 chờ người dùng / 42 không tìm thấy). Mã pending khác — VNPay 07 (đã trừ tiền, nghi vấn), MoMo 7000/7002 (đang xử lý), 9000 (đã cấp phép), mã lạ — vẫn bị báo sau 72 h (có thể tiền về mà không có vé); file quyết toán (admin tải lên) đối chiếu hai chiều; kèm **I1–I6 của 01 §8.3** và bất biến tiền:
  ```sql
  -- M1: đơn PAID+ có đúng một attempt SUCCEEDED là paid_attempt
  SELECT o.id FROM orders o WHERE o.status IN ('PAID','FULFILLED','PARTIALLY_REFUNDED','REFUNDED')
    AND NOT EXISTS (SELECT 1 FROM payment_attempt a WHERE a.id = o.paid_attempt_id AND a.status = 'SUCCEEDED');
  -- M2: attempt SUCCEEDED không phải paid_attempt ⇒ có refund hệ thống
  SELECT a.id FROM payment_attempt a JOIN orders o ON o.id = a.order_id
   WHERE a.status = 'SUCCEEDED' AND a.id IS DISTINCT FROM o.paid_attempt_id
     AND NOT EXISTS (SELECT 1 FROM refund r WHERE r.payment_attempt_id = a.id);
  -- M3: không có tiền về mà không có vé: đơn EXPIRED/CANCELLED có attempt SUCCEEDED ⇒ đã PAID lại hoặc có refund
  ```
  Mọi truy vấn 0 dòng; khác 0 → cảnh báo P1.

## 8. Bảng sự cố (phải có test)

| Sự cố | Kết quả mong đợi |
|---|---|
| 10 000 request đồng thời cho 100 vé GA (bucket 1 và 8) | đúng 100 hold; còn lại `SOLD_OUT`/`INVENTORY_BUSY`; I1 = 0 |
| 2 khách chọn tập ghế chồng nhau | đúng một người được mỗi ghế; người kia `SEAT_UNAVAILABLE` ngay (SKIP LOCKED), không deadlock |
| Cùng `Idempotency-Key` gửi 50 lần song song | 1 đơn; 1 lần 201, còn lại replay 201 hoặc 409 IN_PROGRESS |
| Crash (kill api) sau COMMIT, trước phản hồi; retry cùng khoá | replay 201, cùng `orderId` |
| Retry với khoá khác | `409 ACTIVE_ORDER_EXISTS {orderId}` |
| IPN gửi 5 lần + query worker cùng lúc | đúng 1 `order.paid`, 1 lần `convertHoldToSold`, IPN trùng → `02` |
| IPN không bao giờ đến | query +2m chuyển `PAID`; nếu cổng cũng không trả → hold hết hạn sau query cuối (bước 1 §6) |
| Tiền về sau `EXPIRED`, còn chỗ | `PAID` qua `reacquire`; I1 vẫn 0 |
| Tiền về sau `EXPIRED`, hết chỗ | đơn ở `EXPIRED`, refund `LATE_PAYMENT` tự động, M3 = 0 |
| Hai tab trả hai attempt | 1 `PAID`, attempt kia hoàn tự động |
| IPN sai chữ ký / sai số tiền | không đổi trạng thái; `97` / `04`; incident |
| PG failover giữa tx giữ chỗ | rollback; client nhận 503 rồi retry cùng khoá → T1/T2 |
| Redis mất (FLUSHALL) khi đang bán | tồn kho đúng (D1); phòng chờ hồi phục theo 06 §9.1; guard fallback in-process |
| Khách bị chặn (block) giữa chừng | BuyerAuth chặn tạo đơn/thanh toán (≤ 1 s); IPN của attempt đã tạo **vẫn** được xử lý (tiền thật) → `PAID` hoặc hoàn theo chính sách vận hành |
| Hold job mất (bug) | sweeper nhả trong ≤ 35 s sau hạn |
| Admin huỷ suất trong khi một tx giữ chỗ đang chạy (C1) | huỷ chờ tx giữ chỗ commit; hold commit trước → đơn của suất huỷ được consumer huỷ/hoàn; hold đến sau → `409 SALES_CLOSED` |
| IPN thành công cho đơn `PENDING_PAYMENT` của suất đã huỷ (C1) | `Apply` thấy `sale.Closed()` dưới khoá: không `PAID`, nhả hold, đơn `CANCELLED`, hoàn tiền tự động; M3 = 0 |
| Admin tạm dừng loại vé giữa hai lần giữ chỗ | hold sau commit tạm dừng nhận `SALES_CLOSED`; hold đã có vẫn thanh toán được |
| Admin giảm sức chứa khi bật bucket (C2) | mọi bucket bị khoá, `capacity_i ≥ held_i + sold_i`, `Σ capacity_i = capacity`; giảm dưới tổng đã giữ + bán → `409 CAPACITY_BELOW_COMMITTED`; I1 = 0 |
| Kafka chết giữa lúc mua (tách dịch vụ, CH-19) | đơn 201 và `PAID` bình thường; `order.paid` nằm trong `commerce.outbox`; khi Kafka sống lại: mỗi đơn đúng một bộ vé, admission được nhả; I1 = 0 |
| Leader relay outbox bị giết giữa lô (CH-20) | replica khác lấy lease; lô được gửi lại, consumer chống trùng: mỗi đơn đúng một bộ vé |
| Commerce không với tới từ catalog khi admin ngừng bán / huỷ | admin nhận 503, catalog và commerce không đổi; lặp lại lệnh là no-op |

Kiểm thử bắt buộc trong CI (`make test-int`): bảng trên + property test `PriceOrder` (02 §11.2) + test bất biến I1–I6, M1–M3 sau mỗi kịch bản đồng thời. Chaos e2e: thêm `CH-16` (kill api giữa tạo đơn), `CH-17` (IPN storm), `CH-18` (PG failover lúc mở bán) vào `e2e/chaos`.

### 8.1 Chống bot ở checkout (GO-API-30)

**Mối đe doạ.** Script dán vào DevTools của một trình duyệt **thật, đã đăng nhập** (mẫu người dùng gửi, viết cho TicketBox): đọc thông tin sự kiện, gọi thẳng API đặt vé cho **mọi** loại vé đang bán với cùng một số lượng, dùng lại token captcha và cookie của trang, tự điền thông tin liên hệ, bỏ qua UI, chạy tuần tự và người chạy bấm lại bằng tay; sau đó hỏi trạng thái thanh toán mỗi 2 s không giới hạn. Phần lớn đã bị chặn trước checkout: đăng nhập + SĐT đã xác minh (một SĐT ↔ một tài khoản), phòng chờ với Turnstile khi join, admission JWT gắn `cid`, van 2 (`holdBudget`/`holdRate`), `customer_show_quota`, một hold hiệu lực mỗi suất, WAF Bot Control (05 §6.5, 06 §8). Chỗ hở là chính bước checkout: script vào phòng chờ hợp lệ vẫn giữ chỗ nhanh hơn người và không gì chấm điểm việc đó. Mục tiêu: **xoá lợi thế tốc độ và giới hạn lượng một người lấy được**, không nhằm làm script bất khả thi (trình duyệt là của kẻ tấn công).

**Các lớp** (thứ tự §3.1):

| Lớp | Cách làm | Trả lời |
|---|---|---|
| Rate limit theo khách | Redis token bucket (`internal/ratelimit`, đồng hồ `TIME` của Redis): `POST /v1/me/orders` 10/phút, `POST /v1/me/orders/{id}/payments` 10/phút, `GET /v1/me/orders/{id}` 2/s (poll 2 s vẫn ổn, poll không giới hạn thì không) | `429 RATE_LIMITED` + `Retry-After` (giây, ≥ 1) |
| Turnstile khi tạo đơn | body `turnstileToken`, action `checkout`, một lần dùng, kèm IP; đặt **sau** idempotency lookup (replay không cần token mới; hash yêu cầu bỏ qua `turnstileToken` nên retry mang token mới vẫn là cùng yêu cầu) và **trước** guard (trượt thì không tốn hold budget). Siteverify ≤ 2 s | `403 BOT_CHECK_FAILED {reason: turnstile}`; siteverify lỗi mạng/timeout/5xx: `enforce` → `503 BOT_CHECK_UNAVAILABLE` + `Retry-After: 2`, `log` → cho qua |
| Điểm rủi ro | điểm (khách, suất) = tổng cờ `OPEN` trong 24 h; ≥ `RISK_BLOCK_SCORE` (80) → không giữ chỗ mới cho suất đó tới khi nhân viên bỏ qua cờ. Một lần đọc index `risk_flag (customer_id, show_id, status, created_at)` trước guard; đọc lỗi → cho qua (điểm là gợi ý, không phải khoá) | `403 BOT_CHECK_FAILED {reason: risk}` |
| Luật gắn cờ | chạy **sau commit**, bất đồng bộ (context tách khỏi request, timeout 5 s) trên **pool riêng** `RISK_PG_MAX_CONNS` (mặc định 2) — không dùng pool worker nên không làm chậm `hold.expire` / `payment.query` lúc mở bán; số lượt chạy song song ≤ kích thước pool đó, vượt thì bỏ và đếm `risk.EvalDropped` (WARN). Không bao giờ chặn hay làm hỏng request của khách, không đụng tx nóng | ghi `risk_flag` |

Chế độ `CHECKOUT_TURNSTILE`: `enforce` (mặc định ngoài dev), `log` (xác minh, trượt thì ghi cờ rồi cho qua — kill switch `checkout.turnstile.enforce` của 05 §2), `off` (chỉ `APP_ENV=development|test`, mặc định ở đó; cùng công tắc production với phòng chờ). Bộ xác minh là `TURNSTILE_MODE`/`TURNSTILE_SECRET` dùng chung với queue (mock chỉ ở dev, nhận token `pass`).

Rate limit **fail-open**: Redis không trả lời (≤ 200 ms) → cho qua, log WARN, đếm `ratelimit.FailOpen`; van 2 và tx tồn kho vẫn giới hạn những gì một request làm được. Turnstile **fail-closed chỉ khi siteverify trả lời "không"**; siteverify không trả lời được thì `enforce` trả 503 tạm thời (client thử lại), không coi là bot.

**Luật** (`internal/risk/rules.go`, hàm thuần; chỉ gắn cờ, **không bao giờ** tự huỷ đơn đã trả tiền — cùng triết lý 06 §8.2):

| Luật | Điều kiện | Điểm |
|---|---|---|
| `SUPERHUMAN_CHECKOUT` | đơn tạo < 1 500 ms sau thời điểm cấp admission (người cần tải trang và chọn vé). Queue ghi claim `iatMs` (Unix ms) bên cạnh `iat` (giây); guard ưu tiên `iatMs`, token cũ không có thì dùng `iat` (khi đó khoảng đo được ≥ khoảng thật: chỉ bắn khi chắc chắn nhanh) | 40 |
| `TYPE_SWEEP` | đơn lấy **mọi** loại vé GA đang bán của suất (≥ 2 loại), cùng số lượng | 20 |
| `IP_FANOUT_ORDER` | > 5 khách khác nhau tạo đơn cùng suất từ một IP trong 10 phút | 30 |
| `DEVICE_FANOUT_ORDER` | > 2 khách khác nhau cùng `X-Device-Hash` đặt cùng suất trong 24 h | 50 |
| `PAYMENT_FANOUT` | > 3 khách trả cùng suất bằng cùng dấu vân tay người trả do cổng trả về (mã ngân hàng / loại thẻ / **số thẻ che** — chỉ tính dấu vân tay chỉ ra một người trả: `NCB/ATM` hay `momo/qr` thì hàng nghìn người thật dùng chung, không bao giờ tính). Chạy sau khi `Apply` chuyển đơn sang `PAID`. Số thẻ luôn được che ở server trước khi lưu hay ghi log (`payments.MaskCard`: giữ tối đa 6 số đầu và 4 số cuối, còn lại `x`; < 12 ký tự hoặc ký tự lạ thì bỏ hẳn) — không bao giờ lưu PAN đầy đủ, kể cả trong `payment_callback_log` và mọi `Raw` của IPN / return / query / refund | 50 |
| `TURNSTILE_LOWSCORE` | Turnstile ở checkout thiếu hoặc không hợp lệ (cả `log` lẫn `enforce`) | 20 |

Mỗi luật ghi tối đa một cờ `OPEN` cho mỗi (khách, suất) trong 24 h (lặp lại không cộng dồn điểm); kiểm và ghi trong một tx dưới `pg_advisory_xact_lock(hashtext(khách|suất|luật))` nên hai lượt chạy đồng thời không ghi trùng. Luật fan-out (`IP_FANOUT_ORDER`, `DEVICE_FANOUT_ORDER`, `PAYMENT_FANOUT`) khi bắn thì gắn cờ **mọi** khách trong nhóm (mỗi người kèm đơn của chính họ), không chỉ người vượt ngưỡng. Giới hạn ghi: mỗi lượt đánh giá chỉ chọn (trong cùng câu truy vấn) những thành viên **chưa** có cờ `OPEN` của luật đó cho suất, mới nhất trước, tối đa 50 (`risk.FanoutWriteCap`); lượt sau của nhóm ghi tiếp phần còn lại, nhóm đã gắn cờ hết thì không ghi gì — một lượt không bao giờ vượt 50 tx trên pool rủi ro. `risk_checkout_event` cũ hơn 24 h bị xoá mỗi giờ (job `risk.cleanup`). Script mẫu (nhanh + gom loại vé + token trượt) = 80 → bị chặn giữ chỗ; một người thật bấm nhanh (40) hoặc mua mọi loại vé (20) thì không. Bảng: `risk_flag(id, customer_id, show_id, order_id, rule, score, details jsonb, status OPEN|DISMISSED|ACTIONED, created_at, resolved_at, resolved_by)`, `risk_checkout_event` (IP / thiết bị mỗi đơn để đếm fan-out), migration `00008_risk.sql`.

**Backoffice** (listener loopback, 812f46d): `GET /v1/admin/risk-flags?showId=&status=` (mới nhất trước, ≤ 500, kèm điểm hiện tại của (khách, suất) và cờ `blocked`), `POST /v1/admin/risk-flags/{id}/dismiss` (`OPEN → DISMISSED`, audit `RISK_FLAG_DISMISS`) và `POST …/{id}/action` (chặn khách bằng luồng block của admin: `customer.status = locked`, thu hồi session identity, audit `CUSTOMER_BLOCK`, marker `id:blocked:{cid}`; cờ `ACTIONED`, audit `RISK_FLAG_ACTION`). Hành động này **không** thu hồi admission đang sống trong phiên phòng chờ (bước đó thuộc process queue): không cần, vì marker chặn đã khiến api (BuyerAuth, mọi route đơn hàng) và join từ chối khách ngay, admission còn hạn cũng không dùng được. Cờ đã xử lý → `409 RISK_FLAG_NOT_OPEN`. Đơn đã trả tiền để nhân viên xem xét (05 §6.5). UI: `apps/admin` `#/risk`.

**Ghi chú triển khai:**

- `IP_FANOUT_ORDER` (và IP gửi cho siteverify) dựa vào IP khách đúng: api phải đứng sau edge với `TRUST_PROXY_HOPS` / `TRUST_PROXY_CIDRS` khớp số proxy thật; sai cấu hình thì mọi khách mang IP của nginx/ALB và luật bắn nhầm hàng loạt (hoặc ngược lại, kẻ tấn công tự đặt `X-Forwarded-For`).
- **Release note:** từ GO-API-31 web checkout gửi `turnstileToken` (widget managed, action `checkout`, token mới cho mỗi lần đặt, reset widget khi `BOT_CHECK_FAILED`), nên production **có thể chạy `CHECKOUT_TURNSTILE=enforce`** — với điều kiện bản web được build với `VITE_TURNSTILE_SITE_KEY` (site key cùng cặp với `TURNSTILE_SECRET`). Bản web build không có site key thì không gửi token: khi đó production vẫn phải chạy `log`. Edge người mua hiện không đặt CSP; nếu sau này đặt, trang `/checkout/*` phải cho `script-src`/`frame-src https://challenges.cloudflare.com`.
- Pool đánh giá: `RISK_PG_MAX_CONNS` (mặc định 2) cộng vào tổng kết nối PG của mỗi task api.

**Cố ý không làm, và vì sao:**

- *Device attestation* (Play Integrity / App Attest / Private Access Token): không có cho web nói chung, và script chạy **trong** trình duyệt thật nên attestation vẫn đạt.
- *Sinh trắc hành vi* (chuột, nhịp gõ): script trong console có thể giả lập, tốn công xây và gây báo nhầm cho người dùng trợ năng; Turnstile đã gánh phần tín hiệu tương tác.
- *Làm rối mã phía client / ký request bằng JS*: kẻ tấn công có toàn quyền với trình duyệt của họ, đọc được mọi khoá trong trang; chỉ tốn chi phí bảo trì.
- *Tự huỷ đơn đã trả tiền*: tiền thật, báo nhầm phải sửa được; con người quyết định (05 §6.5).
- `X-Device-Hash` do client gửi nên giả được: chỉ dùng để **nối** các tài khoản gửi cùng giá trị, không bao giờ để gỡ nghi ngờ.

Kiểm thử: `internal/risk` (luật ở đúng ngưỡng và không bắn dưới ngưỡng một đơn vị; cửa sổ; dedupe; dismiss / action), `internal/orders` `TestCheckoutTurnstileRequired`, `TestCheckoutTurnstileLogMode`, `TestSuperhumanCheckoutFlag`, `TestCheckoutDeviceFanout`, `TestRiskBlocksNewHolds`, `TestOrderPollRateLimited`, `internal/ratelimit` `TestRateLimitFailOpen`, `internal/payments` `TestPaymentFanoutFlag`, `TestPaymentCreateRateLimited`, `TestMaskCard`, `internal/catalogadmin` `TestAdminRiskFlags`, `internal/risk` `TestEvaluationDroppedPastMaxInFlight`.

## 9. Kế hoạch triển khai

| Bước | Nội dung | Phụ thuộc |
|---|---|---|
| GO-API-17 | Migration: `hold`, `hold_line`, `customer_show_quota`, `show_seat` (nếu chưa), `ticket_type_bucket`, `orders`, `order_item`, `order_status_history`, `payment_attempt`, `payment_callback_log`, `refund`, `idempotency_key`, `job` | — |
| GO-API-18 | `internal/jobs` + `internal/outbox` (ghi trong tx, relay, cursor) | 17 |
| GO-API-19 | `internal/inventory` (GA, ghế, bucket, release/convert/reacquire) + test đồng thời + I1–I6 | 17 |
| GO-API-20 | `internal/idempotency` middleware + `internal/orders` (pricing, state machine, POST/GET/cancel, OnHoldExpiring, job hold.expire, sweeper); thay stub | 18, 19 |
| GO-API-21 | `internal/payments`: Provider mock + VNPay + MoMo, `Apply`, IPN/return, query worker, refund worker | 20 |
| GO-API-22 | Đối soát hằng ngày + M1–M3 + dashboard số liệu | 21 |
| GO-API-23 | Web checkout thật (chọn phương thức, redirect cổng, trang kết quả poll), e2e + chaos CH-16..18, load test k6 (đặt bucket/holdRate theo §5) | 21 |

Promotions (02 §5) cắm vào các điểm `promotions.*` ở trên sau GO-API-21; các điểm gọi được giữ là no-op cho tới khi có module.

## 10. Cần xác minh (giữ từ 02)

- Mã phản hồi IPN trùng của VNPay (`02` hay `00`), MoMo cho sai số tiền, ZaloPay retry semantics.
- Cơ chế lấy file quyết toán từng cổng (API/SFTP/tải tay).
- Allowlist IP webhook của cổng.
- Chính sách vận hành: khách bị chặn nhưng đã thanh toán thành công — giao vé hay hoàn tiền (§8 dòng "bị chặn"). Mặc định thiết kế: **giao vé** (tiền đã nhận, chặn chỉ ngăn giao dịch mới), admin có thể huỷ + hoàn sau.
