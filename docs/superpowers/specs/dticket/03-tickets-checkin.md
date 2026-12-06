# dticket — 03. Vé điện tử, soát vé, thông báo

> Ngày: 2026-11-15 · Trạng thái: bản nháp chờ duyệt; đã triển khai một phần trên Go (ghi 2026-12-06), xem [`docs/system/`](../../../system/README.md), code thắng khi lệch
> Phạm vi: module `tickets`, `checkin`, `notifications`.
> Tài liệu nền: `../2026-11-15-dticket-design.md` (gọi tắt là **spec nền**). Khi mâu thuẫn, spec nền thắng; mọi đề xuất sửa spec nền nằm ở §11.
> Liên quan: `01-catalog-inventory.md` (show, ticket_type, show_seat, venue_section), `02-orders-payments.md` (order, order_item, refund, tên và payload chính xác của event `order.*`, `refund.*`).

---

## 1. Tóm tắt thiết kế

- Vé được phát hành bởi **outbox consumer** của `order.paid`, idempotent theo `order_item_id`. Mỗi vé có **mã ngắn** đọc được (thiết kế: `DT-7K3M-9QXA2`; bản Go: 10 ký tự, §2.2) và **QR ký Ed25519** (D7) xác thực offline.
- QR là **tĩnh** (không xoay) ở P1. Chống vé chụp màn hình vào hai lần bằng **khử trùng theo `ticket_id` ở thiết bị và server** (first-scan-wins), không phải bằng QR động. QR động là tuỳ chọn P3.
- App soát vé là PWA (D8): thiết bị được admin **enroll** gắn với một show + một cổng, tải toàn bộ danh sách vé của show vào IndexedDB trước giờ mở cửa, đồng bộ delta mỗi 5 giây khi có mạng, quét được khi mất mạng hoàn toàn.
- Thông báo đi qua BullMQ (D9) với ba kênh: email (SES), SMS brandname (eSMS/SpeedSMS, bọc sau interface), Zalo ZNS (tuỳ chọn). Template viết bằng **React Email** (TypeScript, D2).
- Chuyển nhượng vé: P3 (theo bảng giai đoạn §7 spec nền), vé cũ → `TRANSFERRED`, vé mới `version + 1`.

### Giai đoạn

| Hạng mục | Giai đoạn |
|---|---|
| Phát hành vé, mã ngắn, QR ký số, PDF, email xác nhận, "Vé của tôi" | P1 |
| PWA soát vé offline, enroll thiết bị, dashboard soát vé trực tiếp | P1 |
| SMS brandname (xác nhận đơn, nhắc D-1) | P1 (nếu brandname đã duyệt kịp), nếu không P2 |
| Re-entry (vào lại có quét ra), tra cứu theo SĐT | P2 |
| Chuyển nhượng vé, QR động, Apple/Google Wallet, Zalo ZNS, vé định danh | P3 |

---

> **Bản Go (GO-API-96…104): những gì đã dựng so với thiết kế gốc.** Tài liệu vận hành: [docs/system](../../../system/README.md) (modules, flows §17, data-model, operations) và [ops/runbooks/gate-day.md](../../../../ops/runbooks/gate-day.md).
>
> | Thiết kế gốc | Bản Go |
> |---|---|
> | §2.1 `ticket` | thêm `status`, `version`, `change_seq` (sequence `ticket_change_seq`), `void_reason`, `qr_payload`, `signing_kid`, `issued_at`, `checked_in_at`, `first_scan_id`, cột hiển thị (chủ, hạng, ghế, khu), `change_xid` (con trỏ sync). `UNIQUE (order_item_id) WHERE status IN ('VALID','CHECKED_IN')`. Lý do void: `REFUND`, `SHOW_CANCELLED`, `ADMIN`; `CHECKED_IN → VOID` chỉ cho `SHOW_CANCELLED` |
> | §2.5 "Vé của tôi" | `/tickets` (hai tab Sắp tới / Đã qua); QR vẽ SVG ở client; bản sao offline là **localStorage** `dt_my_tickets_v1` gắn `owner` = `sub` (không phải IndexedDB), chỉ tab Sắp tới; service worker chỉ cache shell. Người mua bị chặn vẫn xem được vé (ticketing không có blocklist). Snapshot của đơn đã có vé được giữ (chỉ bỏ email / tên sau 30 ngày) |
> | §3.1 payload | đúng như spec; chuỗi tối đa 202 ký tự (ghế 24 byte), không phải 200 |
> | §3.2 khoá | khoá từ env (`TICKET_SIGNING_KEYS`, `TICKET_SIGNING_ACTIVE_KID`), không KMS; bảng `ticket_signing_key` với `kid smallint` (kid > 32767 bị từ chối); mới có **verify** khoá `RETIRED`, chưa có job phát lại |
> | §4.1 bảng | `checkin_gate` dùng `allowed_zone_codes` (không phải `allowed_section_labels`) và `allowed_ticket_type_ids`; `checkin_device` thêm `created_by`, `last_sync_seq`; **không** có `direction_mode`, `checkin_show_config`; `checkin_scan` không FK (lịch sử), chỉ `direction = IN`, `method` là `QR` hoặc `MANUAL_CODE`; thêm `checkin_scan_rejected` |
> | §4.2 enroll | mã 8 ký tự Crockford, 15 phút, dùng một lần (`UPDATE … RETURNING` nguyên tử); **không có PIN ca** (`operator_label` luôn null); `expires_at` = giờ bắt đầu muộn nhất + 18 h, không có vé thì + 24 h; chưa xoá dữ liệu máy khi hết hạn + 24 h |
> | §4.3 offline | IndexedDB không PII; khoá ECDSA P-256 không xuất được; bootstrap mang mọi vé của show ở mọi trạng thái |
> | §4.4 sync | con trỏ **mờ** `syncSeq` = `pg_snapshot_xmin` so với `change_xid` (không phải `change_seq`, để commit muộn không bị sót); 5 s; một vé có thể về hai lần |
> | §4.5 quét | màn hình và câu chữ như spec; "SAI SUẤT" chưa kèm ngày / địa điểm (bootstrap `show` chỉ có `{id}`); server **không** ép cổng, máy đọc luật từ bootstrap; ghi trước, hiện OK sau |
> | §4.6 xung đột | first-scan-wins theo `scannedAt`, hoà theo `scan.id`; kẻ thua `DUPLICATE, conflict=true`; scan OK trên máy cho vé VOID → `serverResult=VOID` (bất thường) |
> | §4.7 nhập tay | mã 10 ký tự, xác nhận lần hai, `method=MANUAL_CODE`; **không** tra cứu theo SĐT |
> | §5 dashboard | tab "Soát vé" của admin, **poll `stats` mỗi 5 s** (không SSE, không Redis counter); thiết bị, bất thường, CSV (`scans.csv`, `attendees.csv`) |
> | §7 API | `bootstrap`, `sync`, `scans`, `heartbeat`, `lookup`, `tickets/{id}` đã dựng; chữ ký thiết bị: `Authorization: Device <token>` + `X-Device-Sig` (ECDSA P-256 raw r‖s, base64url không padding) trên `METHOD\n<request-target>\n<ts>\nhex(sha256(body))`, `X-Device-Ts` ±5 phút; replay cache theo tiến trình; `/v1/checkin/enroll` giới hạn 10 r/phút/IP ở nginx |
> | Triển khai | ticketing có HTTP công khai `:4024` (health `:9124`); PWA ở `/checkin/` (`apps/checkin`); gateway `^~ /v1/me/tickets`, `^~ /v1/checkin/`, backoffice `…/(checkin\|attendees)` |
>
> **Hoãn (đã ghi, chưa làm):** PDF vé (§2.4); PIN ca (§4.2 bước 4); SSE + Redis counter cho dashboard (§5); re-entry (§4.8) và tra cứu theo SĐT (§4.7) (P2); chuyển nhượng vé (§2.7), QR động (§3.4), Apple / Google Wallet (§2.6) (P3); job phát lại theo kid `tickets.reissue-by-kid` (§3.2); "SAI SUẤT" kèm ngày / địa điểm; xoá dữ liệu thiết bị khi hết hạn + 24 h; replay cache dùng chung giữa replica; camera chưa kiểm trên iOS Safari và máy thật.

## 2. Module `tickets`

### 2.1 Bảng `ticket`

