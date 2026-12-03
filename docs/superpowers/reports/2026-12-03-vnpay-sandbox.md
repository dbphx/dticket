# VNPay sandbox: kiểm thử đầu cuối, 2026-12-03 (GO-API-126)

Branch `feat/scalable-deploy` @ feaf8f6. Stack: compose `dticket-full` (commerce 1 bản), VNPay sandbox (`sandbox.vnpaytest.vn`, TMN `DBYWO1XO`). IPN và return tới máy qua Cloudflare tunnel `https://dticket-dev.dcompa.online` → gateway :8080. Trình duyệt: Playwright (headless Chromium), thẻ test NCB `9704198526191432198` / NGUYEN VAN A / 07/15 / OTP 123456.

Tooling (commit cùng báo cáo, không chứa bí mật, đọc `VNPAY_ENV_FILE=.env`): `tools/dev/vnpay/`
- `run.mjs <scenario>`: tạo event `[TEST-PAY]`, đơn, lần thanh toán; lái trang VNPay; chụp trạng thái DB trước/sau. Kết quả JSON + ảnh: `.dev/vnpay/runs/` (gitignored).
- `api.mjs querydr|refund|probe`: gọi thẳng `merchant_webapi` của VNPay, ký giống `vnpay.go`.

## Tóm tắt

Thanh toán thật trên sandbox chạy đúng: ký URL đúng, VNPay gọi IPN về, đơn PAID đúng một lần, vé và mail được tạo. Huỷ, hết giờ, gọi lại IPN trùng, IPN giả đều xử lý đúng.

Nhưng **API `merchant_webapi` của sandbox (querydr và refund) trả `99 Unexpected error` cho mọi request**, kể cả request sai mã merchant hay sai chữ ký. Nên mọi đường dựa vào API này đều chưa chứng minh được: khôi phục đơn khi mất IPN, và mọi lần hoàn tiền tự động. Hai lỗi phía code làm việc này tệ hơn (B2, B3).

| # | Phát hiện | Mức độ go-live |
|---|---|---|
| B1 | querydr / refund trên sandbox luôn trả `99` không ký. Không phải lỗi ký của ta (bằng chứng ở mục Q). Phải hỏi VNPay bật `merchant_webapi` cho TMN, rồi chạy lại kịch bản 5, 6, 8, 9 | **Blocker** (chưa kiểm được hoàn tiền và tra cứu) |
| B2 | Mất IPN = **mất tiền của khách trong im lặng**: đơn EXPIRED, attempt EXPIRED, không refund, không incident; M1–M3 vẫn xanh. Chỉ querydr cứu được, mà querydr không chạy. Job `payment.query` chết sau ~17 phút, không có lần +5/+15/+60 phút; R2 chỉ báo sau 72 giờ | **Critical** |
| B3 | `vnpay.go:266-268` báo phản hồi không ký (lỗi 99 của cổng) thành `invalid signature`. Log và incident nói sai nguyên nhân | Medium |
| B4 | Hoàn tiền: lần gọi lại luôn tra cứu (querydr) trước. querydr hỏng ⇒ không bao giờ gọi refund lần 2 ⇒ refund kẹt FAILED tới `REFUND_STALLED` (~17 phút). Không có đường nào hoàn tiền được khi querydr hỏng | High (phụ thuộc B1) |
| B5 | Worker không bật cổng VNPAY vẫn nhận job VNPay và **chốt refund thành MANUAL_REQUIRED vĩnh viễn** (`refund.go:110-113`). Trên dev, commerce của stack k8s dùng chung DB đã lấy job như vậy. Ở prod: một pod cấu hình thiếu VNPAY lúc rolling deploy cũng gây ra điều này | Medium |
| B6 | Web: allowlist mặc định `apps/web/src/config.ts:21` chỉ có `sandbox.vnpayment.vn`. Cổng bây giờ trả `sandbox.vnpaytest.vn` ⇒ checkout chặn redirect ("Cổng thanh toán trả về một địa chỉ không được phép"). Cần thêm `sandbox.vnpaytest.vn` vào mặc định | Medium (chỉ sandbox) |
| B7 | Thanh toán trễ thật qua VNPay gần như không xảy ra: VNPay khoá trang đúng lúc `vnp_ExpireDate` (= hết hold), còn ta hết hạn đơn sau đó 2 s. Đường trễ chỉ xảy ra khi IPN tới trễ (VNPay gửi lại, hoặc mạng chậm) | Info |
| B8 | Sai OTP 3 lần, thẻ không đủ số dư: VNPay giữ khách ở trang, **không gửi IPN hay return**. Mã lỗi duy nhất về tới ta là 24 (khách huỷ) và 15 (quá giờ) | Info |

