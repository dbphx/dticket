# 02 — Đơn hàng, thanh toán, mã giảm giá, hoàn tiền, hoá đơn điện tử

> Ngày: 2026-11-15 · Trạng thái: bản nháp chờ duyệt; đã triển khai một phần trên Go (ghi 2026-12-06), xem [`docs/system/`](../../../system/README.md), code thắng khi lệch
> Tài liệu nền: `../2026-11-15-dticket-design.md` (gọi tắt **master**). Khi mâu thuẫn, master thắng.
> Module: `orders`, `payments`, `promotions` (+ `refunds`, `invoicing` là sub-module của `payments`/`orders`).
> Phụ thuộc: `inventory` / `waiting-room` (xem `01-catalog-inventory.md`), `tickets` (`03-tickets-checkin.md`), outbox + quan sát hệ thống (`05-platform-nfr.md`).

---

## 0. Phạm vi, phân giai đoạn, nguyên tắc

| Hạng mục | Giai đoạn |
|---|---|
| Đơn hàng, máy trạng thái, tính giá, idempotency | P1 |
| VNPay, MoMo, IPN, polling query, đối soát hằng ngày | P1 |
| Mã giảm giá `PERCENT`, `FIXED`, giới hạn tổng, 1 mã/đơn | P1 |
| Hoàn tiền **tự động do hệ thống** (thanh toán muộn không còn chỗ, thanh toán trùng) qua API cổng | P1 (bắt buộc để không vi phạm anti-goal "trừ tiền mà không có vé") |
| Hoàn tiền do admin (toàn phần/một phần), hoàn hàng loạt khi huỷ suất, chuyển khoản thủ công | P3 |
| Mã giảm giá `BUY_N_GET_M`, giới hạn theo khách, sinh mã hàng loạt | P3 |
| ZaloPay, hoá đơn điện tử | P3 |

Nguyên tắc:
1. **IPN / query server-to-server là nguồn sự thật** về kết quả thanh toán. Return URL chỉ để hiển thị và kích hoạt query sớm.
2. Mọi đường thay đổi trạng thái thanh toán đi qua **một hàm duy nhất** `PaymentResultProcessor.apply()` (§4.1) — IPN, polling, đối soát, return URL đều gọi hàm này.
3. **Thứ tự khoá cố định** (master §5.6): `orders` → `payment_attempt` → [khối `inventory`: `customer_show_quota` → `hold` → `ticket_type`/`ticket_type_bucket` → `show_seat`] → `promotion` → `promo_code` → `promo_customer_usage`. Không đường nào khoá ngược thứ tự này. Đường nóng `lock_timeout = 2s` → `503 INVENTORY_BUSY` (retryable).
4. Tiền: `bigint` VND (D12). Trong TypeScript dùng `bigint` ở `packages/domain` (tích `amount * bps` có thể vượt `2^53`).
5. Một đơn = **một suất diễn (`show_id`)** = **một hold**. Đơn không trộn nhiều suất.

---

## 1. Mô hình dữ liệu

Quy ước chung (master §4): `id uuid` UUIDv7, `created_at`, `updated_at timestamptz not null default now()` — không lặp lại bên dưới. Enum viết bằng Postgres `CREATE TYPE` (Prisma enum).

### 1.1 Enum

```sql
CREATE TYPE order_status   AS ENUM ('PENDING_PAYMENT','PAID','FULFILLED','EXPIRED','CANCELLED',
                                    'PARTIALLY_REFUNDED','REFUNDED');
CREATE TYPE payment_provider AS ENUM ('VNPAY','MOMO','ZALOPAY','FREE','OFFLINE'); -- OFFLINE: tiền mặt/POS tại quầy (box_office, P3)
CREATE TYPE order_channel  AS ENUM ('web','admin_comp','box_office');
CREATE TYPE attempt_status AS ENUM ('CREATED','PENDING','SUCCEEDED','FAILED','EXPIRED','AMOUNT_MISMATCH');
CREATE TYPE refund_kind    AS ENUM ('CUSTOMER','EVENT_CANCELLED','LATE_PAYMENT','DUPLICATE_PAYMENT','AMOUNT_MISMATCH');
CREATE TYPE refund_status  AS ENUM ('REQUESTED','APPROVED','PROCESSING','SUCCEEDED','FAILED',
                                    'MANUAL_REQUIRED','REJECTED');
CREATE TYPE refund_method  AS ENUM ('PROVIDER_API','BANK_TRANSFER');
CREATE TYPE promo_type     AS ENUM ('PERCENT','FIXED','BUY_N_GET_M');
CREATE TYPE promo_scope    AS ENUM ('ALL','EVENT','SHOW','TICKET_TYPE');
```

### 1.2 `orders` (module `orders`)

| Cột | Kiểu | Ràng buộc / ghi chú |
|---|---|---|
| `code` | `text` | `UNIQUE`. Mã người đọc được: `DT` + `yymmdd` + 6 ký tự Crockford base32, vd `DT261115K7M9QX` |
| `customer_id` | `uuid` | `NOT NULL` |
| `event_id`, `show_id` | `uuid` | `NOT NULL` (một suất/đơn) |
| `status` | `order_status` | `NOT NULL DEFAULT 'PENDING_PAYMENT'` |
| `hold_id` | `uuid` | null sau khi giải phóng; FK logic sang `inventory.hold` |
| `currency` | `char(3)` | `DEFAULT 'VND' CHECK (currency='VND')` |
| `subtotal_amount` | `bigint` | tổng giá vé niêm yết |
| `discount_amount` | `bigint` | `CHECK (discount_amount BETWEEN 0 AND subtotal_amount)` |
| `service_fee_amount` | `bigint` | `>= 0` |
| `payment_fee_amount` | `bigint` | `>= 0`, phụ thuộc phương thức; cập nhật khi tạo attempt, chốt theo attempt thành công |
| `total_amount` | `bigint` | `CHECK (total_amount = subtotal_amount - discount_amount + service_fee_amount + payment_fee_amount)` |
| `refunded_amount` | `bigint` | `DEFAULT 0 CHECK (refunded_amount BETWEEN 0 AND total_amount)`; chỉ tính refund `kind IN ('CUSTOMER','EVENT_CANCELLED')` |
| `promo_code_id` | `uuid` | null; FK `promo_code` |
| `pricing_locked` | `boolean` | `DEFAULT false`; `true` khi đã tạo attempt đầu tiên (§2.3) |
| `pricing_snapshot` | `jsonb` | `NOT NULL` — cấu hình phí, phiên bản quy tắc, chi tiết phân bổ |
| `paid_attempt_id` | `uuid` | null; FK `payment_attempt` |
| `buyer_name`, `buyer_email`, `buyer_phone` | `text` | snapshot lúc đặt |
| `invoice_request` | `jsonb` | null; thông tin xuất hoá đơn (§7) |
| `expires_at` | `timestamptz` | bản sao `hold.expires_at` (để hiển thị/truy vấn; server quyết định hết hạn qua `inventory`) |
| `paid_at`, `fulfilled_at`, `expired_at`, `cancelled_at` | `timestamptz` | null |
| `channel` | `order_channel` | `NOT NULL DEFAULT 'web'` (master §4). `web`: khách tự mua; `admin_comp`: vé mời do admin tạo, `total_amount = 0`, attempt `FREE`, quyền `orders.comp`; `box_office`: bán tại quầy, attempt `OFFLINE` do nhân viên xác nhận (P3) |
| `attribution` | `jsonb` | null; ghi **một lần lúc tạo đơn**, không sửa: `{utmSource, utmMedium, utmCampaign, utmTerm, utmContent, referrer, landingPath}`; FE gửi (xem `04-frontend-apps.md`), server cắt mỗi trường ≤ 256 ký tự, tổng ≤ 2 KB, bỏ khoá lạ. Dữ liệu tham khảo cho báo cáo, không dùng cho logic nghiệp vụ |
| `version` | `int` | `DEFAULT 0`, tăng mỗi lần chuyển trạng thái |

Index:
```sql
CREATE INDEX orders_customer_created ON orders (customer_id, created_at DESC);
CREATE INDEX orders_show_status      ON orders (show_id, status);
CREATE INDEX orders_pending_expiry   ON orders (expires_at) WHERE status = 'PENDING_PAYMENT';
CREATE INDEX orders_paid_at          ON orders (paid_at) WHERE paid_at IS NOT NULL;
CREATE INDEX orders_channel_paid     ON orders (channel, paid_at) WHERE paid_at IS NOT NULL;
```

### 1.3 `order_item`

| Cột | Kiểu | Ghi chú |
|---|---|---|
| `order_id` | `uuid` | `NOT NULL` FK `orders ON DELETE RESTRICT` |
| `ticket_type_id` | `uuid` | `NOT NULL` |
| `show_seat_id` | `uuid` | null với vé GA |
| `seat_label` | `text` | snapshot, vd `"A-12"` |
| `unit_price` | `bigint` | `>= 0`, snapshot giá lúc đặt |
| `discount_amount` | `bigint` | phần giảm giá phân bổ cho item (§2.2), `<= unit_price` |
| `service_fee_amount` | `bigint` | `>= 0` |
| `refunded_amount` | `bigint` | `DEFAULT 0` |
| `status` | `text` | `'ACTIVE' | 'REFUND_PENDING' | 'REFUNDED'` |

```sql
CREATE UNIQUE INDEX order_item_seat_uq ON order_item (order_id, show_seat_id) WHERE show_seat_id IS NOT NULL;
CREATE INDEX order_item_order ON order_item (order_id);
```
Bất biến: `SUM(item.discount_amount) = orders.discount_amount`, `SUM(item.service_fee_amount) = orders.service_fee_amount` (kiểm trong service + test, không dùng trigger).

### 1.4 `order_status_history` (append-only)

| Cột | Kiểu | Ghi chú |
|---|---|---|
| `order_id` | `uuid` | FK |
| `from_status` | `order_status` | null cho bản ghi tạo |
| `to_status` | `order_status` | |
| `reason` | `text` | vd `HOLD_EXPIRED`, `IPN_SUCCESS`, `QUERY_SUCCESS`, `LATE_PAYMENT_REHELD`, `CUSTOMER_CANCEL`, `REFUND_SUCCEEDED` |
| `actor_type` | `text` | `SYSTEM | CUSTOMER | STAFF | PROVIDER` |
| `actor_id` | `uuid` | null |
| `metadata` | `jsonb` | vd `{attemptId, providerTxnId}` |

Index `(order_id, created_at)`. Không có `updated_at`.

### 1.5 `payment_method_config` (cấu hình, module `payments`)

| Cột | Kiểu | Ghi chú |
|---|---|---|
| `method` | `text` | PK logic: `VNPAY_QR`, `VNPAY_ATM`, `VNPAY_INTL_CARD`, `MOMO_WALLET`, `MOMO_ATM`, `MOMO_CARD`, `ZALOPAY_WALLET` |
| `provider` | `payment_provider` | |
| `enabled` | `boolean` | |
| `fee_bps` | `int` | phí cổng (basis point, 1 bps = 0,01%) |
| `fee_fixed` | `bigint` | phí cố định VND/giao dịch |
| `min_amount`, `max_amount` | `bigint` | giới hạn giao dịch của cổng (**cần xác minh với tài liệu cổng / hợp đồng**) |
| `sort_order` | `int` | |

Việc **cộng phí thanh toán vào khách hay không** là cờ theo sự kiện (master §9.4): `event.fee_policy.passPaymentFee`. Phí dịch vụ: `event.fee_policy.serviceFee = { type: 'PER_TICKET_FIXED' | 'PERCENT', value, maxPerTicket? }`. Hai trường này lưu ở `catalog` (`01-catalog-inventory.md` sở hữu bảng `event`); spec này chỉ định nghĩa hình dạng dữ liệu (xem §10).

### 1.6 `payment_attempt`

| Cột | Kiểu | Ghi chú |
|---|---|---|
| `order_id` | `uuid` | FK |
| `seq` | `int` | 1,2,3… trong đơn; `UNIQUE (order_id, seq)` |
| `provider` | `payment_provider` | |
| `method` | `text` | FK logic `payment_method_config.method` |
| `provider_ref` | `text` | mã ta gửi cổng (`vnp_TxnRef` / MoMo `orderId` / ZaloPay `app_trans_id`); adapter sinh |
| `provider_request_id` | `text` | MoMo `requestId`, null với cổng khác |
| `provider_txn_id` | `text` | `vnp_TransactionNo` / MoMo `transId` / `zp_trans_id`; null đến khi có kết quả |
| `amount` | `bigint` | **số tiền phải nhận**, so khớp với IPN; `> 0` (trừ `FREE` = 0) |
| `payment_fee_amount` | `bigint` | phí tính cho khách trong `amount` |
| `provider_fee_estimate` | `bigint` | phí cổng ước tính (để báo cáo kể cả khi ban tổ chức chịu) |
| `pricing_snapshot` | `jsonb` | bản sao breakdown giá tại thời điểm tạo attempt |
| `status` | `attempt_status` | |
| `result_code`, `result_message` | `text` | mã gốc từ cổng |
| `result_source` | `text` | `IPN | QUERY | RECONCILIATION | RETURN_QUERY` |
| `pay_url` | `text` | URL redirect / deeplink |
| `provider_created_at` | `timestamptz` | thời gian gửi sang cổng (VNPay `vnp_CreateDate` — cần cho `querydr`) |
| `expires_at` | `timestamptz` | hạn trang thanh toán của cổng |
| `succeeded_at`, `failed_at` | `timestamptz` | |
| `query_count` | `int` | `DEFAULT 0` |
| `last_queried_at` | `timestamptz` | |
| `pending_code` | `text` | mã của câu trả lời pending gần nhất (R2, 07 §7) |
| `client_ip`, `user_agent` | `text` | VNPay yêu cầu `vnp_IpAddr`; chống gian lận |

