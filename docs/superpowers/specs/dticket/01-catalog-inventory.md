# dticket — 01. Catalog, Inventory, Waiting room

> Ngày: 2026-11-15 · Trạng thái: bản nháp chờ duyệt; đã triển khai một phần trên Go (ghi 2026-12-06), xem [`docs/system/`](../../../system/README.md), code thắng khi lệch
> Spec nền: `../2026-11-15-dticket-design.md` (thắng khi mâu thuẫn). Tài liệu này chỉ thêm chi tiết cho module `catalog`, `inventory`, `waiting-room`.
> Liên quan: `02-orders-payments.md` (sở hữu `order`, `order_item`, `OrderStateMachine`, endpoint `POST /v1/me/orders`), `04-frontend-apps.md` (UI sơ đồ ghế), `05-platform-nfr.md` (hạ tầng, load test).

---

## 0. Quy ước chung

- PostgreSQL 16. Mọi bảng có `id uuid PRIMARY KEY` (UUIDv7 sinh phía app), `created_at timestamptz NOT NULL DEFAULT now()`, `updated_at timestamptz NOT NULL DEFAULT now()` — **không nhắc lại** trong DDL bên dưới.
- Tiền: `bigint` VND (D12). Thời gian: `timestamptz`.
- Mọi so sánh hết hạn dùng **`now()` của Postgres**, không dùng đồng hồ của process app (chống lệch giờ).
- Extension: `unaccent`, `pg_trgm`, `citext`.
- Quyền sở hữu bảng (quy tắc ranh giới module §3):

| Module | Bảng |
|---|---|
| `catalog` | `category`, `venue`, `venue_section`, `seat`, `event`, `event_slug_history`, `show`, `ticket_type`, `media_asset` |
| `inventory` | `show_seat`, `hold`, `hold_line`, `customer_show_quota`, `ticket_type_bucket` (tuỳ chọn) |
| `waiting-room` | chuyển sang `06-waiting-room.md` (dịch vụ `apps/queue`, bảng `waiting_room_*`) |

Ghi chú: `ticket_type.held_count/sold_count` nằm vật lý trên bảng của `catalog` (theo §5 spec nền) nhưng **chỉ `inventory` được ghi** hai cột này. `catalog` ghi các cột còn lại.

---

## 1. Catalog — schema

### 1.1 Danh mục, địa điểm, ghế vật lý

```sql
CREATE TABLE category (
  slug        text NOT NULL UNIQUE CHECK (slug ~ '^[a-z0-9-]{2,60}$'),   -- 'hoa-nhac', 'the-thao'
  name_vi     text NOT NULL,
  name_en     text NOT NULL,
  sort_order  int  NOT NULL DEFAULT 0,
  is_active   boolean NOT NULL DEFAULT true
);

CREATE TABLE venue (
  name           text NOT NULL,
  address        text NOT NULL,
  province_code  text NOT NULL,              -- mã tỉnh/thành theo danh mục hành chính, vd '79' (TP.HCM)
  city_name      text NOT NULL,              -- hiển thị
  lat            numeric(9,6), lng numeric(9,6),
  timezone       text NOT NULL DEFAULT 'Asia/Ho_Chi_Minh',
  viewbox        jsonb NOT NULL DEFAULT '[0,0,2000,1500]',   -- hệ toạ độ sơ đồ [minX,minY,w,h]
  background_media_id uuid REFERENCES media_asset(id),     -- SVG nền (sân khấu, lối đi), tuỳ chọn
  status         text NOT NULL DEFAULT 'DRAFT' CHECK (status IN ('DRAFT','ACTIVE','ARCHIVED')),
  layout_version int  NOT NULL DEFAULT 1                     -- tăng mỗi lần sửa section/seat
);

CREATE TABLE venue_section (
  venue_id     uuid NOT NULL REFERENCES venue(id) ON DELETE CASCADE,
  code         text NOT NULL CHECK (code ~ '^[A-Z0-9_-]{1,20}$'),   -- 'A', 'VIP-L', 'GA-FLOOR'
  name         text NOT NULL,
  kind         text NOT NULL CHECK (kind IN ('SEATED','GA_AREA','STAGE','DECOR')),
  geometry     jsonb NOT NULL,      -- {"path":"M10 10 L200 10 ... Z","label":{"x":105,"y":40}}
  priority     int  NOT NULL DEFAULT 100,   -- nhỏ = tốt hơn, dùng cho best-available
  sort_order   int  NOT NULL DEFAULT 0,
  UNIQUE (venue_id, code)
);

CREATE TABLE seat (
  venue_id      uuid NOT NULL REFERENCES venue(id),
  section_id    uuid NOT NULL REFERENCES venue_section(id) ON DELETE RESTRICT,
  row_label     text NOT NULL,                  -- 'A', 'AA', '12'
  seat_number   text NOT NULL,                  -- '1', '12A'
  row_order     int  NOT NULL,                  -- thứ tự hàng tính từ sân khấu (0 = gần nhất)
  pos_in_row    int  NOT NULL,                  -- ghế kề nhau vật lý chênh đúng 1; qua lối đi chênh >= 2
  x             real NOT NULL, y real NOT NULL, -- tâm ghế trong viewbox
  rotation      real NOT NULL DEFAULT 0,
  is_accessible boolean NOT NULL DEFAULT false,
  attributes    jsonb NOT NULL DEFAULT '{}',    -- {"obstructed":true,"companion":true}
  is_deleted    boolean NOT NULL DEFAULT false, -- xoá mềm; ghế đã được show tham chiếu không xoá cứng
  UNIQUE (section_id, row_label, seat_number),
  UNIQUE (section_id, row_label, pos_in_row)
);
CREATE INDEX seat_venue_idx ON seat (venue_id) WHERE NOT is_deleted;
```

### 1.2 Sự kiện, suất diễn, loại vé

```sql
CREATE TYPE event_status AS ENUM ('DRAFT','PUBLISHED','ON_SALE','SOLD_OUT','ENDED','CANCELLED');

CREATE TABLE event (
  slug              text NOT NULL UNIQUE CHECK (slug ~ '^[a-z0-9]+(-[a-z0-9]+)*$'),
  title             text NOT NULL CHECK (length(title) BETWEEN 3 AND 200),
  title_en          text,
  summary           text NOT NULL DEFAULT '',          -- <= 300 ký tự, dùng cho meta description mặc định
  description_html  text NOT NULL DEFAULT '',          -- đã sanitize (allowlist) khi lưu
  category_id       uuid NOT NULL REFERENCES category(id),
  tags              text[] NOT NULL DEFAULT '{}',
  organizer_name    text NOT NULL,                     -- tên hiển thị (đơn vị tổ chức / đối tác)
  age_min           smallint CHECK (age_min BETWEEN 0 AND 21),
  cover_media_id    uuid REFERENCES media_asset(id),
  gallery_media_ids uuid[] NOT NULL DEFAULT '{}',
  seo_title         text, seo_description text,
  status            event_status NOT NULL DEFAULT 'DRAFT',
  is_listed         boolean NOT NULL DEFAULT true,     -- false = chỉ vào được qua link
  sale_opens_at     timestamptz,                       -- mốc đếm ngược + mốc mở phòng chờ
  first_show_at     timestamptz, last_show_ends_at timestamptz,  -- denormalize từ show (trigger), cho lọc/sắp xếp
  province_code     text,                              -- denormalize từ venue của show đầu tiên
  hold_ttl_seconds  int NOT NULL DEFAULT 600 CHECK (hold_ttl_seconds BETWEEN 120 AND 1800),
  max_tickets_per_customer_per_show int NOT NULL DEFAULT 10 CHECK (max_tickets_per_customer_per_show BETWEEN 1 AND 100),
  published_at      timestamptz, cancelled_at timestamptz, cancel_reason text,
  search_vector     tsvector GENERATED ALWAYS AS (
                      setweight(to_tsvector('vn', coalesce(title,'')), 'A') ||
                      setweight(to_tsvector('vn', coalesce(title_en,'')), 'A') ||
                      setweight(to_tsvector('vn', array_to_string(tags,' ')), 'B') ||
                      setweight(to_tsvector('vn', coalesce(organizer_name,'')), 'B') ||
                      setweight(to_tsvector('vn', coalesce(summary,'')), 'C')) STORED
);
CREATE INDEX event_search_idx  ON event USING gin (search_vector);
CREATE INDEX event_title_trgm  ON event USING gin (f_unaccent(lower(title)) gin_trgm_ops);
CREATE INDEX event_listing_idx ON event (status, first_show_at) WHERE is_listed;
CREATE INDEX event_category_idx ON event (category_id, first_show_at) WHERE is_listed;

CREATE TABLE event_slug_history (            -- slug cũ → 301 sang slug mới
  old_slug   text PRIMARY KEY,
  event_id   uuid NOT NULL REFERENCES event(id),
  changed_at timestamptz NOT NULL DEFAULT now()
);  -- slug duy nhất trên event.slug ∪ old_slug: advisory xact lock theo slug khi ghi (migration 00007)

CREATE TYPE show_status AS ENUM ('SCHEDULED','CANCELLED','ENDED');

CREATE TABLE show (
  event_id          uuid NOT NULL REFERENCES event(id),
  venue_id          uuid NOT NULL REFERENCES venue(id),
  name              text,                              -- 'Đêm 1', null nếu chỉ 1 suất
  starts_at         timestamptz NOT NULL,
  ends_at           timestamptz NOT NULL CHECK (ends_at > starts_at),
  doors_open_at     timestamptz,
  status            show_status NOT NULL DEFAULT 'SCHEDULED',
  has_seating       boolean NOT NULL DEFAULT false,
  seats_materialized_at timestamptz,                   -- thời điểm copy seat → show_seat
  seatmap_version   text,                              -- hash nội dung file geometry trên S3
  seatmap_key       text,                              -- 'seatmaps/{showId}/{version}.json'
  max_tickets_per_customer int,                        -- null = theo event
  rescheduled_from  timestamptz,                       -- starts_at cũ gần nhất (để hiển thị/thông báo)
  ticket_type_seq   smallint NOT NULL DEFAULT 0        -- bộ đếm cấp ticket_type.seq_no, chỉ tăng
);
CREATE INDEX show_event_idx ON show (event_id, starts_at);

CREATE TYPE inventory_mode AS ENUM ('GA','SEATED');

CREATE TABLE ticket_type (
  show_id         uuid NOT NULL REFERENCES show(id),
  seq_no          smallint NOT NULL CHECK (seq_no >= 1),  -- số thứ tự trong show, nằm trong QR payload (03)
  code            text NOT NULL,                       -- 'VIP', 'GA1'
  name            text NOT NULL, name_en text,
  description     text NOT NULL DEFAULT '',
  price           bigint NOT NULL CHECK (price >= 0),
  color           text NOT NULL DEFAULT '#888888',     -- màu trên sơ đồ
  mode            inventory_mode NOT NULL,
  venue_section_id uuid REFERENCES venue_section(id),  -- GA: khu hiển thị trên sơ đồ (tuỳ chọn)
  capacity        int,                                 -- GA: bắt buộc; SEATED: NULL
  held_count      int NOT NULL DEFAULT 0,              -- chỉ inventory ghi
  sold_count      int NOT NULL DEFAULT 0,              -- chỉ inventory ghi
  inventory_buckets smallint NOT NULL DEFAULT 1 CHECK (inventory_buckets BETWEEN 1 AND 64), -- §3.8
  min_per_order   smallint NOT NULL DEFAULT 1,
  max_per_order   smallint NOT NULL DEFAULT 10,
  sale_starts_at  timestamptz NOT NULL,
  sale_ends_at    timestamptz NOT NULL CHECK (sale_ends_at > sale_starts_at),
  status          text NOT NULL DEFAULT 'ACTIVE' CHECK (status IN ('ACTIVE','PAUSED','HIDDEN')),
  sort_order      int NOT NULL DEFAULT 0,
  UNIQUE (show_id, code),
  UNIQUE (show_id, seq_no),
  CHECK (min_per_order >= 1 AND max_per_order >= min_per_order AND max_per_order <= 50),
  CHECK ((mode = 'GA' AND capacity IS NOT NULL AND capacity >= 0) OR (mode = 'SEATED' AND capacity IS NULL)),
  CHECK (mode = 'GA' OR (held_count = 0 AND sold_count = 0)),
  -- Chống bán vượt mức DB (spec nền): đúng biểu thức này, tên cố định để test/alert nhận diện.
  -- SEATED có capacity NULL → vế "<= capacity" là NULL → CHECK coi là đạt; hai vế ">= 0" vẫn áp dụng.
  CONSTRAINT ticket_type_no_oversell
    CHECK (held_count >= 0 AND sold_count >= 0 AND held_count + sold_count <= capacity)
);
CREATE INDEX ticket_type_show_idx ON ticket_type (show_id, sort_order);

CREATE TABLE media_asset (
  kind        text NOT NULL CHECK (kind IN ('IMAGE','SVG')),
  s3_key      text NOT NULL UNIQUE,     -- 'media/{yyyy}/{mm}/{uuid}.{ext}' (bản gốc)
  mime        text NOT NULL, bytes int NOT NULL, width int, height int,
  variants    jsonb NOT NULL DEFAULT '{}',   -- {"w480":"media/.../uuid_w480.webp","w1200":...}
  status      text NOT NULL DEFAULT 'PENDING' CHECK (status IN ('PENDING','READY','FAILED')),
  uploaded_by uuid NOT NULL                 -- staff_user.id
);
```

