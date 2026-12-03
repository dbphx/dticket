# Audit UI/UX các web app dticket — 2026-12-03

Nhánh `feat/ui-ux` (rebase lên `feat/scalable-deploy` @ feaf8f6), commit GO-API-125. Chỉ sửa frontend (apps/web,
apps/waiting-page, apps/admin, apps/checkin); không đụng Go, nginx, compose.

## Cách xem

- Chạy Vite dev server của từng app từ worktree (web :5180 kèm waiting page dưới `/waiting`, admin :5182, check-in
  :5183), proxy API sang stack đang chạy :8080 / :8081. Không rebuild, không dừng stack của người dùng; không dùng
  :18080/:18081.
- Ảnh "trước" chụp từ stack :8080/:8081 (bản build nhánh kia), ảnh "sau" từ dev server của worktree; cùng một kịch bản
  Playwright (chromium có sẵn), desktop 1440×900 và mobile 390×844, sáng/tối.
- Các trạng thái lỗi (429, 503, 409, hàng chờ, đơn đã thanh toán, …) được dựng bằng `page.route` giả lập câu trả lời API,
  nên **không tạo dữ liệu nào** trong hệ thống (không có sự kiện `[TEST-UI]`, không đơn, không lượt hàng chờ thật).
  Buyer dùng token dev `POST :4020/dev/token` cho customer `00000000-0000-4000-8000-0000000a0101`.
- Ảnh: `docs/superpowers/reports/ui-ux-screens/before/*.png` và `.../after/*.png` (cùng tên file), tổng ≈ 1,6 MB.

Mức độ: **P0** chặn người mua · **P1** gây khó hiểu · **P2** trau chuốt.

---

## 1. apps/web — trang mua vé

| # | Mức | Phát hiện | Người mua thấy gì | Sửa | Trạng thái | Ảnh |
|---|---|---|---|---|---|---|
| W1 | **P0** | Thanh điều hướng khi đã đăng nhập tràn ngang trên điện thoại (trang rộng 496 px ở màn 390 px) | Nút "Đăng xuất", "Tài khoản" bị đẩy ra ngoài màn hình; cả trang bị co nhỏ/kéo ngang; chữ nav vỡ thành 3 dòng ("VÉ / CỦA / TÔI") | Nav xuống dòng trên màn ≤ 40rem, mỗi link cao ≥ 44 px, ẩn chip tên (đã có link "Tài khoản") | ✅ Đã sửa | before/web-events-in-m, before/web-checkout-m → after/web-events-in-m, after/web-checkout-m |
| W2 | **P1** | 409 `ADMISSION_USED` ("một lượt vào → một đơn", backend orders/create.go, payments/apply.go) | Bản build cũ: "Đã có lỗi xảy ra. Mã tham chiếu: …" và không có nút quay lại hàng chờ | Checkout dùng câu của nhánh chính (checkout-codes.ts): "Lượt vào này đã có một đơn hàng. Xem đơn trong mục Vé của tôi; muốn mua thêm, hãy vào lại hàng chờ." + nút "Vào hàng chờ". Bảng lỗi chung (i18n.ts) dùng đúng câu đó cho các trang khác. Test trang checkout kiểm tra câu + nút | ✅ | before/web-checkout-409-m → after/web-checkout-409-m |
| W3 | **P1** | 429 từ edge/nginx (không có JSON) hiện mã thô | "Đã có lỗi xảy ra. Mã tham chiếu: HTTP_429." | `HTTP_429` → như RATE_LIMITED, đếm ngược theo Retry-After; `HTTP_503` → quá tải; 5xx lạ → "Hệ thống đang gặp sự cố tạm thời… (mã tham chiếu X)" | ✅ | before/web-checkout-edge429-m → after/web-checkout-edge429-m |
| W4 | **P1** | 503 SERVICE_UNAVAILABLE bỏ qua Retry-After | "Hệ thống đang bận. Vui lòng thử lại sau ít phút." dù server nói 20 giây; nút "Đặt vé" đã bị khoá 20 s nhưng chữ không nói | "Hệ thống đang quá tải. Thử lại sau 20 giây." đếm ngược từng giây (không đọc lại mỗi giây cho screen reader), hết giờ → "Bạn có thể thử lại." và nút mở lại | ✅ | before/web-checkout-503-m → after/web-checkout-503-m, after/web-checkout-429-m |
| W5 | P1 | Lỗi tải danh sách sự kiện / danh sách rỗng chỉ là một dòng chữ | Một dòng đỏ trơ trọi | Linh vật + câu chữ thân thiện, 503 có số giây | ✅ | before/web-events-503-m, before/web-events-empty-m → after/… |
| W6 | P1 | Trang kết quả thanh toán: lỗi 404 vẫn giữ "Đang kiểm tra kết quả thanh toán…" | Vừa "đang kiểm tra" vừa "không tìm thấy đơn" | Bỏ dòng "đang kiểm tra" khi đã dừng; tiêu đề trạng thái không lặp hai lần (dòng status chuyển sang sr-only, vẫn được đọc) | ✅ | before/web-result-404-m, before/web-result-paid-m → after/… |
| W7 | P1 | Checkout trên điện thoại: với sơ đồ ghế dài, "Tổng cộng" và "Đặt vé" ở tận cuối | Phải cuộn hết sơ đồ mới thấy tổng tiền và nút | Thanh "Tổng cộng + Đặt vé" dính đáy màn hình (< 64rem) | ✅ | after/web-checkout-m |
| W8 | P2 | Thông báo lỗi chung "Đã có lỗi xảy ra. Mã tham chiếu: X." | Mã kỹ thuật không kèm hướng dẫn | "Đã có lỗi xảy ra. Vui lòng thử lại; nếu vẫn lỗi, hãy liên hệ hỗ trợ kèm mã tham chiếu X." | ✅ | — |
| W9 | P2 | Danh sách sự kiện ở môi trường dev đầy sự kiện e2e/test ("E2E e2e-checkout-…") | Khó tìm sự kiện thật | Dữ liệu, không phải UI; dọn dữ liệu test hoặc ẩn khỏi public list ở môi trường demo | ⏳ Để sau (dữ liệu) | before/web-events-d |
| W10 | P2 | Tiêu đề trang sự kiện / checkout dùng emoji 📅 📍 cho thông tin | Ổn, nhưng screen reader đọc "lịch", "ghim" | Có thể đổi sang icon SVG `aria-hidden` | ⏳ Để sau | — |
| W11 | P2 | "Vé của tôi" trống chỉ một dòng chữ | — | Thêm linh vật "ngủ" | ✅ | before/web-tickets-empty-m → after/… |
| W12 | P2 | Trang sự kiện không tồn tại | — | Linh vật "bối rối" + link "Xem các sự kiện khác" | ✅ | before/web-event-404-m → after/… |

