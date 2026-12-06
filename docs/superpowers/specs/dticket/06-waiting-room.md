# dticket — 06. Phòng chờ ảo (Virtual Waiting Room)

> Ngày: 2026-11-15 · Trạng thái: bản 2 (đã sửa theo builder review); đã triển khai trên Go, xem [`docs/system/`](../../../system/README.md) · Giai đoạn: P2
> Spec nền: `../2026-11-15-dticket-design.md` (D3, D5, D11, §5.8). Spec này **thay thế** §4 của `01-catalog-inventory.md`.
> **Cập nhật 2026-11-29 (GO-API-71..75):** phòng chờ là **công tắc của từng sự kiện**: sự kiện chỉ bị gác bởi hàng của chính nó, `main` không còn gác đơn của sự kiện (§3, §7.7, §7.9); người đã có đơn trong checkout được tính vào `maxActive` (§5.3, §6.3).
> **Cập nhật 2026-11-28:** hàng đợi **theo từng sự kiện** chạy song song với hàng `main` (các mục đánh dấu "2026-11-28": §0, §1, §3, §4.1, §5.3, §7, §7.9, §13).
> Liên quan: `02` (tạo đơn, outbox `order.*`), `04` (trang chờ, màn hình admin, quyền `waiting_room.control`), `05` (hạ tầng, WAF, deploy freeze, load test).

---

## 0. Tóm tắt

Phòng chờ là **cửa duy nhất vào checkout** trong các đợt mở bán lớn. Nó hoạt động như bốc số ở ngân hàng:

1. Khách đăng nhập, vào hàng và nhận một **số thứ tự có chữ ký** (queue ticket).
2. Hệ thống công bố một con số chung **"đang gọi đến số N"** qua CDN, làm mới mỗi giây.
3. Trình duyệt tự tính vị trí `seq − N` từ con số chung đó. Ở bước này server không phải xử lý riêng cho từng người.
4. Khi `seq ≤ N`, trình duyệt đổi số lấy **admission token** ở cửa có **van 1** (token bucket theo người mỗi giây).
5. Admission token cho phép giữ chỗ trong 15 phút. Mỗi lượt giữ chỗ còn đi qua **van 2** (ngân sách giữ chỗ theo token và giới hạn chung cho toàn hệ thống).

**Nguồn sự thật:** Redis để chạy nhanh. **PostgreSQL lưu bản sao bền** của mọi số đã phát, mọi admission và mọi lượt thu hồi. Redis mất dữ liệu thì dựng lại từ Postgres.

**Phạm vi (đã chốt với chủ dự án):** ban đầu chỉ **một hàng đợi chung cho tất cả sự kiện** (`queueId = "main"`).

**Cập nhật 2026-11-28:** mỗi sự kiện có thể có hàng đợi **riêng**. Session tạo kèm `eventId` chạy trong hàng `queue_id = eventId` (uuid viết thường); session không gắn sự kiện vẫn chạy trong `main`. Nhiều hàng sự kiện chạy song song với `main`, mỗi hàng có số, rate, van 1 và trạng thái độc lập. Sự kiện nào có phòng chờ thì khách của sự kiện đó chỉ cần admission của hàng đó (§7.9).

**Cập nhật 2026-11-29:** hàng của sự kiện là **công tắc bật/tắt** của nhân viên (§3, §7.7). Sự kiện không có session riêng thì khách mua thẳng, không qua `main`.

---

## 1. Mục tiêu, không làm, coi là thất bại

### Mục tiêu
- Tải vào đường giữ chỗ **không vượt ngân sách cấu hình**: mặc định 70 admission mới mỗi giây và 150 lượt giữ chỗ mỗi giây cho toàn hệ thống. Không phụ thuộc số người đang chờ.
- Chịu **200.000 người chờ đồng thời** mà không phải scale origin.
- **Công bằng:**
  - Người vào trước giờ mở được xếp ngẫu nhiên đều nhau và luôn đứng trước người đến sau giờ mở.
  - Người đến sau xếp theo thời gian đến.
  - Trong nhóm đã được gọi, độ lệch so với thứ tự số **không quá khoảng 10 giây lượng người**.
- Khách **không mất chỗ** khi tải lại trang, đổi tab, mất mạng vài phút, đổi thiết bị (cùng tài khoản), Redis failover, Redis mất dữ liệu, hoặc lộ khoá ký.
- Trang chờ **vẫn hiển thị được** khi API chính hoặc dịch vụ hàng đợi lỗi.
- Ban tổ chức điều khiển trực tiếp. Mọi thao tác có audit.

### Không làm
- Không gác trang xem sự kiện, sơ đồ ghế, ghế trống, trang thanh toán của đơn đã có, hay "Vé của tôi".
- ~~Không làm hàng đợi theo từng sự kiện~~ (2026-11-28: đã làm, xem §3, §4.1). Dữ liệu khoá theo `queueId` từ đầu nên mở rộng không đổi schema.
- Không tự xây hệ thống chống bot.

### Coi là thất bại
- Database quá tải lúc mở bán dù phòng chờ đang bật.
- Một người hợp lệ bị đẩy về cuối hàng vì lỗi hệ thống.
- Có người chen lên trước: sửa số, dùng lại số cũ, hoặc rời hàng rồi quay lại lấy số cũ.
- Redis mất dữ liệu làm cả hàng bị xếp lại.
- Phòng chờ đang bật mà có lúc ai cũng vào được checkout (mở cửa ngoài ý muốn).
- Người chờ không biết chuyện gì đang xảy ra.

---

## 2. Phương án đã cân nhắc

| | A. Hàng đợi từng người trong Redis | **B. Bốc số + con số chung qua CDN (đã chọn)** | C. Dịch vụ có sẵn (Queue-it, Cloudflare) |
|---|---|---|---|
| Lượt hỏi trạng thái | Mọi lượt vào origin: ~5.000 req/s ở 50k người, ~20.000 ở 200k | CDN trả, origin nhận ~1 req/s mỗi POP | Nhà cung cấp lo |
| Vị trí hiển thị | Chính xác | Gần đúng, bù bằng tỉ lệ quy đổi đo thực tế | Gần đúng |
| Phụ thuộc API chính | Có | Không (dịch vụ riêng, trang tĩnh) | Không |
| Chi phí / dữ liệu | Thấp / trong hệ thống | Thấp / trong hệ thống | Phí theo sự kiện hoặc lượt; dữ liệu khách qua bên thứ ba (BVDLCN); Cloudflare đòi chuyển khỏi CloudFront |

**Chọn B**: tải của người chờ không đi vào origin, và phòng chờ sống sót khi API hay Redis gặp sự cố. Cái giá là vị trí chỉ gần đúng.

---

## 3. Kiến trúc

```
                         CloudFront (WAF, Origin Shield)
   ┌──────────────────────────┬──────────────────────────────┬─────────────────────┐
   │ /waiting  (HTML/JS tĩnh, │ GET /wr/v1/status            │ POST /wr/v1/join    │
   │  S3, max-age=60)         │ public, s-maxage=1, swr=2,   │ POST /wr/v1/redeem  │
   │                          │ stale-if-error=300           │ GET/DELETE /wr/v1/me│
   └──────────────────────────┴──────────────┬───────────────┴──────────┬──────────┘
                                             │ (~1 req/s/POP)           │
                                   ┌─────────▼──────────────────────────▼─────────┐
                                   │ apps/queue — role "http" (NestJS + Fastify)  │
                                   └───────┬──────────────────────────┬───────────┘
                                           │                          │ ghi bền (đồng bộ: admission,
                     ┌─────────────────────▼────────┐                 │  thu hồi; batch 1 s: ticket)
                     │ redis-core (wr:main:*)       │       ┌─────────▼──────────────────────┐
                     └─────────────▲────────────────┘       │ PostgreSQL (qua PgBouncer)     │
                                   │                        │ session · ticket · admission · │
                     ┌─────────────┴────────────────┐       │ revocation · serving_log ·     │
                     │ apps/queue — role "controller"│◄────►│ open_batch · flag · audit_log  │
                     │ leader, tick 1 s; job mở cửa │       └────────────────────────────────┘
                     └──────────────────────────────┘
   api (01/02): AdmissionGuard (verify Ed25519 bằng JWKS) + van 2 trên POST /v1/me/orders
   outbox order.paid / order.expired / order.cancelled ──► queue: cập nhật suất checkout
```

- **`apps/queue`**: ứng dụng mới trong monorepo, một image, hai vai trò:
  - `queue-http`: ECS service riêng, tối thiểu 3 task, lên 6 vào ngày mở bán, scale theo CPU.
  - `queue-controller`: 2 task. Một task giữ leader, task kia đứng chờ.
- **Nhiều hàng (2026-11-28):**
  - `queue-http` phục vụ mọi hàng đang sống: mọi route `/wr/v1/*` nhận `q` (mặc định `main`). Mỗi hàng có một "bundle" dịch vụ (store Redis tiền tố `wr:{qid}:`), dựng khi dùng lần đầu. Chỉ `main` và các hàng có session `state <> 'ENDED'` mới có bundle; snapshot các hàng sống làm mới tối đa 1 giây/process. `q` lạ không tốn bộ nhớ, key Redis hay truy vấn PG: `status` trả OFF, các route khác trả `409 WR_OFF`. Bundle của hàng đã kết thúc bị bỏ.
  - `queue-controller` có một **supervisor**: mỗi 2 giây dò các hàng sống, chạy một role (leader, tick, mở cửa, đối soát, cờ bot, khôi phục) cho mỗi hàng cộng `main`. Hàng đã `ENDED` và status `OFF` thì role còn chạy thêm 10 phút (linger) rồi dừng.
  - Phần **toàn cục** vẫn gắn với `main`: sức khoẻ api (`health`) và độ trễ writer; consumer outbox `order.paid` chạy **một lần** (role main, một cursor), nhả đúng admission đã thanh toán (`admissionJti` trong outbox) trong hàng của admission đó; chỉ khi outbox không có `admissionJti` mới nhả theo customer, và chỉ trong `main`.
  - Sự kiện failover Redis (§9.1) được gửi cho mọi hàng sống.
- **Phòng chờ là công tắc của sự kiện (2026-11-29):**
  - **Mỗi sự kiện có tối đa một cổng** = một session sống (`queue_id = eventId`, `state <> 'ENDED'`, unique `wrs_one_live`). **BẬT** = sự kiện có session chưa `ENDED`; **TẮT** = không có.
  - Cổng **không có `closes_at`**: không tự kết thúc theo giờ. Chỉ kết thúc khi nhân viên tắt, khi sự kiện bị huỷ (huỷ sự kiện hoặc suất cuối cùng, `end` ngay trong tx huỷ, audit `WR_GATE_OFF` lý do `EVENT_CANCELLED`) hoặc qua action `end` của session.
  - **BẬT** (`POST /admin/v1/waiting-room/events/{id}/on`): tạo session với `prequeue_at = now()` và `opens_at = max(now(), giờ mở bán sớm nhất của các loại vé thuộc suất chưa huỷ)`, `closes_at = NULL`. Sự kiện phải `PUBLISHED`, `ON_SALE` hoặc `SOLD_OUT` (không thì `409 EVENT_NOT_SELLABLE`). Idempotent; hai lệnh bật song song: bên thua `wrs_one_live` đọc lại và trả session của bên thắng (nếu bên thắng đã kết thúc thì thử tạo lại một lần, vẫn thua thì `409 CONFLICT {reason:"GATE_SWITCHING"}`).
  - **TẮT** (`POST …/off`): cùng ghi PG như action `end` (`ENDED`), không đòi `force` dù còn người xếp hàng; controller áp vào Redis. Người đang xếp hàng thấy "Phòng chờ đã tắt" rồi vào thẳng checkout. Audit `WR_GATE_OFF` với `details.reason` là `ADMIN_OFF` (hoặc `EVENT_CANCELLED` khi huỷ sự kiện); `details.unknown` là cờ boolean riêng, `true` khi không đọc được số người xếp hàng.
  - **`main` không còn gác đơn của sự kiện**: `main` chỉ quyết định đơn có body không đọc được `showId` (handler vẫn từ chối các đơn đó). Phiên bản trước rơi về `main` khi sự kiện không có hàng; nay không.
- **Resolve (2026-11-29, thay bản 2026-11-28):** hàng phục vụ một sự kiện E là hàng của E nếu E có session `state <> 'ENDED'` (kể cả `SCHEDULED`, chưa tới `prequeue_at`: guard chặn bằng `QUEUE_NOT_OPEN`, §7.9). Không có session thì E **không bị gác**: guard cho đơn qua không cần admission; `status?event=E` trả OFF với `qid = E` và `opensAt` null (trang chờ coi là OFF, chuyển thẳng sang checkout). Không bao giờ rơi về `main`.
- Dùng chung `redis-core` (noeviction, cluster mode tắt) và PostgreSQL qua PgBouncer. Module `waiting-room` sở hữu các bảng `waiting_room_*`.
- Controller đăng ký nhận **sự kiện ElastiCache qua SNS** (failover, khởi động lại node) để chạy đối soát (§9.1).

