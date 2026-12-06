# 04 — Ứng dụng frontend (web, admin), identity, reporting

> Ngày: 2026-11-15 · Trạng thái: đã triển khai một phần; xem [`docs/system/`](../../../system/README.md)
>
> **Đã thay thế phần kỹ thuật (ghi 2026-12-06, GO-API-141).** §2 (Next.js App Router, ISR, `next-intl` với tiền tố `/en`, `next/font` Be Vietnam Pro, CloudFront) và §5.1: các app (`apps/web`, `apps/waiting-page`, `apps/admin`, `apps/checkin`) là trang tĩnh Vite nhiều trang, build vào image nginx `web` (`apps/web/Dockerfile`, `infra/compose/nginx.conf`); font Nunito đóng gói (`@fontsource-variable/nunito`); ảnh qua CDN media. Backoffice dùng route hash (`#/events`, `#/venues`, `#/risk`, `#/sales` đối soát bán vé GO-API-129, `#/emails`, `#/trace` truy vết GO-API-131), top bar thay sidebar và chuyển VI / EN lưu ở `localStorage` (`apps/admin/src/topbar.ts`, `i18n.ts`, GO-API-137); sitemap §5.2 là thiết kế cũ. Luồng nghiệp vụ và hợp đồng API vẫn tham chiếu được, code thắng khi lệch.
> Tài liệu nền: `../2026-11-15-dticket-design.md` (gọi tắt **spec nền**). Spec nền thắng khi mâu thuẫn.
> Liên quan: `01-catalog-inventory.md` (sự kiện, sơ đồ ghế, giữ chỗ, phòng chờ), `02-orders-payments.md` (đơn, thanh toán, mã giảm giá, hoàn tiền), `03-tickets-checkin.md` (vé QR, PDF, PWA soát vé), `05-platform-nfr.md` (hạ tầng, bảo mật, audit).

## 0. Phạm vi và ranh giới

| Thành phần | Sở hữu trong file này | Không sở hữu (tham chiếu) |
|---|---|---|
| `apps/web` | Sitemap, màn hình, rendering, cache, SEO, i18n, analytics, trạng thái client | Logic giữ chỗ (01), tạo đơn/thanh toán (02), nội dung QR/PDF (03) |
| `apps/admin` | Sitemap, màn hình backoffice, trình soạn sơ đồ ghế (UI) | Quy tắc nghiệp vụ khi sửa sơ đồ/giá (01), hoàn tiền (02), API thiết bị soát vé (03) |
| module `identity` | Đăng nhập người mua & nhân viên, phiên, RBAC, đồng ý dữ liệu, yêu cầu xoá dữ liệu | Ghi audit log dùng chung (05) |
| module `reporting` | Read-model, chỉ số, API báo cáo, xuất CSV | Nguồn dữ liệu đơn/vé (02, 03) |
| `apps/checkin` | — | Toàn bộ UI và logic thuộc 03 |

Tên endpoint của module khác ghi trong file này là **tên dự kiến**; tên chính xác theo spec phân hệ tương ứng.

---

## 1. Web người mua (`apps/web`)

### 1.1 Sitemap và URL

Tiếng Việt không có tiền tố, tiếng Anh có tiền tố `/en` (next-intl `localePrefix: 'as-needed'`).

```
/                                   Trang chủ
/search?q=&category=&city=&from=&to=&price=   Kết quả tìm kiếm / lọc
/c/{categorySlug}                   Danh mục (alias có SEO của /search?category=)
/e/{eventSlug}                      Chi tiết sự kiện (chọn suất, chọn loại vé GA)
/e/{eventSlug}/s/{showId}/seats     Chọn ghế (sự kiện có sơ đồ)
/waiting?return=…&event=…           Phòng chờ ảo, hàng riêng của sự kiện (P2, 06)
/login?next=                        Đăng nhập: tên đăng nhập + mật khẩu, hoặc OTP SĐT / Google
/signup?next=                       Đăng ký: SĐT → OTP → thông tin tài khoản (2026-11-29)
/checkout/{orderId}                 Thanh toán (đơn PENDING_PAYMENT)
/orders/{orderId}/result            Kết quả thanh toán (cổng redirect về đây)
/my-tickets                         Vé của tôi
/my-tickets/{ticketId}              Chi tiết vé, QR toàn màn hình
/account                            Hồ sơ, mật khẩu (`#password`); `?setup=1` thiết lập một lần; `?reset=1` đặt lại mật khẩu
/account/sessions                   Thiết bị đang đăng nhập
/account/privacy                    Đồng ý dữ liệu, yêu cầu xoá dữ liệu
/policy/{terms|privacy|refund}      Trang tĩnh
/help                               Câu hỏi thường gặp, liên hệ
/sitemap.xml  /robots.txt  /api/revalidate (nội bộ)
```

### 1.2 Luồng mua chính

```
/e/{slug} ──chọn suất──┬─ GA: chọn số lượng ─────────────┐
                       └─ có ghế: /seats → chọn ghế ─────┤
       (nếu phòng chờ đang bật & chưa có admission token: /waiting?return=… trước)
                                                          ▼
                     chưa đăng nhập? → /login?next=…  (giữ lựa chọn trong sessionStorage)
                                                          ▼
                POST giữ chỗ + tạo đơn (01/02) ──► /checkout/{orderId}  (đếm ngược)
                                                          ▼
                POST thanh toán (02) → redirect VNPay/MoMo → /orders/{id}/result (polling)
                                                          ▼
                                     PAID/FULFILLED → /my-tickets
```

**Quyết định:** người mua **phải đăng nhập trước khi giữ chỗ** (không có guest checkout) — cần định danh để áp giới hạn vé theo tài khoản (giả định §9.3) và có số điện thoại chống gian lận (D11). Đăng nhập OTP được thiết kế để mất < 30 giây.

### 1.3 Màn hình

#### Trang chủ `/`
- Banner sự kiện nổi bật (carousel tối đa 5, ảnh đầu tiên là LCP element, `priority`), dải danh mục (Âm nhạc, Sân khấu, Thể thao, Hội thảo, Khác — danh mục do 01 quản lý), "Sắp diễn ra", "Đang mở bán", "Sắp mở bán" (hiện ngày mở bán).
- Thẻ sự kiện: ảnh 16:9, tên, ngày suất gần nhất, địa điểm/thành phố, "Từ 350.000 ₫", nhãn `Sắp mở bán` / `Hết vé` / `Sắp hết`.
- Ô tìm kiếm luôn hiện ở header.

#### Tìm kiếm `/search`, danh mục `/c/{slug}`
- Bộ lọc: danh mục, thành phố, khoảng ngày (Hôm nay / Cuối tuần này / Tháng này / tuỳ chọn), khoảng giá, trạng thái bán. Mobile: nút "Lọc" mở bottom sheet; desktop: cột trái.
- Sắp xếp: ngày gần nhất (mặc định), mới đăng, giá tăng dần.
- Trạng thái lọc nằm trong query string (chia sẻ được, back/forward đúng). Phân trang cursor, "Xem thêm" (không infinite scroll để footer truy cập được).
- Rỗng: gợi ý bỏ bớt bộ lọc + danh sách "Sắp diễn ra".
- Tìm kiếm dùng endpoint public của 01 (`GET /v1/public/events?q=…`); P1 dùng Postgres full-text + `unaccent` (gõ "hoa nhac" ra "hoà nhạc") — chi tiết ở 01.

#### Chi tiết sự kiện `/e/{slug}`
- Ảnh bìa, tên, danh mục, ngày giờ (luôn theo `Asia/Ho_Chi_Minh`, ghi rõ "GMT+7" khi trình duyệt khác múi giờ), địa điểm + bản đồ (ảnh bản đồ tĩnh, bấm mở Google Maps — không nhúng iframe để giữ LCP), mô tả (rich text đã sanitize từ 01), ban tổ chức, quy định (độ tuổi, hoàn vé), FAQ.
- Danh sách suất diễn: mỗi suất một hàng có trạng thái bán. Chọn suất → hiện bảng loại vé: tên, giá, mô tả ngắn, trạng thái còn vé (`Còn vé` / `Sắp hết` khi < 10% / `Hết vé` / `Mở bán lúc 10:00 20/12`), bộ chọn số lượng (GA) giới hạn bởi `min(perOrderLimit, remaining)`.
- Suất có sơ đồ ghế: nút "Chọn ghế" thay cho bộ chọn số lượng; hiển thị ảnh tổng quan sơ đồ có màu theo hạng giá.
- Thanh CTA dính đáy (mobile) hiện tổng tiền và nút "Mua vé" / "Chọn ghế".
- Phần tĩnh (thông tin sự kiện) render từ ISR; **phần tình trạng vé nạp phía client** (xem §2) để không phải revalidate trang mỗi lần bán.

```
┌─────────────────────────────────────┐  mobile 390px
│ ☰  dticket            🔍   Đăng nhập │
├─────────────────────────────────────┤
│ [        ảnh bìa 16:9            ]  │
│ ÂM NHẠC                              │
│ Đêm nhạc Mùa Đông 2026               │
│ 📅 T7, 20/12/2026 · 19:30            │
│ 📍 Nhà hát Hoà Bình, Q.10, TP.HCM  › │
├─────────────────────────────────────┤
│ Chọn suất                            │
│ (●) T7 20/12 19:30      Còn vé       │
│ ( ) CN 21/12 19:30      Sắp hết      │
├─────────────────────────────────────┤
│ Loại vé            [sơ đồ thu nhỏ]   │
│ ■ VVIP   2.500.000 ₫   Sắp hết       │
│ ■ VIP    1.500.000 ₫   Còn vé        │
│ ■ Thường   800.000 ₫   Hết vé        │
├─────────────────────────────────────┤
│ Giới thiệu ▾ · Địa điểm ▾ · Quy định ▾│
├─────────────────────────────────────┤
│ Từ 800.000 ₫         [  Chọn ghế  ]  │ ← dính đáy
└─────────────────────────────────────┘
```

#### Chọn ghế `/e/{slug}/s/{showId}/seats` (CSR)
Dữ liệu: layout tĩnh (`GET /v1/public/shows/{id}/seatmap`, có `version`, cache dài) + trạng thái ghế (`GET /v1/public/shows/{id}/seat-status`, dạng gọn, CDN cache 3 giây, client poll 5 giây khi tab hiển thị). Hợp đồng chính xác ở 01.

UX:
- **Render:** SVG (theo gợi ý spec nền §10) + `react-zoom-pan-pinch`. Sơ đồ > 3.000 ghế: mức zoom tổng quan chỉ vẽ **khối khu (section)** tô màu theo hạng giá và số ghế còn; chạm vào khu → zoom vào khu đó và mới vẽ từng ghế (giảm số node DOM).
- **Cử chỉ mobile:** pinch để zoom, kéo một ngón để pan, double-tap phóng to 2×, nút `+ / − / ⤢` (về toàn cảnh) cho người không dùng cử chỉ. Bản đồ thu nhỏ (minimap) góc trên khi đã zoom.
- **Vùng chạm:** nếu kích thước ghế trên màn hình < 16px, chạm lần đầu zoom vào vùng đó thay vì chọn ghế (tránh chọn nhầm). Ở mức zoom chọn được, ghế ≥ 24×24 CSS px.
- **Chú giải (legend):** màu từng hạng giá kèm giá; trạng thái `Đang chọn`, `Đã bán/đang giữ` (xám), `Không bán` (gạch chéo), `Xe lăn` (biểu tượng). Không chỉ dựa vào màu: ghế đang chọn có dấu ✓, ghế không khả dụng có hoa văn.
- **Giới hạn:** tối đa `min(perOrderLimit, 10)` ghế (giả định §9.3); chọn quá → toast "Bạn chỉ có thể chọn tối đa 10 ghế mỗi đơn". Cảnh báo nhẹ (không chặn) khi để lại 1 ghế lẻ giữa hai ghế đã chọn/đã bán, nếu 01 không cấm.
- **Chọn tự động ("Chọn ghế tốt nhất"):** chọn hạng + số lượng → gọi giữ chỗ chế độ best-available của 01; server chọn ghế liền nhau tốt nhất và giữ luôn; client hiện ghế được giữ, cho phép "Chọn lại" (huỷ hold, quay về sơ đồ).
- **Bottom sheet tóm tắt:** chip ghế đã chọn (`VIP · B12`, bấm ✕ để bỏ), tổng tiền, nút "Tiếp tục". Khi bấm, nếu một số ghế vừa bị người khác lấy (`SEAT_UNAVAILABLE` với `details.seatIds`) → bỏ chọn các ghế đó, đánh dấu đỏ nhấp nháy, giữ các ghế còn lại.
- **Danh sách thay thế:** nút "Chọn theo danh sách" mở form Khu → Hàng → Ghế (select có thể dùng bàn phím/screen reader). Đây là đường truy cập chính cho a11y (§3.5).

```
┌─────────────────────────────────────┐
│ ‹  Mùa Đông 2026 · T7 20/12 19:30    │
│ ■VVIP 2,5tr ■VIP 1,5tr ■Thường 800k  │ ← legend cuộn ngang
│ □ trống ▣ đã bán ✓ đang chọn ♿       │
├─────────────────────────────────────┤
│           ┌──── SÂN KHẤU ────┐  ┌──┐ │
│                                 │▫▪│ │ ← minimap
│   A  ■ ■ ■ ■ ✓ ✓ ■ ■ ■ ■        └──┘ │
│   B  ■ ■ ▣ ▣ ■ ■ ■ ■ ▣ ■             │
│   C  ■ ■ ■ ■ ■ ■ ■ ■ ■ ■             │
│   D  ■ ■ ■ ■ ▣ ▣ ▣ ■ ■ ■        [+]  │
│   E  ♿ ■ ■ ■ ■ ■ ■ ■ ■ ♿       [−]  │
│                                 [⤢]  │
├─────────────────────────────────────┤
│ [Chọn ghế tốt nhất] [Theo danh sách] │
├─────────────────────────────────────┤ ← bottom sheet
│ 2 ghế: [VIP·A5 ✕] [VIP·A6 ✕]         │
│ Tổng: 3.000.000 ₫     [ Tiếp tục ]   │
└─────────────────────────────────────┘
```

#### Phòng chờ `/waiting` (P2) — **luồng và API theo `06-waiting-room.md` §7; đoạn dưới đây cũ, khi mâu thuẫn thì `06` thắng**
- Trang **tĩnh hoàn toàn** (HTML + JS nhỏ; thực tế phục vụ từ nginx `web`, không phải CloudFront/S3), không phụ thuộc Next.js server — chịu được 50.000 người tải lại.
- Hiện: tên sự kiện, vị trí trong hàng ("Có 12.345 người trước bạn"), thời gian chờ ước tính, thanh tiến độ, thông báo từ ban tổ chức (do admin đặt), "Đừng tải lại trang — bạn sẽ không mất lượt".
- Client poll endpoint phòng chờ (01) theo khoảng `retryAfter` server trả về (mặc định 5–15 giây, có jitter). Khi được vào: lưu admission token theo hợp đồng 01 (sessionStorage + gửi kèm request giữ chỗ), chuyển về trang chọn vé/ghế, hiện đếm ngược "Lượt vào còn hiệu lực 10:00".
- Trước giờ mở bán: chế độ "phòng chờ trước" với đồng hồ đếm ngược đến giờ mở; ai vào trước giờ mở được xếp ngẫu nhiên lúc mở (theo 01).
- Turnstile được kiểm tra khi vào hàng (P2).
- **Công tắc theo sự kiện (2026-11-29, GO-API-75; `06` §3 thắng khi mâu thuẫn):**
  - Nút "Mua vé" của trang sự kiện luôn dẫn tới `/waiting?return=/checkout/{slug}&event={id}`. Trang chờ là nơi duy nhất quyết định: đọc `status?event={id}`; nếu phòng chờ của sự kiện đang tắt (OFF, `qid` = id sự kiện, không có `opensAt`) thì chuyển thẳng sang checkout, không cần đăng nhập, không có thông báo. Trang sự kiện không đọc status lần thứ hai.
  - Phòng chờ bật: xếp hàng, được cho vào, mua với admission `qid = id sự kiện` (admission của `main` hay hàng khác không dùng được; `admissionForEvent` chỉ nhận đúng `qid` này).
  - **Công tắc tắt khi đang xếp hàng:** trang chờ đã thấy hàng sống mà status chuyển OFF thì hiện "Phòng chờ đã tắt — bạn có thể mua ngay." (có bản EN), 1,5 giây sau chuyển sang checkout. Mở trang khi đã OFF thì chuyển thẳng. Đổi hàng (sang `qid` khác) thì xoá trạng thái "đã thấy hàng sống" của hàng cũ.

#### Đăng nhập `/login` và đăng ký `/signup` (cập nhật 2026-11-29)
- **`/login` có hai tab**, tab cuối được nhớ trong `localStorage` (`dt_login_tab`, có try/catch):
  - **"Tên đăng nhập"** (mặc định): tên đăng nhập + mật khẩu (nút hiện/ẩn), gọi `POST /v1/auth/password/login`. `INVALID_CREDENTIALS` hiện một câu chung "Tên đăng nhập hoặc mật khẩu không đúng." (không phân biệt tên lạ và sai mật khẩu). `RATE_LIMITED` hiện đếm ngược và khoá nút tới khi hết; `SERVICE_UNAVAILABLE` hiện "đang bận". "Quên mật khẩu?" chuyển sang tab SĐT, ghi `reset=1` vào URL.
  - **"Số điện thoại"**: luồng OTP như dưới đây (dev: vẫn hiện `devCode`).
- **`/signup`:** SĐT → mã OTP → form "Thông tin tài khoản" (tên đăng nhập, mật khẩu, họ tên, email, ngày sinh, giới tính: ba trường sau tuỳ chọn) → `PUT /v1/me/account` → `next`. Không còn bước hỏi họ tên trước OTP. SĐT đã có tài khoản hoàn tất thì báo "đã có tài khoản", coi như đã đăng nhập rồi chuyển tới `next`. Lỗi `USERNAME_TAKEN` và `VALIDATION_FAILED` hiện ngay cạnh ô; `ACCOUNT_ALREADY_SET` đi tiếp tới `next`.
- **Luật thiết lập:** đăng nhập bằng tên đăng nhập hoặc OTP luôn đi thẳng tới `next` (mặc định `/events`), không chuyển sang form, kể cả tài khoản `profileComplete=false`. Tài khoản chưa đủ chỉ thấy liên kết "Hoàn tất tài khoản" trên mọi trang → `/account?setup=1&next=<trang hiện tại>` (mở `/account` vẫn hiện form thiết lập; nút "Để sau" bỏ qua). Ngoại lệ: "Quên mật khẩu" (`reset=1` + đăng nhập SĐT) vào `/account?reset=1#password`. `/signup` không đổi (SĐT → mã → form một lần).
- **Quên mật khẩu:** đăng nhập OTP SĐT rồi vào `/account?reset=1&next=…#password`: ô mật khẩu cũ thành tuỳ chọn, ghi chú "không cần mật khẩu cũ trong 15 phút". Áp dụng sau mọi đăng nhập OTP (SĐT hoặc email; flows.md §14.4), và bỏ qua guard checkout vì khách chủ động yêu cầu (§4.3).
- Phần OTP (giữ nguyên): một ô nhập "Email hoặc số điện thoại" (tự nhận dạng; số VN chuẩn hoá về E.164 `+84…`), nút "Gửi mã", và "Tiếp tục với Google".
- Màn nhập mã: 6 ô số (`inputmode="numeric"`, `autocomplete="one-time-code"` để iOS/Android tự điền SMS), đếm ngược "Gửi lại sau 60s", liên kết "Đổi email/số điện thoại".
- Lần đầu đăng nhập: họ tên, tên đăng nhập và mật khẩu được hỏi ở form tài khoản (xem trên), số điện thoại nếu đăng nhập bằng email/Google (bắt buộc trước checkout, xác minh OTP SMS), checkbox đồng ý điều khoản + chính sách quyền riêng tư (bắt buộc), nhận tin khuyến mãi (tuỳ chọn, mặc định **không** tick).