Bất biến cuối buổi: inventory I1–I6 = 0 vi phạm (toàn DB); M1–M3 trên các show `[TEST-PAY]` = 0 vi phạm. Lưu ý: M1–M3 xanh **không** bắt được B2 (attempt EXPIRED không phải SUCCEEDED dù tiền đã trừ).

## Kết quả theo kịch bản

| # | Kịch bản | Mong đợi | Thực tế | Kết luận |
|---|---|---|---|---|
| 1 | Thành công (chạy 2 lần) | PAID 1 lần, 2 vé, 1 mail | PAID qua IPN (`RspCode 00`), hold CONVERTED, 2 vé VALID, `email_message` LOGGED. Return tới sau IPN → DUPLICATE, không đổi gì | **PASS** |
| 2 | Khách bấm "Hủy thanh toán", rồi trả lại | Không PAID; trả lần 2 được | IPN `24/02` → attempt 1 FAILED (`24`), đơn vẫn PENDING_PAYMENT, hold ACTIVE. POST payments mới → attempt 2, TxnRef mới → trả xong → PAID, 2 vé, mail | **PASS** |
| 3 | Sai OTP / thẻ lỗi | Có mã lỗi, Apply xếp FAILED | Sai OTP 3 lần: VNPay báo "nhập sai quá 3 lần", **không IPN, không return**, attempt vẫn PENDING. Bấm "Hủy" → `24` → FAILED. Thẻ hết số dư `9704195798459170488`: lỗi hiện tại trang, không callback. Mã lỗi thật chỉ có 24 và 15; cả hai → FAILED đúng (`vnpOutcome`) | **PASS** (B8) |
| 4 | Mở trang, không trả, hết giờ | Attempt EXPIRED, nhả chỗ, đơn EXPIRED | Hết hold (10 phút): đơn EXPIRED, hold EXPIRED, attempt EXPIRED. Trang VNPay đếm ngược về 0 rồi chuyển về return với `15/02` → ta tra querydr (hỏng) → log ERROR, không đổi gì, khách thấy trang kết quả (EXPIRED). Trả lại → 409 `ORDER_NOT_PENDING` | **PASS** (attempt không bao giờ có kết quả cuối vì querydr; R2 sẽ báo sau 72 h) |
| 5 | Trả trễ (hold 120 s) | Đường trễ: giữ lại chỗ → PAID, hoặc hoàn tiền | (a) Chờ đơn EXPIRED rồi mới nhập OTP: **VNPay không cho trả** – trang chuyển "Giao dịch đã quá thời gian chờ thanh toán", return `15`. (b) Trả xong khi IPN bị chặn, đơn hết hạn, rồi giao IPN do VNPay ký (xem 6): đơn còn chỗ `f5793a2a` → **PAID trễ** (`LATE_PAYMENT_REHELD`), giữ lại 2 chỗ, 2 vé VALID. Đơn hết chỗ `01f656a1` (một khách khác giữ 2 chỗ cuối) → incident `LATE_PAYMENT_NO_INVENTORY` + refund LATE_PAYMENT tạo ngay; gọi refund VNPay → 99 → FAILED | **PASS** logic / **FAIL** hoàn tiền (B1) |
| 6 | Mất IPN (tunnel tắt khi trả) | `payment.query` hoặc đối soát đưa đơn về PAID | 2 đơn trả thành công ở VNPay (TransactionNo 15758525, 15758526). Không IPN, không return. `payment.query` +2 phút lỗi 99 ("invalid signature") 10 lần rồi chết. Hết hold → đơn **EXPIRED, không refund, không incident**. Bật lại tunnel lúc 16:22 và chờ 14 phút: VNPay **không gửi lại IPN** (0 callback cho 2 TxnRef). Chỉ khi tôi tự giao URL return do VNPay ký làm IPN thì đơn mới về PAID / được hoàn (xem 5b). | **FAIL** (B2) |
| 7 | IPN trùng / giả | 02 / 97 / 01 / 04, không đổi gì | Gửi lại đúng IPN 5×: `02 Order already confirmed`, đơn không đổi, 5 dòng log DUPLICATE. Sửa `vnp_Amount`, giữ hash cũ: `97`. Bỏ hash: `97`. Ký đúng, TxnRef lạ: `01`. Ký đúng, sai số tiền: `04`, attempt AMOUNT_MISMATCH, incident AMOUNT_MISMATCH, refund REQUESTED chờ duyệt (không tự chạy) | **PASS** |
| 8 | Trả 2 lần một đơn | Incident DUPLICATE_PAYMENT + tự hoàn | Lần POST VNPAY thứ 2 trả **cùng** pay URL (không tạo attempt mới), nên dùng MOCK trả trước rồi trả attempt VNPay. Kết quả: incident DUPLICATE_PAYMENT, refund DUPLICATE_PAYMENT tạo ngay. Gọi refund VNPay → 99 → FAILED; lần 2 bị commerce k8s (không bật VNPAY) lấy → MANUAL_REQUIRED + REFUND_FAILED | **PASS** logic / **FAIL** hoàn tiền (B1, B5) |
| 9 | Huỷ show của đơn PAID | Refund SALE_CANCELLED gọi VNPay thành công | Refund SALE_CANCELLED tạo ngay. Gọi refund VNPay → 99 → FAILED; các lần sau dừng ở querydr (99). Lần gọi sau bị commerce k8s (không bật VNPAY) lấy → MANUAL_REQUIRED + REFUND_FAILED (B5). Đơn vẫn PAID, vé vẫn VALID tới khi hoàn xong | **FAIL** (B1, B4) |