---

## 4. Khái niệm và trạng thái

### 4.1 Phiên mở bán (session)

Mỗi đợt mở bán là một **session**. Mỗi session có `epoch` riêng; ticket và admission của session khác không có giá trị.

**Cổng của sự kiện (2026-11-29):** session tạo bằng API bật/tắt (§3) luôn có `closesAt = null`, và các tham số mặc định như bảng dưới; nhân viên chỉ sửa được `maxActive`, `rate`, `burst`, `admissionTtlS` qua PATCH (lỗi cũ: PATCH `admissionTtlS` trả 500 vì cột `admission_ttl_s` thiếu trong whitelist PG, đã sửa GO-API-75).

**Hàng của session (2026-11-28):** session tạo kèm `eventId` chạy trong hàng `queue_id = eventId`; không kèm thì `queue_id = main`. Mỗi hàng chỉ một session sống (unique `wrs_one_live (queue_id) WHERE state <> 'ENDED'`), nên admin chỉ bị chặn trùng **trong cùng hàng**; session của nhiều sự kiện chạy song song. Admin thao tác trên đúng hàng của session đó. `admissionTtl` (`admissionTtlS`) sửa được bằng PATCH, giá trị mới áp cho người vào từ lúc sửa.

| Trường | Mặc định | Ý nghĩa |
|---|---|---|
| `prequeueAt` | `opensAt − 15 phút` | Bắt đầu nhận người vào hàng. **Từ lúc này mọi checkout cần admission** (§4.2) |
| `opensAt` | (bắt buộc) | Giờ mở: xáo trộn nhóm vào trước, bắt đầu gọi số |
| `closesAt` | null | Tự chuyển `DRAINING` (tuỳ chọn). Cổng của sự kiện không có |
| `rate` | 70 người/s | **Van 1**: số admission mới tối đa mỗi giây |
| `burst` | `rate × 2` | Dung lượng bucket van 1. Tính lại khi đổi `rate`, trừ khi admin đặt riêng |
| `maxActive` | `rate × 300` | Trần số người đang trong checkout. Tính lại khi đổi `rate`, trừ khi đặt riêng |
| `holdRate` | 150 lượt/s | **Van 2 chung**: số lượt `POST /v1/me/orders` tối đa mỗi giây cho toàn hệ thống (theo `05` §5) |
| `holdBudget` | 6 | **Van 2 theo người**: số lần tạo đơn tối đa cho một admission, cách nhau ít nhất 3 giây |
| `admissionTtl` | 900 s | Thời hạn admission token |
| `redeemWindow` | 600 s | Thời gian được đổi vé, tính từ lúc số được gọi, **chỉ tính thời gian hệ thống hoạt động** (§7.3) |
| `autoBrake` | bật | Tự giảm tốc khi hệ thống quá tải (§6.4) |
| `requirePhoneVerified` | bật | |
| `turnstileMode` | `managed` | `managed`: Turnstile khi vào hàng. `strict`: thêm ở bước đổi vé |
| `message_vi`, `message_en` | rỗng | Thông báo cho người chờ |

### 4.2 Máy trạng thái hàng đợi

Postgres dùng thêm `SCHEDULED` (đã lên lịch) và `ENDED` (đã kết thúc). Cả hai đều tương ứng `OFF` trong Redis và với người dùng.

```
 SCHEDULED ──(prequeueAt / "open-prequeue")──► PREQUEUE ──(opensAt / "open")──► OPENING ──(xáo trộn xong)──► ACTIVE ⇄ PAUSED
                                                                                                              │ (pause/resume,
                                                                                                              │  hard-pause)
 ENDED ◄──("end", hoặc DRAINING mà serving ≥ issued và active rỗng)── DRAINING ◄──(closesAt / "drain")───────┘

 Mọi trạng thái trừ SCHEDULED/ENDED ──(Redis mất dữ liệu / failover)──► RECOVERING ──(đối soát xong)──► trạng thái trước đó
```

| Trạng thái | Nhận người mới | Gọi số (đẩy N) | Đổi vé | Checkout cần admission | Đồng hồ `redeemWindow` |
|---|---|---|---|---|---|
| `SCHEDULED`, `ENDED` (= `OFF`) | Không (`WR_OFF`) | — | — | **Không** | — |
| `PREQUEUE` | Có, vào nhóm trước | Không | Không | Có | — |
| `OPENING` | Có, nhận số ngay (đứng sau nhóm trước) | Không | Không | Có | — |
| `ACTIVE` | Có | Có | Có | Có | chạy |
| `PAUSED` | Có | Không | Có, cho người đã được gọi | Có | chạy |
| `PAUSED` + `hardPause` | Có | Không | **Không** (`WR_PAUSED`) | Có | **dừng** |
| `DRAINING` | **Không** (`WR_CLOSED`) | Có, tới hết số đã phát | Có | Có | chạy |
| `RECOVERING` | Không (503) | Không | Không (503) | Có, token đã phát vẫn dùng được | **dừng** |

**Hệ quả của hàng chung:** từ `prequeueAt` tới khi session kết thúc, **mọi** checkout của mọi sự kiện đều cần admission. Mặc định `prequeueAt = opensAt − 15 phút` để rút ngắn khoảng không ai mua được (§15, câu hỏi Q1).

### 4.3 Bản ghi khách trong hàng (customer entry)

Mỗi khách có **một bản ghi duy nhất cho mỗi session**. Mọi luồng đọc và ghi bản ghi này. Ticket trong tay khách chỉ là bản sao có chữ ký.

| Trường | Ý nghĩa |
|---|---|
| `seq` | Số hiện hành. `null` khi đang chờ trong nhóm vào trước |
| `status` | `PRE` · `WAITING` · `ADMITTED` · `USED_UP` · `ABANDONED` · `EXPIRED` · `REVOKED` |
| `firstTryAt` | Lần đầu thử đổi vé **của số hiện hành** (xoá khi cấp số mới) |
| `jti`, `admExp`, `admJwt` | Admission hiện có (lưu nguyên JWT để trả lại idempotent) |
| `holdsUsed` | Số lần tạo đơn đã dùng của admission hiện có |

```
 PRE ──(mở cửa, được gán seq)──► WAITING ──(đổi vé thành công)──► ADMITTED ──(admission hết hạn / trả suất / đơn đã thanh toán)──► USED_UP
 WAITING ──(quá redeemWindow)──► EXPIRED
 PRE/WAITING ──(khách rời)──► ABANDONED
 bất kỳ ──(admin thu hồi)──► REVOKED   (cuối cùng: không vào lại được trong session)
 ABANDONED / EXPIRED / USED_UP ──(join lại)──► WAITING với seq MỚI ở cuối hàng
```

`CALLED` không phải trạng thái được lưu. Đó là `WAITING` với `seq ≤ serving`.

---

## 5. Dữ liệu

### 5.1 Queue ticket (phía client)

`base64url(payload) "." base64url(HMAC-SHA256(key[kid], payload))`. Lưu trong `localStorage` và cookie `dt_wrt` (Secure, SameSite=Lax, Path=/wr).

```json
{ "v": 1, "kid": "wrt-2026-11", "qid": "main", "ep": 7, "cid": "<customerId>",
  "seq": 19105, "iat": 1763640000 }
```

- Ticket chỉ là **bằng chứng phụ**. Ở mọi bước, server so `ticket.seq == entry.seq`. Ticket cũ (của số trước khi rời hàng, hết hạn) bị từ chối với `WR_TICKET_STALE`.
- `seq = null` khi đang ở nhóm vào trước.
- Khoá HMAC lưu trong Secrets Manager, giữ 2 `kid` song song. Lộ khoá thì xoay `kid` và đánh dấu `kid` cũ là bị lộ: ticket ký bằng `kid` cũ không còn được tin, server cấp lại ticket từ bản ghi trong PG khi khách gọi `join` hoặc `me`. **Không ai mất chỗ.**

### 5.2 Admission token

JWT **EdDSA (Ed25519)**, do `queue` ký. `api` kiểm bằng `GET /wr/v1/.well-known/jwks.json` (cache 10 phút).

```json
{ "iss": "dticket-wr", "aud": "dticket-api", "sub": "<customerId>", "qid": "main", "ep": 7,
  "jti": "<uuidv7>", "seq": 19105, "iat": 1763640600, "nbf": 1763640600, "exp": 1763641500 }
```

- Trả trong body và cookie `dt_wr` (httpOnly, Secure, SameSite=Lax, **Path=/v1**). Frontend gửi thêm header `X-Admission-Token`.
- **Không gắn với sự kiện**: trong thời hạn, khách giữ chỗ được ở mọi sự kiện (§15, Q2). Vẫn chịu luật "1 hold đang hiệu lực cho mỗi suất" của `01`, cùng `holdBudget`.
- Lộ khoá Ed25519: xoay `kid`, thu hồi mọi `jti` ký bằng `kid` cũ. Khách `ADMITTED` gọi `redeem` lại và được ký lại token với **cùng `exp`**. Không ai mất quyền.

### 5.3 Redis (`redis-core`, tiền tố `wr:{qid}:`)

`{qid}` là `main` hoặc uuid sự kiện viết thường (2026-11-28). Mỗi hàng có đủ bộ key dưới đây, độc lập với hàng khác. Riêng `health` (sức khoẻ api, độ trễ writer) chỉ ghi ở `wr:main:` và dùng chung cho mọi hàng.

| Key | Kiểu | Nội dung |
|---|---|---|
| `cfg` | HASH | trạng thái, session id, epoch, các tham số §4.1, `brakeFactor`, `hardPause`, `version`, `gen` |
| `boot` | STRING | id ngẫu nhiên, đặt khi khởi tạo hoặc khôi phục. Mất key này nghĩa là Redis đã mất dữ liệu |
| `issued` | STRING | bộ đếm số đã phát |
| `ceiling` | STRING | trần số được phép phát, đã ghi bền trong PG (§5.5). `join` từ chối khi `issued ≥ ceiling` |
| `serving` | STRING | N |
| `activeClock` | STRING | đồng hồ "thời gian hoạt động" (ms). Chỉ tăng khi không `hardPause`/`RECOVERING` |
| `passed` | ZSET | member = `activeClock` tại thời điểm, score = N. Giữ 2 giờ. Biết số nào được gọi lúc nào |
| `pre` | SET | `cid` trong nhóm vào trước |
| `e:{cid}` | HASH | bản ghi khách (§4.3). TTL = hết session + 1 giờ |
| `active` | ZSET | member = `jti` hoặc `carry:{orderId}`, score = `exp`. Người đang trong checkout. Đếm vào `maxActive` cả người đã có đơn (xem `carried`) |
| `carried` | ZSET | (2026-11-29) bản sao của các member `carry:{orderId}` trong `active`, cùng score. Dùng để đếm bằng ZCOUNT, không quét `active` |
| `bucket1` | HASH | token bucket van 1 (`tokens`, `ts`) |
| `door` | ZSET | (GO-API-124) `cid` → lần bị từ chối gần nhất (ms). Người đã gọi đang chờ ở cửa |
| `line` | ZSET | (GO-API-142) `cid` → `seq` của khách `WAITING` có số. Chỉ mục để redeem thấy những số đã gọi đứng trước (§7.3 bước 10a); member cũ (không còn `WAITING` với seq đó) bị dọn dần |
| `bucket2` | HASH | token bucket van 2 chung (`holdRate`) |
| `rv:{jti}`, `rvc:{cid}` | STRING | đánh dấu thu hồi, TTL = `admissionTtl` (jti) hoặc hết session (cid) |
| `stats:{sec}` | HASH | `joins`, `called`, `redeems`, `redeem429`, `abandons`, `holds`, `hold429` theo từng giây, TTL 1 giờ |
| `health` | HASH | `holdP95Ms`, `pgCpu`, `api5xxPct`, `ts` |
| `leader`, `openLock` | STRING | khoá leader và khoá job mở cửa |
| `status` | STRING | JSON dựng sẵn cho `/status` |