**`ticket_type.seq_no`**: cấp khi tạo, trong cùng tx với `INSERT ticket_type`:
```sql
UPDATE show SET ticket_type_seq = ticket_type_seq + 1 WHERE id = $show RETURNING ticket_type_seq;  -- khoá dòng show
```
Giá trị trả về là `seq_no`. **Không bao giờ dùng lại** (kể cả khi ticket_type bị xoá — bộ đếm chỉ tăng, không tính bằng `max()+1`) và **bất biến** (không có trong body PATCH; không clone sang show khác — show mới cấp từ 1). Lý do: 03 nhúng `seq_no` vào QR payload; dùng lại số sẽ làm vé cũ được hiểu là hạng vé khác. Giới hạn thực tế ≤ 32.767/show. Ticket_type đã có vé phát hành chỉ được `HIDDEN`, không xoá cứng.

Vé có ghế: **`show_seat` là nguồn sự thật** cho tồn kho; `ticket_type` SEATED không duy trì `held_count/sold_count` (tránh hot row — số liệu đếm qua view `v_ticket_type_stock`, §3.9).

### 1.3 Vòng đời sự kiện

```
DRAFT ──publish──► PUBLISHED ──(now ≥ sale_opens_at, cron 15s / admin "mở bán ngay")──► ON_SALE
                                                                         │   ▲
                                                 hết chỗ trống mọi loại vé │   │ có chỗ được nhả/thêm
                                                                         ▼   │
                                                                       SOLD_OUT
 ON_SALE | SOLD_OUT ──(now > last_show_ends_at)──► ENDED
 mọi trạng thái trừ ENDED ──admin cancel──► CANCELLED   (DRAFT cancel = xoá mềm)
```

| Trạng thái | Hiển thị công khai | Giữ chỗ/mua | Admin được sửa |
|---|---|---|---|
| DRAFT | Không (chỉ preview link có chữ ký cho staff) | Không | Mọi thứ; xoá được |
| PUBLISHED | Có, nút "Mở bán lúc …", đếm ngược | Không | Nội dung; thêm show/ticket_type; đổi giá/capacity tự do; không xoá event |
| ON_SALE | Có | Có (theo cửa sổ bán từng `ticket_type`) | Nội dung; thêm ticket_type; giá (chỉ áp cho đơn mới, đơn cũ đã chụp giá); capacity ≥ `held+sold`; PAUSED ticket_type; không xoá ticket_type có `held+sold > 0` |
| SOLD_OUT | Có, nhãn "Hết vé" | Không có chỗ, nhưng API vẫn nhận (có thể có chỗ vừa nhả) | Như ON_SALE |
| ENDED | Có (trang lưu trữ), không vào danh sách mặc định | Không | Chỉ nội dung |
| CANCELLED | Có, nhãn "Đã huỷ" | Không | Không; phát `catalog.event.cancelled` → 02 hoàn tiền, 03 VOID vé |

- `SOLD_OUT` **tính lại** (không phải trạng thái cuối): job `catalog.recompute-sellout` (BullMQ, `jobId = sellout:{eventId}`, delay 2s, gộp trùng) chạy sau mỗi `inventory.hold.*`; điều kiện: mọi ticket_type ACTIVE trong cửa sổ bán của mọi show SCHEDULED có `available = 0`.
- **Ngừng bán thủ công (GO-API-59, bản Go):** `event.sale_stopped_at` (migration 00013) phân biệt "admin ngừng bán" với hết chỗ tự nhiên.
  - `POST /v1/admin/events/{id}/stop-sale`: `ON_SALE → SOLD_OUT` và đặt `sale_stopped_at = now()`. `POST .../resume-sale`: `SOLD_OUT` có cờ → `ON_SALE`, xoá cờ. Sai trạng thái, hoặc `SOLD_OUT` không có cờ → `409 INVALID_STATE_TRANSITION`. Audit `CATALOG_EVENT_STOP_SALE` / `CATALOG_EVENT_RESUME_SALE` `{from,to}`.
  - Khi đang ngừng: tạo đơn mới trả `409 SALES_CLOSED {reason:"STOPPED"}`; catalog công khai báo `SOLD_OUT`, `ticketTypes[].onSale=false`. Đơn `PENDING_PAYMENT` có từ trước **vẫn thanh toán được** (thanh toán, huỷ, hoàn tiền không đọc cờ này).
  - Mở lại không đổi tồn kho: chỗ vẫn như lúc ngừng.
- Điều kiện `publish`: có ≥1 show SCHEDULED, ≥1 ticket_type, có cover, `sale_opens_at` không null; show có ghế đã materialize (§2.3) và mọi `show_seat` (trừ blocked) có `ticket_type_id`.
- Show: `SCHEDULED → CANCELLED` (admin) hoặc `→ ENDED` (cron khi `now > ends_at`). Huỷ 1 show không huỷ event trừ khi là show cuối cùng còn lại.
- Đổi lịch show (`starts_at/ends_at` thay đổi) cho phép ở mọi trạng thái trừ ENDED/CANCELLED; ghi `rescheduled_from`, phát `catalog.show.rescheduled`. Không được đổi `venue_id` khi đã có `show_seat` (xem §7).

### 1.4 Tìm kiếm tiếng Việt

```sql
CREATE EXTENSION IF NOT EXISTS unaccent;
CREATE EXTENSION IF NOT EXISTS pg_trgm;
-- unaccent() không IMMUTABLE → bọc lại để dùng trong index
CREATE FUNCTION f_unaccent(text) RETURNS text LANGUAGE sql IMMUTABLE PARALLEL SAFE STRICT
  AS $$ SELECT public.unaccent('public.unaccent'::regdictionary, $1) $$;
CREATE TEXT SEARCH CONFIGURATION vn (COPY = simple);
ALTER TEXT SEARCH CONFIGURATION vn ALTER MAPPING FOR hword, hword_part, word WITH unaccent, simple;
```

- Cấu hình `vn` = `simple` + `unaccent`: "Hòa nhạc", "hoà nhạc", "hoa nhac" đều thành `hoa nhac`; `đ → d`. Không stemming (tiếng Việt không cần).
- Truy vấn (`GET /v1/public/events?q=`):
  ```sql
  SELECT e.*, ts_rank_cd(e.search_vector, q) AS rank
    FROM event e, websearch_to_tsquery('vn', $q) q
   WHERE e.is_listed AND e.status IN ('PUBLISHED','ON_SALE','SOLD_OUT')
     AND (e.search_vector @@ q OR f_unaccent(lower(e.title)) % f_unaccent(lower($q)))  -- trigram cứu lỗi gõ
     AND ($category IS NULL OR e.category_id = $category)
     AND ($province IS NULL OR e.province_code = $province)
     AND ($from IS NULL OR e.last_show_ends_at >= $from) AND ($to IS NULL OR e.first_show_at <= $to)
   ORDER BY rank DESC, e.first_show_at ASC, e.id
   LIMIT $limit;
  ```
  Thêm tiền tố cho gõ dở (autocomplete): token cuối dạng `to_tsquery('vn', 'son:* & tung:*')`. Không `q` → sắp `first_show_at ASC`. Phân trang bằng cursor `(first_show_at, id)` mã hoá base64; khi có `q` dùng offset (tối đa 10 trang).
- Cache: response list `Cache-Control: public, s-maxage=60, stale-while-revalidate=300` qua CloudFront.

### 1.5 Slug SEO

- Sinh: `kebab(f_unaccent(lower(title)))`, cắt ≤ 80 ký tự tại ranh giới từ, thêm hậu tố `-{6 ký tự base36 từ id}` (vd `son-tung-sky-tour-2026-k3f9a1`) → không cần retry va chạm, vẫn đọc được.
- URL trang: `/su-kien/{slug}` (vi), `/en/events/{slug}`. Đổi tiêu đề trước khi publish → sinh lại slug; sau khi publish chỉ đổi khi admin chủ động, slug cũ vào `event_slug_history` → API trả `301` với `Location`.
- Trang event trả JSON-LD `schema.org/Event` (+ `Offer` theo ticket_type) — chi tiết render ở 04.

### 1.6 Ảnh trên S3

- Bucket `dticket-media-{env}` (private, Block Public Access), phục vụ qua CloudFront OAC tại `media.dticket.vn`.
- **Hai bucket (GO-API-29, bản Go):** `S3_UPLOAD_BUCKET` (`dticket-uploads-{env}`, private, đích của presigned PUT, CORS chỉ `PUT` từ origin backoffice) giữ tệp thô `uploads/{id}`; `S3_BUCKET` (`dticket-media-{env}`) chỉ chứa ảnh đã xử lý. Job `media.process` đọc bucket upload, ghi biến thể vào bucket media, xoá tệp thô; nếu kích thước tệp khác `bytes` đã presign → `FAILED MEDIA_INVALID` (giữ cam kết `Content-Length` trên mọi store). Task `media.abandoned` (mỗi giờ) đánh `FAILED MEDIA_ABANDONED` các asset `PENDING` > 24 h và xoá tệp thô của chúng (best effort, có log) → không cần lifecycle rule của store. Chỉ dùng S3 API chuẩn.
- Upload: admin gọi `POST /v1/admin/media/presign {mime, bytes}` → nhận presigned `PUT` (hạn 5 phút, giới hạn `Content-Type` + `Content-Length`; ảnh ≤ 10 MB: jpeg/png/webp; SVG ≤ 2 MB) → client PUT trực tiếp → `POST /v1/admin/media/{id}/complete` → enqueue job `media.process` (worker, `sharp`): kiểm magic bytes, xoá EXIF, sinh `w480/w960/w1600` WebP + AVIF, cập nhật `variants`, `status=READY`. SVG: sanitize (loại `<script>`, `on*`, `href` ngoài) trước khi `READY`.
- Key bất biến (nội dung mới = key mới) → `Cache-Control: public, max-age=31536000, immutable`.
- **Bản Go (GO-API-29, thay `sharp`):** xử lý thuần Go, không cgo: decode jpeg/png/webp, áp EXIF Orientation rồi **encode lại** (bỏ EXIF/ICC, vô hiệu polyglot): gốc JPEG q85 (PNG giữ PNG) tại `media/{yyyy}/{mm}/{id}.{ext}`, biến thể JPEG q82 `…/{id}_w{480|960|1600}.jpg` (CatmullRom, không phóng to). Lỗi → `status=FAILED`, `error ∈ MEDIA_INVALID | MEDIA_TOO_LARGE | MEDIA_TYPE`. `coverUrl = MEDIA_PUBLIC_BASE_URL/{w960 ?? orig}`, `coverSrcset` trên các biến thể có. Dev: SeaweedFS (`chrislusf/seaweedfs`, Apache-2.0; service `s3` + `s3-init`, `infra/s3/`) với hai bucket `dticket-uploads-dev` / `dticket-media-dev` (anonymous chỉ `Read` object của bucket media, không List/Write: `infra/s3/s3.json`; CORS bucket upload đặt bằng `PutBucketCors` gốc của SeaweedFS) + nginx giả CDN (`infra/cdn/nginx.conf`, :8090); `media_asset` thêm `error`, `created_by` (staff), `created_at`, `updated_at`.

---

## 2. Sơ đồ ghế

### 2.1 Định dạng lưu trữ