```sql
CREATE UNIQUE INDEX pa_provider_ref_uq ON payment_attempt (provider, provider_ref);
CREATE UNIQUE INDEX pa_provider_txn_uq ON payment_attempt (provider, provider_txn_id) WHERE provider_txn_id IS NOT NULL;
CREATE INDEX pa_pending ON payment_attempt (created_at) WHERE status IN ('CREATED','PENDING');
CREATE INDEX pa_order ON payment_attempt (order_id);
```

Chuyển trạng thái attempt: `CREATED → PENDING` (đã có `pay_url`) → `SUCCEEDED | FAILED | EXPIRED | AMOUNT_MISMATCH`. Ngoại lệ có chủ đích: `FAILED|EXPIRED → SUCCEEDED` khi query/đối soát chứng minh tiền đã vào (tiền thật thắng trạng thái ta suy đoán). `SUCCEEDED` là trạng thái cuối, không bao giờ đổi.

### 1.7 `payment_callback_log` (append-only, giữ 2 năm)

| Cột | Kiểu | Ghi chú |
|---|---|---|
| `provider` | `payment_provider` | |
| `channel` | `text` | `IPN | RETURN | QUERY_RESPONSE | REFUND_RESPONSE` |
| `provider_ref` | `text` | null nếu không parse được |
| `payload` | `jsonb` | nguyên văn (query string hoặc body) |
| `signature_valid` | `boolean` | |
| `outcome` | `text` | `APPLIED | DUPLICATE | REJECTED_SIGNATURE | AMOUNT_MISMATCH | NOT_FOUND | ERROR` |
| `response_body` | `text` | phản hồi ta trả cổng |
| `received_at` | `timestamptz` | |
| `remote_ip` | `inet` | |

Index `(provider, provider_ref, received_at)`. Ghi log **ngoài** transaction nghiệp vụ (log vẫn còn khi tx rollback).

### 1.8 `payment_incident`

`order_id uuid null`, `attempt_id uuid null`, `type text` (`LATE_PAYMENT_NO_INVENTORY | DUPLICATE_PAYMENT | AMOUNT_MISMATCH | SIGNATURE_FAILURE_BURST | RECON_DIFF | REFUND_FAILED`), `status text` (`OPEN | RESOLVED`), `details jsonb`, `resolved_by uuid`, `resolved_at`. Index `(status, created_at)`. Mỗi incident mới phát cảnh báo (kênh cảnh báo ở `05-platform-nfr.md`).

### 1.9 `refund`, `refund_item`, `refund_batch`

`refund`:

| Cột | Kiểu | Ghi chú |
|---|---|---|
| `order_id` | `uuid` | FK |
| `payment_attempt_id` | `uuid` | attempt nguồn tiền (bắt buộc; với `DUPLICATE_PAYMENT` là attempt bị trùng) |
| `batch_id` | `uuid` | null; FK `refund_batch` |
| `kind` | `refund_kind` | |
| `status` | `refund_status` | |
| `method` | `refund_method` | |
| `amount` | `bigint` | `> 0`, số tiền trả khách |
| `fee_retained_amount` | `bigint` | phí giữ lại theo chính sách (§6.4) |
| `reason` | `text` | |
| `provider_refund_ref` | `text` | mã yêu cầu hoàn ta gửi cổng; `UNIQUE (provider_refund_ref)` |
| `provider_refund_txn_id` | `text` | |
| `bank_account` | `bytea` | null; JSON `{bankCode, accountNo, accountName}` mã hoá ứng dụng (KMS), chỉ cho `BANK_TRANSFER` |
| `transfer_proof_key` | `text` | S3 key chứng từ chuyển khoản |
| `source` | `text` | `CUSTOMER_REQUEST` (khách tự gửi yêu cầu) / `ADMIN` / `SYSTEM` — quyết định áp cut-off (§6.1) |
| `requested_by`, `approved_by`, `completed_by` | `uuid` | null với hệ thống; `requested_by` là `customer_id` khi `source='CUSTOMER_REQUEST'`; `CHECK (approved_by IS NULL OR approved_by <> requested_by)` |
| `approved_at`, `completed_at` | `timestamptz` | |
| `attempt_count` | `int` | số lần gọi API cổng |
| `failure_reason` | `text` | |

```sql
CREATE INDEX refund_order ON refund (order_id);
CREATE INDEX refund_status_idx ON refund (status, created_at) WHERE status IN ('APPROVED','PROCESSING','FAILED','MANUAL_REQUIRED');
-- Chống hoàn tự động 2 lần cho cùng một attempt:
CREATE UNIQUE INDEX refund_auto_uq ON refund (payment_attempt_id)
  WHERE kind IN ('LATE_PAYMENT','DUPLICATE_PAYMENT','AMOUNT_MISMATCH') AND status <> 'REJECTED';
```

`refund_item`: `refund_id`, `order_item_id`, `amount bigint` (`UNIQUE (refund_id, order_item_id)`). Có `refund_item` khi refund gắn với vé cụ thể (CUSTOMER, EVENT_CANCELLED); không có với hoàn tiền trùng/muộn.

`refund_batch`: `show_id`, `trigger text` (`SHOW_CANCELLED | MANUAL`), `status text` (`RUNNING | COMPLETED | COMPLETED_WITH_ERRORS`), `total_orders int`, `succeeded int`, `failed int`, `created_by`.

### 1.10 `promotion`, `promotion_scope`, `promo_code`, `promo_redemption`, `promo_customer_usage`

`promotion`:

| Cột | Kiểu | Ghi chú |
|---|---|---|
| `name` | `text` | |
| `type` | `promo_type` | |
| `percent_bps` | `int` | `PERCENT`: 1–10000 |
| `fixed_amount` | `bigint` | `FIXED`: > 0 |
| `buy_n`, `get_m` | `int` | `BUY_N_GET_M`: mua N tặng M (M vé rẻ nhất miễn phí) |
| `max_discount_amount` | `bigint` | null = không trần (áp cho `PERCENT`) |
| `min_eligible_amount` | `bigint` | `DEFAULT 0` |
| `min_eligible_qty` | `int` | `DEFAULT 1` |
| `starts_at`, `ends_at` | `timestamptz` | `CHECK (ends_at > starts_at)` |
| `usage_limit_total` | `int` | null = không giới hạn |
| `usage_limit_per_customer` | `int` | null = không giới hạn |
| `used_count` | `int` | `DEFAULT 0`; đếm RESERVED + CONFIRMED |
| `status` | `text` | `DRAFT | ACTIVE | PAUSED | ARCHIVED` |
| `stackable` | `boolean` | `DEFAULT false` — dự trữ, P1–P3 luôn 1 mã/đơn |

`CHECK` theo type (vd `type='PERCENT' ⇒ percent_bps IS NOT NULL`), `CHECK (usage_limit_total IS NULL OR used_count <= usage_limit_total + overflow_allowance)` — **không** đặt CHECK cứng vì trường hợp thanh toán muộn (§4.4) được phép vượt; bất biến kiểm bằng điều kiện UPDATE.

`promotion_scope`: `promotion_id`, `scope promo_scope`, `scope_id uuid null` (null khi `ALL`); `UNIQUE (promotion_id, scope, scope_id)`. Một vé đủ điều kiện nếu khớp **bất kỳ** dòng scope nào (event của nó, show của nó, hoặc ticket_type của nó).

`promo_code`: `promotion_id`, `code text` (chuẩn hoá `upper(trim)`, `[A-Z0-9_-]{4,32}`), `UNIQUE (code)`, `usage_limit int null` (mã dùng 1 lần: 1), `used_count int DEFAULT 0`, `status text` (`ACTIVE | DISABLED`).

`promo_redemption`: `promotion_id`, `promo_code_id`, `order_id UNIQUE`, `customer_id`, `status text` (`RESERVED | CONFIRMED | RELEASED`), `discount_amount bigint`, `over_limit boolean DEFAULT false`. Index `(promotion_id, status)`.

`promo_customer_usage`: PK `(promotion_id, customer_id)`, `count int NOT NULL`.

### 1.11 `idempotency_key`

| Cột | Kiểu | Ghi chú |
|---|---|---|
| `scope` | `text` | `customer:<uuid>` hoặc `staff:<uuid>` |
| `key` | `text` | giá trị header `Idempotency-Key` (UUID khuyến nghị, ≤ 64 ký tự) |
| `route` | `text` | vd `POST /v1/me/orders` |
| `request_hash` | `bytea` | SHA-256 của body chuẩn hoá |
| `status` | `text` | `IN_PROGRESS | COMPLETED` |
| `response_status` | `int` | |
| `response_body` | `jsonb` | |
| `locked_until` | `timestamptz` | `now() + 30s`; quá hạn coi như request chết, cho phép chạy lại |
| `expires_at` | `timestamptz` | `created_at + 24h` (master §6) |

PK `(scope, key)`; index `(expires_at)` cho job dọn mỗi giờ.

Thuật toán (interceptor NestJS):
1. `INSERT ... ON CONFLICT (scope,key) DO NOTHING RETURNING` với `IN_PROGRESS`.
2. Nếu conflict: đọc dòng. `request_hash` khác → `422 IDEMPOTENCY_KEY_REUSED`. `COMPLETED` → trả nguyên `response_status/body`. `IN_PROGRESS` và `locked_until > now()` → `409 IDEMPOTENCY_IN_PROGRESS` (client thử lại sau `Retry-After: 1`). Quá hạn khoá → chiếm lại bằng `UPDATE ... WHERE locked_until < now()`.
3. Xử lý xong: lưu response (cả lỗi nghiệp vụ 4xx; **không** lưu lỗi 5xx để client thử lại được).

Ghi chú: idempotency này bảo vệ API của ta. Exactly-once với cổng thanh toán dựa trên `UNIQUE (provider, provider_ref)` + khoá dòng (§4), không dựa vào bảng này.

### 1.12 Đối soát: `reconciliation_run`, `reconciliation_item`

> **Chưa làm (ghi 2026-12-06).** Không có hai bảng này, không nhận file settlement. Đã có: job `payments.reconcile` (QUERY_SWEEP D-1/D-2 + bất biến M1–M3, R1, R2; `internal/payments/reconcile.go`) và báo cáo chỉ đọc `GET /v1/admin/sales*` (GO-API-129). Xem [`docs/system/flows.md`](../../../system/flows.md) §9.

`reconciliation_run`: `provider`, `business_date date`, `source text` (`QUERY_SWEEP | SETTLEMENT_FILE`), `status text` (`RUNNING | DONE | FAILED`), `stats jsonb`, `file_key text null`; `UNIQUE (provider, business_date, source)`.

`reconciliation_item`: `run_id`, `provider_ref`, `provider_txn_id`, `our_status`, `provider_status`, `our_amount bigint`, `provider_amount bigint`, `kind text` (`MISSING_OURS | MISSING_PROVIDER | AMOUNT_DIFF | STATUS_DIFF`), `resolution text null`, `resolved_by`, `resolved_at`. Chỉ ghi dòng lệch (không ghi dòng khớp).

### 1.13 `e_invoice` (P3) — xem §7.

---

## 2. Tính giá

Hàm thuần trong `packages/domain/pricing` — không I/O, dùng `bigint`.

### 2.1 Chữ ký

```ts
type VND = bigint;

interface PricingInput {
  items: Array<{ key: string; ticketTypeId: string; showId: string; eventId: string; unitPrice: VND }>;
  serviceFee: { type: 'PER_TICKET_FIXED'; value: VND } | { type: 'PERCENT'; bps: number; maxPerTicket?: VND } | null;
  promotion: PromotionRule | null;           // đã được kiểm hiệu lực/thời gian ở service
  paymentMethod: { feeBps: number; feeFixed: VND; passToCustomer: boolean } | null; // null = chưa chọn
}

interface PricingResult {
  items: Array<{ key: string; unitPrice: VND; discount: VND; serviceFee: VND }>;
  subtotal: VND; discount: VND; serviceFee: VND; paymentFee: VND; total: VND;
  providerFeeEstimate: VND;
  rulesVersion: 'pricing@1';
}

function priceOrder(input: PricingInput): PricingResult;
```

### 2.2 Quy tắc

Ký hiệu `pct(x, bps) = (x * bps + 5000n) / 10000n` (chia nguyên `bigint` = floor; cộng 5000 ⇒ **làm tròn nửa lên** tới 1 VND). Không làm tròn tới 1.000 VND ở P1 (giá vé do ban tổ chức đặt đã tròn; phí làm tròn tới đồng). Nếu sau này cần tròn nghìn: chỉ áp cho phí, **làm tròn xuống** (có lợi cho khách) — ghi trong `rulesVersion` mới.

