# Sửa đường khôi phục thanh toán sau lần kiểm VNPay sandbox (GO-API-127), 2026-12-04

Branch `feat/scalable-deploy`, từ `f67f69d`. Nguồn: [báo cáo sandbox 2026-12-03](2026-12-03-vnpay-sandbox.md) (B2–B6). Không gửi request nào tới VNPay: mọi test dùng cổng giả (`httptest`, adapter giả trong test).

## Tóm tắt

Trước đây, khi IPN bị mất và API tra cứu của VNPay hỏng, khách mất tiền mà không ai biết trong 72 giờ. Bây giờ:
- Lịch hỏi cổng không còn bị mất khi cổng lỗi. Hệ thống hỏi tiếp tới 24 giờ, sau đó đối soát hằng ngày hỏi tiếp.
- 30 phút sau khi đơn hết hạn mà vẫn chưa rõ, hệ thống mở **một** incident `PAYMENT_UNCONFIRMED` và log `alert=P1`. Người trực thấy trong ngày.
- Hoàn tiền không còn "chết" khi API tra cứu hỏng. Nó chờ lâu dần (tới 1 giờ) và thử mãi. Sau khoảng 1 giờ lỗi liên tục thì báo `REFUND_STALLED`.
- Pod không có cổng VNPay không còn chốt hỏng refund VNPay. Nó trả job lại cho pod khác.

Điều kiện vẫn còn: **VNPay phải bật `merchant_webapi`** (B1). Khi chưa bật, hệ thống không tự cứu được tiền của khách, nhưng nay báo cho người trực trong 30 phút, thay vì im lặng.

| # | Sửa | Commit |
|---|---|---|
| P1 | Mất IPN: lịch hỏi giữ nguyên khi cổng lỗi; incident `PAYMENT_UNCONFIRMED`; tự đóng khi có kết quả | `0553c94` |
| P2 | Phản hồi lỗi không ký là `GatewayError`, không phải "chữ ký sai" | `4bc6354` |
| P3 | Hoàn tiền lùi lịch khi cổng lỗi, không chết; `REFUND_STALLED` sau 6 lần | `ddded79` |
| P4 | Pod thiếu cổng trả job lại; `up.sh` truyền khoá cổng từ `.env`; README Secret | `ae593f7` |
| P5 | Web cho phép `sandbox.vnpaytest.vn`; commit phần build của controller | `a973ff4`, `95a1aa8` |
| P6 | Runbook `ops/runbooks/payments.md`; operations / flows / idempotency | `7186a7f` |
| – | Thêm dòng mới vào danh sách kiểm khoá của outbox | `94650df` |

## Các con số đã chọn

| Chính sách | Giá trị | Vì sao |
|---|---|---|
| Lịch `payment.query` | +2m, +5m, +15m, +60m (như cũ), rồi mỗi giờ từ +2h tới +24h (27 lần tối đa) | Sau +24h, đối soát hằng ngày (D-1 / D-2) hỏi tiếp, nên không có khoảng trống |
| Dừng đuôi sớm | từ lần thứ 5 (sau +60m), dừng khi lượt đã hết hạn và cổng trả "chưa trả" (VNPay 91 / 01, MoMo 1000 / 42) | Lượt khách bỏ dở không bị hỏi mỗi giờ suốt 24 giờ (tải lên cổng khi có 100k đơn) |
| Lỗi cổng trong `payment.query` | job trả `nil`, xếp lần kế tiếp theo lịch | Lỗi cổng không tiêu lượt thử của job |
| `PAYMENT_UNCONFIRMED_AFTER` | 30 phút (env, tối thiểu 1 phút) | Lúc đó lịch đã hỏi ở +15m / +60m; 30 phút đủ để IPN trễ tới |
| Chu kỳ `payments.unconfirmed` | 5 phút, tối đa 200 lượt mỗi lần | Người trực thấy trong ≤ 35 phút sau khi đơn hết hạn |
| Cửa sổ quét | lượt hết hạn trong 72 giờ gần nhất | Cũ hơn thì R2 của đối soát báo |
| Bỏ qua khi | không có `pay_url` (khách chưa tới cổng), hoặc cổng trả "chưa trả" sau lúc hết hạn | Không báo nhầm cho lượt khách bỏ dở |
| Lùi lịch refund | 1, 2, 4, 8, 16, 32 phút, rồi mỗi 60 phút, không giới hạn | Cổng hỏng lâu (như B1) vẫn hoàn được khi cổng sống lại |
| `REFUND_STALLED` | 6 lần lỗi cổng liên tiếp (khoảng 63 phút), một lần mỗi refund, log `alert=P2` | Đủ để bỏ qua lỗi chập chờn ngắn; vẫn trong giờ làm |
| Pod thiếu cổng | trả job lại sau 1 phút (`ErrRetryAt`, không tốn lượt), 1 WARN mỗi lần | Pod có cổng sẽ nhận job trong phút kế tiếp |
| `maxRefundCalls` | 5 (không đổi) | Giới hạn số lần thật sự gọi hoàn tiền |

