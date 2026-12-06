# dticket — Spec kỹ thuật tổng thể

> Ngày: 2026-11-15 · Trạng thái: bản nháp chờ duyệt
>
> **Đã thay thế một phần (ghi 2026-12-06, GO-API-141).** D2 (TypeScript / NestJS / Next.js) thay bằng backend Go (`backend/cmd/*`, spec `2026-11-17-go-backend-design.md`) và các app web tĩnh Vite sau nginx (`apps/*`). D10 (AWS ECS / RDS / ElastiCache / CloudFront) thay bằng GCP (GKE Autopilot, Cloud SQL, Memorystore, Managed Kafka; overlay `deploy/k8s/overlays/prod-gcp`, spec `2026-12-03-scalable-deploy-gcp-design.md`). Hệ thống như đang chạy: [`docs/system/`](../../system/README.md). Phần còn lại giữ làm lịch sử thiết kế.
> Tài liệu nền. Spec chi tiết từng phân hệ nằm trong `docs/superpowers/specs/dticket/`:
>
> | File | Phạm vi |
> |---|---|
> | `01-catalog-inventory.md` | Sự kiện, địa điểm, sơ đồ ghế, loại vé, giữ chỗ, chống bán vượt, phòng chờ |
> | `02-orders-payments.md` | Đơn hàng, thanh toán (VNPay/MoMo/ZaloPay), mã giảm giá, hoàn tiền, hoá đơn điện tử |
> | `03-tickets-checkin.md` | Phát hành vé điện tử QR, chuyển nhượng, ứng dụng soát vé offline, thông báo |
> | `04-frontend-apps.md` | Web mua vé, trang quản trị (backoffice), luồng màn hình, hợp đồng API |
> | `05-platform-nfr.md` | Hạ tầng, bảo mật, tuân thủ, quan sát hệ thống, kiểm thử, triển khai |
> | `06-waiting-room.md` | Phòng chờ ảo: hàng chung, bốc số, van đổi vé, chống bot, khôi phục, vận hành |
>
> Khi tài liệu này và spec phân hệ mâu thuẫn, **tài liệu này thắng**. Spec phân hệ chỉ được thêm chi tiết.

---

## 1. Mục đích và bối cảnh

Chủ hệ thống là **một đơn vị tổ chức sự kiện**, tự bán vé cho các sự kiện của mình (hoà nhạc, hội thảo, thể thao, kịch). Hệ thống thay thế việc phụ thuộc vào nền tảng bên thứ ba như Ticketbox: giữ khách hàng, dữ liệu và phí dịch vụ về phía mình.

Tham khảo: Ticketbox (ticketbox.vn) — tìm kiếm sự kiện theo danh mục, trang chi tiết sự kiện, chọn loại vé hoặc chọn ghế trên sơ đồ, giữ chỗ có đếm ngược, thanh toán qua ví và cổng nội địa, vé điện tử QR trong mục "Vé của tôi", soát vé tại cổng.

### Mục tiêu
- Khách mua vé trên web (desktop + mobile) từ đầu đến cuối: tìm sự kiện → chọn vé/ghế → giữ chỗ → thanh toán → nhận vé QR.
- **Không bao giờ bán vượt** số ghế/số vé, kể cả khi mở bán đồng loạt (flash sale).
- Chịu tải mở bán sự kiện lớn: thiết kế cho **50.000 người truy cập đồng thời, ~3.000 đơn thành công/phút** ở đỉnh (giả định — xem §9).
- Ban tổ chức tự tạo sự kiện, cấu hình sơ đồ ghế, giá, mã giảm giá, theo dõi doanh thu theo thời gian thực.
- Soát vé tại cổng nhanh (< 1 giây/lượt), **hoạt động khi mất mạng**, chống quét trùng.

### Không làm (non-goals)
- Không phải marketplace nhiều ban tổ chức (không có onboarding ban tổ chức bên ngoài, không chia tiền, không duyệt sự kiện của bên thứ ba).
- Không làm ứng dụng mobile native cho người mua ở giai đoạn đầu (web responsive + PWA đủ dùng).
- Không làm chợ bán lại vé (resale) ở giai đoạn đầu; chỉ hỗ trợ chuyển nhượng vé (giai đoạn P3).
- Không tự xử lý dữ liệu thẻ (không lưu PAN) — mọi thanh toán thẻ đi qua trang của cổng thanh toán.