1. `subtotal = Σ unitPrice`.
2. **Item đủ điều kiện** = item khớp scope promotion. `eligibleSubtotal = Σ unitPrice(eligible)`. Không đạt `min_eligible_amount` / `min_eligible_qty` ⇒ lỗi `PROMO_MIN_NOT_MET` (service báo cho khách, không âm thầm bỏ mã).
3. Giảm giá (chỉ trên **giá vé**, không trên phí):
   - `PERCENT`: `d = min(pct(eligibleSubtotal, bps), max_discount_amount ?? ∞)`.
   - `FIXED`: `d = min(fixed_amount, eligibleSubtotal)`.
   - `BUY_N_GET_M`: sắp item đủ điều kiện theo `unitPrice` tăng dần (hoà thì theo `key`), `free = floor(q / (N+M)) * M`, `d = Σ unitPrice` của `free` item rẻ nhất; phân bổ thẳng cho chính các item đó.
4. **Phân bổ giảm giá** (PERCENT/FIXED) cho item đủ điều kiện theo tỉ lệ `unitPrice`, phương pháp **largest remainder**: `share_i = floor(d * p_i / eligibleSubtotal)`, phần dư `d - Σ share_i` chia mỗi item 1 VND theo phần dư lớn nhất (hoà: `key` tăng dần). Bảo đảm `Σ share_i = d`, `share_i ≤ unitPrice_i`. Phân bổ cần cho hoàn tiền một phần (§6.4) và hoá đơn.
5. Phí dịch vụ theo item, tính trên **giá sau giảm** `net_i = unitPrice_i − discount_i`:
   - `PER_TICKET_FIXED`: `fee_i = net_i > 0 ? value : 0` (vé miễn phí/100% giảm không thu phí).
   - `PERCENT`: `fee_i = min(pct(net_i, bps), maxPerTicket ?? ∞)`.
6. `base = subtotal − discount + serviceFee`.
7. Phí thanh toán: `providerFeeEstimate = base == 0 ? 0 : pct(base, feeBps) + feeFixed`. `paymentFee = passToCustomer ? providerFeeEstimate : 0`. (Phí tính trên `base`, không gộp vòng — xấp xỉ có chủ đích; sai số so với phí cổng thực tính trên `total` ≤ `pct(paymentFee, feeBps)`, vài chục đồng.)
8. `total = base + paymentFee`. Nếu `total == 0` ⇒ đơn **miễn phí**: bỏ qua cổng, attempt `provider='FREE'`, `amount=0`, chuyển `PAID` ngay (vẫn qua `PaymentResultProcessor`).
9. Phương thức có `total` ngoài `[min_amount, max_amount]` bị ẩn khỏi danh sách.

### 2.3 Thời điểm tính và khoá giá

| Thời điểm | Tính lại | Ghi chú |
|---|---|---|
| Tạo đơn | có (không có `paymentMethod`) | `paymentFee = 0` tạm |
| Áp/bỏ mã | có | chỉ khi `pricing_locked = false` |
| `GET payment-methods` | tính "nháp" cho từng phương thức | không ghi DB |
| Tạo attempt | có, với phương thức đã chọn | ghi `orders.payment_fee_amount/total_amount`, `pricing_locked = true`, snapshot vào attempt |
| Attempt thành công | không tính lại | **chép** `payment_fee_amount`, `total_amount` từ attempt thắng vào đơn |

Sau khi `pricing_locked`, item và mã giảm giá **không đổi được** (một attempt cũ có thể vẫn đang chờ ở cổng với số tiền cũ). Khách muốn đổi mã ⇒ huỷ đơn, đặt lại. Chỉ `paymentFee` thay đổi giữa các attempt (do đổi phương thức).

---

## 3. Luồng checkout

### 3.1 Sequence

```
Buyer(web)        api:orders        inventory(01)     promotions      api:payments      Provider        worker
  │ (đã đăng nhập + SĐT đã xác minh — D11, không có guest checkout)
  │ POST /v1/me/orders (Idempotency-Key, admissionToken, items|seats, promoCode?, attribution?)
  │──────────────►│
  │               │ ── trước tx, chỉ đọc (không khoá) ──
  │               │ orderId = uuidv7()
  │               │ đọc giá ticket_type / show_seat (catalog, chỉ đọc)
  │               │ [promoCode] promotions.validate(code, items, customer) ──►│ (§5.2, chỉ đọc)
  │               │ priceOrder(...) → bản giá nháp
  │               │ BEGIN
  │               │ createHold(tx, {orderId, showId, customerId, items?, seats?}) ─►│ (quota → hold → ticket_type → show_seat)
  │               │◄──────────── {holdId, expiresAt, items[{unitPrice,...}]} | SEAT_UNAVAILABLE / SOLD_OUT / ...
  │               │ unitPrice khác bản nháp? → priceOrder lại (hàm thuần, µs)
  │               │ INSERT orders(id=orderId, PENDING_PAYMENT, amounts), order_item, status_history
  │               │ [promoCode] promotions.reserve(tx, ...) ─────────────────►│ (§5.3, khoá promotion sau cùng)
  │               │ INSERT outbox order.created
  │               │ COMMIT
  │◄── 201 {order, pricing, expiresAt}
  │
  │ GET /v1/me/orders/{id}/payment-methods
  │◄── [{method, paymentFee, total}]
  │
  │ POST /v1/me/orders/{id}/payments {method} (Idempotency-Key)
  │──────────────────────────────────────────────────────────────────►│
  │                                                                   │ BEGIN; SELECT orders FOR UPDATE
  │                                                                   │ check PENDING_PAYMENT & now < expires_at - 30s
  │                                                                   │ priceOrder(method) → UPDATE orders; pricing_locked=true
  │                                                                   │ INSERT payment_attempt(CREATED, seq, provider_ref, amount)
  │                                                                   │ COMMIT
  │                                                                   │ provider.createPayment(attempt) ─►│ (VNPay: chỉ ký URL, không gọi mạng)
  │                                                                   │◄──── payUrl
  │                                                                   │ UPDATE attempt → PENDING, pay_url
  │                                                                   │ enqueue query jobs +2m,+5m,+15m ──────────────────►│
  │◄── 200 {attemptId, payUrl, amount, expiresAt} ───────────────────│
  │ redirect payUrl ─────────────────────────────────────────────────────────────────►│
  │                                                  (khách thanh toán trên trang cổng)│
  │                                                                   │◄── IPN (server-to-server)
  │                                                                   │ verify signature → PaymentResultProcessor.apply()
  │                                                                   │   BEGIN
  │                                                                   │   SELECT orders FOR UPDATE
  │                                                                   │   SELECT payment_attempt FOR UPDATE
  │                                                                   │   amount check; attempt → SUCCEEDED
  │                                                                   │   inventory.convertHoldToSold(holdId, tx)
  │                                                                   │   promotions.confirm(orderId, tx)
  │                                                                   │   orders → PAID (history, paid_attempt_id, paid_at)
  │                                                                   │   INSERT outbox order.paid
  │                                                                   │   COMMIT
  │                                                                   │── IPN response (VNPay RspCode 00 / MoMo 204) ─►│
  │◄── redirect returnUrl (web /checkout/result?...) ──────────────────────────────────│
  │ POST /v1/me/payments/return/{provider} {raw query}
  │                                                                   │ verify signature; nếu attempt vẫn PENDING → query ngay (timeout 3s)
  │◄── {orderStatus}  (PAID | PENDING → web poll GET order mỗi 2s, tối đa 60s)
  │                                                                                          outbox relay → order.paid
  │                                                                                          → tickets (03) phát vé → outbox tickets.issued
  │                                                                                          → orders consumer: PAID → FULFILLED
```

Ghi chú:
- Bước tạo hold và tạo đơn nằm **cùng một transaction**; `createHold` được gọi **trước** `INSERT orders` với `orderId` sinh sẵn (`hold.order_id NOT NULL UNIQUE`). Tính giá và kiểm mã (chỉ đọc) làm **trước** `BEGIN` để rút ngắn thời gian khoá dòng `ticket_type` nóng (master §5.6). Kiểm mã chỉ đọc có thể lạc quan sai: `reserve` trong tx vẫn có thể trả `PROMO_EXHAUSTED` ⇒ rollback cả tx (§5.3). Hợp đồng chi tiết ở `01-catalog-inventory.md` và §10.
- **Không có guest checkout** (D11): guard `BuyerVerifiedGuard` trên `POST /v1/me/orders` yêu cầu access token hợp lệ (`401 AUTH_REQUIRED`) và `customer.phone_verified_at IS NOT NULL` (`403 PHONE_NOT_VERIFIED`) — kiểm **trước** khi gọi `createHold`. `buyer_name/email/phone` snapshot từ hồ sơ `identity`; request chỉ được ghi đè `buyer.name`.
- `admissionToken` của phòng chờ được kiểm bởi guard của module `waiting-room` trước khi vào handler.
- Giới hạn vé/đơn và vé/tài khoản/suất (master §9.3) do `inventory`/`catalog` kiểm trong `createHold`.
- Không cho tạo attempt khi còn < 30 giây giữ chỗ (`HOLD_ABOUT_TO_EXPIRE`). Hạn trang cổng (`vnp_ExpireDate`, MoMo/ZaloPay tương ứng) đặt = `hold.expires_at` để hạn chế thanh toán muộn.
- `createPayment` gọi cổng **ngoài** transaction DB. Nếu gọi lỗi: attempt → `FAILED (result_code='CREATE_ERROR')`, trả `502 PAYMENT_PROVIDER_UNAVAILABLE`, khách chọn lại (client bỏ Idempotency-Key của lượt đó). Gửi lại **cùng** key khi attempt của key đã `FAILED` → `409 PAYMENT_ATTEMPT_FAILED` (không bao giờ 502 lặp vô hạn).

### 3.2 Máy trạng thái đơn (chi tiết hoá master §4)

| Từ | Sang | Kích hoạt | Điều kiện / tác dụng phụ |
|---|---|---|---|
| — | `PENDING_PAYMENT` | tạo đơn | hold OK |
| `PENDING_PAYMENT` | `PAID` | `PaymentResultProcessor` thành công | `convertHoldToSold`, promo confirm, outbox `order.paid` |
| `PENDING_PAYMENT` | `EXPIRED` | hold hết hạn | cùng tx với `releaseHold` (§3.3); promo release; outbox `order.expired` |
| `PENDING_PAYMENT` | `CANCELLED` | khách huỷ; hoặc ≥ 5 attempt `FAILED` liên tiếp | releaseHold, promo release; outbox `order.cancelled` |
| `EXPIRED` | `PAID` | thanh toán muộn, `reacquire` thành công (§4.4) | master §4 cho phép |
| `PAID` | `FULFILLED` | **chỉ** khi consume event `tickets.issued` từ `tickets` (master §4) | consumer idempotent (`WHERE status='PAID'`); `orders` không tự suy luận đã phát vé; outbox `order.fulfilled` |
| `PAID`/`FULFILLED`/`PARTIALLY_REFUNDED` | `PARTIALLY_REFUNDED` | refund `SUCCEEDED`, `refunded_amount < total_amount` | |
| `PAID`/`FULFILLED`/`PARTIALLY_REFUNDED` | `REFUNDED` | refund `SUCCEEDED`, `refunded_amount = total_amount` **hoặc** mọi item `REFUNDED` | |

Một attempt `FAILED` (khách huỷ trên trang cổng, thẻ bị từ chối) **không** làm đơn `CANCELLED` ngay — khách được thử phương thức khác khi còn giữ chỗ. Đây là cách hiểu cụ thể của mũi tên "thanh toán thất bại" trong master (xem §11).

Triển khai: `OrderStateMachine.transition(tx, orderId, to, reason, actor, meta)` — `UPDATE orders SET status=$to, version=version+1 WHERE id=$id AND status = ANY($allowedFrom) RETURNING` + insert history. 0 dòng ⇒ `InvalidTransition` (rollback).

### 3.3 Hết hạn đơn (phối hợp với `inventory`)

`inventory` sở hữu job hết hạn hold (job hẹn giờ + quét 30s, master §5.4). Hợp đồng đã thống nhất (master §5.7): job không tự nhả hold gắn đơn mà gọi `OrdersService.onHoldExpiring(holdId) → 'RELEASED' | 'SKIP_RELEASE'`:

```
onHoldExpiring(holdId):
  1. Nếu đơn có attempt PENDING tạo < 20 phút: provider.query() từng attempt (ngoài tx, timeout 3s).
     Kết quả SUCCESS → PaymentResultProcessor.apply() (đơn thành PAID, hold được convert) → return SKIP_RELEASE.
  2. BEGIN; SELECT orders FOR UPDATE
     status != PENDING_PAYMENT → COMMIT, return SKIP_RELEASE (đã PAID/CANCELLED)
     UPDATE payment_attempt SET status='EXPIRED' WHERE order_id=$id AND status IN ('CREATED','PENDING')
       AND expires_at < now()   -- attempt chưa hết hạn ở cổng giữ PENDING để polling tiếp tục
     transition → EXPIRED
     inventory.releaseHold(tx, holdId, 'EXPIRED')   -- idempotent
     promotions.release(tx, orderId); outbox order.expired
     COMMIT; return RELEASED
```
Thứ tự khoá `orders → payment_attempt → inventory → promotion` trùng với đường IPN (master §5.6–5.7) ⇒ không deadlock. Inventory không khoá gì trước khi gọi hook. Bước 1 giảm mạnh số ca "thanh toán muộn" khi IPN chậm.

---

## 4. Exactly-once với kết quả thanh toán

### 4.1 `PaymentResultProcessor.apply`