#### Thanh toán `/checkout/{orderId}` (CSR, `noindex`)
- Đầu trang: **đồng hồ đếm ngược** giữ chỗ. Tính từ `expiresAt` của server trừ độ lệch đồng hồ (`serverNow` lấy từ header `Date` của response gần nhất). Còn 2 phút: thanh chuyển màu cam + thông báo `aria-live`. Hết giờ: modal "Hết thời gian giữ chỗ" → "Chọn lại vé" (spec nền §5.4: client chỉ hiển thị; server quyết định).
- Tóm tắt đơn: sự kiện, suất, từng vé/ghế, đơn giá, phí dịch vụ (nếu cấu hình, giả định §9.4), giảm giá, **tổng cộng** (số nguyên VND, D12).
- Thông tin người nhận vé: họ tên, email, số điện thoại — điền sẵn từ hồ sơ, sửa được cho đơn này.
- Mã giảm giá: ô nhập + "Áp dụng" → endpoint của 02; hiện lỗi inline theo §3.3; áp thành công hiện dòng giảm và nút gỡ.
- Phương thức thanh toán (danh sách do 02 trả về theo cấu hình): VNPay (ATM nội địa / thẻ quốc tế / VNPay-QR), Ví MoMo. ZaloPay ở P3.
- Checkbox "Tôi đồng ý với Điều khoản mua vé và Chính sách hoàn vé" (bắt buộc, không tick sẵn).
- Nút "Thanh toán 3.000.000 ₫" → `POST` thanh toán (02) với `Idempotency-Key` (UUID sinh 1 lần cho mỗi lần bấm, giữ khi retry mạng) → `window.location.assign(redirectUrl)`. Nút bị khoá trong lúc gửi.
- "Huỷ đơn" → xác nhận → gọi huỷ (02) để nhả chỗ sớm.
- **Bản Go (GO-API-60):** bước đơn có ô "Email nhận vé", điền sẵn từ `buyerEmail` của đơn, nếu trống thì từ email tài khoản; không ghi đè chữ người dùng đã gõ. Kiểm tra phía client giống server (ASCII in được, ≤ 254). Body thanh toán là `{method, buyerEmail}`.
- **Ngừng bán (GO-API-59):** khi sự kiện `SOLD_OUT`, nút mua trên trang sự kiện là "Hết vé" (khoá) và mọi loại vé có nhãn "Hết vé". Checkout báo "Sự kiện đã hết vé." (Đặt vé tắt) khi không còn loại nào đang bán; `SALES_CLOSED {reason:"STOPPED"}` hiện "Sự kiện đã ngừng bán."
- Tải lại trang / mở lại từ link: đọc lại đơn; nếu đơn không còn `PENDING_PAYMENT` → chuyển sang trang kết quả.

```
┌─────────────────────────────────────┐
│ ‹  Thanh toán          ⏱ 08:42      │ ← dính đầu, đổi cam khi < 2:00
├─────────────────────────────────────┤
│ Đêm nhạc Mùa Đông 2026               │
│ T7 20/12/2026 19:30 · Nhà hát Hoà Bình│
│ VIP · A5                 1.500.000 ₫ │
│ VIP · A6                 1.500.000 ₫ │
│ Phí dịch vụ                 30.000 ₫ │
│ Mã MUADONG (−10%)        −300.000 ₫ │
│ ─────────────────────────────────── │
│ Tổng cộng                2.730.000 ₫ │
├─────────────────────────────────────┤
│ Người nhận vé                        │
│ [Nguyễn Văn A                     ]  │
│ [a@example.com                    ]  │
│ [+84 912 345 678                  ]  │
├─────────────────────────────────────┤
│ Mã giảm giá [MUADONG    ] [Gỡ]  ✓    │
├─────────────────────────────────────┤
│ Phương thức thanh toán               │
│ (●) VNPay — ATM / Visa / QR          │
│ ( ) Ví MoMo                          │
├─────────────────────────────────────┤
│ [✓] Tôi đồng ý Điều khoản & Chính    │
│     sách hoàn vé                     │
│ [     Thanh toán 2.730.000 ₫      ]  │
│            Huỷ đơn                   │
└─────────────────────────────────────┘
```

#### Kết quả thanh toán `/orders/{orderId}/result` (CSR, `noindex`)
- **Không tin tham số query** cổng trả về (chữ ký do backend xác minh qua return URL/IPN — 02). Trang chỉ dùng `orderId` và poll `GET /v1/me/orders/{id}`:
  - poll mỗi 2 giây trong 30 giây đầu, sau đó mỗi 5 giây đến 3 phút; dừng khi trạng thái là kết thúc.
  - `PAID` / `FULFILLED` → "Thanh toán thành công", danh sách vé (nếu `PAID` chưa `FULFILLED`: "Vé đang được phát hành…", tiếp tục poll), nút "Xem vé của tôi", gửi sự kiện analytics `purchase` **một lần** (khoá theo `orderId` trong localStorage).
  - `PENDING_PAYMENT` quá 3 phút → "Chúng tôi đang chờ xác nhận từ cổng thanh toán. Bạn sẽ nhận email khi có kết quả; không cần thanh toán lại." + liên kết hỗ trợ kèm mã đơn.
  - **Bản Go (GO-API-60):** khi `PAID` hiện "Vé sẽ được gửi tới email {buyerEmail}." (không có email thì "Bạn có thể xem vé trong đơn hàng."); không hứa chắc chắn đã gửi, vì mail là job chạy sau.
  - `CANCELLED` / thanh toán thất bại → lý do (theo §3.3), nút "Thử lại thanh toán" nếu hold còn hạn (quay về checkout), ngược lại "Chọn lại vé".
  - `EXPIRED` → "Đơn đã hết hạn giữ chỗ. Nếu bạn đã bị trừ tiền, hệ thống sẽ tự xử lý (giữ lại chỗ hoặc hoàn tiền) và thông báo qua email." (spec nền §4, thanh toán đến muộn).

#### Vé của tôi `/my-tickets` (CSR)
- Tab "Sắp diễn ra" / "Đã qua". Nhóm theo đơn → sự kiện/suất; mỗi vé: loại vé, ghế, trạng thái (`Hợp lệ`, `Đã soát`, `Đã huỷ`, `Đã chuyển` — §4 spec nền).
- **QR toàn màn hình** `/my-tickets/{ticketId}`: nền trắng, QR ≥ 70% chiều rộng màn hình, tên sự kiện, suất, ghế, mã vé dạng chữ; vuốt ngang chuyển vé cùng đơn ("Vé 2/4"). Gợi ý "Tăng độ sáng màn hình để quét nhanh hơn" (web không chỉnh được độ sáng); dùng **Screen Wake Lock API** nếu có để màn hình không tắt. Nội dung/định dạng QR, chống chụp màn hình (nếu có) theo 03.
- **Dùng offline:** service worker (Serwist) cache shell trang `/my-tickets` và dữ liệu vé (payload QR đã ký) vào IndexedDB sau lần xem đầu, để mở được ở cổng khi sóng yếu. Dữ liệu xoá khi đăng xuất.
- "Tải PDF" → endpoint của 03 trả URL S3 ký sẵn; "Thêm vào lịch" (.ics tạo phía client).
- Chuyển nhượng vé: nút ẩn sau feature flag cho đến giai đoạn của 03.