- **Nguồn (DB):** `venue_section.geometry` (polygon SVG path trong viewbox của venue) + `seat` (toạ độ tâm). `venue.background_media_id` là SVG trang trí tuỳ chọn (sân khấu, lối đi) — không chứa ghế.
- **Bản phát hành (S3/CDN):** khi materialize hoặc khi admin đổi gán ticket_type/chặn ghế, worker sinh file bất biến `seatmaps/{showId}/{version}.json` (`version` = sha256 rút gọn 16 hex của nội dung), cập nhật `show.seatmap_version`. Thứ tự ghế trong file **chính là `show_seat.idx`** → dùng làm chỉ số bit ở availability.

```json
{
  "schema": 1, "showId": "0193…", "version": "a1b2c3d4e5f60718",
  "viewBox": [0, 0, 2000, 1500], "backgroundUrl": "https://media.dticket.vn/media/…/stage.svg",
  "ticketTypes": [ {"i":0,"id":"…","name":"VIP","price":"3500000","color":"#D4AF37"} ],
  "sections": [ {"i":0,"id":"…","code":"A","name":"Khu A","kind":"SEATED",
                 "path":"M100 200 L600 200 L600 500 L100 500 Z","label":{"x":350,"y":180}} ],
  "seats": [ [0, 0, "A", "1", 112.5, 215.0, 0, 0] ]
}
```
`seats[k] = [idx, sectionIdx, row, number, x, y, ticketTypeIdx (-1 = không bán), flags]`, `flags` bit0=accessible, bit1=obstructed, bit2=house (chỉ để admin view; bản public bỏ). Mảng thay vì object: 50.000 ghế ≈ 1,6 MB thô, ≈ 250 KB brotli. Venue > 20.000 ghế: tách `seats` ra file theo section (`{version}/s/{sectionCode}.json`), file chính chỉ có `sections` để client tải lười khi zoom.

### 2.2 Admin tạo sơ đồ venue

Hai cách, đều chạy trên venue (không phải show) và tăng `venue.layout_version`:

**(a) Grid generator** — `POST /v1/admin/venues/{id}/sections/{sid}/seats/generate`:

```json
{ "rows": {"from":"A","count":12} ,            // hoặc "labels":["A","B","C",...]
  "seatsPerRow": 20,                           // hoặc mảng theo hàng: [18,18,20,...]
  "numbering": "LTR",                          // LTR | RTL | ODD_LEFT_EVEN_RIGHT
  "startNumber": 1,
  "origin": {"x":120,"y":220}, "spacing": {"dx":22,"dy":26},
  "arc": {"radius": 900},                      // tuỳ chọn: hàng cong quanh sân khấu
  "aisles": [{"afterSeat":10,"gap":1}],        // chèn lối đi: pos_in_row nhảy +2, x dịch thêm dx*gap
  "skip": [{"row":"A","seats":["1","2"]}],
  "rowOrderFromStage": "ASC",                  // hàng đầu tiên là gần sân khấu nhất
  "dryRun": true }
```
Trả về danh sách ghế sẽ tạo + xung đột (`UNIQUE` trùng). `dryRun=false` ghi trong 1 transaction.

**(b) CSV import** — `POST /v1/admin/venues/{id}/seats/import` (`multipart/form-data`, `mode=UPSERT|REPLACE`, `dryRun`):

```
section_code,row_label,seat_number,row_order,pos_in_row,x,y,rotation,is_accessible,obstructed
A,A,1,0,0,112.5,215,0,false,false
```
Kiểm tra: section tồn tại; khoá `(section,row,seat)` không trùng; `pos_in_row` không trùng trong hàng; x,y trong viewbox; ≤ 100.000 dòng. `REPLACE` xoá mềm ghế không có trong file. Trả `{created, updated, deleted, errors:[{line, code, message}]}`; có lỗi → không ghi gì.

Polygon section: vẽ trong admin editor (04) hoặc dán SVG path; nút "tự sinh polygon" = convex hull của ghế + padding 15 đơn vị.

### 2.3 Materialize: copy ghế venue → `show_seat`

```sql
CREATE TYPE show_seat_status AS ENUM ('available','held','sold','blocked');

CREATE TABLE show_seat (
  show_id        uuid NOT NULL REFERENCES show(id),
  seat_id        uuid NOT NULL REFERENCES seat(id),
  idx            int  NOT NULL,                       -- 0..N-1, thứ tự bit
  section_id     uuid NOT NULL, row_label text NOT NULL, seat_number text NOT NULL,  -- chụp lại, show độc lập venue
  row_order      int  NOT NULL, pos_in_row int NOT NULL,
  rank           int  NOT NULL,                       -- điểm best-available, nhỏ = tốt
  ticket_type_id uuid REFERENCES ticket_type(id),     -- NULL = chưa gán / không bán
  status         show_seat_status NOT NULL DEFAULT 'blocked',
  block_reason   text CHECK (block_reason IN ('KILL','HOUSE','UNASSIGNED','ADMIN')),
  hold_id        uuid,                                -- FK hold(id)
  order_id       uuid,                                -- đơn đã mua (khi sold)
  version        int NOT NULL DEFAULT 0,              -- tăng mỗi lần đổi status
  UNIQUE (show_id, seat_id),
  UNIQUE (show_id, idx),
  CHECK ((status = 'held')    = (hold_id IS NOT NULL)),
  CHECK ((status = 'sold')    = (order_id IS NOT NULL)),
  CHECK ((status = 'blocked') = (block_reason IS NOT NULL)),
  CHECK (status NOT IN ('available','held','sold') OR ticket_type_id IS NOT NULL)
);
CREATE INDEX show_seat_avail_idx ON show_seat (show_id, ticket_type_id, section_id, row_order, pos_in_row)
  WHERE status = 'available';
CREATE INDEX show_seat_hold_idx  ON show_seat (hold_id) WHERE hold_id IS NOT NULL;
CREATE INDEX show_seat_order_idx ON show_seat (order_id) WHERE order_id IS NOT NULL;
```

Hai lớp chống bán trùng ghế ở mức DB:
1. `show_seat` một dòng/ghế/suất + `UNIQUE (show_id, seat_id)` + CHECK `status='sold' ⇔ order_id IS NOT NULL` → một ghế chỉ ghi nhận được **một** đơn.
2. **Partial unique index trên bảng ticket của 03** (03 sở hữu, ở đây chỉ tham chiếu): tối đa 1 ticket `VALID`/`CHECKED_IN` cho mỗi `show_seat_id`, dạng `CREATE UNIQUE INDEX … ON ticket (show_seat_id) WHERE show_seat_id IS NOT NULL AND status IN ('VALID','CHECKED_IN')`. Ticket cũ `VOID`/`TRANSFERRED` (lịch sử — mỗi `order_item` chỉ có đúng 1 ticket hiệu lực) không bị chặn. Nếu bug ở inventory để lọt một ghế vào hai đơn, việc phát vé thứ hai sẽ thất bại ở index này thay vì tạo ra hai vé vào cổng.

Materialize (`POST /v1/admin/shows/{id}/seats/materialize`), một transaction, chỉ khi show chưa có `show_seat` nào `held/sold`:

```sql
DELETE FROM show_seat WHERE show_id = $show;          -- cho phép làm lại khi còn nháp
INSERT INTO show_seat (id, show_id, seat_id, idx, section_id, row_label, seat_number,
                       row_order, pos_in_row, rank, status, block_reason)
SELECT uuidv7(), $show, s.id,
       (row_number() OVER (ORDER BY vs.sort_order, s.row_order, s.pos_in_row) - 1)::int,
       s.section_id, s.row_label, s.seat_number, s.row_order, s.pos_in_row,
       vs.priority * 1000000 + s.row_order * 1000
         + least(999, abs(s.pos_in_row - rc.center)::int * 2)
         + CASE WHEN (s.attributes->>'obstructed')::bool THEN 500 ELSE 0 END,
       'blocked', 'UNASSIGNED'
  FROM seat s
  JOIN venue_section vs ON vs.id = s.section_id
  JOIN LATERAL (SELECT (min(pos_in_row)+max(pos_in_row))/2.0 AS center FROM seat s2
                 WHERE s2.section_id = s.section_id AND s2.row_label = s.row_label AND NOT s2.is_deleted) rc ON true
 WHERE s.venue_id = $venue AND NOT s.is_deleted;
UPDATE show SET has_seating = true, seats_materialized_at = now() WHERE id = $show;
```
(`uuidv7()` là hàm SQL do `packages/db` cung cấp.) Ghế ra đời ở trạng thái `blocked/UNASSIGNED` cho tới khi gán ticket_type → không thể vô tình bán ghế chưa định giá. Sau đó enqueue `catalog.seatmap.build`.

### 2.4 Gán hạng giá, chặn ghế

`PATCH /v1/admin/shows/{id}/seats` — thao tác hàng loạt, selector theo `seatIds[]` | `{sectionId, rows?[]}` | `idxRanges`:

| `op` | SQL hiệu lực (thêm `AND show_id=$show`) | Ràng buộc |
|---|---|---|
| `ASSIGN_TICKET_TYPE {ticketTypeId}` | `SET ticket_type_id=$tt, status = CASE WHEN block_reason='UNASSIGNED' THEN 'available' ELSE status END, block_reason = NULLIF(block_reason,'UNASSIGNED')` `WHERE status IN ('available','blocked')` | tt cùng show, `mode='SEATED'`; ghế held/sold bị bỏ qua, trả về `skipped[]` |
| `BLOCK {reason: KILL\|HOUSE\|ADMIN}` | `SET status='blocked', block_reason=$r WHERE status='available'` | không chặn ghế held/sold (trả `skipped`) |
| `UNBLOCK` | `SET status='available', block_reason=NULL WHERE status='blocked' AND ticket_type_id IS NOT NULL` | |

- **Kill seat**: ghế bị che khuất do dựng sân khấu/camera → `KILL`, không bao giờ bán.
- **House seat**: ghế ban tổ chức giữ (khách mời, tài trợ) → `HOUSE`; có thể `UNBLOCK` để bán ra hoặc xuất vé mời qua đơn giá 0 (luồng `02`, gọi `inventory.convertBlockedToSold`).
- Mỗi thao tác tăng `version`, ghi `audit_log`, enqueue `catalog.seatmap.build` (gộp trùng 5s) và xoá cache availability.

### 2.5 Phục vụ trạng thái ghế cho hàng nghìn client

**Chọn: polling qua CDN, không SSE.**

| | Polling + CDN | SSE |
|---|---|---|
| Tải origin | ≈ số show đang mở × 1 req/giây (CloudFront gộp) — **không phụ thuộc số người xem** | 1 kết nối/người xem: 50.000 kết nối dài trên ALB/Fargate |
| Hạ tầng | Không thêm gì | Cần fan-out (Redis pub/sub), xử lý reconnect storm khi deploy |
| Độ trễ | 1–4 giây | < 1 giây |

Độ trễ 1–4s chấp nhận được vì quyết định cuối cùng là câu UPDATE có điều kiện; ghế vừa bị lấy trả `409 SEAT_UNAVAILABLE` và client tải lại ngay.

**Hai lớp dữ liệu:**
1. **Geometry** (bất biến): `GET /v1/public/shows/{id}/seatmap` → `{version, url}`; `url` trên CDN `immutable`.
2. **Availability** (nhỏ, đổi liên tục): `GET /v1/public/shows/{id}/availability`

```json
{ "showId": "…", "seatmapVersion": "a1b2c3d4e5f60718", "generatedAt": "2026-11-20T12:00:01.120Z",
  "seats": { "encoding": "bitset-base64", "length": 48210, "data": "//8f…" },   // bit idx = 1 ↔ available
  "ticketTypes": [ {"id":"…","state":"AVAILABLE"}, {"id":"…","state":"LOW"}, {"id":"…","state":"SOLD_OUT"} ],
  "pollAfterMs": 3000 }
```
- Bitset LSB-first trong từng byte; 48.000 ghế ≈ 6 KB → base64 8 KB → gzip 1–3 KB. Không phân biệt held/sold/blocked ra public (đều "không chọn được"; tránh lộ thông tin).
- `ticketTypes[].state`: `SOLD_OUT` nếu `available=0`; `LOW` nếu `available ≤ max(10, 5% capacity)`; không lộ số chính xác.
- Nếu `seatmapVersion` khác bản client đang có → client tải lại geometry.
- Header: `Cache-Control: public, max-age=1, s-maxage=1, stale-while-revalidate=3`, `ETag` = hash payload. CloudFront cache key chỉ gồm path.
- Origin: Redis key `inv:avail:{showId}` (TTL 1s) chứa payload đã nén. Miss → single-flight bằng `SET inv:avail:lock:{showId} 1 NX PX 2000`; người giữ lock chạy:
  ```sql
  SELECT idx FROM show_seat WHERE show_id = $1 AND status = 'available';    -- index-only trên show_seat_avail_idx
  ```
  + `v_ticket_type_stock` cho show đó, dựng bitset, `SET … PX 1000`. Người không có lock đợi 50ms × tối đa 10 rồi đọc lại; hết lượt → trả bản cũ `inv:avail:stale:{showId}` (TTL 60s) hoặc tự truy vấn.