## P1. Mất IPN không còn là mất tiền trong im lặng (B2, Critical)

**Thay đổi**
- `query.go`: lịch mới (`queryOffsets`, `queryTailFrom = 4`, `chainQuery`). Lỗi từ cổng được bọc trong `gatewayFailure`. Khi gặp lỗi đó, `HandleQuery` ghi WARN, tăng metric `dticket_payment_gateway_errors_total{op="<CỔNG>.query"}`, và vẫn xếp lần kế tiếp. Chỉ lỗi DB mới làm job lỗi. Lỗi cổng không tăng `query_count`.
- `unconfirmed.go` (mới): tác vụ `payments.unconfirmed` (5 phút). Mỗi lượt đủ điều kiện mở một incident `PAYMENT_UNCONFIRMED`, dưới khoá đơn, trong cùng tx với `payment.incident_opened`. Sau đó log ERROR `alert=P1` và tăng `dticket_payment_unconfirmed_total`. Đúng một incident mỗi lượt nhờ unique index.
- `apply.go`: khi kết quả tới (thanh toán, thất bại, hoặc "chưa trả" sau lúc hết hạn), `Apply` đóng incident trong cùng tx: `status = RESOLVED`, `details.resolution = {result, applyOutcome, source, resultCode}`. Đường trễ cũ (giữ lại vé, hoặc refund `LATE_PAYMENT`) không đổi. Với IPN đúng hạn (lượt chưa hết hạn), câu UPDATE này không chạy, nên đường nóng không chậm thêm.
- Migration `commerce/00008`: thêm `PAYMENT_UNCONFIRMED` vào CHECK của `payment_incident` (NOT VALID rồi VALIDATE), index `payment_incident_unconfirmed_once`.
- Config `PAYMENT_UNCONFIRMED_AFTER` (`internal/api/config.go`), gắn vào worker ở `commerce/app`.
- MoMo: `Query` của MoMo đi qua cùng `queryAs`, nên được xử lý giống VNPay.

**Test** (`internal/payments/recovery_int_test.go`, cả bốn đều thấy đỏ trước khi sửa):
- `TestQueryChainSurvivesGatewayErrors`: cổng trả `99` không ký ở mọi lần. Cả 27 lần đều được xếp đúng giờ (+2m … +24h), không lần nào lỗi, không có lần thứ 28, `query_count` vẫn 0. Trước khi sửa: lần 1 trả lỗi.
- `TestQueryTailStopsOnNotPaid`: trước +60m vẫn xếp như cũ; sau +60m, lượt hết hạn mà cổng nói "chưa trả" thì dừng.
- `TestLostIPNOpensIncidentOnce`: lượt hết hạn 31 phút → 1 incident (đúng `order_id`, `provider`, `providerRef`), 1 sự kiện outbox, metric tăng. Hết hạn 10 phút → không. Cổng đã nói "chưa trả" sau lúc hết hạn → không. Chạy lại → vẫn 1. Ngưỡng đổi được (5 phút → lượt 10 phút cũng mở).
- `TestLateResultClosesIncident`: tra cứu muộn thấy đã trả → đơn PAID (trễ), incident `RESOLVED` với `applyOutcome = LATE`, `source = QUERY`. Trường hợp cổng nói "chưa trả" → incident `RESOLVED` với `result = NOT_PAID`. Bất biến I1–I6, M1–M3 vẫn sạch.
- `internal/api/config_test.go TestLoadConfigPaymentUnconfirmedAfter`: mặc định 30m; `45m` nhận; `soon`, `30s`, `-5m` bị từ chối.