#### Tài khoản `/account`, `/account/sessions`, `/account/privacy`
- **Cập nhật 2026-11-29 — `/account`:** tài khoản chưa đủ (`profileComplete=false`) thấy form thiết lập (điền sẵn từ `GET /v1/me`); tài khoản đủ thấy "Thông tin cá nhân" (`PATCH /v1/me`; tên đăng nhập và SĐT chỉ đọc; trường để trống gửi `null`) và "Mật khẩu" (`PUT /v1/me/password`: sai mật khẩu cũ → lỗi ở ô; 429 → đếm ngược; 204 → báo thành công). Email ở đây là **email liên hệ** (trường `email` của `GET`/`PATCH /v1/me`, ghi vào `contact_email`; không phải email đăng nhập) và sửa trực tiếp, không cần OTP. Thanh điều hướng có liên kết "Tài khoản". Checkout dùng lại hồ sơ: thẻ người mua (họ tên, tên đăng nhập, SĐT che, "Email nhận vé" điền sẵn từ đơn hoặc hồ sơ), liên kết "Sửa thông tin" → `/account?next=<checkout>`; hồ sơ chưa có email mà khách gõ email thì sau khi `POST` thanh toán trả 2xx, gửi `PATCH /v1/me {emailIfUnset}` (keepalive, chờ tối đa 1 giây, lỗi bỏ qua).
- Hồ sơ: họ tên, email (đổi cần OTP email mới), số điện thoại (đổi cần OTP SMS mới), ngày sinh & giới tính (tuỳ chọn), ngôn ngữ. Liên kết/huỷ liên kết Google.
- Phiên: danh sách thiết bị (trình duyệt, IP rút gọn, lần cuối dùng), "Đăng xuất thiết bị này", "Đăng xuất tất cả".
- Quyền riêng tư (Nghị định 13/2023, Luật BVDLCN — spec nền §8): danh sách mục đích xử lý với trạng thái đồng ý và ngày; bật/tắt từng mục đích tuỳ chọn (marketing email/SMS, analytics, quảng cáo); xem chính sách phiên bản hiện hành; **"Yêu cầu xoá dữ liệu"**: xác nhận OTP → tạo yêu cầu → hiện trạng thái (`Đã nhận`, `Đang xử lý`, `Hoàn tất`, `Từ chối` kèm lý do — ví dụ còn vé chưa diễn ra hoặc dữ liệu hoá đơn phải lưu theo luật thuế). Có thể huỷ yêu cầu khi còn `Đã nhận`. Chi tiết xử lý ở §4.7.

### 1.4 Trang lỗi và trạng thái chung
- 404 sự kiện (đã gỡ / chưa publish): trang "Không tìm thấy sự kiện" + gợi ý sự kiện khác, HTTP 404.
- 503 / bảo trì: trang tĩnh trên CloudFront (custom error response).
- Mất mạng: banner "Mất kết nối — đang thử lại" (TanStack Query `onlineManager`).

---

## 2. Rendering, cache, hiệu năng, i18n, SEO

### 2.1 Chiến lược rendering theo trang (Next.js App Router)

| Trang | Chiến lược | Revalidate | Cache CloudFront |
|---|---|---|---|
| `/`, `/c/{slug}` | ISR | `revalidate: 300` + tag `home`, `category:{slug}` | `s-maxage=60, stale-while-revalidate=300` |
| `/search` | SSR động (query string vô hạn) | — | `s-maxage=30`, cache key gồm query string |
| `/e/{slug}` | ISR (`generateStaticParams` cho sự kiện đang bán) | `revalidate: 3600` + tag `event:{id}` | `s-maxage=60, stale-while-revalidate=600` |
| Tình trạng vé trên `/e/{slug}` | CSR (TanStack Query) gọi `/v1/public/shows/{id}/availability` | poll 15 giây | API: `max-age=0, s-maxage=5` |
| `/seats` | Shell tĩnh + CSR | — | shell như trang tĩnh; layout sơ đồ `max-age=86400, immutable` theo `version` |
| `/waiting` | HTML tĩnh trên S3 | — | `max-age=60` |
| `/login`, `/checkout`, `/orders/*`, `/my-tickets`, `/account*` | CSR, `noindex` | — | `private, no-store` |
| `/policy/*`, `/help` | SSG | build | `max-age=3600` |

**Revalidate khi publish:** module `catalog` (01) ghi outbox event `catalog.event.published|updated|unpublished`. Worker xử lý bằng cách:
1. gọi `POST https://{web}/api/revalidate` với body `{ tags: ["event:{id}", "home", "category:{slug}", "sitemap"] }`, ký HMAC-SHA256 header `X-Revalidate-Signature` (secret trong Secrets Manager); route handler gọi `revalidateTag()`;
2. tạo CloudFront invalidation cho `/e/{slug}`, `/en/e/{slug}`, `/`, `/en`, `/c/{slug}`, `/sitemap.xml`.
Retry theo BullMQ; idempotent.

**ISR trên ECS (D10):** nhiều task Next.js cần chung cache → cấu hình `cacheHandler` lưu vào Redis (ElastiCache, đúng vai trò "cache" của D3) để `revalidateTag` có hiệu lực trên mọi task. `output: 'standalone'`, ảnh qua `next/image` với loader trỏ CloudFront + S3 (ảnh resize sẵn khi upload ở admin: 640/1280/1920, WebP + AVIF).

### 2.2 Ngân sách hiệu năng (p75, mobile 4G, đo bằng RUM `web-vitals` + Lighthouse CI)

| Chỉ số | Trang chủ / sự kiện | Chọn ghế | Checkout |
|---|---|---|---|
| LCP | ≤ 2,5 s | ≤ 3,0 s | ≤ 2,5 s |
| INP | ≤ 200 ms | ≤ 200 ms (chạm chọn ghế phản hồi ≤ 100 ms) | ≤ 200 ms |
| CLS | ≤ 0,1 | ≤ 0,1 | ≤ 0,05 |
| JS (gzip, route) | ≤ 150 KB | ≤ 250 KB | ≤ 180 KB |

Biện pháp: Server Components cho phần tĩnh, font Be Vietnam Pro tự host qua `next/font` (subset `vietnamese`, `latin`), ảnh có kích thước cố định, sơ đồ ghế tải động (`next/dynamic`, `ssr: false`), script analytics `afterInteractive` sau consent. Lighthouse CI chặn merge khi vượt ngân sách.

### 2.3 i18n
- `next-intl`, locale `vi` (mặc định) và `en`; thông điệp trong `apps/web/messages/{vi,en}.json`, kiểu khoá được kiểm tra lúc build. Ngôn ngữ chọn theo: URL → cookie `NEXT_LOCALE` → `Accept-Language` (chỉ lần đầu).
- Nội dung sự kiện: trường đa ngôn ngữ do 01 định nghĩa; thiếu bản `en` thì hiện bản `vi` (không ẩn sự kiện).
- Tiền: `Intl.NumberFormat('vi-VN', { style: 'currency', currency: 'VND' })` → `1.500.000 ₫` (cả khi locale `en` vẫn dùng VND; định dạng số theo locale). Rút gọn trên sơ đồ: `1,5tr` / `1.5M`.
- Ngày giờ: luôn `timeZone: 'Asia/Ho_Chi_Minh'` (§6 spec nền), không theo múi giờ trình duyệt.
- Email/SMS dùng locale lưu trên `customer.locale` (03/notifications).

### 2.4 SEO
- `generateMetadata` cho mỗi trang: title, description, canonical, `alternates.languages` (hreflang `vi`, `en`, `x-default` → `vi`).
- **JSON-LD `schema.org/Event`** trên `/e/{slug}`, mỗi suất một `Event` (hoặc `subEvent`): `name`, `startDate`/`endDate` (ISO có `+07:00`), `eventStatus` (`EventScheduled|EventCancelled|EventPostponed|EventRescheduled`), `eventAttendanceMode: OfflineEventAttendanceMode`, `location` (`Place` + `PostalAddress`, `addressCountry: VN`), `image`, `description`, `organizer` (`Organization`), `offers` (mỗi loại vé: `Offer` với `price`, `priceCurrency: VND`, `availability` `InStock|SoldOut|PreOrder`, `validFrom` = giờ mở bán, `url`). Availability trong JSON-LD lấy lúc render ISR — chấp nhận trễ tối đa đến lần revalidate kế tiếp; 01 phát `catalog.ticket_type.sold_out` để revalidate tag `event:{id}`.
- `BreadcrumbList` trên trang sự kiện/danh mục; `Organization` + `WebSite` (`SearchAction`) trên trang chủ.
- `sitemap.xml` (route handler, tag `sitemap`): trang chủ, danh mục, sự kiện đang hiển thị (cả `vi` và `en`, có `lastmod`). Sự kiện đã diễn ra giữ trong sitemap 90 ngày rồi chuyển `noindex`.
- `robots.txt`: `Disallow: /checkout, /orders, /my-tickets, /account, /login, /waiting, /api`.
- **OG image:** dùng ảnh banner 1200×630 ban tổ chức tải lên (admin bắt buộc khi publish); nếu thiếu, sinh bằng `opengraph-image.tsx` (`next/og`) với tên sự kiện, ngày, địa điểm trên nền thương hiệu.

---

## 3. Trạng thái, gọi dữ liệu, lỗi, analytics, a11y

### 3.1 Client API
- `packages/contracts` sinh OpenAPI (§6 spec nền); từ đó sinh **types bằng `openapi-typescript`** và client **`openapi-fetch`**, xuất ra `@dticket/contracts/client`. Không viết tay kiểu response. CI chạy lại generator và fail nếu có diff chưa commit.
- Lớp mỏng `apiClient` đặt ở `apps/{web,admin}/lib/api.ts`: gắn `Authorization: Bearer`, `Accept-Language`, `X-Request-Id` (tuỳ chọn: server không dùng nó làm request id, chỉ lưu ở `attrs.client_request_id` của bản ghi audit), tự sinh `Idempotency-Key` cho các POST được đánh dấu idempotent trong OpenAPI (`x-idempotent: true`), ép lỗi về kiểu `ApiError { code, message, details, status }`.
- **Refresh token single-flight:** khi nhận 401 `TOKEN_EXPIRED`, mọi request chờ một promise `POST /v1/auth/refresh` duy nhất, rồi phát lại; refresh thất bại → xoá trạng thái, chuyển `/login?next=`.
- Access token chỉ nằm trong bộ nhớ (biến module), không vào localStorage. Khi tải trang, client gọi refresh (cookie httpOnly) để lấy access token.

### 3.2 TanStack Query
| Query key | `staleTime` | Ghi chú |
|---|---|---|
| `['event', slug]` | 5 phút | hydrate từ dữ liệu RSC qua `HydrationBoundary` |
| `['availability', showId]` | 10 s | `refetchInterval: 15s` khi tab hiển thị |
| `['seatmap', showId, version]` | ∞ | layout bất biến theo version |
| `['seatStatus', showId]` | 3 s | `refetchInterval: 5s`; dừng khi tab ẩn |
| `['order', orderId]` | 0 | polling ở trang kết quả |
| `['me']`, `['myTickets']` | 1 phút | `myTickets` persist IndexedDB (offline) |

- Mutations (giữ chỗ, áp mã, thanh toán) **không** retry tự động trừ lỗi mạng trước khi có response (và luôn cùng `Idempotency-Key`).
- Trạng thái chọn ghế/số lượng: Zustand store cục bộ trang, lưu `sessionStorage` để sống qua bước đăng nhập.
- Admin: thêm TanStack Table, form bằng `react-hook-form` + `zodResolver` dùng chính zod schema trong contracts.

### 3.3 Mã lỗi → thông điệp người dùng
Danh sách `code` là một phần của contracts (§6). Bản dịch nằm trong `messages/*.json` dưới khoá `errors.{CODE}`; mã chưa biết → thông điệp chung. (Backend Go hiện không trả request id trong response; request id do server sinh, `X-Request-Id` client gửi chỉ được giữ ở `attrs.client_request_id` của bản ghi audit, không đánh index — xem 05 §logging. Hỗ trợ tra theo thời điểm + tài khoản ở trang Truy vết.)