**Người đã có đơn (carried, 2026-11-29):** khách có đơn `PENDING_PAYMENT` còn hold chưa hết hạn, mà đơn không gắn với một admission còn sống của session hiện tại (đặt lúc sự kiện chưa gác, hoặc admission của session trước đó khi cổng bị tắt rồi bật lại), vẫn đang chiếm chỗ trong checkout. Mỗi nhịp controller đọc PG (`CarriedOrders`: hold ACTIVE, `expires_at > now()`, đơn `PENDING_PAYMENT`, đơn là carried trừ khi `admission_jti` là một admission còn sống của session hiện tại (chưa `released_at`/`revoked_at`, `expires_at > now()`; jti rỗng, của session cũ, hoặc đã nhả/hết hạn thì vẫn là carried), `o.event_id = E`; sắp theo `expires_at` giảm dần, tối đa 100.000) và đồng bộ vào `active` + `carried` bằng `sync_carried.lua` (có leader fence; thêm theo score = hạn hold, bỏ member không còn trong danh sách, không đụng member là `jti`). `active` còn nguyên khi PG lỗi: member hết hạn theo score. Hàng `main` không có carried. Đếm `maxActive` = `ZCOUNT active` (gồm carried); số liệu hiển thị tách: đang mua = `activeAdmissions` (không gồm carried) + `carried`. Khi hàng kết thúc (DRAINING → OFF/ENDED, hoặc mọi nhịp không còn session sống), `clear_carried.lua` xoá cả hai tập (idempotent).

Mọi thao tác nhiều key chạy bằng **Lua**. Thời gian lấy từ `redis.call('TIME')`, không lấy giờ của task.

### 5.4 PostgreSQL

```sql
CREATE TABLE waiting_room_session (
  id uuid PRIMARY KEY,
  queue_id text NOT NULL DEFAULT 'main',
  epoch int NOT NULL,
  state text NOT NULL CHECK (state IN ('SCHEDULED','PREQUEUE','OPENING','ACTIVE','PAUSED','DRAINING','RECOVERING','ENDED')),
  prequeue_at timestamptz NOT NULL, opens_at timestamptz NOT NULL, closes_at timestamptz,
  rate int NOT NULL CHECK (rate BETWEEN 1 AND 2000),
  burst int, max_active int,                    -- NULL = tính từ rate
  hold_rate int NOT NULL DEFAULT 150, hold_budget int NOT NULL DEFAULT 6,
  admission_ttl_s int NOT NULL DEFAULT 900, redeem_window_s int NOT NULL DEFAULT 600,
  auto_brake boolean NOT NULL DEFAULT true, hard_pause boolean NOT NULL DEFAULT false,
  require_phone_verified boolean NOT NULL DEFAULT true,
  turnstile_mode text NOT NULL DEFAULT 'managed' CHECK (turnstile_mode IN ('managed','strict')),
  message_vi text, message_en text,
  issued_ceiling bigint NOT NULL DEFAULT 0,     -- §5.5
  created_by uuid NOT NULL REFERENCES staff_user(id),
  created_at timestamptz NOT NULL DEFAULT now(), updated_at timestamptz NOT NULL DEFAULT now(),
  UNIQUE (queue_id, epoch)
);
CREATE UNIQUE INDEX wrs_one_live ON waiting_room_session(queue_id) WHERE state <> 'ENDED';

-- Bản sao bền của bản ghi khách. Ghi theo batch mỗi 1 s (join, rời hàng, hết hạn);
-- ghi ĐỒNG BỘ khi mở cửa (gán số nhóm trước) và khi thu hồi.
CREATE TABLE waiting_room_ticket (
  session_id uuid NOT NULL REFERENCES waiting_room_session(id),
  customer_id uuid NOT NULL,
  seq bigint,                                   -- NULL = nhóm trước chưa gán
  status text NOT NULL,
  first_try_at_clock bigint,
  joined_at timestamptz NOT NULL, updated_at timestamptz NOT NULL,
  client_ip inet, device_hash text,
  PRIMARY KEY (session_id, customer_id)
);
CREATE INDEX wrt_session_seq ON waiting_room_ticket(session_id, seq);

-- Ghi ĐỒNG BỘ trước khi trả token (≤ rate ≈ 70 dòng/s).
CREATE TABLE waiting_room_admission (
  jti uuid PRIMARY KEY,
  session_id uuid NOT NULL REFERENCES waiting_room_session(id),
  customer_id uuid NOT NULL, seq bigint NOT NULL, kid text NOT NULL,
  token text NOT NULL,                          -- JWT, để dựng lại e:{cid}.admJwt
  redeemed_at timestamptz NOT NULL, expires_at timestamptz NOT NULL,
  holds_used int NOT NULL DEFAULT 0,            -- đồng bộ từ Redis mỗi 5 s
  released_at timestamptz, revoked_at timestamptz,
  UNIQUE (session_id, customer_id, seq)
);

CREATE TABLE waiting_room_revocation (          -- ghi ĐỒNG BỘ bởi thao tác admin
  session_id uuid NOT NULL, customer_id uuid NOT NULL,
  reason text NOT NULL, by_staff uuid NOT NULL, created_at timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (session_id, customer_id)
);

CREATE TABLE waiting_room_serving_log (         -- controller ghi mỗi 1 s
  session_id uuid NOT NULL, active_clock_ms bigint NOT NULL,
  serving bigint NOT NULL, issued bigint NOT NULL, at timestamptz NOT NULL,
  PRIMARY KEY (session_id, active_clock_ms)
);

CREATE TABLE waiting_room_open_batch (          -- §6.2, để mở cửa chạy lại được khi crash
  session_id uuid NOT NULL, batch_no int NOT NULL,
  base_seq bigint NOT NULL, size int NOT NULL, seed bytea NOT NULL,
  status text NOT NULL CHECK (status IN ('RESERVED','ASSIGNED')),
  PRIMARY KEY (session_id, batch_no)
);

CREATE TABLE waiting_room_flag (
  id uuid PRIMARY KEY, session_id uuid NOT NULL, customer_id uuid NOT NULL,
  rule text NOT NULL, score int NOT NULL, details jsonb NOT NULL,
  status text NOT NULL DEFAULT 'OPEN' CHECK (status IN ('OPEN','REVOKED','DISMISSED')),
  created_at timestamptz NOT NULL DEFAULT now()
);
```

Mọi thao tác admin ghi `audit_log`. Dữ liệu `waiting_room_ticket` và `waiting_room_admission` giữ 90 ngày rồi xoá `client_ip` và `device_hash` (`05` §6, BVDLCN).

### 5.5 Cấp phát số theo khối (chống trùng số sau sự cố)

- Controller giữ `ceiling ≥ issued + 50.000`. Khi khoảng cách tụt dưới 25.000, controller **ghi `issued_ceiling` mới vào PG trước**, rồi mới đặt `ceiling` trong Redis.
- `join` chỉ phát số khi `issued < ceiling`. Nếu chạm trần (controller chết lâu), trả `503 WR_RECOVERING` cho tới khi trần được nâng.
- Khi khôi phục: `issued := issued_ceiling` trong PG. Mọi số đã phát trước sự cố đều nhỏ hơn trần, nên **không bao giờ trùng số**. Cái giá là bỏ trống một đoạn số, và đoạn trống được đẩy N qua nhanh (§6.3).

---

## 6. Bộ điều phối (controller)

### 6.1 Mỗi nhịp (1 giây, `setTimeout` có bù trôi)

```
1. Gia hạn leader (Lua so value, PX 3000). Mất leader → dừng ngay.
2. `boot` thiếu hoặc vừa nhận sự kiện failover qua SNS → RECOVERING (§9.1).
3. Đồng bộ cfg nếu version trong PG mới hơn.
4. Dọn active: ZREMRANGEBYSCORE active/carried -inf now. Rồi đồng bộ người đã có đơn (§5.3) và đọc bộ đếm một lần.
   Làm TRƯỚC bước chuyển trạng thái: một nhịp mở cửa không được cho ai vào khi chưa tính người đang ở checkout.
5. Chuyển trạng thái theo giờ (§4.2). OPENING do job riêng xử lý (§6.2); nhịp không chờ job.
   DRAINING → OFF chờ số người đã được admit về 0 (không tính carried); khi tới ENDED/OFF thì xoá carried.
6. Tăng activeClock thêm Δt (trừ khi hardPause hoặc RECOVERING) và, nếu ACTIVE hoặc DRAINING, tính bước (§6.3),
   N := min(N + step, issued); ZADD passed activeClock N; cộng stats.called. Một Lua có kiểm leader.
7. Giữ ceiling (§5.5).
8. Dựng status JSON (§7.1).
9. INSERT waiting_room_serving_log. Mỗi 5 nhịp: đọc health, cập nhật brakeFactor (§6.4), ghi cfg.
10. Phát metric (§10).
```

**Sau khi tách dịch vụ (GO-API-90, GO-API-91; `docs/system/adr/2026-11-30-services-split.md`):** phòng chờ là dịch vụ riêng (schema `waitingroom`, role `svc_waitingroom`), không đọc bảng của commerce hay catalog. Ngoài vòng tick, queue-controller còn chạy:
- **Các consumer Kafka** (mọi tiến trình controller, cùng group; không phụ thuộc leader của tick): `waitingroom.orders` (topic `dticket.commerce.order.v1`, DLQ sau 5 lần; §7.6), `waitingroom.availability` (availability + event-state → `waitingroom.event_availability`, nguồn của `status.events`, DLQ), `waitingroom.event-state` (event-state → `waitingroom.event_state`, **chặn** khi lỗi, `alert=P1`; §7.7).
- **Người đã có đơn (bước 4)** đọc projection `waitingroom.carried_order` (do `waitingroom.orders` ghi từ `order.created/paid/cancelled/expired`; trạng thái cuối là bia mộ, dọn sau 8 ngày), không còn `JOIN` bảng `hold` / `orders` của commerce. Lần chạy đầu của group chỉ đọc `WR_ORDER_EVENTS_LOOKBACK` (mặc định 30 phút, tối thiểu 15) gần nhất.
- **Relay `waitingroom.outbox`** (leader theo lease `outbox.relay`): trigger của `waitingroom/00003` ghi `waitingroom.session.state` mỗi lần ghi phiên làm đổi thứ guard đọc, và `waitingroom.customer.revoked` / `admission.revoked` mỗi lượt thu hồi, ngay trong tx ghi đó. Commerce dựng `commerce.wr_queue` / `wr_revocation` từ đó (§7.9).
- Rollback: `WR_ORDER_EVENTS=outbox` (poll `commerce.outbox`, carried đọc bảng commerce) và `AVAILABILITY_SOURCE=tables`, cần `backend/migrations/ops/grant-commerce-outbox-to-wr.sql`.

### 6.2 Mở cửa: xáo trộn công bằng nhóm vào trước

Chạy như **job riêng** giữ `openLock` (PX 10 s, gia hạn mỗi 2 s), tách khỏi nhịp. Mọi bước chạy lại được nếu crash:

1. **Lua chốt nhóm** (nguyên tử, một lần): `state = OPENING`; `m = SCARD pre`; `base = INCRBY issued m` − m; `RENAME pre pre:snap`. Từ lệnh này trở đi, người mới vào nhận `INCR issued` ngay, tức **số lớn hơn mọi số của nhóm trước**. Không cần lặp lại bước này.
2. Ghi `waiting_room_open_batch(batch_no=1, base_seq=base+1, size=m, seed=random 32 byte, status=RESERVED)`. Nếu dòng đã tồn tại (chạy lại sau crash) thì dùng lại `base` và `seed` cũ.
3. Đọc `pre:snap`, **sắp `cid` theo thứ tự byte**, rồi xáo trộn Fisher–Yates bằng PRNG xác định từ `seed` (ChaCha20). Cùng seed cho cùng hoán vị, nên chạy lại cho đúng kết quả cũ.
4. Theo lô 5.000: ghi `waiting_room_ticket` (`seq`, `status = WAITING`) bằng `COPY`/upsert **đồng bộ**, rồi cập nhật `e:{cid}` trong Redis.
5. Đặt batch `ASSIGNED`, `DEL pre:snap`, Lua đặt `state = ACTIVE`, tăng `gen`.

Thời gian ước tính cho 100.000 người: dưới 5 giây. Seed, `m` và thời gian được ghi `audit_log` để giải trình tính công bằng.

### 6.3 Bước đẩy N

Mục tiêu: luôn có **vừa đủ** người đã được gọi đang chờ đổi vé, để van 1 chạy hết công suất mà không tích một nhóm lớn tranh nhau ngẫu nhiên.

```
redeemRatio = Σ redeems(t−120s..t−20s) / Σ called(t−120s..t−20s)
              (cùng một cửa sổ cho tử và mẫu; kẹp [0.2, 1.0]; 60 s đầu sau mở dùng 0.8)
effRate     = rate × brakeFactor
backlog     = Σ called(t−60s..t) × redeemRatio − Σ redeems(t−60s..t)   -- người được gọi, dự kiến sẽ đổi, chưa đổi
step        = ceil(effRate / redeemRatio)
nếu backlog > effRate × 10              → step = 0       -- đã đủ người chờ ở cửa, không gọi thêm
nếu ZCARD active ≥ maxActive × 0.9      → step = 0       -- active gồm cả người đã có đơn (carried, §5.3)
nếu effRate == 0                        → step = 0
step        = min(step, issued − N)
-- Đoạn số trống (sau khôi phục, §5.5) hoặc số của người đã rời: không tốn suất, nên khi
-- N nằm trong đoạn trống thì đẩy thẳng tới hết đoạn trong một nhịp.
```