- Client: poll mỗi `pollAfterMs` khi tab hiển thị (`visibilitychange`), dừng khi ẩn; server tăng `pollAfterMs` (tới 10s) khi tải cao. Sau mỗi lần giữ chỗ thất bại, client poll ngay một lần.
- Show GA-only: cùng endpoint, `seats` vắng mặt.

---

## 3. Inventory & giữ chỗ

### 3.1 Schema

```sql
CREATE TYPE hold_status AS ENUM ('ACTIVE','CONVERTED','RELEASED','EXPIRED');

CREATE TABLE hold (
  order_id     uuid NOT NULL UNIQUE,                -- order 1─1 hold (§4 spec nền)
  show_id      uuid NOT NULL REFERENCES show(id),
  customer_id  uuid NOT NULL,
  status       hold_status NOT NULL DEFAULT 'ACTIVE',
  expires_at   timestamptz NOT NULL,
  total_qty    int NOT NULL CHECK (total_qty > 0),
  ended_at     timestamptz,                          -- lúc CONVERTED/RELEASED/EXPIRED
  end_reason   text,                                 -- 'PAID','CUSTOMER_CANCEL','PAYMENT_FAILED','EXPIRED','ADMIN'
  CHECK ((status = 'ACTIVE') = (ended_at IS NULL))
);
CREATE UNIQUE INDEX hold_one_active_per_customer_show ON hold (show_id, customer_id) WHERE status = 'ACTIVE';
CREATE INDEX hold_expiry_idx ON hold (expires_at) WHERE status = 'ACTIVE';
ALTER TABLE show_seat ADD FOREIGN KEY (hold_id) REFERENCES hold(id);

CREATE TABLE hold_line (                             -- 1 dòng / ticket_type trong hold
  hold_id        uuid NOT NULL REFERENCES hold(id),
  ticket_type_id uuid NOT NULL REFERENCES ticket_type(id),
  qty            int  NOT NULL CHECK (qty > 0),
  bucket_no      smallint NOT NULL DEFAULT 0,        -- §3.8
  UNIQUE (hold_id, ticket_type_id)
);

CREATE TABLE customer_show_quota (                   -- giới hạn vé / khách / suất
  show_id     uuid NOT NULL, customer_id uuid NOT NULL,
  held_qty    int NOT NULL DEFAULT 0 CHECK (held_qty >= 0),
  sold_qty    int NOT NULL DEFAULT 0 CHECK (sold_qty >= 0),
  PRIMARY KEY (show_id, customer_id)
);
```

### 3.2 Giao diện service (in-process)

Inventory **không tự mở transaction cho đơn**: `orders` (02) mở transaction, khoá/ghi `orders`, gọi các hàm dưới với cùng `tx`, rồi commit. Nhờ vậy "tạo đơn + giữ chỗ", "PAID + chuyển sold", "EXPIRED + nhả chỗ" là nguyên tử (§5 spec nền). Tên hàm và chữ ký khớp bảng phụ thuộc của `02-orders-payments.md` §10.

**Một đơn = một suất = một hold** (spec nền): mọi `items`/`seats` phải thuộc `showId`, ngược lại `422 INVALID_SEAT_SELECTION` (ghế) / `TICKET_TYPE_NOT_FOUND` (loại vé).

| Hàm | Gọi bởi | Kết quả |
|---|---|---|
| `createHold(tx, {orderId, showId, customerId, items?, seats?})` | `POST /v1/me/orders` (02), **trước** `INSERT orders` trong cùng tx; `orderId` là UUIDv7 do 02 sinh sẵn | `{holdId, expiresAt, items: [{ticketTypeId, showSeatId?, seatLabel?, unitPrice: bigint}]}` (1 phần tử / vé, 02 chép thành `order_item`) hoặc lỗi §5.4 |
| `convertHoldToSold(tx, holdId) → boolean` | `PaymentResultProcessor.apply` (02) khi đơn `PENDING_PAYMENT → PAID` | `true`; `false` nếu hold không còn `ACTIVE` (idempotent, không ném lỗi) |
| `releaseHold(tx, holdId, reason?) → boolean` | huỷ đơn / ≥5 attempt FAILED / huỷ suất (02); **hết hạn qua hook `onHoldExpiring`** (§3.6) | `true` nếu vừa nhả; `false` nếu đã không còn ACTIVE (idempotent) |
| `reacquire(tx, showId, items, {orderId, customerId}) → boolean` | nhánh LATE của `apply` (02 §4.4) | bán thẳng không qua hold, all-or-nothing (SAVEPOINT riêng); `false` = không đủ chỗ |
| `releaseSold(tx, orderId, {orderItemIds, restock})` | hoàn tiền / VOID không phát lại (02, 03) | trả ghế/số lượng |
| *(hook do 02 cung cấp)* `orders.onHoldExpiring(holdId) → 'RELEASED' \| 'SKIP_RELEASE'` | processor hết hạn của inventory (§3.6) | 02 khoá đơn, gọi `releaseHold`, chuyển `EXPIRED` trong **một** tx |

Tham số:
- `items?: Array<{ticketTypeId, qty}>` — loại `GA` → trừ counter; loại `SEATED` (không kèm ghế) → **best available** tự chọn `qty` ghế (§3.7). `seats?: showSeatId[]` — ghế khách chọn trên sơ đồ. Có thể có cả hai; một `ticketTypeId` không xuất hiện ở cả `items` lẫn trong ticket type của `seats`.
- `reacquire.items: Array<{ticketTypeId, showSeatId?}>` — lấy từ `order_item` của đơn; `{orderId, customerId}` là tham số bổ sung so với chữ ký ở 02 (cần để ghi `show_seat.order_id` và quota — xem §9).
- `reason?: 'CUSTOMER_CANCEL' | 'PAYMENT_FAILED' | 'SHOW_CANCELLED' | 'ADMIN'`. Không truyền → `hold.status = 'EXPIRED'` nếu `expires_at <= now()`, ngược lại `'RELEASED'` với `end_reason='UNSPECIFIED'`.
- Tiền trong tham số/kết quả in-process là `bigint`; ra JSON là **string số nguyên** (kiểu `Money`, §5).

### 3.3 Transaction, isolation, thứ tự khoá

- Isolation **READ COMMITTED** (mặc định). Đủ đúng vì: câu `UPDATE … WHERE <điều kiện> RETURNING` lấy row lock, và khi gặp dòng vừa bị transaction khác cập nhật, Postgres **đánh giá lại `WHERE` trên phiên bản mới nhất** (EvalPlanQual) → không có lost update. Không dùng SERIALIZABLE (retry 40001 hàng loạt dưới tải flash sale).
- Đầu mỗi transaction của đường nóng: `SET LOCAL lock_timeout = '2s'; SET LOCAL statement_timeout = '5s';`. Lỗi `55P03`/`57014` → rollback, trả `503 INVENTORY_BUSY` (retryable, client đợi `Retry-After: 1`).
- **Thứ tự khoá toàn hệ thống** (spec nền §5): `orders` → `payment_attempt` → **inventory** → `promotion`/`promo_code`. Bên trong khối inventory, mọi hàm (create/convert/release/reacquire/releaseSold/admin) theo đúng thứ tự:
  1. `customer_show_quota` (1 dòng: show, khách)
  2. `hold` (1 dòng)
  3. `ticket_type` / `ticket_type_bucket` — **sắp theo `(id, bucket_no)` tăng dần**
  4. `show_seat` — **sắp theo `id` tăng dần**
  Inventory **không khoá gì trước khi** 02 đã khoá `orders`/`payment_attempt` của đường đó, và không bao giờ gọi ngược `promotions`.
- Lý do quota/hold đứng đầu khối: chúng là dòng riêng của một khách (không tranh chấp giữa khách khác nhau). Tạo hold mới phải chờ unique index `hold_one_active_per_customer_show` nếu tx khác đang nhả hold cũ của cùng khách; nếu bên nhả khoá hold trước rồi mới khoá quota thì có chu trình chờ → mọi đường đều **khoá quota trước** rồi mới đụng `hold`.
- Mọi lệnh `UPDATE` nhiều dòng `show_seat` đi qua CTE `ORDER BY id FOR UPDATE` để thứ tự lấy khoá là xác định; nhiều dòng `ticket_type` thì lặp theo `id` tăng dần.
- Hệ quả: dòng `ticket_type` nóng bị khoá từ lúc UPDATE tới COMMIT, **bao gồm** phần việc còn lại của 02 sau `createHold` (insert `orders`/`order_item`, `promotions.reserve`, `priceOrder`, outbox). Để rút ngắn: inventory làm mọi việc không khoá (đọc ticket_type, kiểm hạn mức, insert `hold_line`) **trước** UPDATE counter; ghế có `SKIP LOCKED` nên bước 4 không chờ. Ảnh hưởng tới ngưỡng bật bucket ở §3.8.

### 3.4 Giữ chỗ — SQL

Trước SQL, app kiểm (đọc không khoá): show `SCHEDULED`, event `ON_SALE|SOLD_OUT` (sai → `SALES_CLOSED`); mọi ticket type trong `items` và của mọi ghế trong `seats` (đọc `show_seat.ticket_type_id` không khoá) thuộc `showId`, `status='ACTIVE'`, `now()` trong cửa sổ bán (sai → `SALES_CLOSED`); số vé mỗi loại trong `[min_per_order, max_per_order]`, tổng ≤ `orders.max_tickets_per_order` (sai → `QUANTITY_LIMIT_EXCEEDED`). Admission token đã được `AdmissionGuard` kiểm trước handler (`06` §7.9). Các kiểm này lặp lại trong SQL ở chỗ có ý nghĩa với tranh chấp (counter, trạng thái ghế).

**Bước 1 — quota khách** (`$limit = coalesce(show.max_tickets_per_customer, event.max_tickets_per_customer_per_show)`, app đã đảm bảo `$total ≤ $limit`):
```sql
INSERT INTO customer_show_quota AS q (show_id, customer_id, held_qty, sold_qty)
VALUES ($show, $customer, $total, 0)
ON CONFLICT (show_id, customer_id) DO UPDATE
   SET held_qty = q.held_qty + EXCLUDED.held_qty, updated_at = now()
 WHERE q.held_qty + q.sold_qty + EXCLUDED.held_qty <= $limit
RETURNING held_qty, sold_qty;
-- 0 dòng → QUANTITY_LIMIT_EXCEEDED (details: {scope:'CUSTOMER_SHOW', limit, used})
```

**Bước 2 — hold:**
```sql
INSERT INTO hold (id, order_id, show_id, customer_id, status, expires_at, total_qty)
VALUES ($hold, $order, $show, $customer, 'ACTIVE', now() + make_interval(secs => $ttl), $total)
RETURNING expires_at;
-- unique_violation trên hold_one_active_per_customer_show → ACTIVE_ORDER_EXISTS (details: {orderId của hold cũ})
-- (hold.order_id không có FK vật lý: dòng orders được 02 insert sau trong cùng tx; FK logic như orders.hold_id)
```
Sau đó insert mọi `hold_line` (bucket_no tạm 0 — bucket thật ghi ở bước 3 nếu bật).

**Bước 3 — vé GA** (lặp từng line GA theo `ticket_type_id` tăng dần, `inventory_buckets = 1`; bucket → §3.8):
```sql
UPDATE ticket_type
   SET held_count = held_count + $qty, updated_at = now()
 WHERE id = $tt AND show_id = $show AND mode = 'GA' AND status = 'ACTIVE'
   AND now() >= sale_starts_at AND now() < sale_ends_at
   AND held_count + sold_count + $qty <= capacity
RETURNING capacity - held_count - sold_count AS remaining;
-- 0 dòng → SELECT không khoá để phân loại: SOLD_OUT | INSUFFICIENT_QUANTITY (details.remaining) | SALES_CLOSED
```