## P2. Phản hồi lỗi không ký không còn bị gọi là "chữ ký sai" (B3)

**Thay đổi**
- `provider.go`: kiểu `GatewayError{Provider, Op, Code, Message}`. Thông báo: `vnpay querydr: gateway error 99 "Unexpected error" (unsigned)`.
- `vnpay.go api()`: phản hồi **không có** `vnp_SecureHash` và mã khác `00` → `GatewayError` (thử lại được). Phản hồi **có** hash thì vẫn phải khớp, sai là `ErrBadSignature`. Phản hồi không ký mà báo `00` vẫn là `ErrBadSignature`: không bao giờ tin một câu "thành công" không ký. Áp dụng cho querydr, refund và tra cứu refund (cùng hàm `api`).
- `momo.go verifyResponse`: cùng quy tắc (không `signature` và `resultCode ≠ 0`).

**Test** (`internal/payments/gateway_error_test.go`, unit, thấy đỏ trước khi sửa): VNPay trả `{"vnp_ResponseCode":"99","vnp_Message":"Unexpected error"}` cho Query, Refund, QueryRefund → `*GatewayError` mã `99`, không phải `ErrBadSignature`. VNPay `00` không ký → `ErrBadSignature`. Có hash nhưng sai → `ErrBadSignature`. MoMo: tương tự cho cả ba lệnh, và `resultCode 0` không ký → `ErrBadSignature`. Các test cũ (`TestVNPayQueryAndRefund`, `TestMoMoQueryAndRefund`, chữ ký giả) vẫn xanh.

## P3. Hoàn tiền không còn chết khi API tra cứu hỏng (B4, High)

**Thay đổi** (`refund.go`)
- Lỗi cổng (gọi hoàn lỗi, tra cứu trước khi gọi lại lỗi, cổng từ chối nhưng có thể thử lại) → `refundRetry`: tăng `refund.gateway_errors`, ghi `failure_reason`, xếp job lại bằng `ErrRetryAt` theo lịch lùi ở bảng trên. `ErrRetryAt` không tiêu lượt thử, nên job không bao giờ hết lượt khi cổng chết.
- Refund giữ trạng thái thử lại được (`FAILED`). Cổng trả lời được thì `gateway_errors` về 0.
- Lần lỗi thứ 6 liên tiếp mở `REFUND_STALLED` (một lần, `alert=P2`), các lần thử vẫn tiếp tục. Lỗi DB làm job hết lượt vẫn mở `REFUND_STALLED` như cũ.
- Quy tắc "không gọi hoàn lại khi chưa có câu trả lời tra cứu" **giữ nguyên**: tra cứu lỗi thì không gọi. Gợi ý trong báo cáo B4 (gọi lại không cần tra cứu khi lần trước là lỗi rõ ràng) **không** làm, theo yêu cầu.
- Một lần thử lỗi không đổi `updated_at`, nên R1 (refund không đổi > 24 h) vẫn báo refund kẹt.
- Migration `commerce/00009`: cột `refund.gateway_errors integer NOT NULL DEFAULT 0` (default hằng: không viết lại bảng).

**Test**
- `recovery_int_test.go TestRefundBacksOffWhileGatewayDown` (thấy đỏ trước khi sửa: job trả lỗi thường): cổng trả `99` cho cả hoàn và tra cứu. 9 lần chạy → `ErrRetryAt` sau 1, 2, 4, 8, 16, 32, 60, 60, 60 phút. Refund luôn `FAILED`. `REFUND_STALLED` chỉ xuất hiện từ lần 6 và chỉ 1 dòng. Cổng hoàn chỉ được gọi **1 lần**; 8 lần sau dừng ở tra cứu. `attempt_count = 1`, `gateway_errors = 9`, `updated_at` không đổi. Cổng sống lại → tra cứu thấy chưa hoàn → gọi lần 2 → `SUCCEEDED`, `gateway_errors = 0`.
- `handler_int_test.go TestRefundStalledAndMismatchFull`: sửa theo quy tắc mới (lỗi cổng là `ErrRetryAt`, cả ở lượt cuối của job; không mở `REFUND_STALLED` chỉ vì job ở lượt cuối).

## P4. Pod thiếu cổng không còn chốt hỏng việc của cổng đó (B5)