Độ trễ: IPN trả lời 50–800 ms bình thường; 6–7,5 s lúc 16:12 do cả stack chậm (outbox lease timeout, blocklist refresh timeout cùng lúc) – vấn đề môi trường, không riêng IPN.

## Q. Vì sao querydr / refund trả 99

### (a) Không phải lỗi của request ta gửi

Request của ta khớp tài liệu VNPay (trang querydr&refund): đủ trường, thứ tự hash `RequestId|Version|Command|TmnCode|TxnRef|TransactionDate|CreateDate|IpAddr|OrderInfo`, ngày `yyyyMMddHHmmss` GMT+7 (đồng hồ máy khớp header `Date` của VNPay tới 1 s), `vnp_TransactionDate` = `vnp_CreateDate` của URL thanh toán.

Thử bằng `api.mjs probe` và các biến thể (đều trên cả `sandbox.vnpaytest.vn` lẫn `sandbox.vnpayment.vn`):

| Request | Trả lời |
|---|---|
| `{}` | `99 Command not support` |
| chỉ `vnp_Command` | `99 Parameter required` |
| thiếu bất kỳ 1 trường bắt buộc | `99 Parameter required` |
| đủ trường, ký đúng | `99 Unexpected error` |
| đủ trường, hash = `"00"` | `99 Unexpected error` (lẽ ra `97`) |
| đủ trường, TmnCode `XXXXXXXX` | `99 Unexpected error` (lẽ ra `02`) |
| TxnRef không tồn tại | `99 Unexpected error` (lẽ ra `91`) |
| IP public, OrderInfo ASCII, có `vnp_TransactionNo`, `Content-Type: Application/json`, version 2.0.0, ngày sai định dạng | đều `99 Unexpected error` |
| refund cho giao dịch đã trả (TxnRef LBKAZ7BFI5PBLARLFYQH, TransactionNo 15758492) | `99 Unexpected error` |

Server kiểm "có đủ tham số" rồi hỏng **trước** bước kiểm mã merchant (02) và chữ ký (97). Không có trường nào ta đổi làm thay đổi kết quả. Kết luận: lỗi nằm phía VNPay sandbox – API chưa được bật cho TMN `DBYWO1XO`, hoặc sandbox hỏng chung. Không có TMN thứ hai để phân biệt hai khả năng này. Việc cần làm: gửi VNPay (hotrovnpay@vnpay.vn) request mẫu trên, nhờ bật `merchant_webapi` cho TMN, rồi chạy lại `api.mjs querydr` cho giao dịch đã trả.