**Bước 4a — vé có ghế** (`$seat_ids` = `seats` đã dedupe; mọi ghế cùng show):
```sql
WITH locked AS (
  SELECT id FROM show_seat
   WHERE show_id = $show AND id = ANY($seat_ids::uuid[]) AND status = 'available'
   ORDER BY id
   FOR UPDATE SKIP LOCKED
)
UPDATE show_seat s
   SET status = 'held', hold_id = $hold, version = s.version + 1, updated_at = now()
  FROM locked
 WHERE s.id = locked.id AND s.status = 'available'
RETURNING s.id, s.ticket_type_id, s.row_label, s.seat_number;
```
- Số dòng ≠ `cardinality($seat_ids)` → `ROLLBACK` toàn bộ, trả `409 SEAT_UNAVAILABLE` với `details.unavailableSeatIds` (truy vấn lại sau rollback, không khoá).
- `SKIP LOCKED`: ghế đang bị transaction khác khoá được coi như không còn → thất bại nhanh thay vì xếp hàng chờ; cũng loại bỏ deadlock giữa hai người chọn tập ghế chồng nhau.
- `ticket_type_id` của các ghế trả về phải trùng với lúc kiểm trước SQL (admin có thể vừa gán lại) — khác → rollback `SEAT_UNAVAILABLE`. `hold_line` của SEATED đã ghi ở bước 2 theo số ghế mỗi loại. **Không** cập nhật `ticket_type` counter cho SEATED.

**Bước 4b — best available** (`items` chứa loại SEATED): thuật toán §3.7 trả danh sách ghế ứng viên → chạy đúng câu 4a; thiếu ghế → thử ứng viên tiếp (tối đa 3 lần, mỗi lần trong `SAVEPOINT`), hết → `409 SEATS_NOT_AVAILABLE_TOGETHER` hoặc `SOLD_OUT`. Nhiều loại SEATED trong một đơn: xử lý theo `ticket_type_id` tăng dần.

**Bước 5 — outbox** `inventory.hold.created` (cùng tx), trả kết quả cho 02. **Sau commit** (02 báo qua callback `afterCommit`): enqueue job hết hạn (§3.6).

### 3.5 Nhả và chuyển thành đã bán — SQL

Mọi hàm dưới chạy trong `tx` của 02, sau khi 02 đã khoá `orders` (và `payment_attempt` nếu có) — thứ tự §3.3.

**releaseHold(tx, holdId, reason?) → boolean** (idempotent):
```sql
-- (0) đọc không khoá để biết khoá quota nào
SELECT show_id, customer_id FROM hold WHERE id = $hold;
-- (1) quota
SELECT 1 FROM customer_show_quota WHERE show_id = $show AND customer_id = $customer FOR UPDATE;
-- (2) hold — "cửa" idempotency
UPDATE hold SET status = CASE WHEN $reason IS NULL AND expires_at <= now() THEN 'EXPIRED'::hold_status
                              ELSE 'RELEASED'::hold_status END,
                end_reason = coalesce($reason, CASE WHEN expires_at <= now() THEN 'EXPIRED' ELSE 'UNSPECIFIED' END),
                ended_at = now(), updated_at = now()
 WHERE id = $hold AND status = 'ACTIVE'
RETURNING status, total_qty;
-- 0 dòng → return false; KHÔNG làm gì thêm
-- (3) GA — từng line theo ticket_type_id tăng dần (bucket: theo (id, bucket_no))
UPDATE ticket_type SET held_count = held_count - $qty, updated_at = now()
 WHERE id = $tt AND mode = 'GA';
-- (4) ghế
WITH s AS (SELECT id FROM show_seat WHERE hold_id = $hold ORDER BY id FOR UPDATE)
UPDATE show_seat t SET status = 'available', hold_id = NULL, version = t.version + 1, updated_at = now()
  FROM s WHERE t.id = s.id AND t.status = 'held';
-- (5) quota (dòng đã khoá ở bước 1)
UPDATE customer_show_quota SET held_qty = held_qty - $total_qty, updated_at = now()
 WHERE show_id = $show AND customer_id = $customer;
-- (6) outbox inventory.hold.released {holdId, orderId, status, reason}
```

**convertHoldToSold(tx, holdId) → boolean** — 02 gọi trong cùng tx chuyển đơn `PENDING_PAYMENT → PAID`:
```sql
SELECT 1 FROM customer_show_quota WHERE show_id=$show AND customer_id=$customer FOR UPDATE;
UPDATE hold SET status='CONVERTED', ended_at=now(), end_reason='PAID', updated_at=now()
 WHERE id = $hold AND status = 'ACTIVE'
RETURNING order_id, total_qty;
-- 0 dòng → return false (02 đi nhánh LATE → reacquire). Không kiểm expires_at ở đây:
--   hold còn ACTIVE (chưa bị nhả) thì chỗ vẫn của khách → chấp nhận.
UPDATE ticket_type SET held_count = held_count - $qty, sold_count = sold_count + $qty, updated_at = now()
 WHERE id = $tt AND mode = 'GA';                        -- từng line, sắp theo id
WITH s AS (SELECT id FROM show_seat WHERE hold_id = $hold ORDER BY id FOR UPDATE)
UPDATE show_seat t SET status='sold', order_id=$order, hold_id=NULL, version=t.version+1, updated_at=now()
  FROM s WHERE t.id = s.id AND t.status = 'held'
RETURNING t.id;                                         -- số dòng phải = số ghế của hold, khác → lỗi nội bộ, rollback
UPDATE customer_show_quota SET held_qty = held_qty - $total, sold_qty = sold_qty + $total
 WHERE show_id=$show AND customer_id=$customer;
-- outbox inventory.hold.converted
```
Ghi chú: `show_seat.hold_id` set NULL khi sold (CHECK §2.3); truy vết hold ↔ ghế qua `order_id` + `hold.order_id`.

**reacquire(tx, showId, items, {orderId, customerId}) → boolean** — đơn đã `EXPIRED`, tiền đã về; bán thẳng, **không tạo/sửa hold** (hold cũ giữ nguyên `EXPIRED`/`RELEASED`):
```sql
SAVEPOINT inv_reacquire;
SELECT 1 FROM customer_show_quota WHERE show_id=$show AND customer_id=$customer FOR UPDATE;
-- GA, từng ticket_type theo id tăng dần; KHÔNG kiểm status/cửa sổ bán (khách trả tiền trong hạn hợp lệ), VẪN kiểm capacity
UPDATE ticket_type SET sold_count = sold_count + $qty, updated_at = now()
 WHERE id = $tt AND show_id = $show AND mode = 'GA' AND held_count + sold_count + $qty <= capacity
RETURNING id;                                           -- 0 dòng → ROLLBACK TO SAVEPOINT inv_reacquire; return false
-- ghế: không SKIP LOCKED (luồng hiếm, chấp nhận chờ ≤ lock_timeout)
WITH locked AS (SELECT id FROM show_seat WHERE show_id=$show AND id = ANY($seat_ids) AND status='available'
                 ORDER BY id FOR UPDATE)
UPDATE show_seat t SET status='sold', order_id=$order, version=t.version+1, updated_at=now()
  FROM locked WHERE t.id = locked.id
RETURNING t.id;                                         -- thiếu dòng → ROLLBACK TO SAVEPOINT; return false
UPDATE customer_show_quota SET sold_qty = sold_qty + $total WHERE show_id=$show AND customer_id=$customer;  -- không kiểm limit
RELEASE SAVEPOINT inv_reacquire;
-- outbox inventory.sold.reacquired {orderId, showId}
```
Bucket bật: GA đi qua `ticket_type_bucket` như §3.8 (chọn bucket còn chỗ, không SKIP LOCKED).

**releaseSold(tx, orderId, {orderItemIds, restock})**: đơn vị là `order_item` (mỗi `order_item` có đúng 1 ticket hiệu lực; bản VOID/TRANSFERRED cũ chỉ là lịch sử — spec nền). Chỉ gọi khi order_item bị huỷ hẳn (hoàn tiền / VOID không phát vé thay thế); **chuyển nhượng hay phát lại vé không gọi hàm này** — chỗ vẫn thuộc order_item đó. Khoá theo §3.3 (quota → ticket_type → show_seat). `restock=true` → ghế `sold → available` (`order_id=NULL`), GA `sold_count -= qty`; `restock=false` → ghế `sold → blocked/ADMIN`, GA `capacity -= qty, sold_count -= qty`. Quota `sold_qty -= qty` trong cả hai trường hợp.

### 3.6 Hết hạn giữ chỗ

| Cơ chế | Chi tiết |
|---|---|
| Job hẹn giờ (chính) | Queue BullMQ `inventory-hold-expiry`, `jobId = hold:{holdId}` (chống trùng), `delay = expiresAt - serverNow + 2000ms`, `attempts: 10`, backoff mũ từ 1s, `removeOnComplete: true`. Enqueue **sau commit** (best effort; mất job không sao vì có sweeper). |
| Sweeper (lưới an toàn) | Repeatable job mỗi 30s, khoá leader `SET inv:sweeper:lock NX PX 25000`. `SELECT id, order_id FROM hold WHERE status='ACTIVE' AND expires_at < now() - interval '5 seconds' ORDER BY expires_at LIMIT 500` (không khoá) → xử lý từng hold, song song 8. Lặp cho tới khi < 500 dòng hoặc hết 25s. |
| Processor | Chung cho job và sweeper, xem dưới. |

```
expireProcessor(holdId):
  h = SELECT status, expires_at, now() AS db_now FROM hold WHERE id = $holdId      -- không khoá
  h.status <> 'ACTIVE'        → done
  h.expires_at > h.db_now     → re-schedule delay = expires_at - db_now + 2s; done  -- job đến sớm / lệch giờ
  r = orders.onHoldExpiring(holdId)        -- hook của 02 (02 §3.3), inventory KHÔNG khoá gì trước đó
        (1) ngoài tx: query cổng cho attempt PENDING; SUCCESS → apply() → PAID (hold được convertHoldToSold) → SKIP_RELEASE
        (2) TX DUY NHẤT của việc hết hạn:
              BEGIN; SELECT orders FOR UPDATE                                    -- khoá cấp 1 (§3.3)
              đơn ≠ PENDING_PAYMENT → COMMIT; SKIP_RELEASE
              inventory.releaseHold(tx, holdId)   -- không truyền reason → hold.status = EXPIRED
              transition → EXPIRED; promotions.release; outbox order.expired     -- promo sau inventory (§3.3)
              COMMIT → RELEASED
  log r; done
```
Nhả chỗ và chuyển đơn `EXPIRED` vì vậy luôn **nằm trong cùng một transaction**; không có trạng thái "ghế đã nhả mà đơn vẫn PENDING_PAYMENT" hay ngược lại. Mọi hold đều gắn một đơn (1─1), nên không có đường nhả hết hạn nào bỏ qua hook.

Idempotency: (1) `UPDATE hold … WHERE status='ACTIVE'` trong `releaseHold` là cửa duy nhất, chạy hai lần thì lần hai 0 dòng; (2) job đến sớm → so `expires_at` với `now()` của DB, tự lên lịch lại; (3) job và sweeper đua nhau → cùng khoá `orders FOR UPDATE`, người sau thấy đơn không còn `PENDING_PAYMENT` → `SKIP_RELEASE`; (4) bước (1) của hook gọi cổng ngoài tx tối đa 3s/attempt → sweeper chạy song song 8 và có hạn 25s/lượt; hold chưa xử lý xong được lượt sau nhặt lại.

Thời gian giữ: `event.hold_ttl_seconds` (mặc định 600, §5.3 spec nền). Không gia hạn hold ở MVP.

### 3.7 Best available

Đầu vào: `showId, ticketTypeId, qty n (≤ max_per_order)`, tuỳ chọn `sectionId`. `rank` tính lúc materialize (§2.3): `section.priority`, khoảng cách hàng tới sân khấu, độ lệch khỏi giữa hàng, phạt ghế bị che.

1. Duyệt các section có ghế `available` của ticket type, theo `min(rank)` tăng dần (tối đa 5 section).
2. Trong mỗi section, tìm các "đảo" ghế trống liên tiếp (gaps-and-islands trên `pos_in_row`; lối đi tạo khoảng nhảy ≥ 2 nên đảo không vượt lối đi):
   ```sql
   WITH a AS (
     SELECT id, row_label, row_order, pos_in_row, rank,
            pos_in_row - row_number() OVER (PARTITION BY row_label ORDER BY pos_in_row) AS grp
       FROM show_seat
      WHERE show_id=$show AND ticket_type_id=$tt AND section_id=$section AND status='available'
   )
   SELECT row_label, min(row_order) AS row_order, count(*) AS len,
          array_agg(id ORDER BY pos_in_row) AS ids, array_agg(rank ORDER BY pos_in_row) AS ranks
     FROM a GROUP BY row_label, grp HAVING count(*) >= $n
    ORDER BY min(rank) LIMIT 30;
   ```