`backlog ≤ effRate × 10` nghĩa là nhóm đã được gọi nhưng chưa đổi vé không vượt khoảng 10 giây lượng người. Trong nhóm này, người nào thử trước thì vào trước **ở van 1** (bucket không xếp theo số). Đây là mức lệch thứ tự **chấp nhận** (§1).

**Sửa GO-API-142 (2026-12-06):** lệch thứ tự này không được áp cho **chỗ trong checkout**. Bước đẩy không tính chỗ trống (`maxActive = 1`, `active = 0` vẫn gọi `rate` số/giây), nên trước đây số 9 thử trước số 8 vài chục ms là chiếm chỗ duy nhất, số 8 nhận `WR_BUSY` hàng phút dù bảng đang gọi số 8 (dev, hàng `01a2350a…`). Nay redeem giữ chỗ trống cho số nhỏ hơn còn sống (§7.3 bước 10a). Không đổi bước đẩy: controller không biết `seq → cid`, chỉ chờ người không tới thì `serving` sẽ đứng tới hết `redeemWindow`.

### 6.4 Phanh sức khoẻ (`autoBrake`)

Mỗi 5 giây controller đọc `health` (từ CloudWatch/OTel, `05` §7) và đặt `brakeFactor` vào `cfg`. Lua van 1 đọc `brakeFactor` từ `cfg`.

| Điều kiện | `brakeFactor` |
|---|---|
| api chết (mọi pod im lặng ≥ 10 s, lỗi toàn cục) | **0** ngay (dừng gọi số và dừng đổi vé mới), cảnh báo P1 |
| api 5xx ≥ 50 % liên tục ≥ 20 s | **0** |
| api 5xx ≥ 20 % (cần ≥ 20 request trong 1 phút) **hoặc** hold p95 > 500 ms **hoặc** PG CPU > 75 % | × 0.7 mỗi lần đánh giá, tối thiểu 0.2 |
| bình thường | tăng +0.1 mỗi 30 s, tối đa 1.0 |
| `health.ts` cũ hơn 30 s | giữ nguyên, không tăng |

Sau khi về 0, chỉ bắt đầu tăng lại khi 5xx < 5 % liên tục 60 giây, bắt đầu từ 0.2.

**GO-API-124 F1 (sửa R1 của stress 2026-12-03):** trước đây "api 5xx > 2 %" (5 lỗi là đủ) đặt 0 cho mọi hàng. Nay: (a) không đếm request mà client đã huỷ (context canceled) và 503 `INVENTORY_BUSY` (back pressure có chủ đích); đếm 500, 502, 504, panic và 503 `SERVICE_UNAVAILABLE` (DB không phục vụ được); (b) tỉ lệ ≥ 20 % trên ≥ 20 request, không còn ngưỡng tuyệt đối; (c) giảm dần ×0.7, sàn 0.2, chỉ về 0 khi api chết hoặc ≥ 50 % kéo dài; (d) đơn của một admission được tính vào `wr:{qid}:apiHealth` của hàng đó, controller mỗi hàng đọc hash của hàng mình; chỉ "api chết" đọc từ `wr:main:apiHealth` (nhịp tim của mọi pod) và áp cho mọi hàng. Admin có thể ghi đè bất kỳ lúc nào (`PATCH autoBrake=false`, đặt `rate`).

---

## 7. API

**Tham số hàng (2026-11-28):** mọi route `/wr/v1/*` nhận query `q` (mặc định `main`; sai định dạng, tức không phải `main` hay uuid viết thường → `400 WR_QUEUE_INVALID`). `q` thuộc hàng không sống → `409 WR_OFF` (riêng `status` trả body OFF). Ticket và admission mang `qid` thật của hàng.

Lỗi theo spec nền §6. Mọi endpoint trừ `/status` và `jwks` cần đăng nhập (access token `identity`, verify qua JWKS).

**Mọi endpoint của `queue-http`:** nếu không đọc được `cfg` (Redis lỗi, hoặc mất dữ liệu nên chưa dựng lại) → `503 WR_RECOVERING` kèm `Retry-After: 5`. **Không bao giờ trả `WR_OFF` khi không chắc chắn.**

### 7.1 `GET /wr/v1/status` (công khai)

Query (2026-11-28): `q=<qid>` hỏi thẳng một hàng, hoặc `event=<uuid>` hỏi hàng đang phục vụ sự kiện đó (theo Resolve, §3); body trả `qid` cho biết client phải dùng `q` nào ở các lần gọi sau. Gửi cả `q` và `event` → `400 WR_QUEUE_INVALID`. Khoá cache nginx/CDN: `$scheme$uri?q=$arg_q&event=$arg_event`. `$arg_*` khớp tên không phân biệt hoa thường và không giải mã giá trị, nên server chỉ trả 200 cho đúng một dạng query: rỗng, `q=<qid>`, hoặc `event=<uuid chữ thường>` (không tham số khác, không %-encoding, không lặp); mọi dạng khác `400 WR_QUEUE_INVALID` với `Cache-Control: no-store` (không vào cache).

Header: `Cache-Control: public, s-maxage=1, stale-while-revalidate=2, stale-if-error=300`. Origin Shield bật.

```json
{ "qid": "main", "ep": 7, "gen": 3, "state": "ACTIVE", "hardPause": false,
  "serving": 18240, "issued": 52311, "advancePerSec": 88.4,
  "opensAt": "2026-12-01T10:00:00+07:00", "redeemWindowSec": 600,
  "message": { "vi": "Hạng GA đã hết vé.", "en": "GA is sold out." },
  "events": [ { "eventId": "…", "slug": "…", "title": "…", "status": "AVAILABLE|LOW|SOLD_OUT" } ],
  "updatedAt": "2026-12-01T10:12:31.000+07:00" }
```

- `gen` tăng mỗi khi mở cửa xong hoặc khôi phục xong. **Client thấy `gen` đổi thì gọi lại `GET /wr/v1/me`**, trễ ngẫu nhiên 0–20 giây. Đây là cách nhóm vào trước lấy số sau khi mở cửa, và cách mọi người tự đồng bộ lại sau sự cố.
- `events`: tối đa 20 sự kiện đang mở bán, lấy từ availability của `01`, cache 5 giây.
- Nếu origin lỗi, CDN trả bản cũ tới 5 phút. Trang chờ thấy `updatedAt` cũ hơn 15 giây thì hiện "Đang kết nối lại…".

### 7.2 `POST /wr/v1/join`

Request `{ turnstileToken?, existingTicket? }`.

1. Rate limit: 5/phút/tài khoản. **Không** giới hạn cứng theo IP ở tầng ứng dụng, vì mạng di động dùng chung IP. WAF chỉ challenge (§8.1).
2. Trạng thái `SCHEDULED`/`ENDED` → `409 WR_OFF`. `DRAINING` → `409 WR_CLOSED`. `RECOVERING` → `503 WR_RECOVERING`.
3. `requirePhoneVerified` mà khách chưa xác minh → `403 PHONE_NOT_VERIFIED`. Tài khoản bị khoá → `403 ACCOUNT_BLOCKED`.
4. **Turnstile:** bắt buộc, trừ khi `existingTicket` hợp lệ (đúng chữ ký, `cid`, `ep`, `kid` chưa bị lộ). Ngoại lệ này để trang chờ tự vào lại hàng sau sự cố mà khách không phải bấm gì.
5. Lua `join(cid, now, ticketSeq?)`. Các nhánh **chạy theo đúng thứ tự này**:

| # | Điều kiện | Kết quả |
|---|---|---|
| 1 | `rvc:{cid}` tồn tại hoặc `e.status = REVOKED` | `403 WR_REVOKED` |
| 2 | `e.status = ADMITTED` và `admExp > now` | trả `ADMITTED` kèm `e.admJwt` |
| 3 | `e.status ∈ {PRE, WAITING}` | trả lại đúng bản ghi hiện có (tải lại trang, đổi thiết bị) |
| 4 | `e` không tồn tại, có `ticketSeq`, và `ticketSeq` khớp `waiting_room_ticket` trong PG | khôi phục bản ghi từ PG (Redis vừa mất dữ liệu). Nhánh này đọc PG, chỉ chạy khi không có `e` và có ticket |
| 5 | `e.status ∈ {ABANDONED, EXPIRED, USED_UP}`, hoặc `e` không tồn tại | cấp mới: `PREQUEUE` → `SADD pre`, `status = PRE`; `OPENING`/`ACTIVE`/`PAUSED` → `seq = INCR issued` (chỉ khi `< ceiling`), `status = WAITING`. **Xoá `firstTryAt`, `jti`, `holdsUsed`** |

   Không có nhánh nào trả lại số cũ cho người đã `ABANDONED`/`EXPIRED`/`USED_UP`.
6. Đẩy thay đổi vào batch ghi `waiting_room_ticket`. Chạy các luật phát hiện bot (§8.2), không đồng bộ.

Response `200`:
```json
{ "ticket": "<signed>", "status": "PRE|WAITING|ADMITTED", "seq": 19105,
  "admission": null, "pollAfterMs": 3000 }
```

### 7.3 `POST /wr/v1/redeem`

Request `{ ticket, turnstileToken? }`. Turnstile bắt buộc khi `turnstileMode = strict`, và với khách bị gắn cờ tới ngưỡng thách thức hoặc có join `TURNSTILE_UNVERIFIED` (§8.1, §8.2). `503 BOT_CHECK_UNAVAILABLE` khi không xác minh được mà không được fail open (§8.1).

Kiểm chữ ký ticket, `cid == sub` của phiên đăng nhập, `ep == epoch`. Rồi Lua `redeem(cid, ticketSeq, now)`, **theo đúng thứ tự**:

| # | Kiểm | Lỗi |
|---|---|---|
| 1 | `rvc:{cid}` hoặc `e.status = REVOKED` | `403 WR_REVOKED` |
| 2 | `e.status = ADMITTED` và còn hạn | trả lại `e.admJwt` (idempotent) |
| 3 | `e.status ∈ {USED_UP, ABANDONED, EXPIRED}` | `410 WR_TICKET_EXPIRED` (khách vào lại hàng) |
| 4 | `e.seq == null` | `409 WR_NOT_YET` (nhóm trước, chưa mở cửa) |
| 5 | `ticketSeq ≠ e.seq` | `409 WR_TICKET_STALE`, `details.ticket` là ticket đúng |
| 6 | `e.seq > serving` | `409 WR_NOT_YET`, `details.serving` |
| 7 | `hardPause` hoặc `brakeFactor = 0`. Khách `WAITING` bị từ chối ở đây vẫn được ghi `door` = now và vào `line` (GO-API-142): dừng lâu không làm mất thứ tự | `503 WR_PAUSED` |
| 8 | Hết hạn: `calledClock = activeClock` đầu tiên trong `passed` có score ≥ `e.seq`; `ref = e.firstTryAt ?? activeClock`; nếu `ref − calledClock > redeemWindow` | đặt `EXPIRED`, `410 WR_TICKET_EXPIRED` |
| 9 | Lần thử đầu: ghi `e.firstTryAt = activeClock` (nếu chưa có) | — |
| 10 | `ZCOUNT active (now, +inf] ≥ maxActive` (admission còn hạn, gồm carried, §5.3) | `429 WR_BUSY` `{reason: CHECKOUT_FULL}` |
| 10a | (GO-API-142) Chỗ trống `free = maxActive − ZCOUNT active` không lớn hơn số người **còn sống** trong `line` có `seq` nhỏ hơn và đã được gọi. Còn sống = có mặt ở cửa (`door`, mọi lần bị từ chối kể cả `WR_PAUSED` và lần hoàn tác) trong 15 s gần nhất; nếu chưa từng thử thì được gọi chưa quá `LineLiveMs` (15 s, `activeClock`; không có bản ghi `passed` = chết). `ZCOUNT line` dưới seq < `free` thì bỏ qua (không quét); ngược lại quét tối đa 200 member thấp nhất, xoá member chết | `429 WR_BUSY` `{reason: QUEUE_AHEAD}`, gợi ý thử lại như `CHECKOUT_FULL` |
| 11 | bucket van 1 (`rate × brakeFactor`/s, `burst`) hết token | `429 WR_BUSY` |
| 12 | Thành công: sinh `jti`, `exp`; `ZADD active`; `e.status = ADMITTED`, `e.jti`, `e.admExp`, `e.holdsUsed = 0` | — |