### Thất bại dù "chạy được" (anti-goals)
- Bán vượt chỗ hoặc một ghế bán cho hai người.
- Khách đã bị trừ tiền nhưng không có vé (hoặc có vé mà hệ thống không ghi nhận tiền).
- Hệ thống sập ngay phút mở bán.
- Vé giả / vé chụp màn hình được quét vào cổng hai lần.

---

## 2. Quyết định chính (lựa chọn của người thiết kế — có thể đổi)

| # | Quyết định | Lý do |
|---|---|---|
| D1 | **Modular monolith** (một backend, chia module rõ ràng) thay vì microservices | Một đội nhỏ; ranh giới module cho phép tách sau. Hàng đợi và worker chạy cùng codebase, khác process. |
| D2 | ~~**TypeScript toàn bộ**~~ (đã thay: Go + Vite, xem banner):  NestJS (API + worker), Next.js (web + admin), monorepo pnpm + Turborepo | Một ngôn ngữ, chia sẻ kiểu dữ liệu/DTO giữa FE và BE. |
| D3 | **PostgreSQL 16 là nguồn sự thật** cho tồn kho, đơn, vé. Redis 7 chỉ làm cache, phòng chờ, rate limit, khoá ngắn hạn | Tính đúng đắn tồn kho dựa vào transaction của Postgres, không dựa vào Redis. |
| D4 | **Chống bán vượt bằng câu UPDATE có điều kiện** trong Postgres (xem §5) | Đơn giản, đúng tuyệt đối. Một dòng mỗi loại vé đủ nhanh dưới ~60 UPDATE/s; trên ngưỡng đó dùng bucket hoặc giảm tốc độ phòng chờ. |
| D5 | **Phòng chờ ảo (virtual waiting room)**: **một hàng chung cho mọi sự kiện** (`queueId = main`), bật theo đợt mở bán (session). Mô hình **bốc số + con số "đang phục vụ" công bố qua CDN**, van token bucket ở cửa đổi vé, chạy trong dịch vụ riêng `apps/queue`. Chi tiết ở `06-waiting-room.md`. Phải **đăng nhập trước khi vào hàng**; khi Redis lỗi, phòng chờ **đóng (fail closed)**: không ai vào checkout, trang sự kiện và sơ đồ ghế vẫn xem được | Bảo vệ DB khỏi đỉnh tải; công bằng theo thứ tự vào hàng; không để lỗi hạ tầng biến thành cửa mở cho bot. |
| D6 | Cổng thanh toán: **VNPay + MoMo** (MVP), **ZaloPay** (P3), qua một interface `PaymentProvider` | Phổ biến nhất ở VN; VNPay phủ thẻ nội địa, thẻ quốc tế, QR ngân hàng. |
| D7 | **Vé QR ký số Ed25519**, xác thực offline trên thiết bị soát vé | Soát vé không phụ thuộc mạng; vé giả không qua được chữ ký. |
| D8 | Ứng dụng soát vé là **PWA** (Next.js, camera qua `getUserMedia`, IndexedDB) | Không cần phát hành qua App Store; chạy trên điện thoại Android/iOS của nhân viên. |
| D9 | Job nền bằng **BullMQ** trên Redis; sự kiện nội bộ qua **transactional outbox** trong Postgres | Không mất sự kiện (gửi email, phát vé) khi process chết giữa chừng. |
| D10 | ~~Hạ tầng: container (Docker) trên **AWS ap-southeast-1**~~ (đã thay: GCP, xem banner) (ECS Fargate, RDS Postgres, ElastiCache Redis, S3, CloudFront) | Có sẵn dịch vụ quản lý; xem §8 về yêu cầu dữ liệu tại VN. |
| D11 | Đăng nhập người mua bằng **OTP email / OTP số điện thoại + Google**; không bắt buộc mật khẩu. **Không có guest checkout**: phải đăng nhập và có số điện thoại đã xác minh trước khi giữ chỗ. Turnstile bật cho OTP SMS ngay từ P1 (chống SMS pumping) | Giảm ma sát khi mua; số điện thoại cần cho chống gian lận và giới hạn vé theo người. |
| D12 | Tiền lưu bằng **số nguyên VND** (`bigint`), không dùng số thực | VND không có phần lẻ; tránh lỗi làm tròn. |

