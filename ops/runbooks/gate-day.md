# Runbook: ngày diễn có soát vé

Áp dụng cho sự kiện có vé QR và thiết bị soát vé (PWA `/checkin/`). Thiết kế: [flows.md §17](../../docs/system/flows.md), spec [03-tickets-checkin.md](../../docs/superpowers/specs/dticket/03-tickets-checkin.md). Nhân sự: một người phụ trách admin (tab "Soát vé"), mỗi cổng một người cầm máy.

## Giới hạn đã biết (đọc trước)
- **Camera chưa kiểm trên iOS Safari và máy thật.** Tự động hoá chỉ chạy camera giả của Chrome. Trước sự kiện thật đầu tiên: thử cả quy trình (enroll, quét vé in và vé trên màn hình, offline) trên **một Android tầm trung và một iPhone**, ở đúng loại ánh sáng của địa điểm.
- Image web production phải build **không có** `VITE_CHECKIN_TEST_HOOK` (cờ mở `window.__dtScan` cho test): `apps/web/Dockerfile --build-arg BUILD_MODE=prod` (`pnpm pages:build:prod`), build tự dừng nếu bundle còn `__dtScan`. `pnpm pages:build` bật cờ này cho image compose; không dùng nó cho prod. Kiểm lại bản đã build: `node tools/web/prod-build.mjs verify` (hoặc `grep -r __dtScan apps/checkin/dist` phải rỗng).
- Chưa có PIN ca (nhãn người quét trống), chưa re-entry, chưa tra cứu theo SĐT.
- Server không ép cổng: máy tự báo `SAI KHU` theo luật của cổng.
- `/v1/checkin/enroll` giới hạn 10 lần/phút/IP. Nhiều máy cùng một mạng của địa điểm có thể gặp 429: đợi 60 s, enroll lần lượt.
- Máy mất tín hiệu lâu vẫn quét tiếp bằng dữ liệu cũ: vé bị huỷ hoặc hoàn sau lần đồng bộ cuối thì máy chưa biết.

## Trước giờ mở cửa (≥ 60 phút)
1. Admin → sự kiện → tab **Soát vé** → chọn suất. Tạo **cổng** (tên, hạng vé và khu được phép; để trống = mọi vé).
2. Mỗi máy: mở `https://<web>/checkin/` bằng Chrome (Android) hoặc Safari (iPhone), cho phép **camera**. Ở admin bấm **Thêm thiết bị** (chọn cổng, đặt nhãn, ví dụ `A-01`) để nhận mã 8 ký tự + QR `DTENROLL:`. Quét QR hoặc gõ mã trên máy. Mã dùng **một lần**, hết hạn sau **15 phút**; hết hạn thì tạo mã mới.
3. Máy tự tải dữ liệu (**bootstrap**) ngay sau enroll. **Mỗi máy phải enroll và bootstrap xong ≥ 60 phút trước giờ mở cửa**, ở nơi có mạng tốt, không để tới cổng mới làm.
4. Mỗi cổng có **một máy dự phòng** đã enroll và bootstrap sẵn, cắm sạc, chưa dùng.
5. Kiểm **thanh trạng thái** trên máy: "Đồng bộ lúc hh:mm:ss" cập nhật mỗi vài giây, số chờ gửi = 0, online. Ở admin, bảng thiết bị: chấm online xanh, pin hợp lý; số `valid` khớp số vé đã bán.
6. **Lưu trữ bền:** PWA tự gọi `navigator.storage.persist()`; nếu trình duyệt hỏi thì chọn Cho phép. Thêm PWA vào màn hình chính (iPhone: Chia sẻ → Thêm vào MH chính) để iOS không xoá dữ liệu.
7. Quét thử **một vé thật** của nhóm nội bộ: ra `OK` xanh; quét lại sau 3 s ra `ĐÃ QUÉT` đỏ. Vé thử sẽ thành `CHECKED_IN` (dùng vé nội bộ, không dùng vé của khách).
8. Màn hình: độ sáng cao, tự khoá ≥ 5 phút, tắt tiết kiệm pin; mở sẵn trang trước khi đứng cổng.

## Trong sự kiện
**Thanh trạng thái** (trên cùng màn quét):