- Bước 10a: chỗ trống đi theo thứ tự số trong nhóm đã gọi (FIFO), nguyên tử trong một Lua nên đúng với nhiều queue-http. Người không tới giữ chỗ tối đa 15 s; người đã thử rồi bỏ đi giữ chỗ tối đa 15 s sau lần thử cuối. **Cái giá:** mỗi người không tới đứng đầu nhóm làm một chỗ trống bỏ không tối đa 15 s cộng một khoảng gợi ý thử lại (2–10 s) của người sau. Mỗi nhịp controller chạy `prune_line.lua` (leader, ≤ 1.000 member thấp nhất đã gọi) xoá member chết, để nhánh nhanh (`ZCOUNT` < chỗ trống) không bị người không tới chồng lên. Họ quay lại trong `redeemWindow` thì chờ chỗ kế tiếp như mọi người. Mọi lần `429` và lần thử bị từ chối đều ghi khách vào `line` (entry có từ trước GO-API-142).
- Do dùng `activeClock`, **thời gian `hardPause` và `RECOVERING` không bị tính** vào `redeemWindow`. Lần thử đầu nằm trong hạn thì các lần thử lại do `429` không bao giờ làm hết hạn.
- `retryAfterMs` cho `429`: `clamp(1000 × backlog / max(effRate, 1), 500, 5000)`, jitter ±30 %.
- Sau Lua: ký JWT, **INSERT `waiting_room_admission` đồng bộ** (≤ 70 dòng/s). Insert lỗi thì hoàn tác trong Redis (`ZREM active`, `e.status = WAITING`) rồi trả `503`. Ghi `e.admJwt`. Trả `200 { admission, expiresAt }` kèm cookie.

### 7.4 `GET /wr/v1/me`

Trả `{ ticket, status, seq, admission? }`. Dùng khi `gen` đổi, khi client mất ticket, hoặc khi ticket bị báo `WR_TICKET_STALE`. Nếu Redis không có `e:{cid}`, đọc từ PG (giống nhánh 4 của `join`).

### 7.5 `DELETE /wr/v1/me`

`e.status = ABANDONED` (**giữ** `seq` trong bản ghi để thống kê, nhưng không trả lại được), `SREM pre`, tăng `stats.abandons`, ghi batch. Trả `204`.

### 7.5a `POST /wr/v1/release?q=<qid>` (2026-11-28)

Khách rời trang mua vé (bấm "Rời khỏi trang mua vé" hoặc link của trang, đã xác nhận) trả suất ngay. Xác thực như `me`. Chỉ khi `e:{cid}` đang `ADMITTED` với admission đã commit: PG trước (`waiting_room_admission.released_at` + `revoked_at` của **jti đó**, không ghi `waiting_room_revocation`: khách không bị thu hồi), rồi `release_admission.lua` nguyên tử: `ZREM active jti`, `rv:{jti}` đến `exp` của admission (guard từ chối token), `e.status = USED_UP` (vào lại hàng nhận số mới ở cuối), ghi batch. Xoá cookie `dt_wr`. Trả `204`, kể cả khi không có gì để trả (idempotent). Recovery khôi phục `rv:{jti}` từ `revoked_at`; `rvc:{cid}` chỉ từ `waiting_room_revocation`.

### 7.6 Suất checkout

**Từ GO-API-90:** `queue` đọc `order.paid` từ Kafka (group `waitingroom.orders`, topic `dticket.commerce.order.v1`, key orderId), không poll outbox. `order.paid` có `admissionJti` → kết thúc đúng admission đó trong hàng của phiên nó (Lua `release_active.lua` + PG `released_at` + `revoked_at`, xem dưới); không có jti → admission của khách trong `main`. Lỗi lặp lại 5 lần → DLQ `dticket.dlq.waitingroom.orders.v1` (phát lại: `ops/runbooks/dlq-replay.md`); consumer chết hoặc Kafka chết → chỗ chỉ được trả khi admission hết hạn (≤ 900 s). Nhả sau khi trả tiền đo được 0,4–1,7 s.

`queue` tiêu thụ outbox `order.paid` của `02` → **kết thúc admission đã thanh toán** (khách đã mua xong). **Từ GO-API-106 (2026-12-02):** "A vào mua, thanh toán xong nếu thoát ra thì vẫn xếp hàng lại": trước đây chỉ `ZREM active jti`, token còn dùng được tới `exp` (người đã trả tiền vẫn tạo đơn tiếp trong `holdBudget` trong khi người kế tiếp đã được gọi, `maxActive = 1` mà hai người cùng mua). Nay `release_active.lua` (không cần leader) làm như trả suất (§7.5a), chỉ cho **jti đó**:

- `rv:{jti}` đến `exp` của admission (`admExp` của entry; entry đã sang admission khác thì TTL lấy từ `expires_at` trong PG): guard trả `403 ADMISSION_INVALID`, đúng mã của admin thu hồi.
- Chỉ khi `e:{cid}.jti` đúng là jti đó (admission mới hơn của cùng khách không bị đụng tới): `ZREM active jti`, và entry `ADMITTED` → `USED_UP` (trạng thái khác như `REVOKED` giữ nguyên). Trang chờ hiện "Lượt mua của bạn đã kết thúc. Xếp hàng lại để mua tiếp." với nút vào lại hàng; `join` cấp số mới ở cuối hàng (nhánh 5), không trả lại admission cũ.
- PG (sau Redis, cùng transaction với cursor khi poll outbox): `waiting_room_admission.released_at` + `revoked_at` của jti đó. Trigger phát `waitingroom.admission.revoked` → `commerce.wr_revocation`; recovery khôi phục `rv:{jti}` từ `revoked_at`. **Không** ghi `waiting_room_revocation`, **không** `rvc:{cid}`: khách không bị thu hồi, vào lại hàng được.
- Chỉ khi đơn **nêu tên** admission (`admissionJti`). `order.paid` không có `admissionJti` (đơn carried đặt lúc phòng chờ tắt, dòng cũ) khớp theo customer ở `main`, và admission khớp được có thể là admission **mới** khách vừa lấy khi xếp hàng sau khi đặt đơn đó: nhánh này chỉ trả suất như trước GO-API-106 (`ZREM active` khi entry giữ jti đó + `released_at`), **không** `rv:{jti}`, **không** `revoked_at`, entry giữ `ADMITTED` (review GO-API-106).
- Khách carried (`carry:{orderId}`, checkout không qua phòng chờ) không đổi: `order.paid` vẫn chỉ đóng bia mộ của đơn.
- **`maxActive` có thể vượt 1 trong chốc lát:** khách trả đơn 1 khi còn đơn 2 đang `PENDING_PAYMENT` (cùng admission). `ZREM active jti` trả suất ngay, người kế tiếp có thể được gọi; đơn 2 (admission nay đã `revoked_at`) chỉ thành carried (`carry:{orderId}`) ở lần đồng bộ carried kế tiếp (nhịp controller, §5.3). Giữa hai thời điểm đó `active` = maxActive, sau đồng bộ là maxActive + 1, cho tới khi đơn 2 xong hoặc hết hold. Chấp nhận: hold của đơn 2 đã có, khách đó không tạo đơn mới được (token đã chết).
- **Kafka DLQ** (`waitingroom.orders`): bản ghi vào DLQ sau khi nửa Redis đã chạy (`rv:{jti}`, `USED_UP`) mà PG chưa ghi (`released_at`/`revoked_at` vẫn trống) thì PG còn coi admission là sống; nếu Redis mất dữ liệu trước khi phát lại DLQ, recovery dựng lại entry `ADMITTED`, jti vào lại `active` và không có `rv:{jti}`. Phát lại DLQ (`ops/runbooks/dlq-replay.md`) kết thúc lại admission (idempotent).
- Khối lượng sự kiện: mỗi đơn đã thanh toán qua phòng chờ phát một `waitingroom.admission.revoked` (`dticket.waitingroom.revocation.v1`) → một dòng `commerce.wr_revocation`. Sự kiện mang `expiresAt` (từ GO-API-106 review): guard chỉ nạp dòng chưa hết hạn vào danh sách PG (nạp lại mỗi 30 s mỗi tiến trình api), `guard.CleanupRevocations` xoá dòng admission đã hết hạn mỗi giờ; bảng `waiting_room_admission` (rollback `wrpg`) cũng chỉ đọc `expires_at > now()`.

`order.expired`/`order.cancelled` **không** giải phóng suất, vì khách vẫn đang dùng quyền mua (huỷ đơn xong vẫn chọn lại được trong hold budget). Suất được giải phóng khi khách mua xong, khi khách rời trang mua vé (§7.5a) hoặc khi token hết hạn. Nhờ vậy `active` luôn khớp số người còn quyền tạo đơn. Muốn mua thêm sau khi đã thanh toán thì xếp hàng lại.

### 7.7 Admin (`/v1/admin/waiting-room/*` trên `api`, quyền `waiting_room.control`, step-up 2FA cho thao tác ghi)

| Method & path | Mục đích |
|---|---|
| `GET /sessions`, `POST /sessions` | Xem, lên lịch session. Không cho trùng với session đang chạy **trong cùng hàng** (2026-11-28). `GET` liệt kê qua mọi hàng, lọc bằng `?eventId=`; `POST` nhận `eventId` để chạy trong hàng của sự kiện |
| `PATCH /sessions/{id}` | Đổi `rate`, `holdRate`, `holdBudget`, `maxActive`, `burst`, `admissionTtlS`, `message`, `autoBrake`, `closesAt`, `turnstileMode`. Đổi `rate` quá ±50 % phải xác nhận thêm. `burst`/`maxActive` đang tính từ `rate` thì tính lại |
| `POST /sessions/{id}/actions/{open-prequeue\|open\|pause\|hard-pause\|resume\|drain\|end}` | Điều khiển. `end` khi còn người trong hàng đòi `force=true` và lý do |
| `GET /sessions/{id}/live` | Số liệu §10.1 (SSE, hoặc poll 2 s) |
| `POST /sessions/{id}/revoke` `{customerIds[], reason}` | Ghi `waiting_room_revocation` (đồng bộ), đặt `rvc:{cid}` và `rv:{jti}`, `e.status = REVOKED`, `ZREM active`. Chặn khách (`BlockCustomer`) thu hồi ở **mọi hàng sống** (2026-11-28) |
| `GET /sessions/{id}/flags`, `POST …/flags/{flagId}/dismiss` | Nghi bot (§8.2) |
| `GET /sessions/{id}/report` | Báo cáo sau đợt (§11.3) |

**Công tắc của sự kiện (2026-11-29, trên queue-http, cùng quyền và proxy `/admin/v1/waiting-room/`):**

| Method & path | Mục đích |
|---|---|
| `GET /events/{id}` | `{on, session\|null, live:{waiting, activeAdmissions, carried, maxActive, unavailable?}}`. Số liệu chỉ của session đang sống (không phải session cũ trong cfg Redis); toàn 0 khi tắt. Redis không đọc được thì vẫn `200` từ PG, số liệu 0 và `live.unavailable = true` |
| `POST /events/{id}/on` | Body tuỳ chọn `{maxActive?, rate?, burst?, admissionTtlS?}` (khoá lạ, kể cả `closesAt`, → `400`). Trả `200` session. Idempotent |
| `POST /events/{id}/off` | `200 {on:false, session}`; `session = null` nếu đã tắt. Idempotent |

Lỗi: `404 EVENT_NOT_FOUND`, `409 EVENT_NOT_SELLABLE {details.status}` (sự kiện không `PUBLISHED`/`ON_SALE`/`SOLD_OUT`), `409 CONFLICT {reason:"GATE_SWITCHING"}` (đang bị bật/tắt ở nơi khác), `400` sai tham số. Các route `/sessions` ở trên vẫn dùng được (tab admin chỉ gọi PATCH để sửa cài đặt).

`api` ghi PG trước rồi tăng `version`. Controller áp dụng trong vòng 1 giây.

**Từ GO-API-91 (tách dịch vụ):** công tắc đọc trạng thái sự kiện ở `waitingroom.event_state` (FOR SHARE; consumer `waitingroom.event-state` nạp từ snapshot `catalog.event.state`), không đọc `catalog.event`. Phòng chờ chưa có trạng thái của sự kiện (vừa tạo / vừa publish, trễ ~1 s) → `503 EVENT_STATE_PENDING` (`Retry-After: 1`); vừa đổi trạng thái → có thể `409 EVENT_NOT_SELLABLE` theo trạng thái cũ. Sự kiện thành `CANCELLED` / `ENDED` → consumer tự kết thúc phiên sống của nó (audit `WR_GATE_OFF`, lý do `EVENT_CANCELLED` / `EVENT_ENDED`, actor hệ thống); catalog không còn ghi bảng phòng chờ. Bật cổng: sau khi commit phiên, queue-http ghi dấu `wr:{eventId}:armed` = `<epoch>:<sessionId>` để guard chặn ngay cả khi controller chưa ghi cfg; ghi dấu lỗi → `503 WR_RECOVERING` (`details.reason = GATE_NOT_ARMED`), bật lại (idempotent) để ghi lại. Tắt cổng và controller (khi kết thúc phiên trong Redis) xoá dấu.

### 7.8 Mã lỗi