| `code` (chủ sở hữu) | Thông điệp (vi) | Hành vi UI |
|---|---|---|
| `SEAT_UNAVAILABLE` (01) | Một số ghế vừa có người chọn. Vui lòng chọn ghế khác. | Bỏ chọn `details.seatIds`, refetch trạng thái ghế |
| `SOLD_OUT` (01) | Loại vé này đã hết. | Refetch availability, khoá bộ chọn |
| `INSUFFICIENT_QUANTITY` (01) | Chỉ còn {remaining} vé. | Giảm số lượng về `remaining` |
| `SALE_NOT_STARTED` / `SALE_ENDED` (01) | Chưa mở bán (mở lúc {time}) / Đã ngừng bán. | Hiện đồng hồ mở bán |
| `PER_ORDER_LIMIT_EXCEEDED` / `PER_CUSTOMER_LIMIT_EXCEEDED` (01) | Tối đa {limit} vé mỗi đơn / mỗi tài khoản cho suất này. | |
| `ADMISSION_REQUIRED` / `ADMISSION_EXPIRED` (01) | Sự kiện đang đông, bạn cần vào hàng chờ. | Chuyển `/waiting?return=<trang hiện tại>` |
| `HOLD_EXPIRED` (01/02) | Hết thời gian giữ chỗ. | Modal → chọn lại |
| `PROMO_INVALID` / `PROMO_EXPIRED` / `PROMO_NOT_APPLICABLE` / `PROMO_USAGE_EXCEEDED` (02) | Mã không hợp lệ / hết hạn / không áp dụng cho vé này / đã hết lượt. | Lỗi inline dưới ô mã |
| `PAYMENT_FAILED` / `PAYMENT_CANCELLED` (02) | Thanh toán không thành công. Bạn chưa bị trừ tiền / Bạn đã huỷ thanh toán. | Nút thử lại |
| `ORDER_NOT_PENDING` (02) | Đơn hàng không còn chờ thanh toán. | Chuyển trang kết quả |
| `PAYMENT_PROVIDER_UNAVAILABLE` (02) | Cổng thanh toán đang gián đoạn. | Bỏ Idempotency-Key của lượt đó: lần bấm sau là lượt mới |
| `PAYMENT_ATTEMPT_FAILED` (02) | Lượt thanh toán trước không tạo được. | Chọn phương thức, bấm thanh toán lại (key mới) |
| `OTP_INVALID` (identity) | Mã không đúng. Còn {attemptsLeft} lần thử. | |
| `OTP_EXPIRED` / `OTP_ATTEMPTS_EXCEEDED` (identity) | Mã đã hết hạn / Bạn nhập sai quá nhiều lần. | Nút gửi lại |
| `OTP_RATE_LIMITED` (identity) | Bạn yêu cầu mã quá nhiều. Thử lại sau {retryAfter}. | Đếm ngược |
| `PHONE_REQUIRED` (identity) | Vui lòng xác minh số điện thoại để tiếp tục. | Mở bước xác minh SĐT |
| `UNAUTHENTICATED` / `TOKEN_EXPIRED` | — | Refresh / chuyển đăng nhập |
| `FORBIDDEN` | Bạn không có quyền thực hiện thao tác này. | Admin: ẩn nút theo quyền, lỗi này chỉ là lưới an toàn |
| `RATE_LIMITED` | Bạn thao tác quá nhanh, thử lại sau ít giây. | Tôn trọng `Retry-After` |
| `VALIDATION_FAILED` | (theo `details.fields`) | Gắn lỗi vào từng ô form |
| `INTERNAL` / lỗi mạng | Đã có lỗi xảy ra. Mã tham chiếu: {requestId}. | |

### 3.4 Analytics (GA4, Meta Pixel) và đồng ý
- Banner cookie lần đầu với 3 nhóm: **Cần thiết** (luôn bật), **Phân tích** (GA4), **Quảng cáo** (Meta Pixel). Mặc định **tắt** cả hai nhóm tuỳ chọn; "Chấp nhận tất cả" và "Từ chối" ngang hàng. Google Consent Mode v2 khởi tạo `denied`; Meta Pixel chỉ nạp khi nhóm Quảng cáo bật.
- Lựa chọn lưu cookie `dt_consent` (vi, 12 tháng) và, nếu đăng nhập, ghi `consent_record` (§4.6) — làm bằng chứng đồng ý theo NĐ 13. Đổi được ở footer "Cài đặt cookie" và `/account/privacy`.
- Sự kiện (ecommerce GA4, ánh xạ sang Meta standard events): `view_item_list`, `view_item` (ViewContent), `select_item`, `add_to_cart` khi giữ chỗ thành công (AddToCart), `begin_checkout` (InitiateCheckout), `add_payment_info` (AddPaymentInfo), `purchase` (Purchase, `value` VND, `transaction_id` = orderId, một lần). Không gửi PII (email, SĐT, tên) lên analytics; không gửi `customer.id` thô (dùng hash có salt nếu cần `user_id`).
- Thu UTM từ URL vào sessionStorage, gửi kèm khi tạo đơn (`attribution: { utmSource, utmMedium, utmCampaign, referrer }`) để báo cáo theo kênh (§6) — cần 02 nhận trường này (đề xuất ở §9).
- Analytics chuyển dữ liệu ra nước ngoài → nêu trong chính sách quyền riêng tư (cần pháp lý xác nhận, spec nền §8).

### 3.5 Khả năng truy cập (WCAG 2.2 AA)
- Tương phản ≥ 4.5:1; màu hạng giá trên sơ đồ chọn để phân biệt được với mù màu đỏ-lục, luôn kèm nhãn/hoa văn.
- Toàn bộ luồng mua dùng được bằng bàn phím và screen reader, **kể cả chọn ghế qua "Chọn theo danh sách"**. Trên SVG: mỗi khu là `role="group"` có `aria-label`; ghế là `role="checkbox"` với `aria-label="Hàng B ghế 12, VIP, 1.500.000 đồng, còn trống"`; điều hướng phím mũi tên trong khu (roving tabindex).
- Đồng hồ đếm ngược: `role="timer"`, chỉ thông báo `aria-live="polite"` tại mốc 5 phút, 2 phút, 1 phút (không đọc mỗi giây). WCAG 2.2.1: hold có thời hạn theo nghiệp vụ — báo trước rõ ràng là đủ.
- Vùng chạm ≥ 24×24 px (WCAG 2.5.8), focus ring rõ, `prefers-reduced-motion` tắt hiệu ứng zoom.
- Kiểm tra tự động bằng `@axe-core/playwright` trên mọi trang trong E2E (§8).

---

## 4. Module `identity`

### 4.1 Đối tượng xác thực
| Chủ thể | Cách đăng nhập | Audience JWT | Cookie refresh |
|---|---|---|---|
| Người mua (`customer`) | OTP email, OTP SMS, tên đăng nhập + mật khẩu (2026-11-29), Google | `web` | `dt_rt` — `Domain=api.dticket.vn`, `Path=/v1/auth`, `HttpOnly; Secure; SameSite=Strict` |
| Nhân viên (`staff_user`) | Email + mật khẩu + **TOTP bắt buộc** (§6 spec nền) | `admin` | `dt_srt` — `Path=/v1/admin/auth`, cùng cờ |
| Thiết bị soát vé | Theo 03 (nhân viên Gate Staff đăng nhập hoặc ghép thiết bị) | `checkin` | theo 03 |

Tên miền giả định: `dticket.vn` (web), `admin.dticket.vn`, `api.dticket.vn` — cùng "site" nên `SameSite=Strict` vẫn gửi được cookie từ web/admin tới api (CORS `credentials: include`, allowlist origin cụ thể).

### 4.2 Phiên và token
- **Access token:** JWT ký **EdDSA (Ed25519)**, TTL 15 phút, claims `sub`, `aud`, `sid` (session id), `iat`, `exp`; staff thêm `perm_v` (phiên bản quyền). Public key phát ở `/v1/.well-known/jwks.json`. Không nhét danh sách quyền vào JWT — API tra quyền theo `sub` + `perm_v` (cache Redis 60 giây; đổi vai trò tăng `perm_v` → token cũ bị từ chối với `TOKEN_STALE`, client refresh).
- **Refresh token:** chuỗi ngẫu nhiên 256-bit, chỉ lưu **SHA-256 hash** trong `session`. **Xoay vòng mỗi lần dùng**: refresh hợp lệ → cấp token mới, đánh dấu token cũ `rotated_at`. Dùng lại token đã xoay (sau cửa sổ ân hạn 10 giây cho request song song) → coi là bị đánh cắp, **thu hồi toàn bộ `family_id`**, ghi audit.
- Thời hạn: người mua — trượt 30 ngày, tuyệt đối 90 ngày. Nhân viên — trượt 12 giờ, tuyệt đối 7 ngày; nhạy cảm (đổi vai trò, hoàn tiền, xuất PII) đòi nhập lại TOTP nếu lần xác thực TOTP gần nhất > 15 phút (`step_up_at`).
- Đăng xuất: thu hồi session hiện tại, xoá cookie. "Đăng xuất tất cả": thu hồi mọi session của chủ thể.
- **Đăng nhập mật khẩu (2026-11-29):** `auth_method = 'password'`; session, cookie `dt_rt` và body trả về giống OTP verify (`isNewCustomer: false`).
- **Đổi mật khẩu thu hồi các phiên khác:** `PUT /v1/me/password` thu hồi mọi session của khách ngoài họ (`family_id`) đang dùng, `revoke_reason = 'logout_all'`. **Giới hạn:** access token của phiên bị thu hồi vẫn dùng được tối đa 15 phút (chỉ refresh bị từ chối; chỉ `PUT /v1/me/password` kiểm session còn sống). Token dev (`/dev/token`) không có hàng session nên không đổi được mật khẩu.

### 4.3 OTP người mua (email / SMS)
```
client ── POST /v1/auth/otp/request {channel, destination, purpose} ──► identity
          (kiểm rate limit, Turnstile nếu bật) → tạo otp_challenge (mã 6 số, hash) → gửi qua
          notifications (SES / nhà cung cấp SMS)  ◄── {challengeId, expiresAt, resendAfter}
client ── POST /v1/auth/otp/verify {challengeId, code} ──► so sánh hash (constant-time)
          đúng → tìm/tạo customer theo destination đã xác minh → tạo session
          ◄── {accessToken, expiresIn, customer, isNewCustomer} + Set-Cookie dt_rt
```
- Mã 6 chữ số ngẫu nhiên an toàn, hết hạn **5 phút**, tối đa **5 lần nhập sai** mỗi challenge; dùng một lần. Lưu `code_hash = HMAC-SHA256(server_pepper, challengeId‖code)`.
- **Rate limit (Redis, sliding window):**

| Khoá | Giới hạn |
|---|---|
| Mỗi destination | 1 yêu cầu / 60 giây; 5 / giờ; 10 / ngày |
| Mỗi IP | 20 yêu cầu / giờ (NAT di động: chỉ cảnh báo + bật Turnstile, không chặn cứng khi vượt nhẹ) |
| Mỗi destination, verify sai | 3 challenge thất bại liên tiếp → khoá 15 phút |
| Toàn hệ thống SMS | ngân sách SMS/giờ cấu hình; vượt → cảnh báo vận hành, ưu tiên email |

- SMS chỉ gửi tới số **+84** (chống SMS pumping ra đầu số quốc tế). Thương hiệu SMS (brandname) đăng ký với nhà mạng.
- Không tiết lộ destination có tồn tại hay không (cùng một response cho mọi trường hợp).
- **Quên mật khẩu = OTP SMS rồi đặt lại (2026-11-29):** không có email đặt lại. Khách đăng nhập OTP, rồi `PUT /v1/me/password` **không cần `currentPassword`** nếu họ session (`family`) mở bằng `otp_sms` hoặc `otp_email` cách đây ≤ 15 phút (tính từ session đầu của họ, nên refresh không mở lại cửa sổ) **và** `password_set_at` NULL hoặc trước session đầu của lần đăng nhập OTP đó, tức **một lần đặt lại cho mỗi lần đăng nhập OTP**. Điều kiện được kiểm lại dưới khoá hàng `customer` nên hai lần đặt lại song song chỉ một lần qua. Ngoài cửa sổ đó phải có `currentPassword`.
- Hợp nhất tài khoản: email và SĐT đã xác minh đều unique. Người dùng đăng nhập email rồi thêm SĐT đã thuộc tài khoản khác → `PHONE_IN_USE`, hướng dẫn đăng nhập bằng SĐT đó; không tự gộp (gộp thủ công qua Customer Support, ghi audit).

### 4.4 Google OAuth
- Authorization Code + PKCE, phía server: `GET /v1/auth/google/start?next=` → redirect Google (`state` chống CSRF lưu cookie ngắn hạn, `nonce`) → `GET /v1/auth/google/callback` → xác minh `id_token` → tìm customer theo `google_sub`; nếu chưa có mà email Google `email_verified` trùng email đã xác minh → liên kết; nếu không → tạo mới. Kết thúc bằng Set-Cookie refresh và redirect về `next` (chỉ cho phép đường dẫn tương đối cùng origin web).
- Sau Google, nếu chưa có SĐT → bước xác minh SĐT trước checkout (`PHONE_REQUIRED`).

### 4.5 Nhân viên
- Tài khoản do Owner/Admin mời: email mời (link một lần, 72 giờ) → đặt mật khẩu (argon2id, ≥ 12 ký tự, kiểm tra danh sách mật khẩu lộ) → **bắt buộc enroll TOTP** (RFC 6238, 30 giây, 6 số, chấp nhận lệch ±1 bước, chống dùng lại cùng mã) → nhận 10 mã khôi phục (hash). Không có đường đăng nhập thiếu TOTP.
- Khoá tài khoản 15 phút sau 5 lần sai mật khẩu/TOTP; Owner/Admin reset 2FA (ghi audit, nhân viên phải enroll lại).
- Tuỳ chọn P3: chặn admin theo IP allowlist ở WAF.

### 4.6 Bảng dữ liệu (thuộc module `identity`)
Mọi bảng có `id uuid` (UUIDv7), `created_at`, `updated_at` (spec nền §4).