| Hiện | Nghĩa | Làm gì |
|---|---|---|
| "Đồng bộ lúc …" bình thường | ổn | – |
| cam (> 2 phút chưa đồng bộ) | mất mạng hoặc server chậm | **vẫn quét được** (offline); tìm chỗ có sóng, không tắt trang |
| đỏ (> 10 phút) | lâu không đồng bộ | báo admin; đổi máy dự phòng nếu máy này không tự hồi |
| "Có lượt quét không gửi được (N)" | N scan bị server từ chối hoặc kẹt | báo admin xem; **không xoá dữ liệu trình duyệt** |
| "Vé … vừa được xác định là trùng" | một máy khác (offline) đã cho vào trước | ghi nhận; xem admin → bất thường |

**Màn kết quả.** `OK` xanh tự đóng sau 1,5 s; mọi màn lỗi **chờ chạm** mới đóng:
- **VÉ KHÔNG HỢP LỆ (đỏ):** "Không đọc được mã" (QR hỏng / không phải vé), "Vé giả hoặc đã bị thay thế" (chữ ký sai hoặc khoá lạ), "Không có trong danh sách" (vé chưa đồng bộ hoặc của suất khác), "Vé đã huỷ" (hoàn tiền / huỷ suất). Không cho vào; chỉ khách tới quầy hỗ trợ.
- **SAI SUẤT (cam):** vé của suất khác.
- **SAI KHU (cam):** "Vé {hạng} — vui lòng đến {cổng}". Chỉ đúng cổng, không cho vào cổng này.
- **ĐÃ QUÉT (đỏ):** "lúc hh:mm ở {cổng} (máy {nhãn})". Vé đã vào; nếu khách nói chưa vào, chuyển quầy hỗ trợ xem lịch sử (nút lịch sử trên máy, hoặc admin → bất thường). Không cho vào lần hai.
- **KHÔNG LƯU ĐƯỢC (đỏ):** máy không ghi được lượt quét (thường hết bộ nhớ). **Không cho vào**; quét lại, vẫn lỗi thì đổi máy dự phòng.

**Nhập mã tay** (QR hỏng, màn hình khách vỡ): chọn nhập mã, gõ 10 ký tự trên vé hoặc e-mail (không phân biệt hoa thường; O=0, I/L=1; bỏ `-` và khoảng trắng). Máy hiện thẻ vé (hạng, ghế); chỉ khi bấm **"Cho vào" lần hai** mới ghi. Nếu hiện "Dữ liệu chưa đồng bộ" thì máy chưa có dữ liệu mới nhất: xác minh thêm trước khi cho vào. Lượt này ghi `method=MANUAL_CODE`.

**Máy mất, hỏng hoặc nghi bị lộ:** admin → tab Soát vé → bảng thiết bị → **Thu hồi** (xác nhận). Máy nhận `DEVICE_REVOKED` ở lần gọi kế tiếp (gửi scan, đồng bộ hay heartbeat 30 s). Khi đó máy **gửi hết** các lượt quét chưa gửi (lô ≤ 200) trước: server **giữ** cả body ở `checkin_scan_rejected` (reason `DEVICE_REVOKED`) để xét tay, rồi trả 401. Gửi xong hết thì máy mới xoá dữ liệu và về màn enroll. Không gửi được (mất mạng, server lỗi) thì máy **không xoá gì**, dừng quét và hiện màn chặn "Thiết bị đã bị thu hồi — còn N lượt quét chưa gửi", tự thử lại mỗi 10 s (hoặc bấm "Gửi lại ngay"; mở lại trang cũng thử lại): đưa máy tới chỗ có mạng, **không xoá dữ liệu trình duyệt**. Máy đang offline vẫn quét tới khi có mạng hoặc hết hạn (giờ bắt đầu của suất + 18 h, tối thiểu 24 h từ lúc enroll; giờ bắt đầu theo lịch hiện tại của suất, kể cả khi suất đã dời). Đưa máy dự phòng vào thay (enroll thiết bị mới cùng cổng nếu chưa có). Máy mất hẳn thì scan chưa gửi mất theo máy. Lượt quét bị giữ ở `checkin_scan_rejected` **không** tính vào số đã vào và vé vẫn `VALID` ở các máy khác cho tới khi xét tay.