3. Trong app: với mỗi đảo, trượt cửa sổ độ dài `n`, điểm = `sum(rank)` + `penalty` (đảo bị để lại đúng 1 ghế lẻ ở hai đầu cửa sổ: +2000 mỗi phía — tránh tạo ghế mồ côi khó bán). Chọn 3 cửa sổ điểm thấp nhất trên mọi section đã duyệt.
4. Thử khoá từng cửa sổ theo §3.4 bước 4a trong `SAVEPOINT`; thành công → dừng. Đua thất bại → ứng viên tiếp.
5. Không đảo nào đủ `n` → `409 SEATS_NOT_AVAILABLE_TOGETHER` với `details.maxTogether` (FE gợi ý giảm số lượng hoặc tự chọn ghế trên sơ đồ). Không tự tách ghế ở MVP (body của 02 không có cờ cho việc này).

Độ phức tạp: index `show_seat_avail_idx` thu hẹp theo `(show, tt, section)`; section 5.000 ghế ≈ vài ms.

### 3.8 Hot row GA khi flash sale — bucketed inventory (tuỳ chọn)

Phân tích: lock trên dòng `ticket_type` giữ từ lúc UPDATE tới COMMIT. Theo thứ tự khoá toàn hệ thống (§3.3) UPDATE counter **không** là lệnh cuối: sau nó còn bước ghế của inventory và phần còn lại của 02 (insert `orders`/`order_item`, `promotions.reserve`, `priceOrder`, outbox, commit Multi-AZ). Ước tính thời gian giữ khoá ≈ **3–8 ms** → trần lý thuyết ≈ 125–330 UPDATE/giây/dòng; mức dùng được (p95 lock wait < 20 ms) ≈ **50% trần ≈ 60–165/s**. `05-platform-nfr.md` ước tính đỉnh **~180 UPDATE có điều kiện/giây trên dòng GA nóng nhất** (hold + release + convert) → **vượt** mức dùng được của một dòng: kịch bản đỉnh **phải** bật bucket (hoặc hạ rate phòng chờ).

**Quy tắc bật bucket** (đánh giá cho từng ticket_type GA, trước khi ON_SALE):

| Tải dự kiến trên 1 ticket_type (UPDATE/s, theo mô hình của 05) | `inventory_buckets` |
|---|---|
| < 60 (sự kiện thường, phòng chờ admit ≤ 30/s) | 1 (mặc định) |
| 60–150, hoặc load test p95 lock wait > 20 ms | 4 |
| ≥ 150 — **gồm kịch bản đỉnh 180/s của 05** (hạng GA chủ lực của concert lớn) | 8 (≈ 23/s/bucket); 16 nếu > 400/s |

Ngoài bảng: nếu không muốn bucket, phải hạ `rate` phòng chờ sao cho tải dự kiến < 60/s cho hạng đó. Admin đặt `inventory_buckets` **trước khi ON_SALE**; không đổi khi `held_count > 0` (bảng admin hiển thị cảnh báo khi capacity GA ≥ 10.000 mà buckets = 1 và WR bật). Metric `inventory_lock_wait_ms{ticket_type}` (05) để kiểm chứng sau mỗi đợt mở bán.

```sql
CREATE TABLE ticket_type_bucket (
  ticket_type_id uuid NOT NULL REFERENCES ticket_type(id),
  bucket_no      smallint NOT NULL,
  capacity       int NOT NULL CHECK (capacity >= 0),
  held_count     int NOT NULL DEFAULT 0,
  sold_count     int NOT NULL DEFAULT 0,
  PRIMARY KEY (ticket_type_id, bucket_no),
  CONSTRAINT ticket_type_bucket_no_oversell          -- cùng CHECK như ticket_type, áp cho từng bucket
    CHECK (held_count >= 0 AND sold_count >= 0 AND held_count + sold_count <= capacity)
);
```
- Khởi tạo: chia đều `capacity` vào N bucket. Bất biến: `sum(bucket.capacity) = ticket_type.capacity`; khi bucket bật, `ticket_type.held_count/sold_count` **không** được cập nhật trên đường nóng (giữ 0), số liệu tổng đọc từ `v_ticket_type_stock`. CHECK `ticket_type` vẫn đúng vì counter = 0.
- Giữ chỗ (thay bước 3 của §3.4), `$start = random(0..N-1)`:
  ```sql
  WITH pick AS (
    SELECT ticket_type_id, bucket_no FROM ticket_type_bucket
     WHERE ticket_type_id = $tt AND held_count + sold_count + $qty <= capacity
     ORDER BY (bucket_no - $start + $n) % $n
     LIMIT 1 FOR UPDATE SKIP LOCKED
  )
  UPDATE ticket_type_bucket b SET held_count = b.held_count + $qty
    FROM pick WHERE b.ticket_type_id = pick.ticket_type_id AND b.bucket_no = pick.bucket_no
     AND b.held_count + b.sold_count + $qty <= b.capacity
  RETURNING b.bucket_no;
  ```
  0 dòng → chạy lại **không** `SKIP LOCKED` (chờ khoá) một lần; vẫn 0 → hết vé. Ghi `hold_line.bucket_no`. Release/convert cập nhật đúng bucket đó. (Chỉ 1 bucket bị khoá / tx → không ảnh hưởng thứ tự khoá.)
- Phân mảnh đuôi: khi tổng còn lại < `N × max_per_order`, worker `inventory.bucket-compact` (chạy mỗi 5s khi bucket bật) khoá mọi bucket theo `bucket_no` tăng dần, dồn phần dư về bucket 0: `capacity_i := held_i + sold_i`, `capacity_0 += Σ dư`. Tránh "hết vé giả".

### 3.9 Kiểm soát giới hạn, view tồn kho

| Giới hạn | Nơi thực thi |
|---|---|
| `min_per_order`/`max_per_order` theo ticket_type | App trước tx + kiểm lại sau khi biết ticket_type của ghế (bước 4a) |
| Tổng vé/đơn (≤ 10 mặc định, §9.3 spec nền) | App: `sum(qty) ≤ 10` (cấu hình `orders.max_tickets_per_order`) |
| Vé/khách/suất | `customer_show_quota` (bước 1), atomically |
| 1 hold ACTIVE / khách / suất | unique index `hold_one_active_per_customer_show` |

```sql
CREATE VIEW v_ticket_type_stock AS
SELECT tt.id AS ticket_type_id, tt.show_id, tt.mode,
       CASE WHEN tt.mode='SEATED' THEN ss.total ELSE coalesce(b.cap, tt.capacity) END AS capacity,
       CASE WHEN tt.mode='SEATED' THEN ss.held  ELSE coalesce(b.held, tt.held_count) END AS held,
       CASE WHEN tt.mode='SEATED' THEN ss.sold  ELSE coalesce(b.sold, tt.sold_count) END AS sold,
       CASE WHEN tt.mode='SEATED' THEN ss.avail
            ELSE coalesce(b.cap, tt.capacity) - coalesce(b.held, tt.held_count) - coalesce(b.sold, tt.sold_count) END AS available
  FROM ticket_type tt
  LEFT JOIN LATERAL (SELECT count(*) FILTER (WHERE status <> 'blocked') total,
                            count(*) FILTER (WHERE status='held') held,
                            count(*) FILTER (WHERE status='sold') sold,
                            count(*) FILTER (WHERE status='available') avail
                       FROM show_seat WHERE ticket_type_id = tt.id) ss ON tt.mode='SEATED'
  LEFT JOIN LATERAL (SELECT sum(capacity) cap, sum(held_count) held, sum(sold_count) sold
                       FROM ticket_type_bucket WHERE ticket_type_id = tt.id) b ON tt.inventory_buckets > 1;
```
(cần thêm `CREATE INDEX show_seat_tt_idx ON show_seat (ticket_type_id, status);`)

---

## 4. Waiting room

> **Đã chuyển sang `06-waiting-room.md`** (một hàng chung cho mọi sự kiện, mô hình bốc số, dịch vụ `apps/queue`). Nội dung cũ của mục này (hàng đợi theo event, key `wr:{e:ID}:*`, heartbeat) **không còn hiệu lực**.
>
> Phần còn lại thuộc 01: endpoint tạo hold và `POST /v1/me/orders` (02) gắn `AdmissionGuard` theo `06` §7.9. Mã lỗi `ADMISSION_REQUIRED` / `ADMISSION_INVALID` / `ADMISSION_EXPIRED` giữ nguyên. Endpoint public (catalog, seatmap, availability) không bị gác.

---

## 5. API

Tiền tố `/v1`. Lỗi theo §6 spec nền. POST tạo/thay đổi dùng `Idempotency-Key`.

### 5.1 Public (không đăng nhập, CDN-cacheable)

| Method & path | Request | Response 200 | Cache |
|---|---|---|---|
| `GET /public/categories` | — | `[{id, slug, name}]` (theo `Accept-Language`) | s-maxage=300 |
| `GET /public/events` | `q?, category?, province?, from?, to?, sort=soonest\|relevance\|newest, cursor?, limit≤50` | `{items:[EventCard], nextCursor}`; `EventCard = {id, slug, title, coverUrl, category, firstShowAt, cityName, minPrice, status}` | s-maxage=60 |
| `GET /public/events/{slug}` | — | `EventDetail = {id, slug, title, descriptionHtml, organizerName, ageMin, images, status, saleOpensAt, shows:[{id, name, startsAt, endsAt, venue:{name,address,cityName,lat,lng}, hasSeating, status, ticketTypes:[{id, name, price, mode, minPerOrder, maxPerOrder, saleStartsAt, saleEndsAt, state}]}]}`; slug cũ → `301` | s-maxage=30, swr=300 |
| `GET /public/shows/{id}/seatmap` | — | `{version, url}` | s-maxage=5 |
| `GET /public/shows/{id}/availability` | — | §2.5 | s-maxage=1, swr=3 |

Tiền (`price`, `minPrice`) là **string số nguyên** (`Money`, vd `"1500000"`). `minPrice` và `ticketTypes[].state` (`UPCOMING|AVAILABLE|LOW|SOLD_OUT|ENDED|PAUSED`) tính khi đọc; không lộ số lượng chính xác.

### 5.2 Người mua (`/me`, cần đăng nhập)

| Method & path | Request | Response | Lỗi |
|---|---|---|---|
| Phòng chờ (`/wr/v1/join`, `/redeem`, `/me`, `/status`) | xem `06-waiting-room.md` §7 | — | — |
| `POST /me/orders` (**do 02 sở hữu**, 02 §9.1) | phần inventory của body: `{showId, items?: [{ticketTypeId, qty}], seats?: [showSeatId]}` + header `X-Admission-Token`; ít nhất một trong `items`/`seats`; `items` với loại SEATED = best available | `201 OrderView` (02); tiền là `Money` string | §5.4 + mã của 02 |

Đề nghị `OrderView` có `expiresAt` + `serverTime` để client tính đếm ngược theo độ lệch đồng hồ (§5.4 spec nền: chỉ để hiển thị).

### 5.3 Admin (`/admin`, RBAC)

| Method & path | Mô tả | Quyền |
|---|---|---|
| `GET/POST /admin/categories`, `PATCH/DELETE /admin/categories/{id}` | CRUD danh mục | `catalog.manage` |
| `GET/POST /admin/venues`, `GET/PATCH /admin/venues/{id}` | CRUD venue | `venue.manage` |
| `POST/PATCH/DELETE /admin/venues/{id}/sections[/{sid}]` | section + geometry | `venue.manage` |
| `POST /admin/venues/{id}/sections/{sid}/seats/generate` | grid generator §2.2 | `venue.manage` |
| `POST /admin/venues/{id}/seats/import` | CSV §2.2 | `venue.manage` |
| `GET /admin/venues/{id}/seats?sectionId=` | danh sách ghế | `venue.read` |
| `GET/POST /admin/events`, `GET/PATCH /admin/events/{id}` | CRUD event (PATCH theo bảng §1.3) | `event.manage` |
| `POST /admin/events/{id}/publish` · `/cancel {reason}` · `/start-sale` | chuyển trạng thái | `event.publish` |
| `POST /admin/events/{id}/shows`, `PATCH/DELETE /admin/shows/{id}`, `POST /admin/shows/{id}/cancel` | show | `event.manage` |
| `POST /admin/shows/{id}/ticket-types`, `PATCH/DELETE /admin/ticket-types/{id}` | ticket type | `event.manage` |
| `POST /admin/shows/{id}/seats/materialize` | §2.3 | `event.manage` |
| `GET /admin/shows/{id}/seats?status=&sectionId=` · `PATCH /admin/shows/{id}/seats` | xem chi tiết (held/sold/blocked, orderId) · gán giá/chặn §2.4 | `inventory.read` · `inventory.manage` |
| `GET /admin/shows/{id}/inventory` | `v_ticket_type_stock` + số hold ACTIVE | `inventory.read` |
| `POST /admin/holds/{id}/release` | nhả cưỡng bức (gọi 02 huỷ đơn) | `inventory.manage` |
| `POST /admin/media/presign` · `POST /admin/media/{id}/complete` | §1.6 | `catalog.manage` |
| waiting-room | `06-waiting-room.md` §7.7 | `waiting_room.control` |