**`customer`**
| Cột | Kiểu | Ghi chú |
|---|---|---|
| `email` | `citext` NULL, unique khi không null | **định danh đăng nhập**, chỉ do OTP email / Google ghi và chỉ khi đã xác minh (2026-11-29) |
| `email_verified_at` | `timestamptz` NULL | |
| `contact_email` | `citext` NULL, không unique, ≤ 254 | email liên hệ và nhận vé, khách tự nhập, **không bao giờ là đăng nhập** (00016) |
| `username` | `citext` NULL, unique | `^[a-z][a-z0-9._]{2,29}$`, lưu dạng đã chuẩn hoá, CHECK `customer_username_format` (00015) |
| `password_hash` | `text` NULL | argon2id PHC (`m=19456,t=2,p=1`), CHECK `LIKE '$argon2id$%'` |
| `password_set_at` | `timestamptz` NULL | |
| `profile_completed_at` | `timestamptz` NULL | đặt một lần khi `PUT /v1/me/account` thành công |
| `phone` | `text` NULL, unique, E.164 | |
| `phone_verified_at` | `timestamptz` NULL | |
| `google_sub` | `text` NULL, unique | |
| `full_name` | `text` NULL | bắt buộc trước checkout |
| `date_of_birth` | `date` NULL | tuỳ chọn |
| `gender` | `text` NULL | `male|female|other|undisclosed` |
| `locale` | `text` default `'vi'` | |
| `status` | `text` | `active|locked|deletion_pending|deleted` |
| `deleted_at` | `timestamptz` NULL | sau xoá: PII thay bằng giá trị ẩn danh, giữ `id` để đơn/vé còn tham chiếu |
CHECK: ít nhất một trong `email`, `phone`, `google_sub` không null khi `status <> 'deleted'`.
`profileComplete` (suy ra, không là cột) = có `full_name`, `username` và `password_hash`. `GET /v1/me` trả `email` = `COALESCE(contact_email, email)`, `emailVerified` chỉ true khi giá trị hiển thị chính là email đăng nhập đã xác minh (so không phân biệt hoa thường), và `loginEmail` = `email`. Lý do tách cột: nếu hồ sơ ghi vào `email`, một người gõ email của nạn nhân vào hồ sơ mình sẽ hứng lần đăng nhập OTP email của nạn nhân. Migration 00016 chuyển `email` chưa xác minh của hàng còn định danh khác (SĐT hoặc `google_sub`) sang `contact_email`; `upsertCustomer` của OTP email làm điều tương tự lúc chạy, và hàng chỉ có email chưa xác minh được nhận và đánh dấu đã xác minh.

**`staff_user`**
| Cột | Kiểu | Ghi chú |
|---|---|---|
| `email` | `citext` unique | |
| `full_name` | `text` | |
| `password_hash` | `text` NULL | argon2id; NULL khi chưa nhận lời mời |
| `totp_secret_enc` | `bytea` NULL | mã hoá bằng KMS data key |
| `totp_enrolled_at` | `timestamptz` NULL | |
| `totp_last_step` | `bigint` NULL | chống dùng lại mã |
| `recovery_codes_hash` | `text[]` | |
| `status` | `text` | `invited|active|locked|disabled` |
| `failed_login_count`, `locked_until`, `last_login_at` | | |
| `perm_version` | `int` default 1 | tăng khi đổi vai trò |

**`role`**: `key text unique` (`owner`, `admin`, `event_manager`, `finance`, `customer_support`, `gate_staff`, hoặc vai trò tuỳ chỉnh), `name`, `description`, `is_system bool` (vai trò hệ thống không sửa/xoá được).

**`permission`**: `key text` PK (vd. `event.publish`), `description`, `group`. Seed từ code (enum trong `packages/contracts`), migration đồng bộ.

**`role_permission`**: (`role_id`, `permission_key`) PK.

**`staff_role_assignment`** (hiện thực quan hệ `staff_user *─* role` của spec nền): `staff_user_id`, `role_id`, `event_id uuid NULL` (NULL = mọi sự kiện; có giá trị = quyền chỉ trong sự kiện đó — dùng cho Event Manager, Gate Staff thuê ngoài), `granted_by`, unique (`staff_user_id`, `role_id`, `event_id`).

**`session`**
| Cột | Kiểu | Ghi chú |
|---|---|---|
| `subject_type` | `text` | `customer|staff` |
| `subject_id` | `uuid` | |
| `family_id` | `uuid` | chuỗi xoay vòng |
| `refresh_token_hash` | `bytea` unique | SHA-256 |
| `rotated_at` | `timestamptz` NULL | token đã bị thay |
| `parent_session_id` | `uuid` NULL | |
| `auth_method` | `text` | `otp_email|otp_sms|google|password|password_totp` (`password` = người mua, 00015; `password_totp` = nhân viên) |
| `step_up_at` | `timestamptz` NULL | staff |
| `user_agent`, `ip` (`inet`) | | |
| `last_used_at`, `expires_at`, `absolute_expires_at` | `timestamptz` | |
| `revoked_at`, `revoke_reason` | | `logout|logout_all|reuse_detected|admin|expired` |
Index: (`subject_type`, `subject_id`) where `revoked_at is null`. Dọn bản ghi hết hạn > 30 ngày bằng job hằng ngày.

**`otp_challenge`**
| Cột | Kiểu | Ghi chú |
|---|---|---|
| `channel` | `text` | `email|sms` |
| `destination_hash` | `bytea` | HMAC destination, để rate limit/tra cứu mà không lưu plaintext lâu |
| `destination_masked` | `text` | `a***@gmail.com`, `+84 91*** **78` |
| `purpose` | `text` | `login|verify_phone|verify_email|change_contact|deletion_confirm` |
| `customer_id` | `uuid` NULL | cho purpose ngoài `login` |
| `code_hash` | `bytea` | |
| `attempts`, `max_attempts` | `int` | mặc định 0 / 5 |
| `expires_at`, `consumed_at` | `timestamptz` | |
| `ip`, `user_agent` | | |
Xoá sau 7 ngày.

**`consent_record`** (bằng chứng đồng ý NĐ 13, chỉ thêm không sửa): `customer_id`, `purpose` (`terms`, `privacy_policy`, `marketing_email`, `marketing_sms`, `analytics`, `advertising`), `granted bool`, `policy_version`, `source` (`signup|account|cookie_banner|checkout`), `ip`, `user_agent`, `created_at`. Trạng thái hiện tại = bản ghi mới nhất theo `purpose`.

**`data_deletion_request`**: `customer_id`, `status` (`received|in_review|completed|rejected|cancelled`), `reason_rejected`, `requested_at`, `due_at` (hạn xử lý theo luật — **cần pháp lý xác nhận** số ngày, mặc định cấu hình 30 ngày), `processed_by` (staff), `completed_at`.

### 4.7 Xử lý yêu cầu xoá dữ liệu
1. Người mua xác nhận OTP → `received`; `customer.status = deletion_pending` (vẫn đăng nhập được để huỷ yêu cầu hoặc xem vé).
2. Customer Support xem ở admin `/privacy-requests`; hệ thống tự kiểm tra: còn vé `VALID` của suất chưa diễn ra? còn hoàn tiền đang xử lý? → nếu có, đề xuất từ chối hoặc hoãn đến sau sự kiện.
3. Thực hiện (job `identity.anonymize_customer`): xoá/ẩn danh PII trong `customer`, thu hồi mọi session, xoá `consent_record` tuỳ chọn, phát outbox `identity.customer.anonymized` để 02/03 ẩn danh thông tin người nhận vé trên đơn/vé (**giữ** số tiền, mã đơn, dữ liệu hoá đơn theo nghĩa vụ kế toán/thuế). Ghi audit.

### 4.8 RBAC — quyền và ma trận vai trò
API kiểm quyền bằng guard `@RequirePermission('order.refund.approve')` + kiểm `event_id` nếu assignment có scope. Admin UI ẩn menu/nút theo `GET /v1/admin/me` (danh sách quyền hiệu lực).

Ký hiệu: ✓ = có quyền; S = chỉ trong sự kiện được gán (scope).

| Permission | Owner | Admin | Event Mgr | Finance | CS | Gate |
|---|:-:|:-:|:-:|:-:|:-:|:-:|
| `dashboard.view` | ✓ | ✓ | S | ✓ | ✓ | |
| `event.read` | ✓ | ✓ | S | ✓ | ✓ | S |
| `event.write` (sự kiện, suất, loại vé, nội dung) | ✓ | ✓ | S | | | |
| `event.publish` | ✓ | ✓ | S | | | |
| `venue.write` (địa điểm, layout sơ đồ) | ✓ | ✓ | ✓ | | | |
| `seatmap.assign` (gán hạng giá, khoá ghế cho suất) | ✓ | ✓ | S | | | |
| `pricing.write` (giá, phí dịch vụ) | ✓ | ✓ | S | | | |
| `waiting_room.control` | ✓ | ✓ | S | | | |
| `promo.read` | ✓ | ✓ | S | ✓ | ✓ | |
| `promo.write` | ✓ | ✓ | S | | | |
| `order.read` (che PII một phần) | ✓ | ✓ | S | ✓ | ✓ | |
| `order.read_pii` (hiện đầy đủ email/SĐT) | ✓ | ✓ | | ✓ | ✓ | |
| `order.resend_tickets` | ✓ | ✓ | S | | ✓ | |
| `order.refund.request` (P3) | ✓ | ✓ | | ✓ | ✓ | |
| `order.refund.approve` (P3) | ✓ | | | ✓ | | |
| `order.issue_comp` (vé mời, nếu 02 hỗ trợ) | ✓ | ✓ | S | | | |
| `customer.read` | ✓ | ✓ | | ✓ | ✓ | |
| `customer.privacy_process` | ✓ | ✓ | | | ✓ | |
| `checkin.device.manage` | ✓ | ✓ | S | | | |
| `checkin.dashboard` | ✓ | ✓ | S | | ✓ | S |
| `checkin.scan` (dùng PWA, theo 03) | ✓ | ✓ | S | | | S |
| `report.sales` | ✓ | ✓ | S | ✓ | | |
| `report.finance` (phí, net, đối soát) | ✓ | | | ✓ | | |
| `report.export` (P3; PII cần thêm `order.read_pii`) | ✓ | ✓ | S | ✓ | | |
| `staff.manage` (mời, khoá, reset 2FA) | ✓ | ✓ | | | | |
| `role.manage` | ✓ | | | | | |
| `settings.payment` (cấu hình cổng, phí) | ✓ | | | ✓ | | |
| `audit.read` | ✓ | ✓ | | ✓ | | |

Quy tắc: luôn có ≥ 1 Owner `active` (không tự gỡ Owner cuối); Admin không gán được vai trò Owner; quyền `order.refund.request` và `order.refund.approve` không được thực hiện bởi cùng một người trên cùng một hoàn tiền (maker-checker, xác nhận với 02).

---

## 5. Backoffice (`apps/admin`)

### 5.1 Kỹ thuật
- Next.js App Router, **CSR là chính** (sau đăng nhập, không cần SEO), `noindex` toàn site, CSP chặt. Dùng chung `packages/ui` (Tailwind + shadcn/ui, §10 spec nền), TanStack Query/Table, react-hook-form + zod từ contracts. Giao diện tiếng Việt (en tuỳ chọn, cùng next-intl).
- Mọi thao tác ghi hiển thị toast kết quả; thao tác nguy hiểm (publish, khoá ghế đã có hold, hoàn tiền, xoá) dùng hộp xác nhận nêu rõ hậu quả. Ghi audit do API làm (05).

### 5.2 Sitemap
```
/login → /login/2fa (hoặc /login/2fa/enroll)        /invite/{token}
/                          Dashboard (bán hàng realtime)
/events                    Danh sách sự kiện (lọc trạng thái draft/published/ended)
/events/new
/events/{id}               Tabs: Tổng quan | Suất diễn | Loại vé | Sơ đồ & giá | Phòng chờ |
                                 Mã giảm giá | Đơn hàng | Soát vé | Xuất bản
/venues  /venues/{id}  /venues/{id}/layout       Trình soạn layout sơ đồ
/shows/{showId}/seatmap    Gán hạng giá / khoá ghế cho suất
/promotions  /promotions/{id}
/orders  /orders/{id}
/customers  /customers/{id}  /privacy-requests
/checkin/devices  /checkin/live?showId=
/reports  /reports/exports
/staff  /staff/{id}  /roles  /roles/{id}
/audit-log
/settings                  Thanh toán, phí dịch vụ, mẫu email (theo quyền)
```

### 5.3 Màn hình

**Dashboard `/`** — chọn phạm vi: tất cả / một sự kiện / một suất; khoảng: Hôm nay, 7 ngày, từ lúc mở bán. Thẻ KPI: Doanh thu gộp, Doanh thu ròng (chỉ hiện với `report.finance`), Vé đã bán, Đơn đang chờ thanh toán (hold hiện tại), Tỉ lệ chuyển đổi hold → paid. Biểu đồ vé bán theo phút (trong ngày mở bán) / theo ngày. Bảng tồn kho theo loại vé (đã bán / đang giữ / còn / sức chứa — **số chính xác** từ inventory). Khi phòng chờ bật: hàng chờ, tốc độ cho vào. Poll 10 giây; nhãn "Cập nhật lúc 14:32:10" và cảnh báo nếu dữ liệu trễ > 2 phút.