```ts
interface VerifiedPaymentResult {
  provider: PaymentProvider['code'];
  providerRef: string;
  providerTxnId: string | null;
  outcome: 'SUCCESS' | 'FAILED' | 'PENDING';
  amount: bigint;                 // đã quy đổi về VND (VNPay chia 100)
  resultCode: string;
  source: 'IPN' | 'QUERY' | 'RECONCILIATION' | 'RETURN_QUERY';
  raw: unknown;
}
type ApplyOutcome = 'APPLIED' | 'DUPLICATE' | 'NOT_FOUND' | 'AMOUNT_MISMATCH' | 'LATE_REHELD' | 'LATE_REFUNDED' | 'DUPLICATE_PAYMENT_REFUNDED';
```

```
apply(r):
  orderId = SELECT order_id FROM payment_attempt WHERE provider=r.provider AND provider_ref=r.providerRef  -- không khoá
  không có → NOT_FOUND
  BEGIN
    o = SELECT * FROM orders WHERE id=orderId FOR UPDATE
    a = SELECT * FROM payment_attempt WHERE id=... FOR UPDATE
    if a.status = 'SUCCEEDED'           → COMMIT; return DUPLICATE        (bất kể r.outcome)
    if r.outcome = 'PENDING'            → cập nhật last_queried_at, pending_code; COMMIT; return DUPLICATE
    if r.outcome = 'FAILED':
        if a.status in (FAILED, EXPIRED, AMOUNT_MISMATCH) → DUPLICATE
        a → FAILED; nếu đếm FAILED liên tiếp ≥ 5 và o PENDING_PAYMENT → CANCELLED (+release)
        COMMIT; return APPLIED
    -- r.outcome = SUCCESS
    if r.amount ≠ a.amount:
        a → AMOUNT_MISMATCH; incident AMOUNT_MISMATCH; refund kind=AMOUNT_MISMATCH status=REQUESTED (cần duyệt)
        COMMIT; return AMOUNT_MISMATCH
    a → SUCCEEDED (provider_txn_id, succeeded_at, result_source)
    switch o.status:
      PENDING_PAYMENT:
        ok = inventory.convertHoldToSold(o.hold_id, tx)
        if !ok → nhánh LATE (hold mất bất thường)                      -- không nên xảy ra; ghi log ERROR
        promotions.confirm(o.id, tx)
        o.payment_fee_amount, total_amount ← a; paid_attempt_id=a.id; paid_at=now()
        transition → PAID; outbox order.paid; return APPLIED
      EXPIRED:            → nhánh LATE (§4.4)
      CANCELLED:          → refund LATE_PAYMENT tự động; incident; return LATE_REFUNDED
      PAID|FULFILLED|PARTIALLY_REFUNDED|REFUNDED (a ≠ paid_attempt):
                          → refund DUPLICATE_PAYMENT tự động (amount=a.amount); incident; return DUPLICATE_PAYMENT_REFUNDED
  COMMIT
```

Bảo đảm:
- Khoá `orders FOR UPDATE` tuần tự hoá IPN, polling, đối soát, hết hạn, huỷ của **cùng đơn**.
- `SUCCEEDED` không bao giờ bị ghi đè ⇒ IPN trùng = no-op; outbox `order.paid` chỉ được insert trong nhánh `transition → PAID` (chuyển trạng thái có điều kiện `WHERE status=...` nên không thể chạy 2 lần).
- **Bản Go (từ tách dịch vụ GO-API-79…91; ghi lại 2026-12-06):** mặc định `TICKETING_MODE=service` (`deploy/k8s/base/commerce/configmap.yaml`, `internal/api/config.go`): `markPaid` chỉ ghi outbox `order.paid` trong tx `PAID`; relay đẩy lên Kafka `dticket.commerce.order.v1`, group `ticketing` (`internal/tickets/consumer.go`) ghi snapshot và xếp job `tickets.issue` trong `ticketing.job`, rồi `tickets.issued` → notification gửi mail. `TICKETING_MODE=inprocess` (chỉ là rollback) giữ đường cũ của GO-API-60/61: enqueue `tickets.issue` (dedupe `tickets.issue:{orderId}`) trong cùng tx với `PAID`. Xem `03-tickets-checkin.md` §2.3.
- **`buyerEmail` khi thanh toán (GO-API-60, bản Go):** body của `POST /v1/me/orders/{id}/payments` nhận thêm `buyerEmail` tuỳ chọn.
  - Hợp lệ: chỉ ký tự ASCII in được (0x21–0x7e), một `@`, tối đa 254 ký tự, phần local ≤ 64, miền có dấu chấm, không chứa `<>,;"()\`. Sai → `400 VALIDATION_FAILED` (`details.field = "buyerEmail"`).
  - Lưu vào `orders.buyer_email` trong tx tạo attempt (chỉ khi đơn `PENDING_PAYMENT`); không gửi thì giữ giá trị cũ (mặc định là email tài khoản lúc tạo đơn). `GET /v1/me/orders/{id}` trả `buyerEmail`.
  - `buyerEmail` nằm trong hash của `Idempotency-Key`: cùng key khác email → `IDEMPOTENCY_KEY_REUSED`.
- Consumer outbox vẫn phải idempotent (giao ít nhất một lần): `tickets` dedupe theo `order_id`.

### 4.2 Bảng tình huống

| Tình huống | Xử lý | Phản hồi cổng |
|---|---|---|
| IPN trùng (cổng retry, hoặc IPN + polling cùng lúc) | khoá dòng ⇒ lần sau thấy `SUCCEEDED` ⇒ `DUPLICATE` | VNPay `02` (**cần xác minh** cổng có coi `02` là "đã nhận, ngừng gửi"; nếu không, trả `00`); MoMo `204`; ZaloPay `return_code=2` (**cần xác minh**) |
| IPN đến trước return URL | đơn đã `PAID`; trang kết quả đọc thấy `PAID` ngay | — |
| Return URL đến trước IPN | return handler verify chữ ký, **không đổi trạng thái** từ dữ liệu return; gọi `query` ngay (timeout 3s) → `apply(source='RETURN_QUERY')`; web poll `GET /v1/me/orders/{id}` 2s/lần, 60s; sau 60s hiện "Đang xác nhận, vé sẽ gửi qua email" | — |
| IPN không bao giờ đến | job query +2m, +5m, +15m (BullMQ delayed, `jobId = attemptId:n` để không trùng); sau +15m còn `PENDING` → thêm lần +60m; sau đó giao cho đối soát hằng ngày | — |
| Thanh toán muộn sau `EXPIRED` | §4.4 | thành công (`00`/`204`) — ta đã ghi nhận tiền |
| Sai số tiền | `AMOUNT_MISMATCH`, không `PAID`, incident, refund chờ duyệt | VNPay `04`; MoMo `204` (đã ghi nhận; MoMo không có mã tương đương — **cần xác minh**); ZaloPay `return_code=1` + incident |
| Sai chữ ký | log `signature_valid=false`, **không** xử lý, không query theo dữ liệu đó (tránh bị dò); > 10 lần/5 phút ⇒ incident `SIGNATURE_FAILURE_BURST`. Tiền thật vẫn được bắt bởi polling | VNPay `97`; MoMo HTTP `400`; ZaloPay `return_code=-1` |
| Không tìm thấy attempt | log `NOT_FOUND`, cảnh báo | VNPay `01`; MoMo `204`; ZaloPay `return_code=-1` |
| Lỗi nội bộ (DB) | rollback; để cổng retry | VNPay `99`; MoMo HTTP `500`; ZaloPay `return_code=0` (cổng retry — **cần xác minh**) |
| Hai tab trả hai attempt | attempt thứ hai → `DUPLICATE_PAYMENT` refund tự động | thành công |
| Attempt bị đánh `FAILED`/`EXPIRED`, sau đó query/đối soát thấy thành công | cho phép `→ SUCCEEDED`, đi nhánh theo trạng thái đơn | — |

IPN endpoint phải trả trong < 2s; xử lý trực tiếp trong request (tx nhỏ), không đẩy hàng đợi (cần mã phản hồi đúng). Webhook không qua phòng chờ / rate limit người dùng; có allowlist IP cổng nếu cổng công bố (**cần xác minh**).

### 4.3 Polling query job

```
queue: payments.query   job {attemptId, n}
  a = attempt; nếu status ∉ (CREATED, PENDING) → done
  r = provider.queryPayment(a)        -- lỗi mạng: BullMQ retry 3 lần, backoff 10s
  apply({...r, source:'QUERY'})
  query_count++, last_queried_at
```
Rate limit query theo cổng (mặc định 20 req/s, cấu hình) để không bị khoá khi mở bán lớn.

### 4.4 Thanh toán muộn (IPN thành công khi đơn `EXPIRED`)

```
LATE (trong cùng tx của apply):
  ok = inventory.reacquire(tx, o.show_id, items(o) /* [{ticketTypeId, showSeatId?}] */, {orderId: o.id, customerId: o.customer_id})
       -- ghế: UPDATE show_seat SET status='sold' WHERE id=ANY($ids) AND status='available' — đủ số dòng mới OK
       -- GA:  UPDATE ticket_type SET sold_count=sold_count+$q WHERE id=$t AND held_count+sold_count+$q<=capacity
       -- trả về đủ/không đủ; không đủ ⇒ inventory rollback savepoint của nó, không bán một phần
  if ok:
     promotions.confirmLate(o.id, tx)   -- tái kích hoạt redemption; cho phép vượt giới hạn (over_limit=true)
     transition EXPIRED → PAID (reason LATE_PAYMENT_REHELD); outbox order.paid; return LATE_REHELD
  else:
     INSERT refund(kind=LATE_PAYMENT, status=APPROVED, method=PROVIDER_API, amount=a.amount, approved_by=NULL)
     incident LATE_PAYMENT_NO_INVENTORY; outbox refund.approved + order.late_payment_refunded (email xin lỗi)
     return LATE_REFUNDED
```
Đơn ở lại `EXPIRED` khi hoàn tiền muộn (không đi qua `REFUNDED` vì chưa từng `PAID`; `refunded_amount` không đổi — refund kind `LATE_PAYMENT` không tính vào). Nếu suất đã bắt đầu / đã huỷ ⇒ luôn hoàn tiền, không reacquire.

### 4.5 Đối soát hằng ngày

Job cron 03:00 `Asia/Ho_Chi_Minh` cho `business_date = D-1`, mỗi cổng:

1. **QUERY_SWEEP**: mọi attempt tạo trong D-1 (và D-2 còn non-final) có `status ∉ (SUCCEEDED)` hoặc `SUCCEEDED` mà đơn không `PAID+` → `queryPayment` → `apply(source='RECONCILIATION')`. Lệch còn lại → `reconciliation_item`.
2. **SETTLEMENT_FILE**: nhập báo cáo giao dịch / quyết toán của cổng. Cơ chế lấy file (API, SFTP, hay tải tay từ cổng merchant) **cần xác minh với từng cổng**; mặc định thiết kế: admin tải lên CSV/XLSX qua `POST /v1/admin/reconciliation/uploads`, parser theo cổng.
   - Có ở cổng thành công, không có `SUCCEEDED` ở ta → `MISSING_OURS` → tự `apply(RECONCILIATION)`, ghi item.
   - `SUCCEEDED` ở ta, không có ở cổng → `MISSING_PROVIDER` → incident (không tự đổi).
   - Số tiền lệch → `AMOUNT_DIFF`; trạng thái lệch (vd cổng ghi đã hoàn) → `STATUS_DIFF`.
   - Đối chiếu cả refund: refund `SUCCEEDED` ở ta ↔ giao dịch hoàn ở cổng.
3. Tổng kết `stats`: số giao dịch, tổng tiền, tổng phí cổng, chênh lệch; email báo cáo cho kế toán. Dashboard ở `04-frontend-apps.md`.

---

## 5. Mã giảm giá

### 5.1 Loại và phạm vi

| Loại | Tham số | Ví dụ |
|---|---|---|
| `PERCENT` | `percent_bps`, `max_discount_amount?` | 10%, tối đa 200.000đ |
| `FIXED` | `fixed_amount` | giảm 50.000đ |
| `BUY_N_GET_M` | `buy_n`, `get_m` | mua 3 tặng 1 (vé rẻ nhất trong nhóm đủ điều kiện) |

Phạm vi: `promotion_scope` nhiều dòng (`ALL`/`EVENT`/`SHOW`/`TICKET_TYPE`). Hiệu lực: `status='ACTIVE' AND now() BETWEEN starts_at AND ends_at AND promo_code.status='ACTIVE'`. Thời điểm kiểm = lúc áp mã; mã hết hạn **sau khi** đã áp vào đơn đang chờ vẫn được tôn trọng đến khi đơn hết hạn.

**Cộng dồn:** mặc định và duy nhất ở P1–P3: **một mã mỗi đơn** (`orders.promo_code_id` đơn trị). `stackable` dự trữ cho tương lai. Giảm giá không áp lên phí dịch vụ / phí thanh toán.

### 5.2 Kiểm tra khi áp mã (thứ tự, mã lỗi)

1. Không tìm thấy / `DISABLED` → `PROMO_NOT_FOUND` (cùng một mã lỗi cho cả hai — chống dò mã).
2. Ngoài thời gian / promotion không `ACTIVE` → `PROMO_NOT_ACTIVE`.
3. Không có item nào trong scope → `PROMO_NOT_APPLICABLE`.
4. `min_eligible_*` → `PROMO_MIN_NOT_MET`.
5. Hết lượt tổng / lượt mã → `PROMO_EXHAUSTED`; hết lượt theo khách → `PROMO_CUSTOMER_LIMIT`.
6. `pricing_locked` → `ORDER_PRICING_LOCKED`.

Chống dò mã: rate limit `POST .../promo` 10 lần/10 phút/khách + 30/10 phút/IP (Redis).

### 5.3 Đếm lượt an toàn khi tranh chấp

`promotions.validate()` (chỉ đọc, §5.2) chạy trước tx; đếm "giữ lượt" bằng `reserve` trong tx áp mã/tạo đơn, **sau** `createHold` (promotion là nhóm khoá cuối, master §5.6), giải phóng khi đơn `EXPIRED`/`CANCELLED`. Cùng kỹ thuật UPDATE có điều kiện như tồn kho (master §5):

```sql
-- reserve (thứ tự khoá: promotion → promo_code → promo_customer_usage)
UPDATE promotion SET used_count = used_count + 1
 WHERE id = $p AND (usage_limit_total IS NULL OR used_count < usage_limit_total)