`WR_OFF` 409 · `WR_CLOSED` 409 · `WR_RECOVERING` 503 · `WR_PAUSED` 503 · `WR_NOT_YET` 409 · `WR_TICKET_STALE` 409 · `WR_TICKET_EXPIRED` 410 · `WR_TICKET_INVALID` 400 · `WR_REVOKED` 403 · `WR_BUSY` 429 · `WR_QUEUE_INVALID` 400 (2026-11-28) · `BOT_CHECK_FAILED` 403 · `PHONE_NOT_VERIFIED` 403 · `ACCOUNT_BLOCKED` 403 · `RATE_LIMITED` 429.

Admin công tắc (2026-11-29): `EVENT_NOT_FOUND` 404 · `EVENT_NOT_SELLABLE` 409 · `GATE_SWITCHING` 409 (`CONFLICT` kèm `reason`).

Phía `api`: `ADMISSION_REQUIRED`, `ADMISSION_INVALID`, `ADMISSION_EXPIRED` (403, giữ tên của `01`/`04`), `HOLD_BUDGET_EXCEEDED` (429), `INVENTORY_BUSY` (503, có sẵn của `01`).

### 7.9 `AdmissionGuard` và van 2 (trên `api`)

**Phạm vi:** chỉ `POST /v1/me/orders` của `02`. Đây là endpoint duy nhất tạo hold (hold và đơn được tạo trong cùng một lệnh). Các endpoint thanh toán của đơn đã có, xem đơn và huỷ đơn **không** bị gác. Admission hết hạn giữa chừng không chặn được việc thanh toán một đơn đang giữ.

0. **Chọn hàng (2026-11-28, sửa 2026-11-29):** guard đọc body đơn (cùng giới hạn 1 MiB như handler, vượt → `413`), lấy `showId` → `eventId` (cache 30 giây; show lạ cache âm 1 giây), rồi Resolve(event) (cache 1 giây). Nếu không lấy được Resolve mới, dùng giá trị cũ tối đa 30 giây, quá hạn → `503`. **Một sự kiện chỉ bị gác bởi session của chính nó; `main` không bao giờ gác đơn của sự kiện.** Kết quả:
   - **Sự kiện không có session `state <> 'ENDED'` (cổng TẮT):** đơn qua **không cần admission** (và không qua van 2); token gửi kèm, nếu có, bị bỏ qua, `admission_jti` của đơn là NULL.
   - **Cổng chưa mở:** session `state <> 'ENDED'` mà `prequeue_at > now()` → `409 SALES_CLOSED {reason:"QUEUE_NOT_OPEN", prequeueAt, opensAt}` (RFC 3339), bất kể `main`. Đọc cùng lần, cùng cache với Resolve. `status?event=` trả status của chính hàng sự kiện (OFF kèm `opensAt`); trang chờ hiện "Hàng chờ chưa mở. Mở lúc …", không chuyển trang, không đòi đăng nhập, vẫn poll. Thông điệp: "The waiting room for this event is not open yet."; web hiện thêm liên kết "Vào hàng chờ" và giữ admission. Guard chặn từ `prequeue_at`, còn countdown của trang đếm tới `opensAt`; hai mốc lệch nhau chỉ là hiển thị.
   - **Cửa sổ go-live / kết thúc:** PG đã chỉ hàng của sự kiện (tới `prequeue_at`) nhưng `wr:{qid}:cfg.state` trong Redis còn `OFF` (controller chưa tick, hoặc vừa kết thúc) → `503 INVENTORY_BUSY {retryAfterS:1}` (web đếm ngược theo `Retry-After`), **bất kể trạng thái `main`** và dù đơn có admission nào. Cửa sổ khoảng 1–2 giây. (Không cho qua không hàng, không rơi về `main`.)
   - **Cổng BẬT và Redis đã sống:** các bước 2–6 chạy theo `qid` của sự kiện.
   - **Body không đọc được `showId` hay show lạ:** `main` quyết định như trước (handler từ chối các đơn này sau đó).
1. **Trạng thái:** đọc `wr:{qid}:cfg.state` (cache trong process 1 giây). Bước này chỉ cho qua khi `qid = main` đang `OFF` (đơn không rõ sự kiện); với hàng của sự kiện, `OFF` đã được xử lý ở bước 0 (cổng tắt: cho qua, cửa sổ go-live: 503), nên **một hàng đang `OFF` không bao giờ "cho qua" một đơn của sự kiện đã có session**.
   - Không đọc được Redis → dùng trạng thái đọc được gần nhất. Nếu process chưa từng đọc được, đọc `waiting_room_session` trong PG (cache 5 s): có session đã tới `prequeue_at` mà chưa `ENDED` thì coi là đang bật.
   - **Không bao giờ coi là `OFF` khi không chắc.**
2. **Token:** lấy từ `X-Admission-Token` hoặc cookie `dt_wr`. Thiếu → `ADMISSION_REQUIRED`, `details.queueUrl = "/waiting?return=/checkout/{slug}&event={eventId}"` (2026-11-28: thêm `event` để trang chờ vào đúng hàng).
3. **Verify:** EdDSA bằng JWKS; `iss`, `aud`; `exp`/`nbf` với leeway 5 s; `ep ==` epoch hiện tại; `sub ==` customer đang đăng nhập; **`qid` của admission == hàng đã Resolve** (claim thiếu coi là `main`; 2026-11-28). Sai → `ADMISSION_INVALID` (admission của hàng khác trả `403 ADMISSION_INVALID`). Hết hạn → `ADMISSION_EXPIRED`.
4. **Thu hồi:** kiểm `rv:{jti}`, `rvc:{sub}` (cache 1 s). Redis lỗi → dùng danh sách thu hồi tải từ PG mỗi 30 giây (`waiting_room_revocation` và `waiting_room_admission.revoked_at`).
5. **Van 2 theo người:** Lua trên `e:{sub}`: `holdsUsed < holdBudget` và lần trước cách ít nhất 3 s, thì tăng `holdsUsed`. Sai → `429 HOLD_BUDGET_EXCEEDED`. Redis lỗi → bộ đếm trong process theo `jti` (mỗi task một ngân sách; chấp nhận lỏng hơn khi sự cố).
6. **Van 2 chung:** bucket `bucket2` (`holdRate`/s). Hết → `503 INVENTORY_BUSY`, `Retry-After: 1`. Redis lỗi → limiter trong process, mỗi task được `holdRate / số task api`.

Câu "fail closed" (D5) nghĩa là: khi có sự cố, **không ai mới vào được checkout**, còn người đã có admission hợp lệ vẫn mua tiếp được, trong giới hạn của van 2.

**Sau khi tách dịch vụ (GO-API-91):** guard chạy trong commerce và không đọc bảng `waiting_room_*`. Mọi chỗ "đọc PG" ở trên (Resolve của bước 0, trạng thái của bước 1 khi chưa từng đọc được Redis, danh sách thu hồi của bước 4) đọc projection `commerce.wr_queue` (mỗi hàng một dòng, áp khi `(epoch, version)` lớn hơn) và `commerce.wr_revocation`, do consumer `commerce.wr-projection` (**chặn** khi lỗi, `alert=P1`) nạp từ `waitingroom.session.state` / `*.revoked`. Trễ đo được ≤ 1 s cộng cache 1 s (`TestProjectionLagBound`). Để không mở cửa vì projection chậm: khi `wr_queue` không có phiên sống của sự kiện, guard đọc thêm cfg Redis `wr:{eventId}:cfg` và dấu `wr:{eventId}:armed` (một round trip, chỉ khi làm mới cache 1 s của sự kiện); cfg hoặc dấu chỉ một phiên mà projection chưa thấy kết thúc → sự kiện bị gác như khi đọc bảng (log WARN, `dticket_guard_gate_from_cfg_total`). Dấu cũ bị bỏ qua khi projection đã có epoch đó ở `ENDED`. Redis chết **và** projection chậm cùng lúc thì guard chỉ còn projection (lỗi kép, chấp nhận). Khoá Redis và Lua dùng chung giữa guard và phòng chờ nằm ở `internal/contracts/wrredis`. Rollback: `GUARD_QUEUE_SOURCE=wrpg` (đọc thẳng `waitingroom.waiting_room_*`, cần `backend/migrations/ops/grant-wr-to-commerce.sql`).

---

## 8. Chống bot và công bằng

### 8.1 Lớp phòng thủ

| Lớp | Biện pháp |
|---|---|
| Biên (WAF, `05` §6) | `/wr/v1/join`, `/redeem`: luật theo IP ở mức cao (300/5 phút), hành động **challenge** chứ không block, vì mạng di động dùng chung IP. Bot Control Targeted. `AnonymousIpList` → challenge |
| Danh tính | Bắt buộc đăng nhập. Số điện thoại đã xác minh, một số cho một tài khoản, chặn đầu số ảo |
| Thử thách | Turnstile khi vào hàng. Thêm khi đổi vé ở chế độ `strict` |
| Ràng buộc | Ticket, admission và bản ghi khách đều gắn `cid`. Mỗi tài khoản một bản ghi mỗi session |
| Giới hạn mua | `holdBudget`, `customer_show_quota`, "1 hold đang hiệu lực cho mỗi suất" (`01`) |
| Phát hiện | §8.2 → `waiting_room_flag` → người thu hồi |

**Turnstile trên trang chờ (GO-API-132).** Trước "Vào hàng chờ" trang chờ dùng widget Turnstile **managed** (`appearance: interaction-only`, `execution: execute`, `refresh-expired: manual`: widget nằm yên, chỉ chạy thử thách khi một lần join / redeem xin token, không giải ngầm trong lúc khách chờ; đa số khách không thấy gì, ô kiểm chỉ hiện khi Cloudflare chưa chắc, lúc đó dòng "Xác minh bạn không phải bot…" hiện; `theme: auto`, vi/en, cỡ `compact` khi màn hình hẹp), action `wr-join`, **token mới cho mỗi lần join** (dùng một lần, sống ~300 s); `BOT_CHECK_FAILED` → reset widget. Redeem gửi token action `wr-redeem` khi server đòi (phiên `strict`, hoặc `403 BOT_CHECK_FAILED {reason: FLAGGED}`); trang không biết `turnstileMode` nên lần đầu không mang token, bị từ chối thì giải rồi thử lại một lần, các lần sau luôn mang. Bị từ chối xác minh ở redeem (`BOT_CHECK_*` không phải 5xx) → chờ 5 s, gấp đôi tới 30 s trước lần tự thử tiếp, nút "Thử lại" thử ngay. **Không lấy được token** (script bị chặn / không tải kịp, widget lỗi) → trang gửi `turnstileToken: "unavailable"`. Site key lúc build `VITE_TURNSTILE_SITE_KEY` (cùng biến với web); không có thì trang gửi token dev `pass` (chỉ verifier mock nhận; mock nhận cả token giả `XXXX.DUMMY.TOKEN.XXXX` của site key thử nghiệm).

Kiểm phía server (`TURNSTILE_MODE=real`): siteverify (pool kết nối riêng, keep-alive, tái dùng phiên TLS) với `secret`, `response`, `remoteip`, `idempotency_key`; chờ tối đa 2 s. Qua khi `success`, `action` đúng, `hostname` thuộc `TURNSTILE_HOSTNAMES` (dev mặc định `localhost,127.0.0.1,dticket-dev.dcompa.online`; **production bắt buộc đặt**, không có thì không khởi động) và `challenge_ts` không cũ quá 300 s (+30 s lệch giờ). Đọc body với mọi status. Secret thử nghiệm Cloudflare chỉ được nhận ngoài production (bỏ qua kiểm action/hostname/thời gian).

**Cầu dao Cloudflare (breaker) trên queue-http** (sau review N1–N3). **Chỉ probe chủ động quyết định.** Mỗi 10 s mỗi tiến trình queue-http gọi siteverify bằng secret của mình với một response cố định, qua pool kết nối riêng nhỏ, context nền và timeout riêng 2 s: lỗi mạng / DNS / TLS / quá giờ / 5xx = không khoẻ; mọi câu trả lời dưới 500 có body (kể cả 4xx, 429) = khoẻ. Kết quả của các lần gọi thật **không bao giờ mở breaker** (client điều khiển được 429, `internal-error`, hay việc quá hạn 2 s của chính ta khi bị dồn): một lần gọi không được trả lời (lỗi mạng, quá hạn, 5xx; 429 và `internal-error` tính là đã trả lời) chỉ xin một probe ngay, tối đa một probe thêm mỗi 2 s mỗi tiến trình. Mỗi tiến trình bỏ phiếu: "không khoẻ" sau 3 probe hỏng liên tiếp, "khoẻ" lại sau 2 probe tốt liên tiếp; phiếu chỉ được ghi khi có kết quả probe, vào hash `wr:turnstile:votes` (trường = instance, giá trị `u:<ms>` / `h:<ms>`; trường cũ hơn 30 s coi như không có; không ai xoá phiếu của tiến trình khác). **Mở toàn cục** = ít nhất 2 phiếu không khoẻ và đa số tuyệt đối trong các phiếu còn sống (chỉ một tiến trình sống thì một phiếu là đủ). Mỗi tiến trình đọc phiếu bằng một HGETALL, cache tối đa 2 s; Redis không trả lời thì theo phiếu của chính nó. Một tiến trình mà probe của nó hỏng trong khi toàn cục vẫn đóng thì trả 503 ngay không gọi siteverify, và **không** nhận token `"unavailable"`. Mỗi lần trạng thái toàn cục đổi, tiến trình đổi được khoá `wr:turnstile:state` (SET … GET) ghi log (ERROR khi mở), bản ghi `limit` (`rule=turnstile.breaker`, `OPEN`/`CLOSED`) — đúng một lần; gauge `dticket_wr_turnstile_breaker_open` theo cách nhìn của từng tiến trình. Số lần gọi siteverify đồng thời mỗi tiến trình tối đa 256; vượt thì 503 + `Retry-After`, không tính vào sức khoẻ.