### 5.4 Mã lỗi

| Code | HTTP | Khi nào |
|---|---|---|
| `EVENT_NOT_FOUND` / `SHOW_NOT_FOUND` / `TICKET_TYPE_NOT_FOUND` | 404 | |
| `SALES_CLOSED` | 409 | không bán được lúc này; `details.reason ∈ EVENT_NOT_ON_SALE \| SHOW_NOT_SCHEDULED \| NOT_STARTED \| ENDED \| PAUSED`, `details.saleStartsAt?` (mã dùng chung với 02) |
| `SOLD_OUT` | 409 | hết vé loại này |
| `INSUFFICIENT_QUANTITY` | 409 | còn ít hơn yêu cầu; `details.remaining` chỉ trả nếu ≤ `max_per_order` |
| `SEAT_UNAVAILABLE` | 409 | `details.unavailableSeatIds` |
| `SEATS_NOT_AVAILABLE_TOGETHER` | 409 | `details.maxTogether` |
| `QUANTITY_LIMIT_EXCEEDED` | 422 | `details.scope ∈ ORDER_MIN \| ORDER_MAX \| ORDER_TOTAL \| CUSTOMER_SHOW`, `details: {limit, used?}` (mã dùng chung với 02) |
| `ACTIVE_ORDER_EXISTS` | 409 | khách đã có hold ACTIVE cho suất này; `details.orderId` — FE chuyển tới đơn đang giữ (mã dùng chung với 02) |
| `INVALID_SEAT_SELECTION` | 422 | ghế không thuộc show / trùng / quá số lượng |
| `ADMISSION_REQUIRED` / `ADMISSION_INVALID` / `ADMISSION_EXPIRED` | 403 | `06` §7.9 |
| `INVENTORY_BUSY` | 503 | lock/statement timeout; `Retry-After: 1` |
| `ADMIN_BUSY_RETRY` | 503 | admin: thao tác khoá `event → show FOR UPDATE` (huỷ, tạm dừng, đổi sức chứa, …) chờ quá `lock_timeout = 5s` sau khách đang giữ `FOR SHARE`; `Retry-After: 2` |
| `CAPACITY_BELOW_COMMITTED` | 409 | admin giảm capacity < `held+sold`; `details.committed` |
| `BUCKETS_CHANGE_NEEDS_EMPTY` | 409 | admin đổi `inventoryBuckets` khi còn vé `held+sold > 0` (tính cả các bucket); `details.committed` |
| `SEATS_IN_USE` | 409 | materialize lại / đổi venue khi đã có held/sold |
| `INVALID_STATE_TRANSITION` | 409 | chuyển trạng thái event/show không hợp lệ |
| `IMPORT_VALIDATION_FAILED` | 422 | `details.errors[] {line, code, message}` |
| `VENUE_NOT_FOUND` | 404 | admin: địa điểm không tồn tại |
| `PAYLOAD_TOO_LARGE` | 413 | admin: tệp sơ đồ ghế > 2 MB; `details.maxBytes` |
| `SEATMAP_INVALID` | 422 | admin: tệp `seatmap/v1` sai; `details.issues[]` (`"path: message"`) |
| `SEATMAP_IN_USE` | 409 | admin: thay sơ đồ khi một suất tại địa điểm có ghế held/sold; `details.seats` |
| `SEATMAP_MISSING` | 422 / 404 | admin: materialize khi địa điểm chưa có ghế (422); GET sơ đồ khi chưa có (404) |
| `TICKET_TYPE_NOT_SEATED` | 422 | admin: gán ghế cho loại vé không phải SEATED; `details.mode` |
| `TICKET_TYPE_NOT_ACTIVE` | 409 | admin: gán ghế cho loại vé không ACTIVE/PAUSED; `details.status` |
| `TICKET_TYPE_IN_USE` | 409 | admin: xoá loại vé đã có giữ/bán, đã mở bán, hoặc còn ghế/đơn tham chiếu |
| `EVENT_NOT_DRAFT` | 409 | admin: materialize ghế khi sự kiện không còn DRAFT; `details.status` |
| `EVENT_MOVED` | 301 | public `GET /v1/events/{slug}` với slug cũ (`event_slug_history`): `Location: /v1/events/{slug mới}`, body `{code, slug}`, `Cache-Control: public, max-age=60` |
| `SLUG_TAKEN` | 409 | admin: slug là slug hiện tại hoặc slug cũ của sự kiện khác; `details.slug` |
| `MEDIA_TYPE` | 415 | admin presign: mime ngoài jpeg/png/webp; cũng là `media_asset.error` khi magic bytes ≠ mime đã ký |
| `MEDIA_TOO_LARGE` | 413 | admin presign: `bytes` > 10 MB; `details.maxBytes`; cũng là `media_asset.error` |
| `MEDIA_INVALID` | — | `media_asset.error`: không giải mã được, < 320×180, > 8000 px một chiều hoặc > 40 MP |
| `MEDIA_ABANDONED` | — | `media_asset.error`: PENDING quá 24 h (job định kỳ `media.abandoned`, mỗi giờ) |
| `MEDIA_NOT_FOUND` | 404 / 422 | admin: media không tồn tại (GET/complete 404; `coverMediaId` 422) |
| `MEDIA_NOT_READY` | 422 | admin: `coverMediaId` chưa READY (PENDING/FAILED); `details.status` |
| `MEDIA_NOT_UPLOADED` | 409 | admin complete khi chưa PUT tệp lên `uploads/{id}` |
| `MEDIA_UNAVAILABLE` | 503 | admin media khi api không có cấu hình S3 |
| `COVER_REQUIRED` | 422 | admin: bỏ ảnh bìa (`coverMediaId: null`) của sự kiện đã publish |

---

## 6. Domain events (outbox)

Tên `<module>.<entity>.<event>`, payload có `eventVersion: 1`, `occurredAt`. Ghi trong cùng tx với thay đổi.

| Event | Payload chính | Consumer |
|---|---|---|
| `catalog.event.published` | `eventId, slug` | web revalidate (04), search cache bust |
| `catalog.event.updated` | `eventId, changedFields[]` | web revalidate |
| `catalog.event.status_changed` | `eventId, from, to` (ON_SALE, SOLD_OUT, ENDED) | web revalidate, reporting |
| `catalog.event.cancelled` | `eventId, reason` | 02 (hoàn tiền hàng loạt), 03 (VOID vé, thông báo) |
| `catalog.show.rescheduled` | `showId, eventId, oldStartsAt, newStartsAt, oldEndsAt, newEndsAt` | 03 (thông báo người giữ vé, cập nhật dữ liệu soát vé) |
| `catalog.show.cancelled` | `showId, eventId` | 02, 03 |
| `catalog.ticket_type.changed` | `ticketTypeId, showId, seqNo, changedFields[], capacity?, price?` (cũng phát khi tạo mới) | web revalidate |
| `catalog.seatmap.published` | `showId, version` | web, xoá cache availability |
| `inventory.hold.created` | `holdId, orderId, showId, customerId, expiresAt, items[{ticketTypeId, qty}], seats[]` | recompute-sellout, reporting |
| `inventory.hold.released` | `holdId, orderId, showId, reason` | recompute-sellout |
| `inventory.hold.converted` | `holdId, orderId, showId, lateReacquire: bool` | reporting |
| `inventory.seats.changed` | `showId, op, count` (admin chặn/gán) | audit, seatmap build |

---

## 7. Edge cases & failure modes

| Tình huống | Xử lý |
|---|---|
| **Redis down** | Tồn kho không bị ảnh hưởng (Postgres là nguồn sự thật, D3). Availability: bỏ cache, truy vấn DB với cache in-process 2s/instance + CloudFront vẫn chắn. Phòng chờ: theo `06` §9 (không cấp admission mới; token đã cấp vẫn dùng được). Job hết hạn BullMQ không chạy → hold không bao giờ nhả sớm; khi Redis về, sweeper dọn tồn đọng. |
| **DB failover giữa lúc giữ chỗ** (RDS Multi-AZ 60–120s) | Tx đang chạy bị huỷ, chưa commit → không có trạng thái nửa vời. Client nhận 503, retry cùng `Idempotency-Key`. Tx đã commit nhưng response mất → retry trả kết quả đã lưu theo idempotency key; nếu idempotency store chưa ghi kịp, request mới đụng `ACTIVE_ORDER_EXISTS` → trả `orderId` để FE tiếp tục. Job hết hạn thất bại → retry backoff; hold nhả muộn hơn, không bao giờ sớm. Admin nên `pause` phòng chờ khi có failover (cảnh báo tự động, 05). |
| **Lệch đồng hồ** | Mọi `expires_at`/cửa sổ bán so với `now()` của DB. Job đến sớm → điều kiện `expires_at <= now()` chặn, tự lên lịch lại. JWT leeway 5s; server API đồng bộ NTP (Fargate có sẵn). Client đếm ngược theo `expiresAt - serverTime`. |
| **Double-click / gửi lại** | `Idempotency-Key` (FE sinh 1 lần / lượt bấm) → cùng kết quả; khác key → `ACTIVE_ORDER_EXISTS`. Nút bị disable khi đang gửi (04). |
| **Hai người chọn trùng ghế** | Một người thắng; người kia `409 SEAT_UNAVAILABLE` ngay (SKIP LOCKED), không chờ. |
| **Show đổi lịch** | Hold và vé giữ nguyên; `catalog.show.rescheduled` → 03 thông báo; chính sách hoàn tiền tuỳ chọn do 02. Nếu thời gian mới làm `sale_ends_at > ends_at` mới → cảnh báo admin, không tự sửa. Đổi venue: cấm khi có `show_seat` held/sold (`SEATS_IN_USE`); quy trình chuyển venue = tạo show mới + đổi vé thủ công (ngoài phạm vi MVP). |
| **Giảm capacity GA xuống dưới đã bán** | `UPDATE ticket_type SET capacity=$new WHERE id=$id AND held_count + sold_count <= $new` (khi bucket bật: phải compaction trước, chỉ giảm bucket có dư); 0 dòng → `409 CAPACITY_BELOW_COMMITTED {committed}`. CHECK constraint chặn cả khi lỗi code. Muốn ngừng bán ngay: đặt `capacity = held+sold` hoặc `PAUSED`. |
| **Xoá/đổi ghế venue khi show đang dùng** | `show_seat` chụp lại nhãn; seat chỉ xoá mềm; FK `RESTRICT`. Show đã materialize không đổi theo venue trừ khi materialize lại (chỉ khi không có held/sold). |
| **Chặn ghế đang held** | Bị bỏ qua (`skipped[]`); admin chặn lại sau khi nhả, hoặc nhả cưỡng bức hold. |
| **Đổi giá khi khách đang giữ** | `createHold` trả `unitPrice` tại thời điểm giữ; 02 chụp vào `order_item`. Giá mới chỉ áp cho hold mới. |
| **ticket_type bị PAUSED khi khách đang giữ** | Hold vẫn hợp lệ tới khi hết hạn/thanh toán. |
| **Event bị huỷ khi có hold ACTIVE** | Cancel handler (02) huỷ đơn PENDING_PAYMENT → `releaseHold(tx, holdId, 'SHOW_CANCELLED')`; đơn PAID → hoàn tiền. |
| **Bot spam availability** | CDN cache 1s → origin không bị ảnh hưởng; WAF rate limit theo IP (05). |
| **Khách bị kẹt ở VNPay khi hold hết hạn** | Đơn EXPIRED, ghế nhả; IPN thành công đến sau → 02 gọi `reacquire`; không còn chỗ → 02 hoàn tiền tự động (§4 spec nền). |
| **Sweeper và job chạy cùng lúc** | Cùng khoá `order` rồi quota; người sau thấy hold không còn ACTIVE → no-op. |
| **Worker chết giữa xáo pre-queue** | `pre:snap` còn nguyên; job `open` retry: kiểm `ZSCORE q` của từng member để bỏ qua người đã được thêm (idempotent), tiếp tục. |
| **Tổng quota lệch do bug** | Job đối soát hằng giờ (§8.3 invariant) → cảnh báo, sửa bằng script có review. |