RETURNING id;                                   -- 0 dòng ⇒ PROMO_EXHAUSTED

UPDATE promo_code SET used_count = used_count + 1
 WHERE id = $c AND (usage_limit IS NULL OR used_count < usage_limit)
RETURNING id;                                   -- 0 dòng ⇒ PROMO_EXHAUSTED

INSERT INTO promo_customer_usage (promotion_id, customer_id, count) VALUES ($p, $cust, 1)
ON CONFLICT (promotion_id, customer_id)
DO UPDATE SET count = promo_customer_usage.count + 1
   WHERE $limit IS NULL OR promo_customer_usage.count < $limit
RETURNING count;                                -- 0 dòng ⇒ PROMO_CUSTOMER_LIMIT

INSERT INTO promo_redemption (..., status) VALUES (..., 'RESERVED');
```
Bất kỳ bước nào 0 dòng ⇒ rollback cả tx (hoặc savepoint của bước áp mã nếu áp mã cùng lúc tạo đơn: đơn vẫn được tạo, trả `promoError` trong response — chọn: **rollback toàn bộ** và trả lỗi, đơn giản hơn, FE gọi lại không kèm mã).

- `release(orderId, tx)`: redemption `RESERVED → RELEASED`, giảm 3 bộ đếm (`GREATEST(count-1,0)`); idempotent theo trạng thái redemption.
- `confirm`: `RESERVED → CONFIRMED`, không đổi bộ đếm.
- `confirmLate` (§4.4): `RELEASED → CONFIRMED`, tăng lại bộ đếm **không điều kiện**, `over_limit = true` nếu vượt. Lý do: khách đã trả đúng giá đã giảm.
- Hoàn tiền: **không** trả lại lượt dùng (chính sách mặc định, tránh lạm dụng; admin có thể cấp mã mới).
- Điểm nóng: mã phổ biến trong flash sale ⇒ một dòng `promotion` bị tranh chấp. Chấp nhận được vì phòng chờ điều tiết; nếu đo thấy nghẽn, tách lượt thành N "bucket" — ghi nhận, không làm ở P1.

### 5.4 Sinh mã hàng loạt (P3)

`POST /v1/admin/promotions/{id}/codes:generate {count ≤ 50000, prefix, length}` → job worker, `INSERT ... ON CONFLICT (code) DO NOTHING` lặp đến đủ; xuất CSV lên S3.

---

## 6. Hoàn tiền

### 6.1 Nguồn kích hoạt

| Nguồn | `kind` | Duyệt | Phạm vi |
|---|---|---|---|
| Khách tự gửi yêu cầu (`source=CUSTOMER_REQUEST`, P3) | `CUSTOMER` | luôn cần admin duyệt | theo item; **đóng trước giờ diễn** (dưới) |
| Admin tạo (`source=ADMIN`) | `CUSTOMER` | 4 mắt nếu `amount > refund.approvalThreshold` (mặc định 2.000.000đ), người duyệt ≠ người tạo | toàn phần / một phần theo item; **không** bị cut-off |
| Huỷ suất diễn (`show.cancelled` từ catalog) | `EVENT_CANCELLED` | tự duyệt (quyết định huỷ đã được phê duyệt ở catalog) | toàn bộ đơn còn hiệu lực của suất |
| Thanh toán muộn không còn chỗ / đơn đã huỷ | `LATE_PAYMENT` | tự duyệt | toàn bộ attempt |
| Thanh toán trùng | `DUPLICATE_PAYMENT` | tự duyệt | toàn bộ attempt trùng |
| Sai số tiền | `AMOUNT_MISMATCH` | **bắt buộc** duyệt tay | theo điều tra |

**Cut-off yêu cầu hoàn của khách:** `POST /v1/me/orders/{id}/refund-requests` bị từ chối (`409 REFUND_WINDOW_CLOSED`) khi `now() >= show.starts_at − event.refund_policy.customerRequestCutoffHours` (mặc định **24 giờ**, cấu hình theo sự kiện). Lý do: thu hẹp cửa sổ "vé đã hoàn nhưng thiết bị soát vé offline chưa nhận denylist vẫn cho vào" (`03-tickets-checkin.md`). Refund do admin tạo (`source=ADMIN`) và do huỷ suất (`EVENT_CANCELLED`), cùng hoàn tự động (`SYSTEM`), **được miễn**; trong cửa sổ cut-off UI admin hiển thị cảnh báo thiết bị offline. Yêu cầu tạo trước cut-off nhưng duyệt sau cut-off vẫn được duyệt (cut-off áp lúc tạo).

### 6.2 Máy trạng thái refund

```
REQUESTED ──approve──► APPROVED ──worker gọi cổng──► PROCESSING ──cổng OK──► SUCCEEDED
    │                     ▲                              │
    └──reject──► REJECTED │                              ├─cổng lỗi tạm thời──► FAILED ──retry (≤5, backoff)──► PROCESSING
                          │                              └─cổng không hỗ trợ / quá hạn hoàn / lỗi vĩnh viễn
                          │                                         ▼
                          └──────── (chọn lại PROVIDER_API) ── MANUAL_REQUIRED ──staff đánh dấu đã chuyển khoản──► SUCCEEDED
```

| Chuyển | Tác dụng trong cùng tx |
|---|---|
| tạo `REQUESTED`/`APPROVED` (CUSTOMER, EVENT_CANCELLED) | khoá `orders FOR UPDATE`; kiểm `Σ refund chưa REJECTED của đơn + amount ≤ total_amount − (refunded_amount đã có)`; item → `REFUND_PENDING` |
| `→ APPROVED` | outbox `refund.approved {refundId, orderId, orderItemIds[], kind, voidReason, amount}` với `voidReason = 'SHOW_CANCELLED'` nếu `kind=EVENT_CANCELLED`, ngược lại `'REFUND'`. `tickets` consume event này để **void vé ngay khi duyệt** (trễ vài giây qua outbox), không chờ tiền về. `orderItemIds` rỗng (hoàn "thiện chí" theo số tiền, hoặc `LATE_PAYMENT`/`DUPLICATE_PAYMENT`) ⇒ không void vé |
| `→ REJECTED` | item về `ACTIVE`. Vé chưa void nên không cần khôi phục |
| `→ SUCCEEDED` | `orders.refunded_amount += amount` (chỉ CUSTOMER/EVENT_CANCELLED), item → `REFUNDED`, `refunded_amount`; transition đơn → `PARTIALLY_REFUNDED`/`REFUNDED`; outbox `refund.completed` (+ `order.refunded`/`order.partially_refunded`); nếu có hoá đơn → tạo hoá đơn điều chỉnh (§7) |
| `→ MANUAL_REQUIRED` | outbox `refund.bank_info_required` → email khách link form nhập tài khoản (token 1 lần, hạn 14 ngày) |

Lưu ý: vé bị void khi `APPROVED` (event `refund.approved`), trước khi tiền về khách — vì từ `APPROVED` đến `SUCCEEDED` có thể kéo dài nhiều ngày (`MANUAL_REQUIRED`), void lúc `refund.completed` sẽ để vé hợp lệ trong lúc đó. Nếu refund sau đó thất bại vĩnh viễn, tiền vẫn phải trả (qua chuyển khoản) — không khôi phục vé.

### 6.3 Gọi cổng

Worker `payments.refund` (BullMQ, concurrency theo cổng, mặc định 5 req/s):
1. `provider_refund_ref` sinh **một lần** lúc tạo refund (idempotent khi retry: cùng ref ⇒ cổng từ chối trùng hoặc trả kết quả cũ — **cần xác minh từng cổng**; trước mỗi lần retry gọi `queryRefund` để tránh hoàn 2 lần).
2. Kết quả "đang xử lý" ⇒ giữ `PROCESSING`, job `queryRefund` +10m, +1h, +6h, +24h.
3. Phân loại lỗi: lỗi mạng/timeout/5xx = tạm thời; "giao dịch quá hạn hoàn", "phương thức không hỗ trợ hoàn", "số dư merchant không đủ" = vĩnh viễn → `MANUAL_REQUIRED` + incident `REFUND_FAILED`.
4. Thời gian tiền về tài khoản khách phụ thuộc ngân hàng/ví; email thông báo ghi rõ "theo quy định của ngân hàng phát hành".

### 6.4 Chính sách phí và số tiền

Cấu hình theo sự kiện `event.refund_policy` (lưu ở catalog): `{ refundServiceFee: boolean, refundPaymentFee: boolean }`.

| Kind | Giá vé (sau giảm) | Phí dịch vụ | Phí thanh toán |
|---|---|---|---|
| `EVENT_CANCELLED` | hoàn | hoàn | hoàn (= hoàn 100% `total_amount − refunded_amount`) |
| `CUSTOMER` | hoàn | theo `refundServiceFee` (mặc định **không**) | theo `refundPaymentFee` (mặc định **không**); admin có thể ghi đè từng lần, có lý do |
| `LATE_PAYMENT`, `DUPLICATE_PAYMENT` | 100% `attempt.amount` | | |

Hoàn một phần theo item: `amount = Σ (unit_price − discount_amount) [+ service_fee_amount nếu hoàn] − refunded_amount(item)`; phí thanh toán chỉ hoàn khi hoàn **item cuối cùng** còn lại của đơn (tránh chia lẻ). Admin có thể nhập số tiền tuỳ ý ≤ trần tính được (hoàn "thiện chí"); khi đó không gắn item, đơn → `PARTIALLY_REFUNDED`, vé vẫn hợp lệ. `fee_retained_amount` = phần chênh lệch so với hoàn toàn bộ, để báo cáo. Phí cổng (MDR) của giao dịch gốc thường không được cổng trả lại — chi phí của ban tổ chức (**cần xác minh hợp đồng**).

### 6.5 Hoàn hàng loạt khi huỷ suất (P3)

```
outbox show.cancelled {showId} ─► orders consumer:
  1. INSERT refund_batch
  2. Đơn PENDING_PAYMENT của suất → CANCELLED (+releaseHold) theo lô 500
  3. Đơn PAID/FULFILLED/PARTIALLY_REFUNDED → mỗi đơn 1 tx: refund(kind=EVENT_CANCELLED, APPROVED, batch_id) + outbox refund.approved (voidReason=SHOW_CANCELLED)
     (trước đó thiết bị soát vé đã chặn bằng cấu hình "suất đã huỷ" — 03)
  4. enqueue payments.refund theo rate limit cổng
  5. Thanh toán muộn đến sau đó → nhánh CANCELLED/EXPIRED ⇒ hoàn tự động (suất đã huỷ ⇒ không reacquire)
  6. batch COMPLETED khi mọi refund ở trạng thái cuối hoặc MANUAL_REQUIRED; báo cáo cho admin