**Chính sách lỗi Turnstile** (bảng trên không nói tới sự cố Cloudflare; quyết định GO-API-132, sau review):
- **Từ chối (fail closed), `403 BOT_CHECK_FAILED`:** token rỗng, sai, hết hạn, đã dùng (`timeout-or-duplicate`), sai action/hostname, `challenge_ts` cũ; mọi 4xx khác 429 và mọi câu trả lời không phải JSON siteverify. Không gì client gửi tạo ra được "Cloudflare không trả lời". Bot gọi thẳng `/wr/v1/join` không có token hợp lệ luôn bị từ chối khi Cloudflare khoẻ.
- **Secret sai** (`invalid-input-secret` / `missing-input-secret`): log ERROR, `dticket_turnstile_misconfigured_total`, `503 BOT_CHECK_UNAVAILABLE` (không bao giờ fail open, không bao giờ 403 hàng loạt).
- **siteverify không trả lời** (lỗi mạng, quá 2 s, 5xx, 429, `internal-error`) khi **breaker đóng**: `503 BOT_CHECK_UNAVAILABLE` + `Retry-After: 2`, khách thử lại; không fail open. Token `"unavailable"` khi breaker đóng: `403 BOT_CHECK_UNAVAILABLE` ("cho phép challenges.cloudflare.com / tắt trình chặn rồi thử lại").
- **Breaker mở** (Cloudflare sập thật: script và siteverify cùng host nên cả hai cùng mất): join mang token `"unavailable"` hoặc token siteverify không xét được thì **fail open**, để sự cố Cloudflare không dừng đợt bán. Mỗi lần: bản ghi `limit` (`rule=turnstile`, `FAIL_OPEN`, `BOT_CHECK_UNAVAILABLE`), `dticket_wr_turnstile_total{outcome="wr-join.fail_open"}`; dấu `u:{cid}` trong `wr:{qid}:fl:{sessionId}:score` được **ghi đồng bộ trước khi trả lời join** (ghi lỗi → 503, không vào hàng), cờ `TURNSTILE_UNVERIFIED` (điểm 0, `waiting_room_flag`) ghi sau. **Chấp nhận:** trong lúc Cloudflare sập, bot cũng gửi được `"unavailable"` và vào hàng không qua Turnstile; vẫn còn đăng nhập + SĐT đã xác minh, rate limit theo tài khoản và edge, mỗi tài khoản một bản ghi, và cờ để người thu hồi.
- **Redeem:** phiên `strict` và khách bị gắn cờ theo điểm (F7) **không bao giờ fail open**: siteverify không trả lời hoặc token `"unavailable"` → `503 BOT_CHECK_UNAVAILABLE` + `Retry-After` (thử lại tới khi Cloudflare về), không admission. Khách chỉ có dấu `TURNSTILE_UNVERIFIED` (điểm dưới ngưỡng F7) phải qua Turnstile ở redeem; được fail open **chỉ khi breaker đang mở**; breaker đóng thì như trên (503 / 403).
- **Bảo đảm, và giới hạn:** khi Cloudflare khoẻ, không join nào vào hàng mà không qua Turnstile. Khách vào hàng lúc Cloudflare sập bị thách thức ở redeem nếu Cloudflare đã về; nếu vẫn sập thì được qua. Redis mất dữ liệu / FLUSH / khôi phục làm mất dấu `u:{cid}`: khách đó redeem không bị thách thức (chế độ suy giảm; dòng cờ trong PG vẫn còn cho người kiểm).
- Đòn bẩy vận hành trong lúc Cloudflare sập: **phiên `strict` từ chối mọi redeem (503) cho tới khi Cloudflare về; chuyển phiên sang `managed` (`PATCH /sessions/{id}` `turnstileMode`) để tiếp tục cho vào.** Ngược lại, nghi bot tràn vào lúc sập: chuyển sang `strict` (dừng admission), hoặc lọc `/flags` theo `TURNSTILE_UNVERIFIED` và thu hồi theo lô.
- Ghi dấu `u:{cid}` mà không có recorder hoặc phiên không có `sessionId` → join bị 503 (không bao giờ vào hàng mà không có dấu). Đọc dấu / điểm lỗi ở redeem → coi như chưa xác minh (bị thách thức).

### 8.2 Luật phát hiện (chỉ gắn cờ, không tự thu hồi)

| Luật | Điều kiện | Điểm |
|---|---|---|
| `IP_FANOUT` | Một IP có trên 8 tài khoản vào hàng trong 10 phút | 30 |
| `DEVICE_FANOUT` | Một `device_hash` có trên 3 tài khoản | 50 |
| `NEW_ACCOUNT_BURST` | Tài khoản tạo dưới 24 giờ, vào hàng trong 2 phút đầu PREQUEUE, cùng dải /24 với trên 20 tài khoản mới khác | 40 |
| `SUPERHUMAN_REDEEM` | Đổi vé dưới 300 ms sau khi được gọi, lặp lại trên ≥ 3 tài khoản cùng thiết bị (GO-API-124: không tính theo IP) | 40 |
| `TURNSTILE_LOWSCORE` | Turnstile báo tương tác bất thường | 20 |

Tổng điểm từ 60 trở lên được đưa lên đầu danh sách. Thu hồi do người quyết định.

**Thách thức khi đổi vé (GO-API-124 F7):** khách có tổng điểm cờ trong phiên ≥ `WR_FLAG_CHALLENGE_SCORE` (mặc định 50: `DEVICE_FANOUT` một mình, hoặc `IP_FANOUT` kèm một tín hiệu khác; `IP_FANOUT` một mình thì không, vì CGNAT) không bị chặn nhưng phải qua Turnstile ở `POST /wr/v1/redeem`; không qua → `403 BOT_CHECK_FAILED {reason: FLAGGED}`, không có admission, không tốn gì. Điểm lưu ở Redis `wr:{qid}:fl:{sessionId}:score` (mỗi luật cộng một lần). Đặt đơn: giữ chế độ `CHECKOUT_TURNSTILE` hiện có.

### 8.3 Nhóm vào trước

- Ai vào hàng trong `PREQUEUE` cũng có cơ hội như nhau, nên vào sớm không có lợi.
- Từ T-60 phút, trang sự kiện nhắc "Đăng nhập sẵn để vào hàng chờ", để tải OTP được trải đều.

---

## 9. Sự cố và khôi phục

### 9.1 Redis mất dữ liệu hoặc failover

**Phát hiện**, khi xảy ra một trong các trường hợp:
- `boot` không còn.
- `issued` nhỏ hơn `issued` trong `waiting_room_serving_log` mới nhất.
- Controller nhận sự kiện ElastiCache failover hoặc reboot qua SNS.

Failover có thể mất vài trăm ms ghi gần nhất mà không thiếu key nào, nên **mọi failover đều đi qua đối soát**.

**Đối soát:**
1. `state = RECOVERING`, tăng `gen` (client sẽ gọi `me`/`join` lại khi thấy `gen` đổi). `activeClock` dừng.
2. Dựng từ PG, **ghi đè lên Redis nếu PG mới hơn hoặc Redis thiếu**:
   - `cfg` lấy từ session.
   - `serving` và `passed` lấy từ `waiting_room_serving_log`: bản ghi mới nhất, và các bản ghi 2 giờ gần nhất.
   - `issued := max(Redis.issued, issued_ceiling)` (§5.5). `ceiling` được nâng tiếp.
   - `e:{cid}` cho người có `status ≠ PRE`, lấy từ `waiting_room_ticket`. Bản ghi PG có thể trễ tối đa 1 s; người vào hàng trong giây đó được khôi phục qua nhánh 4 của `join` khi trang chờ tự gọi lại.
   - `pre` lấy từ `waiting_room_ticket` có `status = PRE`.
   - Admission (`active`, `e.admJwt`, `e.status = ADMITTED`) lấy từ `waiting_room_admission` còn hạn. **Admission đã ghi đồng bộ, nên không ai được cấp admission hai lần.**
   - Thu hồi (`rvc`, `rv`) lấy từ `waiting_room_revocation` và `admission.revoked_at`.
   - `holdsUsed` lấy từ `waiting_room_admission.holds_used`. Giá trị có thể trễ tối đa 5 s, nên ngân sách có thể dư vài lần; chấp nhận.
3. Đặt `boot` mới. Nếu trước đó đang ở `OPENING`, chạy lại job mở cửa (§6.2, chạy lại cho đúng kết quả cũ). Trở lại trạng thái trước đó, tăng `gen`, ghi `audit_log`, cảnh báo P1.

Thời gian mục tiêu: dưới 60 giây với 200.000 bản ghi.

**Kết quả:** không ai mất vị trí. Không số nào bị phát trùng. Không admission nào bị cấp hai lần. Không bot đã bị thu hồi nào quay lại được.

### 9.2 Các trường hợp khác

| Sự cố | Hành vi |
|---|---|
| `queue-http` sập toàn bộ | `/status` từ CDN (stale-if-error), trang chờ hiện "Đang kết nối lại…", client thử lại với backoff. Không ai mất chỗ |
| Controller mất leader | Task dự phòng nhận trong ≤ 3 s. Job mở cửa đang chạy dở được chạy lại an toàn (§6.2) |
| Hai bên cùng nghĩ mình là leader | Mọi lệnh ghi `serving`, `cfg` và `activeClock` đều kiểm leader id trong cùng Lua |
| PG không ghi được | `redeem` trả 503 (admission bắt buộc ghi đồng bộ). `join` vẫn chạy, batch giữ trong bộ nhớ, ghi lại khi PG về. Cảnh báo P1. Nếu quá 30 s, controller chuyển `hardPause` (cũng vậy khi ticket writer trễ > 30 s). **Tự tiếp tục (GO-API-136):** khi nguyên nhân khoẻ liên tục `WR_AUTO_RESUME_HEALTHY_S` (mặc định 60 s, `0` = tắt; mỗi tick một lệnh ghi PG thành công, không lệnh PG nào lỗi, lag ≤ 30 s; lỗi là đếm lại, đổi leader cũng đếm lại), leader gỡ `hardPause` theo đúng đường `resume` của admin (CAS, `hard_pause_cleared_at`, trạng thái giữ nguyên), audit `WR_AUTO_RESUME`. Session ghi ai dừng (`hard_pause_auto`, `hard_pause_reason`, `hard_pause_at`); `hard-pause` của admin không bao giờ tự gỡ. Admin GET session / cổng sự kiện trả khối `health` (`pg`, `redis`, `writerLagMs`, `hardPause{on,auto,reason,since}`, `autoResume{healthySince,resumesAt}`), từ báo cáo leader ghi mỗi tick vào `wr:{qid}:queueHealth` (TTL 10 s). Trang chờ: `hardPause` mà trạng thái không phải `PAUSED` = sự cố kỹ thuật, tự tiếp tục |
| `api` chậm hoặc lỗi | Phanh tự động (§6.4). Người đã có admission vẫn mua trong giới hạn van 2 |
| Một sự kiện hết vé | `status.events[].status = SOLD_OUT`, admin đặt `message`. Chỉ còn sự kiện đã hết vé → `drain`/`end` |
| Nhiều tab | `BroadcastChannel` chọn một tab chính để poll. Ticket dùng chung qua `localStorage` |
| Đổi thiết bị | `join` trả lại bản ghi hiện có (nhánh 3) |
| Mất mạng vài phút | Không có heartbeat, nên không ảnh hưởng. Số được gọi trong lúc mất mạng vẫn còn `redeemWindow` |
| Lộ khoá ticket hoặc khoá admission | Xoay `kid` (§5.1, §5.2). Server cấp lại từ PG. Không cần session mới |

---

## 10. Giám sát

### 10.1 Số liệu