---

## 3. Kiến trúc tổng thể

```
                    ┌──────────────── CloudFront (CDN, WAF) ─────────────────┐
                    │                                                         │
   Người mua ──► web (Next.js, SSR/ISR)        Ban tổ chức ──► admin (Next.js) │
   Nhân viên cổng ──► checkin (PWA)                                           │
                    └──────────────┬──────────────────────────────────────────┘
                                   │ HTTPS / JSON (REST, OpenAPI)
                         ┌─────────▼──────────┐
                         │   api (NestJS)     │  ◄── IPN/webhook VNPay, MoMo, ZaloPay
                         │  module: identity, │
                         │  catalog, inventory│
                         │  waiting-room,     │
                         │  orders, payments, │
                         │  promotions,       │
                         │  tickets, checkin, │
                         │  notifications,    │
                         │  reporting, admin  │
                         └──┬───────┬─────────┘
                            │       │
              ┌─────────────▼─┐   ┌─▼──────────────┐     ┌──────────────────┐
              │ PostgreSQL 16 │   │   Redis 7      │◄───►│ worker (NestJS)  │
              │ (nguồn sự thật│   │ cache, hàng    │     │ BullMQ: hết hạn  │
              │  + outbox)    │   │ chờ, BullMQ    │     │ giữ chỗ, phát vé,│
              └───────────────┘   └────────────────┘     │ email, đối soát, │
                                                         │ outbox relay     │
                                                         └──────┬───────────┘
                                                                │
                                   S3 (ảnh, PDF vé) · Email (SES) · SMS (eSMS/SpeedSMS)
                                   · Hoá đơn điện tử (giai đoạn P3)
```

### Ứng dụng trong monorepo

```
apps/
  api/        NestJS HTTP API
  worker/     NestJS standalone app: BullMQ processors, cron, outbox relay
  web/        Next.js — trang người mua
  admin/      Next.js — backoffice ban tổ chức
  checkin/    Next.js PWA — soát vé (static export, phục vụ từ S3 + CloudFront, không cần ECS)
  queue/      NestJS + Fastify — phòng chờ ảo; 2 vai trò: queue-http, queue-controller (06)
packages/
  platform/   nạp env (zod), logger, OpenTelemetry, client feature flag — dùng chung api/worker
  db/         Prisma schema, migrations, seed
  contracts/  DTO + zod schema dùng chung FE/BE, OpenAPI sinh từ đây
  domain/     logic thuần (tính giá, quy tắc giảm giá, ký/verify QR) — không phụ thuộc framework
  ui/         component React dùng chung (web, admin, checkin)
  config/     eslint, tsconfig, prettier dùng chung
infra/        Terraform (AWS), docker-compose cho local
tools/        script phát triển, k6 load test, mock cổng thanh toán
ops/runbooks/ runbook vận hành (ngày mở bán, sự cố thanh toán, ...)
```

**Kết nối dữ liệu:** `api`/`worker` → **PgBouncer** (transaction pooling) → PostgreSQL. Redis tách 2 nhóm, cluster mode tắt: `redis-core` (noeviction — BullMQ, phòng chờ, rate limit, idempotency) và `redis-cache` (LRU — cache trang, ISR, availability). Có thể dùng engine Valkey (rẻ hơn ~20%).

**ORM:** Prisma cho CRUD thông thường; **SQL thuần (`$queryRaw`) cho các đường nóng** của tồn kho và giữ chỗ (cần `UPDATE ... WHERE ... RETURNING` và kiểm soát lock chính xác).

### Quy tắc ranh giới module
- Mỗi module NestJS sở hữu bảng của mình; module khác **không** truy vấn thẳng bảng đó mà gọi service public của module.
- Ngoại lệ có chủ đích: `reporting` đọc trực tiếp (read-only) qua các view SQL.
- Giao tiếp bất đồng bộ giữa module qua **domain event** ghi vào bảng `outbox` trong cùng transaction với thay đổi dữ liệu.

---

## 4. Mô hình dữ liệu cốt lõi