Đã kiểm tra, ổn: giá VND đúng định dạng (`350.000 ₫`), đồng hồ giữ chỗ có nhãn và `role=timer` (không đọc mỗi giây),
nút đặt vé bị khoá trong lúc gửi và theo Retry-After, stepper 44 px, `prefers-reduced-motion` tắt mọi animation, focus
ring rõ, chế độ tối có đủ token.

## 2. apps/waiting-page — phòng chờ

| # | Mức | Phát hiện | Người mua thấy gì | Sửa | Trạng thái | Ảnh |
|---|---|---|---|---|---|---|
| Q1 | **P0** | "Vào hàng chờ" bị 503 SERVICE_UNAVAILABLE (phanh / quá tải) | "Có lỗi xảy ra. Vui lòng thử lại." → người mua bấm liên tục, dồn thêm tải đúng lúc hệ thống đang phanh | "Hệ thống đang quá tải. Thử lại sau 20 giây — bạn không mất chỗ trong hàng." đếm ngược; nút "Vào hàng chờ" khoá tới hết giờ | ✅ | before/wp-join-503-m → after/wp-join-503-m |
| Q2 | P1 | 429 không đọc Retry-After | "…thử lại sau ít phút." (mơ hồ) | Số giây thật từ Retry-After / `retryAfterMs`, đếm ngược, khoá nút | ✅ | before/wp-join-429-m → after/wp-join-429-m |
| Q3 | P1 | Redeem 503 có Retry-After bị thử lại theo backoff 3 s | (vô hình) gửi lại sớm hơn server yêu cầu | Chờ `max(backoff, Retry-After)`; 429 không có `retryAfterMs` thì dùng Retry-After | ✅ | — |
| Q4 | P2 | Trang chờ khá "khô" khi phải chờ lâu | Chỉ có số và thanh tiến độ | Linh vật Bé Tích: nhún nhẹ khi chờ, nhảy + confetti khi được gọi, ngủ khi tạm dừng, xin lỗi khi lỗi; `aria-hidden`, không ảnh hưởng live region | ✅ | after/wp-waiting-m, after/wp-called-m, after/wp-paused-m |
| Q5 | P2 | Mã lỗi `HTTP_5xx` không có JSON → "Có lỗi xảy ra" | — | 5xx lạ → câu "quá tải… bạn không mất chỗ trong hàng" | ✅ | — |