| Cột | Kiểu | Ghi chú |
|---|---|---|
| `id` | `uuid` (v7) | Đưa vào QR (16 byte). |
| `code` | `varchar(12)` unique | Mã ngắn, xem §2.2. Lưu không có dấu `-`. |
| `order_id` | `uuid` | Tham chiếu logic sang `orders` (không FK chéo module). |
| `order_item_id` | `uuid` | 1 vé hiệu lực ↔ 1 order_item (xem index bên dưới). |
| `show_id` | `uuid` | |
| `ticket_type_id` | `uuid` | |
| `ticket_type_no` | `smallint` | Số thứ tự ngắn của ticket_type trong show, đưa vào QR (xem §11 đề xuất #4). |
| `show_seat_id` | `uuid` null | null với vé GA. |
| `seat_label` | `text` null | Ảnh chụp tại thời điểm phát hành, ví dụ `A-12-05` (khu-hàng-ghế). |
| `section_label` | `text` null | Ví dụ `VIP-A`; dùng cho kiểm tra SAI KHU. |
| `owner_customer_id` | `uuid` | Người mua, hoặc người nhận sau chuyển nhượng. |
| `holder_name` | `text` null | Chỉ dùng khi bật "vé định danh" (P3, giả định #5 spec nền). |
| `status` | enum | `VALID`, `CHECKED_IN`, `VOID`, `TRANSFERRED` (đúng máy trạng thái spec nền). |
| `version` | `smallint` | Bắt đầu 1. Tăng khi phát lại vé (chuyển nhượng, phát lại do đổi ghế/đổi khoá). |
| `supersedes_ticket_id` | `uuid` null | Vé cũ mà vé này thay thế. |
| `signing_kid` | `smallint` | Khoá đã ký QR. |
| `qr_payload` | `text` | Chuỗi base45 đầy đủ (để render lại QR/PDF, không ký lại). Coi như bí mật tương đương vé. |
| `issued_at` | `timestamptz` | |
| `checked_in_at` | `timestamptz` null | Thời điểm quét hợp lệ **sớm nhất** (sau khi giải xung đột). |
| `first_scan_id` | `uuid` null | `checkin_scan.id` thắng. |
| `voided_at`, `void_reason` | | `REFUND`, `SHOW_CANCELLED`, `REISSUE`, `ADMIN`, `FRAUD`. |
| `pdf_s3_key` | `text` null | |
| `pdf_status` | enum | `PENDING`, `READY`, `FAILED`. |
| `change_seq` | `bigint` | Lấy từ sequence `ticket_change_seq` mỗi lần đổi `status`/`version`. Dùng làm con trỏ delta sync (§4.4). |

Index:
- `UNIQUE (order_item_id) WHERE status IN ('VALID','CHECKED_IN')` — đảm bảo mỗi order_item chỉ có một vé hiệu lực; vé lịch sử (`VOID`/`TRANSFERRED`) được giữ lại.
- `(show_id, change_seq)` cho sync; `(owner_customer_id, show_id)` cho "Vé của tôi"; `UNIQUE (code)`.

Bảng phụ:
- `ticket_signing_key(kid smallint PK, algorithm 'Ed25519', public_key bytea, secret_arn text, status ACTIVE|RETIRED|REVOKED, activated_at, retired_at, revoked_at, revoked_reason)`.
- `processed_event(consumer text, event_id uuid, processed_at, PRIMARY KEY(consumer, event_id))` — bảng dedupe dùng chung mẫu cho mọi outbox consumer (nếu `02` đã định nghĩa thì dùng lại, không tạo bảng thứ hai).
- `ticket_transfer` — §2.7.

Chuyển trạng thái chỉ qua `TicketStateMachine`; mọi lần chuyển ghi `ticket_status_history(ticket_id, from, to, reason, actor, at)` và `audit_log` nếu do nhân viên.

### 2.2 Mã vé ngắn

- **Mã đã làm (Go, `backend/internal/tickets/code.go`, GO-API-76 sửa mâu thuẫn trong spec):** 10 ký tự **Crockford base32** (bỏ I, L, O, U), **cả 10 đều ngẫu nhiên** (50 bit, `crypto/rand`), **không có checksum**, không tiền tố `DT-`. Trùng `ticket.code` thì thử lại tối đa 8 lần.
- **Thiết kế gốc (chưa làm, các dòng dưới cho tới hết mục là mục tiêu, không phải mã hiện tại):** 10 ký tự Crockford base32 (không phân biệt hoa thường; người nhập gõ `0`/`O`, `1`/`I`/`L` đều được chuẩn hoá): 9 ký tự ngẫu nhiên (45 bit, từ CSPRNG) + 1 ký tự checksum (mod 37 theo chuẩn Crockford).
- Hiển thị: `DT-` + 4 ký tự + `-` + 5 ký tự cuối gồm checksum, ví dụ `DT-7K3M-9QXA2`. In trên PDF, email, "Vé của tôi", dùng cho tra cứu thủ công tại cổng và CSKH.
- Không suy ra được từ `id`; va chạm xử lý bằng retry khi vi phạm unique (xác suất không đáng kể ở 2^45 (bản Go: 2^50)).
- Mã ngắn **không** đủ để vào cổng mà không có kiểm tra thêm: tra cứu thủ công cần nhân viên xác nhận (§4.7).
- Khi phát lại vé (`version + 1`) mã ngắn **đổi mới** để mã cũ bị lộ không còn dùng được.

### 2.3 Phát hành vé khi `order.paid`

Consumer `tickets.on-order-paid` (chạy trong `worker`, nhận từ outbox relay):

```
1. BEGIN
2. INSERT INTO processed_event(consumer, event_id) ... ON CONFLICT DO NOTHING
   → 0 dòng: đã xử lý, COMMIT, ack.
3. Đọc order + items qua OrdersService.getPaidOrderForFulfilment(order_id)
   (trả lỗi nếu order không ở PAID — ví dụ đã REFUNDED trước khi consumer chạy → bỏ qua, ghi log).
4. Với mỗi order_item: INSERT ticket(... version=1, status=VALID)
   ON CONFLICT (order_item_id) WHERE status IN (...) DO NOTHING   -- lưới an toàn thứ hai
5. Ký QR cho từng vé (§3), lưu qr_payload, signing_kid.
6. INSERT outbox: tickets.issued { order_id, ticket_ids[], show_id }
7. COMMIT
8. Enqueue BullMQ flow: render PDF từng vé → gửi email xác nhận (§6) — sau commit, job id = order_id để không trùng.
```

- `orders` tiêu thụ `tickets.issued` để chuyển `PAID → FULFILLED` (xem `02-orders-payments.md`).
- Ký số nằm trong transaction (tác vụ CPU, khoá trong bộ nhớ); nếu không nạp được khoá hoặc ký lỗi thì rollback cả transaction và để BullMQ retry (backoff mũ, 10 lần, tối đa ~30 phút) — **không** phát vé chưa ký.
- SLO: p95 từ `order.paid` đến `tickets.issued` < 5 giây; email đến hộp thư < 60 giây. Cảnh báo nếu có order ở `PAID` quá 5 phút mà chưa `FULFILLED` (job đối soát mỗi phút, xem `05-platform-nfr.md`).

> **Bản Go (GO-API-61, GO-API-97), khác bản trên:** chưa có PDF hay `FULFILLED`. Từ GO-API-97: mỗi vé được ký QR (§3.1) trong tx phát hành (không có khoá → job lỗi, retry, không bao giờ lưu vé chưa ký; job định kỳ `tickets.sign_missing` ký các vé cũ), có `status`/`version`/`change_seq`; `order.refunded`/`order.partially_refunded` (mang `orderItemIds`, `refundKind`) chuyển vé sang `VOID` (`SALE_CANCELLED` → `SHOW_CANCELLED`, còn lại → `REFUND`) và ghi `ticket.voided`.
> - `markPaid` enqueue job `tickets.issue` (dedupe theo đơn) trong tx `PAID`. Handler giữ `LockOrder`; đơn không `PAID` thì bỏ qua. Mỗi `order_item` ACTIVE (một dòng cho mỗi ghế hoặc mỗi vé GA) có đúng một `ticket` (`order_item_id UNIQUE`, `ON CONFLICT DO NOTHING`), chạy lại không tạo thêm.
> - Mã vé: 10 ký tự Crockford base32 từ `crypto/rand`, không có tiền tố `DT-` và không có checksum; trùng `ticket.code` thì thử lại tối đa 8 lần.
> - Nếu đơn có `buyer_email` hợp lệ: chèn `email_message` (`UNIQUE(order_id)`, `ON CONFLICT DO NOTHING`) rồi enqueue `email.send`. Mỗi đơn đúng một mail.
> - `email.send`: `QUEUED → SENT` (SMTP) hoặc `LOGGED` (khi không đặt `SMTP_HOST`, chỉ ghi log). Lỗi tạm thời: `attempts+1`, thử lại sau 1 phút / 5 phút / 15 phút / 1 giờ, lần thứ 5 → `FAILED`. Lỗi vĩnh viễn (SMTP 5xx, địa chỉ không parse được, CR/LF trong header) → `FAILED` ngay. Tiêu đề và các trường một dòng bị làm phẳng xuống dòng. Giao **ít nhất một lần**: nếu tiến trình chết sau khi SMTP nhận nhưng trước khi đánh dấu `SENT` thì mail có thể gửi hai lần.
> - Đơn vẫn `PAID`, không chuyển `FULFILLED`. Mail lỗi không đụng tới đơn. Backoffice xem và gửi lại: `04-frontend-apps.md` §5.3.
> - ~~Soát vé phải kiểm tra đơn còn `PAID`/`FULFILLED`~~ (GO-API-97: hoàn tiền chuyển vé sang `VOID`; soát vé đọc `ticket.status`).

### 2.4 PDF vé

- Thư viện: `@react-pdf/renderer` trong worker (không cần headless Chrome). Template nằm ở `packages/ui/ticket-pdf/`, dùng chung component với email.
- Mỗi trang = 1 vé, khổ A6 dọc (in được, đọc tốt trên điện thoại): tên sự kiện, ngày giờ suất (giờ `Asia/Ho_Chi_Minh`), địa điểm, hạng vé, khu/hàng/ghế, mã ngắn, QR (≥ 35 mm, ECC mức M, quiet zone 4 module), tên người sở hữu (che một phần email/SĐT), điều khoản ngắn, logo ban tổ chức.
- **Không ghi giá vé lên PDF** nếu sự kiện cấu hình như vậy (giảm động cơ phe vé định giá).
- Lưu S3: `s3://<bucket-private>/tickets/{show_id}/{order_id}/{ticket_id}-v{version}.pdf`, SSE-KMS, bucket chặn public. Thêm file gộp `orders/{order_id}/tickets-v{n}.pdf` khi khách tải "tất cả vé".
- Truy cập: API trả **302 tới CloudFront signed URL** hết hạn 10 phút, chỉ sau khi xác thực chủ vé. Không gửi URL có hạn dài trong email; email trỏ về trang "Vé của tôi".
- Vé `VOID`/`TRANSFERRED`: PDF cũ giữ lại 30 ngày để tra soát rồi xoá theo lifecycle rule; API không cấp URL cho vé không hiệu lực.

### 2.5 "Vé của tôi"

- `GET /v1/me/tickets` trả vé theo show (sắp tới trước), mỗi vé có `qr_payload` để web render QR phía client (thư viện `qrcode`), không cần ảnh từ server.
- Web cache vé của khách vào IndexedDB/Service Worker để mở được khi không có mạng tại địa điểm (sóng yếu là chuyện thường ở sân vận động).
- Hiển thị: độ sáng tối đa gợi ý, nút "phóng to QR", trạng thái (`Đã vào cổng lúc 19:42` nếu `CHECKED_IN`).

### 2.6 Apple Wallet / Google Wallet (P3, tuỳ chọn)

- Apple: file `.pkpass` (style `eventTicket`), ký bằng chứng chỉ Pass Type ID; barcode `PKBarcodeFormatQR`, message = đúng chuỗi base45 của QR. Cập nhật/huỷ qua Apple Push (web service pass update) khi vé bị void.
- Google: `EventTicketClass` theo show + `EventTicketObject` theo vé qua Google Wallet API; link "Save to Google Wallet" (JWT).
- Pass chỉ là một cách hiển thị khác của cùng QR — không thay đổi logic soát vé. Rủi ro: pass đã void vẫn hiển thị nếu push cập nhật thất bại; soát vé vẫn chặn được nhờ denylist.

### 2.7 Chuyển nhượng vé (P3)

Bảng `ticket_transfer(id, ticket_id, from_customer_id, to_contact (email hoặc SĐT, chuẩn hoá), to_customer_id null, status PENDING|ACCEPTED|CANCELLED|EXPIRED|REJECTED, token_hash, expires_at, created_at, accepted_at, new_ticket_id null)`.

Luồng:
1. Chủ vé chọn vé `VALID` → nhập email/SĐT người nhận → `POST /v1/me/tickets/{id}/transfers` (Idempotency-Key). Hệ thống gửi link nhận vé (token ngẫu nhiên 32 byte, lưu hash).
2. Trong thời gian `PENDING`, vé cũ **vẫn hợp lệ** và vẫn dùng được; người gửi có thể huỷ. Nếu vé cũ bị quét vào cổng → transfer tự `CANCELLED`.
3. Người nhận mở link, đăng nhập OTP **bằng đúng email/SĐT đã nhập** (D11), bấm nhận. Trong một transaction:
   - khoá `SELECT ... FOR UPDATE` vé cũ, kiểm tra vẫn `VALID` và chưa quá cut-off;
   - vé cũ → `TRANSFERRED`; tạo vé mới: cùng `order_item_id`, `version = old + 1`, `owner_customer_id = người nhận`, mã ngắn mới, QR ký lại, `supersedes_ticket_id = vé cũ`;
   - outbox `ticket.transferred { old_ticket_id, new_ticket_id, show_id }`.
4. Thông báo cho cả hai bên; thiết bị soát vé nhận vé cũ vào denylist ở lần delta sync kế tiếp.

Giới hạn (cấu hình theo sự kiện, mặc định):
- Bật/tắt chuyển nhượng theo sự kiện; mặc định tắt.
- Tối đa **1 lần chuyển** mỗi order_item (vé đã nhận chuyển nhượng không chuyển tiếp) — hạn chế phe vé.
- **Cut-off 24 giờ** trước giờ bắt đầu show; link hết hạn sau 48 giờ hoặc tại cut-off, tuỳ cái nào trước. Cut-off tồn tại vì thiết bị offline có thể chưa nhận denylist; gần giờ mở cửa rủi ro "cả hai cùng vào" tăng.
- Không chuyển vé đã `CHECKED_IN`, vé của đơn đang có yêu cầu hoàn tiền, vé của show đã huỷ.
- Hoàn tiền: tiền vẫn hoàn về **người trả tiền gốc** theo `02-orders-payments.md`; vé của người nhận bị void. Điều khoản chuyển nhượng phải nói rõ điểm này.

---

## 3. QR: định dạng và khoá ký

### 3.1 Payload nhị phân

Tất cả số nguyên big-endian.

| Byte | Trường | Kích thước | Ghi chú |
|---|---|---|---|
| 0 | `fmt` | 1 | Phiên bản định dạng = `0x01`. |
| 1 | `flags` | 1 | bit0: có ghế; bit1: QR động (§3.4); còn lại = 0. |
| 2–3 | `kid` | 2 | Khoá ký. |
| 4–19 | `ticket_id` | 16 | UUID nhị phân. |
| 20–35 | `show_id` | 16 | UUID nhị phân. |
| 36–37 | `ticket_type_no` | 2 | |
| 38 | `version` | 1 | `ticket.version` (issued_version). |
| 39–42 | `issued_at` | 4 | Unix giây (uint32). |
| 43 | `seat_len` | 1 | 0 nếu GA; tối đa 24. |
| 44… | `seat_label` | n | UTF-8, ASCII khuyến nghị. |
| … | `sig` | 64 | Ed25519 trên `"dticket/qr/v1" ‖ bytes[0 .. trước sig]` (tiền tố domain separation, không truyền đi). |

- Kích thước điển hình: 44 + 8 (ghế) + 64 = **116 byte**.
- Mã hoá: **base45** (RFC 9285) → ~174 ký tự, dùng **QR alphanumeric mode**, tiền tố `DT1:` (chữ hoa và `:` thuộc bộ alphanumeric). Base45 cho QR nhỏ hơn base64url (base64url có chữ thường nên buộc phải dùng byte mode, tốn ~45% module hơn). Kết quả: QR version 8–9, ECC M — quét tốt trên màn hình điện thoại ở 15–30 cm.
- **Không** đưa ngày giờ show, giá, tên khách vào QR: đổi giờ show không cần phát lại vé (§9), và QR không lộ PII.
- Logic encode/decode/sign/verify nằm trong `packages/domain/qr` (thuần TS, dùng chung worker và PWA), có test vector cố định.

### 3.2 Quản lý khoá

- **Đã chốt (spec nền D7):** private key Ed25519 lưu trong **Secrets Manager, mã hoá bằng KMS (envelope)**. Chỉ IAM role của task `worker` có quyền đọc secret + `kms:Decrypt`. Worker giải mã khoá vào bộ nhớ lúc khởi động và ký bằng `@noble/ed25519`, không gọi KMS cho từng vé (tránh giới hạn tốc độ KMS khi phát vé hàng loạt). Cột `kms_key_arn` trong `ticket_signing_key` đổi thành `secret_arn`.
  - Đánh đổi: khoá nằm trong RAM worker. Giảm thiểu: worker không nhận traffic ngoài, không ghi khoá ra log/heap dump, xoay khoá theo lịch, và thu hồi được ngay (bên dưới).
- Public key + `kid` được thiết bị soát vé tải về (§4.4), không bí mật.
- **Xoay khoá (rotation):** khoá mới mỗi 6 tháng hoặc theo mùa sự kiện. Khoá mới `ACTIVE` dùng để ký vé mới; khoá cũ chuyển `RETIRED` — vẫn được dùng để **verify** cho đến khi show cuối cùng có vé ký bằng nó đã kết thúc. Thiết bị nhận mọi khoá `ACTIVE` và `RETIRED` liên quan show của mình. Không ký lại vé khi xoay khoá thông thường.
- **Thu hồi (revocation)** khi nghi lộ khoá: đặt `REVOKED` → thiết bị coi mọi QR mang `kid` đó là `KEY_REVOKED` ngay ở lần sync kế tiếp; job `tickets.reissue-by-kid` phát lại mọi vé `VALID` ký bằng khoá đó (vé cũ `VOID/REISSUE`, vé mới `version+1`, mã ngắn mới) và gửi email "vé của bạn đã được cập nhật". Runbook trong `05-platform-nfr.md`.
- Phòng thủ thêm khi khoá lộ: thiết bị có **allowlist** `ticket_id` của show; QR chữ ký hợp lệ nhưng `ticket_id` không có trong danh sách → `UNKNOWN_TICKET` (sau khi thử sync nếu online).

### 3.3 Vì sao vé chụp màn hình không vào được hai lần

QR tĩnh có thể bị chụp và chia sẻ; điều đó **không** ngăn được và không cần ngăn bằng xoay QR. Bảo đảm nằm ở:
1. **Thiết bị:** mỗi lần quét `OK`, thiết bị ghi `ticket_id` vào bản ghi trạng thái cục bộ trước khi hiển thị kết quả; quét lại trên cùng thiết bị → `ĐÃ QUÉT`.
2. **Giữa các thiết bị khi online:** scan được đẩy lên server ngay (≤ 1 giây) và các thiết bị khác nhận qua delta sync (5 giây). Thiết bị online còn hỏi server trực tiếp khi gặp vé mà dữ liệu local chưa thấy quét (§4.5) — đóng cửa sổ 5 giây.
3. **Giữa các thiết bị cùng offline:** cửa sổ rủi ro thật sự. Giảm thiểu: cấu hình cổng theo khu/hạng vé (một vé chỉ hợp lệ ở một nhóm cổng, nên hai bản chụp phải đi cùng một cổng — nơi các máy thường cùng có mạng hoặc cùng nhân viên); server phát hiện trùng khi đồng bộ lại và báo cáo (§4.6). Chấp nhận rủi ro dư: số vé bị lạm dụng tối đa = số thiết bị offline đồng thời ở cùng nhóm cổng − 1, mỗi vé.

### 3.4 QR động (P3, tuỳ chọn theo show)

Mục đích: làm khó việc **bán/chia sẻ ảnh chụp trước giờ diễn** (không phải để chống vào hai lần — đã có §3.3).

Thiết kế:
- Khi bật, QR chỉ hiển thị trong web app "Vé của tôi" (PDF/email không có QR, chỉ có mã ngắn + link). `flags.bit1 = 1`.
- Mỗi vé có bí mật `k_t = HMAC-SHA256(show_secret, ticket_id ‖ version)`; trình duyệt chủ vé nhận `k_t` khi tải vé. QR = payload ký (như §3.1) ‖ `totp` 4 byte = `HMAC(k_t, floor(unix/30))` cắt 32 bit.
- Thiết bị soát vé nhận `show_secret` lúc bootstrap (chỉ cho show được gán), tự tính `k_t`, chấp nhận cửa sổ ±2 bước (±60 giây) để bù lệch đồng hồ.

Đánh đổi:
- (+) Ảnh chụp hết hạn sau ~1 phút; chia sẻ phải chia sẻ cả tài khoản.
- (−) `show_secret` nằm trên mọi thiết bị soát vé — thiết bị bị mất là lộ bí mật của cả show (phải xoay `show_secret` và buộc mọi chủ vé tải lại vé, tức cần mạng).
- (−) `k_t` nằm trong trình duyệt chủ vé; người rành kỹ thuật vẫn trích ra được → chỉ nâng rào cản, không tuyệt đối.
- (−) Phụ thuộc đồng hồ điện thoại khách; điện thoại hết pin/không có trình duyệt hiện đại → phải tra cứu thủ công, chậm cổng.
- (−) Không in vé, không Wallet pass (Wallet không tự tính TOTP) — ảnh hưởng người lớn tuổi, khách doanh nghiệp mua hộ.
- Khuyến nghị: chỉ bật cho show "nóng" có rủi ro phe vé cao, kèm vé định danh nếu cần chặt hơn.

---

## 4. Module `checkin`

### 4.1 Bảng dữ liệu

**`checkin_gate`**

| Cột | Ghi chú |
|---|---|
| `id`, `show_id`, `name` | Ví dụ `Cổng A`. |
| `allowed_ticket_type_ids uuid[]` | Rỗng = mọi hạng vé. |
| `allowed_section_labels text[]` | Rỗng = mọi khu. Dùng cho SAI KHU. |
| `direction_mode` | `IN_ONLY` (mặc định) hoặc `IN_OUT` (khi bật re-entry). |

**`checkin_show_config`** (1–1 với show, do `checkin` sở hữu): `show_id PK`, `doors_open_at`, `reentry_policy` (`NONE` | `WITH_EXIT_SCAN`), `max_reentries smallint` (mặc định 3), `sync_interval_s` (mặc định 5), `dynamic_qr_enabled bool`, `allow_offline_manual bool` (mặc định false).

**`checkin_device`**

| Cột | Ghi chú |
|---|---|
| `id` | |
| `label` | Ví dụ `A-02` (in trên nhãn dán máy). |
| `show_id`, `gate_id` | Thiết bị gắn đúng một show + một cổng; đổi cổng = admin sửa online, thiết bị nhận qua sync. |
| `status` | `PENDING`, `ACTIVE`, `REVOKED`, `EXPIRED`. |
| `enroll_code_hash`, `enroll_expires_at` | Mã enroll một lần, 15 phút. |
| `token_hash` | SHA-256 của device token. |
| `device_public_key` | ECDSA P-256 (JWK), sinh non-extractable trên thiết bị. |
| `expires_at` | Mặc định giờ kết thúc show + 12 giờ. |
| `enrolled_by`, `enrolled_at`, `revoked_by`, `revoked_at`, `revoked_reason` | |
| `last_seen_at`, `last_sync_seq`, `pending_scan_count`, `app_version`, `user_agent`, `battery_level` | Từ heartbeat, cho dashboard. |

**`checkin_scan`**

| Cột | Ghi chú |
|---|---|
| `id` | UUIDv7 **sinh trên thiết bị** → upload idempotent. |
| `show_id`, `gate_id`, `device_id` | |
| `operator_label` | Nhân viên đang cầm máy (đăng nhập PIN, §4.2). |
| `ticket_id` null | null nếu không parse được QR. |
| `ticket_version` null | |
| `raw_hash` | SHA-256 chuỗi QR (truy vết QR rác/giả mà không lưu nguyên văn). |
| `method` | `QR`, `MANUAL_CODE`, `MANUAL_PHONE`. |
| `direction` | `IN`, `OUT`. |
| `device_result` | Kết quả thiết bị hiển thị: `OK`, `DUPLICATE`, `INVALID_SIGNATURE`, `MALFORMED`, `UNKNOWN_TICKET`, `VOID`, `TRANSFERRED`, `STALE_VERSION`, `KEY_REVOKED`, `WRONG_SHOW`, `WRONG_GATE`, `REENTRY_LIMIT`. |
| `server_result` | Kết quả server tính lại khi nhận (có thể khác khi offline). |
| `scanned_at` | Giờ thiết bị **đã hiệu chỉnh** theo offset với server. |
| `clock_offset_ms`, `was_offline bool` | |
| `received_at` | Giờ server nhận. |
| `conflict bool` | true nếu `device_result=OK` nhưng `server_result=DUPLICATE` (hai máy offline cùng cho vào). |

Index: `(show_id, scanned_at)`, `(ticket_id, scanned_at)`, `(show_id, gate_id, scanned_at)`. Khối lượng nhỏ (≈ số vé × 1,1), không cần partition ở P1.

### 4.2 Enroll thiết bị

1. Admin (quyền `checkin.device.manage`) tạo thiết bị trong backoffice: chọn show, cổng, nhãn → hệ thống sinh **mã enroll** (8 ký tự + QR) hết hạn 15 phút.
2. Nhân viên mở PWA `checkin.<domain>` (HTTPS bắt buộc cho camera), quét QR enroll. PWA sinh cặp khoá ECDSA P-256 (WebCrypto, `extractable: false`, lưu `CryptoKey` trong IndexedDB) → `POST /v1/checkin/enroll { enroll_code, public_key, ua }`.
3. Server trả `device_token` (32 byte ngẫu nhiên, chỉ trả một lần) + cấu hình show/cổng. Token lưu trong IndexedDB; mỗi request kèm `Authorization: Device <token>` và header `X-Device-Sig` (chữ ký ECDSA của `method ‖ path ‖ timestamp ‖ body-sha256`) để token bị sao chép sang máy khác không dùng được.
4. Ca trực: nhân viên nhập **PIN ca** (4–6 số, admin cấp theo show) để gắn `operator_label` cho scan; không cần tài khoản nhân viên đầy đủ trên máy cổng.
5. Token hết hạn theo `expires_at`; thiết bị tự xoá dữ liệu show sau khi hết hạn + 24 giờ.

### 4.3 Dữ liệu offline trên thiết bị (IndexedDB)

| Store | Nội dung | Kích thước ước tính (50.000 vé) |
|---|---|---|
| `meta` | show (tên, giờ, cấu hình), gate, `sync_seq`, `server_offset_ms`, `last_sync_at` | < 1 KB |
| `keys` | public key theo `kid` + trạng thái | < 1 KB |
| `tickets` | `ticket_id → { code, status, version, ticket_type_no, section_label, seat_label, checked_in_at, checked_in_gate, reentry_count }` | ~4 MB |
| `scans_outbox` | scan chưa upload | nhỏ |
| `scans_local` | scan đã làm trên máy này (24 giờ) | nhỏ |

- **Không lưu PII** (tên, email, SĐT) offline — giới hạn thiệt hại khi mất máy (Nghị định 13/2023). Tra cứu theo SĐT chỉ chạy online (§4.7).
- Lúc chạy, `tickets` được nạp vào `Map` trong bộ nhớ để tra cứu O(1); IndexedDB là bản bền vững.
- Gọi `navigator.storage.persist()` để giảm nguy cơ trình duyệt xoá dữ liệu.

### 4.4 Đồng bộ

- **Bootstrap** `GET /v1/checkin/bootstrap` (gzip, ~1 MB): mọi vé của show (mọi trạng thái), khoá, cấu hình, `sync_seq` hiện tại. Bắt buộc hoàn tất trước `doors_open_at`; checklist trong admin nhắc "bootstrap thiết bị trước 60 phút".
- **Delta** `GET /v1/checkin/sync?since=<seq>` mỗi `sync_interval_s` (5 giây) khi online: vé có `change_seq > since` (phát mới, void, transferred, checked-in bởi máy khác kèm cổng/giờ), thay đổi khoá/cấu hình cổng, cờ `device_revoked`. Con trỏ chung cho vé và scan: server cập nhật `ticket.change_seq` khi vé được check-in, nên scan từ máy khác cũng đi qua cùng luồng.
- **Upload** `POST /v1/checkin/scans` (batch ≤ 200, idempotent theo `scan.id`): gửi ngay sau mỗi lần quét nếu online, và gửi lại toàn bộ `scans_outbox` khi có mạng trở lại (Background Sync nếu trình duyệt hỗ trợ, nếu không thì vòng lặp foreground).
- **Đồng hồ:** mỗi lần sync, thiết bị tính `server_offset_ms` từ header `Date`/trường `server_time` (trung bình RTT/2). `scanned_at = Date.now() + offset`. Lệch > 2 phút → cảnh báo trên màn hình.
- **Chỉ báo dữ liệu cũ:** thanh trạng thái hiển thị "Đồng bộ lúc hh:mm:ss"; nếu offline > 2 phút hiện màu cam, > 10 phút màu đỏ (vẫn quét được).

### 4.5 Luồng quét

```
camera frame ─► decode (Web Worker) ─► parse "DT1:" + base45 ─► verify Ed25519 (kid)
   ─► kiểm tra show_id ─► tra tickets Map ─► kiểm tra status/version ─► kiểm tra cổng
   ─► kiểm tra đã quét / re-entry ─► ghi scans_outbox + cập nhật tickets (IndexedDB txn)
   ─► hiện kết quả + rung/âm thanh ─► upload nền
```

Thứ tự kiểm tra và kết quả:

| # | Điều kiện | Kết quả màn hình | Màu / âm |
|---|---|---|---|
| 1 | Không parse được / không phải `DT1:` | **VÉ KHÔNG HỢP LỆ** — "Không đọc được mã" | Đỏ, 2 bíp |
| 2 | `kid` không có hoặc `REVOKED`, chữ ký sai | **VÉ KHÔNG HỢP LỆ** — "Vé giả hoặc đã bị thay thế" | Đỏ |
| 3 | `show_id` khác show của thiết bị | **SAI SUẤT** — "Vé cho suất {ngày giờ} tại {venue}" (nếu show cùng event có trong meta) | Cam |
| 4 | Không có trong `tickets` | online: hỏi `GET /v1/checkin/tickets/{id}` (timeout 800 ms); vẫn không có → **VÉ KHÔNG HỢP LỆ** "Không có trong danh sách" | Đỏ |
| 5 | `status = VOID` / `TRANSFERRED`, hoặc `version` trong QR < version hiện tại | **VÉ KHÔNG HỢP LỆ** — "Vé đã huỷ" / "Vé đã chuyển nhượng" / "Vé đã được cấp lại" | Đỏ |
| 6 | Hạng vé / khu không thuộc cổng | **SAI KHU** — "Vé {hạng} — vui lòng đến {danh sách cổng đúng}" | Cam |
| 7 | Đã check-in (và không được re-entry) | **ĐÃ QUÉT** lúc hh:mm ở cổng X (máy A-02) | Đỏ, rung dài |
| 8 | Còn lại | **OK** — hạng vé, khu/hàng/ghế, (tên nếu vé định danh) | Xanh, 1 bíp |

- Với kết quả OK ở chế độ online, thiết bị **không chờ** server (để giữ < 1 giây); server xác nhận bất đồng bộ. Nếu server trả `DUPLICATE` trong vòng vài giây, thiết bị hiện banner "Vé {code} vừa được xác định là trùng với cổng Y lúc hh:mm" để nhân viên/bảo vệ xử lý.
- Cùng một QR được camera đọc liên tục: bỏ qua frame trùng `ticket_id` trong 3 giây sau kết quả (debounce), không ghi scan `DUPLICATE` giả.
- Màn hình kết quả tự đóng sau 1,5 giây (OK) hoặc chờ chạm (lỗi), để nhân viên kịp đọc lý do.

### 4.6 Xung đột giữa thiết bị offline

- Server khi nhận scan `IN` với `device_result = OK`: trong transaction, `SELECT ticket FOR UPDATE`.
  - Vé `VALID` → `CHECKED_IN`, `checked_in_at = scanned_at`, `first_scan_id`.
  - Vé đã `CHECKED_IN` với `checked_in_at > scanned_at` của scan mới (scan offline đến muộn nhưng xảy ra trước) → **first-scan-wins theo `scanned_at`**: đổi `first_scan_id`/`checked_in_at` sang scan sớm hơn; scan cũ ghi `server_result = DUPLICATE, conflict = true`.
  - Ngược lại → scan mới `server_result = DUPLICATE`, `conflict = true`.
  - Hoà (cùng mili-giây) → so sánh `scan.id` (UUIDv7) để quyết định ổn định.
- Emit `checkin.duplicate_detected { ticket_id, scan_ids, gates }`; dashboard có danh sách "vé vào hai lần" để bảo vệ/kiểm soát khu tìm và xác minh (vé có ghế: đến đúng ghế).
- Scan đến cho vé đã `VOID` trong khi máy offline cho vào (`server_result = VOID`) → cũng báo cáo trong danh sách bất thường.

### 4.7 Tra cứu thủ công

- Khi QR hỏng/điện thoại khách hết pin: nhân viên nhập **mã ngắn** (bàn phím lớn, chuẩn hoá Crockford; kiểm checksum ngay khi gõ chỉ khi mã có checksum, bản Go chưa có, §2.2) → tra `tickets` Map theo `code` (offline được) → hiện thông tin vé + nút "Cho vào" (yêu cầu xác nhận lần hai). Scan ghi `method = MANUAL_CODE`.
- Tra theo **SĐT** (P2): chỉ online, `GET /v1/checkin/lookup?phone=` trả danh sách vé của show thuộc SĐT đó (che bớt tên), giới hạn 10 lần/phút/thiết bị, ghi audit. Khách phải đọc OTP gửi về SĐT đó hoặc xuất trình giấy tờ theo chính sách sự kiện.
- `allow_offline_manual = false` (mặc định): nhập mã khi offline vẫn tra được nhưng hiển thị cảnh báo vàng "Dữ liệu chưa đồng bộ — kiểm tra kỹ".

### 4.8 Re-entry

- `reentry_policy = NONE` (mặc định): một lần vào.
- `WITH_EXIT_SCAN` (P2): cổng `IN_OUT` có nút chuyển chế độ "QUÉT RA". Quét ra hợp lệ khi vé đang ở trong (lần quét gần nhất là `IN`); quét vào lần sau hợp lệ khi lần gần nhất là `OUT` và `reentry_count < max_reentries`. Trạng thái vé vẫn `CHECKED_IN` (không thêm trạng thái mới); vị trí trong/ngoài suy ra từ scan gần nhất (`tickets.reentry_count`, `last_direction` trên thiết bị và server).
- Re-entry làm cửa sổ trùng offline rộng hơn; khuyến nghị chỉ bật ở địa điểm cổng có mạng ổn định.

### 4.9 Hiệu năng, camera, vận hành

**Mục tiêu:** p95 từ lúc QR vào khung hình đến lúc hiện kết quả **< 300 ms**; tổng thời gian một lượt khách (đưa máy, quét, đọc kết quả) < 1 giây phần máy. Đo trên máy chuẩn thấp: Android tầm trung 3 năm tuổi, iPhone 11.

- Decode trong **Web Worker**: Android Chrome dùng `BarcodeDetector` native khi có; iOS Safari (chưa có `BarcodeDetector`) dùng `zxing-wasm`. Cắt vùng quét giữa khung hình (~60%), độ phân giải 1280×720, 10–15 lần decode/giây.
- Verify Ed25519: WebCrypto `Ed25519` nếu trình duyệt hỗ trợ, fallback `@noble/ed25519` (~1–3 ms/lần).
- Ghi IndexedDB trong một transaction nhưng **hiện kết quả song song** (không chờ commit quá 50 ms).
- **iOS Safari:** `getUserMedia` chỉ chạy trên HTTPS, `<video playsinline muted autoplay>`; PWA ở chế độ standalone có thể hỏi lại quyền camera sau khi app bị đóng — hướng dẫn nhân viên mở app một lần trước ca và không vuốt tắt. Không có điều khiển đèn flash (torch) qua web.
- **Android Chrome:** torch qua `track.applyConstraints({ advanced: [{ torch: true }] })`, nút bật/tắt trên màn hình; chọn camera sau bằng `facingMode: 'environment'`, ưu tiên camera chính (tránh ống góc rộng không lấy nét gần).
- **Wake Lock API** giữ màn hình sáng khi đang ca; tắt camera sau 60 giây không có QR (chạm để bật lại) để tiết kiệm pin.
- Hướng dẫn vận hành (đưa vào runbook cổng): sạc dự phòng 10.000 mAh mỗi máy, giảm độ sáng máy soát vé (không ảnh hưởng camera); khách tăng độ sáng màn hình tối đa; tránh quét ngược nắng/đèn sân khấu, dùng đèn LED nhỏ chiếu cổng khi trời tối; mỗi cổng có ít nhất 1 máy dự phòng đã bootstrap; lau camera.

---

## 5. Dashboard soát vé trực tiếp (admin)

- Trang `admin/shows/{id}/checkin`, quyền `checkin.dashboard.view`.
- Số liệu: tổng đã vào / tổng vé hợp lệ (%); theo **cổng** và theo **hạng vé**; tốc độ quét (lượt/phút, 15 phút gần nhất, theo cổng); số lỗi theo loại (`DUPLICATE`, `INVALID_*`, `WRONG_*`); danh sách bất thường (§4.6) có thể lọc; trạng thái thiết bị: online/offline, `last_seen_at`, số scan chờ upload, pin, phiên bản app.
- Cập nhật qua **SSE** `GET /v1/admin/shows/{id}/checkin/stream` mỗi 2–5 giây. Bộ đếm lưu ở Redis (`HINCRBY` theo show/cổng/hạng khi scan được xử lý), tái tạo được từ `checkin_scan` nếu Redis mất (D3: Postgres là nguồn sự thật).
- Ghi chú rõ trên dashboard: số liệu chỉ gồm scan **đã upload**; thiết bị offline hiển thị "đang giữ N scan".
- Hành động: thu hồi thiết bị, đổi cổng của thiết bị, xuất CSV scan sau sự kiện.

---

## 6. Module `notifications`

### 6.1 Kênh và nhà cung cấp

| Kênh | Nhà cung cấp | Interface | Ghi chú |
|---|---|---|---|
| Email | AWS SES (ap-southeast-1) | `EmailSender` | Domain gửi riêng (ví dụ `mail.<domain>`), SPF, DKIM, DMARC `p=quarantine`; tách configuration set transactional / marketing. Xin ra khỏi sandbox SES ở P0. |
| SMS | eSMS hoặc SpeedSMS (chọn sau, §10 spec nền) | `SmsSender` | Cần **đăng ký brandname** với nhà mạng (Viettel, VinaPhone, MobiFone, Vietnamobile…) qua nhà cung cấp; mất vài tuần — bắt đầu ở P0. Nội dung CSKH phải **khớp mẫu đã đăng ký**, không chứa link rút gọn lạ. |
| Zalo ZNS | Zalo Official Account | `ZnsSender` | P3, tuỳ chọn. Cần OA đã xác thực, mẫu ZNS được Zalo duyệt; gửi theo SĐT. Nếu ZNS thất bại → fallback SMS. |

- Tin quảng cáo (SMS/email marketing) tuân thủ Nghị định 91/2020/NĐ-CP về chống tin nhắn rác: chỉ gửi khi có đồng ý, SMS quảng cáo chỉ trong khung 7h–22h, có cách từ chối. **Cần tư vấn pháp lý xác nhận** chi tiết (bao gồm văn bản sửa đổi mới nhất).
- OTP đăng nhập (module `identity`, D11) dùng chung `SmsSender`/`EmailSender` qua hàng đợi ưu tiên cao riêng.

### 6.2 Danh mục template

| Template | Kích hoạt (event) | Kênh | Loại |
|---|---|---|---|
| `order_confirmed` — xác nhận đơn + vé | `tickets.issued` | Email (đính kèm PDF nếu ≤ 6 vé, luôn có link "Vé của tôi"), SMS ngắn (mã đơn + link) | Transactional |
| `payment_failed` | `order.payment_failed` (xem `02`) | Email | Transactional |
| `hold_expiring` | — | — | **Không làm.** Khách đang ở trang thanh toán đã thấy đếm ngược; email đến muộn hơn hold 10 phút. |
| `order_expired_late_payment_refunded` | sự cố "thanh toán đến muộn" (`02`) | Email + SMS | Transactional |
| `event_reminder_d1` | cron 10:00 ngày trước show | Email, SMS (P1 nếu có brandname), ZNS (P3) | Transactional (thông tin dịch vụ đã mua) |
| `show_changed` (đổi giờ/địa điểm) | `show.rescheduled`, `show.venue_changed` (`01`) | Email + SMS | Transactional, bắt buộc |
| `show_cancelled` | `show.cancelled` (`01`) | Email + SMS | Transactional, bắt buộc |
| `refund_completed` | `refund.completed` (`02`) | Email | Transactional |
| `ticket_reissued` | `ticket.reissued` | Email | Transactional |
| `transfer_offer` / `transfer_accepted` / `transfer_cancelled` | `ticket.transfer_*` | Email/SMS | Transactional (P3) |
| `marketing_*` | chiến dịch admin | Email, ZNS | Marketing |

### 6.3 Quản lý template

- **React Email** (`packages/notifications-templates`), mỗi template là component TSX có props kiểu hoá (zod schema trong `packages/contracts`), song ngữ `vi`/`en` qua file i18n; chọn ngôn ngữ theo `customer.locale`.
- Template là **code** (review qua PR, version theo git). Admin chỉ sửa được **khối nội dung tuỳ biến theo sự kiện** (ví dụ "Lưu ý khi đến địa điểm", markdown giới hạn) lưu ở `notification_event_block(event_id, template, locale, body_md)`.
- Trang admin "Xem trước" render template với dữ liệu mẫu và gửi thử đến email nhân viên.
- Template SMS/ZNS: chuỗi có placeholder, kèm `provider_template_id` đã đăng ký; test kiểm tra độ dài (≤ 160 ký tự không dấu hoặc quy tắc của nhà cung cấp — SMS brandname thường yêu cầu không dấu).

### 6.4 Gửi qua BullMQ

Bảng `notification`:

| Cột | Ghi chú |
|---|---|
| `id`, `idempotency_key` unique | Ví dụ `order_confirmed:{order_id}:email`, `event_reminder_d1:{ticket_owner}:{show_id}:sms`. |
| `channel`, `template`, `locale`, `category` | `category`: `TRANSACTIONAL` / `MARKETING`. |
| `customer_id` null, `recipient` | Email/SĐT đã chuẩn hoá (E.164). |
| `payload jsonb` | Props template. Xoá sau 90 ngày (giữ metadata). |
| `status` | `QUEUED`, `SENDING`, `SENT`, `DELIVERED`, `FAILED`, `SUPPRESSED`, `BOUNCED`. |
| `provider`, `provider_message_id`, `attempts`, `last_error`, `sent_at`, `delivered_at` | |

- Consumer domain event → `INSERT notification ... ON CONFLICT (idempotency_key) DO NOTHING` → enqueue job id = `notification.id`. Hai lớp chống gửi trùng: unique key và job id BullMQ.
- Hàng đợi: `notify.otp` (ưu tiên cao, concurrency riêng), `notify.email`, `notify.sms`, `notify.zns`, `notify.marketing` (rate limit thấp, không bao giờ chặn transactional).
- Retry: backoff mũ bắt đầu 10 giây, tối đa 6 lần (~1 giờ) cho lỗi tạm thời (5xx, timeout, throttling); lỗi vĩnh viễn (địa chỉ sai, bị suppress, mẫu không khớp) → `FAILED` ngay. Job thất bại cuối cùng vào dead-letter, cảnh báo nếu tỉ lệ lỗi > 2%/15 phút.
- Rate limit theo nhà cung cấp (SES send rate, SMS TPS theo hợp đồng) bằng BullMQ limiter.
- `order_confirmed` email chờ PDF tối đa 2 phút (BullMQ flow: parent = email, children = PDF); quá hạn hoặc PDF lỗi → gửi không đính kèm, chỉ link.
- Nhắc D-1 với show lớn (50.000 người): cron tạo job theo lô 1.000, rải đều trong 2 giờ.

### 6.5 Bounce, complaint, trạng thái giao

- SES → SNS → `POST /v1/webhooks/ses` (xác minh chữ ký SNS): `Bounce` loại `Permanent` và `Complaint` → thêm vào `notification_suppression(channel, recipient_hash, reason, created_at)`; `Delivery` → `DELIVERED`.
- Trước khi gửi, kiểm tra suppression: bị suppress → `SUPPRESSED`, không gửi. Ngoại lệ: email transactional bắt buộc (`show_cancelled`) vẫn không gửi tới địa chỉ hard bounce — chuyển sang SMS.
- SMS: webhook DLR của nhà cung cấp `POST /v1/webhooks/sms/{provider}` cập nhật `DELIVERED`/`FAILED`.
- Theo dõi tỉ lệ bounce < 2%, complaint < 0,1% (ngưỡng SES có thể khoá tài khoản).
- Suppression gắn với **địa chỉ**, không với khách hàng: khách đổi email thì địa chỉ mới gửi bình thường.

### 6.6 Hủy đăng ký

- `notification_preference(customer_id PK, marketing_email bool, marketing_sms bool, marketing_zns bool, consent_source, consented_at, updated_at)`; mặc định tất cả `false` cho tới khi khách tích đồng ý (checkbox riêng, không tích sẵn — Nghị định 13/2023).
- Transactional **không** có nút huỷ (khách cần biết đơn, vé, đổi/huỷ show). Email marketing có header `List-Unsubscribe` + `List-Unsubscribe-Post: List-Unsubscribe=One-Click` (RFC 8058) trỏ `POST /v1/public/unsubscribe?token=` (token ký HMAC, không cần đăng nhập) và link trong footer.
- SMS marketing: cú pháp từ chối theo quy định nhà mạng/nhà cung cấp; DLR "STOP" (nếu nhà cung cấp hỗ trợ) cập nhật preference.

---

## 7. API

Theo quy ước §6 spec nền (`/v1`, lỗi chuẩn, Idempotency-Key cho POST thay đổi trạng thái).

### Người mua — `/v1/me`

| Method | Path | Mô tả |
|---|---|---|
| GET | `/me/tickets?upcoming=true` | Danh sách vé hiệu lực theo show, gồm `qr_payload`, `code`, `status`. |
| GET | `/me/tickets/{id}` | Chi tiết vé. |
| GET | `/me/tickets/{id}/pdf` | 302 → CloudFront signed URL (10 phút). `409 TICKET_NOT_ACTIVE` nếu void. |
| GET | `/me/orders/{orderId}/tickets.pdf` | PDF gộp. |
| GET | `/me/tickets/{id}/wallet/apple`, `/wallet/google` | P3. |
| POST | `/me/tickets/{id}/transfers` | P3. Body `{ to_email? , to_phone? }`. Lỗi: `TRANSFER_DISABLED`, `TRANSFER_CUTOFF_PASSED`, `TRANSFER_LIMIT_REACHED`. |
| DELETE | `/me/transfers/{id}` | Người gửi huỷ. |
| POST | `/me/transfers/{token}/accept`, `/reject` | Người nhận. Lỗi `TRANSFER_RECIPIENT_MISMATCH`, `TRANSFER_EXPIRED`. |
| GET/PUT | `/me/notification-preferences` | |

### Admin — `/v1/admin`

| Method | Path | Quyền |
|---|---|---|
| GET | `/admin/shows/{id}/tickets?q=code|email|phone` | `tickets.read` |
| POST | `/admin/tickets/{id}/void` `{ reason }` | `tickets.void` (có cần hai người duyệt hay không: `05-platform-nfr.md` quyết) |
| POST | `/admin/tickets/{id}/reissue` | `tickets.reissue` |
| POST | `/admin/tickets/{id}/resend` `{ channel }` | `tickets.read` |
| GET/POST/PATCH | `/admin/shows/{id}/gates`, `/admin/shows/{id}/checkin-config` | `checkin.config` |
| POST | `/admin/shows/{id}/devices` → `{ device_id, enroll_code, enroll_qr }` | `checkin.device.manage` |
| PATCH | `/admin/devices/{id}` (đổi cổng, nhãn) · POST `/admin/devices/{id}/revoke` | `checkin.device.manage` |
| GET | `/admin/shows/{id}/checkin/stats` · `/checkin/stream` (SSE) · `/checkin/anomalies` · `/checkin/scans.csv` | `checkin.dashboard.view` |
| GET/POST | `/admin/signing-keys`, `/admin/signing-keys/{kid}/retire`, `/revoke` | `security.keys` (2FA lại khi thao tác) |
| GET | `/admin/notifications?recipient=&order_id=` · POST `/admin/notifications/{id}/retry` | `notifications.read` |
| GET/PUT | `/admin/events/{id}/notification-blocks` · POST `/admin/notification-templates/{t}/test` | `notifications.manage` |

### Thiết bị soát vé — `/v1/checkin` (xác thực `Device` token + chữ ký thiết bị)

| Method | Path | Mô tả |
|---|---|---|
| POST | `/checkin/enroll` | Không cần token; dùng `enroll_code`. Rate limit theo IP. |
| GET | `/checkin/bootstrap` | Snapshot đầy đủ (gzip). |
| GET | `/checkin/sync?since=` | Delta + `server_time` + `device_revoked`. |
| POST | `/checkin/scans` | Batch scan, idempotent theo `id`; trả `server_result` từng scan. |
| GET | `/checkin/tickets/{ticketId}` | Tra nhanh khi local không có (§4.5 bước 4). |
| GET | `/checkin/lookup?code=` · `?phone=` | Tra cứu thủ công (phone: P2, chỉ online). |
| POST | `/checkin/heartbeat` | Pin, số scan chờ, phiên bản app (mỗi 30 giây). |

### Webhook / public

`POST /v1/webhooks/ses`, `POST /v1/webhooks/sms/{provider}`, `POST /v1/public/unsubscribe?token=`.

---

## 8. Domain event

Tên/payload event của module khác theo spec sở hữu (`01`, `02`); tên dưới đây là tên dự kiến — nếu `01`/`02` đặt khác thì theo `01`/`02`.

**Tiêu thụ**

| Event | Từ | Xử lý |
|---|---|---|
| `order.paid` | orders | Phát vé (§2.3). |
| `refund.approved` (toàn phần hoặc theo `order_item_ids`, mang `voidReason` = `REFUND` \| `SHOW_CANCELLED`) | orders/payments | Void vé tương ứng với lý do `voidReason`, huỷ transfer đang chờ. Nếu vé đã `CHECKED_IN` → xem §9. |
| `refund.completed` | orders/payments | Gửi `refund_completed`; lưới an toàn: void vé nếu vì lý do nào đó chưa void ở `refund.approved` (idempotent). |
| `show.rescheduled`, `show.venue_changed` | catalog | Gửi `show_changed`; vé giữ nguyên (§9). |
| `show.cancelled` | catalog | Gửi `show_cancelled`; vé **chưa** void cho tới khi hoàn tiền (khách vẫn thấy vé, trạng thái "Suất đã huỷ"); thiết bị chặn bằng cấu hình show đã huỷ. |
| `show_seat.reassigned` (nếu `01` hỗ trợ đổi ghế) | catalog | Phát lại vé với ghế mới. |
| `customer.erased` | identity | Ẩn danh `notification.recipient/payload`; vé giữ lại phục vụ kế toán theo thời hạn luật định. |

**Phát ra**

| Event | Payload chính | Người dùng |
|---|---|---|
| `tickets.issued` | `order_id, show_id, ticket_ids[]` | orders (→ `FULFILLED`), notifications |
| `ticket.voided` | `ticket_id, order_item_id, reason` | notifications, reporting |
| `ticket.reissued` | `old_ticket_id, new_ticket_id, reason` | notifications |
| `ticket.transferred` | `old_ticket_id, new_ticket_id, from, to` | notifications, reporting |
| `ticket.transfer_offered` / `_cancelled` | | notifications |
| `ticket.checked_in` | `ticket_id, show_id, gate_id, scanned_at` | reporting |
| `checkin.duplicate_detected` | `ticket_id, scan_ids[], gate_ids[]` | admin alert |
| `checkin.device_revoked` | `device_id, show_id` | audit |

---

## 9. Edge case

| Tình huống | Xử lý |
|---|---|
| Show đổi giờ (cùng `show_id`) | Vé **vẫn hợp lệ**, không phát lại (QR không chứa giờ). Gửi `show_changed`, PDF render lại nền (giờ mới) cùng `version`. Khách muốn hoàn tiền → chính sách trong `02`. |
| Show đổi địa điểm có sơ đồ khác | `01` gán lại ghế → `show_seat.reassigned` → phát lại vé `version+1`; vé cũ `VOID/REISSUE`; thiết bị nhận qua sync. |
| Event có nhiều suất, khách đến nhầm ngày | `SAI SUẤT`, hiện đúng ngày giờ suất trên vé. |
| Hoàn tiền sau khi thiết bị đã bootstrap | Vé `VOID` có `change_seq` mới → thiết bị online nhận trong ≤ 5 giây. Thiết bị offline vẫn có thể cho vào → scan upload sau có `server_result = VOID`, báo bất thường. Giảm thiểu: `02` nên **chặn hoàn tiền do khách yêu cầu trong N giờ trước show** (mặc định 24 giờ) — xem §11 #6. |
| Hoàn tiền vé đã `CHECKED_IN` | Máy trạng thái spec nền không có `CHECKED_IN → VOID`. Mặc định: từ chối hoàn tiền vé đã vào cổng; ngoại lệ (show bị huỷ giữa chừng) cần admin, xem §11 #2. |
| Consumer `order.paid` chạy hai lần / hai worker song song | `processed_event` PK + unique partial index trên `order_item_id` → chỉ một bộ vé. |
| `order.paid` đến khi order đã `REFUNDED` (thanh toán muộn bị tự hoàn) | `getPaidOrderForFulfilment` trả lỗi trạng thái → không phát vé, ghi log. |
| Không nạp được khoá ký (Secrets Manager/KMS lỗi) khi mở bán | Đơn ở `PAID` chưa `FULFILLED`; khách thấy "Vé đang được phát hành"; job retry; cảnh báo. Không mất vì outbox. |
| Thiết bị bị mất/đánh cắp | Admin `revoke` → server từ chối token ngay (scan upload sau đó bị từ chối nhưng vẫn lưu vào bảng cách ly để tra soát). Dữ liệu trên máy: không PII, chỉ danh sách vé + public key — rủi ro thấp. Nếu show dùng QR động → xoay `show_secret` (§3.4). Máy offline đã bị thu hồi vẫn "quét" được cho tới khi có mạng — chấp nhận, vì không tạo được vé mới. |
| Token thiết bị bị sao chép | Request thiếu chữ ký từ khoá non-extractable của máy gốc → `401 DEVICE_SIGNATURE_INVALID`. |
| Thiết bị mất dữ liệu IndexedDB giữa ca (trình duyệt dọn) | Cần mạng để bootstrap lại; scan chưa upload bị mất → vì thế upload ngay sau mỗi scan khi online, và chuẩn bị máy dự phòng. |
| Đồng hồ thiết bị sai nhiều giờ, không có mạng từ đầu | Dùng offset lần sync cuối; nếu chưa từng sync thì không quét được (bootstrap là bắt buộc). |
| Vé chụp màn hình dùng ở hai cổng cùng online | Cổng thứ hai: delta sync hoặc tra nhanh → `ĐÃ QUÉT lúc … ở cổng …`. |
| Khách có vé phiên bản cũ (trước chuyển nhượng/phát lại) | `STALE_VERSION`/`TRANSFERRED` → VÉ KHÔNG HỢP LỆ, hướng dẫn khách mở "Vé của tôi" mới nhất. |
| Email bounce khi gửi vé | SMS với link "Vé của tôi"; khách đăng nhập OTP SĐT vẫn xem được vé. |
| Khách đổi email trước sự kiện | Nhắc D-1 gửi email mới; vé không đổi. |

---

## 10. Test case

**Đơn vị (`packages/domain/qr`)**
- Encode → decode round-trip cho GA và vé có ghế (seat label 0, 1, 24 byte, UTF-8 nhiều byte).
- Test vector cố định (khoá cố định → chuỗi `DT1:` cố định) chạy trên cả Node và trình duyệt (Playwright) để đảm bảo verify giống nhau.
- Lật 1 bit bất kỳ trong payload hoặc chữ ký → verify thất bại. Sai tiền tố domain → thất bại.
- `fmt` lạ, `seat_len` vượt độ dài thực, chuỗi base45 sai → `MALFORMED`, không throw.
- Mã ngắn (khi có checksum, §2.2; bản Go chưa có): checksum bắt mọi lỗi gõ sai một ký tự và hoán vị hai ký tự kề nhau; chuẩn hoá `O→0`, `I/L→1`.

**Tích hợp (`tickets`)**
- `order.paid` giao hai lần (cùng `event_id`) và hai event khác `id` cùng order → đúng N vé.
- Hai worker xử lý song song cùng order → đúng N vé, không lỗi lặp.
- Ký/nạp khoá giả lập lỗi 3 lần rồi thành công → vé được phát, không vé thiếu chữ ký.
- Order đã `REFUNDED` → không phát vé.
- `tickets.issued` được ghi outbox trong cùng transaction (rollback thì không có event).
- Chuyển nhượng: chấp nhận → vé cũ `TRANSFERRED`, vé mới `version+1`, mã mới; chấp nhận hai lần song song → một vé mới; chấp nhận sau cut-off → lỗi; vé cũ bị quét khi đang pending → transfer `CANCELLED`; người nhận đăng nhập bằng email khác → `TRANSFER_RECIPIENT_MISMATCH`.
- Xoay khoá: vé ký bằng khoá `RETIRED` vẫn verify; thu hồi khoá → job phát lại đủ vé.

**Soát vé (server)**
- Hai scan OK offline từ hai thiết bị, upload theo thứ tự ngược thời gian → `checked_in_at` = scan sớm hơn, scan còn lại `DUPLICATE, conflict=true`, phát `checkin.duplicate_detected`.
- Upload cùng batch hai lần → không tạo scan trùng.
- Scan từ thiết bị đã thu hồi → 401, lưu cách ly.
- Request với token đúng nhưng chữ ký thiết bị sai → 401.
- Delta sync trả vé void phát sinh sau `since`, không trả vé cũ.
- Re-entry: IN → IN (lỗi), IN → OUT → IN (OK), vượt `max_reentries` → `REENTRY_LIMIT`.

**PWA (Playwright + camera giả bằng video chứa QR)**
- Mỗi màn hình kết quả: OK, ĐÃ QUÉT (hiện giờ và cổng), VÉ KHÔNG HỢP LỆ (chữ ký sai / void / transferred / unknown), SAI SUẤT, SAI KHU.
- Chế độ máy bay: bootstrap rồi tắt mạng → quét 100 vé → bật mạng → 100 scan lên server, đúng thứ tự.
- QR giữ trước camera 5 giây → chỉ 1 scan.
- Đo hiệu năng: p95 < 300 ms trên thiết bị chuẩn thấp (chạy thủ công trên máy thật trước mỗi sự kiện lớn: Android tầm trung + iPhone, Safari và Chrome).
- Tra cứu mã ngắn offline; tra theo SĐT khi offline → thông báo cần mạng.

**Thông báo**
- Cùng event gửi hai lần → một `notification`, một email.
- SES trả throttling → retry; trả lỗi địa chỉ → `FAILED` không retry.
- Bounce vĩnh viễn → địa chỉ vào suppression, lần gửi sau `SUPPRESSED`.
- Marketing không gửi khi `marketing_email=false`; transactional vẫn gửi.
- Snapshot render từng template `vi`/`en`; SMS không vượt giới hạn độ dài, không dấu.
- PDF lỗi → email vẫn gửi sau 2 phút, không đính kèm.

**Diễn tập (game day) trước sự kiện lớn đầu tiên:** 10 thiết bị, 2 cổng, ngắt mạng một cổng 10 phút, quét trùng chủ đích bằng ảnh chụp, hoàn tiền một vé giữa ca, thu hồi một thiết bị — xác nhận dashboard và danh sách bất thường đúng.

---

## 11. Đề xuất thay đổi spec nền

1. **Giai đoạn của chuyển nhượng vé không thống nhất.** §1 (non-goals) và §4 "Trạng thái vé" ghi "giai đoạn 2", nhưng bảng §7 đặt chuyển nhượng ở **P3**, trong khi P2 là "Mở bán lớn". Spec này theo bảng §7 (P3). Đề xuất sửa §1 và §4 thành "P3".
2. **Máy trạng thái vé:** (a) làm rõ `VALID → TRANSFERRED` dùng cho chuyển nhượng, còn `VALID → VOID` với lý do `REISSUE` dùng cho phát lại (đổi ghế, thu hồi khoá) — câu "VOID (… / chuyển nhượng phát vé mới)" hiện dễ hiểu nhầm; (b) thêm `CHECKED_IN → VOID` chỉ cho admin hoặc khi show bị huỷ giữa chừng, để hoàn tiền trong trường hợp bất khả kháng không bị máy trạng thái chặn.
3. **Quan hệ `order_item ↔ ticket`:** §4 ghi "1 ticket ↔ 1 order_item". Với chuyển nhượng/phát lại, đề xuất ghi "mỗi order_item có đúng 1 vé **hiệu lực** (`VALID`/`CHECKED_IN`) tại một thời điểm, có thể có nhiều vé lịch sử".
4. **`ticket_type` cần số ngắn trong show** (`ticket_type.seq_no smallint`, unique theo `show_id`) để đưa vào QR thay vì UUID 16 byte. Đề nghị `01-catalog-inventory.md` bổ sung; nếu không, `tickets` tự giữ bảng ánh xạ.
5. **D7 / KMS:** ghi rõ trong spec nền rằng private key Ed25519 nằm trong KMS (hoặc envelope-encrypted nếu KMS không đáp ứng Ed25519/throughput — cần kiểm chứng ở P0), và chỉ process `worker` có quyền ký.
6. **Cut-off hoàn tiền theo yêu cầu khách trước giờ diễn** (mặc định 24 giờ, trừ show huỷ/đổi): giảm cửa sổ "vé đã hoàn tiền nhưng thiết bị offline vẫn cho vào". Thuộc `02`, nêu ở đây vì là ràng buộc an ninh soát vé.
7. **`PAID → FULFILLED`** nên ghi rõ trong spec nền là do event `tickets.issued` kích hoạt (tránh `orders` và `tickets` cùng ghi trạng thái).