```
┌───────────────────────────────────────────────────────────────────────────┐
│ dticket admin   Sự kiện: [Mùa Đông 2026 ▾]  Suất: [Tất cả ▾]  [Hôm nay ▾] │
│                                              Cập nhật 14:32:10 ● live     │
├──────────────┬──────────────┬──────────────┬──────────────┬───────────────┤
│ Doanh thu gộp│ Doanh thu ròng│ Vé đã bán    │ Đang giữ chỗ │ Hold → Paid   │
│ 1.234.500.000│ 1.180.200.000│ 1.532 / 4.000│ 214 đơn      │ 71%           │
│ ▲ 312tr/giờ  │              │ ▲ 46/phút    │              │               │
├──────────────┴──────────────┴──────────────┴──────────────┴───────────────┤
│ Vé bán theo phút                                                          │
│  60┤        ▄▆█▇                                                          │
│  30┤     ▂▅██████▆▅▄▃▂▂▁▁                                                 │
│   0┼──┬────┬────┬────┬────┬────┬──                                        │
│     10:00 10:10 10:20 10:30 10:40                                         │
├────────────────────────────────────────┬──────────────────────────────────┤
│ Tồn kho theo loại vé                    │ Phòng chờ                        │
│ Loại     Bán   Giữ   Còn   Sức chứa     │ Trạng thái: ● Đang cho vào       │
│ VVIP     198    12    40     250  ███▒ │ Trong hàng: 8.214                │
│ VIP      804    90   306   1.200  ██▒░ │ Cho vào: 300/phút  [Điều chỉnh]  │
│ Thường   530   112 1.858   2.500  █▒░░ │ Đã vào: 5.102                    │
├────────────────────────────────────────┴──────────────────────────────────┤
│ Thanh toán theo cổng: VNPay 64% · MoMo 36%   Mã giảm giá: MUADONG 212 lượt│
└───────────────────────────────────────────────────────────────────────────┘
```

**Sự kiện** — danh sách với trạng thái (`draft`, `published`, `ended`, `cancelled` — vòng đời theo 01). Tạo/sửa: tên (vi, en tuỳ chọn), slug (tự sinh không dấu, sửa được trước publish), danh mục, ảnh bìa (cắt 16:9) + ảnh OG 1200×630, mô tả (rich text: heading, list, link, ảnh; sanitize phía server), địa điểm, quy định, FAQ, thời gian giữ chỗ (mặc định 10 phút, §5.3 spec nền), phí dịch vụ. **Xem trước** bằng link preview có token (render trang web thật với dữ liệu draft, `noindex`). Tab **Xuất bản**: checklist bắt buộc (có ≥ 1 suất, mỗi suất có loại vé, sơ đồ có ghế đều được gán hạng, có ảnh OG, giờ mở bán hợp lệ) → nút Publish / Unpublish / Lên lịch publish.

**Suất diễn** — bảng suất: ngày giờ bắt đầu/kết thúc, địa điểm (sao chép layout venue thành `show_seat` khi tạo — 01), trạng thái bán, mở/đóng bán, hoãn/huỷ suất (cảnh báo tác động tới vé đã bán, chuyển sang luồng hoàn tiền P3).

**Loại vé** — tên, giá (VND nguyên, input có phân cách nghìn), sức chứa (GA), thời gian mở/đóng bán, giới hạn tối thiểu/tối đa mỗi đơn, giới hạn mỗi tài khoản, màu hiển thị trên sơ đồ, thứ tự, ẩn/hiện. Không cho sửa giá/xoá khi đã có vé bán (01 quyết định; UI disable và giải thích).

**Trình soạn sơ đồ ghế** — hai chế độ:
1. **Layout (theo venue, `venue.write`):** tạo khu (section), hàng, ghế với toạ độ. Cách nhập:
   - **Import CSV:** cột `section,row,number,label,x,y,type` (`type`: `standard|wheelchair|companion|aisle_gap`); xem trước, báo lỗi theo dòng (trùng nhãn, toạ độ chồng) trước khi lưu.
   - **Bộ sinh lưới:** số hàng, ghế/hàng, nhãn hàng (A–Z bỏ I, O; hoặc số), đánh số trái→phải / phải→trái / **lẻ một bên, chẵn một bên** (phổ biến ở nhà hát VN), khoảng cách, độ cong (cho khán phòng vòng cung), góc xoay khối.
   - Công cụ: chọn, kéo di chuyển, xoá, chèn lối đi, đánh lại số một hàng, undo/redo (Ctrl+Z), đặt sân khấu/nhãn.
   - Lưu thành **phiên bản layout**; suất đã tạo giữ bản sao của phiên bản cũ (01).
2. **Gán giá & khoá (theo suất, `seatmap.assign`):** chọn ghế bằng **lasso** (kéo vẽ vùng tự do), hình chữ nhật (Shift+kéo), click hàng (chọn cả hàng), Ctrl/Cmd+click cộng/trừ; sau đó "Gán hạng → VIP" hoặc "Khoá ghế" (lý do: `camera`, `kỹ thuật`, `vé mời`, `ban tổ chức`, khác) / "Mở khoá". Chỉ áp được cho ghế `available`/`blocked`; ghế `held`/`sold` bị bỏ qua và báo số lượng. Thanh tổng hợp đếm ghế theo hạng và doanh thu tối đa dự kiến. Thay đổi gửi theo lô (`PATCH` nhiều ghế, 01) có kiểm `version` để tránh ghi đè giữa hai người sửa.

```
┌────────────────────────────────────────────────────────────────────────────┐
│ Nhà hát Hoà Bình › Suất 20/12 19:30 › Sơ đồ & giá       [Layout|Gán giá]   │
├───────────────┬────────────────────────────────────────────┬───────────────┤
│ Công cụ       │                ┌── SÂN KHẤU ──┐            │ Hạng giá      │
│ ▸ Chọn   (V)  │                                            │ ■ VVIP  250   │
│ ◌ Lasso  (L)  │  A  ■ ■ ■ ■ ■ ■ ■ ■ ■ ■ ■ ■                │ ■ VIP 1.200   │
│ ▭ Vùng   (R)  │  B  ■ ■ ■ ■ ■ ■ ■ ■ ■ ■ ■ ■                │ ■ Thường 2.500│
│ ═ Cả hàng     │  C  ■ ■ ■ ╭─────────╮ ■ ■ ■                │ ░ Chưa gán  0 │
│ ✋ Pan  (Space)│  D  ■ ■ ■ │▪ ▪ ▪ ▪ ▪│ ■ ■ ■  ← lasso       │ ⊘ Khoá     50 │
│               │  E  ■ ■ ■ ╰─────────╯ ■ ■ ■                │───────────────│
│ Nhập          │  F  ⊘ ⊘ ■ ■ ■ ■ ■ ■ ■ ■ ⊘ ⊘                │ Đang chọn: 15 │
│ [Import CSV]  │  ...                                       │ [Gán hạng ▾]  │
│ [Sinh lưới]   │                                            │ [Khoá ghế]    │
│               │                                  [+][−][⤢] │ [Mở khoá]     │
│ ↶ Undo ↷ Redo │                                            │───────────────│
│               │                                            │ Doanh thu tối │
│               │ Bỏ qua: 3 ghế đã bán trong vùng chọn       │ đa: 4,9 tỷ ₫  │
├───────────────┴────────────────────────────────────────────┴───────────────┤
│ Phiên bản 7 · Lưu lúc 14:10 bởi Lan     [Huỷ thay đổi]  [Lưu (15 thay đổi)] │
└────────────────────────────────────────────────────────────────────────────┘
```
Hiệu năng editor: canvas (Konva hoặc PixiJS) thay vì SVG để chịu 20.000+ ghế với lasso mượt; web người mua vẫn dùng SVG (§1.3). Logic hình học (lasso point-in-polygon, sinh lưới, đánh số) đặt trong `packages/domain` để test thuần.

**Phòng chờ (tab sự kiện, P2, `waiting_room.control`)** — công tắc bật/tắt phòng chờ của sự kiện (2026-11-29, GO-API-75, API `06` §7.7; thay bản thiết kế cũ có giờ mở hàng chờ trước, slider, tạm dừng, thông điệp):
- **Công tắc** `button[role=switch][aria-checked]` "Phòng chờ: Đang bật / Đang tắt". Bật và tắt đều hỏi xác nhận trong trang (không dùng `window.confirm`): "Bật phòng chờ? Mọi khách mua vé sự kiện này phải xếp hàng." / "Tắt phòng chờ? Khách vào thẳng trang mua vé; người đang xếp hàng được vào mua ngay." Sự kiện chưa xuất bản hay đang nháp: "Sự kiện phải được xuất bản hoặc đang bán để bật phòng chờ." (`409 EVENT_NOT_SELLABLE`). `409 GATE_SWITCHING` (bật/tắt ở nơi khác): thông báo "Tải lại trang rồi thử lại" và tải lại tab. Phòng chờ không có giờ kết thúc.
- **Cài đặt** (chỉ khi bật): Số người mua cùng lúc (`maxActive`, trống = tốc độ × 300), Tốc độ vào (người/giây, 1–2000), Burst, Thời gian được mua (phút, 1–1440, áp dụng cho người vào từ lúc lưu). Chỉ gửi các trường đổi, qua PATCH session. Đổi tốc độ quá 50% thì hỏi lại trong trang và gửi lại kèm `confirm: true`.
- **Số liệu trực tiếp** (làm mới mỗi 3 giây, nối tiếp nhau không chồng lượt, dừng khi tab ẩn hoặc rời trang): ba dòng "Đang chờ: N", "Đang mua: X / max" (X = `activeAdmissions + carried`), "qua phòng chờ: A · vào trước khi bật: C" (C = carried: người đã có đơn từ trước khi bật). Redis không đọc được (`live.unavailable`): công tắc vẫn hiện và dùng được, thay ba dòng bằng "Không đọc được số liệu trực tiếp."
- Thẻ Tổng quan hiện "Phòng chờ: Đang bật/Đang tắt" cùng số liệu. Cảnh báo bán sớm (GO-API-58) chỉ hiện khi giờ mở của cổng còn ở tương lai.
- Mọi thay đổi có xác nhận và audit (`WR_GATE_OFF`, v.v.).

**Mã giảm giá** — chiến dịch & mã (đơn lẻ hoặc sinh hàng loạt), loại giảm (%/số tiền, trần), phạm vi (sự kiện/suất/loại vé), hiệu lực, tổng lượt, lượt/khách, điều kiện tối thiểu; thống kê lượt dùng. Quy tắc nghiệp vụ ở 02 (cơ bản P1, nâng cao P3).

**Bản Go, backoffice (GO-API-59/62):**
- **Ngừng bán:** trên trang sự kiện, nút "Ngừng bán (hết vé)" (khi `ON_SALE`, có hộp xác nhận ngay trong trang) và "Mở bán lại" (khi `SOLD_OUT` do ngừng). Tab Tổng quan hiện "Đã ngừng bán lúc …".
- **Email đã gửi** (`#/emails`, `#/emails/{id}`, mục menu "Email đã gửi", link ở Tổng quan): danh sách mail vé, gồm trạng thái `QUEUED|SENT|LOGGED|FAILED`, số lần thử, `last_error`; chi tiết một mail; nút gửi lại. API: `GET /v1/admin/emails`, `GET /v1/admin/emails/{id}`, `POST /v1/admin/emails/{id}/resend`. Gửi lại chỉ cho đơn `PAID` hoặc `FULFILLED` (đơn `PARTIALLY_REFUNDED`, `REFUNDED`, `CANCELLED`... → `409 ORDER_NOT_PAID`) và tạo một job mới. Mail đang `QUEUED` thì `409 EMAIL_QUEUED` (hai chuỗi job có thể gửi đôi), nút "Gửi lại" bị vô hiệu.

**Đơn hàng** — tìm theo mã đơn, email, SĐT (khớp chính xác), mã vé; lọc theo sự kiện, suất, trạng thái, cổng, khoảng ngày. Chi tiết: lịch sử trạng thái (`order_status_history`), các `payment_attempt` (cổng, mã giao dịch cổng, kết quả, thời điểm IPN), danh sách vé (trạng thái, lần soát), khách hàng (PII che nếu thiếu `order.read_pii`), ghi chú nội bộ. Hành động: **Gửi lại vé** (email/SMS, 03), **Hoàn tiền** toàn phần/một phần (P3, 02 — form chọn vé, lý do, số tiền; tạo yêu cầu chờ duyệt), đánh dấu sự cố đối soát.

**Khách hàng** — tìm theo email/SĐT; hồ sơ, đơn hàng, vé, lịch sử đồng ý, phiên đăng nhập (thu hồi được); `/privacy-requests` hàng đợi yêu cầu xoá dữ liệu với hạn xử lý (§4.7).

**Soát vé** — `/checkin/devices`: thiết bị đã ghép, nhân viên, cổng, lần đồng bộ cuối, số lượt quét chưa đồng bộ, thu hồi thiết bị, tạo mã ghép (QR). `/checkin/live`: theo suất — đã vào / tổng vé, theo cổng (lượt/phút), số lần quét trùng bị từ chối, vé không hợp lệ, thiết bị mất kết nối. Dữ liệu và API thuộc 03; admin chỉ là UI.

**Báo cáo** — xem §6. Bộ lọc sự kiện/suất/khoảng ngày; bảng + biểu đồ; nút "Xuất CSV" (P3) → `/reports/exports` liệt kê file, trạng thái, link tải (hết hạn 15 phút).

**Nhân viên & vai trò** — mời, khoá/mở, reset 2FA, gán vai trò (có scope sự kiện), xem phiên; vai trò tuỳ chỉnh: ma trận checkbox quyền (chỉ Owner).

**Audit log** — bảng: thời điểm, người thực hiện (staff/system), hành động (`order.refund.requested`…), đối tượng (link), IP, diff trước/sau (JSON, trường PII che). Lọc theo người, loại đối tượng, ID, khoảng ngày. Chỉ đọc; nguồn bảng `audit_log` (05).

---

## 6. Module `reporting`

### 6.1 Định nghĩa chỉ số
Tất cả là số nguyên VND (D12); ngày tính theo `Asia/Ho_Chi_Minh`; ghi nhận theo thời điểm **`paid_at`** (không phải lúc tạo đơn).