### (b) Code báo sai nguyên nhân

`backend/internal/payments/vnpay.go:262-268` (`api`) kiểm chữ ký phản hồi trước khi xem `vnp_ResponseCode`. Phản hồi lỗi không có `vnp_SecureHash` ⇒ `ErrBadSignature` ⇒ log `vnpay querydr: payments: invalid signature (response)`. Cách sửa:

```go
if resp["vnp_SecureHash"] == "" { // gateway error, unsigned (e.g. 99 Unexpected error): not a forged answer
    return nil, fmt.Errorf("vnpay %s: gateway error %s %q (unsigned)", req["vnp_Command"], resp["vnp_ResponseCode"], resp["vnp_Message"])
}
```

Lỗi này là lỗi tạm (thử lại được), không phải `ErrBadSignature`. Phản hồi **có** hash mà sai thì vẫn là `ErrBadSignature`. Không dùng nội dung phản hồi không ký để ra quyết định.

## Chi tiết các lỗi và cách sửa

### B2. Mất IPN thì tiền khách bị giữ mà không ai biết (Critical)

Bằng chứng (đơn `f5793a2a-…`, `01f656a1-…`, hold 120 s, trả lúc 16:14:13, tunnel tắt):
- VNPay: `vnp_ResponseCode=00`, `vnp_TransactionStatus=00` (trên URL return mà trình duyệt không tới được ta).
- 16:15:50 `payment.query` lần 1 lỗi; job retry theo backoff 2–512 s, 10 lần, rồi chết (`job.attempts = max_attempts`).
- 16:16:02 hold hết hạn: `OnHoldExpiring` gọi `QueryPending` lỗi, log "gateway query failed", rồi vẫn hết hạn đơn (`orders/expire.go:113-120`, đúng thiết kế).
- Kết quả: đơn EXPIRED, attempt EXPIRED, `result_source` NULL, 0 refund, 0 incident.

Nguyên nhân gốc:
1. Chỉ querydr mới cứu được đơn khi mất IPN (return cũng chỉ áp dụng sau khi querydr nói SUCCESS: `handler.go:440-446`). querydr hỏng ⇒ không có đường nào.
2. `query.go:68-71`: lỗi query trả về runner ⇒ retry ~17 phút rồi chết. Chuỗi +5/+15/+60 phút chỉ được xếp khi query **thành công** và còn pending (`query.go:76`), nên lỗi cổng làm mất luôn các lần sau.
3. Đối soát hằng ngày cũng dùng querydr; R2 chỉ báo sau 72 h.

Cách sửa:
- Bắt buộc: querydr chạy được (B1) trước go-live.
- `payment.query`: khi cổng lỗi, vẫn xếp lần kế tiếp theo lịch (+5/+15/+60) thay vì để runner retry tới chết.
- Cảnh báo sớm: attempt EXPIRED mà mọi lần query đều lỗi sau 1 giờ ⇒ log `alert=P1` (không chờ 72 h).
- Lưu lại URL return đã ký nếu có (khi return tới mà querydr lỗi): dữ liệu do VNPay ký, có thể dùng như IPN. Hiện return chỉ được log, không được áp dụng.

### B3. Phản hồi lỗi bị gọi là "invalid signature" (Medium)

Xem Q(b). Ảnh hưởng: on-call đi tìm lỗi khoá ký trong khi cổng đang lỗi. Refund ghi `failure_reason = "vnpay refund: payments: invalid signature (response)"`.

### B4. Hoàn tiền kẹt khi querydr hỏng (High, phụ thuộc B1)

`refund.go:122-128`: mọi lần gọi lại đều tra cứu trước bằng `QueryRefund` (querydr). Lỗi ⇒ trả lỗi ⇒ không bao giờ tới lần gọi refund thứ 2. Bằng chứng: refund SALE_CANCELLED `01a23cb8-a30a-…` và LATE_PAYMENT `01a23cb8-e3f5-…`: `attempt_count = 1`, lỗi các lần sau đều `query: vnpay querydr: …`. Job của refund LATE_PAYMENT chạy hết 10 lượt (16:24:40 → 16:41:49); lượt cuối do commerce k8s nhận nên kết thúc ở MANUAL_REQUIRED "gateway VNPAY is not enabled" thay vì `REFUND_STALLED` (B5). Cả 3 refund tự động của buổi test đều kết thúc MANUAL_REQUIRED, **0 refund thành công trên VNPay**.

