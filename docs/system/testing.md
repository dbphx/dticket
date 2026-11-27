# Kiểm thử

## Các tầng

| Tầng | Lệnh | Gồm gì |
|---|---|---|
| Go unit | `cd backend && make test` | hàm thuần: pricing (property test), luật risk, ký và verify VNPay/MoMo, parse sơ đồ ghế, xử lý ảnh, backoff, hash idempotency |
| Go integration | `cd backend && make test-int` (tag `int`) | Postgres 16 và Redis 7 thật qua testcontainers (`internal/testkit`); kho S3 là SeaweedFS 3.97 thật (`StartS3`). Mỗi test tạo container riêng. Lần chạy đầy đủ gần nhất: 33/33 package pass sau GO-API-29 |
| Invariants | `pnpm test:invariants` | kiểm `invariants.sql` có đủ 10 khối và không consumer nào giữ bản sao riêng |
| Web, admin | `pnpm --filter web test` (117 test), `pnpm --filter admin test` (23 test) | vitest + jsdom, gồm test cả trang checkout và trang kết quả thanh toán |
| e2e | `pnpm e2e` | Playwright. Project `waiting` (`apps/waiting-page/e2e`), `web` (`apps/web/e2e/buy-flow`), `admin` (`apps/admin/e2e`: backoffice, media-cdn) |
| e2e bật thêm | `pnpm e2e:checkout`, `pnpm e2e:security`, `pnpm e2e:chaos` | `e2e/checkout.spec.ts`; `e2e/security` (SEC-01…20); `e2e/chaos` (CH-01…15, CH-16 kill api, CH-17 bão IPN, CH-18 restart PG). Chạy trên stack `dticket-full` |
| Tải | `pnpm load wr-checkout`, `tools/loadtest/wr/*.js` | k6. `checkout.js` gồm 100 VU, 1 000 vé GA, 8 bucket; `analyze.mjs` kiểm bất biến sau khi chạy |

## Các test quan trọng nhất

| Test | Ở đâu | Chứng minh gì |
|---|---|---|
| `TestConcurrentGA` | `inventory` | 2 000 request đồng thời cho 100 vé (1 bucket và 8 bucket): đúng 100 người giữ được, bất biến sạch |
| `TestConcurrentOverlappingSeats` | `inventory` | 50 khách × 20 lượt chọn chồng ghế: không deadlock, không ghế nào thuộc hai hold |
| `TestCapacityWhileHolding` | `catalogadmin` | đổi sức chứa liên tục trong lúc giữ chỗ: bất biến sạch |
| `TestParallelSameKey` | `idempotency` | 50 request cùng một key: handler chạy đúng 1 lần |
| `TestApplyStorm`, cancel đua với IPN | `payments` | 5 IPN, 3 query và 1 return chạy cùng lúc cho ra đúng 1 PAID; huỷ đua với IPN thì kết thúc ở PAID, hoặc CANCELLED kèm refund |
| `TestExpiredAttemptQueriedLate`, `TestReconcileR2PendingCodes` | `payments` | thanh toán muộn sau khi hết hạn được phát hiện và xử lý; R2 không bỏ sót tiền đã bị trừ |
| `TestCancelConsumer*`, `HoldVsAdminCancelRace` | `orders` | admin huỷ suất: nhả đơn chờ, hoàn đơn đã trả, chạy lại không gây trùng |

## Test chập chờn đã chẩn đoán

Đã sửa ở `8efdaf4`, mỗi test chạy `-count=5` đều pass.

| Test | Nguyên nhân | Cách sửa |
|---|---|---|
| `jobs TestBatchConcurrentLease` | handler ngủ 300 ms nhưng lease chỉ 500 ms; khi máy chạy tải nặng, job bị lấy lại đúng luật (giao ít nhất một lần) | lease 5 s, vẫn kiểm mỗi job chạy đúng 1 lần |
| `inventory TestConcurrentOverlappingSeats` | `SKIP LOCKED` có thể làm cả 50 khách trượt trong một lượt; trường hợp này là đúng | cho phép lượt có 0 người thắng nhưng tổng các lượt phải ≥ 1; `40P01` vẫn làm fail |
| `wr/keys TestAdmissionJWTVerifiesWithJose` | phép "giả mạo" chỉ đổi byte cuối của chữ ký Ed25519, mà byte này bằng 0 khoảng 1/16 số lần nên thực ra không đổi gì | lật một ký tự ở giữa chữ ký và kiểm token đã thật sự đổi |
| `wr/httpapi TestCloseFlushesWriterBeforeFlags` | deadline 1 s của `Close` cũng giới hạn lần flush cuối của writer (đây là giả thuyết, chưa tái hiện được) | ctx 5 s; tách thành test riêng `TestCloseNotHeldByStuckFlags` |
| `wr/pg TestTicketWriter/keeps_rows_while_PG_is_down` | chập chờn từ trước nhánh này, khi máy chạy tải nặng | chưa sửa |

## Lần chạy đầu trên stack thật (27/11/2026, SeaweedFS)

Mọi bộ từng bị chặn vì thiếu image MinIO đã chạy trên stack SeaweedFS và pass:

| Bộ | Kết quả |
|---|---|
| Test int kho S3 thật (`TestMediaPresignCompleteProcess`, `TestMediaUploadRejects`) | pass; `make test-int` 33/33 |
| `apps/admin/e2e` (backoffice, media-cdn) | 4/4 |
| `pnpm e2e:checkout` | 4/4 |
| `pnpm e2e:security` | 35/35 |
| Chaos CH-12, CH-16, CH-17, CH-18 | 4/4 |
| `pnpm e2e` (W16, W16b, W16c, buy-flow, admin) | 10/10 |
| k6 `wr-checkout` | PASS: 1 000/1 000 vé bán, hold p95 44,7 ms, 0 lỗi 5xx, bất biến sạch. Chi tiết: [docs/benchmarks/2026-11-27-checkout-local.md](../benchmarks/2026-11-27-checkout-local.md) |

Lần chạy này lộ 4 lỗi thật, đều đã sửa kèm test hồi quy:
- **GO-API-24 (`7f05f1b`):** chờ khoá sự kiện của admin không bị chặn 5 s khi xếp sau một ghi admin khác (~9–10 s). `lockEvent` chạy `FOR UPDATE` dưới `statement_timeout` 5 s rồi trả lại giá trị cũ.
- **GO-API-5 (`e2d47a4`):** chi tiết sự kiện bị trình duyệt cache 15 s dù mang `available` trực tiếp; nay `max-age=1`.
- **GO-API-31 (`7026a3a`):** web checkout đọc lại sơ đồ ghế và số vé từ cache trình duyệt sau xung đột hoặc đơn kết thúc; nay đọc lại với `cache: 'no-cache'`.
- **GO-API-26 (`69ba934`):** khách bị khoá trong PG nhận `PHONE_NOT_VERIFIED` thay vì `ACCOUNT_BLOCKED`.

Tám kỳ vọng test lỗi thời cũng được sửa (không nới lỏng): ví dụ SEC-03 và SEC-19a tính tới giới hạn 10 đơn/phút và dòng customer do `/dev/token` tạo, CH-16 chờ hết giới hạn đơn như client thật, và 3 lỗi của backoffice.spec.

Còn chưa có: widget Turnstile thật (chưa có site key cho môi trường test).