```
Consumer idempotent theo `(show_id)` — `UNIQUE (show_id) WHERE trigger='SHOW_CANCELLED'` trên `refund_batch`; mỗi đơn kiểm "đã có refund EVENT_CANCELLED chưa REJECTED".

---

## 7. Hoá đơn điện tử (P3)

### 7.1 Khi nào xuất

- Mặc định: **xuất cho mọi đơn `PAID` có `total_amount > 0`**, trong ngày, bất đồng bộ (consumer `order.paid`). Lý do: dịch vụ thu tiền trước thì thời điểm lập hoá đơn là thời điểm thu tiền (NĐ 123/2020 Điều 9 — **cần tư vấn kế toán/thuế xác nhận**, kể cả việc vé có thể được coi là chứng từ thay hoá đơn, và các yêu cầu sửa đổi theo NĐ 70/2025).
- Khách không cung cấp thông tin thuế ⇒ hoá đơn cho người mua cá nhân (tên + email). Có `invoice_request` ⇒ hoá đơn cho tổ chức.
- Khách bổ sung thông tin xuất hoá đơn **sau** khi đã xuất: cho phép trong 72h (cấu hình) ⇒ hoá đơn thay thế.
- Chế độ thay thế `INVOICE_MODE=ON_REQUEST` (chỉ xuất khi khách yêu cầu) để dùng nếu tư vấn thuế cho phép.

### 7.2 Dữ liệu

`orders.invoice_request`: `{ buyerType: 'PERSONAL'|'COMPANY', companyName?, taxCode?, address?, buyerName, email, citizenId? }` — `taxCode` kiểm định dạng 10 hoặc 13 số (`\d{10}(-\d{3})?` hoặc 13 số mới — **cần xác minh**). Dữ liệu cá nhân ⇒ áp chính sách NĐ 13/2023 (05).

Dòng hàng: mỗi `ticket_type` 1 dòng (số lượng, đơn giá sau giảm), 1 dòng phí dịch vụ, 1 dòng phí thanh toán (nếu thu khách). Thuế suất GTGT cấu hình theo `ticket_type.vat_rate` và cho phí (`0|5|8|10` — chính sách giảm thuế thay đổi theo thời kỳ). Giá đã gồm VAT: `net = round(gross * 100 / (100 + rate))`, `vat = gross − net` (để `net + vat = gross` chính xác từng dòng).

Bảng `e_invoice`:

| Cột | Kiểu | Ghi chú |
|---|---|---|
| `order_id` | `uuid` | |
| `provider` | `text` | `VNPT | VIETTEL | MISA` |
| `type` | `text` | `ORIGINAL | ADJUSTMENT | REPLACEMENT` |
| `ref_invoice_id` | `uuid` | hoá đơn gốc bị điều chỉnh/thay thế |
| `refund_id` | `uuid` | null |
| `status` | `text` | `PENDING | ISSUED | FAILED | CANCELLED` |
| `series`, `invoice_no` | `text` | ký hiệu, số hoá đơn |
| `tax_authority_code` | `text` | mã của cơ quan thuế (hoá đơn có mã) |
| `lookup_code` | `text` | mã tra cứu |
| `net_amount`, `vat_amount`, `gross_amount` | `bigint` | `gross` âm với điều chỉnh giảm |
| `payload` | `jsonb` | dữ liệu đã gửi |
| `provider_ref` | `text` | `UNIQUE` — khoá idempotency gửi nhà cung cấp |
| `issued_at` | `timestamptz` | |
| `attempt_count`, `last_error` | | |

`CREATE UNIQUE INDEX e_invoice_original_uq ON e_invoice(order_id) WHERE type='ORIGINAL' AND status <> 'CANCELLED';`

### 7.3 Interface

```ts
interface EInvoiceProvider {
  readonly code: 'VNPT' | 'VIETTEL' | 'MISA';
  issue(req: InvoiceDraft, idempotencyRef: string): Promise<InvoiceIssued>;
  adjust(original: InvoiceRef, delta: InvoiceDraft, reason: string, idempotencyRef: string): Promise<InvoiceIssued>;
  replace(original: InvoiceRef, replacement: InvoiceDraft, reason: string, idempotencyRef: string): Promise<InvoiceIssued>;
  getStatus(ref: InvoiceRef): Promise<{ status: 'ISSUED' | 'PENDING' | 'REJECTED'; taxAuthorityCode?: string }>;
  getPdf(ref: InvoiceRef): Promise<Buffer>;
}
```
Chi tiết API từng nhà cung cấp (SOAP/REST, cách ký, mẫu số/ký hiệu) **cần xác minh với tài liệu nhà cung cấp** khi ký hợp đồng; chỉ triển khai một nhà cung cấp ở P3.

### 7.4 Hoàn tiền và hoá đơn

| Tình huống | Hành động (**cần tư vấn kế toán xác nhận** theo NĐ 123/2020 Điều 19 và sửa đổi) |
|---|---|
| Hoàn một phần | hoá đơn `ADJUSTMENT` điều chỉnh giảm đúng số tiền hoàn (chia theo dòng/thuế suất) |
| Hoàn toàn bộ | hoá đơn `ADJUSTMENT` giảm toàn bộ (hoặc huỷ nếu quy định cho phép với hoá đơn chưa gửi CQT) |
| Sai thông tin người mua | hoá đơn `REPLACEMENT` |
| `LATE_PAYMENT`/`DUPLICATE_PAYMENT` | không xuất hoá đơn (đơn không `PAID` từ attempt đó) |

Job `invoicing.issue` retry backoff đến 24h; quá hạn ⇒ incident cho kế toán. Gửi email PDF + mã tra cứu qua `notifications`.

---

## 8. `PaymentProvider` và tích hợp cổng

### 8.1 Interface

```ts
interface CreatePaymentInput {
  attempt: { id: string; providerRef: string; amount: bigint; method: string; createdAt: Date; expiresAt: Date };
  order: { code: string; description: string };       // "Thanh toan don DT261115K7M9QX" — không dấu
  returnUrl: string; ipnUrl: string; clientIp: string; locale: 'vi' | 'en';
}
interface CreatePaymentOutput { payUrl: string; deeplink?: string; qrCodeUrl?: string; providerRequestId?: string; raw: unknown }

interface ProviderRequest { method: 'GET' | 'POST'; query: Record<string, string>; body: unknown; headers: Record<string, string>; rawBody: string; remoteIp: string }
interface IpnResponse { status: number; contentType?: string; body: string | null }

interface RefundInput { refundRef: string; attempt: PaymentAttemptRecord; amount: bigint; full: boolean; reason: string; staffName: string }
interface RefundResult { status: 'SUCCEEDED' | 'PROCESSING' | 'FAILED'; permanent: boolean; providerRefundTxnId?: string; resultCode: string; raw: unknown }

interface PaymentProvider {
  readonly code: 'VNPAY' | 'MOMO' | 'ZALOPAY';
  buildProviderRef(orderCode: string, seq: number, now: Date): string;
  createPayment(input: CreatePaymentInput): Promise<CreatePaymentOutput>;
  /** Verify chữ ký + parse. Throw InvalidSignatureError nếu sai. */
  parseIpn(req: ProviderRequest): VerifiedPaymentResult;
  /** Verify chữ ký dữ liệu return URL (chỉ để hiển thị/kích hoạt query). */
  parseReturn(query: Record<string, string>): VerifiedPaymentResult;
  ipnResponse(outcome: ApplyOutcome | 'INVALID_SIGNATURE' | 'ERROR'): IpnResponse;
  queryPayment(attempt: PaymentAttemptRecord): Promise<VerifiedPaymentResult>;
  refund(input: RefundInput): Promise<RefundResult>;
  queryRefund(refundRef: string, attempt: PaymentAttemptRecord): Promise<RefundResult>;
  parseSettlementFile(file: Buffer, filename: string): AsyncIterable<SettlementRow>;
}
```
Adapter là module NestJS riêng mỗi cổng; secret lấy từ AWS Secrets Manager (05); so sánh chữ ký bằng `crypto.timingSafeEqual`. Có `FakeProvider` cho dev/test (giả lập IPN, trễ, trùng, sai chữ ký).

### 8.2 VNPay (P1)

Mọi chi tiết dưới đây theo hiểu biết về tài liệu VNPay API v2.1.0 — **cần xác minh với tài liệu cổng bản hiện hành** khi tích hợp.

| Hạng mục | Ghi chú |
|---|---|
| Tạo thanh toán | Không gọi API: dựng URL `https://<host>/paymentv2/vpcpay.html?...` (sandbox `sandbox.vnpayment.vn`). Tham số: `vnp_Version=2.1.0`, `vnp_Command=pay`, `vnp_TmnCode`, `vnp_Amount` = **VND × 100**, `vnp_CurrCode=VND`, `vnp_TxnRef` = `provider_ref`, `vnp_OrderInfo` (không dấu), `vnp_OrderType` (mã loại hàng — cần xác minh mã phù hợp vé sự kiện), `vnp_Locale=vn|en`, `vnp_ReturnUrl`, `vnp_IpAddr`, `vnp_CreateDate` & `vnp_ExpireDate` (`yyyyMMddHHmmss`, giờ GMT+7), `vnp_BankCode` tuỳ chọn (`VNPAYQR`, `VNBANK`, `INTCARD`) để vào thẳng phương thức |
| `provider_ref` | `{orderCode}{seq:02}`, chỉ chữ số/chữ cái; phải duy nhất (VNPay yêu cầu không trùng — phạm vi duy nhất theo ngày hay vĩnh viễn: cần xác minh; ta làm duy nhất vĩnh viễn) |
| Chữ ký | `vnp_SecureHash = HMAC-SHA512(hashSecret, data)`, `data` = các tham số `vnp_*` (trừ `vnp_SecureHash`, `vnp_SecureHashType`) **sắp xếp theo tên**, nối `k=v` bằng `&`, giá trị URL-encode. Cạm bẫy: cách encode (khoảng trắng `+` hay `%20`) phải giống hệt code mẫu của VNPay — viết test với vector từ tài liệu/sandbox |
| IPN | VNPay gọi **GET** tới IPN URL đăng ký với VNPay (cấu hình phía merchant portal/bộ phận kỹ thuật VNPay, không gửi theo request — cần xác minh) với cùng bộ `vnp_*` + `vnp_ResponseCode`, `vnp_TransactionStatus`, `vnp_TransactionNo`, `vnp_BankCode`, `vnp_PayDate`. Thành công ⇔ `vnp_ResponseCode='00' AND vnp_TransactionStatus='00'`. `24` = khách huỷ ⇒ `FAILED` |
| Phản hồi IPN | JSON `{"RspCode":"00","Message":"Confirm Success"}`; `01` Order not found; `02` Order already confirmed; `04` Invalid amount; `97` Invalid signature; `99` Unknown error. Chính sách retry của VNPay khi không nhận `00`/`02` (số lần, khoảng cách): cần xác minh |
| Mapping `ApplyOutcome` | `APPLIED/LATE_*/DUPLICATE_PAYMENT_REFUNDED`→`00`; `DUPLICATE`→`02`; `NOT_FOUND`→`01`; `AMOUNT_MISMATCH`→`04`; `INVALID_SIGNATURE`→`97`; `ERROR`→`99` |
| Query | `POST https://<host>/merchant_webapi/api/transaction` JSON: `vnp_RequestId` (duy nhất), `vnp_Version`, `vnp_Command=querydr`, `vnp_TmnCode`, `vnp_TxnRef`, `vnp_OrderInfo`, `vnp_TransactionDate` (= `vnp_CreateDate` của giao dịch gốc → lưu ở `provider_created_at`), `vnp_CreateDate`, `vnp_IpAddr`, `vnp_SecureHash` = HMAC-SHA512 trên chuỗi các trường nối bằng `|` theo **thứ tự cố định** của tài liệu (không sắp xếp). Phản hồi cũng có chữ ký phải verify |
| Refund | Cùng endpoint, `vnp_Command=refund`, `vnp_TransactionType` `02` (toàn phần) / `03` (một phần), `vnp_Amount` ×100, `vnp_TransactionNo`, `vnp_TransactionDate`, `vnp_CreateBy` (tên nhân viên/`system`), chữ ký `|`-nối. Giới hạn: thời hạn được hoàn, phương thức hỗ trợ hoàn một phần (QR/ATM/thẻ quốc tế khác nhau) — cần xác minh |
| Đối soát | Báo cáo giao dịch tải từ cổng merchant VNPay; định dạng file/API tự động: cần xác minh |

### 8.3 MoMo (P1)

Theo hiểu biết về MoMo Payment Gateway API v2 — **cần xác minh với tài liệu cổng (developers.momo.vn) bản hiện hành**.

| Hạng mục | Ghi chú |
|---|---|
| Tạo thanh toán | `POST /v2/gateway/api/create` (sandbox `test-payment.momo.vn`). Body: `partnerCode`, `accessKey` (chỉ trong chữ ký tuỳ phiên bản — cần xác minh), `requestId`, `amount` (VND, không nhân), `orderId` = `provider_ref`, `orderInfo`, `redirectUrl`, `ipnUrl`, `requestType`, `extraData` (base64 JSON `{attemptId}`), `lang=vi|en`, `orderExpireTime` (phút — cần xác minh tên trường), `signature`. Phản hồi: `resultCode`, `payUrl`, `deeplink`, `qrCodeUrl` |
| `requestType` | `captureWallet` cho `MOMO_WALLET` (ví/QR MoMo); `payWithMethod` cho trang chọn phương thức (ATM/thẻ qua MoMo). Mã cũ `payWithATM`/`payWithCC` có thể đã bị thay — cần xác minh |
| `provider_ref` | `{orderCode}-{seq}`; `orderId` phải duy nhất theo `partnerCode` |
| Chữ ký | `HMAC-SHA256(secretKey, rawSignature)` hex. `rawSignature` (create) = `accessKey=..&amount=..&extraData=..&ipnUrl=..&orderId=..&orderInfo=..&partnerCode=..&redirectUrl=..&requestId=..&requestType=..` — các khoá theo thứ tự a→z, **không** URL-encode |
| IPN | `POST` JSON tới `ipnUrl`: `partnerCode, orderId, requestId, amount, orderInfo, orderType, transId, resultCode, message, payType, responseTime, extraData, signature`. Verify `rawSignature` = `accessKey&amount&extraData&message&orderId&orderInfo&orderType&partnerCode&payType&requestId&responseTime&resultCode&transId` (a→z). `resultCode=0` thành công; `9000` = đã ủy quyền (luồng capture 2 bước — ta không dùng, coi là `PENDING`); `1000`/`7000` đang xử lý ⇒ `PENDING`; khác ⇒ `FAILED`. Bảng mã cần xác minh |
| Phản hồi IPN | HTTP `204 No Content` trong thời hạn MoMo yêu cầu (vài giây — cần xác minh). Lỗi nội bộ ⇒ `5xx` để MoMo retry (có retry hay không: cần xác minh) |
| Query | `POST /v2/gateway/api/query` `{partnerCode, requestId, orderId, lang, signature}`, raw `accessKey&orderId&partnerCode&requestId` |
| Refund | `POST /v2/gateway/api/refund` `{partnerCode, orderId: refundRef (mới, duy nhất), requestId, amount, transId (gốc), lang, description, signature}`, raw `accessKey&amount&description&orderId&partnerCode&requestId&transId`. Hỗ trợ hoàn nhiều lần một phần; thời hạn hoàn: cần xác minh. Query refund: `/v2/gateway/api/refund/query` — cần xác minh |
| Return | `redirectUrl` nhận cùng tham số qua query string, có `signature` — chỉ để hiển thị |