**Thay đổi**
- `provider.go`: `knownProvider` (MOCK, VNPAY, MOMO), `missingGatewayRetry = 1 phút`, lỗi `errGatewayNotHere`.
- `refund.go`: cổng đã biết mà pod không bật → WARN, `ErrRetryAt` +1 phút, refund giữ nguyên. Chỉ giá trị không có adapter nào (ZALOPAY, …) mới `MANUAL_REQUIRED`.
- `query.go`: `payment.query` cũng vậy. Đối soát đếm là lỗi (thử lại hôm sau), hết hạn hold ghi log như cũ.
- `tools/dev/autoscale/up.sh`: đọc `PAYMENT_METHODS`, `PAYMENT_PUBLIC_BASE_URL`, `VNPAY_*`, `MOMO_*` từ `.env` (khi có) vào Secret `dticket-commerce`. Secret đè ConfigMap (thứ tự `envFrom`). Chỉ in tên khoá, không in giá trị. `VITE_*` không cần truyền: chúng được build sẵn vào image `dticket-web:local` (compose build arg từ cùng `.env`); pod web không đọc chúng lúc chạy.
- `deploy/k8s/README.md`: dòng Secret `dticket-commerce` liệt kê đủ khoá của từng cổng, `PAYMENT_PUBLIC_BASE_URL` tuỳ chọn, và yêu cầu mọi pod commerce cùng một DB có cùng bộ cổng.

**Test** (`recovery_int_test.go`, thấy đỏ trước khi sửa)
- `TestWorkerWithoutGatewayLeavesRefund`: service không có MOCK → `ErrRetryAt` trong 2 phút, refund vẫn `APPROVED`, 0 incident. Service có MOCK sau đó → `SUCCEEDED`.
- `TestWorkerWithoutGatewayLeavesQuery`: tương tự cho `payment.query` (`query_count` vẫn 0), rồi pod có cổng làm đơn PAID.
- `TestRefundOfUnknownProviderIsManual`: provider `ZALOPAY` → `MANUAL_REQUIRED` (giữ hành vi cũ cho giá trị lạ).
- `up.sh`: kiểm hàm đọc `.env` trên file tạm (có `export`, dấu nháy, giá trị chứa `=`, dòng comment, khoá rỗng); `bash -n` sạch. Không chạy `up.sh` (không đụng stack k8s OrbStack).

## P5. Web cho phép host sandbox mới (B6)

- `apps/web/src/config.ts`: thêm `sandbox.vnpaytest.vn` vào `DEFAULT_PAYMENT_HOSTS`. Test `test/nav.test.ts` (thấy đỏ trước khi sửa) kiểm danh sách mặc định và `safePayUrl` nhận URL `https://sandbox.vnpaytest.vn/…`. `.env.example` cập nhật.
- Commit phần build của controller (`95a1aa8`), sau khi đọc lại: `apps/web/Dockerfile` đủ 49 dòng (build arg `VITE_PAYMENT_METHODS`, `VITE_PAYMENT_HOSTS`); `docker-compose.yml` đọc `PAYMENT_METHODS`, `PAYMENT_PUBLIC_BASE_URL`, `VNPAY_*`, `MOMO_*`, `MEDIA_PUBLIC_BASE_URL` từ `.env` (mặc định như cũ); `package.json` `pages:build` không còn ép `MOCK`. `docker compose config` hợp lệ.

## P6. Runbook và tài liệu

- `ops/runbooks/payments.md` (mới): bảng tín hiệu và mức cảnh báo; mất IPN; hoàn tiền kẹt và `MANUAL_REQUIRED`; trả hai lần; duyệt / từ chối refund `AMOUNT_MISMATCH` bằng SQL; API cổng chết (thử từ trong cụm bằng pod curl tạm); ba cách phát lại an toàn (job query một lần `n = 0`, nhờ cổng gửi lại IPN, giao lại bộ tham số do cổng ký). Có cảnh báo: không đặt lại refund MoMo sau khi đã hoàn tay; không bao giờ tự ký tham số.
- `docs/system/operations.md`: link runbook (thay câu "chưa có runbook"), `PAYMENT_UNCONFIRMED_AFTER`, hai metric mới và rule cảnh báo, log P1. Mục go-live 1 thêm: VNPay bật `merchant_webapi` cho TMN; host sandbox `sandbox.vnpaytest.vn` và host production; đăng ký URL IPN; IP đi ra của cụm.
- `docs/system/flows.md` mục 6, 7; `docs/system/idempotency.md` M5, M7 cập nhật, thêm M24, bảng đếm.