Đã kiểm tra, ổn: `aria-live` cho vị trí được giới hạn 30 s/lần, đổi trạng thái thì đọc ngay; hộp xác nhận "Rời hàng"
trong trang (không dùng `confirm`), Esc đóng, focus trả về nút; không có cuộn ngang.

## 3. apps/admin — backoffice

| # | Mức | Phát hiện | Nhân viên thấy gì | Sửa | Trạng thái | Ảnh |
|---|---|---|---|---|---|---|
| A1 | P1 | Không chống bấm đúp ở các thao tác ghi (tạo sự kiện, lưu, ngừng bán…) | Bấm hai lần → hai request | `attempt()` khoá nút đã bấm (`disabled` + `aria-busy`) tới khi API trả lời. Nút được lấy từ chính sự kiện click / submit (`busy.ts`), không từ `document.activeElement` (Safari không focus nút khi bấm) | ✅ | — |
| A2 | P1 | 429 / 503 hiện "Máy chủ đang gặp sự cố (lỗi 503)" hoặc "Lỗi 429: RATE_LIMITED" | Không biết chờ bao lâu | "Hệ thống đang quá tải, thử lại sau N giây." / "Thao tác quá nhanh, …" theo Retry-After | ✅ | — |
| A3 | P2 | Trên màn hẹp, sidebar và danh sách sự kiện tràn ngang (620 px ở 390 px) | Phải kéo ngang | Lưới `minmax(0,1fr)`, nav xuống dòng, tab cuộn ngang | ✅ | before/admin-events-m → after/admin-events-m |
| A4 | P2 | Trang đăng nhập nhân viên ghi "Đăng nhập thật (2FA) sẽ có ở spec 04" | Biệt ngữ nội bộ | Chỉ là màn dev-login; để nguyên tới khi có staff IdP | ⏳ | — |
| A5 | P2 | Logo chỉ là chữ | — | Dùng mark mới cạnh chữ | ✅ | after/admin-events-d |

## 4. apps/checkin — soát vé

| # | Mức | Phát hiện | Sửa | Trạng thái |
|---|---|---|---|---|
| C1 | P2 | Màn kết quả đã tốt: toàn màn hình xanh/đỏ/cam, chữ 36–72 px, 1 bíp OK / 2 bíp lỗi, rung khác nhau cho "đã soát" — không cần đổi | — | ✅ giữ nguyên |
| C2 | P2 | Ghép máy lỗi lạ hiện `Không ghép được máy (CODE)` | Chấp nhận được cho nhân viên (cần mã để báo kỹ thuật) | ⏳ giữ |
| C3 | P2 | Biểu tượng PWA chỉ có SVG (iOS không dùng SVG cho màn hình chính) | Thêm `apple-touch-icon.png`, `icon-192.png`, `icon-512.png` (maskable), đưa vào manifest và danh sách precache của service worker | ✅ |
| C4 | P2 | Nút "Đèn"/hành động 48 px, ok; chưa có âm thanh khác cho "vé đã huỷ" vs "sai suất" | Có thể phân biệt bằng âm | ⏳ để sau |

Không chụp được màn quét thật (cần ghép máy với mã ghép từ backoffice, tức là tạo thiết bị trong dữ liệu thật); chỉ chụp
màn ghép máy (after/checkin-enroll-m).

---

## Thêm mới: logo, linh vật, animation, hot / sắp diễn ra

### Logo
- Mark: ô vuông bo góc xanh `#0f6b55`, trong là một cuống vé màu giấy có khía hai bên, đường xé nét đứt và "mặt cười"
  nhỏ — cùng hình với linh vật, đọc được ở 24–32 px. Wordmark giữ "D**Ticket**" bằng font hệ thống trong HTML (không tải
  font), file `logo.svg` có wordmark bằng `<text>` và tự đổi màu chữ theo `prefers-color-scheme`.