### 8.4 ZaloPay (P3)

Theo hiểu biết về ZaloPay API v2 — **cần xác minh với tài liệu cổng (docs.zalopay.vn)**.

| Hạng mục | Ghi chú |
|---|---|
| Tạo | `POST https://<host>/v2/create` (sandbox `sb-openapi.zalopay.vn`): `app_id`, `app_trans_id` (định dạng `yymmdd_xxxxx`, ngày theo GMT+7 → `buildProviderRef` = `yymmdd_{orderCode}{seq}`), `app_user`, `app_time` (ms), `amount`, `item` (JSON string), `embed_data` (JSON string, chứa `redirecturl`), `description`, `callback_url`, `expire_duration_seconds` (cần xác minh), `mac = HMAC-SHA256(key1, app_id|app_trans_id|app_user|amount|app_time|embed_data|item)`. Phản hồi `return_code=1`, `order_url` |
| Callback (IPN) | `POST {data: string, mac, type}`; verify `mac = HMAC-SHA256(key2, data)`; `data` JSON chứa `app_trans_id`, `zp_trans_id`, `amount`, ... Callback chỉ gửi khi thành công (cần xác minh) ⇒ thất bại được phát hiện qua query |
| Phản hồi | `{"return_code":1,"return_message":"success"}`; `2` = trùng (cần xác minh); `-1`/`0` lỗi |
| Query | `POST /v2/query {app_id, app_trans_id, mac = HMAC(key1, app_id|app_trans_id|key1)}`; `return_code` 1 thành công / 2 thất bại / 3 đang xử lý |
| Refund | `POST /v2/refund {app_id, m_refund_id (yymmdd_appid_xxx), zp_trans_id, amount, timestamp, description, mac = HMAC(key1, app_id|zp_trans_id|amount|description|timestamp)}`; query `/v2/query_refund` |

---

## 9. API

Tiền tố `/v1`. Mọi POST có tác dụng phụ ở `/me` và `/admin` yêu cầu `Idempotency-Key`. Tiền trong JSON là **string số nguyên** (`"1500000"`) để tránh mất chính xác ở JS (kiểu `Money` trong `packages/contracts`).

### 9.1 Người mua

| Method | Path | Request | Response | Lỗi |
|---|---|---|---|---|
| POST | `/me/orders` | `{showId, items?: [{ticketTypeId, qty}], seats?: [showSeatId], turnstileToken?, promoCode?, buyerName?, invoiceRequest?, attribution?: {utmSource?, utmMedium?, utmCampaign?, utmTerm?, utmContent?, referrer?, landingPath?}}` + header `X-Admission-Token`; `channel` luôn `web` | `201 OrderView` | `AUTH_REQUIRED`, `PHONE_NOT_VERIFIED`, `SEAT_UNAVAILABLE`, `SOLD_OUT`, `QUANTITY_LIMIT_EXCEEDED`, `SALES_CLOSED`, `ADMISSION_REQUIRED`/`ADMISSION_INVALID`/`ADMISSION_EXPIRED`, `HOLD_BUDGET_EXCEEDED` (429), `INVENTORY_BUSY` (503), `PROMO_*`, `ACTIVE_ORDER_EXISTS`, `ADMISSION_USED` (409, GO-API-124: admission đã có đơn sống). Gắn `AdmissionGuard` + van 2 theo `06-waiting-room.md` §7.9; chỉ endpoint này bị gác, các endpoint thanh toán/huỷ/xem đơn thì không |
| GET | `/me/orders` | `?status&cursor` | `{items: OrderSummary[], nextCursor}` | |
| GET | `/me/orders/{id}` | | `OrderView` | `ORDER_NOT_FOUND` |
| POST | `/me/orders/{id}/promo` | `{code}` | `OrderView` | `PROMO_*`, `ORDER_PRICING_LOCKED`, `ORDER_NOT_PENDING` |
| DELETE | `/me/orders/{id}/promo` | | `OrderView` | `ORDER_PRICING_LOCKED` |
| GET | `/me/orders/{id}/payment-methods` | | `[{method, provider, label, paymentFee, total}]` | `ORDER_NOT_PENDING` |
| POST | `/me/orders/{id}/payments` | `{method}` | `{attemptId, payUrl, deeplink?, qrCodeUrl?, amount, expiresAt}` | `ORDER_NOT_PENDING`, `HOLD_ABOUT_TO_EXPIRE`, `PAYMENT_METHOD_UNAVAILABLE`, `PAYMENT_PROVIDER_UNAVAILABLE`, `PAYMENT_ATTEMPT_FAILED`, `TOO_MANY_ATTEMPTS` |
| POST | `/me/orders/{id}/cancel` | | `OrderView` | `ORDER_NOT_PENDING` |
| POST | `/me/payments/return/{provider}` | `{query: Record<string,string>}` | `{orderId, orderStatus, attemptStatus}` | `INVALID_SIGNATURE` |
| PUT | `/me/orders/{id}/invoice-request` | `InvoiceRequest` | `OrderView` | `INVOICE_EDIT_WINDOW_CLOSED` |
| POST | `/me/orders/{id}/refund-requests` (P3) | `{orderItemIds[], reason}` | `201 RefundView` (`REQUESTED`) | `REFUND_WINDOW_CLOSED`, `ORDER_NOT_REFUNDABLE`, `REFUND_EXCEEDS_REFUNDABLE` |
| POST | `/public/refund-bank-info/{token}` | `{bankCode, accountNo, accountName}` | `204` | `TOKEN_INVALID` |

`ACTIVE_ORDER_EXISTS`: mỗi khách tối đa 1 hold hiệu lực mỗi suất (master §5.3, `createHold` kiểm), tương đương 1 đơn `PENDING_PAYMENT`; `details.orderId` để FE dẫn về đơn đó. `SALES_CLOSED` có `details.reason`, `QUANTITY_LIMIT_EXCEEDED` có `details.scope` (giá trị do `01` định nghĩa).

`OrderView`: `{id, code, status, channel, showId, items:[{id, ticketTypeId, seatLabel, unitPrice, discount, serviceFee}], pricing:{subtotal, discount, serviceFee, paymentFee, total}, promo?:{code, discount}, expiresAt, paidAt?, refundedAmount, attempts:[{id, method, status, amount, createdAt}]}`.

### 9.2 Webhook

| Method | Path | Ghi chú |
|---|---|---|
| GET | `/webhooks/vnpay` | IPN VNPay (query string) |
| POST | `/webhooks/momo` | IPN MoMo (JSON) |
| POST | `/webhooks/zalopay` | callback ZaloPay (P3) |

Không xác thực JWT; xác thực bằng chữ ký. Body thô được giữ (`rawBody: true`) cho việc verify.

### 9.3 Admin (RBAC; quyền trong ngoặc)

| Method | Path | Mục đích |
|---|---|---|
| GET | `/admin/orders?showId&status&q&from&to` | tra cứu (`orders.read`) — `q` theo mã đơn, email, SĐT, `provider_txn_id` |
| POST | `/admin/orders` | `{channel: 'admin_comp'|'box_office', showId, items|seats, customerId | newCustomer{name, phone, email}, note}` — tạo đơn ngoài web (`orders.comp` / `orders.box_office`); `admin_comp` ⇒ giá 0, `PAID` ngay; `box_office` (P3) ⇒ attempt `OFFLINE` xác nhận bằng `/admin/orders/{id}/offline-payment` |
| GET | `/admin/orders/{id}` | chi tiết + history + attempts + callback log + refunds (`orders.read`) |
| POST | `/admin/orders/{id}/resync-payment` | query cổng cho mọi attempt chưa final (`payments.operate`) |
| POST | `/admin/orders/{id}/refunds` | `{items?: [orderItemId], amount?, includeServiceFee?, includePaymentFee?, reason}` → `RefundView` (`refunds.create`) — lỗi `REFUND_EXCEEDS_REFUNDABLE`, `ORDER_NOT_REFUNDABLE` |
| POST | `/admin/refunds/{id}/approve` · `/reject` | (`refunds.approve`) — `REFUND_SELF_APPROVAL` |
| POST | `/admin/refunds/{id}/retry` | `FAILED`/`MANUAL_REQUIRED` → `APPROVED` (`refunds.approve`) |
| POST | `/admin/refunds/{id}/mark-transferred` | `{transferredAt, bankRef, proofUploadKey}` → `SUCCEEDED` (`refunds.approve`) |
| GET | `/admin/refunds?status&kind` · `/admin/refund-batches/{id}` | theo dõi |
| GET/POST/PATCH | `/admin/promotions` · `/admin/promotions/{id}` | CRUD (`promotions.manage`); không sửa `type`/giá trị khi `used_count > 0` (tạo promotion mới) |
| POST | `/admin/promotions/{id}/codes` · `/codes:generate` | thêm mã / sinh hàng loạt |
| GET | `/admin/promotions/{id}/redemptions` | báo cáo sử dụng |
| GET/POST | `/admin/payment-methods` | cấu hình phí, bật/tắt (`payments.configure`) |
| GET | `/admin/payment-incidents?status` · POST `/{id}/resolve` | xử lý sự cố |
| POST | `/admin/reconciliation/uploads` | tải file đối soát |
| GET | `/admin/reconciliation/runs` · `/runs/{id}/items` | kết quả đối soát |
| POST | `/admin/orders/{id}/invoices/retry` | P3 |

### 9.4 Mã lỗi (bổ sung vào `packages/contracts`)

`ORDER_NOT_FOUND 404`, `ORDER_NOT_PENDING 409`, `HOLD_ABOUT_TO_EXPIRE 409`, `ORDER_PRICING_LOCKED 409`, `TOO_MANY_ATTEMPTS 429`, `PAYMENT_METHOD_UNAVAILABLE 422`, `PAYMENT_PROVIDER_UNAVAILABLE 502`, `PAYMENT_ATTEMPT_FAILED 409` (cùng Idempotency-Key với một attempt đã `FAILED`, vd. `CREATE_ERROR`: chọn lại phương thức = key mới), `INVALID_SIGNATURE 400`, `PROMO_NOT_FOUND 404`, `PROMO_NOT_ACTIVE 422`, `PROMO_NOT_APPLICABLE 422`, `PROMO_MIN_NOT_MET 422`, `PROMO_EXHAUSTED 409`, `PROMO_CUSTOMER_LIMIT 409`, `PROMO_RATE_LIMITED 429`, `ORDER_NOT_REFUNDABLE 409`, `REFUND_EXCEEDS_REFUNDABLE 422`, `REFUND_SELF_APPROVAL 403`, `REFUND_INVALID_STATE 409`, `INVOICE_EDIT_WINDOW_CLOSED 409`, `IDEMPOTENCY_KEY_REUSED 422`, `IDEMPOTENCY_IN_PROGRESS 409`, `AUTH_REQUIRED 401`, `REFUND_WINDOW_CLOSED 409`, `BOT_CHECK_FAILED 403` (`details.reason` `turnstile` | `risk`), `BOT_CHECK_UNAVAILABLE 503` (`Retry-After: 2`), `RATE_LIMITED 429` (`Retry-After`) — chống bot ở checkout, 07 §8.1. Mã dùng chung với `01` (định nghĩa một lần trong `packages/contracts`, 02 không định nghĩa lại): `SALES_CLOSED{reason}`, `QUANTITY_LIMIT_EXCEEDED{scope}`, `ACTIVE_ORDER_EXISTS`, `PHONE_NOT_VERIFIED`, cùng `SEAT_UNAVAILABLE`, `SOLD_OUT`, `INVENTORY_BUSY 503`. Mã của phòng chờ (`ADMISSION_*`, `HOLD_BUDGET_EXCEEDED`) do `06` định nghĩa.

### 9.5 Domain event (outbox)

| Event | Phát bởi | Payload chính | Consumer |
|---|---|---|---|
| `order.created` | orders | `orderId, showId, customerId, channel, total` | reporting |
| `order.paid` | orders | `orderId, showId, customerId, items[], total, paidAttemptId, late: boolean` | tickets (phát vé), notifications, reporting, invoicing |
| `order.fulfilled` | orders | `orderId` | reporting |
| `order.expired` / `order.cancelled` | orders | `orderId, reason` | notifications (tuỳ chọn), reporting |
| `order.late_payment_refunded` | orders | `orderId, attemptId, amount` | notifications (email xin lỗi) |
| `payment.attempt_failed` | payments | `orderId, attemptId, resultCode` | reporting |
| `payment.incident_opened` | payments | `incidentId, type, orderId` | alerting (05) |
| `refund.approved` | payments | `refundId, orderId, orderItemIds[], kind, voidReason ('REFUND'|'SHOW_CANCELLED'), amount` | **tickets (void vé)**, notifications |
| `refund.bank_info_required` | payments | `refundId, orderId, token` | notifications |
| `refund.completed` | payments | `refundId, orderId, orderItemIds[], kind, amount, completedAt` | notifications (`refund_completed`), reporting, invoicing; tickets chỉ dùng làm lưới an toàn (void nếu còn sót, idempotent) |
| `refund.failed` | payments | `refundId, orderId, reason, permanent` | alerting, reporting |
| `order.refunded` / `order.partially_refunded` | orders | `orderId, refundedAmount` | reporting |
| `invoice.issued` | invoicing | `invoiceId, orderId, type` | notifications |