Đây là thiết kế chủ ý (không hoàn hai lần). Nhưng khi VNPay trả lỗi **không ký** ở lần gọi đầu thì chắc chắn chưa hoàn. Cách sửa: khi lần trước kết thúc bằng phản hồi lỗi rõ ràng từ cổng (có `vnp_ResponseCode`, không phải timeout), lần sau được gọi lại refund mà không cần querydr. Chỉ bắt buộc querydr khi lần trước timeout hoặc mất kết nối.

Thêm: lần gọi lại dùng lại cùng `vnp_RequestId` (= ref của refund). Tài liệu VNPay ghi `vnp_RequestId` "không được trùng trong ngày". Nếu VNPay coi đó là request trùng, lần gọi lại có thể nhận `94` mà code đang hiểu là "đang xử lý" (`vnpay.go:334`). Chưa kiểm được (B1).

### B5. Worker thiếu cổng chốt refund thành MANUAL_REQUIRED (Medium)

`refund.go:110-113`: provider không có ⇒ `refundManual` ngay, không retry. `query.go:98-101`: tương tự, payment.query lỗi "not enabled" và đốt lượt retry. Trên dev, commerce của stack k8s (dùng chung Postgres, không bật VNPAY) nhận job `refund.execute` của refund DUPLICATE_PAYMENT `01a23cb7-8f56-…` ⇒ MANUAL_REQUIRED + incident REFUND_FAILED "gateway VNPAY is not enabled". Cách sửa: worker chỉ nhận job của cổng mình bật, hoặc trả `ErrRetryAt` (không chốt) khi thiếu cổng.

### B6. Allowlist host của web

`apps/web/src/config.ts:21` `DEFAULT_PAYMENT_HOSTS` thiếu `sandbox.vnpaytest.vn`. Sandbox hiện dùng host này (`VNPAY_PAY_URL`), nên checkout từ chối redirect nếu không đặt `VITE_PAYMENT_HOSTS`. Sửa: thêm `sandbox.vnpaytest.vn` vào mặc định.

### Ghi chú khác
- Lần POST payments thứ 2 cùng phương thức trả **cùng pay URL** khi attempt còn hạn (`attempt.go:175`). Vì vậy không thể trả hai lần cùng một TxnRef qua VNPay; trả hai lần chỉ xảy ra khi đổi phương thức hoặc attempt cũ đã hỏng.
- Khách quay về từ VNPay mà chưa đăng nhập trên trình duyệt đó thì thấy trang đăng nhập (`/login?next=/payment-result…`). Đúng thiết kế, nhưng nên nhớ khi test trên điện thoại khác.
- Refund AMOUNT_MISMATCH 301 000 đ ở kịch bản 7 là của một IPN do tôi tự ký (không có tiền thật). **Không duyệt** refund này (`01a23cad-…` của đơn `2af194af-…`).

## Trả lời câu hỏi go-live (operations.md, "Điều kiện go-live" mục 1, phần VNPay)

1. **Mã hoá và ký có đúng không?** Đúng với URL thanh toán, IPN và return: VNPay chấp nhận URL ta ký (có dấu cách trong `vnp_OrderInfo`, mã hoá kiểu PHP `urlencode`); IPN/return VNPay gửi về đều qua kiểm chữ ký (`signature_valid = true`), IPN sửa 1 trường bị từ chối `97`. Với querydr/refund: chuỗi hash khớp tài liệu, nhưng chưa có phản hồi có chữ ký để kiểm phía ngược lại (B1).
2. **91 / 01 có nghĩa "chưa thu tiền" không?** Theo tài liệu: querydr `91` = không tìm thấy giao dịch; `vnp_TransactionStatus 01` = giao dịch chưa hoàn tất. Không kiểm được thực tế (querydr luôn 99). Quan sát thêm: giao dịch hết giờ trả về `vnp_ResponseCode 15`, `vnp_TransactionStatus 02` (lỗi), không phải 01; khách huỷ trả `24/02`. Cả hai map sang FAILED, đúng.
3. **Cổng có chống trùng `requestId` khi hoàn tiền không?** Chưa kiểm được (refund luôn 99). Tài liệu nói `vnp_RequestId` phải khác nhau trong ngày và mã `94` = "đã có yêu cầu hoàn cho giao dịch này đang xử lý". Code hiện gọi lại với **cùng** RequestId (xem B4) – cần VNPay xác nhận cách họ xử lý.

