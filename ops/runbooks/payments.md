# Runbook: thanh toán và hoàn tiền

Dùng khi có cảnh báo về tiền của khách: API của cổng (VNPay / MoMo) chết (`GATEWAY_API_DOWN`), không pod nào có cổng (`GATEWAY_NO_WORKER`), mất IPN (`PAYMENT_UNCONFIRMED`), hoàn tiền kẹt (`REFUND_STALLED`), trả tiền hai lần (`DUPLICATE_PAYMENT`), hoặc lệch số tiền (`AMOUNT_MISMATCH`).

Nguyên tắc chung:
- **Không bao giờ hoàn tiền hai lần.** Trước khi làm gì bằng tay, luôn tra trạng thái giao dịch trên cổng (portal merchant hoặc API tra cứu).
- Mọi kết quả thanh toán đều đi qua `payments.Apply`. Không sửa tay `orders.status` hay `payment_attempt.status`: dùng các cách "phát lại" ở cuối trang để kết quả đi đúng luồng.
- Các bảng nằm trong schema `commerce`. Câu SQL dưới đây chạy bằng role owner (`dticket`). Ở dev (database `commerce` nằm trên instance `pg-commerce`): `docker compose -p dticket-full exec pg-commerce psql -U dticket -d commerce`.

Mã nguồn: `backend/internal/payments/` (`query.go`, `unconfirmed.go`, `refund.go`, `apply.go`). Luồng: [flows.md](../../docs/system/flows.md) mục 3, 6, 7.

## Tín hiệu

