# Quyết định và chỗ lệch khỏi spec

Các quyết định dưới đây được chốt trong lúc thực thi plan checkout (25–27/11/2026). Nguồn gốc là các dòng `Ruling:` trong `.superpowers/sdd/2026-11-25-checkout-and-event-admin/progress.md`. Spec là căn cứ ràng buộc. Khi plan và spec mâu thuẫn, spec thắng, trừ khi người dùng yêu cầu khác.

## Theo yêu cầu của người dùng

| Quyết định | Lý do | Cái giá nếu sai |
|---|---|---|
| Sơ đồ ghế nhập bằng file JSON (`seatmap/v1`), không làm trình soạn sơ đồ | người dùng yêu cầu | phải chỉnh định dạng file |
| Ảnh lưu trên kho S3 (SeaweedFS ở dev; MinIO đã bỏ), có nginx giả lập CDN | người dùng yêu cầu; theo flow presign của 01 §1.6 | chỉ chỉnh cấu hình |
| Thêm task chống bot ở checkout (GO-API-30); task web lùi thành GO-API-31 | người dùng gửi một script mua tự động | thêm một task |
| Kho S3 ở dev đổi từ MinIO sang SeaweedFS 3.97, khoá digest, tách hai bucket | image MinIO chính chủ không còn trên Docker Hub và quay.io; người dùng muốn dùng một S3 mã nguồn mở thay thế | phải viết lại script khởi tạo kho |

## Khi spec, plan và code lệch nhau

| Quyết định | Lý do | Cái giá nếu sai |
|---|---|---|
| Publish bắt buộc có cover; seed và test được cập nhật theo | spec 01 §1.3 | bỏ đi một điều kiện kiểm tra |
| Thêm `SALE_CANCELLED` vào `refund_kind`; tên cột là `discount_amount`; giữ `refund_batch` và `refund_item` | 07 cần `SALE_CANCELLED`; đặt tên theo spec 02 | sửa nhỏ migration |
| `refund_auto_uq` thêm kind AMOUNT_MISMATCH và điều kiện `status <> 'REJECTED'` | spec 02 §1.9 | sửa index |
| Ghế trùng trong một yêu cầu đặt vé được gộp lại, không trả 422 | spec 01 §3.4 | sửa một dòng |
| Sơ đồ ghế công khai là bản chụp riêng của từng suất (`show_section`, `show.seatmap_view_box`), chụp lúc tạo ghế | brief yêu cầu bản chụp | thừa một bảng |
| Lối đi trong hàng khai báo bằng `pos` / `aisleAfter`, không dùng `pos = index` như plan | spec 01 §3.7 và trường hợp T12 | bỏ một trường định dạng |
| Chỉ tạo ghế cho suất khi sự kiện còn DRAFT (`EVENT_NOT_DRAFT`) | giữ nguyên mã ghế người mua đã thấy sau khi publish | muốn đổi sơ đồ sau publish phải huỷ rồi tạo lại sự kiện |
| Idempotency-Key có lease token, và route cùng hash body nằm trong mọi câu WHERE ghi | request cũ không được đè lên request đã tiếp quản | thêm chút code |
| Huỷ một đơn không còn chờ thanh toán trả `ORDER_NOT_PENDING`, không dùng `ORDER_NOT_CANCELLABLE` | spec 02 §9.1 và §9.4 | đổi tên mã lỗi |
| `/dev/token` tạo luôn dòng `customer` (chỉ ở DevEnv) | để e2e và loadtest đặt được đơn | – |
| Kiểm claim `phone_verified` trong JWT **trước** guard; kiểm DB vẫn giữ sau guard (lệch 07 §3.1, đã ghi vào spec) | khách chưa xác minh SĐT không mất lượt giữ chỗ | claim có thể cũ, nhưng kiểm DB vẫn chặn |
| Tác vụ định kỳ dùng dòng `periodic_lease` thay cho session advisory lock | lock cũ giữ một kết nối suốt lúc chạy, có thể làm sweeper bị treo | thêm một bảng |
| Đánh giá risk chạy trên pool riêng (`RISK_PG_MAX_CONNS`, mặc định 2), số việc đồng thời không vượt kích thước pool | không chiếm kết nối của job nhả chỗ hết hạn | – |
| SQL kiểm bất biến nằm ở một file duy nhất `inventory/invariants.sql`, Go, e2e và k6 cùng đọc | trước đó có ba bản sao và đã lệch nhau | – |
| Lượt thanh toán EXPIRED vẫn được hỏi lại cổng (worker, return, đối soát); R2 chỉ miễn cho các mã "chưa thu tiền" (`pending_code` ∈ VNPay 91/01, MoMo 1000/42) | chống trường hợp tiền về mà không có vé (07 D7) | báo động thừa khi VNPay trả ResponseCode 00 kèm TransactionStatus 01 |
| Lỗi tạo giao dịch ở cổng: lần đầu 502; gửi lại cùng key trả `409 PAYMENT_ATTEMPT_FAILED`; web tạo key mới | tránh kẹt mãi ở 502 | – |
| Đường admin khoá với `lock_timeout 5s`, quá hạn trả `503 ADMIN_BUSY_RETRY` | không chờ vô hạn trong giờ cao điểm | – |

## Lệch khỏi spec, có chủ ý

Các điểm này đã ghi ở đầu spec 07:

- **Không phát vé, không mã giảm giá.** Đơn dừng ở PAID; I5 (vé) bị bỏ qua.
- **Test tranh chấp dùng 2 000 request đồng thời** trong test int, không dùng 10 000. Có script k6 riêng (`tools/loadtest/wr/checkout.js`) nhưng chưa chạy.
- **Sơ đồ ghế bằng JSON** thay cho trình soạn sơ đồ.
- **Kho dev là SeaweedFS, CDN dev là nginx.** Prod dùng S3 và CloudFront.
- **Phương thức thanh toán và site key Turnstile của web nhận lúc build** (`VITE_*`). Chưa có endpoint `GET …/payment-methods` theo 02 §9.1.
- **Tiền tệ:** mọi số tiền là VND kiểu `int64`, ra JSON dưới dạng chuỗi số nguyên (`Money`).
