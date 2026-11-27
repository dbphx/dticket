# Benchmark local — Checkout Go (giữ chỗ + thanh toán MOCK qua phòng chờ)

> Ngày đo: 2026-11-27 (plan `2026-11-25-checkout-and-event-admin`, lượt chạy thật đầu tiên của GO-API-31)
> Công cụ: k6 0.54.0 (Docker), kịch bản `tools/loadtest/wr/checkout.js` + `analyze.mjs`, **không sửa kịch bản**.
> Lượt: `checkout-20261127-142447` (`tools/loadtest/wr/results/`, gitignored).
>
> **Đọc trước:** một laptop (Apple M1 Pro, 8 nhân, 16 GB, macOS 26.2, OrbStack VM 8 CPU / 7,8 GiB). k6, Redis,
> PostgreSQL, nginx và các process Go **dùng chung CPU và RAM**. Không có con số nào ở đây là năng lực production.

## Cách chạy

```sh
pnpm load:stack        # bench stack: postgres, redis, nginx (bench config) + backend/bin/queue ×2 (:3000, :3001),
                       # queue controller, backend/bin/api :4020 (APP_ENV=development → PAYMENT_METHODS=MOCK)
pnpm load wr-checkout  # mặc định: VUS 100, CAPACITY 1 000, BUCKETS 8, QTY 2, RATE 200, HOLD_RATE 300, TOKENS 1 500
```

Mỗi iteration là một khách: join phòng chờ → được gọi → redeem → `POST /v1/me/orders` (X-Admission-Token, 2 vé
GA) → `POST …/payments` (MOCK) → form IPN có chữ ký của trang mock → `POST /v1/payments/mock/ipn`. Sự kiện được tạo
trong `setup()` qua backoffice API (một loại vé GA 1 000 vé chia 8 bucket), không dùng chung tồn kho với seed.

## Kết quả: **PASS**

| Tiêu chí | Ngưỡng | Đo được |
|---|---|---|
| `checkout_tickets_paid` | = 1 000 | **1 000** |
| `checkout_hold_ms` p95 (latency các 201 của POST /v1/me/orders) | < 500 ms | **44,7 ms** (p50 18,4 · p99 76,4 · max 129,9) |
| `checkout_5xx` | < 0,1 % | **0** / 3 112 |
| `checkout_unexpected` | = 0 | **0** |
| `analyze.mjs`: sold_count = capacity | 1 000 | **1 000** |
| `analyze.mjs`: held_count còn lại | 0 | **0** (ticket type và 8 bucket) |
| `analyze.mjs`: ≤ 1 đơn sống / khách / suất | 1 | **1** |
| `analyze.mjs`: 10 kiểm tra của `invariants.sql` (I1–I4, I6) | 0 dòng | **0** ở cả 10 |

Khác:
- 1 400 iteration trong ~43 s (32,8 khách/s), 504 đơn PAID (2 vé/đơn; vài đơn cuối nhận ít hơn qua
  INSUFFICIENT_QUANTITY → thử lại với số còn lại), 896 khách đến sau khi hết vé nhận `SOLD_OUT`.
- `checkout_pay_ms` (tạo attempt + IPN): p50 36 ms, p95 77,8 ms, max 190 ms.
- HTTP tổng: 10 161 request, 238 req/s, p95 26,9 ms, p99 108,8 ms, max 1,06 s. Không có 5xx nào (cả phòng chờ:
  `wr_5xx` 0 / 7 025). Các non-2xx đều là trả lời theo hợp đồng: 996 × 409 trên `order` (SOLD_OUT /
  INSUFFICIENT_QUANTITY), 100 × 429 trên `order` (`HOLD_BUDGET_EXCEEDED`, khách chờ `retryAfterMs` rồi thử lại).
  `http_req_failed` 10,8 % của k6 đếm chính các câu trả lời này.
- `wr_status_age_ms` p95 2,19 s (độ cũ của `/wr/v1/status` qua cache edge 1 s + poll 1 s).

## Tài nguyên (đỉnh trong lượt, `docker stats` / `ps` mỗi 2 s)

| Process | CPU đỉnh | Bộ nhớ đỉnh |
|---|---|---|
| api (Go, checkout + identity + payments + jobs) | 44,8 % | 41 MiB RSS |
| queue-http :3000 / :3001 | 12,7 % / 12,5 % | 33 / 31 MiB RSS |
| queue-controller | 0,7 % | 22 MiB RSS |
| postgres | 56,1 % | 173 MiB |
| redis | 7,2 % | 24 MiB |
| nginx | 7,0 % | 141 MiB |
| k6 | 37,1 % | 99 MiB |

## Ghi chú

- Đây là lượt đầu tiên; chưa có mốc để so. Kịch bản chỉ đo tranh chấp ở 100 VU trên 8 bucket; chưa đo
  `holdRate` mặc định 150/s, ghế (SEATED) hay cổng thật.
- Lượt chạy sau các sửa lỗi của đợt chạy e2e đầu tiên (GO-API-5, -24, -26, -29, -31 ngày 2026-11-27).