| Chỉ số | Định nghĩa |
|---|---|
| `gross_sales` | Σ giá niêm yết các `order_item` của đơn đã `PAID`/`FULFILLED`/`*REFUNDED` (trước giảm giá, chưa gồm phí dịch vụ) |
| `discount_total` | Σ giảm giá từ mã |
| `service_fee_total` | Σ phí dịch vụ thu từ người mua |
| `collected` | Số tiền khách trả = gross − discount + service_fee |
| `gateway_fee` | Phí cổng thanh toán (theo biểu phí cấu hình/đối soát — 02) |
| `refund_total` | Σ hoàn tiền đã thành công (ghi theo `refunded_at`) |
| `net_sales` | collected − gateway_fee − refund_total |
| `tickets_sold` | Số vé phát hành từ đơn đã thanh toán, trừ vé `VOID` do hoàn; nhóm theo ngày / loại vé / suất / kênh |
| `channel` | `web` / `admin_comp` (vé mời) / UTM source (§3.4) |
| `promo_usage` | Theo mã: số đơn, số vé, tổng giảm, doanh thu mang lại |
| `conversion` | đơn `PAID` / đơn tạo (hold) trong khoảng |
| `checkin_rate` | vé `CHECKED_IN` / vé hợp lệ của suất; theo cổng, theo 5 phút |

### 6.2 Read-model
Theo spec nền §3 ("reporting đọc trực tiếp read-only qua các view SQL"):
- **Lớp 1 — view thường** (schema `reporting`, quyền read-only): `rpt_order_fact` (một dòng/đơn: sự kiện, suất, trạng thái, `paid_at`, gross, discount, fee, collected, cổng, promo, channel), `rpt_item_fact` (một dòng/vé), `rpt_refund_fact`, `rpt_checkin_fact`. Đây là hợp đồng giữa reporting và 02/03: các module đó đổi bảng thì phải giữ view.
- **Lớp 2 — materialized view**, refresh `CONCURRENTLY` bởi cron worker **mỗi 60 giây** (khoá advisory để không chạy chồng):
  - `mv_sales_minute` (sự kiện, suất, loại vé, phút) — **chỉ 48 giờ gần nhất** để refresh rẻ;
  - `mv_sales_daily` (sự kiện, suất, loại vé, kênh, ngày) — refresh 5 phút; ngày đã đóng (> 2 ngày) được đóng băng vào bảng `rpt_sales_daily_closed` bằng job hằng đêm, MV chỉ tính phần mở;
  - `mv_promo_usage`, `mv_checkin_5min` (refresh 30 giây khi có suất đang diễn ra).
  - Mỗi MV có unique index (bắt buộc cho `CONCURRENTLY`) và bảng `rpt_refresh_state(view, refreshed_at, duration_ms)` để UI hiện "Cập nhật lúc…".
- **Số tồn kho realtime** trên dashboard không lấy từ MV mà gọi service public của inventory (`sold_count`, `held_count`, `capacity` — 01), vốn đã chính xác và rẻ.
- Chạy truy vấn báo cáo trên **read replica** của RDS khi có (P2); MV refresh vẫn chạy trên primary.
- Không dùng bộ đếm Redis cho số liệu tiền (D3: Redis không là nguồn sự thật). Nếu P2 load test cho thấy refresh 60 giây quá nặng → chuyển `mv_sales_minute` sang bảng tổng hợp cập nhật **tăng dần** bởi consumer outbox `order.paid` / `refund.succeeded` (idempotent theo `event_id`).

### 6.3 Xuất dữ liệu (P3 theo spec nền; xem đề xuất §9)
- `POST /v1/admin/reports/exports` → job BullMQ → truy vấn view lớp 1 (stream theo cursor) → CSV **UTF-8 có BOM** (Excel hiển thị tiếng Việt đúng), dấu phân cách `,`, tiền là số nguyên không định dạng, thời gian ISO `+07:00` → S3 (SSE-KMS, lifecycle xoá sau 7 ngày) → URL ký sẵn 15 phút.
- Loại: `orders`, `order_items` (danh sách người tham dự), `sales_daily`, `promo_usage`, `checkins`, `refunds`. Cột PII chỉ có khi người xuất có `order.read_pii`. Mỗi lần tạo và tải đều ghi audit. Giới hạn 1 triệu dòng/file.

---

## 7. API thuộc identity / reporting / admin aggregation

Quy ước §6 spec nền. Phân trang danh sách: `?cursor=&limit=` (mặc định 20, tối đa 100) → `{ items: [...], nextCursor: string | null }`. Tiền là `integer` (VND).

### 7.1 Auth người mua
| Method | Path | Request | Response |
|---|---|---|---|
| POST | `/v1/auth/otp/request` | `{ channel: 'email'\|'sms', destination, purpose: 'login', captchaToken? }` | `202 { challengeId, destinationMasked, expiresAt, resendAfterSec }` |
| POST | `/v1/auth/otp/verify` | `{ challengeId, code }` | `200 { accessToken, expiresIn, customer, isNewCustomer }` + `Set-Cookie: dt_rt` |
| POST | `/v1/auth/password/login` | `{ username, password }` | như `otp/verify` (`isNewCustomer: false`) + `Set-Cookie: dt_rt`; cùng kiểm same-site/JSON |
| GET | `/v1/auth/google/start` | `?next=/e/abc` | `302` tới Google |
| GET | `/v1/auth/google/callback` | `?code&state` | `302` về web `next` + cookie |
| POST | `/v1/auth/refresh` | cookie `dt_rt` | `200 { accessToken, expiresIn }` + cookie mới |
| POST | `/v1/auth/logout` | `{ all?: boolean }` | `204` |
| GET | `/v1/.well-known/jwks.json` | — | JWKS |

### 7.2 Người mua (`/v1/me`)
| Method | Path | Request | Response |
|---|---|---|---|
| GET | `/v1/me` | — | `{ id, email, emailVerified, loginEmail, phone, phoneVerified, fullName, dateOfBirth, gender, locale, status, username, hasPassword, profileComplete }` (`email` = email liên hệ hoặc email đăng nhập, xem §4.6; không bao giờ trả mật khẩu) |
| PATCH | `/v1/me` | `{ fullName?, email?, emailIfUnset?, dateOfBirth?, gender? }` | `Customer` (`locale` và `hasGoogle` chưa làm: chưa có trong `GET`/`PATCH`) |
| PUT | `/v1/me/account` | `{ username, password, fullName, email?, dateOfBirth?, gender? }` | `200` hồ sơ; **một lần** cho mỗi tài khoản |
| PUT | `/v1/me/password` | `{ currentPassword?, newPassword }` | `204` |
| POST | `/v1/me/contact/challenge` | `{ channel, destination, purpose: 'verify_phone'\|'change_contact' }` | `{ challengeId, ... }` |
| POST | `/v1/me/contact/confirm` | `{ challengeId, code }` | `Customer` (lỗi `PHONE_IN_USE`/`EMAIL_IN_USE`) |
| DELETE | `/v1/me/google` | — | `204` (chặn nếu là phương thức đăng nhập duy nhất) |
| GET | `/v1/me/sessions` | — | `{ items: [{ id, userAgent, ipMasked, lastUsedAt, current }] }` |
| DELETE | `/v1/me/sessions/{id}` | — | `204` |
| GET | `/v1/me/consents` | — | `{ policyVersion, items: [{ purpose, granted, updatedAt }] }` |
| PUT | `/v1/me/consents` | `{ items: [{ purpose, granted }], source }` | như GET |
| POST | `/v1/me/deletion-requests` | `{ challengeId, code, reason? }` | `201 { id, status, dueAt }` |
| GET | `/v1/me/deletion-requests/current` | — | `{ id, status, reasonRejected?, dueAt } \| 404` |
| POST | `/v1/me/deletion-requests/{id}/cancel` | — | `200` |

**`POST /v1/auth/password/login` (2026-11-29).** Lỗi: `401 INVALID_CREDENTIALS` (một thông điệp, cùng body cho tên lạ, sai định dạng, sai mật khẩu, khoá, `deletion_pending`, chưa có mật khẩu, mật khẩu rỗng; mỗi trường hợp đều chạy đúng một lần argon2id, tên lạ chạy trên dummy hash, nên thời gian không phân biệt được; mật khẩu dài hơn 256 byte bị từ chối cùng body sau limiter, trước khi băm); `429 RATE_LIMITED {retryAfter}` + `Retry-After` (xem dưới); `503 SERVICE_UNAVAILABLE` + `Retry-After` (Redis lỗi, fail closed, hoặc pool argon2 bận). Mỗi lượt đếm là thất bại ngay khi được nhận (song song không vượt giới hạn) và được hoàn lại nếu lỗi không phải sai mật khẩu (pool bận, lỗi DB); thành công xoá bộ đếm tên và bỏ lượt khỏi cửa sổ IP.

**Giới hạn (Redis, cửa sổ trượt 15 phút):** 5 thất bại cho mỗi tên đăng nhập (khoá HMAC của tên đã chuẩn hoá, dùng chung mọi cách viết và mọi IP), 20 cho mỗi IP (IPv6 theo /64). Lượt thứ 6 bị 429 kể cả khi đúng mật khẩu, trước mọi việc băm. `currentPassword` sai ở `PUT /v1/me/password` dùng chung bộ đếm tên đăng nhập, nên 5 lần sai cũng chặn đăng nhập mật khẩu 15 phút (OTP vẫn dùng được).

**Băm argon2id:** `m=19456 KiB (19 MiB), t=2, p=1`, salt ngẫu nhiên, khoá 32 byte, `v=19`. Khi kiểm, tham số đọc từ hash đã lưu nhưng bị chặn `m ≤ 65536, t ≤ 4, p ≤ 4`, salt 8–64 byte, khoá 16–64 byte (PHC lạ hoặc quá cỡ → coi là hỏng, ghi ERROR, trả 401 như sai mật khẩu). **Pool đồng thời:** semaphore `2 × GOMAXPROCS` chỗ cho mọi lần băm hoặc kiểm (đăng nhập, đặt/đổi mật khẩu), lấy sau limiter nên đường 429 không băm; chờ tối đa 2 giây (hoặc tới khi ctx huỷ), hết thì `503 SERVICE_UNAVAILABLE`. Dummy hash tính một lần ở `New`.

**Chính sách mật khẩu:** 8–72 ký tự (rune), UTF-8 hợp lệ, có ít nhất một chữ cái (mọi chữ cái Unicode) và một chữ số, không có ký tự điều khiển nào (mọi C0/C1 bị từ chối, `platform.PlainText`), không trùng tên đăng nhập (không phân biệt hoa thường), không trùng SĐT (dạng E.164 không dấu `+`, hoặc `0xxx`). Vi phạm → `400 VALIDATION_FAILED` với `details.fields.password`.

**Quy tắc `/v1/me` (2026-11-29).** Đọc từng khoá của body (thiếu khác `null` khác có giá trị); khoá lạ → 400; mọi lỗi được gom và trả cùng lúc: `400 VALIDATION_FAILED` với `details.fields.<tên>`.
- **`PATCH /v1/me`:** `fullName`, `email`, `emailIfUnset`, `dateOfBirth`, `gender`. `email` ghi vào `contact_email` (không bao giờ vào `email` đăng nhập, không đụng `email_verified_at`, không unique, không có `EMAIL_TAKEN`); `null` hoặc `""` xoá `email`, `dateOfBirth`, `gender`; `fullName` không xoá được. `emailIfUnset` chỉ đặt khi `contact_email` còn trống (`COALESCE(contact_email, $n)` trong cùng UPDATE, nên email vừa lưu ở tab khác không bị đè; email đăng nhập đơn thuần không tính là đã có); dùng chung với `email` → 400. `username` và `password` → 400 trên trường đó; thân rỗng → 400. Access token của session đã bị thu hồi (đăng xuất, đổi hoặc đặt lại mật khẩu ở nơi khác) → `401 UNAUTHENTICATED`, không đợi hết 15 phút. Ngày sinh: tuổi 13–120 theo ngày ở Việt Nam (UTC+7).
- **`PUT /v1/me/account`:** đủ trường như trên; trường tuỳ chọn `null` hoặc `""` coi như không gửi. Access token của session đã bị thu hồi → `401 UNAUTHENTICATED` (như `PATCH /v1/me`). Đã có `username` → `409 ACCOUNT_ALREADY_SET`; tên đã dùng (citext, không phân biệt hoa thường) → `409 USERNAME_TAKEN`, tối đa 30 lần mỗi giờ cho mỗi khách (cửa sổ trượt Redis, chỉ đếm câu trả lời `USERNAME_TAKEN`); quá mức → `429 RATE_LIMITED {retryAfter}` + `Retry-After` trước khi tra cứu, Redis lỗi → 503; pool argon2 bận → 503. Băm ngoài giao dịch; trong giao dịch khoá hàng `customer` rồi kiểm lại, một UPDATE ghi `username`, `password_hash`, `password_set_at`, thông tin và `profile_completed_at = COALESCE(profile_completed_at, now())`. Hai tab cùng khách → một 200 một `ACCOUNT_ALREADY_SET`; hai khách cùng tên → một 200 một `USERNAME_TAKEN`.
- **`PUT /v1/me/password`:** session hiện tại lấy từ claim `sid` và phải còn sống, không thì `401 UNAUTHENTICATED`. Kiểm chính sách mật khẩu mới trước. Tài khoản đã có mật khẩu phải gửi `currentPassword`, trừ ngoại lệ đặt lại sau OTP (§4.3). `currentPassword` sai → `400 VALIDATION_FAILED` trên `currentPassword` (tính một thất bại); chạm giới hạn → `429 RATE_LIMITED` + `Retry-After`; pool bận → 503 (không tính thất bại). Trong giao dịch: khoá hàng `customer`, kiểm lại session chưa bị thu hồi (không thì 401), ghi hash và `password_set_at`, thu hồi mọi session ngoài họ hiện tại (§4.2). Mật khẩu đầu tiên của tài khoản chưa có thì không cần `currentPassword`.