Chỉ liệt kê thực thể và quan hệ chính; spec phân hệ định nghĩa cột chi tiết. Mọi bảng có `id uuid` (UUIDv7, sắp xếp được theo thời gian), `created_at`, `updated_at`.

```
venue 1─* venue_section 1─* seat                  (sơ đồ vật lý, tái dùng nhiều sự kiện)
event 1─* show (suất diễn: ngày giờ cụ thể, gắn 1 venue)
show  1─* ticket_type (hạng vé: giá, sức chứa nếu GA, thời gian mở/đóng bán, giới hạn/đơn)
show  1─* show_seat (bản sao trạng thái ghế cho suất này: available|held|sold|blocked,
                    gắn ticket_type để biết giá)
customer 1─* order 1─* order_item (mỗi item = 1 vé: ticket_type + show_seat nếu có ghế)
order 1─1 hold (giữ chỗ đang hiệu lực, có expires_at)
order 1─* payment_attempt (mỗi lần chuyển sang cổng thanh toán)
order 1─* ticket (phát hành sau khi đã thanh toán; mỗi order_item có đúng 1 ticket
                  đang hiệu lực, các bản cũ (VOID/TRANSFERRED) giữ lại làm lịch sử)
ticket 1─* checkin_scan
promotion 1─* promo_code ; order *─1 promo_code (tuỳ chọn)
refund *─1 order
staff_user *─* role qua staff_role_assignment (RBAC cho admin & checkin; có thể giới hạn
                    theo event_id)
customer 1─* consent_record ; customer 1─* data_deletion_request   (tuân thủ BVDLCN)
order có `channel` (web | admin_comp | box_office) và `attribution` (UTM, referrer) phục vụ báo cáo
audit_log, outbox
```

### Trạng thái đơn hàng (máy trạng thái chuẩn — mọi phân hệ dùng chung)

```
          tạo đơn + giữ chỗ OK
  ┌──────────► PENDING_PAYMENT ──── thanh toán thành công ───► PAID ──► (phát vé) ──► FULFILLED
  │                 │   │                                       │
  │       hết hạn   │   │ khách huỷ / 5 lần thanh toán lỗi liên  │ hoàn tiền
  │                 │   │ tiếp (1 lần lỗi KHÔNG huỷ đơn)         │
  │                 ▼   ▼                                       ▼
  │              EXPIRED  CANCELLED                       REFUNDED / PARTIALLY_REFUNDED
```

- Chuyển trạng thái chỉ qua `OrderStateMachine` trong module `orders`; mỗi lần chuyển ghi `order_status_history`.
- **Thanh toán đến muộn** (IPN thành công sau khi đơn đã `EXPIRED`): thử giữ lại đúng chỗ cũ; nếu còn → `PAID`; nếu đã bán cho người khác → tự động hoàn tiền và ghi sự cố. Đơn khách **đã chủ động huỷ** (`CANCELLED`) mà tiền về muộn → luôn hoàn tiền tự động, không giữ lại chỗ. Chi tiết ở `02-orders-payments.md`.
- Một đơn chỉ thuộc **đúng một suất diễn** (`show`).
- Hoàn tiền: vé bị huỷ (`VOID`) khi hoàn tiền **được duyệt** (`refund.approved`, mang `voidReason`), không đợi tiền về; `refund.completed` chỉ dùng để gửi email và làm lưới an toàn.

- `PAID → FULFILLED` chỉ được kích hoạt bởi sự kiện `tickets.issued` từ module `tickets`.

### Vòng đời sự kiện
`DRAFT → PUBLISHED → ON_SALE ⇄ SOLD_OUT → ENDED`, và `CANCELLED` từ bất kỳ trạng thái nào trước `ENDED`. `SOLD_OUT` quay lại `ON_SALE` khi hold được nhả. Quyền hạn từng trạng thái ở `01-catalog-inventory.md`.

### Trạng thái vé
- `VALID → CHECKED_IN`
- `VALID → VOID` (lý do: `REFUND` | `REISSUE` | `SHOW_CANCELLED` | `ADMIN`)
- `VALID → TRANSFERRED` (chuyển nhượng, P3 — vé mới phát hành với `version + 1`)
- `CHECKED_IN → VOID` chỉ admin, hoặc khi suất diễn bị huỷ giữa chừng.