- File: `apps/web/public/_web/brand/{mark.svg, logo.svg, favicon-32.png, apple-touch-icon.png, icon-192.png,
  icon-512.png, icon-512-maskable.png}`; waiting page `apps/waiting-page/public/brand/*` (phục vụ ở `/brand/`);
  admin `apps/admin/public/mark.svg`; check-in `apps/checkin/public/{icon.svg (nền tối), icon-192.png, icon-512.png,
  apple-touch-icon.png}`. Header của 7 trang web và phòng chờ nhúng mark SVG inline (không thêm request, chạy được cả
  offline trên `/tickets`).
- Thiết kế mới hoàn toàn, phẳng, không mô phỏng thương hiệu nào.

### Linh vật "Bé Tích"
- Một cuống vé có tay chân, khía vé hai bên, đường xé xanh, má hồng cam. 5 dáng: `wait` (chờ), `party` (được gọi /
  thanh toán xong), `sleepy` (tạm dừng / hết vé / trống), `sorry` (quá tải, lỗi), `confused` (không tìm thấy, lỗi lạ).
  Ảnh: after/mascot-poses.png (sáng và tối, kèm bản 32 px).
- Code: `apps/web/src/mascot.ts` (bản sao giữ đồng bộ ở `apps/waiting-page/src/mascot.ts`), SVG inline < 3 KB mỗi dáng,
  màu theo token của trang, luôn `aria-hidden`.
- Dùng ở: danh sách sự kiện (trống / lỗi), trang sự kiện không tồn tại, "Vé của tôi" trống, kết quả thanh toán (party /
  sorry / sleepy / confused), phòng chờ (mọi trạng thái).

### Animation phòng chờ
- Chọn SVG + CSS keyframes, không dùng GIF: nét sắc ở mọi kích thước, đổi màu theo sáng/tối, < 5 KB cả CSS lẫn SVG (GIF
  cùng nội dung sẽ 50–200 KB, mờ trên màn retina và không theo theme).
- Chờ: nhún 2,4 s + chớp mắt; được gọi: nhảy, vẫy tay, confetti rơi; tạm dừng: thở chậm + "z z"; quá tải: giọt mồ hôi.
- `prefers-reduced-motion: reduce` → tư thế tĩnh (quy tắc chung của trang tắt mọi animation). Linh vật là
  `aria-hidden`, nằm ngoài live region; `#live` vẫn đọc vị trí / trạng thái như cũ; không chặn poll, redeem hay nút.

### "Sự kiện hot" và "Sắp diễn ra" (trang /events)
- API hiện có: `GET /v1/events` (slug, title, status PUBLISHED/ON_SALE/SOLD_OUT, saleOpensAt, firstShowAt, minPrice,
  cover) — **không có** số vé còn, tốc độ bán, lượt xem. `GET /wr/v1/status` có `events[]` với `AVAILABLE | LOW |
  SOLD_OUT` nhưng chỉ khi hàng chờ chung đang bật.
- Trang đọc `GET /v1/events` một lần (bỏ filter `status=on_sale`; danh sách đầy đủ bên dưới vẫn chỉ ON_SALE, đúng thứ tự
  API) và `GET /wr/v1/status` (lỗi thì bỏ qua).
- **Sắp diễn ra**: PUBLISHED/ON_SALE/SOLD_OUT có suất đầu trong 30 ngày tới, gần nhất trước, tối đa 8; bỏ các sự kiện
  đã nằm trong rail Hot. Badge "Sắp mở bán" / "Hết vé".
- **Hot**: chỉ ON_SALE, suất đầu chưa qua. Điểm = +3 nếu hàng chờ báo LOW ("Sắp hết vé"), +2 nếu mở bán trong 7 ngày
  ("Mới mở bán"), +1 nếu suất đầu trong 14 ngày. Điểm 0 không hiện; hoà điểm → suất gần hơn, rồi theo tên; tối đa 8.
  Logic thuần ở `apps/web/src/event-picks.ts`, test `apps/web/test/event-picks.test.ts`.
