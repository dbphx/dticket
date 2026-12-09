# Kiểm thử

## Các tầng

| Tầng | Lệnh | Gồm gì |
|---|---|---|
| Go unit | `cd backend && make test` | hàm thuần: pricing (property test), luật risk, ký và verify VNPay/MoMo, parse sơ đồ ghế, xử lý ảnh, backoff, hash idempotency |
| Go integration | `cd backend && make test-int` (tag `int`) | Postgres 16, Redis 7 và Kafka (`apache/kafka:4.4.0`, `testkit.KafkaImage`) thật qua testcontainers (`internal/testkit`); kho S3 là SeaweedFS 3.97 thật (`StartS3`). Mỗi test tạo container riêng. Postgres: `testkit.StartPG` (một database gộp) hoặc `testkit.StartServiceDBs` (đúng topology, [Database mỗi dịch vụ](#database-mỗi-dịch-vụ-go-api-147)). Bộ của guard chỉ chạy một lần (nguồn `projection`, giá trị duy nhất) |
| Invariants | `pnpm test:invariants` | kiểm `invariants.sql` có đủ 10 khối và không consumer nào giữ bản sao riêng |
| Web, admin | `pnpm --filter web test` (117 test), `pnpm --filter admin test` (23 test) | vitest + jsdom, gồm test cả trang checkout và trang kết quả thanh toán |
| e2e | `pnpm e2e` | Playwright. Project `waiting` (`apps/waiting-page/e2e`), `web` (`apps/web/e2e/buy-flow`), `admin` (`apps/admin/e2e`: backoffice, media-cdn) |
| e2e bật thêm | `pnpm e2e:checkout`, `pnpm e2e:security`, `pnpm e2e:chaos`, `pnpm e2e:scale` | `e2e/checkout.spec.ts`; `e2e/security` (SEC-01…20); `e2e/chaos` (CH-01…15 phòng chờ, CH-16 giết một trong các replica commerce, CH-17 bão IPN, CH-18 restart PG, CH-19 dừng Kafka 60 s giữa lúc mua, CH-20 giết leader relay giữa lô). `e2e:scale`: không bán vượt, IPN trùng, tạo trùng, giết replica giữa chừng, trên ba replica commerce. `e2e:chaos` và `e2e:scale` cần stack nhiều replica: `pnpm full:up:scale` (không phải `full:up`). Chạy trên stack `dticket-full` |
| Gateway | `pnpm test:gateway` | `tools/gateway/routes.test.mjs`: mỗi route của mọi dịch vụ (`go run ./backend/cmd/routes -json`) tới đúng một upstream trên từng listener của ba file nginx (`infra/compose/nginx.conf` hai lần: `[dev]` với `nginx-mode/dev/`, `[prod]` với `nginx-mode/prod/`: chỉ :80 / :8081, không `/dev/`, `/v1/payments/mock/*` đóng); `/dev/` chỉ ở :4020 |
| Build web prod | `pnpm test:web-prod`; `pnpm pages:verify:prod` | `tools/web/prod-build.test.mjs`: luật env của `pnpm pages:build:prod` (cờ dev, `MOCK`, khoá Turnstile thử nghiệm) và các dấu vết dev mà `verify` tìm trong `dist/`. `pages:verify:prod` quét `dist/` thật của bốn app: sau `pnpm pages:build` phải **đỏ**, sau `pages:build:prod` phải xanh |
| k8s | `pnpm k8s:validate` | `kubectl kustomize deploy/k8s/base` + `tools/k8s/manifests.test.mjs` (probe, non-root, root fs chỉ đọc, PDB, `envFrom`); cần `kubectl`, không cần cluster |
| Proto | `cd backend && make proto-check` | `buf lint`, `buf breaking` theo `main`, code sinh khớp `backend/gen/` |
| Tải | `pnpm load wr-checkout`, `tools/loadtest/wr/*.js` | k6. `checkout.js` gồm 100 VU, 1 000 vé GA, 8 bucket; `analyze.mjs` kiểm bất biến sau khi chạy |

## Các test quan trọng nhất

| Test | Ở đâu | Chứng minh gì |
|---|---|---|
| `TestConcurrentGA` | `inventory` | 2 000 request đồng thời cho 100 vé (1 bucket và 8 bucket): đúng 100 người giữ được, bất biến sạch |
| `TestConcurrentOverlappingSeats` | `inventory` | 50 khách × 20 lượt chọn chồng ghế: không deadlock, không ghế nào thuộc hai hold |
| `TestCapacityWhileHolding` | `inventory/admin` (commerce), `catalogadmin` | đổi sức chứa liên tục trong lúc giữ chỗ: bất biến sạch |
| `TestParallelSameKey` | `idempotency` | 50 request cùng một key: handler chạy đúng 1 lần |
| `TestApplyStorm`, cancel đua với IPN | `payments` | 5 IPN, 3 query và 1 return chạy cùng lúc cho ra đúng 1 PAID; huỷ đua với IPN thì kết thúc ở PAID, hoặc CANCELLED kèm refund |
| `TestExpiredAttemptQueriedLate`, `TestReconcileR2PendingCodes` | `payments` | thanh toán muộn sau khi hết hạn được phát hiện và xử lý; R2 không bỏ sót tiền đã bị trừ |
| `TestCancelShowJob`, `HoldVsAdminCancelRace` | `orders` | admin huỷ suất / sự kiện (job `orders.cancel_show`): nhả đơn chờ, hoàn đơn đã trả, chạy lại không gây trùng |

## Vé QR và soát vé (GO-API-96…104)

| Test | Ở đâu | Chứng minh gì |
|---|---|---|
| vectors QR | `backend/internal/tickets/qr`, `packages/qr` (71 test) | Go và TS cùng một `vectors.json`: payload hợp lệ, mọi mã lỗi, base45 chặt, chữ ký S không chuẩn, chuỗi quá dài |
| `TestIssueWritesSignedQR`, `TestRefundVoidsTickets`, `TestRefundVoidsCheckedInOnlyForShowCancel`, `TestUndecodableRefundStillAppliesState`, `TestBackfillSignsLegacyTickets`, `TestSyncSigningKeys` | `internal/tickets` | ký khi phát (không khoá thì job lỗi), void theo lý do, vé CHECKED_IN chỉ void khi huỷ suất (+ log P1), hoàn lỗi payload vẫn áp state, ký bù, xoay khoá |
| `TestMyTickets` | `tickets/http` | danh sách, vé người khác 404, VOID không có `qr`, vé mua trước 30 ngày vẫn hiện (snapshot giữ) |
| `TestSyncDoesNotSkipLateCommit` | `checkin` | con trỏ `pg_snapshot_xmin`: commit muộn với seq thấp không bị bỏ sót (đổi sang `xmax` thì test đỏ) |
| `TestScanChecksInOnce`, `TestFirstScanWinsOutOfOrder`, `TestScanOfVoidTicketIsAnomaly`, `TestUploadIdempotent`, `TestRevokedDeviceScansQuarantined` | `checkin` | first-scan-wins, hoà theo id, VOID là bất thường, gửi lại cùng lô cùng kết quả, thiết bị bị thu hồi vào quarantine |
| `TestReplayOtherEncodings`, signing-string tests | `checkin` | chữ ký sai / lệch ts ±5 phút / replay / mã hoá khác → `DEVICE_SIGNATURE_INVALID`; request-target đúng như gửi |
| `TestCSVStopsWhenClientIsGone`, `TestAttendeesCSV` | `checkin` | CSV stream dừng khi client mất, BOM, chống CSV injection |
| `apps/checkin` (60 test) | `pnpm --filter @dticket/checkin test` | `decide` 8 kiểm tra, nhập tay, debounce, ký request, sync (cô lập lô lỗi, backoff, không từ chối scan khi mạng rớt), ghi trước khi OK, `bundle.test.ts` (build prod không có `__dtScan`), decode QR thật bằng jsqr |
| `apps/web` tickets (253 test web) | `pnpm --filter web test` | trang "Vé của tôi", bản sao offline gắn chủ, chính sách service worker |
| `e2e/web/my-tickets.spec.ts` | project `checkout` | mua → `/tickets` → QR giải ra khớp `qr_payload` trong DB và verify bằng khoá trong `ticket_signing_key`; offline reload |
| `e2e/checkin` | `pnpm e2e:checkin` (project `checkin`, camera giả của Chrome) | enroll bằng QR và bằng mã gõ, khoá không xuất được, 20 scan offline rồi upload đúng thứ tự, void thấy sau sync, DUPLICATE giữa hai máy kèm banner, nhập tay có xác nhận lần hai |
| `apps/admin/e2e/checkin.spec.ts` | project `admin` | tab "Soát vé": cổng, mã enroll, thu hồi, CSV |
| gateway / k8s | `routes.test.mjs`, `tools/k8s/manifests.test.mjs` | route ticketing trên mọi listener của ba nginx, giới hạn enroll, port `http` / `internal` của ticketing |

**Chưa kiểm:** camera và decode thật trên iOS Safari và máy thật (e2e chỉ chứng minh luồng camera giả khởi động; decode được test đơn vị trên khung QR đã vẽ); kiểm tải cho `scans` / `sync`.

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

## Tách dịch vụ (GO-API-78…93)

Ship gate của mọi task trong plan: `make lint && make test && make test-int && make proto-check`, `pnpm test:invariants`, `pnpm e2e` trên `pnpm dev`, `pnpm e2e:checkout` + `pnpm e2e:security` trên `full`, k6 `CAPACITY=200 pnpm load wr-checkout` (bán đúng sức chứa, bất biến sạch, hold p95 ≤ 50 ms).

| Test | Ở đâu | Chứng minh gì |
|---|---|---|
| `TestDatabasesIsolated` | `backend/migrations/isolation_int_test.go` | thay `TestServiceRolesIsolated`: mỗi `svc_*` chỉ `CONNECT` được database của mình (SQLSTATE `42501` ở database khác), `search_path` và `public` đúng ([Database mỗi dịch vụ](#database-mỗi-dịch-vụ-go-api-147)) |
| `split_int_test.go` | `backend/migrations/legacy` | Up / Down của 00026, 00029 và chuỗi legacy theo schema giữ dữ liệu; job cũ được giao (chuỗi legacy đóng băng, chỉ còn các test này) |
| `TestErrorReasonsMapped` | `platform/grpcx` | mọi mã `RenderError` có trong bảng ánh xạ gRPC ↔ HTTP |
| `TestStopSaleRefusedRightAfterCommand` | `orders` | ngay khi lệnh ngừng bán trả lời, hold kế tiếp bị từ chối (không cửa sổ) |
| `TestProjectionLagBound`, `queueproj_int_test.go` | `guard` | projection `wr_queue` theo kịp trong ≤ 1 s; projection bị dừng thì guard vẫn gác nhờ cfg Redis / dấu `armed` |
| kafkax, outboxrelay int | `platform/kafkax`, `platform/outboxrelay` | commit sau hiệu ứng, DLQ / chặn sau 5 lần, rebalance, park, gửi lại sau khi chết giữa lô, lookback lần đầu |
| CH-19, CH-20 | `e2e/chaos/ch19-20.spec.ts` | Kafka chết: đơn vẫn PAID, sau đó mỗi đơn đúng một bộ vé, admission được nhả; leader relay bị giết giữa lô: replica kia lấy lease, không vé trùng |
| CH-16 | `e2e/chaos/ch16-18.spec.ts` | giết một replica commerce giữa lúc mua: replica kia phục vụ retry cùng Idempotency-Key, một đơn một hold mỗi khách |

**k6 hold p95 (gate 50 ms):** chỉ đo trên laptop dev, nhiễu lớn (base cũng 50–587 ms khi máy bận). Các task 9, 10, 12, 14 được chấp nhận bằng ruling so A/B với base trên cùng máy (ví dụ Task 14: 3 cặp hợp lệ +5,08 ms ở tải ~45; Task 12: HEAD tắt catalog 43 ms so với base 65 ms). Đo lại trên host staging ở Task 17 với mục tiêu tuyệt đối. Kết quả gần nhất ghi trong báo cáo từng task (`.superpowers/sdd/2026-11-30-services-split/`).

**Chaos sau Task 15:** lần chạy đủ cuối: 19 pass, CH-15 skip (`fixme`: mở bán lớn cần ~10^5 người prequeue), CH-10 lỗi vì `DevPhone` dev đụng nhau (pass khi chạy riêng sau khi sửa harness). Chưa có một lần chạy đủ xanh trọn vẹn: chạy lại ở kiểm tra cuối.

**Chập chờn còn mở (chưa sửa):** `kafkax TestEnsureTopicsIdempotent` (lỗi cả khi chạy riêng, 2/2 ở Task 12), `guard TestValveConnectionDownFallsBack` (Redis dial refused dưới `-p 4`), `orders` W14, `jobs`, `outboxrelay`, `tickets`, `W16b` trong lần chạy Playwright gộp. Chaos CH-04 (chờ resume 2 phút) và CH-19 (chờ 3 phút sau CH-18) đã nới để chịu phanh còn đang hồi.

## Turnstile trên trang chờ (GO-API-132)

- Unit trang chờ: `test/bot-check.test.ts` (token mới mỗi lần join, reset khi `BOT_CHECK_FAILED`, không lấy được token → gửi `"unavailable"`, `BOT_CHECK_PENDING`, dòng "Xác minh…" hiện khi có ô kiểm, redeem strict / FLAGGED, token dev chỉ khi không có site key, thông báo 403 vs 503), `test/turnstile.test.ts` (widget, chế độ `execute` không giải ngầm, và **drift test**: `turnstile.ts` của web và trang chờ giống hệt từng byte), `test/admission.test.ts` (từ chối xác minh ở redeem: chờ 5 s → 30 s, "Thử lại" thử ngay, 503 không bị giữ). Web: `test/turnstile.test.ts`, `test/checkout-model.test.ts` (503 không đổ cho trình chặn quảng cáo).
- Go unit: `internal/wr/adapters` `TestTurnstile_WaitingRoomChecks`, `TestTurnstile_SiteverifyClassification` (4xx / 429 / 5xx / không phải JSON / secret sai), `TestTurnstile_Probe`, `TestTurnstile_TransportReuse`, `TestTurnstile_NewRealOptions` (production thiếu `TURNSTILE_HOSTNAMES` hoặc dùng secret thử nghiệm → không khởi động); `internal/wr/httpapi` `TestBreaker*` (mở sau 3 probe / 20 lần gọi, đóng sau 2 probe, Redis sập → trạng thái riêng); `internal/api` secret thử nghiệm bị từ chối ở production.
- Go `-tags int` (`internal/wr/httpapi/turnstile_int_test.go`, siteverify giả; chạy `-p 1`): bot gọi thẳng `/wr/v1/join` bị 403; breaker đóng → 503 / 403, không fail open; breaker mở → fail open, dấu có trong Redis trước khi join trả lời, redeem bị thách thức khi Cloudflare về; phiếu giữa các replica (một replica hỏng không mở, không nhấp nháy qua 10 chu kỳ, hai trên ba thì mở, phiếu cũ bị bỏ qua); lũ 429 / `internal-error` / quá hạn 2 s không mở và chỉ xin probe (≤ 1 mỗi 2 s); vượt 256 lần gọi đồng thời → 503 không tính; đọc dấu lỗi → bị thách thức; ghi dấu lỗi → 503; F7 và strict fail closed (503); chờ siteverify ≤ 2 s.
- Trình duyệt thật (widget Cloudflare thật, khoá thử nghiệm `1x…AA` và `3x…FF`, API phòng chờ chặn bằng Playwright `page.route`, 320 px, nền tối): join bị từ chối `BOT_CHECK_FAILED` rồi join lại; mỗi lần `execute` một lần và nhận một token, `reset` chỉ sau khi token đã trao, `execute` kế tiếp cách lần reset ≥ 300 ms, không cảnh báo Turnstile ("already executed"), không có thử thách nào sau khi đã vào hàng. Ảnh: `docs/superpowers/reports/ui-ux-screens/turnstile-*.png`.
- Khoá thử nghiệm của Cloudflare (developers.cloudflare.com/turnstile/troubleshooting/testing), **không bao giờ dùng khoá thật trong repo**: site key luôn qua (hiện widget) `1x00000000000000000000AA`; luôn qua (ẩn) `1x00000000000000000000BB`; luôn trượt `2x00000000000000000000AB`; **ép tương tác** (thử tay ô kiểm, bàn phím, trình đọc màn hình) `3x00000000000000000000FF`. Secret luôn qua `1x0000000000000000000000000000000AA`, luôn trượt `2x0000000000000000000000000000000AA`, token đã dùng `3x0000000000000000000000000000000AA`. Site key thử nghiệm sinh token giả `XXXX.DUMMY.TOKEN.XXXX`; verifier mock (`TURNSTILE_MODE=mock`) nhận token đó và `pass`. Khoá thật lấy từ tài khoản Cloudflare: site key là biến build `VITE_TURNSTILE_SITE_KEY`, secret chỉ ở `.env` / Secret Manager (`TURNSTILE_SECRET`).
- Load test và chaos (`tools/loadtest/*`, `e2e/chaos`, `e2e/scale`, `apps/waiting-page/e2e/helpers.ts`) gửi token `pass`: chạy với queue `TURNSTILE_MODE=mock` (mặc định của compose dev). Secret thử nghiệm luôn qua chỉ nhận token giả, không nhận `pass`, nên chạy load test với `TURNSTILE_MODE=real` thì phải gửi `XXXX.DUMMY.TOKEN.XXXX`. Playwright của trang chờ build không có site key (`pnpm pages:build`) nên vẫn gửi `pass`.

## Database mỗi dịch vụ (GO-API-147)

Spec §7. Tất cả test dưới đây là `-tags int` trừ khi ghi khác; `cd backend && go test ./...` (không Docker) vẫn xanh.

- **`testkit.StartPG(t)`** giữ chữ ký và `search_path` cũ nhưng dựng **một** database `dticket_test` từ sáu baseline (`migrations.UpService`, mỗi cái một schema): hàng chục file test tích hợp dùng một pool trên mọi schema như trước. Database tên `dticket_test…` là tên duy nhất ngoài của dịch vụ mà `VerifyDatabase` nhận, chỉ ở development. **`testkit.StartServiceDBs(t)`** (một container, sáu database dịch vụ cộng hai database Kratos, role `LOGIN`; `Owner(db)` và `Service(t, svc)` cho URL) dựng đúng topology: dùng cho cô lập, smoke `cmd/*`, test của `migrate`.
- **Tương đương schema** (`backend/migrations/legacy`): `TestBaselineMatchesLegacy` so `pg_dump --schema-only --no-owner -n <svc>` đã chuẩn hoá của database dựng từ chuỗi legacy với database dựng từ baseline **ở version 1** (cộng extension, `pg_db_role_setting`, `pg_default_acl`); `TestNoCrossSchemaDependency`; `TestLegacyChainFrozen` ghim danh sách file legacy. Baseline do `TestGenerateBaselines` sinh: **cờ `-update` thuộc về test này** (`go test -tags int ./migrations/legacy -run TestGenerateBaselines -update` ghi lại `migrations/<svc>/00001_baseline.sql`); không có `-update`, test đòi file đã commit bằng đúng bản sinh ra, nên baseline sửa tay hay cũ thì đỏ. `TestBaselineMatchesLegacy` không có cờ: nó chỉ so sánh.
- **Cô lập:** `TestDatabasesIsolated` (tám database của registry), `TestServicesRefuseForeignDatabase` (`cmd/catalog`, `internal/commerce/app`: DSN trỏ database khác thì dịch vụ không khởi động, kể cả pool sale lock), `TestCreateDatabases*` (idempotent, không superuser, từ chối owner lạ), `TestBaselinesCarryReferenceRows`.
- **Tĩnh (không Docker, nằm trong `go test ./...`):** `TestNoForeignSchemaSQL` (`internal/archtest`): từ vựng là tên `<schema>.<đối tượng>` thật rút từ sáu file baseline; một chuỗi trong `.go` không phải test dưới `internal/` và `cmd/` mà nêu quan hệ của dịch vụ khác (và gói đó thuộc dịch vụ khác) là lỗi. `TestNoForeignSQLPackageImport`: gói không-test của một dịch vụ không import gói chạy SQL của dịch vụ khác (qua gRPC hoặc projection, hoặc đưa helper chung sang gói dùng chung). Cả hai bảo vệ đúng chỗ mà database test gộp sẽ che.
- **Cutover:** `TestSplitCopy`, `TestSplitCopyRefusesSequenceBehind`, `TestSplitSchemaPreflight`, `TestSplitCopyFailureRollsBack` (`backend/migrations`): database legacy có dòng thật (phiên ENDED, outbox chưa gửi, sequence đã tăng) qua các bước của `split.sh`, `VerifyCopy` đạt và bắt dòng bị sửa.
- **Công cụ và e2e (Node, không Docker): `node --test tools/invariants/invariants.test.mjs`** có luật `psql`: mọi `psql(sql, db)` / `sqlValue(sql, db)` trong `e2e/` và `tools/` phải nêu database, SQL một câu chỉ chạm một database và schema trong SQL khớp database đã nêu. `pnpm test:invariants` chạy nó. e2e chạy trên stack ba instance (`e2e/chaos/harness.ts` `psql(sql, db)` chọn container và database; xem [operations.md](operations.md#reset-db-dev) về `E2E_COMPOSE_PROJECT`, các biến `E2E_*_URL`, và W16b chạy `FLUSHALL` trên Redis của stack).