Khoá ký QR (D7): private key Ed25519 lưu trong **Secrets Manager, mã hoá bằng KMS (envelope)**; **chỉ `worker`** nạp khoá và ký trong bộ nhớ. Không gọi KMS cho từng vé (giới hạn tốc độ KMS ≈ 125 vé/s sẽ nghẽn khi phát vé hàng loạt). Spec 03 cập nhật theo quyết định này.

### Ràng buộc DB chống bán vượt (bắt buộc, không chỉ phát hiện)
- `CHECK (held_count >= 0 AND sold_count >= 0 AND held_count + sold_count <= capacity)` trên `ticket_type`.
- Unique index một phần: tối đa 1 ticket `VALID`/`CHECKED_IN` cho mỗi `show_seat_id`.

---

## 5. Tồn kho, giữ chỗ, chống bán vượt (nguyên tắc chung)

1. **Vé không ghế (GA / theo khu):** `ticket_type` có `capacity`, `held_count`, `sold_count`. Giữ chỗ là một câu:
   ```sql
   UPDATE ticket_type
      SET held_count = held_count + $qty
    WHERE id = $id
      AND held_count + sold_count + $qty <= capacity
   RETURNING id;
   ```
   Không trả về dòng nào = hết vé. Khi thanh toán xong: `held_count -= qty, sold_count += qty` trong cùng transaction với chuyển đơn sang `PAID`.
   **Hot row:** một dòng cho mỗi loại vé đủ nhanh khi dưới ~60 UPDATE/s (dòng bị khoá 3–8 ms suốt transaction tạo đơn). Trên ngưỡng đó, chia sức chứa thành N bucket (`ticket_type_bucket`, mỗi bucket cùng CHECK chống bán vượt, vẫn là UPDATE có điều kiện nên D4 giữ nguyên) hoặc giảm tốc độ cho vào của phòng chờ. Ngưỡng cụ thể ở `01-catalog-inventory.md`.
2. **Vé có ghế:** `ticket_type` có ghế **không** dùng `held_count`/`sold_count` (capacity NULL); `show_seat` là nguồn sự thật duy nhất. Giữ một tập ghế bằng cách khoá theo thứ tự xác định rồi cập nhật:
   ```sql
   WITH picked AS (
     SELECT id FROM show_seat
      WHERE show_id=$show AND id = ANY($seat_ids) AND status='available'
      ORDER BY id
      FOR UPDATE SKIP LOCKED
   )
   UPDATE show_seat s SET status='held', hold_id=$hold
     FROM picked WHERE s.id = picked.id
   RETURNING s.id;
   ```
   Số dòng trả về khác số ghế yêu cầu → rollback toàn bộ, báo ghế đã bị lấy. (`ORDER BY id` tránh deadlock khi hai người chọn tập ghế chồng nhau.)
3. **Giới hạn theo khách:** bảng `customer_show_quota (show_id, customer_id, held_qty, sold_qty)` và quy tắc **mỗi khách chỉ có 1 hold đang hiệu lực cho mỗi suất**.
4. **Thời gian giữ chỗ:** mặc định 10 phút (cấu hình theo sự kiện). Hết hạn được giải phóng bởi (a) job hẹn giờ BullMQ cho từng hold và (b) job quét định kỳ mỗi 30 giây làm lưới an toàn. Logic giải phóng phải idempotent.
5. **Đếm ngược phía client** chỉ để hiển thị; server là nơi duy nhất quyết định hết hạn.
6. **Thứ tự khoá toàn hệ thống** (chống deadlock — mọi transaction, kể cả release/convert/admin, khoá theo đúng thứ tự này):
   1. `order` → 2. `payment_attempt` → 3. `customer_show_quota` → 4. `hold` → 5. `ticket_type` / `ticket_type_bucket` (theo `(id, bucket_no)` tăng dần) → 6. `show_seat` (theo `id` tăng dần, `ORDER BY id FOR UPDATE`) → 7. `promotion` → `promo_code` → `promo_customer_usage`.
   Isolation READ COMMITTED; đường nóng đặt `lock_timeout = 2s` và trả `503 INVENTORY_BUSY` (retryable) khi quá hạn.
   Để giữ khoá dòng `ticket_type` ngắn nhất: `orders` **tính giá và kiểm mã giảm giá (chỉ đọc) trước** khi gọi `createHold`; `orderId` được sinh trước và truyền vào `createHold` (`hold.order_id` NOT NULL UNIQUE).