- Giao diện: carousel ngang có scroll-snap (mobile 78 % chiều rộng, desktop 4 cột), thẻ là link có tiêu đề, ảnh `alt=""`
  (tiêu đề nằm trong link), vùng cuộn `tabindex=0` để cuộn bằng bàn phím, có `aria-labelledby`.
- Ảnh: after/web-events-d, after/web-events-d-dark, after/web-events-m.

---

## Đọc header Retry-After (cả 3 client: web, phòng chờ, admin)

`parseRetryAfter()` nhận cả số giây ("12") lẫn ngày HTTP ("Thu, 03 Dec 2026 15:00:30 GMT"). Giá trị sai, âm, bằng 0
hoặc đã qua → coi như không có. Giá trị lớn hơn 300 giây bị cắt về 300, để một header lạ không thể khoá nút hay dừng
việc hỏi trạng thái quá 5 phút. Phòng chờ cũng cắt `retryAfterMs` / `retryAfter` trong body về 300 giây.

## Việc cần backend (không sửa trong nhánh này)

1. **Retry-After cho mọi 429/503**, kể cả trang lỗi của nginx (`limit_req` hiện trả HTML không có Retry-After → frontend
   rơi về "thử lại sau 1 phút"/"ít phút"). Nên trả JSON `{error:{code:'RATE_LIMITED'}}` + `Retry-After`.
2. **Dữ liệu cho "hot"**: thêm vào `GET /v1/events` mỗi sự kiện `availability` (`AVAILABLE|LOW|SOLD_OUT`, hoặc tỉ lệ vé
   còn) và một chỉ số bán gần đây (số vé bán trong 1–6 giờ qua) hoặc lượt xem; khi đó thay điểm trong
   `event-picks.ts`. Hiện "Sắp hết vé" chỉ có khi hàng chờ chung đang bật.
3. **Trạng thái hàng chờ theo sự kiện trong list** (`waitingRoom: 'ACTIVE'|'SCHEDULED'|…`) để gắn badge "Đang xếp hàng"
   mà không phải gọi `/wr/v1/status?event=` cho từng thẻ.
4. Turnstile thật ở join/redeem (phòng chờ vẫn gửi token mock `pass`, TODO spec 06 §8.1) — cần site key + widget.

## Kiểm thử

- `pnpm -F <app> typecheck`: web, waiting-page, admin, checkin — đạt.
- Vitest: web 32 file / 275 test, waiting-page 12 / 125, admin 17 / 96, checkin 8 / 66 — đạt. (Khi chạy cả 4 app song
  song, `account-page.test.ts` có lần hết thời gian chờ; chạy lần lượt thì đạt — test chậm, không liên quan thay đổi.)
- Test mới: `apps/web/test/event-picks.test.ts`; `retry-after.test.ts` ở web, phòng chờ, admin (số giây, ngày HTTP,
  giá trị sai, âm, quá lớn); `apps/admin/test/busy.test.ts` (nút bấm được khoá dù focus ở chỗ khác, submit bằng Enter,
  nút mở lại khi lỗi); ca mới trong `i18n.test.ts` (503 + Retry-After, HTTP_429/503, 409 ADMISSION_USED),
  `retry-countdown.test.ts` (đếm ngược 503/edge 429), `checkout-page.test.ts` (409 ADMISSION_USED → câu + nút "Vào hàng chờ");
  `apps/waiting-page/test/errors.test.ts` (mã, thời gian chờ, câu chữ, Retry-After từ client, tư thế linh vật);
  `apps/admin/test/format.test.ts` (429/503).
- `vite build` cả 4 app — đạt (service worker check-in liệt kê các icon mới).
- Playwright e2e (apps/web/e2e, apps/waiting-page/e2e, apps/admin/e2e): **không chạy**. Chúng chạy trên stack đầy đủ
  phục vụ `dist` do nginx mount (cần `pnpm pages:build` + stack nhận bản build mới), FLUSHALL Redis và kết thúc mọi phiên
  hàng chờ — tức là phải rebuild/động vào stack người dùng đang dùng. Cần chạy lại khi build nhánh này vào stack riêng.
  Lưu ý cho e2e: nhãn "Hệ thống đang bận…" của SERVICE_UNAVAILABLE đổi thành "Hệ thống đang quá tải…"; tiêu đề trang
  /events có thêm hai section phía trên danh sách (danh sách `#list` giữ nguyên id và thẻ).