| Tín hiệu | Mức | Ý nghĩa | Mục |
|---|---|---|---|
| Log ERROR `gateway merchant API is failing` có `alert=P1`; incident `GATEWAY_API_DOWN` | **P1** | API tra cứu / hoàn tiền của một cổng đang chết. Mở khi, trong 5 phút gần nhất, mọi pod commerce cộng lại có **ít nhất 5 lần gọi cổng lỗi và không lần nào thành công**. Đóng khi, trong 5 phút gần nhất, có **ít nhất 1 lần thành công và không lần nào lỗi**. Mỗi cổng chỉ có một incident đang mở | [5](#5-api-của-cổng-chết-gateway_api_down) |
| Log ERROR `no running worker has this gateway` có `alert=P1`; incident `GATEWAY_NO_WORKER` | **P1** | Một job tra cứu hoặc một refund của cổng bị trả lại suốt 30 phút vì không pod commerce nào đang chạy có cổng đó. Tự đóng khi không còn việc nào của cổng đó bị trả lại | [6](#6-không-pod-nào-có-cổng-gateway_no_worker) |
| `increase(dticket_payment_unconfirmed_total{provider=…}[15m]) > 0` | P2 (P1 nếu ≥ 5 trong 15 phút) | Có lượt thanh toán hết hạn 30 phút mà chưa biết khách đã trả hay chưa | [1](#1-mất-ipn-payment_unconfirmed) |
| Log WARN `payment unconfirmed` có `alert=P3`; incident `PAYMENT_UNCONFIRMED` | P3 (ticket) | Một lượt cụ thể cần tra trên portal. Có thể đã trừ tiền khách | [1](#1-mất-ipn-payment_unconfirmed) |
| Log ERROR `refund stalled` có `alert=P2`; incident `REFUND_STALLED` | P2 | Hoàn tiền lỗi cổng 7 lần liên tiếp (khoảng 63 phút), hoặc không pod nào có cổng của nó suốt 30 phút. Hệ thống vẫn tự thử lại | [2](#2-hoàn-tiền-kẹt-refund_stalled) |
| Incident `REFUND_FAILED`, refund `MANUAL_REQUIRED` | P2 | Cổng từ chối hẳn (ví dụ quá hạn hoàn), hoặc gọi cổng 5 lần đều lỗi | [2](#2-hoàn-tiền-kẹt-refund_stalled) |
| Incident `DUPLICATE_PAYMENT` | P3 | Một đơn được trả hai lần. Hệ thống tự hoàn lần thừa | [3](#3-trả-tiền-hai-lần-duplicate_payment) |
| Incident `AMOUNT_MISMATCH` | P2 | Cổng báo số tiền khác đơn. Refund chờ người duyệt | [4](#4-lệch-số-tiền-amount_mismatch) |
| `rate(dticket_payment_gateway_errors_total[5m]) > 0` kéo dài 15 phút | P2 | API tra cứu / hoàn tiền của cổng đang lỗi chập chờn | [5](#5-api-của-cổng-chết-gateway_api_down) |
| `increase(dticket_payment_job_handbacks_total[10m]) > 0` | P3 | Có pod commerce thiếu cấu hình cổng (job bị trả lại cho pod khác) | [6](#6-không-pod-nào-có-cổng-gateway_no_worker) |
| `dticket_reconcile_violations_total{check="R1 …"}` / `{check="R2 …"}` | P1 | Đối soát hằng ngày: refund không đổi > 24 h; lượt thanh toán chưa có kết quả > 72 h | mục 1, 2 |

Xem các incident đang mở:

```sql
SELECT id, type, order_id, attempt_id, created_at, details
  FROM commerce.payment_incident WHERE status = 'OPEN' ORDER BY created_at;
```

## 1. Mất IPN (`PAYMENT_UNCONFIRMED`)

**Chuyện gì đã xảy ra.** Khách đã nhận URL thanh toán và được đưa sang cổng, hold hết hạn đã 30 phút, nhưng ta vẫn chưa biết khách đã trả hay chưa. Có hai khả năng:
- mọi lần tra cứu đều lỗi (thường do API của cổng chết: xem có `GATEWAY_API_DOWN` không), hoặc
- cổng trả lời bằng một mã "đang chờ" mà không chắc là chưa trả (ví dụ VNPay `07`, MoMo `7000`, hoặc một mã lạ: `details.pendingCode`).

Đơn đã EXPIRED. Nếu khách thật sự đã trả, tiền đang ở cổng mà khách không có vé.

Một incident này là một **ticket** (P3), không phải page: khi API của cổng chết, mỗi lần khách bỏ dở thanh toán cũng thành một incident. Page (P1) là `GATEWAY_API_DOWN`.

Hệ thống vẫn tự làm, không cần người can thiệp:
- `payment.query` hỏi cổng theo lịch: +2, +5, +15, +60 phút sau khi tạo lượt, rồi mỗi giờ tới +24 giờ. Cổng lỗi không làm mất lịch.
- Sau 24 giờ, đối soát hằng ngày (03:00–09:00 giờ VN) hỏi tiếp các lượt của 2 ngày trước.
- Khi có kết quả (IPN tới muộn, tra cứu được, đối soát), `Apply` đi nhánh trễ: giữ lại vé được thì đơn PAID; hết chỗ thì tạo refund `LATE_PAYMENT` và hoàn tự động. Incident tự đóng (`status = RESOLVED`, `details.resolution`).

**Việc của người trực:**
1. Lấy thông tin: `details.provider`, `details.providerRef` (mã giao dịch ta gửi cổng: `vnp_TxnRef` của VNPay, `orderId` của MoMo), `details.amount`.
2. Tra trên portal merchant của cổng bằng `providerRef`.
   - **Không có giao dịch, hoặc giao dịch chưa thành công:** khách chưa trả. Đóng incident (xem dưới). Không cần làm gì thêm.
   - **Giao dịch thành công:** khách đã trả. Đưa kết quả vào hệ thống bằng một trong các cách ở [Phát lại](#phát-lại), theo thứ tự ưu tiên. Không tự tạo refund bằng tay: `Apply` sẽ tự quyết giữ vé hay hoàn.
3. Nhiều incident cùng lúc thường là do API của cổng chết: xem [mục 5](#5-api-của-cổng-chết).

Đóng incident khi đã chắc khách không trả (ghi lại người làm):

```sql
UPDATE commerce.payment_incident SET status = 'RESOLVED', resolved_at = now(), updated_at = now(),
       details = details || jsonb_build_object('resolution', jsonb_build_object('result', 'NOT_PAID', 'resolvedBy', '<tên>', 'note', 'tra portal: không có giao dịch'))
 WHERE id = '<incidentId>' AND status = 'OPEN';
```

Ngưỡng 30 phút đổi bằng `PAYMENT_UNCONFIRMED_AFTER` của commerce (ví dụ `45m`, tối thiểu `1m`).

## 2. Hoàn tiền kẹt (`REFUND_STALLED`)

**Chuyện gì đã xảy ra.** Job `refund.execute` gặp lỗi cổng 7 lần liên tiếp (lần thứ 7 tới khoảng 63 phút sau lần lỗi đầu), hoặc không pod commerce nào có cổng của refund suốt 30 phút (`details.error` có `no worker has provider …`: xem [mục 6](#6-không-pod-nào-có-cổng-gateway_no_worker)). Trước mỗi lần gọi hoàn lại, hệ thống **luôn tra cứu trước**; nếu tra cứu lỗi thì không gọi hoàn (để không hoàn hai lần). Refund vẫn ở trạng thái `FAILED` và được thử lại sau 1, 2, 4, 8, 16, 32 phút, rồi mỗi giờ, không giới hạn.

```sql
SELECT id, kind, status, amount, attempt_count, gateway_errors, failure_reason, updated_at
  FROM commerce.refund WHERE id = '<refundId>';
SELECT run_at, attempts, max_attempts, done_at, last_error FROM commerce.job WHERE dedupe_key = 'refund:<refundId>';
```

- `failure_reason` có `gateway error 99 … (unsigned)`: cổng trả lỗi chung. Với VNPay sandbox: API `merchant_webapi` chưa được bật cho TMN (xem [mục 5](#5-api-của-cổng-chết)).
- `invalid signature`: phản hồi **có** chữ ký mà chữ ký sai. Kiểm `VNPAY_HASH_SECRET` / `MOMO_SECRET_KEY` của commerce.
- `gateway … is not enabled in this process` (WARN, không phải lỗi): pod commerce này thiếu cổng đó. Job được trả lại mỗi phút cho pod khác. Mọi pod commerce dùng chung DB phải có cùng `PAYMENT_METHODS` và khoá cổng.

Khi cổng đã sống lại, chạy job ngay thay vì chờ tới lần thử sau:

```sql
UPDATE commerce.job SET run_at = now() WHERE dedupe_key = 'refund:<refundId>' AND done_at IS NULL;
```

Job đã kết thúc (`done_at` có giá trị, ví dụ do lỗi DB hết lượt) mà refund còn `APPROVED` / `FAILED` / `PROCESSING`: mở lại job (bị xoá sau 7 ngày thì `INSERT` mới):

```sql
UPDATE commerce.job SET done_at = NULL, attempts = 0, run_at = now(), last_error = NULL, locked_until = NULL
 WHERE dedupe_key = 'refund:<refundId>';
-- hoặc, khi không còn dòng job:
INSERT INTO commerce.job (queue, dedupe_key, payload, run_at)
VALUES ('refund.execute', 'refund:<refundId>', '{"refundId":"<refundId>"}', now()) ON CONFLICT (dedupe_key) DO NOTHING;
```

**Refund `MANUAL_REQUIRED`** (incident `REFUND_FAILED`): hệ thống đã dừng. Chưa có giao diện staff.

1. **Trước tiên, kiểm trên portal của cổng xem giao dịch này đã có hoàn tiền chưa** (tìm theo `providerRef` của lượt thanh toán). Khi refund dừng sau 5 lần gọi cổng lỗi, một lần gọi trước đó có thể đã tới cổng mà ta không nhận được câu trả lời: tiền có thể **đã được hoàn**.
2. Đã có hoàn tiền với đúng số tiền: **không hoàn nữa**. Ghi mã giao dịch hoàn vào incident.
3. Chưa có: hoàn tay trên portal, rồi ghi lại trong incident.

 Sau đó: đơn vẫn giữ nguyên trạng thái (ví dụ PAID của suất đã huỷ) cho tới khi có luồng staff; báo dev để cập nhật đơn. **Không** đặt refund về `FAILED` để chạy lại sau khi đã hoàn tay với MoMo: tra cứu MoMo tìm theo mã refund của ta, sẽ không thấy lần hoàn tay và sẽ hoàn lần nữa.

## 3. Trả tiền hai lần (`DUPLICATE_PAYMENT`)

Đơn đã PAID bằng một lượt, rồi một lượt khác cũng thành công (thường do khách đổi phương thức giữa chừng). `Apply` đã tạo refund `DUPLICATE_PAYMENT` (APPROVED) cho lượt thừa và job hoàn tự động. Việc của người trực: kiểm refund đó về `SUCCEEDED`; nếu kẹt, xem [mục 2](#2-hoàn-tiền-kẹt-refund_stalled). Đóng incident khi refund xong.

## 4. Lệch số tiền (`AMOUNT_MISMATCH`)

Cổng báo đã nhận một số tiền khác đơn. Lượt thanh toán thành `AMOUNT_MISMATCH` (không bao giờ PAID), có refund `AMOUNT_MISMATCH` ở `REQUESTED` bằng đúng số tiền cổng báo, **chờ người duyệt**.

1. Tra giao dịch trên portal: số tiền thật đã trừ có khớp `refund.amount` không. IPN giả (ký đúng) không có tiền thật: khi đó **từ chối** (`REJECTED`), không duyệt.
2. Duyệt (chưa có API duyệt; dùng SQL, ghi lại người duyệt trong incident):

```sql
BEGIN;
UPDATE commerce.refund SET status = 'APPROVED', approved_at = now(), updated_at = now()
 WHERE id = '<refundId>' AND kind = 'AMOUNT_MISMATCH' AND status = 'REQUESTED';
INSERT INTO commerce.job (queue, dedupe_key, payload, run_at)
VALUES ('refund.execute', 'refund:<refundId>', '{"refundId":"<refundId>"}', now()) ON CONFLICT (dedupe_key) DO NOTHING;
COMMIT;
```

Từ chối: `UPDATE commerce.refund SET status = 'REJECTED', updated_at = now() WHERE id = '<refundId>' AND status = 'REQUESTED';`

## 5. API của cổng chết (`GATEWAY_API_DOWN`)

Biểu hiện: incident `GATEWAY_API_DOWN` (một cho mỗi cổng, `details.provider`, `details.lastError`); `dticket_payment_gateway_errors_total{op="VNPAY.query"}` (hoặc `.refund`, `.query_refund`, `MOMO.…`) tăng đều; WARN `payment.query: gateway error, the next query stays scheduled`; nhiều `PAYMENT_UNCONFIRMED` cùng lúc. Quy tắc: Mở khi, trong 5 phút gần nhất, mọi pod commerce cộng lại có **ít nhất 5 lần gọi cổng lỗi và không lần nào thành công**. Đóng khi, trong 5 phút gần nhất, có **ít nhất 1 lần thành công và không lần nào lỗi**. Mọi pod cộng chung số đếm (bảng `commerce.payment_gateway_health`), nên một pod gọi được cổng trong khi các pod khác vẫn lỗi **không** làm incident đóng. Xem số đếm 10 phút gần nhất:

```sql
SELECT bucket, sum(failures) AS loi, sum(successes) AS thanh_cong FROM commerce.payment_gateway_health
 WHERE provider = 'VNPAY' AND bucket > now() - interval '10 minutes' GROUP BY bucket ORDER BY bucket;
```

Hệ thống chịu được, không mất việc: tra cứu giữ lịch (tới +24 h, sau đó là đối soát), hoàn tiền lùi tới mỗi giờ. Thanh toán mới vẫn chạy được vì IPN và URL thanh toán không cần API này.

1. Thử gọi API của cổng từ trong cụm (cùng IP đi ra như commerce). Image commerce không có shell, nên dùng một pod curl tạm. Thay `<VNPAY_API_URL>` bằng giá trị trong Secret `dticket-commerce`:
   `kubectl -n dticket run pay-probe --rm -it --restart=Never --image=curlimages/curl:8.10.1 -- curl -sS -m 10 -X POST -H 'Content-Type: application/json' -d '{}' <VNPAY_API_URL>`.
   - Trả `{"vnp_ResponseCode":"99","vnp_Message":"Command not support"}`: mạng tới cổng thông.
   - Timeout hoặc connection reset: mạng có vấn đề, hoặc cổng đang chặn IP của ta (nhờ cổng mở IP đi ra của cụm).
2. Mọi request đủ trường đều trả `99 Unexpected error` không chữ ký: API `merchant_webapi` chưa bật cho TMN, hoặc cổng hỏng. Liên hệ VNPay (hotrovnpay@vnpay.vn) kèm TMN và giờ lỗi.
3. Trong lúc chờ: xử lý từng `PAYMENT_UNCONFIRMED` bằng tra portal ([mục 1](#1-mất-ipn-payment_unconfirmed)).
4. Cổng sống lại: không cần làm gì. Các job tự chạy theo lịch, và các lần hỏi mỗi giờ đã được rải trong 5 phút để không dồn vào cổng cùng lúc. Muốn nhanh hơn thì đưa job đang chờ lên sớm **theo từng đợt 500**, cách nhau 1 phút, để cổng vừa sống lại không bị dồn tải. Chạy lại câu này cho tới khi nó báo `UPDATE 0`:

```sql
UPDATE commerce.job SET run_at = now()
 WHERE id IN (SELECT id FROM commerce.job
               WHERE queue IN ('payment.query', 'refund.execute') AND done_at IS NULL AND run_at > now()
               ORDER BY run_at LIMIT 500);
```

## 6. Không pod nào có cổng (`GATEWAY_NO_WORKER`)

**Chuyện gì đã xảy ra.** Pod commerce nào thiếu một cổng trong `PAYMENT_METHODS` (hoặc thiếu khoá của cổng đó) thì không làm job của cổng ấy: nó trả job lại sau 1 phút để pod khác làm (WARN `gateway not enabled in this process, job left to another worker`, metric `dticket_payment_job_handbacks_total`). Khi một job tra cứu hoặc một refund bị trả lại suốt 30 phút, nghĩa là **không pod nào đang chạy** có cổng đó: mở `GATEWAY_NO_WORKER` (một cho mỗi cổng). Với refund, còn mở thêm `REFUND_STALLED` cho chính refund đó.

1. Xem cấu hình của từng pod commerce: mọi pod cùng một DB phải có cùng `PAYMENT_METHODS` và đủ khoá của từng cổng (`deploy/k8s/README.md`, Secret `dticket-commerce`). Ở dev: stack k8s OrbStack dùng chung DB với compose, nên cũng phải có khoá cổng (`pnpm dev:k8s:up` lấy từ `.env`).
2. Sửa Secret, rồi rollout lại commerce. Các job chạy tiếp. Incident tự đóng (tác vụ `payments.gateway_alerts`, mỗi phút) khi không còn lượt thanh toán hay refund nào của cổng đó bị trả lại. Một lượt có kết quả bằng IPN cũng không còn tính là bị trả lại.

Xem việc nào còn bị trả lại:

```sql
SELECT 'attempt' AS loai, id, handback_since FROM commerce.payment_attempt WHERE provider = 'VNPAY' AND handback_since IS NOT NULL
UNION ALL
SELECT 'refund', r.id, r.handback_since FROM commerce.refund r JOIN commerce.payment_attempt a ON a.id = r.payment_attempt_id
 WHERE a.provider = 'VNPAY' AND r.handback_since IS NOT NULL;
```

## Phát lại

Đưa một kết quả thanh toán vào hệ thống. Cách nào cũng đi qua `Apply` nên chạy lại nhiều lần cũng an toàn (lần sau trả `DUPLICATE`, không đổi gì).

**a. Tra cứu lại một lượt** (khi API tra cứu của cổng đã chạy). Job với `n = 0` chỉ hỏi một lần, không xếp lịch tiếp:

```sql
INSERT INTO commerce.job (queue, dedupe_key, payload, run_at)
VALUES ('payment.query', '<attemptId>:manual-' || extract(epoch FROM now())::bigint,
        '{"attemptId":"<attemptId>","n":0}', now());
```

Kiểm sau 1–2 giây: `SELECT status, result_source FROM commerce.payment_attempt WHERE id = '<attemptId>';` (`result_source = QUERY` là đã có kết quả).

**b. Nhờ cổng gửi lại IPN** (portal merchant hoặc bộ phận hỗ trợ của cổng), tới `PAYMENT_PUBLIC_BASE_URL/v1/payments/vnpay/ipn` (hoặc `/momo/ipn`).

**c. Giao lại một bộ tham số do cổng ký** (VNPay: chuỗi query của URL return mà khách gửi, hoặc lấy từ log edge). Chữ ký được kiểm như IPN thật; sửa một ký tự là bị từ chối (`97`):

```bash
curl -sS "$PAYMENT_PUBLIC_BASE_URL/v1/payments/vnpay/ipn?<chuỗi query nguyên vẹn, có vnp_SecureHash>"
# {"RspCode":"00",…} = đã ghi nhận; "02" = đã có kết quả từ trước; "97" = chữ ký sai
```

Không bao giờ tự ký một bộ tham số bằng `VNPAY_HASH_SECRET` để "đẩy" một đơn sang PAID: đó là tạo ra một khoản thanh toán không có tiền thật.
