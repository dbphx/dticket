# Các luồng chính

Nguồn: spec `07-checkout-go.md`. Mọi tình huống sự cố trong bảng §8 của spec đều phải có test. Đường dẫn file ghi ở mỗi mục.

## 0. Thứ tự khoá toàn hệ thống

Mọi đường đi đều khoá theo đúng thứ tự này (07 §5). Từ GO-API-87 hai dòng đầu là **dòng projection của commerce** (`commerce.sale_event`, `commerce.sale_show`), không còn là `catalog.event` / `catalog.show`; mọi khoá dưới đây nằm trong PG của commerce:

```
sale_event → sale_show → orders → payment_attempt → customer_show_quota → hold
           → ticket_type / ticket_type_bucket (↑ id, bucket_no) → show_seat (↑ id) → refund
```

| Đường (commerce) | sale_event, sale_show | Phần còn lại |
|---|---|---|
| Tạo đơn | FOR SHARE (`catalog.LockForSale` qua `SaleSource` "projection") | quota → hold → ticket_type/bucket → show_seat |
| Apply, huỷ, hết hạn, hoàn tiền xong, job `orders.cancel_show` | FOR SHARE | orders FOR UPDATE → attempt → khối inventory → refund |
| Lệnh bán `SaleStateService` (ngừng bán, mở lại, huỷ sự kiện / suất) | FOR UPDATE, `lock_timeout 5s` | – (xếp `orders.cancel_show` cùng tx) |
| `ApplyEventState` (snapshot của catalog), `InventoryAdminService` (sức chứa, xoá loại vé, tạo / gán ghế) | FOR UPDATE, `lock_timeout` + `statement_timeout 5s` → `503 ADMIN_BUSY_RETRY` | ticket_type ↑ id → bucket ↑ (FOR UPDATE) / show_seat ↑ |

