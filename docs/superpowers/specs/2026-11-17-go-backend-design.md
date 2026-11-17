# dticket — Chuyển backend sang Go

Ngày: 2026-11-17 · Trạng thái: chờ duyệt

## 1. Mục đích

Chủ dự án quyết định toàn bộ backend dticket viết bằng Go. Hiện chỉ có phòng chờ đã code (TypeScript/NestJS, ~7.600 dòng + ~6.400 dòng test). Phần còn lại (api, identity, catalog, worker) chưa code, nên chuyển ngay bây giờ là rẻ nhất.

Việc tiếp theo chủ dự án muốn: **đăng nhập → chọn sự kiện đang bán → vào hàng chờ**. Luồng này được làm bằng Go ngay sau khi port xong phòng chờ.

## 2. Mục tiêu / không làm / thất bại nếu

- **Mục tiêu:** backend Go giữ nguyên hợp đồng HTTP `/wr/v1/*`, `/admin/v1/waiting-room/*`, `/internal/*`, `/v1/me/orders`; trang chờ và kịch bản k6 chạy không sửa.
- **Mục tiêu:** đăng nhập OTP (email/SMS, dev in mã ra log), danh sách sự kiện đang bán, nút "Mua vé" dẫn vào trang chờ.
- **Mục tiêu:** `docker compose up` chạy cả stack (yêu cầu trước đó), image Go nhỏ.
- **Không làm lúc này:** Google OAuth, thanh toán thật, worker phát vé, app mobile (chọn framework khi tới bước đó; đề xuất Expo).
- **Thất bại nếu:** bản Go chậm hơn hoặc mất tính đúng so với bản TS (idempotency, không phát trùng số, RECOVERING dựng lại từ PG, fail-closed guard).

## 3. Các cách đã cân nhắc

| Cách | Đánh đổi | Chọn? |
|---|---|---|
| **A. Port phòng chờ trước (giữ nguyên hợp đồng + Lua), rồi xây api Go mới** | Có thước đo rõ: test cũ + e2e + k6 phải qua. Chậm có tính năng mới ~vài ngày | ✅ |
| B. Xây api Go mới trước, queue TS chạy song song, port sau | Có login sớm hơn, nhưng hai ngôn ngữ cùng sống lâu, CI và vận hành gấp đôi | |
| C. Viết lại phòng chờ theo thiết kế mới | Bỏ mất 45 ruling đã kiểm chứng, rủi ro lặp lại lỗi đã sửa | |

## 4. Thiết kế

### 4.1 Bố cục

```
backend/                      Go module github.com/dticket/backend (go 1.26)
  cmd/queue/                  WR_ROLE=http | controller (như hiện tại)
  cmd/api/                    identity + catalog + orders (stub) + admission guard
  cmd/migrate/                chạy migration
  internal/platform/          config (env), slog, pgxpool, redis client, http helpers, lỗi API
  internal/wr/core/           brake, keys, shuffle (seeded Fisher–Yates), stepper, ticket HMAC, retry
  internal/wr/store/          Redis + 36 file Lua (embed, chép nguyên văn)
  internal/wr/pg/             repo, ticket writer
  internal/wr/httpapi/        join, me, redeem, leave, status, jwks, internal, admin
  internal/wr/controller/     leader, tick, opening, recovery, order consumer, flags
  internal/guard/             AdmissionGuard (middleware net/http)
  internal/identity/          OTP, phát JWT Ed25519, JWKS, refresh cookie
  internal/catalog/           sự kiện, suất, trạng thái bán
  migrations/                 SQL (goose), embed
```

Frontend (trang chờ, web sau này) giữ TypeScript trong pnpm workspace.

### 4.2 Thư viện

`net/http` + `chi/v5`, `pgx/v5`, `go-redis/v9`, `golang-jwt/jwt/v5` (EdDSA), `log/slog`, `caarlos0/env`, `pressly/goose/v3`, `testify`. Không dùng ORM: SQL hiện tại là SQL tay, port nguyên.

### 4.3 Migration

Hai migration Prisma (`0001_waiting_room`, `0002_admin`) là SQL thuần → chuyển sang goose, giữ nguyên nội dung. Bỏ Prisma.

### 4.4 Phòng chờ (port)

Port từng module, cùng tên khái niệm, cùng biến môi trường (`WR_ROLE`, `PG_POOL_MAX`, `TRUST_PROXY_HOPS`…), cùng định dạng khoá (HMAC ticket, Ed25519 admission, kid). Lua chép nguyên văn nên logic nguyên tử trong Redis không đổi. Test TS được port sang Go (unit + integration chạy với PG/Redis của compose).

### 4.5 Api Go mới

- **Identity** theo spec 04 §4.2–4.3: `POST /v1/auth/otp/request`, `POST /v1/auth/otp/verify`, `POST /v1/auth/refresh`, `POST /v1/auth/logout`, `GET /v1/auth/.well-known/jwks.json`. Access token 15 phút (claims như mock-identity hiện tại: `sub`, `phone_verified`, `blocked`, `account_created_at`), refresh cookie `dt_rt`. Dev: `OTP_MODE=log` in mã ra log. Thay `tools/mock-identity`.
- **Catalog** (tối thiểu): `GET /v1/events?status=on_sale`, `GET /v1/events/{slug}`. Bảng `event`, `show`, `ticket_type` theo spec 01 §1.2 (chỉ cột cần), seed vài sự kiện mẫu.
- **Orders (stub):** `POST /v1/me/orders` sau AdmissionGuard, như api-stub hiện tại.

### 4.6 Luồng web (sau khi api xong)

`/login` → `/events` (đang bán) → `/events/{slug}` → "Mua vé" → `/waiting?return=/checkout/{slug}`. Hàng chờ vẫn chung `queueId="main"`: chọn sự kiện chỉ quyết định trang checkout khi tới lượt.

### 4.7 Docker compose

Mỗi binary Go một image distroless. `docker compose up` chạy: postgres, redis, migrate (one-shot), keys (one-shot, sinh khoá dev), queue-http ×2, queue-controller ×2 (thấy được leader election), api, nginx (CDN giả lập), web.

## 5. Thứ tự làm và cổng nghiệm thu

1. **Khung Go + migration + core** (config, slog, pg, redis, wr/core). Cổng: unit test core port từ `wr-core` qua.
2. **Queue HTTP.** Cổng: integration test HTTP port qua; Playwright e2e trang chờ qua với queue Go.
3. **Controller + recovery + admin.** Cổng: test controller/recovery port qua; demo 1K CCU (`ccu.js`) 1000/1000, 0 lỗi 5xx.
4. **Api: guard + orders stub + identity OTP + catalog.** Cổng: test guard port qua; đăng nhập OTP chạy đầu-cuối.
5. **Web luồng login → sự kiện → hàng chờ** + **docker compose cả stack.**
6. **Benchmark** 7 kịch bản k6, so với bản TS (`docs/benchmarks/2026-11-15-waiting-room-local.md`). Rồi **xoá code backend TS**.

## 6. Để lại cho người làm

Tên hàm, cấu trúc package con, cách tổ chức test Go; cách dựng refresh token store (PG hay Redis) miễn đúng spec 04 §4.2; giao diện các trang web (theo phong cách trang chờ mới).