## Dữ liệu test (để xoá sau)

14 event `[TEST-PAY]` (mỗi event 1 show, 1 loại vé GA, venue `[TEST-PAY] venue …`) và 15 đơn. Trạng thái lúc 16:37 UTC:

| Event | Đơn | Kịch bản | Trạng thái |
|---|---|---|---|
| `01a23c9b-80ec-7eb1-8b83-b61da9404309` | `a94a29a1-1575-51bb-b1d9-1cd4988bb4fd` | thử trước buổi (thành công) | PAID |
| `01a23ca3-7e21-7cc4-9629-3e2495de9329` | `57f45fdc-e81d-5129-a1f1-03430548cd5d` | 4 hết giờ | EXPIRED |
| `01a23ca3-d621-7e07-bed2-b6e38571183f` | `61631b21-6b0f-596c-b1f0-8294af4e3d03` | 1 thành công (không e-mail) | PAID |
| `01a23ca6-2b9f-79ab-98bb-5a69a27a3087` | `8ad859c1-e764-5c99-85d3-707bb37c0f66` | 1 thành công; 7 replay | PAID |
| `01a23ca6-bd75-74df-9153-437240cf6fdf` | `c6f61168-a07b-5b71-bd1c-96251e7810f3` | 5a trả sau khi hết hạn | EXPIRED |
| `01a23ca6-bd94-7f06-85bf-9e072833f65d` | `efdff391-1b68-5546-9f62-42e2fd53d143` | 2 huỷ rồi trả lại | PAID |
| `01a23ca7-b8b4-763e-9098-9dab60e05399` | `dc23a872-3ae6-5e3e-b06b-7c303527a4f7` | 3 sai OTP | EXPIRED |
| `01a23caa-c020-7527-a0c7-f45ae4cbd13f` | `dd4317da-a13c-5be6-a812-0a15785d85be` | 3 sai OTP rồi huỷ | EXPIRED |
| `01a23cab-b3df-730c-8685-84c142560cd2` | `f1ae45a7-8758-5281-86d8-6a0b611f1934` | 3 thẻ hết số dư | EXPIRED |
| `01a23cad-dded-7968-9503-c9efc1eb9e58` | `2af194af-eea4-5b09-8af6-1b44784d3888` | 7 sai số tiền (refund REQUESTED, **không duyệt**) | EXPIRED |
| `01a23cae-f191-7bc0-b2ce-f3d25fbeffff` | `01f656a1-89d7-5631-9165-4b6e21afe0ee` | 6 + 5b hết chỗ → refund | EXPIRED |
| `01a23cae-f191-7bc0-b2ce-f3d25fbeffff` | `47dae262-8120-5896-a10c-b5cc3822981a` | khách giữ chỗ cho 5b | EXPIRED |
| `01a23cae-f1c5-71ac-964a-68ddf9ccb928` | `f5793a2a-5853-534c-923f-7da2412fe17a` | 6 + 5b PAID trễ | PAID |
| `01a23cb7-045b-7c6e-9fb0-9fb516db0cde` | `a58457d5-9139-5514-9365-d17e8dd3ce14` | 8 trả 2 lần | PAID |
| `01a23cb8-1e5c-7d33-8f59-787c7aaa1eaf` | `904d9351-c443-5990-9b57-4e03d9791d7a` | 9 huỷ show (show CANCELLED) | PAID |

Giao dịch thật trên sandbox chưa được hoàn (refund API hỏng): TransactionNo 15758525 (đơn `01f656a1`), cái trả trùng của đơn `a58457d5`, cái của đơn `904d9351`. Các giao dịch còn lại là giao dịch trả vé thật đã PAID.

Môi trường: (1) 16:15–16:22 một agent khác dựng lại stack ở chế độ chỉ MOCK; VNPay tắt trong lúc đó (2 đơn của kịch bản 6 rơi vào khoảng này, không ảnh hưởng kết luận vì tunnel cũng đang tắt). (2) Stack k8s của user dùng chung Postgres và lấy job `payment.query` / `refund.execute` của compose (B5).