Event tiêu thụ: `show.cancelled` (catalog) → hoàn hàng loạt; `tickets.issued {order_id, show_id, ticket_ids[]}` (tickets) → `PAID → FULFILLED`.

---

## 10. Hợp đồng với module khác (cần thống nhất)

| Với | Hàm / dữ liệu | Ghi chú |
|---|---|---|
| `inventory` (01) | `createHold(tx, {orderId, showId, customerId, items?, seats?}) → {holdId, expiresAt, items[{ticketTypeId, showSeatId?, seatLabel?, unitPrice}]}` | gọi **trước** `INSERT orders`, cùng tx; `orderId` UUIDv7 do 02 sinh |
| | `convertHoldToSold(tx, holdId) → boolean` | idempotent; false nếu hold không còn active |
| | `releaseHold(tx, holdId, reason?) → boolean` | idempotent; `false` nếu hold đã không còn ACTIVE |
| | `reacquire(tx, showId, items, {orderId, customerId}) → boolean` | bán thẳng (không qua hold, hold cũ giữ `EXPIRED`), all-or-nothing |
| | hook `onHoldExpiring(holdId) → 'RELEASED' \| 'SKIP_RELEASE'` (§3.3) | 02 cung cấp; inventory gọi thay vì tự nhả hold gắn đơn |
| | `releaseSold(tx, orderItemIds)` | khi hoàn tiền: **mặc định không mở bán lại** ghế/vé đã hoàn (ban tổ chức chủ động mở lại trong admin) |
| `catalog` (01) | `event.fee_policy`, `event.refund_policy`, `ticket_type.vat_rate`, event `show.cancelled` | trường lưu ở bảng catalog |
| `tickets` (03) | consume `order.paid` (phát vé), `refund.approved` (void, lý do theo `voidReason`), `refund.completed` (thông báo, lưới an toàn); phát `tickets.issued` → orders chuyển `FULFILLED` | không gọi đồng bộ giữa hai module |
| `platform` (05) | bảng `outbox`, relay, secret, alerting, rate limit | |

---

## 11. Edge case và kiểm thử

### 11.1 Edge case (phải có test)

1. Hai request tạo đơn cùng `Idempotency-Key` song song → một đơn, request thứ hai `409 IDEMPOTENCY_IN_PROGRESS` rồi nhận kết quả cũ.
2. Cùng key, body khác → `422`.
3. IPN thành công đến đúng lúc job hết hạn chạy → đúng một trong hai: `PAID` (hold convert) hoặc `EXPIRED` rồi `LATE` (reacquire/hoàn). Không bao giờ: `PAID` mà ghế `available`, hoặc ghế `sold` mà đơn `EXPIRED`.
4. IPN thành công cho attempt 1 sau khi attempt 2 đã `PAID` đơn → hoàn `DUPLICATE_PAYMENT` đúng `attempt1.amount` (có thể khác `attempt2.amount` do phí phương thức).
5. Late payment, ghế còn trống → `PAID`, mã giảm giá được `confirmLate` dù đã hết lượt (`over_limit=true`).
6. Late payment, 1/3 ghế đã bán → không bán phần nào, hoàn toàn bộ, incident.
7. Late payment sau khi suất bị huỷ → hoàn, không reacquire.
8. VNPay `vnp_Amount` lệch 100 lần (lỗi quy đổi) → `AMOUNT_MISMATCH`, `04`.
9. IPN chữ ký sai nhưng giao dịch thật thành công (lỗi encode phía ta) → polling `+2m` bắt được, đơn `PAID`; burst sai chữ ký → incident.
10. Cổng trả `PENDING` mãi → hết job polling, đối soát D+1 xử lý; khách thấy "đang xác nhận".
11. Đơn tổng 0đ (giảm 100%) → `PAID` không qua cổng; phí dịch vụ 0.
12. Mã `FIXED` lớn hơn tổng vé đủ điều kiện → giảm bằng tổng đủ điều kiện, không âm.
13. Khách mở 2 tab áp 2 mã khác nhau → chỉ mã sau cùng; mã trước `RELEASED`.
14. Áp mã sau khi đã tạo attempt → `ORDER_PRICING_LOCKED`.
15. Refund một phần 2 lần song song vượt trần → một thành công, một `REFUND_EXCEEDS_REFUNDABLE` (khoá `orders`).
16. Refund API timeout nhưng cổng đã hoàn → retry gọi `queryRefund` trước, không hoàn lần 2.
17. Hoàn hàng loạt: consumer `show.cancelled` chạy 2 lần → không tạo refund trùng.
18. Hoàn item cuối cùng của đơn → hoàn kèm phí thanh toán (nếu chính sách cho), đơn `REFUNDED`.
19. Mã hoá đơn: hoàn một phần đơn có 2 thuế suất → hoá đơn điều chỉnh tách đúng theo thuế suất.
20. Khách gửi yêu cầu hoàn lúc `starts_at − 23h59m` → `REFUND_WINDOW_CLOSED`; admin tạo refund cùng thời điểm → được; refund `EVENT_CANCELLED` sau giờ diễn → được.
21. Khách chưa xác minh SĐT gọi `POST /me/orders` → `403 PHONE_NOT_VERIFIED`, **không** có hold nào được tạo.
22. `tickets.issued` đến 2 lần, hoặc đến khi đơn đã `PARTIALLY_REFUNDED` → không đổi trạng thái (consumer chỉ chuyển từ `PAID`).
23. Đơn `admin_comp` → `total=0`, attempt `FREE`, `attribution` null, không vào đối soát cổng.
24. Đồng hồ: `vnp_CreateDate` dùng GMT+7 bất kể TZ server (container UTC).

### 11.2 Property-based test (fast-check) cho `priceOrder`

Generator: 1–10 item, `unitPrice ∈ [0, 50_000_000]` (bước 1.000 và cả giá lẻ), mọi loại promotion với tham số biên (`bps ∈ {1, 9999, 10000}`, `fixed` > tổng), scope ngẫu nhiên, service fee hai loại, payment fee `bps ∈ [0, 500]`, `fixed ∈ [0, 10_000]`, `passToCustomer` ngẫu nhiên.

Bất biến:
1. Mọi giá trị là `bigint` ≥ 0.
2. `total = subtotal − discount + serviceFee + paymentFee`.
3. `0 ≤ discount ≤ eligibleSubtotal ≤ subtotal`; với `PERCENT` có trần: `discount ≤ max_discount_amount`.
4. `Σ item.discount = discount`, `item.discount ≤ item.unitPrice`, item ngoài scope có `discount = 0`.
5. `Σ item.serviceFee = serviceFee`; item `net = 0` ⇒ `serviceFee = 0` với `PER_TICKET_FIXED`.
6. Tất định: cùng input (kể cả hoán vị thứ tự item) ⇒ cùng tổng; phân bổ chỉ phụ thuộc `key`.
7. Đơn điệu: tăng `percent_bps` không làm tăng `total`; thêm item không làm giảm `subtotal`.
8. `passToCustomer = false` ⇒ `paymentFee = 0` và `providerFeeEstimate` không đổi.
9. `BUY_N_GET_M`: số item miễn phí = `floor(q/(N+M))*M`, và là các item rẻ nhất.
10. Làm tròn: `pct(x, bps)` lệch so với `x*bps/10000` thực ≤ 0,5 VND.
11. Refund: với mọi chuỗi refund hợp lệ sinh ngẫu nhiên, `Σ amount ≤ total` và `refundable(item)` không âm.

Kèm bảng test ví dụ cố định (golden) cho các case kế toán đã duyệt.

### 11.3 Kiểm thử exactly-once / webhook

**Tầng 1 — tích hợp với Postgres thật (Testcontainers) + `FakeProvider`:**
- Gửi cùng một IPN thành công 50 lần song song (`Promise.all`) → đúng 1 transition `PAID`, đúng 1 dòng outbox `order.paid`, `sold_count` tăng đúng `qty`, 49 phản hồi `DUPLICATE`.
- IPN + 3 job query + return-query đồng thời → như trên.
- IPN thành công song song với `onHoldExpiring` (lặp 200 lần, chèn trễ ngẫu nhiên) → kiểm bất biến case 11.1.3 bằng truy vấn tồn kho.
- Kill process giữa `apply` (inject lỗi sau `convertHoldToSold`) → rollback; IPN retry thành công.
- Thứ tự đảo: FAILED rồi SUCCESS; SUCCESS rồi FAILED (FAILED bị bỏ qua).
- Sai chữ ký, sai amount, `provider_ref` không tồn tại, body hỏng → đúng mã phản hồi theo bảng §4.2 cho từng adapter.

**Tầng 2 — contract test adapter:** vector chữ ký cố định (lấy từ tài liệu/sandbox) cho create, IPN, query, refund của VNPay/MoMo/ZaloPay; snapshot URL VNPay; test encode ký tự đặc biệt trong `vnp_OrderInfo`.

**Tầng 3 — sandbox cổng (staging, chạy tay + nightly nếu cổng cho phép tự động hoá):**
- Môi trường: VNPay sandbox (`sandbox.vnpayment.vn`, thẻ test NCB), MoMo test (`test-payment.momo.vn`, ví/app test), ZaloPay sandbox (`sb-openapi.zalopay.vn`). IPN URL trỏ về staging công khai (không dùng tunnel cá nhân cho môi trường dùng chung).
- Kịch bản: thanh toán thành công; khách huỷ trên trang cổng; để trang cổng hết hạn; thanh toán sau khi hold hết hạn (đặt hold 1 phút ở staging); đóng trình duyệt trước return URL; chặn IPN tạm thời (firewall rule staging) để xác nhận polling bắt được; dùng chức năng "gửi lại IPN" của portal cổng nếu có (cần xác minh) để kiểm trùng; hoàn toàn phần, hoàn một phần, hoàn 2 lần một phần (MoMo); query giao dịch không tồn tại.
- Mỗi kịch bản có checklist kết quả mong đợi: trạng thái đơn, attempt, outbox, callback log, email.

**Tầng 4 — load (cùng kịch bản P2 ở `05`):** 3.000 đơn/phút với `FakeProvider` gửi IPN trễ ngẫu nhiên 0–30s + 5% trùng + 1% đến sau hết hạn → 0 vi phạm bất biến, p99 IPN < 500ms.

**Giám sát sau triển khai (05):** chỉ số `payment_ipn_total{provider,outcome}`, `payment_attempt_pending_age_seconds`, `orders_paid_without_tickets` (đơn `PAID` > 5 phút chưa `FULFILLED`), `refund_manual_required_total`; cảnh báo khi có `payment_incident` mới.

---

## 12. Đề xuất thay đổi spec nền

1. **Mũi tên "thanh toán thất bại → CANCELLED" (master §4):** đề xuất ghi rõ một attempt thất bại **không** huỷ đơn; đơn chỉ `CANCELLED` khi khách huỷ hoặc ≥ 5 attempt thất bại liên tiếp. Khách vẫn đổi phương thức được khi còn giữ chỗ (§3.2).
2. **Thanh toán muộn cho đơn `CANCELLED`:** master chỉ nói về `EXPIRED`. Đề xuất: đơn `CANCELLED` (khách chủ động huỷ) nhận tiền muộn ⇒ luôn hoàn tự động, không giữ lại chỗ (không thêm chuyển `CANCELLED → PAID`).
3. **Hoàn tiền tự động cho thanh toán muộn/trùng là bắt buộc ở P1**, không chờ P3 (master §7 xếp "Hoàn tiền" vào P3). P1 chỉ cần đường `PROVIDER_API` + incident; UI hoàn tiền admin vẫn để P3.
4. **Mã giảm giá cơ bản (`PERCENT`/`FIXED`, 1 mã/đơn) vào P1**; master P3 ghi "mã giảm giá nâng cao" nhưng P1 không liệt kê mã giảm giá cơ bản — đề xuất ghi rõ.
5. **Hoá đơn điện tử:** master §3 sơ đồ ghi "giai đoạn 2", §7/§8 ghi P3 — đề xuất thống nhất P3. Đồng thời thêm vào §9 giả định "thời điểm/đối tượng xuất hoá đơn cho vé cần tư vấn thuế" (vé có thể là chứng từ thay hoá đơn; quy định sửa đổi theo NĐ 70/2025).
6. **Một đơn = một suất diễn** (§0.5): đề xuất thêm vào master §4 vì ảnh hưởng `01` (hold) và `03` (phát vé).
7. ~~Hook `onHoldExpiring` và thứ tự khoá toàn hệ thống~~ — đã đưa vào master §5.6–5.7.
8. **Kích hoạt void vé khi hoàn tiền:** 02 chốt `refund.approved` (mang `voidReason`) là event để `tickets` void vé, và `refund.completed` là event khi tiền đã trả. `03-tickets-checkin.md` hiện void khi nhận `refund.completed` — đề xuất 03 chuyển sang `refund.approved` (lý do: `APPROVED → SUCCEEDED` có thể kéo dài nhiều ngày khi chuyển khoản thủ công) và giữ `refund.completed` cho email `refund_completed`.
9. **Tiền trong JSON là string** (§9): đề xuất thêm vào master §6 (quy ước API) vì ảnh hưởng mọi module.