**Theo dõi:** tab Soát vé đọc lại mỗi 5 s (dòng "Cập nhật lúc …"; "Không tải được số liệu …, đang thử lại" nghĩa là số đang cũ). Xem số đã vào theo cổng, 15 phút gần nhất, thiết bị (pin, số scan chờ), và bất thường.

**Server hoặc mạng chết:** máy vẫn quét. Đừng thu hồi hay enroll lại lúc này (thu hồi chặn máy cho tới khi gửi hết scan; enroll lại cần mạng). Khi mạng về, scan tự gửi (≤ 200 mỗi lô, theo thứ tự).

**Suất bị dời giờ:** "Vé của tôi" và hạn của thiết bị theo giờ mới khi ticketing đã nhận snapshot của catalog (group `ticketing.show-schedule`, thường vài giây; lag > 0 lâu thì xem [projection-rebuild.md](projection-rebuild.md)). Thiết bị enroll trước khi dời giữ hạn cũ: nếu hạn cũ rơi trước giờ diễn mới, thu hồi (khi số chờ gửi = 0) và enroll lại.

## Sau sự kiện
1. Đợi mọi máy có số chờ gửi = 0 (mở lại máy nếu cần). Chưa thu hồi máy trước đó.
2. Admin → **Xuất CSV**: `scans.csv` (mọi lượt quét, giờ +07:00) và `attendees.csv` (vé, trạng thái). Cột `buyer_email` của `attendees.csv` **trống với đơn đã thanh toán quá 30 ngày** (ticketing xoá e-mail khỏi snapshot đơn sau 30 ngày kể từ lần đổi trạng thái cuối) — với vé bán sớm, phần lớn cột này trống vào ngày diễn; cần e-mail thì tra theo mã đơn ở admin đơn hàng. Mở bằng Excel được (BOM UTF-8). Lưu theo quy định dữ liệu cá nhân.
3. Rà **bất thường**: DUPLICATE (hai máy offline cho vào cùng vé; bên thắng là scan sớm nhất), VOID (máy cho vào vé đã huỷ), UNKNOWN_TICKET, WRONG_SHOW, STALE_VERSION. Đối chiếu với quầy hỗ trợ.
4. Thu hồi mọi máy của suất (hoặc để hết hạn). Xoá PWA và dữ liệu trên máy mượn.
5. Suất bị huỷ khi đã có người vào: vé `CHECKED_IN` bị void (lý do `SHOW_CANCELLED`, log P1). Hoàn tiền **một vé đã vào cổng**: vé giữ `CHECKED_IN`, log P1 "refund of a checked-in ticket": cần người xử lý tay.

## Sự cố thường gặp
| Hiện tượng | Nguyên nhân hay gặp | Cách xử lý |
|---|---|---|
| Enroll báo mã không hợp lệ | mã quá 15 phút / đã dùng / gõ nhầm | tạo mã mới |
| 429 khi enroll | quá 10 lần/phút/IP | đợi 60 s |
| Máy đỏ "chưa đồng bộ" mãi | mất mạng, hoặc đồng hồ máy lệch > 5 phút (chữ ký bị từ chối `DEVICE_SIGNATURE_INVALID`) | bật giờ tự động, mở lại trang |
| "Không có trong danh sách" hàng loạt | máy bootstrap sai suất hoặc dữ liệu cũ | kiểm suất / cổng của thiết bị ở admin. Trong giờ diễn: **đưa máy dự phòng vào trước**; chỉ thu hồi máy này khi số "chờ gửi" của nó = 0 và đang online (thu hồi khi còn scan chưa gửi thì các scan đó chỉ vào hàng chờ xét tay, vé vẫn `VALID` ở cổng khác); rồi enroll lại bằng mã mới |
| Màn "Thiết bị đã bị thu hồi — còn N lượt quét chưa gửi" | máy bị thu hồi / hết hạn khi còn scan chưa gửi, và chưa gửi được | để máy mở, đưa tới chỗ có mạng; máy tự gửi rồi tự về màn enroll. Không xoá dữ liệu trình duyệt |
| Máy tự về màn enroll | thiết bị bị thu hồi hoặc hết hạn | enroll lại bằng mã mới |