7. **Hết hạn giữ chỗ:** job hết hạn (của `inventory`) không tự nhả hold gắn với đơn; nó gọi sang `orders`. `orders` mở transaction, khoá `order` trước, chuyển `PENDING_PAYMENT → EXPIRED` rồi gọi `inventory.releaseHold` trong cùng transaction (đúng thứ tự khoá ở mục 6, nên không deadlock với đường IPN). Hợp đồng đã thống nhất giữa `01` và `02`: `createHold(tx, {orderId, showId, customerId, items?, seats?})`, `convertHoldToSold(tx, holdId) → boolean`, `releaseHold(tx, holdId, reason?) → boolean`, `reacquire(tx, showId, items, {orderId, customerId}) → boolean` (thanh toán muộn: bán thẳng, all-or-nothing, hold cũ giữ `EXPIRED`), hook `orders.onHoldExpiring(holdId)`.
8. **Phòng chờ** điều tiết số người được vào checkout mỗi giây để các câu UPDATE trên không bị nghẽn lock. Khi phòng chờ đang bật (trạng thái khác `OFF`), **mọi** API giữ chỗ/tạo đơn của mọi sự kiện đòi admission token. Có hai van: **van 1** giới hạn số admission mới mỗi giây, **van 2** giới hạn số lượt tạo đơn (theo từng admission và cho toàn hệ thống). Postgres giữ bản sao bền của mọi số đã phát và admission, để Redis mất dữ liệu không làm ai mất chỗ. Spec đầy đủ: `06-waiting-room.md`.

---

## 6. Hợp đồng API (quy ước)

- REST/JSON, tiền tố `/v1`. OpenAPI sinh từ `packages/contracts`; FE dùng client sinh tự động.
- Nhóm route: `/v1/public/*` (không cần đăng nhập: danh sách sự kiện, chi tiết, sơ đồ ghế), `/v1/me/*` (người mua), `/v1/admin/*` (nhân viên, RBAC), `/v1/checkin/*` (thiết bị soát vé), `/v1/webhooks/{provider}` (IPN cổng thanh toán).
- **Idempotency:** mọi POST tạo đơn / giữ chỗ / thanh toán / hoàn tiền nhận header `Idempotency-Key`; server lưu kết quả 24 giờ.
- Lỗi theo dạng `{ "error": { "code": "SEAT_UNAVAILABLE", "message": "...", "details": {...} } }`; danh sách `code` là một phần của contracts.
- Thời gian là ISO-8601 có múi giờ; hiển thị theo `Asia/Ho_Chi_Minh`.
- Tiền trong JSON truyền dạng **chuỗi số nguyên** VND (`"1500000"`) để không mất chính xác với `bigint`.
- Phân trang theo cursor: `?cursor=&limit=` → `{ items, nextCursor }`.
- Xác thực: access token JWT ký EdDSA (15 phút, công bố JWKS) + refresh token xoay vòng trong cookie httpOnly (dùng lại token cũ → thu hồi cả chuỗi), áp dụng cho cả người mua và nhân viên. Nhân viên admin bắt buộc 2FA (TOTP).
- `web` và `admin` chạy trên ECS Fargate sau CloudFront; cache ISR dùng chung qua Redis (vẫn phù hợp D3 — Redis chỉ là cache).

---

## 7. Giai đoạn phát hành