Catalog không khoá gì của commerce: lệnh commerce chạy trước tx của catalog, và catalog chỉ giữ một advisory lock theo sự kiện (pool riêng) để hai lệnh admin của cùng sự kiện không chồng nhau. Hệ quả cho nhất quán: [architecture.md](architecture.md#nhất-quán-ngừng-bán-và-huỷ).

Các quy tắc đi kèm:

- **Isolation:** dùng READ COMMITTED, không dùng SERIALIZABLE. Tính đúng đắn dựa vào `UPDATE … WHERE còn chỗ` (EvalPlanQual) và CHECK constraint.
- **Giữ ghế không thể deadlock:** chỉ khoá ghế bằng `SKIP LOCKED`.
- **Timeout:** tx của đường nóng đặt `lock_timeout 2s` và `statement_timeout 5s`. Gặp `55P03` hoặc `57014` thì trả `503 INVENTORY_BUSY` kèm `Retry-After: 1`.

## 1. Tạo đơn (giữ chỗ)

`POST /v1/me/orders {showId, items?, seats?, turnstileToken?}`. Header `Idempotency-Key`, có thể kèm `X-Device-Hash`. Mã: `backend/internal/orders/handler.go:108`, `create.go`.

Thứ tự middleware. Mọi bước trước guard đều rẻ và **không tốn lượt giữ chỗ**:

**Ngừng bán:** `LockForSale` thấy cờ ngừng bán trên `commerce.sale_event` (do lệnh `SaleStateService.StopSale` ghi; trước khi tách là `event.sale_stopped_at`) thì trả `409 SALES_CLOSED {reason:"STOPPED"}` ở bước giữ chỗ. Chỉ đơn mới bị chặn: attempt, `Apply`, huỷ và hoàn tiền của đơn có sẵn không đọc cờ này, nên đơn `PENDING_PAYMENT` vẫn trả tiền được.

1. `BuyerAuth`: trả 401, hoặc 403 `ACCOUNT_BLOCKED`.
2. Rate limit `order.create` 10/phút: trả 429.
3. Kiểm claim `phone_verified` trong JWT, không đọc DB: trả 403 `PHONE_NOT_VERIFIED`.
4. idempotency **Lookup**: key đã COMPLETED thì trả lại kết quả cũ kèm `Idempotent-Replayed: true`.
5. Turnstile action `checkout`:
   - chế độ enforce: token sai thì 403 `BOT_CHECK_FAILED`; siteverify lỗi mạng thì 503 `BOT_CHECK_UNAVAILABLE`;
   - chế độ log: cho qua và ghi cờ;
   - chế độ off: chỉ dùng ở dev.
6. Risk gate: điểm (khách, suất) ≥ `RISK_BLOCK_SCORE` (mặc định 80) thì 403 `BOT_CHECK_FAILED`.
7. `guard` (van 2): trừ 1 trong tối đa 6 lượt của admission. Có thể trả 429 `HOLD_BUDGET_EXCEEDED` hoặc 503.
   - Từ 2026-11-28 guard chọn hàng trước: đọc body đơn (tối đa 1 MiB, vượt thì 413), `showId` → `eventId` (cache 30 s), Resolve(event) → `qid` (cache 1 s; cũ tối đa 30 s rồi 503). Sự kiện chỉ bị gác bởi session của chính nó (2026-11-29): không có session chưa `ENDED` thì đơn qua không cần admission (`main` không còn gác); có session mà chưa tới `prequeue_at` thì `409 SALES_CLOSED QUEUE_NOT_OPEN`; Redis của hàng còn `OFF` (cửa sổ go-live hoặc kết thúc) thì `503 INVENTORY_BUSY {retryAfterS:1}`.
   - Admission phải đúng hàng đó (`qid` khớp, claim thiếu = `main`), sai thì 403 `ADMISSION_INVALID`. Thiếu admission thì `ADMISSION_REQUIRED` với `queueUrl = /waiting?return=/checkout/{slug}&event={eventId}`.
8. Kiểm khách trong `commerce.customer_proj` (trạng thái, SĐT đã xác minh, tên, e-mail; đây là nguồn đúng thay cho bảng `customer`). Chỉ khi chưa có dòng hoặc `version` nhỏ hơn claim `cv` của access token (token cũ không có `cv` = 0) mới gọi `identity.ProfileService/GetBuyerProfile` (300 ms) rồi upsert kết quả vào projection; đếm ở `dticket_customer_proj_fallback_total{reason="miss|stale"}`. Identity không trả lời → `503 SERVICE_UNAVAILABLE` (`Retry-After: 1`, `dticket_customer_proj_fallback_errors_total`): không bao giờ tạo đơn khi không biết trạng thái khách. Không còn đường đọc thẳng `identity.customer` (`CUSTOMER_SOURCE=table` đã gỡ cùng GO-API-147: identity ở database khác).
9. idempotency **Begin**: có thể trả 409 `IDEMPOTENCY_IN_PROGRESS` hoặc 422 `IDEMPOTENCY_KEY_REUSED`.
10. Handler tính `orderId = UUIDv5(customerId|key)`, kiểm dữ liệu vào ngoài tx, rồi chạy một tx:

```
BEGIN (hot)
  catalog.LockForSale(show)                 → 409 SALES_CLOSED
  inventory.CreateHold(...)                 → quota → hold → GA/bucket UPDATE có điều kiện → ghế SKIP LOCKED
  INSERT orders, order_item, order_status_history
  jobs.Enqueue('hold.expire', dedupe 'hold:<id>', run_at = expires_at + 2s)
  outbox 'order.created'
  idempotency.CompleteTx(201, body)         (luôn là câu lệnh cuối)
COMMIT → 201
```

Sau khi commit, `risk.AfterCreate` chạy bất đồng bộ.

Các trường hợp đặc biệt:

- **Gặp `23505` trên `hold.order_id` hoặc trên PK của orders:** đây là đơn của chính khách (do `orderId` tất định), trả 200 với đơn đó.
- **Unique `hold_one_active_per_customer_show` bị trùng:** trả 409 `ACTIVE_ORDER_EXISTS {orderId}`.
- **Unique `orders_one_live_per_admission` bị trùng (GO-API-124, bất biến W5):** admission này đã có một đơn sống (mọi trạng thái trừ `EXPIRED`/`CANCELLED`) → 409 `ADMISSION_USED`; web coi như admission đã dùng (về hàng chờ, xem đơn ở Vé của tôi). Đơn `EXPIRED` trả tiền muộn không được hồi sinh khi admission đã có đơn sống khác: hoàn tiền như `LATE_PAYMENT_NO_INVENTORY` với `details.reason = ADMISSION_USED`.
- **`ErrNotOwned` khi complete:** rollback, gọi `idempotency.Skip`, trả 409 IN_PROGRESS.

## 2. Tạo lượt thanh toán

`POST /v1/me/orders/{id}/payments {method, buyerEmail?}`, có Idempotency-Key. Mã: `payments/attempt.go`. `buyerEmail` (ASCII in được, ≤ 254) được kiểm trước khi vào tx và nằm trong hash idempotency.

- **Id:** `attemptId = UUIDv5(orderId|key)`, `provider_ref = base32(attemptId)[:20]`.
- **Tx:** khoá orders, rồi kiểm:
  - đơn phải ở `PENDING_PAYMENT`, nếu không thì `ORDER_NOT_PENDING`;
  - `now() < hold.expires_at − 30s`, nếu không thì `HOLD_ABOUT_TO_EXPIRE`;
  - nếu có `buyerEmail`: `UPDATE orders SET buyer_email` (chỉ khi đơn còn `PENDING_PAYMENT`); không gửi thì giữ giá trị cũ;
  - đã có lượt PENDING cùng phương thức thì trả lại `payUrl` cũ (và đặt lại giá của đơn theo lượt đó);
  - `PriceOrder(method)` theo `payment_method_config`;
  - `INSERT payment_attempt … ON CONFLICT (id) DO NOTHING`;
  - enqueue `payment.query` ở +2m.
- **Gọi cổng `CreatePayment`:** nằm **ngoài tx**, timeout tối đa 10 s.
  - Lỗi lần đầu: lượt thanh toán thành FAILED (CREATE_ERROR), trả 502 `PAYMENT_PROVIDER_UNAVAILABLE`, key được nhả.
  - Gửi lại cùng key đó: 409 `PAYMENT_ATTEMPT_FAILED`. Web sẽ tạo key mới.

## 3. `payments.Apply`

Mã: `payments/apply.go`. IPN, return (đã hỏi lại cổng), worker query và đối soát đều đi qua hàm này.

```
LockForSale (FOR SHARE) → LockOrder → khoá attempt (FOR UPDATE)
attempt đã SUCCEEDED hoặc AMOUNT_MISMATCH  → Duplicate
kết quả PENDING  → cập nhật last_queried_at, pending_code (không đặt result_source)
kết quả FAILED   → attempt FAILED (attempt EXPIRED: ghi result_source một lần, giữ EXPIRED)
                   5 lần FAILED liên tiếp (không tính CREATE_ERROR) → nhả hold, đơn CANCELLED
lệch số tiền     → attempt AMOUNT_MISMATCH, ghi payment_incident, refund AMOUNT_MISMATCH REQUESTED (cần duyệt)
thành công:
  đơn PENDING_PAYMENT:
     suất/sự kiện đã huỷ  → nhả hold, CANCELLED, refund SALE_CANCELLED
     ConvertHoldToSold ok → PAID, outbox order.paid {orderId, customerId, admissionJti}
     hold không còn       → nhánh late
  EXPIRED                 → nhánh late (Reacquire; hết chỗ hoặc suất đã bắt đầu → refund LATE_PAYMENT)
  CANCELLED               → refund LATE_PAYMENT
  PAID bằng lượt khác     → refund DUPLICATE_PAYMENT
```

**Sau `PAID` (vé và mail, qua ba dịch vụ từ GO-API-82/83):** `markPaid` ghi outbox `order.paid` mang `OrderSnapshot` (item, nhãn loại vé / ghế, e-mail người mua, hiển thị sự kiện / suất / địa điểm lấy từ projection của commerce; địa chỉ = tên tỉnh/thành của venue) trong cùng tx.
```
commerce  order.paid ─relay→ dticket.commerce.order.v1
ticketing (group ticketing) tx: order_snapshot + inbox + job tickets.issue (dedupe tickets.issue:<orderId>)
          tickets.issue → (tx, order_state PAID) INSERT ticket cho mỗi item ACTIVE → outbox tickets.issued
          ─relay→ dticket.ticketing.ticket.v1
notification (group notification) tx: email_message (UNIQUE order_id, event_id, ticket_codes) + job email.send
          email.send → Sender (SMTP hoặc log) → SENT | LOGGED
                lỗi tạm: retry sau 1 phút / 5 phút / 15 phút / 1 giờ, lần 5 → FAILED; lỗi vĩnh viễn → FAILED ngay
```
Ticketing biết đơn có còn trả tiền không qua `ticketing.order_state` (nạp từ các sự kiện hoàn / huỷ cùng partition, so `dt-seq` trong cùng nguồn `dt-seq-src`; bản cũ hơn bị bỏ, đếm `dticket_ticketing_stale_order_event_total`); trạng thái cuối giữ làm bia mộ để phát lại DLQ không phát vé cho đơn đã hoàn. Projection thiếu thông tin hiển thị → vẫn thanh toán, trường rỗng, log WARN + `dticket_order_snapshot_incomplete_total`. Backoffice "Email đã gửi" (notification) xem và gửi lại; gửi lại hỏi `commerce.OrderQueryService/GetOrderStatus`. Rollback `TICKETING_MODE=inprocess` / `NOTIFICATION_MODE=inprocess` đã gỡ cùng GO-API-147; khi một dịch vụ chết thì sự kiện chờ trong outbox / Kafka ([operations.md](operations.md#rollback-theo-dịch-vụ)).

Mỗi refund tự động đều có `ON CONFLICT` với `refund_auto_uq` và enqueue `refund.execute` (dedupe `refund:<id>`).

## 4. Khách huỷ đơn

`POST /v1/me/orders/{id}/cancel`, có Idempotency-Key. Mã: `orders/create.go` `Cancel`.

- **Tx:** `LockForSale` (chấp nhận `ErrSalesClosed`) → orders FOR UPDATE.
- **Đơn đang PENDING_PAYMENT:** `ReleaseHold(CUSTOMER_CANCEL)`, chuyển CANCELLED, ghi outbox `order.cancelled`.
- **Đã CANCELLED:** trả 200, không làm gì thêm.
- **Trạng thái khác:** 409 `ORDER_NOT_PENDING`.
- **Lượt thanh toán đang PENDING ở cổng:** vẫn tiếp tục được hỏi. Nếu sau đó báo thành công thì `Apply` đi nhánh CANCELLED và hoàn tiền `LATE_PAYMENT`.
- **Rời checkout khi đơn còn giữ vé (GO-API-143, `apps/web/src/hold-guard.ts`):** khi trang có đơn PENDING_PAYMENT còn hạn giữ và chưa chuyển sang cổng thanh toán, các link của trang (logo, nav, "Về danh sách sự kiện", "Sửa thông tin", đăng xuất, "Rời khỏi trang mua vé") và nút Back của trình duyệt (một entry history đẩy lên trên trang, `popstate`) hỏi trong trang "Huỷ giữ vé?" kèm thời gian giữ còn lại: "Huỷ giữ vé và rời trang" = `POST …/cancel` (Idempotency-Key như "Huỷ đơn") rồi trả lượt phòng chờ (`/wr/v1/release`, nếu tab có admission) rồi đi; `ORDER_NOT_PENDING` thì đi luôn; lỗi khác thì ở lại và hiện lỗi. "Giữ vé, rời trang" đi mà không gọi gì (đơn, memo, admission giữ nguyên). "Ở lại" / Escape đóng hộp thoại. Đóng tab, tải lại, gõ URL chỉ có hộp `beforeunload` của trình duyệt; không huỷ gì khi unload (không sendBeacon). Không hỏi khi đi sang cổng, trang kết quả, hay khi đơn đã thanh toán / hết hạn / huỷ.
- **Phòng chờ sau khi huỷ:** đơn có admission còn sống của phiên hiện tại được đếm qua admission trong `active`, không qua carried; huỷ đơn **không** kết thúc admission (khách được đặt lại trong hold budget), nên chỗ chỉ trống khi trang gọi `/wr/v1/release` (Redis ngay, người kế được gọi ở tick sau ≤ 1 s) hoặc admission hết hạn. Đơn carried (không có admission sống): `order.cancelled` → outbox relay (poll 200 ms) → `dticket.commerce.order.v1` → consumer `waitingroom.orders` (`ApplyCarriedEnded` → `carried_order` CANCELLED) → tick leader kế tiếp (1 s) `syncCarried` bỏ `carry:{orderId}` khỏi `active`: thường ~1–2 s.

## 4b. Quản lý vé: danh sách đơn của khách (GO-API-144)

`GET /v1/me/orders?limit=&cursor=&status=` (commerce, `orders/list.go`), BuyerAuth → rate limit `order.list` (1/s, burst 5, theo khách) → handler. Chỉ đọc, không tx, `Cache-Control: no-store`.

- **Phạm vi:** luôn `WHERE customer_id = <sub của token>`; `sub` không phải uuid → danh sách rỗng. Cursor chỉ là **vị trí**, không phải id đơn để đọc: cursor giả mạo / của khách khác chỉ dời vị trí trong danh sách của chính khách.
- **Thứ tự và trang:** mới nhất trước, keyset trên `(created_at DESC, id DESC)` (index `orders_customer_created (customer_id, created_at DESC)` có sẵn; id phá hoà khi trùng `created_at`). Đơn tạo trong lúc đang lật trang xếp trước cursor nên không lặp, không sót. `limit` mặc định 20, tối đa 50 (lớn hơn bị kẹp), `< 1` / không phải số → 400 `VALIDATION_FAILED`. Cursor mờ: base64url của `v1:<created_at µs>:<id>`; không giải được → 400 `VALIDATION_FAILED`. `status` tuỳ chọn, danh sách cách nhau bằng dấu phẩy; trạng thái lạ → 400.
- **Mỗi dòng:** `orderId, code, status, eventId, eventTitle, eventSlug, showId, showName, startsAt, venueName, quantity (số order_item), total, refunded, createdAt, expiresAt, paidAt`; tên sự kiện / suất / nơi diễn từ `sale_event` / `sale_show` (đọc thẳng `catalog.event` / `show` / `venue` bằng `SALE_STATE_SOURCE=catalog` đã gỡ cùng GO-API-147). Trả `{items, nextCursor}`, `nextCursor = null` ở trang cuối. Không có email / SĐT / dữ liệu thanh toán: chi tiết vẫn là `GET /v1/me/orders/{id}`.
- **Web (`/me/tickets`, `apps/web/src/orders-panel.ts`):** cùng trang `tickets.html` với `/tickets` (link trong mail vé vẫn chạy, cùng service worker, đăng ký thêm scope `/me/tickets`, shell cache chung `/tickets`). Ba tab: Vé sắp tới, Đã qua, Đơn hàng; `?tab=` chọn tab và được giữ trên URL, `?show=` chỉ hiện vé một suất. Tab Đơn hàng tải khi mở lần đầu, "Xem thêm" theo `nextCursor`. Đơn PENDING_PAYMENT: đếm ngược giữ vé mỗi giây (hết giờ thì hiện "Hết hạn", bỏ nút; api tự hết hạn đơn), "Thanh toán tiếp" ghi memo `dt_order:<slug>` của tab rồi về `/checkout/<slug>` (checkout resume đơn từ memo như khi tải lại), "Huỷ đơn" hỏi trước (hộp `alertdialog`, nút an toàn được focus) rồi `POST …/cancel` với Idempotency-Key theo intent `cancel:<id>` (cùng scope với checkout; mất mạng thì thử lại cùng key), `ORDER_NOT_PENDING` thì đọc lại đơn. Đơn đã trả tiền: "Xem vé" → tab vé có suất đó (Sắp tới, không có thì Đã qua), lọc một suất, "Xem tất cả vé" bỏ lọc. "Chi tiết" đọc `GET /v1/me/orders/{id}`: vé, các lượt thanh toán, hoàn tiền. Menu tài khoản (avatar + tên) trên thanh đầu: Quản lý vé, Tài khoản, Đăng xuất.

## 5. Hết hạn giữ chỗ và sweeper

Mã: `orders/expire.go`.

- **Job `hold.expire`:** lease 30 s, batch 8. Gọi `OnHoldExpiring` gồm hai bước:
  1. ngoài tx, hỏi cổng cho các lượt PENDING (qua `PaymentQuerier`); nếu đơn thành PAID thì bỏ qua bước nhả;
  2. tx: orders FOR UPDATE → các lượt hết hạn ở cổng thành EXPIRED → `ReleaseHold` → đơn EXPIRED → outbox `order.expired`.
- **Chưa tới hạn:** trả `ErrRetryAt{expires_at + 2s}`.
- **Tác vụ `inventory.sweeper`:** chạy 30 s một lần. Nhả các hold ACTIVE đã quá hạn hơn 5 s mà không còn job chưa xong. Đây là lưới an toàn, bình thường không có việc gì.

## 6. Thanh toán muộn

Lượt thanh toán EXPIRED vẫn được hỏi lại cổng khi `result_source` còn trống (`awaitsResult`):

- worker query: +2m, +5m, +15m, +60m, rồi mỗi giờ tới +24h (tính từ lúc tạo lượt). Cổng lỗi (không gọi được, trả lỗi, phản hồi không ký) **không** làm mất lịch: lần kế tiếp vẫn được xếp. Từ +2h trở đi, chuỗi dừng sớm khi lượt đã hết hạn và cổng trả lời "chưa trả" (VNPay 91 / 01, MoMo 1000 / 42);
- return URL;
- QUERY_SWEEP của đối soát (D-1/D-2), sau mốc +24h.

Các lần hỏi mỗi giờ được rải ngẫu nhiên trong 5 phút, để khi cổng sống lại thì các lần hỏi dồn lại không đổ vào cổng cùng một lúc.

Lượt đã có URL thanh toán, đã hết hạn 30 phút (`PAYMENT_UNCONFIRMED_AFTER`) mà vẫn chưa có kết quả (và cổng chưa trả lời "chưa trả" sau lúc hết hạn) thì tác vụ `payments.unconfirmed` (5 phút một lần) mở một incident `PAYMENT_UNCONFIRMED` cho lượt đó. Đây là ticket cho staff (log WARN `alert=P3`), không phải page. Lượt không có URL thanh toán (khách chưa bao giờ được đưa sang cổng) không bao giờ mở incident.

Page (log `alert=P1`) đến từ incident theo cổng, tối đa một incident đang mở cho mỗi cổng:
- `GATEWAY_API_DOWN`: Mở khi, trong 5 phút gần nhất, mọi pod commerce cộng lại có **ít nhất 5 lần gọi cổng lỗi và không lần nào thành công**. Đóng khi, trong 5 phút gần nhất, có **ít nhất 1 lần thành công và không lần nào lỗi**. Mọi pod ghi số lần gọi cổng vào bảng `payment_gateway_health` (theo phút, theo giờ DB), nên quyết định dựa trên cả cụm chứ không trên từng pod. Nhờ vậy incident không bật / tắt liên tục khi chỉ một pod gọi được cổng.
- `GATEWAY_NO_WORKER`: một job tra cứu hoặc một refund của cổng bị trả lại suốt 30 phút vì không pod nào đang chạy có cổng đó. Đóng khi không còn lượt thanh toán hay refund nào của cổng đó đang bị trả lại. Dấu "đang bị trả lại" (`handback_since`) được xoá khi lượt có kết quả theo bất kỳ đường nào (IPN, return, tra cứu, đối soát), và khi refund xong hoặc chuyển cho staff.
- Tác vụ `payments.gateway_alerts` (mỗi phút) kiểm việc đóng hai incident này.
 Khi kết quả tới, `Apply` đóng incident trong cùng tx. Xử lý: [ops/runbooks/payments.md](../../ops/runbooks/payments.md).

Khi thành công thì vào nhánh late của `Apply`:

- `Reacquire` (SAVEPOINT, all-or-nothing, vẫn kiểm sức chứa) thành công → PAID.
- Không thì refund `LATE_PAYMENT` APPROVED và chạy `refund.execute`.

## 7. Hoàn tiền

Mã: `payments/refund.go`. Job `refund.execute` (lease 60 s, batch 4):

- fence bằng `attempt_count`;
- `requestId = refund.id`;
- **trước khi gọi lại sau một lần lỗi, luôn `QueryRefund` trước**; tra cứu lỗi thì không gọi lại;
- `ErrRetryAt` không tính là một lần thử;
- cổng lỗi (gọi hoàn lỗi, tra cứu lỗi, cổng từ chối nhưng có thể thử lại): refund giữ `FAILED`, job xếp lại sau 1, 2, 4, 8, 16, 32 phút rồi mỗi giờ, không giới hạn. Số lần lỗi liên tiếp nằm ở `refund.gateway_errors`; cổng trả lời được thì về 0;
- pod commerce không bật cổng của refund thì trả job lại sau 1 phút cho pod khác (chỉ cổng không có adapter nào, ví dụ ZALOPAY, mới thành `MANUAL_REQUIRED`). Bị trả lại suốt 30 phút thì mở `REFUND_STALLED` ("no worker has provider X").

Khi hoàn tiền thành công:

- dưới orders FOR UPDATE: `ReleaseSold` (suất đã huỷ thì không trả vé về kho), các item thành REFUNDED, đơn thành REFUNDED hoặc PARTIALLY_REFUNDED;
- có nhiều lớp chặn để không chạy hai lần: trạng thái đơn, kiểm lại trạng thái refund trong tx, `UPDATE … WHERE status <> 'SUCCEEDED'`, bộ lọc item.

Lỗi cổng 7 lần liên tiếp (lần thứ 7 tới khoảng 63 phút sau lần đầu) thì mở `payment_incident` loại `REFUND_STALLED` (một lần, việc thử lại vẫn tiếp tục). Lỗi DB làm job hết lượt cũng mở `REFUND_STALLED`. Xử lý: [ops/runbooks/payments.md](../../ops/runbooks/payments.md). Kết thúc ở `MANUAL_REQUIRED` thì đơn giữ PAID; luồng staff xử lý tiếp chưa có.

Vé (ticketing, cùng sự kiện `order.refunded` / `order.partially_refunded`): consumer void các vé của `orderItemIds` trong cùng tx với `order_state` (`SALE_CANCELLED` → `SHOW_CANCELLED`, còn lại → `REFUND`; xem [modules.md](modules.md#tickets-ticketing)). Vé đã `CHECKED_IN` chỉ bị void khi lý do là `SHOW_CANCELLED` (P1); hoàn tiền kiểu khác thì vé giữ nguyên và log P1.

## 8. Admin huỷ suất hoặc sự kiện

Lệnh huỷ của commerce (`SaleStateService`, chạy trước tx của catalog) xếp job `orders.cancel_show` (dedupe `cancel:<showId>`) trong cùng tx; job (`orders/cancel_show.go`):

- **Quyết định theo `commerce.sale_event` / `sale_show` lúc chạy:** sự kiện huỷ → mọi đơn của sự kiện (`orders.event_id`, kể cả suất tạo trong lúc huỷ); suất huỷ → đơn của suất. Chế độ `SALE_STATE_SOURCE=catalog` (đợi bảng catalog thấy lệnh huỷ) đã gỡ cùng GO-API-147.
- **Với mọi đơn còn sống, tại thời điểm chạy:**
  - PENDING_PAYMENT → nhả hold, CANCELLED.
  - PAID hoặc PARTIALLY_REFUNDED → refund `SALE_CANCELLED` = total − refunded_amount − các refund không phải của hệ thống còn đang xử lý (REQUESTED, APPROVED, PROCESSING, FAILED) → `refund.execute`.
- **Lỗi một đơn:** job bị chặn (lùi lịch theo backoff, không bao giờ bỏ); ghi log ERROR `alert=P1` kèm số lần lỗi liên tiếp. Chạy lại vô hại (chọn đơn theo trạng thái, transition có điều kiện, một refund `SALE_CANCELLED` mỗi lượt trả).
- **Vì sao không sót đơn:** lệnh huỷ giữ `sale_event` → `sale_show` FOR UPDATE nên phải chờ mọi tx giữ chỗ đang chạy (chúng giữ FOR SHARE). Không đơn nào tạo được sau khi lệnh huỷ commit.

## 9. Đối soát và bất biến

- **`payments.reconcile`:** `EveryMax` 1 giờ, lease 1 giờ. Chỉ chạy trong khung 03:00–09:00 giờ VN. Chạy xong đầy đủ thì đánh dấu bằng job `reconcile:<yyyy-mm-dd>`.
  - QUERY_SWEEP: các lượt CREATED, PENDING hoặc EXPIRED còn chờ kết quả, tạo trong D-1/D-2 → `Apply(RECONCILIATION)`.
  - Sau đó chạy toàn bộ các kiểm tra dưới.
- **`inventory.invariants`:** 1 giờ một lần.

| Kiểm tra | Ở đâu | Bắt cái gì |
|---|---|---|
| I1 ×3, I2 ×3, I3, I4 ×2, I6 | `backend/internal/inventory/invariants.sql` (một file duy nhất cho Go, e2e và k6) | bán vượt GA hoặc bucket; tổng bucket lệch với ticket_type; held lệch với các hold ACTIVE; sold lệch với item đã trả; ghế held mà không có hold; quota lệch |
| M1 | `payments/apply.go` (`moneyInvariants`) | đơn đã trả mà không có lượt SUCCEEDED tương ứng |
| M2 | như trên | có lượt SUCCEEDED thừa mà không có refund |
| M3 | như trên | tiền về mà không có vé (gồm cả đơn PENDING_PAYMENT) |
| R1 | `payments/reconcile.go` (`stuckInvariants`) | refund kẹt quá 24 giờ |
| R2 | như trên | lượt thanh toán chưa có kết quả cuối sau 72 giờ |

Riêng R2 với lượt EXPIRED: chỉ được miễn khi mã chờ (`pending_code`) cuối cùng sau thời điểm hết hạn là mã "chưa trả tiền" (VNPay 91/01, MoMo 1000/42). Các mã như 07, 7000, 7002, 9000, mã lạ, hay không có mã đều bị báo.

Vi phạm được ghi log ERROR `alert=P1` và counter `ReconcileViolations`. I5 (ghế ↔ vé) vẫn bỏ qua: `inventory/invariants.sql` còn ghi "tickets out of scope" từ trước khi có ticketing; nay vé ở schema `ticketing`, nên kiểm này sẽ là truy vấn chéo schema (chưa có ai làm, chưa quyết làm ở đâu).

- **Báo cáo đối soát bán vé** (GO-API-129): `GET /v1/admin/sales`, `/summary`, `/export.csv` (`commerce/commercehttp/sales.go`, trang admin `#/sales`). Chỉ đọc, chỉ bảng của commerce (đơn, item, lượt thanh toán, refund); staff đối chiếu với sao kê cổng. Không có bảng `reconciliation_run` / file settlement (spec 02 §1.12 chưa làm).

## 10. Ghế

**Import sơ đồ:** `PUT /v1/admin/venues/{id}/seatmap`, định dạng `seatmap/v1`, schema ở `docs/superpowers/specs/dticket/seatmap-v1.schema.json`.

- Các khu có `code`, `geometry` (chỉ ký tự lệnh path SVG), `color` `#rrggbb`.
- Mỗi hàng là `count` (cộng `aisleAfter`) hoặc `seats[]` liệt kê từng ghế, có thể kèm `pos` và toạ độ x/y.
- Tối đa 50 000 ghế, file 2 MB. Cấm ký tự bidi.
- Có ghế đang held hoặc sold thì `409 SEATMAP_IN_USE`.

**Tạo ghế cho suất (materialize):** chỉ khi sự kiện DRAFT. Chép ghế sang `show_seat` ở trạng thái `blocked/UNASSIGNED`, đồng thời chụp `show_section` và `show.seatmap_view_box`. Sau đó `assign` hạng vé (ticket type phải là SEATED) thì ghế mới thành `available`.

**Giữ ghế:**

- Theo id ghế: CTE `… status='available' ORDER BY id FOR UPDATE SKIP LOCKED`. Thiếu dòng nào thì trả `SEAT_UNAVAILABLE {unavailableSeatIds}` và rollback cả GA.
- Chọn ghế tốt nhất: tìm dãy liền nhau trong cùng một hàng theo `pos_in_row`; lối đi là chỗ `pos` nhảy cóc.

## 11. Upload ảnh cover

1. `POST /v1/admin/media/presign {mime, bytes}`: chỉ jpeg, png, webp, tối đa 10 MB. Server trả PUT presigned có hạn 5 phút, đã ký `Content-Type` và `Content-Length`.
2. Trình duyệt PUT thẳng lên bucket upload (private) của kho S3, key `uploads/{id}`.
3. `POST …/{id}/complete` → job `media.process` (dedupe `media:<id>`) → trả 202. UI hỏi lại `GET /v1/admin/media/{id}`.
4. Job kiểm và encode lại ảnh rồi ghi `media/YYYY/MM/<uuid>{.jpg|.png|_w480|_w960|_w1600.jpg}` với `Cache-Control: immutable`, vào bucket media, sau đó xoá upload thô. Job từ chối file khác kích thước đã ký (`MEDIA_INVALID`), và nếu dòng không còn PENDING giữa chừng (tác vụ dọn rác thắng) thì xoá các biến thể vừa ghi.
5. API công khai trả `coverUrl` (cỡ w960) và `coverSrcset` trỏ vào `MEDIA_PUBLIC_BASE_URL` (CDN).


## 12. Đổi slug và 301

- `PATCH /v1/admin/events/{id} {slug}`: được phép ở DRAFT, PUBLISHED, ON_SALE, SOLD_OUT. CANCELLED hoặc ENDED thì trả `EVENT_NOT_EDITABLE`.
- Từ khi đã publish, slug cũ được ghi vào `event_slug_history`. Đổi về slug cũ của chính sự kiện thì dòng lịch sử đó bị xoá.
- Slug phải duy nhất trên cả `event.slug` lẫn lịch sử slug của các sự kiện khác. Có advisory xact lock cho mỗi slug, trùng thì `409 SLUG_TAKEN`.
- `GET /v1/events/{slug-cũ}` trả `301` với `Location: /v1/events/{mới}`, `Cache-Control: public, max-age=60`. Web gọi `history.replaceState` sang URL mới.

## 13. Chống bot ở checkout

Spec 07 §8.1, mã ở `risk/rules.go`.

| Luật | Điều kiện | Điểm |
|---|---|---|
| `SUPERHUMAN_CHECKOUT` | tạo đơn chưa tới 1 500 ms sau khi cấp admission (`iatMs`) | 40 |
| `TYPE_SWEEP` | lấy mọi loại vé đang bán với cùng số lượng, từ 2 loại trở lên | 20 |
| `IP_FANOUT_ORDER` | hơn 5 khách khác nhau đặt cùng suất từ một IP trong 10 phút | 30 |
| `DEVICE_FANOUT_ORDER` | hơn 2 khách cùng một `X-Device-Hash` đặt cùng suất trong 24 giờ | 50 |
| `PAYMENT_FANOUT` | hơn 3 khách cùng một dấu vết người trả (đã che) | 50 |
| `TURNSTILE_LOWSCORE` | Turnstile thất bại hoặc điểm thấp | 20 |

- Các luật fan-out gắn cờ mọi khách trong nhóm, tối đa 50 khách chưa bị gắn cờ cho mỗi lần đánh giá (`FanoutWriteCap`).
- Điểm (khách, suất) cộng từ các cờ OPEN trong 24 giờ. Đạt từ 80 thì chặn giữ chỗ mới; đơn đã trả không bị đụng tới.
- Staff ở backoffice có hai nút: "bỏ qua" và "chặn khách" (dùng luồng block có sẵn). Nút chặn không thu hồi admission đang dùng; block marker đã đủ để chặn. (Phòng chờ: `BlockCustomer` thu hồi ở mọi hàng sống.)

## 14. Đăng nhập, đăng ký, thiết lập và đặt lại mật khẩu (2026-11-29)

Spec 04 §1.3, §4, §7. Code: `backend/internal/identity/{password,profile,ratelimit}.go`, `apps/web/src/{login,signup,account-page,setup}.ts`.

1. **Đăng nhập mật khẩu:** chuẩn hoá tên (trim + lower) → limiter nhận lượt (đếm thất bại trước; đầy → 429 trước khi băm; Redis lỗi → 503) → tra `customer` theo `username` → **đúng một** lần argon2id qua pool (dummy hash nếu tên lạ, sai định dạng, chưa có mật khẩu hoặc không `active`) → mọi thất bại cùng 401 `INVALID_CREDENTIALS`. Thành công: giao dịch kiểm lại `status='active' AND password_hash=<hash đã kiểm>` dưới `FOR SHARE` (khoá hay đổi mật khẩu song song thì thua), tạo session `auth_method='password'`, xoá bộ đếm tên. Lỗi khác sai mật khẩu (pool bận, DB) hoàn lại lượt đã đếm.
2. **Đăng ký:** `/signup` = OTP SMS (tạo `customer` theo SĐT) → form → `PUT /v1/me/account`: kiểm mọi trường (chính sách mật khẩu dùng SĐT của khách) → `ACCOUNT_ALREADY_SET` / `USERNAME_TAKEN` sớm cho đỡ băm → băm ngoài giao dịch → trong giao dịch `SELECT … FOR UPDATE` hàng `customer`, kiểm lại, một UPDATE ghi username, hash, `password_set_at`, thông tin và `profile_completed_at`. Hai bên đua cùng khách hoặc cùng tên chỉ một bên thắng.
3. **Thiết lập tài khoản:** đăng nhập (tên đăng nhập hoặc OTP) luôn đi thẳng tới `next` (mặc định `/events`), kể cả tài khoản `profileComplete=false`; không có form hay chuyển trang. Tài khoản chưa đủ chỉ có liên kết "Hoàn tất tài khoản" trên thanh trên → `/account?setup=1&next=<trang hiện tại>`. Ngoại lệ: luồng "Quên mật khẩu" (`reset=1` + đăng nhập SĐT) vào `/account?reset=1#password` (hoặc form thiết lập nếu chưa có mật khẩu). `/signup` giữ nguyên: SĐT → mã → form một lần. Server không ép: `profileComplete` chỉ để web quyết định.
4. **Quên mật khẩu:** tab "Số điện thoại" với `reset=1` → OTP SMS → `/account?reset=1#password` → `PUT /v1/me/password` không `currentPassword`. Server cho qua khi session OTP mở ≤ 15 phút (tính từ session đầu của họ, refresh không mở lại) và `password_set_at` NULL hoặc trước session đầu đó (một lần đặt lại cho mỗi lần đăng nhập OTP; kiểm lại dưới khoá hàng `customer`). Giao dịch ghi hash rồi thu hồi các họ session khác (`logout_all`); họ hiện tại giữ nguyên. Access token cũ của phiên bị thu hồi sống tới 15 phút.
5. **Checkout dùng lại hồ sơ:** email nhận vé điền từ đơn, không thì từ `GET /v1/me`. Hồ sơ chưa có email mà khách gõ → sau khi thanh toán trả 2xx, `PATCH /v1/me {emailIfUnset}` (best effort, không bao giờ đè email đã có). Email đơn lấy từ `COALESCE(contact_email, email)`.
6. **Email không thành đăng nhập:** `PATCH` chỉ ghi `contact_email`. OTP email tra theo `customer.email` đã xác minh; trước `INSERT … ON CONFLICT (email)`, hàng khác giữ email đó chưa xác minh (và còn định danh khác) bị chuyển email sang `contact_email` để người xác minh nhận tài khoản mới của chính họ. Hàng chỉ có email chưa xác minh được nhận và đánh dấu đã xác minh.

## 15. Phòng chờ theo sự kiện (2026-11-28, sửa 2026-11-29)

Spec `06-waiting-room.md` §3, §7. Khách đi từ trang sự kiện tới checkout như sau:

0. **Turnstile trước khi vào hàng** (GO-API-132, spec 06 §8.1; `wr/httpapi/turnstile.go`, `turnstile_breaker.go`): trang chờ chạy widget (execute mode) rồi gửi `turnstileToken` trong `join`; chỉ được miễn khi gửi kèm `existingTicket` còn hợp lệ. Queue-http gọi siteverify (2 s, action `wr-join`, kiểm `hostname` theo `TURNSTILE_HOSTNAMES`, `challenge_ts`, `idempotency_key`). "Không" rõ ràng → `403 BOT_CHECK_FAILED`; secret sai → `503 BOT_CHECK_UNAVAILABLE`, không bao giờ fail open; Cloudflare không trả lời (hoặc trang gửi sentinel `unavailable`) → chỉ fail open **khi breaker mở toàn cục** (probe của mỗi queue-http bỏ phiếu trong hash Redis `wr:turnstile:votes`; mở khi ≥ 2 voter sống và đa số tuyệt đối báo hỏng, một voter thì một phiếu là đủ), join đó ghi marker `TURNSTILE_UNVERIFIED` trước khi trả lời; breaker đóng → 503 + `Retry-After` (hoặc 403 cho sentinel). **Redeem:** phiên `strict` → mọi redeem cần token `wr-redeem`, không fail open; khách bị gắn cờ (điểm cờ đạt ngưỡng, F7) → token `wr-redeem-flagged`, không fail open; khách chỉ mang `TURNSTILE_UNVERIFIED` → bị thách, fail open được khi breaker mở. Checkout có Turnstile riêng (mục 13).
1. Link phòng chờ mang `&event=<eventId>`. Trang `/waiting` gọi `GET /wr/v1/status?event=<id>`; `qid` trong body cho biết hàng phục vụ (hàng của sự kiện, hoặc `main`). Query của `status` phải đúng một dạng chuẩn (rỗng, `q=<qid>`, `event=<uuid chữ thường>`, không tham số khác, không mã hoá %, không trùng); dạng khác 400 `WR_QUEUE_INVALID` (`no-store`), vì khoá cache nginx bỏ qua hoa thường của tên tham số.
2. Các lần sau trang gửi `?q=<qid>` (bỏ khi `main`) cho `join`, `redeem`, `me`, `status`. `q` sai định dạng thì 400 `WR_QUEUE_INVALID`; hàng không sống thì 409 `WR_OFF`.
3. Ticket lưu ở `dt_wr_ticket:<qid>`, kênh đồng bộ tab `dt-wr:<qid>` (`main` giữ `dt_wr_ticket`, `dt-wr`). Admission mang `qid` của hàng đó.
4. Guard (mục 1) kiểm admission đúng hàng. Projection `commerce.wr_queue` (từ GO-API-91; trước đó bảng PG của phòng chờ) đã chỉ hàng của sự kiện (tới `prequeue_at`) mà cfg Redis của hàng đó còn `OFF` (controller chưa tick, hoặc vừa kết thúc) thì guard trả `503 INVENTORY_BUSY {retryAfterS:1}`, bất kể `main` (2026-11-29; trước đó rơi về `main`, nay không; đây là chỗ spec 06 §7.9 đã mâu thuẫn với chính nó và được sửa). Khi đơn thanh toán xong, `order.paid` mang `admissionJti`; consumer Kafka `waitingroom.orders` (từ GO-API-90; trước đó poll outbox, một cursor ở role main) kết thúc đúng admission đó trong hàng của nó. Chỉ khi thiếu `admissionJti` mới nhả theo customer, và chỉ ở `main`; nhánh này chỉ trả suất (`ZREM` + `released_at`), không thu hồi token (admission khớp được có thể là admission mới khách lấy sau khi đặt đơn carried). **Từ GO-API-106 (2026-12-02):** thanh toán xong là hết lượt: `release_active.lua` đặt `rv:{jti}` tới `exp` (guard trả `ADMISSION_INVALID` như admin thu hồi), và nếu entry còn giữ jti đó thì `ZREM active jti` + `ADMITTED → USED_UP`; PG `released_at` + `revoked_at` của jti (không `waiting_room_revocation`, không `rvc:{cid}`). Muốn mua tiếp thì vào lại hàng, nhận số mới ở cuối (trang chờ: "Lượt mua của bạn đã kết thúc. Xếp hàng lại để mua tiếp.").
5. Checkout giữ admission trong tab suốt lượt mua (huỷ đơn xong chọn lại được trong hold budget); xoá khi trả suất, hết hạn, đơn đã thanh toán, hoặc guard báo đã dùng hết. Khách rời trang mua vé (nút "Rời khỏi trang mua vé", logo, "Sự kiện", "Về danh sách sự kiện", tài khoản, đăng xuất) thì trang hỏi trong trang trước; xác nhận thì `POST /wr/v1/release?q=<qid của admission>` (best effort): `ZREM active jti`, `rv:{jti}`, entry `USED_UP`, PG `released_at` + `revoked_at` của jti đó. Người kế tiếp được gọi ở tick sau thay vì chờ admission hết hạn (`apps/web/src/checkout.ts`, `backend/internal/wr/store/lua/release_admission.lua`). Gọi lại release khi entry đã `USED_UP` (lần trước mất reply) thì ghi lại ticket vào PG. `dt_wr_admission` chỉ có một khoá mỗi tab: checkout của sự kiện B chỉ coi là của mình admission có `qid` `main` hoặc bằng id của B; admission của sự kiện khác bị bỏ qua (không đồng hồ, không hỏi khi rời, không gửi kèm đơn, không xoá). Đang gửi "Đặt vé" (hay thanh toán, huỷ) thì không rời được.
6. **Hàng của sự kiện chưa mở (2026-11-29, GO-API-58):** sự kiện có session riêng chưa `ENDED` với `prequeue_at > now()` → guard trả `409 SALES_CLOSED {reason:"QUEUE_NOT_OPEN", prequeueAt, opensAt}` cho mọi đơn, kể cả khi `main` đang sống hay tắt và cửa sổ bán của loại vé đã mở. Session lên lịch của `main` không chặn. `status?event=E` trả status của chính E (OFF kèm `opensAt`) và trang chờ hiện "Hàng chờ chưa mở. Mở lúc …" mà không chuyển trang. Checkout hiện thông điệp đó, liên kết "Vào hàng chờ" và giữ admission.
7. Controller: supervisor dò hàng sống mỗi 2 s, chạy một role cho mỗi hàng cộng `main`; hàng kết thúc và status `OFF` còn linger 10 phút. Sức khoẻ api và độ trễ writer chỉ theo `main`.
8. **Công tắc phòng chờ của sự kiện (2026-11-29, GO-API-74/75):** phòng chờ của sự kiện E bật khi E có session chưa `ENDED`, tắt khi không có. Spec 06 §3, §7.7; code `backend/internal/wr/admin/gate.go`, `apps/admin/src/waitingroom.ts`.
   - **Bật** `POST /admin/v1/waiting-room/events/{id}/on`: tạo session `prequeue_at = now()`, `opens_at = max(now(), giờ mở bán sớm nhất của loại vé)`, `closes_at NULL` (cổng không tự kết thúc). Sự kiện không `PUBLISHED`/`ON_SALE`/`SOLD_OUT` thì `409 EVENT_NOT_SELLABLE`. Hai lệnh bật song song: bên thua `wrs_one_live` đọc lại và trả session của bên thắng; nếu bên thắng đã kết thúc, tạo lại một lần, vẫn thua thì `409 CONFLICT {reason:"GATE_SWITCHING"}`.
   - **Tắt** `POST …/off`: cùng ghi PG như action `end` (`ENDED`), không cần `force`; controller áp vào Redis. Huỷ sự kiện tắt cổng: từ GO-API-91 consumer `waitingroom.event-state` thấy snapshot `CANCELLED` / `ENDED` thì kết thúc phiên sống (trễ ~1 s sau lệnh huỷ; trước đó catalog tắt trong cùng tx huỷ). Bật cổng ngay trước khi huỷ thì phiên vừa tạo bị kết thúc khi bản huỷ tới. Audit `WR_GATE_OFF` kèm `details.reason` (`ADMIN_OFF`, `EVENT_CANCELLED` hoặc `EVENT_ENDED`, actor hệ thống cho hai lý do sau) và cờ boolean `details.unknown` (true khi không đọc được số người xếp hàng).
   - **Trạng thái sự kiện của công tắc** đọc ở `waitingroom.event_state` (FOR SHARE), không đọc `catalog.event`. Phòng chờ chưa thấy sự kiện (vừa tạo / vừa publish) → `503 EVENT_STATE_PENDING` (`Retry-After: 1`, backoffice hiện "Sự kiện vừa cập nhật, thử lại sau vài giây."); vừa đổi trạng thái → có thể `409 EVENT_NOT_SELLABLE` theo trạng thái cũ (thử lại sau ~1 s).
   - **Dấu `armed`:** sau khi commit phiên, queue-http ghi `wr:{eventId}:armed` = `<epoch>:<sessionId>` để guard chặn đơn không có admission ngay cả khi queue-controller chết (chưa ai ghi cfg, relay cũng không chạy): 503 tới khi controller ghi cfg. Ghi dấu lỗi → `503 WR_RECOVERING` (`details.reason = GATE_NOT_ARMED`, `Retry-After: 1`; phiên đã có trong PG), bấm bật lại (idempotent, cùng phiên) để ghi lại dấu. Tắt cổng và controller (khi kết thúc phiên trong Redis) xoá dấu; dấu sót lại bị bỏ qua khi projection đã có epoch đó ở trạng thái ENDED. Xoá dấu lỗi khi tắt chỉ log WARN: sự kiện còn bị gác tới khi projection thấy ENDED.
   - **Người đã có đơn khi bật** (carried): đơn `PENDING_PAYMENT` còn hold, không mang admission, của sự kiện E được đồng bộ vào `active` của hàng E (và tập `carried`) mỗi nhịp, nên tính vào `maxActive` và không bị đẩy quá tải; khi cổng tắt hoặc hàng kết thúc thì xoá. Tick: dọn `active` + đồng bộ carried **trước** khi chuyển trạng thái (spec 06 §6.1).
   - **Người mua:** nút "Mua vé" → `/waiting?…&event=E`; status OFF (`qid = E`, không `opensAt`) → thẳng sang checkout; đang xếp hàng mà cổng tắt → "Phòng chờ đã tắt — bạn có thể mua ngay." rồi sang checkout sau 1,5 giây.

9. **Chỗ trong checkout theo thứ tự số** (GO-API-142, spec 06 §7.3 bước 10a; `wr/store/lua/redeem.lua`): controller gọi số theo `rate`, không theo chỗ trống, nên khi `maxActive` là giới hạn có thể nhiều số cùng được gọi. Chỗ trống dành cho **số nhỏ nhất còn sống** trong nhóm đã gọi mà chưa vào: số lớn hơn nhận `429 WR_BUSY {reason: QUEUE_AHEAD, maxActive}` (gợi ý thử lại 2–10 s như `CHECKOUT_FULL`) khi số chỗ trống không lớn hơn số người còn sống đứng trước. "Còn sống" = chưa thử và được gọi chưa quá 15 s (`core.LineLiveMs`, theo `activeClock`), hoặc đã thử và bị từ chối ở cửa trong 15 s gần nhất. Lần bị từ chối `WR_PAUSED` cũng tính là có mặt, nên dừng lâu không làm mất thứ tự. Mỗi nhịp controller xoá member chết của `line` (`prune_line.lua`, ≤ 1.000). Người không tới / bỏ đi thì sau 15 s (cộng gợi ý thử lại) người sau vào; người tới muộn vẫn còn `redeemWindow` và chờ chỗ kế tiếp. Chỉ mục: ZSET `wr:{qid}:line` {cid: seq} (join, mở cửa, khôi phục, hoàn tác ghi vào; vào được / rời hàng / hết hạn thì xoá; member cũ dọn dần trong redeem). Còn thừa chỗ (`ZCOUNT line` dưới seq < chỗ trống, ví dụ `maxActive = rate × 300`) thì không quét gì, không thêm độ trễ. Van 1 (`RATE`) vẫn không xếp theo số (lệch thứ tự chấp nhận, §6.3). Trang chờ: "Sắp tới lượt bạn" / "Người có số nhỏ hơn đang được vào trước; bạn sẽ được vào ngay khi tới lượt…", mascot chưa ăn mừng.
10. **Tự dừng và tự chạy lại** (GO-API-136, spec 06 §9.2; `wr/controller/auto_resume.go`, `waitingroom/00005`): leader tự `hardPause` phiên khi PG không ghi được 30 s (`PG_UNWRITABLE`) hoặc writer vé trễ > 30 s (`WRITER_LAG`), audit `WR_AUTO_HARD_PAUSE`, `hard_pause_auto = true`. Khi nguyên nhân khoẻ liên tục mọi tick trong `WR_AUTO_RESUME_HEALTHY_S` (mặc định 60 s; 0 = không bao giờ) leader gỡ dừng như action `resume` của admin, audit `WR_AUTO_RESUME`; tick hỏng hoặc đổi leader thì đếm lại từ đầu (cửa sổ nằm trong bộ nhớ). Dừng thủ công (`hard-pause`) không bao giờ tự gỡ. Mỗi tick leader đăng báo cáo sức khoẻ, GET gate / session của admin trả khối `health` (dòng trạng thái tab Phòng chờ, nút "Tiếp tục gọi số"). Trang chờ báo dừng kỹ thuật sẽ tự chạy lại và không ai mất chỗ. Runbook: [operations.md](operations.md).

## 17. Vé QR, "Vé của tôi" và soát vé (GO-API-97…104)

Spec: [03-tickets-checkin.md](../superpowers/specs/dticket/03-tickets-checkin.md). Runbook ngày diễn: [ops/runbooks/gate-day.md](../../ops/runbooks/gate-day.md).

### 17.1 Phát vé và xem vé
1. `tickets.issue` tạo `ticket` (uuid v7), ký QR trong cùng tx (version 1, `issued_at` cắt tới giây). Không ký được (không khoá, ghế > 24 byte) → job lỗi, thử lại, log P1; không có vé chưa ký.
2. `tickets.issued` → notification gửi mail có link `{WEB_BASE_URL}/tickets` (cùng trang với "Quản lý vé" `/me/tickets`, §4b).
3. Người mua mở `/tickets` → `GET /v1/me/tickets?upcoming=true|false` (token kiểm cục bộ bằng JWKS; không blocklist; `no-store`). Nội dung hiển thị lấy từ `order_snapshot` (nên snapshot của đơn đã có vé được **giữ**, chỉ xoá `buyerEmail` / `buyerName` sau 30 ngày); **giờ bắt đầu** lấy từ `ticketing.show_schedule` (group `ticketing.show-schedule` đọc `catalog.event.state`, nên suất bị dời hiện giờ mới và nằm đúng tab), không có dòng thì `showStartsAt` của snapshot. Lọc Sắp tới / Đã qua và sắp xếp làm trong Go: `showStartsAt` hỏng ở một snapshot chỉ làm suất đó "chưa rõ giờ" (Sắp tới, cuối danh sách), không làm hỏng cả danh sách. Offline: bản sao localStorage gắn chủ.

### 17.2 Thiết lập ngày diễn
1. Staff (tab "Soát vé"): tạo cổng, rồi "Thêm thiết bị" → mã 8 ký tự (15 phút, dùng một lần) hiện kèm QR `DTENROLL:{code}`.
2. Máy: `POST /v1/checkin/enroll {enrollCode, publicKey (JWK P-256), appVersion}` (không ký; giới hạn 10 r/phút/IP, burst 5, vượt → 429). Mã sai / hết hạn / đã dùng: `409 ENROLL_CODE_INVALID` (đọc kiểu Crockford: không phân biệt hoa thường, bỏ `-` và khoảng trắng, O→0, I/L→1). Nhận `deviceToken` (chỉ trả một lần), gate, serverTime. Hạn thiết bị `expires_at` = max(giờ bắt đầu của suất + 18 h, lúc enroll + 24 h); giờ bắt đầu từ `show_schedule`, không có thì giờ muộn nhất trong snapshot các đơn của suất. Mức sàn 24 h để máy enroll cho suất đã qua giờ lâu (kiểm lại, suất dời mà ticketing chưa thấy) không sinh ra đã hết hạn.
3. Mọi request sau: `Authorization: Device <token>`, `X-Device-Ts` (ms, ±5 phút), `X-Device-Sig` = ECDSA P-256 raw r‖s, base64url **không padding**, trên `METHOD\n<request-target đúng như gửi>\n<ts>\nhex(sha256(body))`. Sai → `401 DEVICE_SIGNATURE_INVALID`; máy bị thu hồi / hết hạn → `401 DEVICE_REVOKED` (máy gửi hết outbox trước rồi mới xoá dữ liệu, xem 17.4 bước 5). Chữ ký đã thấy (khoá `device id + r`) bị từ chối 10 phút, cache chỉ trong tiến trình.
4. `GET /v1/checkin/bootstrap` (gzip): mọi vé của show mọi trạng thái (12 trường, **không PII**), cổng, khoá công khai, `syncSeq`.

### 17.3 Đồng bộ
- Mỗi 5 s khi online: `GET /v1/checkin/sync?since=<syncSeq>`. `syncSeq` là **con trỏ mờ**: `pg_snapshot_xmin` của snapshot REPEATABLE READ lúc đọc, so với `ticket.change_xid` (trigger đặt `pg_current_xact_id()` khi INSERT và khi `change_seq` đổi). Giao dịch commit muộn với seq thấp không bị bỏ sót; vé có thể về hai lần, máy ghi đè theo id (một câu trả lời vẫn nói VALID không bao giờ xoá lượt vào cổng cục bộ chưa gửi). Xmin là của cả cluster: một transaction dài ở đâu đó giữ con trỏ lại, tốn băng thông chứ không sai.
- Heartbeat mỗi 30 s (pin, số scan chờ, phiên bản app, đồng hồ lệch qua `serverTime`).

### 17.4 Quét
1. Máy quyết định offline theo thứ tự: không đọc được mã / sai chữ ký / kid lạ → `VÉ KHÔNG HỢP LỆ` (đỏ); không có trong danh sách; vé đã huỷ; `SAI SUẤT` (cam); `SAI KHU` (cam, "Vé {hạng} — vui lòng đến {cổng}"; danh sách rỗng = mọi thứ, cả hai danh sách cùng có thì phải khớp cả hai); `ĐÃ QUÉT` (đỏ, "lúc hh:mm ở {cổng} (máy {nhãn})"); `OK` (xanh). OK tự đóng sau 1,5 s, lỗi chờ chạm. Cùng `ticket_id` trong 3 s bị bỏ qua (cửa sổ trượt).
2. Máy **ghi trước, hiện OK sau**: outbox + lịch sử + trạng thái vé trong một transaction IndexedDB. Ghi lỗi thì không nhận vé.
3. Nhập tay: mã 10 ký tự (Crockford), hiện thẻ vé, bắt bấm "Cho vào" lần hai; dữ liệu chưa đồng bộ thì cờ "Dữ liệu chưa đồng bộ". Server ghi `method=MANUAL_CODE`.
4. Upload `POST /v1/checkin/scans {scans:[≤200]}`, cũ nhất trước, idempotent theo `id` (UUIDv7 do máy sinh). Mỗi scan một transaction: `order_state` FOR UPDATE → `ticket` FOR UPDATE → idempotency → quyết. `VALID` → `CHECKED_IN` (`checked_in_at = scannedAt`, `first_scan_id`, `ticket.checked_in`). `CHECKED_IN` → **first-scan-wins** theo `scannedAt`, hoà theo `id`; kẻ thua `DUPLICATE, conflict=true` (nếu scan đến sau nhưng sớm hơn thì nó giành check-in và scan cũ thành DUPLICATE), ghi `checkin.duplicate_detected`. Scan OK trên máy mà vé VOID → `serverResult=VOID` (bất thường). Kết quả khác: `STALE_VERSION`, `UNKNOWN_TICKET`, `WRONG_SHOW`. Scan không hợp lệ (id không phải UUIDv7, `scannedAt` ngoài −7 ngày…+10 phút…) → `REJECTED` + vào `checkin_scan_rejected`, máy thôi gửi lại; phần còn lại của lô vẫn xử lý. Lô lỗi 4xx (trừ 401/408/429): máy gửi lại từng scan để tách scan hỏng; lỗi 5xx / 401 / 429: lùi 10 s nhân đôi tới 60 s; mạng rớt: giữ nguyên trong outbox.
5. Máy bị thu hồi mà gửi scan đúng chữ ký: `401 DEVICE_REVOKED` và cả body được giữ ở `checkin_scan_rejected` (`DEVICE_REVOKED`) để xét tay. Máy thấy `DEVICE_REVOKED` (hay `deviceRevoked: true`) ở **bất kỳ** lần gọi nào (upload, delta, heartbeat): dừng mọi lần gọi khác, gửi **toàn bộ** outbox theo lô ≤ 200 (lô nhận 401 coi như đã giao: server đã giữ), chỉ khi outbox rỗng mới xoá IndexedDB (`wipe` xoá cả danh tính máy) và về màn enroll. Một lô gặp mạng rớt hoặc lỗi khác: không xoá gì, màn chặn "Thiết bị đã bị thu hồi — còn N lượt quét chưa gửi", thử lại mỗi 10 s / bấm nút / mở lại trang. Scan bị giữ không tính vào `checkedIn` và vé vẫn VALID cho tới khi xét tay.

### 17.5 Dashboard và xuất file
- `GET …/checkin/stats` (admin poll 5 s): `valid`, `checkedIn`, theo cổng, theo hạng vé, 15 phút gần nhất, lỗi theo `serverResult`, thiết bị (`online` = thấy trong 60 s). Đếm theo cổng của scan thắng.
- `…/checkin/anomalies[?kind=…]` (≤ 1000, mới trước): DUPLICATE, VOID, UNKNOWN_TICKET, WRONG_SHOW, STALE_VERSION. `…/checkin/scans.csv`, `/v1/admin/shows/{id}/attendees.csv`: BOM UTF-8, `attachment`, stream, giờ RFC 3339 +07:00, ô văn bản bắt đầu bằng `= + - @ \t \r` được thêm `'` đầu. Attendees gồm cả vé VOID kèm trạng thái; `buyer_email` trống với đơn có lần đổi trạng thái cuối quá 30 ngày (`tickets.retention` xoá e-mail khỏi snapshot), tức phần lớn vé bán sớm vào ngày diễn.

## 16. Sự kiện giữa các dịch vụ

Plan services-split (GO-API-79…91). Bảng topic và consumer group: [architecture.md](architecture.md#bất-đồng-bộ-kafka). Lý do: [ADR](adr/2026-11-30-services-split.md).

### 16.1 Outbox và relay

Mã: `backend/internal/outbox`, `backend/internal/platform/outboxrelay`.

- **Ghi:** `outbox.Add(ctx, tx, aggregate, key, type, payload)` trong tx nghiệp vụ, **sau** khoá dòng aggregate (đơn: `LockOrder`; sự kiện: khoá sự kiện; khách: dòng `customer`; phiên: dòng phiên). Vì vậy các tx cùng key tuần tự theo khoá, và `seq` (sequence riêng của mỗi schema) tăng theo thứ tự commit của key đó. Một static test bắt mọi chỗ ghi outbox phải giữ khoá của key trước. Key: orderId cho `order.*` / `refund.*` / `payment.*`, eventId cho catalog, customerId, queueId.
- **Relay:** mỗi schema một leader (dòng `periodic_lease` `outbox.relay`, lease 10 s, gia hạn mỗi 3 s, follower thử mỗi 1 s; mất lease thì dừng trước lô kế). Vòng lặp: đọc tối đa 500 dòng `published_at IS NULL` theo `seq` (trừ các dòng sau một dòng bị park của cùng key) → route theo `type` → `ProduceSync` mọi bản ghi (producer idempotent, `acks=all`, delivery timeout 30 s) → `UPDATE … SET published_at = now(), topic = …`. Lô đầy thì lặp ngay, không thì chờ 200 ms (poll; không `NOTIFY`, xem [decisions.md](decisions.md#tách-dịch-vụ-30112026--01122026)).
- **Đảm bảo:** chết giữa produce và đánh dấu → gửi lại cả lô (trùng, không mất). Dòng của key khác có thể commit lệch thứ tự `seq`; relay đọc lại `published_at IS NULL` mỗi lô nên dòng commit muộn chỉ đi muộn, không bị bỏ.
- **Dòng bị park:** broker từ chối vĩnh viễn (quá `MaxRecordBytes` ~1 MB tính cả khung, payload sai, topic bị từ chối) → `parked_at`, `parked_reason`, log ERROR `alert=P1`, `dticket_outbox_parked`. Key đó dừng tại dòng park, key khác đi tiếp. Lỗi của cả lô phía broker chỉ park bản ghi lỗi khi gửi riêng. Mở: `UPDATE outbox SET parked_at = NULL, parked_reason = NULL WHERE id = '<id>'`.
- **Loại không route:** route rỗng (`inventory.hold.*`, `inventory.sold.*`, `catalog.show.rescheduled`) → đánh dấu đã gửi với `topic = NULL`. Giờ mới của suất bị dời vẫn tới các dịch vụ qua `catalog.event.state` (catalog ghi snapshot trong cùng tx đổi giờ; ticketing đọc nó vào `show_schedule`, 16.4 bước 7). Loại chưa có trong bảng route → giữ nguyên, đếm `dticket_outbox_unrouted`, log ERROR: thêm loại mới mà quên route không làm mất sự kiện.
- **Dọn:** `outbox.cleanup` mỗi giờ xoá dòng đã gửi quá 7 ngày; `inbox` quá 14 ngày (dài hơn thời gian giữ topic). Dòng chưa gửi và dòng park không bao giờ bị xoá.
- Runbook: `ops/runbooks/relay-backlog.md`, `kafka-outage.md`.

### 16.2 Bản ghi Kafka và consumer

- **Bản ghi:** key = `outbox.key`; value = protojson của message `dticket.events.v1.*`, đúng JSON trong `outbox.payload` (debug bằng `payload->>` vẫn được). Header: `dt-event-id` (id outbox, UUIDv7, khoá chống trùng), `dt-event-type`, `dt-aggregate`, `dt-schema` (tên proto), `dt-occurred-at` (RFC 3339 ms), `dt-seq` + `dt-seq-src` (seq outbox và schema nguồn; chỉ so được trong cùng nguồn), `traceparent`, `tracestate`. Schema chỉ thêm trường trong `v1` (`buf breaking` theo `main`); đổi phá vỡ cần message mới và topic `.v2`.
- **Consumer** (`platform/kafkax`, franz-go): các bản ghi của một partition xử lý tuần tự theo offset; handler chạy hiệu ứng trong một tx PG (kèm dòng `inbox` hoặc version guard), offset commit **sau** khi tx commit. Chết giữa hai bước → nhận lại, handler phải idempotent.
- **Lỗi:** thử 5 lần trên cùng partition (chờ 100 ms, 500 ms, 2 s, 5 s, ±20 %), nên các bản ghi sau của key đó chờ (giữ thứ tự theo key). Sau lần thứ 5: group có DLQ ghi sang `dticket.dlq.<group>.v1` (log `alert=P1`, `dticket_kafka_dlq_total`) rồi đi tiếp; group chặn thử lại mỗi 10 s mãi mãi, `dticket_kafka_consumer_blocked{group}=1`. `kafkax.ErrPermanent` (không giải mã được, schema lạ) bỏ qua các lần thử. Phát lại DLQ: `cmd/kafkatopics dlq-replay -group <g> [-offset N]` (`ops/runbooks/dlq-replay.md`).
- **Lần chạy đầu của group** (chưa có offset): đọc từ đầu topic; riêng `waitingroom.orders` từ `now − WR_ORDER_EVENTS_LOOKBACK`. Offset đã commit luôn được ưu tiên.

### 16.3 Khách hàng: identity → commerce

1. Mọi lần ghi dòng `customer` (đăng ký, hồ sơ, khoá, mở khoá) tăng `customer.state_version` và ghi `identity.customer.state` (snapshot) trong cùng tx, sau khoá dòng.
2. Consumer `commerce.customer-projection` (chặn khi lỗi) upsert `commerce.customer_proj` khi `version` mới hơn. Đường mua đọc projection (mục 1 bước 8); `risk` hiện tên khách bằng `JOIN customer_proj`.
3. Token mang claim `cv` = version lúc cấp. Projection cũ hơn `cv` → fallback gRPC. Token cấp **trước** khi khoá giữ `cv` cũ nên không ép fallback; lệnh khoá được giữ bởi BuyerAuth trong khoảng trễ relay (< 1 s): marker Redis `id:blocked:{cid}` do identity đặt khi khoá, tập locked (commerce đọc từ `customer_proj`; queue gọi `CustomerAdminService/ListLockedCustomers` mỗi 2 s, lỗi giữ tập cũ). Identity không cấp token mới cho khách bị khoá.
4. Chặn / mở khách (trang phòng chờ, nút "Chặn khách" của cờ rủi ro) gọi `CustomerAdminService.BlockCustomer` / `UnblockCustomer` (6 s, không retry tự động; identity không trả lời → 503, không gì đổi). Mở khoá trả về trạng thái trước khi khoá (lịch sử `CUSTOMER_BLOCK` trong `identity.audit_log`).
5. Khách có từ trước: migration `identity/00002` ghi một sự kiện trạng thái cho mỗi khách khi deploy (lô 1000, không tăng version, chạy lại vô hại); `cmd/identity -backfill-customer-state` để chạy tay.

### 16.4 Sự kiện: catalog → commerce

1. **Lệnh bán** (ngừng bán, mở lại, huỷ sự kiện, huỷ suất): xem [architecture.md](architecture.md#nhất-quán-ngừng-bán-và-huỷ). Job `orders.cancel_show` (mục 8) do lệnh huỷ xếp.
2. **Snapshot mô tả:** mỗi lần admin ghi event / show / loại vé, catalog tăng `event.state_version` và ghi `catalog.event.state` (snapshot đầy đủ, gồm định nghĩa loại vé, `initialCapacity` / `inventoryBuckets`, địa chỉ = tên tỉnh/thành của venue) trong cùng tx. Sau commit, route admin đẩy ngay snapshot sang commerce (`SaleControlService/ApplyEventState`, 6 s) rồi mới trả lời; consumer `commerce.catalog-projection` áp lại sau (no-op `already_applied`). Đẩy lỗi → 2xx kèm `details.propagation = "pending"` (route 204 không mang được trường này), WARN. Không tìm thấy dòng (loại vé tạo trong lúc chờ) → đẩy lại đồng bộ.
3. **Hai bên ghi, hai loại cột** (`orders/saleproj`): `ApplyEventState` chỉ ghi cột mô tả; cờ ngừng bán, huỷ sự kiện và `sale_show` `CANCELLED` chỉ do `SaleStateService` ghi. Ngoại lệ (ruling Task 9): snapshot được điền cột trạng thái bán khi nó tạo dòng mới hoặc cột còn NULL (sự kiện ngừng / huỷ trước khi tách không có nguồn khác); không bao giờ ghi đè giá trị một lệnh đã ghi, `CANCELLED` không quay lại. Dòng giữ chỗ (version 0 / trạng thái NULL) không bán được.
4. **Drift:** job `catalog.projection.drift` (catalog, 60 s, lease) so version, đẩy lại snapshot đã commit của sự kiện trễ (tự chữa các `pending`), xuất `dticket_projection_drift`. Job cũng so **trạng thái bán** (`GetAppliedVersions` trả `sale_stopped`, `cancelled`, `cancelled_show_ids`) với dòng của catalog: lệnh bán không tăng version, nên lệnh commerce đã commit mà tx của catalog không chạy (catalog chết giữa hai tx) chỉ thấy được ở đây. Lệch → log `alert=P1`; commerce là nguồn đúng nên catalog hội tụ theo (dưới `saleLock`, đọc lại commerce, ghi dòng + fact + audit actor nil-uuid `reconciledFrom=commerce` + snapshot như route admin, rồi đẩy). Chiều ngược (catalog đã huỷ / ngừng mà commerce chưa) không bao giờ tự sửa (bắt commerce huỷ = hoàn tiền): còn trong `dticket_projection_sale_state_drift`. Tx của catalog sau lệnh chạy tách khỏi request (`context.WithoutCancel` + 6 s), nên client ngắt kết nối không còn cắt nó. Runbook: `ops/runbooks/projection-rebuild.md`.
5. **Tồn kho tách khỏi catalog** (GO-API-88): catalog giữ **định nghĩa** loại vé (`catalog.ticket_type`: mã, tên, giá, kiểu, khu, trạng thái, thời gian bán, giới hạn mỗi đơn), commerce giữ **tồn kho** (`commerce.ticket_type` = dòng tồn kho cùng id, có bản sao cột định nghĩa do projection cập nhật; `ticket_type_bucket`, `show_seat`, `show_section`). Dòng tồn kho của loại vé mới do projection tạo khi thấy lần đầu. Backoffice gọi `InventoryAdminService` / `ReportService`:
   - sức chứa / số ngăn: `SetCapacity` chạy **trước** tx của catalog (khoá `sale_event` → `sale_show` FOR UPDATE, chờ hold đang chạy, 5 s → `503 ADMIN_BUSY_RETRY`, `Retry-After: 2`; `409 CAPACITY_BELOW_COMMITTED` giữ nguyên `details`); định nghĩa của catalog ghi theo sức chứa mới sau đó;
   - xoá loại vé: `DeleteTicketType` trước (commerce kiểm trạng thái), rồi xoá định nghĩa;
   - tạo / gán ghế: `MaterializeSeats` nhận layout + `show_section` + view box; `AssignSeats`;
   - đổi sơ đồ: `CountCommittedSeatsByVenue` → `SEATMAP_IN_USE`;
   - số liệu trang admin: `GetInventory`, `GetEventSales`; lỗi → trang vẫn trả, `degraded: true`, số liệu `null`.
   Lệnh commerce xong mà tx catalog lỗi → lặp lại thao tác (idempotent).
6. **Số vé còn lại công khai:** commerce đăng `inventory.availability` mỗi 500 ms (lease `inventory.availability`, chỉ suất có `ticket_type` / bucket / `show_seat` đổi `updated_at`, nhìn lại 10 s) lên topic compact; `catalog.availability` ghi `catalog.availability_proj` (giữ `as_of` mới nhất), trang sự kiện đọc ở đó (trễ ≤ ~1 s; `AVAILABILITY_SOURCE=projection`). `GET /v1/shows/{id}/seats` thuộc commerce.
7. **Sự kiện → ticketing** (fix wave sau GO-API-104): consumer `ticketing.show-schedule` (chặn, không DLQ; trong `tickets.Run`, chạy ở `cmd/ticketing`) upsert `ticketing.show_schedule(show_id, event_id, starts_at, version)` cho mỗi suất của snapshot, chỉ khi `version` mới hơn. Lần chạy đầu đọc topic compact từ đầu nên mọi suất catalog biết đều có dòng. Không khoá dòng nghiệp vụ nào của ticketing (chỉ một UPSERT), nên không chen vào thứ tự khoá `order_state → ticket → checkin_scan`.

### 16.5 Phòng chờ ↔ commerce

1. **Đơn → phòng chờ** (GO-API-90): consumer `waitingroom.orders` (mọi tiến trình controller): `order.paid` có `admissionJti` → kết thúc đúng admission đó trong hàng của phiên nó (`release_active.lua`: `rv:{jti}`, `ZREM active`, entry `USED_UP`; PG `released_at` + `revoked_at`; GO-API-106), không jti → admission của khách trong `main`, chỉ trả suất (không `rv`, không `revoked_at`); `order.created/paid/cancelled/expired` → `waitingroom.carried_order` (khách đang checkout không qua phòng chờ; trạng thái cuối là bia mộ, dọn sau 8 ngày). `order.created` mang `eventId`, `admissionJti`, `holdExpiresAt`. Nhả sau khi trả tiền: 0,4–1,7 s. Group `waitingroom.availability` ghi `waitingroom.event_availability`, nguồn của `status.events` (nhãn AVAILABLE / LOW / SOLD_OUT như bản đọc bảng).
2. **Phiên → commerce** (GO-API-91): trigger của `waitingroom/00003` ghi `waitingroom.session.state` vào `waitingroom.outbox` mỗi lần ghi phiên làm đổi thứ guard đọc (trạng thái, `prequeue_at`, `opens_at`, `closes_at`, epoch, hold budget / rate, …; version tăng theo thứ tự commit), và `waitingroom.customer.revoked` / `admission.revoked` mỗi lượt thu hồi, trong tx ghi đó, dưới khoá dòng phiên. Queue-controller relay. Commerce `commerce.wr-projection` ghi `wr_queue` (một dòng mỗi queue, áp khi `(epoch, version)` lớn hơn) và `wr_revocation` (dọn sau 8 ngày khi phiên không còn sống, job `guard.revocation.cleanup`).
3. **Guard đọc projection** (`GUARD_QUEUE_SOURCE=projection`): Resolve (sự kiện có cổng không, chưa mở → `QUEUE_NOT_OPEN`) và fallback khi Redis chết (phiên sống, epoch, hold budget / rate, danh sách thu hồi). Trễ đo được ≤ 1 s + cache 1 s (`TestProjectionLagBound`). **Không bao giờ mở cửa vì projection chậm:** `wr_queue` không có phiên sống của sự kiện → đọc thêm cfg Redis `wr:{eventId}:cfg` và dấu `armed` (một round trip, chỉ khi làm mới cache 1 s); cfg / dấu chỉ một phiên mà projection chưa thấy kết thúc → gác như khi đọc bảng (`ADMISSION_REQUIRED`, 503 lúc mở…), WARN + `dticket_guard_gate_from_cfg_total`. Redis sống thì guard vẫn quyết theo Redis như trước; Redis chết thì chỉ còn projection.
4. **Sự kiện → phòng chờ:** consumer `waitingroom.event-state` (chặn) ghi `waitingroom.event_state` (trạng thái, giờ mở bán sớm nhất của các suất chưa huỷ, version) cho công tắc cổng (mục 15.8), và tự kết thúc phiên khi sự kiện `CANCELLED` / `ENDED`.

### 16.6 Log sự kiện và audit (GO-API-131, ngoài đường mua)

1. **Audit:** commerce, queue-http và identity gọi `platform/auditlog` `Emit` (request HTTP của route quan trọng, lần gọi / callback cổng thanh toán, từ chối / cờ chống lạm dụng). `Emit` chỉ đẩy vào hàng đợi trong bộ nhớ (10 000), goroutine riêng ghi thẳng Kafka `dticket.log.audit.v1` (client riêng, `acks=1`, không qua outbox); đầy hoặc Kafka chết → bỏ bản ghi, đếm `dticket_auditlog_dropped_total`. Mất được theo thiết kế; `AUDITLOG_ENABLED` tắt mặc định ở production (operations.md).
2. **Eventlog:** group `eventlog` đọc 10 topic domain + topic audit, gộp batch (20 000 bản ghi / 32 MiB / 1 s), insert ClickHouse `eventlog.events`, **commit offset sau insert**; insert lỗi → thử lại mãi, không commit. Bản ghi không giải mã được → `eventlog.rejected`. Trùng do giao lại gộp theo `(topic, partition, offset)` ([data-model.md](data-model.md#clickhouse-eventlog-go-api-131)).
3. **Đọc:** `GET /v1/admin/trace` (trang admin `#/trace`) truy theo id đơn, khách, vé, lượt thanh toán, request. Chỉ để truy vết, không đối soát tiền.