## Kiểm

| Bước | Kết quả |
|---|---|
| `cd backend && go vet ./... && go test ./...` | xanh, 45 gói `ok`. Lần chạy đầu, `TestOutboxAddAfterLock` đỏ vì có chỗ ghi outbox mới (`openUnconfirmed`). Chỗ đó ghi sau `orders.LockOrder` trong cùng tx, nên đã thêm vào danh sách (`94650df`) |
| Test tích hợp, chạy lần lượt (`-tags int -p 1`) | `internal/payments` ok (61 s), `migrations` ok (130 s, có `00008`, `00009`), `internal/orders` ok (142 s), `internal/outbox` ok, `internal/jobs` ok (76 s) |
| Web: `vitest run`, `tsc --noEmit` (`apps/web`) | 258/258 test xanh; tsc exit 0 |
| `pnpm k8s:validate` | 44/44 xanh |
| `pnpm full:up` (đọc `.env`, giữ volume) | exit 0; commerce `PAYMENT_METHODS=MOCK,VNPAY` (VNPay vẫn bật); `commerce.goose_db_version` = 9; có cột `refund.gateway_errors` và index `payment_incident_unconfirmed_once` |
| `commerce.orders` trước / sau khi rebuild | 73 776 đơn (29 078 PAID) / 73 776 đơn (29 078 PAID): không mất gì |
| Smoke MOCK ở mức API (`tools/dev/autoscale/smoke.mjs` trỏ vào compose `:8080` / `:8081` / `:4020`) | `{"ok":true,"status":"PAID","tickets":2,"ordersBefore":73776,"ordersAfter":73777}`: đơn → IPN mock → PAID → 2 vé, `GET /v1/me/tickets` 200 |
| Không chạy | `e2e:chaos`, e2e UI, `up.sh` / stack k8s OrbStack; không gửi request nào tới VNPay |

**Bằng chứng thật của P1 trên DB dev.** Ngay lần chạy đầu sau khi rebuild (18:22 UTC), `payments.unconfirmed` mở **7** incident `PAYMENT_UNCONFIRMED`, mỗi cái một log `alert=P1`. Cả 7 là lượt VNPay của buổi kiểm sandbox hôm qua mà querydr không bao giờ trả lời được: đơn `c6f61168`, `57f45fdc`, `dc23a872`, `1b806e3e`, `f1ae45a7`, `ab5f81c2`, `32182ac0`. Đây đúng là việc P1 phải làm: trước đây các lượt này nằm im tới khi R2 báo sau 72 giờ. Các incident này **để OPEN** cho người dùng xử lý theo runbook mục 1: tra portal sandbox, rồi đóng là `NOT_PAID` nếu không có giao dịch. Lượt đã có kết quả (ví dụ `f5793a2a`, `01f656a1` của kịch bản 5b) không bị mở, vì đã có `result_source`.

## Lo ngại còn lại

- **B1 vẫn chặn go-live.** Khi `merchant_webapi` chưa bật, hệ thống không tự cứu tiền của khách và không tự hoàn tiền: nó chỉ báo (`PAYMENT_UNCONFIRMED`, `REFUND_STALLED`) để người trực xử lý tay theo runbook.
- **Pod thiếu cổng có thể giành job nhiều lần.** Pod không có cổng và pod có cổng cùng tranh job sau mỗi phút; trung bình pod có cổng nhận được trong vài phút. Tốt nhất vẫn là mọi pod cùng cấu hình (README đã ghi).
- **`REFUND_STALLED` không gửi sự kiện outbox** (giữ như trước). Cảnh báo dựa vào log `alert=P2` và bảng incident.
- **Gọi lại refund VNPay với cùng `vnp_RequestId`** (ghi chú trong B4) chưa kiểm được: cần VNPay bật API.
- **Thanh toán trả về `pay_url` rỗng** không bao giờ mở incident (vì khách chưa tới cổng). Với MoMo, nếu API tạo đơn tạo được đơn nhưng ta mất câu trả lời, khách vẫn không có URL để trả, nên an toàn.