| Metric | Kiểu | Ghi chú |
|---|---|---|
| `wr_state`, `wr_gen` | gauge | |
| `wr_issued`, `wr_serving`, `wr_waiting = issued − serving`, `wr_pre_count` | gauge | |
| `wr_joins_per_sec`, `wr_called_per_sec`, `wr_redeems_per_sec`, `wr_redeem_429_per_sec`, `wr_abandons_per_sec` | gauge | trung bình 10 s |
| `wr_redeem_ratio`, `wr_backlog` | gauge | §6.3 |
| `wr_active_admissions`, `wr_max_active` | gauge | |
| `wr_holds_per_sec`, `wr_hold_budget_429`, `wr_hold_global_503` | gauge | van 2 |
| `wr_brake_factor`, `wr_effective_rate` | gauge | |
| `wr_eta_last_seconds` | gauge | thời gian chờ ước tính của người cuối hàng |
| `wr_status_origin_rps` | gauge | mục tiêu dưới 50 |
| `wr_controller_tick_lag_ms`, `wr_pg_batch_lag_ms` | histogram | |
| `wr_ceiling_headroom` | gauge | `ceiling − issued` |
| `wr_flags_open` | gauge | |

### 10.2 Cảnh báo

| Cảnh báo | Điều kiện | Mức |
|---|---|---|
| Controller đứng | `tick_lag > 3 s`, hoặc không có leader trên 5 s khi đang bật | P1 |
| Đang khôi phục | vào `RECOVERING` | P1 |
| Batch PG trễ | `pg_batch_lag > 5 s` | P1 |
| Trần số sắp chạm | `ceiling_headroom < 10.000` | P1 |
| Phanh về 0 | `brake_factor == 0` | P1 |
| CDN không cache `/status` | `status_origin_rps > 200` trong 1 phút | P2 |
| Van 2 nghẹt | `hold_global_503 > holdRate × 0.5` trong 2 phút | P2 (cân nhắc giảm `rate`) |
| Tỉ lệ quy đổi thấp | `redeem_ratio < 0.3` trong 5 phút khi ACTIVE | P3 |

---

## 11. Vận hành

### 11.1 Cấu hình khuyến nghị cho đợt mở bán lớn

| Tham số | Giá trị | Cách chọn |
|---|---|---|
| `rate` | 70 | Theo `05` §5. Hạng GA nóng bật 8 bucket (spec nền §5.1) |
| `holdRate` | 150 | Khoảng 2 lượt tạo đơn cho mỗi admission mới, nằm trong ngân sách hold của `05` |
| `holdBudget` | 6 | Đủ cho đổi ý chọn ghế vài lần |
| `maxActive` | 21.000 | `rate × 300` |
| `prequeueAt` | T-15 phút | Ngắn để giảm thời gian không ai mua được |
| `redeemWindow` | 600 s | |
| `admissionTtl` | 900 s | Lớn hơn 10 phút giữ chỗ cộng thời gian chọn ghế |

### 11.2 Runbook ngày mở bán (bổ sung `05` §7)

| Mốc | Việc |
|---|---|
| T-7 ngày | Tạo session, rà cấu hình, diễn tập trên staging với k6 (§12.2), diễn tập failover Redis |
| T-24 h | Deploy freeze (`05`), bao gồm `apps/queue`. `queue-http` lên 6 task |
| T-60 phút | Trang sự kiện nhắc đăng nhập. Kiểm `/status` có cache trên CDN |
| T-15 phút | Tự chuyển PREQUEUE. **Từ lúc này mọi checkout cần admission.** Theo dõi `wr_pre_count`, OTP/s |
| T0 | Tự chuyển OPENING rồi ACTIVE. Theo dõi `wr_effective_rate`, hold p95, PG CPU. Van chính là `rate` |
| Khi một hạng hết vé | Cập nhật `message` |
| Khi mọi sự kiện đang mở bán đã hết | `drain`, rồi `end` |
| T+6 h | Xem báo cáo, mở deploy |

| Triệu chứng | Làm gì |
|---|---|
| Hold p95 > 500 ms kéo dài dù phanh đã giảm | Giảm `rate` 30 % |
| `hold_global_503` cao | Giảm `rate` (ít người vào hơn) chứ không tăng `holdRate` |
| Cổng thanh toán lỗi hàng loạt | `pause`, đặt `message`. Không dùng `hard-pause` |
| Nghi bot tràn | `turnstileMode = strict`, xem `/flags`, thu hồi theo lô |
| Cloudflare sập (`dticket_wr_turnstile_breaker_open` = 1) | Join không token đang fail open (§8.1). Phiên `strict` từ chối mọi redeem: chuyển sang `managed` để tiếp tục cho vào; sau sự cố lọc `/flags` theo `TURNSTILE_UNVERIFIED` |
| API sập hoàn toàn | `hard-pause` (đồng hồ `redeemWindow` dừng, không ai mất lượt), đặt `message` |

### 11.3 Báo cáo sau đợt mở bán

Gồm: số người vào hàng (nhóm trước và sau giờ mở), số được gọi, số đổi vé, tỉ lệ quy đổi, thời gian chờ p50/p95/p99, số đơn thành công trong số người được vào, số cờ bot và số đã thu hồi, các lần phanh, tạm dừng hay khôi phục, và seed xáo trộn.

---

## 12. Kiểm thử

### 12.1 Tự động (CI)

| # | Loại | Ca kiểm |
|---|---|---|
| W1 | unit | Ticket: sửa `seq` → sai chữ ký; sai `cid` hoặc `ep` → từ chối; `kid` bị lộ → không được tin |
| W2 | unit (fast-check) | Bước đẩy §6.3: `step ≥ 0`; N không vượt `issued`; `step = 0` khi `backlog > effRate × 10`, khi `active ≥ 0.9 × maxActive`, khi `effRate = 0` |
| W3 | integration (Redis thật) | `join` idempotent: 1.000 lần song song cùng `cid` → một số |
| W4 | integration | Thứ tự nhánh `join`: rời hàng rồi vào lại kèm ticket cũ → **số mới, lớn hơn**; bị thu hồi rồi vào lại → `WR_REVOKED`; hết hạn rồi vào lại → số mới và đổi vé được (không bị chặn bởi trạng thái cũ) |
| W5 | integration | `redeem` bằng ticket cũ (số nhỏ hơn số hiện hành) → `WR_TICKET_STALE` |
| W6 | integration | Mở cửa: 10.000 người nhóm trước và 500 người đến trong OPENING → mọi người nhóm trước có số nhỏ hơn; chi-square phân phối thứ tự, p > 0.01 |
| W7 | integration | Mở cửa crash ở mỗi bước (sau Lua chốt, giữa các lô, trước ACTIVE) → chạy lại cho **cùng hoán vị**, không trùng số, không ai thiếu số |
| W8 | integration | Van 1: 5.000 lượt đổi vé đồng thời, `rate = 70`, `burst = 140` → tổng thành công ≤ `burst + rate × t` |
| W9 | integration | `redeemWindow` theo `activeClock`: hard-pause 20 phút → người đã được gọi trước đó vẫn đổi được vé; `429` liên tục không làm hết hạn |
| W10 | integration | Backlog: `redeemRatio` giả lập 0.2 → nhóm đã gọi chưa đổi vé không vượt `effRate × 10` |
| W11 | integration | Mất Redis (`FLUSHALL`) ở PREQUEUE, OPENING, ACTIVE → khôi phục: không ai mất số; số mới > mọi số cũ; không admission trùng; người bị thu hồi vẫn bị chặn; `passed` đúng nên `redeemWindow` đúng |
| W12 | integration | Failover giả lập (mất ghi 500 ms cuối, không mất `boot`) + sự kiện SNS → đối soát; người vừa có admission không được cấp lần hai |
| W13 | integration | `AdmissionGuard`: thiếu token, hết hạn, sai `sub`, `ep` cũ, bị thu hồi → đúng mã lỗi. Redis lỗi: state lấy từ PG → vẫn gác; token hợp lệ qua; danh sách thu hồi từ PG vẫn chặn |
| W14 | integration | Van 2: một admission gọi tạo đơn 20 lần trong 10 s → tối đa `holdBudget` lượt, cách nhau ≥ 3 s; 1.000 admission đồng thời → tổng ≤ `holdRate`/s |
| W15 | integration | Leader: kill leader → task khác nhận trong ≤ 3 s; không có hai bên cùng ghi `serving` |
| W16 | E2E (Playwright) | PREQUEUE → OPENING → `gen` đổi → lấy số → được gọi → đổi vé → giữ chỗ → thanh toán (mock), kể cả tải lại trang, hai tab, và `FLUSHALL` Redis giữa chừng |

### 12.2 Load test (k6, bổ sung `05` §5)

| Kịch bản | Mô tả | Tiêu chí đạt |
|---|---|---|
| `wr-prequeue-storm` | 100.000 VU join trong 5 phút cuối PREQUEUE, 30 % trong 30 s cuối | p95 join ≤ 300 ms, 5xx < 0.1 %, batch PG trễ < 2 s |
| `wr-open` | Mở cửa với 100.000 người nhóm trước | ACTIVE trong ≤ 5 s; lượt `/me` dàn đều, đỉnh ≤ 10.000 req/s |
| `wr-steady` | 200.000 VU poll `/status` mỗi 3 s qua CloudFront (staging) | origin < 50 req/s; dữ liệu cũ nhất ≤ 3 s |
| `wr-redeem-spike` | `rate` 70 → 300 → 70 | đổi vé/s bám `rate × brakeFactor`, sai số ≤ 5 % |
| `wr-hold-abuse` | 5 % admission là bot gọi tạo đơn liên tục | tổng lượt tạo đơn ≤ `holdRate`; p95 giữ chỗ của người thật ≤ 300 ms |
| `wr-brake` | Bơm trễ giả vào đường giữ chỗ (p95 600 ms) | `brakeFactor` giảm trong ≤ 10 s, phục hồi dần |
| `wr-redis-failover` | Ép failover ElastiCache giữa chừng | không ai mất chỗ (đối chiếu log ticket của VU); ACTIVE lại trong ≤ 60 s; không admission trùng |

---

## 13. Mở rộng sau (không làm bây giờ)

- ~~Một hàng cho mỗi sự kiện~~ **Đã làm 2026-11-28** (§3 Resolve, §4.1, §7, §7.9): `qid` trong ticket/admission, guard kiểm `qid` theo sự kiện của `showId`, trang chờ theo `qid` (ticket localStorage `dt_wr_ticket:<qid>`, kênh `dt-wr:<qid>`; `main` giữ tên cũ `dt_wr_ticket`, `dt-wr`), controller chạy một role mỗi hàng.
- Web Push khi đến lượt (iOS chỉ hỗ trợ trên PWA đã cài).
- Nhóm ưu tiên (thành viên, mã mời) có dải số riêng được gọi trước.

---

## 14. Thay đổi cần đưa vào các spec khác

| Spec | Thay đổi |
|---|---|
| Spec nền | D5 và §3, §5.8 (đã cập nhật). Bổ sung: phòng chờ có **van 2** trên `POST /v1/me/orders` |
| `01` | §4 trỏ sang `06` (đã cập nhật) |
| `02` | `POST /v1/me/orders` gắn `AdmissionGuard` + van 2 (§7.9). Thêm mã `HOLD_BUDGET_EXCEEDED`. Các endpoint thanh toán, huỷ, xem đơn không gác |
| `04` | (2026-11-28) trang chờ đọc `event`, poll `status?event=`, gửi `?q=` (bỏ khi `main`); link chờ có `&event=`; chi tiết sự kiện công khai có `id`. `/waiting` thay `/waiting/{eventSlug}`, tham số `return`. Poll `/wr/v1/status` mỗi 3 s; gọi `/wr/v1/me` khi `gen` đổi. Cookie `dt_wr` Path=/v1. Màn hình admin là mục riêng "Phòng chờ" (§7.7) |
| `05` | Thêm service `queue-http` và `queue-controller`. CloudFront behavior `/wr/v1/status` + Origin Shield. WAF §8.1 (challenge, không block theo IP). SNS ElastiCache events → controller. Bảng capacity §5: poll phòng chờ đi qua CDN mỗi 3 s (không còn ~3.300 req/s vào Redis); join giới hạn theo tài khoản, không theo show. Metric, cảnh báo §10, k6 §12.2 |

---

## 15. Câu hỏi cho chủ dự án

| # | Câu hỏi | Mặc định đang dùng |
|---|---|---|
| Q1 | Từ `prequeueAt` tới hết session, **không ai mua được vé của bất kỳ sự kiện nào** nếu không qua hàng chờ, kể cả sự kiện nhỏ. | **Đã chốt (15/11/2026):** chấp nhận, `prequeueAt` = T-15 phút |
| Q2 | Một admission cho phép mua ở mọi sự kiện trong 15 phút. | Chấp nhận (là hệ quả của hàng chung) |