| Giai đoạn | Nội dung | Mục tiêu |
|---|---|---|
| **P0 — Nền móng** | Monorepo, CI, hạ tầng local + staging (tài khoản AWS tách theo môi trường, GitHub OIDC), schema DB, identity, khung admin, mock cổng thanh toán (dùng cho dev và load test vì sandbox không cho load) | Deploy được "hello world" lên staging qua pipeline |
| **P1 — MVP bán vé** | Catalog, vé GA + vé có ghế, giữ chỗ, đơn hàng, VNPay + MoMo, vé QR qua email + "Vé của tôi", mã giảm giá cơ bản (`PERCENT`/`FIXED`, 1 mã/đơn), **hoàn tiền tự động** cho thanh toán muộn/trùng, PWA soát vé offline, báo cáo doanh thu cơ bản, xuất CSV đơn/người tham dự (dự phòng tại cổng, đối soát thủ công) | Bán được một sự kiện thật cỡ vừa (≤ 5.000 vé) |
| **P2 — Mở bán lớn** | Phòng chờ ảo, load test 50k đồng thời, chống bot (Turnstile, rate limit), giới hạn vé theo người | Mở bán concert lớn an toàn |
| **P3 — Vận hành đầy đủ** | Giao diện hoàn tiền cho admin (toàn phần/một phần, hàng loạt khi huỷ suất), chuyển nhượng vé, mã giảm giá nâng cao, ZaloPay, hoá đơn điện tử, báo cáo nâng cao, xuất dữ liệu | Thay thế hoàn toàn nền tảng bên thứ ba |

Kế hoạch triển khai chi tiết: `docs/superpowers/plans/2026-11-15-dticket-plan.md`.

---

## 8. Ràng buộc

- **Pháp lý VN:**
  - Bảo vệ dữ liệu cá nhân: Nghị định 13/2023/NĐ-CP và Luật Bảo vệ dữ liệu cá nhân (hiệu lực 01/01/2026) — cần đồng ý rõ ràng khi thu thập, chính sách quyền riêng tư, quy trình xử lý yêu cầu xoá dữ liệu, đánh giá tác động khi chuyển dữ liệu ra nước ngoài (liên quan lựa chọn AWS Singapore — **cần tư vấn pháp lý xác nhận**, phương án thay thế là cloud trong nước như Viettel IDC / FPT Cloud). GA4, Meta Pixel, Sentry, Cloudflare Turnstile và Google OAuth cũng đưa dữ liệu ra nước ngoài, nên đưa vào cùng đợt rà soát pháp lý.
  - Hoá đơn điện tử theo Nghị định 123/2020/NĐ-CP (và sửa đổi) qua nhà cung cấp được cấp phép (VNPT / Viettel / MISA) — giai đoạn P3.
  - Cổng thanh toán yêu cầu ký hợp đồng merchant; thời gian duyệt có thể vài tuần — **bắt đầu thủ tục ngay ở P0**.
- **Bảo mật thanh toán:** chỉ dùng redirect/hosted page của cổng → phạm vi PCI DSS ở mức SAQ A.
- **Ngôn ngữ giao diện:** tiếng Việt (mặc định) + tiếng Anh.

---

## 9. Giả định cần xác nhận

Những điểm này người thiết kế tự chọn; nếu sai sẽ ảnh hưởng thiết kế:

1. Quy mô đỉnh 50.000 người đồng thời / 3.000 đơn mỗi phút. Nếu sự kiện thường chỉ vài nghìn vé, P2 có thể lùi lại.
2. Có cả sự kiện ngồi theo ghế và sự kiện đứng (GA).
3. Mỗi đơn tối đa 10 vé (cấu hình theo loại vé), mỗi tài khoản có thể bị giới hạn tổng số vé theo suất.
4. Phí dịch vụ/phí thanh toán có thể cộng vào giá cho khách (cấu hình theo sự kiện).
5. Vé không ghi tên người tham dự ở MVP (có thể bật "vé định danh" ở P3).
6. Đội phát triển 3–6 kỹ sư TypeScript.
7. Giới hạn gửi SES nâng lên ≥ 100 email/s và hạn mức SMS brandname đủ cho ngày mở bán; có hotline kỹ thuật VNPay/MoMo trong ngày mở bán.
8. Thời điểm xuất hoá đơn điện tử (khi thanh toán hay khi sự kiện diễn ra) — **cần tư vấn thuế**.

---

## 10. Để người xây dựng tự quyết

- Thư viện UI cụ thể (gợi ý: Tailwind + shadcn/ui), thư viện vẽ sơ đồ ghế (gợi ý: SVG thuần + `react-zoom-pan-pinch`).
- Cấu trúc thư mục bên trong mỗi module NestJS.
- Nhà cung cấp SMS/email cụ thể, miễn bọc sau interface.
- Chi tiết dashboard giám sát.