Consent của khách chưa đăng nhập (banner cookie) chỉ lưu cookie; đăng nhập sau đó client gửi `PUT /v1/me/consents` với `source: 'cookie_banner'`.

### 7.3 Auth nhân viên
| Method | Path | Request | Response |
|---|---|---|---|
| POST | `/v1/admin/auth/login` | `{ email, password, captchaToken? }` | `200 { mfaToken, next: 'totp'\|'enroll' }` (mfaToken sống 5 phút) |
| POST | `/v1/admin/auth/totp/enroll` | `{ mfaToken }` | `{ otpauthUri, secretBase32 }` |
| POST | `/v1/admin/auth/totp/verify` | `{ mfaToken, code }` hoặc `{ mfaToken, recoveryCode }` | `{ accessToken, expiresIn, recoveryCodes? }` + cookie `dt_srt` |
| POST | `/v1/admin/auth/step-up` | `{ code }` | `204` (cập nhật `step_up_at`) |
| POST | `/v1/admin/auth/refresh` | cookie | `{ accessToken, expiresIn }` |
| POST | `/v1/admin/auth/logout` | — | `204` |
| POST | `/v1/admin/auth/invite/accept` | `{ inviteToken, password }` | `{ mfaToken, next: 'enroll' }` |
| GET | `/v1/admin/me` | — | `{ staff, permissions: string[], scopedPermissions: { [eventId]: string[] } }` |

### 7.4 Quản trị identity
| Method | Path | Quyền | Ghi chú |
|---|---|---|---|
| GET | `/v1/admin/staff` | `staff.manage` | `?q&status&cursor` |
| POST | `/v1/admin/staff/invitations` | `staff.manage` | `{ email, fullName, roles: [{ roleId, eventId? }] }` |
| PATCH | `/v1/admin/staff/{id}` | `staff.manage` | `{ fullName?, status? }` |
| PUT | `/v1/admin/staff/{id}/roles` | `staff.manage` (+ step-up) | `{ roles: [{ roleId, eventId? }] }` |
| POST | `/v1/admin/staff/{id}/reset-2fa` | `staff.manage` (+ step-up) | |
| DELETE | `/v1/admin/staff/{id}/sessions` | `staff.manage` | thu hồi mọi phiên |
| GET | `/v1/admin/roles` · `/v1/admin/permissions` | `staff.manage` | |
| POST/PATCH/DELETE | `/v1/admin/roles[/{id}]` | `role.manage` | `{ key, name, permissions: string[] }`; không sửa `is_system` |
| GET | `/v1/admin/customers` | `customer.read` | `?email=&phone=` khớp chính xác, hoặc `?q=` tên (cần `order.read_pii`) |
| GET | `/v1/admin/customers/{id}` | `customer.read` | hồ sơ + tóm tắt đơn/vé + consents |
| DELETE | `/v1/admin/customers/{id}/sessions` | `customer.read` | |
| GET | `/v1/admin/privacy-requests` | `customer.privacy_process` | `?status&cursor` |
| POST | `/v1/admin/privacy-requests/{id}/decision` | `customer.privacy_process` (+ step-up) | `{ action: 'approve'\|'reject'\|'defer', reason? }` |
| GET | `/v1/admin/audit-logs` | `audit.read` | `?actorId&entityType&entityId&action&from&to&cursor` → `{ items: [{ id, at, actor, action, entityType, entityId, ip, diff }] }` |

### 7.5 Reporting & dashboard
| Method | Path | Quyền | Response |
|---|---|---|---|
| GET | `/v1/admin/dashboard/live` | `dashboard.view` | `?eventId&showId` → `{ asOf, refreshedAt, kpis: { grossSales, netSales?, ticketsSold, activeHolds, holdToPaidRate }, salesPerMinute: [{ t, tickets, gross }], inventory: [{ ticketTypeId, name, sold, held, available, capacity }], waitingRoom?: { status, queued, admittedPerMinute, admitted }, byProvider: [...], topPromos: [...] }` |
| GET | `/v1/admin/reports/sales` | `report.sales` | `?eventId&showId&from&to&groupBy=day\|ticketType\|channel\|provider` → `{ refreshedAt, totals: {...}, rows: [{ key, grossSales, discountTotal, serviceFeeTotal, collected, gatewayFee?, refundTotal, netSales?, ticketsSold, orders }] }` (trường tài chính chỉ khi có `report.finance`) |
| GET | `/v1/admin/reports/promotions` | `report.sales` | `?eventId&from&to` → `{ rows: [{ code, orders, tickets, discountTotal, collected }] }` |
| GET | `/v1/admin/reports/checkin` | `checkin.dashboard` | `?showId` → `{ totalValid, checkedIn, rate, byGate: [...], by5Min: [...] }` |
| POST | `/v1/admin/reports/exports` | `report.export` | `{ type, filters: { eventId?, showId?, from?, to? }, includePii?: boolean }` + `Idempotency-Key` → `202 { exportId }` |
| GET | `/v1/admin/reports/exports` · `/{id}` | `report.export` | `{ id, type, status: 'queued'\|'running'\|'done'\|'failed', rowCount?, downloadUrl?, expiresAt? }` |

Admin aggregation khác (danh sách sự kiện, đơn hàng, thiết bị…) dùng endpoint `/v1/admin/*` của 01/02/03; module `admin` chỉ ghép dữ liệu cho dashboard ở trên — không lặp API.

### 7.6 Nội bộ web
| Method | Path | Ghi chú |
|---|---|---|
| POST | `https://{web}/api/revalidate` | `{ tags: string[] }`, header `X-Revalidate-Signature: sha256=…`, `X-Revalidate-Timestamp` (từ chối nếu lệch > 5 phút). Chỉ worker gọi. |

---

## 8. Chiến lược kiểm thử frontend

| Tầng | Công cụ | Nội dung | Khi chạy |
|---|---|---|---|
| Unit | Vitest | `packages/domain` (định dạng tiền/ngày, hình học sơ đồ: lasso, sinh lưới, đánh số lẻ/chẵn), hàm map lỗi, tính đếm ngược với lệch đồng hồ, single-flight refresh | mọi PR |
| Component | Vitest + Testing Library + MSW (handler sinh kiểu từ OpenAPI) | bộ chọn vé, bottom sheet ghế, form checkout (validation, áp mã lỗi), trang kết quả (mọi trạng thái đơn bằng fake timers), banner consent (không nạp script trước khi đồng ý), RBAC ẩn/hiện nút | mọi PR |
| Contract | `tsc` trên client sinh tự động + kiểm tra diff generator | FE gãy build khi contracts đổi | mọi PR |
| E2E | Playwright (Chromium + WebKit, viewport iPhone 13 và desktop) | xem §8.1 | PR: với fake provider; hằng đêm: sandbox thật trên staging |
| Visual regression | Playwright `toHaveScreenshot` | sơ đồ ghế (người mua và editor admin) | mọi PR chạm `seatmap/*` |
| A11y | `@axe-core/playwright` | mọi trang trong E2E, 0 lỗi `serious`/`critical` | mọi PR |
| Hiệu năng | Lighthouse CI | ngân sách §2.2 trên trang chủ, sự kiện, chọn ghế (fixture 5.000 ghế) | mọi PR vào `main` |

### 8.1 Kịch bản E2E bắt buộc
1. **Mua vé GA trọn luồng:** trang chủ → sự kiện → chọn 2 vé → đăng nhập OTP (môi trường test: identity có `OTP_TEST_MODE` trả mã qua endpoint chỉ bật ở `test`/`staging`, hoặc đọc từ mailbox MailHog/SES sandbox) → checkout áp mã → thanh toán → trang kết quả `FULFILLED` → "Vé của tôi" có 2 QR → tải PDF.
2. **Mua vé có ghế:** chọn 2 ghế bằng chạm trên mobile viewport, chạy song song một context khác lấy trước một ghế → nhận `SEAT_UNAVAILABLE`, ghế bị bỏ chọn, chọn ghế khác thành công.
3. **Best-available**, **hết giờ giữ chỗ** (staging cấu hình hold 30 giây cho sự kiện test → modal hết hạn), **huỷ thanh toán ở cổng** → trạng thái `CANCELLED` và thử lại.
4. **Phòng chờ (P2):** vào hàng, được cho vào, admission token hết hạn → quay lại hàng.
5. **Admin:** đăng nhập + TOTP (secret seed cố định, sinh mã bằng `otplib`) → tạo sự kiện → sinh lưới sơ đồ → lasso gán hạng → publish → trang web hiển thị sự kiện sau revalidate (≤ 60 giây) → dashboard thấy đơn từ kịch bản 1.
6. **RBAC:** Gate Staff / Finance không thấy menu và nhận 403 khi gọi trực tiếp.

**Thanh toán:** trên PR dùng `FakePaymentProvider` (bật bằng cấu hình ở môi trường `test`, implement interface `PaymentProvider` của 02) với trang "cổng giả" có nút Thành công/Thất bại/Huỷ/IPN trễ. Hằng đêm trên staging chạy kịch bản 1–3 với **VNPay sandbox** (thẻ test NCB) và **MoMo test environment**; lỗi sandbox không chặn release nhưng tạo cảnh báo.

**Visual regression sơ đồ ghế:** fixture cố định (nhà hát 1.200 ghế, sân vận động 15.000 ghế dạng khu), font tự host, tắt animation, kích thước 390×844 và 1440×900; chụp các trạng thái: toàn cảnh, zoom vào khu, đang chọn 4 ghế, có ghế khoá/đã bán, chế độ tương phản cao; ngưỡng `maxDiffPixelRatio: 0.001`. Ảnh baseline lưu trong repo, cập nhật qua PR có review.

---

## 9. Giai đoạn

| Hạng mục | P0 | P1 | P2 | P3 |
|---|---|---|---|---|
| identity: OTP email/SMS, Google, phiên, staff + TOTP, RBAC hệ thống | ✓ | | | |
| Khung admin (đăng nhập, layout, staff & roles, audit log viewer) | ✓ | | | |
| Web: trang chủ, tìm kiếm, sự kiện, chọn vé GA/ghế, checkout, kết quả, Vé của tôi, tài khoản, consent, SEO, vi/en | | ✓ | | |
| Admin: sự kiện, suất, loại vé, editor sơ đồ, mã giảm giá cơ bản, đơn hàng (gửi lại vé), khách hàng, thiết bị/live soát vé, dashboard + báo cáo doanh thu cơ bản | | ✓ | | |
| Yêu cầu xoá dữ liệu (pháp lý bắt buộc) | | ✓ | | |
| Phòng chờ (web + admin), Turnstile, vai trò có scope sự kiện | | | ✓ | |
| Hoàn tiền (UI maker-checker), mã giảm giá nâng cao, ZaloPay, báo cáo nâng cao (`report.finance`, kênh), xuất CSV, vai trò tuỳ chỉnh | | | | ✓ |

---

## Đề xuất thay đổi spec nền

1. **Mâu thuẫn giai đoạn chuyển nhượng vé:** §1 "Không làm" ghi chuyển nhượng ở "giai đoạn 2", §7 xếp vào P3. Đề xuất sửa §1 thành "P3" cho khớp.
2. **Xuất CSV danh sách đơn/người tham dự cơ bản ở P1** (không đợi P3): ban tổ chức cần danh sách dự phòng ở cổng và đối soát thủ công khi bán sự kiện thật đầu tiên. Xuất nâng cao (nhiều loại, lịch, tài chính) giữ ở P3.
3. **Turnstile cho OTP SMS từ P1** (không đợi P2): endpoint gửi OTP SMS là mục tiêu SMS pumping ngay khi lên production, chi phí trực tiếp; P2 chỉ mở rộng Turnstile sang phòng chờ/giữ chỗ.
4. **Bổ sung vào §6:** quy ước phân trang cursor (`?cursor&limit` → `{ items, nextCursor }`), quy ước cookie refresh cho nhân viên (hiện §6 chỉ nói người mua dùng refresh cookie), và JWT ký EdDSA với JWKS.
5. **Làm rõ D11:** bắt buộc đăng nhập trước khi giữ chỗ (không có guest checkout) và bắt buộc SĐT đã xác minh trước checkout.
6. **§4 quan hệ `staff_user *─* role` nên có scope theo sự kiện** (`staff_role_assignment.event_id`) để thuê Event Manager/Gate Staff cho từng sự kiện mà không lộ dữ liệu sự kiện khác.
7. **Thêm bảng `consent_record`, `data_deletion_request` vào §4** như thực thể cốt lõi (tuân thủ NĐ 13 / Luật BVDLCN là ràng buộc §8, không phải tính năng tuỳ chọn); và ghi chú GA4/Meta Pixel là chuyển dữ liệu ra nước ngoài cần đưa vào đánh giá pháp lý cùng AWS Singapore.
8. **02 nên nhận trường `attribution` (UTM, referrer) và `channel` trên `order`** để báo cáo theo kênh; nếu không, chỉ số "vé bán theo kênh" ở §6 chỉ có `web`/`admin_comp`.
9. **Ghi rõ ISR dùng Redis làm shared cache cho Next.js trên ECS** (phù hợp D3 vì chỉ là cache) và Next.js web/admin chạy trên ECS Fargate sau CloudFront (D10 chưa nói rõ FE host ở đâu).