---

## 8. Kiểm thử chống bán vượt

Chạy trên **Postgres 16 thật** (Testcontainers), không mock DB. Redis thật cho phòng chờ.

### 8.1 Unit/integration từng hàm

| # | Test | Kỳ vọng |
|---|---|---|
| T1 | GA capacity 10, hold 10 → hold 1 | lần 2 `SOLD_OUT`; `held=10` |
| T2 | GA còn 3, hold 4 | `INSUFFICIENT_QUANTITY`, `remaining=3`; không đổi counter |
| T3 | Seated hold [s1,s2,s3], s2 đã held | `SEAT_UNAVAILABLE [s2]`; s1, s3 vẫn `available`; không có hold row |
| T4 | Hold → release → release | lần 2 `{released:false}`; counter về 0 đúng một lần |
| T5 | Hold → expire job + sweeper + release đồng thời (100 lần lặp) | mỗi lần đúng 1 cái thành công; counter, quota đúng |
| T6 | Job hết hạn chạy trước `expires_at` | không nhả |
| T7 | Hold → convert | ghế `sold`, `order_id` set; GA `held→sold`; quota `held→sold` |
| T8 | Hold → expire → convert | `convertHoldToSold` trả `false`; `reacquire` trả `true` nếu còn chỗ (hold vẫn `EXPIRED`, ghế `sold`), `false` nếu ghế đã bán người khác và không có thay đổi nào sau savepoint |
| T8b | Expiry processor → `onHoldExpiring` | hold `EXPIRED` và đơn `EXPIRED` trong cùng tx: inject lỗi sau `releaseHold` → cả hai rollback (ghế vẫn `held`, đơn vẫn `PENDING_PAYMENT`) |
| T8c | Đếm khoá | bật `log_lock_waits`, chạy C3: mọi tx giữ khoá theo thứ tự `orders → payment_attempt → quota → hold → ticket_type → show_seat → promotion` (kiểm bằng wrapper ghi trình tự lệnh trong test) |
| T9 | Quota 4: hold 3, release, hold 4, convert, hold 1 | hold cuối `QUANTITY_LIMIT_EXCEEDED` (`scope=CUSTOMER_SHOW`) |
| T10 | Cùng khách 2 hold cùng show | `ACTIVE_ORDER_EXISTS` |
| T11 | Giảm capacity < held+sold; `UPDATE` thô bỏ qua điều kiện WHERE (đẩy `held_count` vượt capacity, hoặc về âm) trên `ticket_type` và trên `ticket_type_bucket` | API trả `CAPACITY_BELOW_COMMITTED`; các UPDATE thô lỗi `23514` với tên `ticket_type_no_oversell` / `ticket_type_bucket_no_oversell` |
| T12 | Best available n=4, hàng có 3 trống + lối đi + 2 trống | không chọn qua lối đi; chọn hàng khác hoặc `SEATS_NOT_AVAILABLE_TOGETHER` |
| T13 | Best available không để lại ghế lẻ khi có lựa chọn tương đương | ưu tiên cửa sổ không tạo orphan |
| T14 | Ghế `blocked/UNASSIGNED` sau materialize | không giữ được cho tới khi gán ticket_type |
| T15 | Bucket N=8, capacity 20, max_per_order 4 | bán hết đúng 20 (nhờ compaction), không vượt |
| T16 | Tạo ticket_type #1,#2,#3, xoá #3, tạo mới; tạo song song 20 ticket_type cùng show | mới có `seq_no=4`; 20 cái song song có seq_no phân biệt; PATCH `seq_no` bị bỏ qua |

### 8.2 Test đồng thời (bắt buộc trong CI, job `inventory-concurrency`)

Harness: script Node chạy trong CI, pool `pg` 50 kết nối, các worker bắt đầu cùng lúc bằng một barrier (Promise chờ tín hiệu), mỗi worker gọi **đúng service thật** (`OrderService.create` → `createHold` trong tx), không qua HTTP để tối đa tranh chấp.

| Kịch bản | Thiết lập | Khẳng định |
|---|---|---|
| C1 GA flash | capacity 1.000; 5.000 client, qty ngẫu nhiên 1–4, mỗi client 1 customer | `Σ qty thành công ≤ 1.000`; `= held_count`; phần còn lại `< min(qty bị từ chối vì thiếu)`; 0 lỗi `40P01` (deadlock) |
| C2 Ghế chồng lấn | 200 ghế; 1.000 client chọn 2–6 ghế ngẫu nhiên từ 40 ghế "hot", thứ tự id **không sắp** ở input | không ghế nào thuộc 2 hold; `count(status='held') = Σ ghế thành công`; 0 deadlock |
| C3 Hỗn hợp vòng đời | 60s: client liên tục hold → (50% convert, 30% release, 20% để hết hạn với TTL 3s) + sweeper mỗi 1s + admin chặn/gán ghế ngẫu nhiên | invariant §8.3 đúng **sau mỗi giây** (truy vấn kiểm trong tx `REPEATABLE READ`) |
| C4 Một khách nhiều tab | 1 customer, 50 request song song, limit 4 | đúng 1 hold ACTIVE; tổng vé ≤ 4 |
| C5 Bucket | C1 với `inventory_buckets=16` | như C1; tổng bán = capacity khi cầu > cung |
| C6 Chaos | C1 + `pg_terminate_backend` ngẫu nhiên 5% kết nối giữa tx | invariant đúng; không hold "mồ côi" (hold ACTIVE không có order) |

Load test toàn hệ (k6, 50.000 VU qua phòng chờ, staging) mô tả ở `05-platform-nfr.md`; cùng bộ invariant chạy sau test.

### 8.3 Invariant (SQL, chạy trong test và job đối soát hằng giờ ở production)

```sql
-- I1: GA không vượt (cả bucket)
SELECT id FROM ticket_type WHERE mode='GA' AND held_count + sold_count > capacity;
SELECT * FROM ticket_type_bucket WHERE held_count + sold_count > capacity;
-- I2: held_count khớp hold ACTIVE (ticket_type không bucket)
SELECT tt.id FROM ticket_type tt
  LEFT JOIN (SELECT hl.ticket_type_id, sum(hl.qty) q FROM hold_line hl JOIN hold h ON h.id=hl.hold_id
              WHERE h.status='ACTIVE' GROUP BY 1) a ON a.ticket_type_id = tt.id
 WHERE tt.mode='GA' AND tt.inventory_buckets=1 AND tt.held_count <> coalesce(a.q,0);
-- I3: sold_count khớp hold CONVERTED trừ phần releaseSold (so với order_item còn hiệu lực — view của 02)
-- I4: ghế held ⇔ hold ACTIVE
SELECT s.id FROM show_seat s LEFT JOIN hold h ON h.id = s.hold_id
 WHERE s.status='held' AND (h.id IS NULL OR h.status <> 'ACTIVE');
SELECT h.id FROM hold h JOIN hold_line hl ON hl.hold_id=h.id JOIN ticket_type tt ON tt.id=hl.ticket_type_id
 WHERE h.status='ACTIVE' AND tt.mode='SEATED'
   AND hl.qty <> (SELECT count(*) FROM show_seat WHERE hold_id=h.id AND ticket_type_id=tt.id);
-- I5: mỗi ghế sold thuộc đúng 1 đơn PAID/FULFILLED/… (join order của 02); mỗi show_seat có ≤ 1 ticket
--     VALID/CHECKED_IN (đã được partial unique index của 03 bảo đảm — test vẫn thử chèn vé thứ hai, kỳ vọng 23505)
-- I6: quota khớp
SELECT q.* FROM customer_show_quota q
  LEFT JOIN (SELECT show_id, customer_id, sum(total_qty) q FROM hold WHERE status='ACTIVE' GROUP BY 1,2) a
         USING (show_id, customer_id)
 WHERE q.held_qty <> coalesce(a.q,0);
```
Mọi truy vấn phải trả 0 dòng; khác 0 ở production → cảnh báo P1.

### 8.4 Phòng chờ

Đã chuyển sang `06-waiting-room.md` §12. Phía 01 chỉ cần kiểm `AdmissionGuard` trên endpoint giữ chỗ (ca W10 của 06).

---

## 9. Đề xuất thay đổi spec nền

1. **§5.1 — vé có ghế không dùng counter trên `ticket_type`.** Spec nền mô tả `capacity/held_count/sold_count` cho GA; tài liệu này làm rõ SEATED để NULL/0 và lấy số liệu từ `show_seat` (tránh hot row thứ hai, một nguồn sự thật). Đề nghị ghi rõ trong §5.
2. **§5.1 — tuỳ chọn bucketed inventory** (`ticket_type_bucket`, §3.8) cho hạng GA rất lớn. Vẫn đúng tinh thần D4 (UPDATE có điều kiện, CHECK giống hệt trên từng bucket). Với ước tính ~180 UPDATE/s trên dòng GA nóng nhất của 05, kịch bản đỉnh **sẽ bật bucket** (8) cho hạng GA chủ lực, nên câu "đủ nhanh" của D4 nên kèm điều kiện: "1 dòng/ticket_type khi tải < ~60 UPDATE/s; trên đó dùng bucket hoặc hạ rate phòng chờ" (ngưỡng thấp vì theo thứ tự khoá toàn hệ thống, khoá `ticket_type` kéo dài qua phần việc còn lại của tx tạo đơn — xem mục 8).
3. **§5.2 — dùng `ORDER BY id FOR UPDATE SKIP LOCKED`** trong câu giữ ghế (ví dụ ở spec nền dùng `UPDATE … id = ANY(...)` trực tiếp, không bảo đảm thứ tự lấy khoá) và ghi rõ trong khối "inventory" của thứ tự khoá toàn hệ thống: `customer_show_quota → hold → ticket_type → show_seat` (§3.3).
4. **§4 — thêm bảng `customer_show_quota`** vào mô hình dữ liệu (thực thi giới hạn vé/khách/suất ở giả định §9.3) và ràng buộc "1 hold ACTIVE / khách / suất".
5. **§4 — `SOLD_OUT` là trạng thái đảo ngược được của event**, tính lại khi chỗ được nhả; spec nền nên mô tả vòng đời event (hiện chưa có).
6. **D5 — phòng chờ yêu cầu đăng nhập trước khi vào hàng** và fail closed khi Redis lỗi. Đây là lựa chọn ảnh hưởng UX (04) và vận hành (05); cần xác nhận.
7. **Hợp đồng với 02 — hai bổ sung nhỏ** (02 nên cập nhật bảng phụ thuộc §10): (a) `createHold` nhận `orderId` do 02 sinh sẵn (UUIDv7) vì 02 gọi `createHold` trước `INSERT orders` mà `hold.order_id` là `NOT NULL UNIQUE`; (b) `reacquire(tx, showId, items, {orderId, customerId})` — cần `orderId` để ghi `show_seat.order_id` và `customerId` để cập nhật quota; `items` = `[{ticketTypeId, showSeatId?}]` từ `order_item`. `reacquire` không đụng `hold` (hold cũ giữ `EXPIRED`), nên máy trạng thái hold không có ngoại lệ quay lui.
8. **Thứ tự khoá `orders → payment_attempt → inventory → promotion`** làm khoá dòng `ticket_type` nóng kéo dài qua `INSERT orders/order_item`, `promotions.reserve`, `priceOrder`, outbox. Đề nghị 02 tính giá nháp và kiểm mã giảm giá (đọc, không khoá) **trước** `createHold`, chỉ để phần ghi tối thiểu sau đó. Không đổi thứ tự khoá; chỉ rút ngắn đoạn giữ khoá.
9. **Tiền trong JSON là string số nguyên** và **một đơn = một suất**: 01 đã áp dụng (seatmap `price`, `EventDetail.price`, `minPrice`; `createHold` một `showId`). Đồng ý đưa vào spec nền §6 và §4 như 02 đề xuất.
