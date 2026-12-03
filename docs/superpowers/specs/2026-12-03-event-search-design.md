# Tìm kiếm sự kiện và nghệ sĩ bằng Elasticsearch

Ngày: 2026-12-03. Trạng thái: bản nháp chờ duyệt. Làm **sau** plan scale (`docs/superpowers/plans/2026-12-03-scalable-deploy.md`): dùng lại chứng chỉ dev, overlay k8s và cách cấu hình TLS của plan đó.

## Ý định

Người mua gõ tên sự kiện hoặc tên nghệ sĩ và thấy các sự kiện liên quan. Postgres (schema `catalog`) vẫn là nơi lưu chính. Elasticsearch là lớp tìm kiếm đặt bên trên, đồng bộ từ catalog, dựng lại được bất cứ lúc nào.

## Mục tiêu

1. Admin nhập danh sách nghệ sĩ cho mỗi sự kiện (tên tự do, kiểu (a) người dùng đã chọn).
2. Người mua tìm theo tên sự kiện và tên nghệ sĩ:
   - gõ không dấu vẫn ra (`son tung` → "Sơn Tùng", `hoa nhac` → "Hòa nhạc");
   - gõ dở vẫn ra (`son tu` → "Sơn Tùng");
   - gõ sai nhẹ vẫn ra (`son tunh` → "Sơn Tùng").
3. Chỉ trả sự kiện đang công khai: `is_listed` và trạng thái `PUBLISHED`, `ON_SALE`, `SOLD_OUT`.
4. Service `search` riêng; ES chết thì chỉ tìm kiếm trả 503, mọi thứ khác chạy bình thường.
5. Dev chạy ES 1 node (open source); prod dùng Elastic Cloud trên GCP, `asia-southeast1`. Cùng bản ES (cùng major) ở hai nơi.

## Không làm

- Đối tượng nghệ sĩ riêng, trang nghệ sĩ, theo dõi nghệ sĩ.
- Gợi ý khi đang gõ (autocomplete từng phím), lọc nhiều chiều (giá, ngày, thành phố) trên trang kết quả, sắp xếp theo độ phổ biến.
- Tìm kiếm cho admin (backoffice giữ danh sách hiện có).
- Tìm trong mô tả dài (`description_html`).

## Điều không được xảy ra

- Sự kiện nháp, đã huỷ, đã kết thúc, hay đã ẩn (`is_listed = false`) lọt vào kết quả.
- Snapshot cũ ghi đè snapshot mới trong index (giao lại, đọc lại topic).
- ES chậm hoặc chết làm chậm trang sự kiện, mua vé hay admin.
- Đường mua có thêm phụ thuộc mới.

## Cách đã cân nhắc

| Cách | Mô tả | Đổi lại |
|---|---|---|
| **A. Service `search` riêng (đã chọn)** | binary Go mới đọc `dticket.catalog.event-state.v1`, ghi ES, phục vụ `GET /v1/search` | thêm một service phải deploy |
| B. Gắn vào catalog | catalog ghi ES qua job outbox, phục vụ tìm kiếm | catalog bị buộc vào ES; scale tìm kiếm phải scale cả catalog |
| C. Postgres `unaccent` + `pg_trgm` | không thêm hạ tầng | người dùng chọn ES |

Chọn A vì cô lập lỗi, scale riêng, và dựng lại index được từ topic compact sẵn có.

## Luồng

```
admin → catalog (PG catalog.event.artists) → outbox → Kafka dticket.catalog.event-state.v1 (compact, snapshot đầy đủ + version)
      → search (consumer group search.indexer) → ES alias events → index events-v<N>
người mua → gateway /v1/search → search → ES (query) → JSON kết quả
```

## Thay đổi ở catalog

- Cột `artists text[] NOT NULL DEFAULT '{}'` trên `catalog.event` (migration catalog). Mỗi tên trim, bỏ trùng không phân biệt hoa thường, tối đa 20 tên, mỗi tên tối đa 100 ký tự.
- API admin tạo / sửa sự kiện nhận và trả `artists`; màn admin có ô nhập nhiều tên (mỗi dòng một tên hoặc dạng chip).
- Trang sự kiện công khai hiện danh sách nghệ sĩ.
- Snapshot `EventState` (`proto/dticket/events/v1/catalog.proto`) thêm các trường cần cho tìm kiếm và hiển thị kết quả (chỉ thêm, trường mới `optional` hoặc repeated, consumer cũ bỏ qua):
  - `repeated string artists`
  - `string summary`
  - `string category_name`, `string category_slug`
  - `string province_code`
  - `string cover_url` (URL ảnh cỡ nhỏ nhất dùng cho thẻ kết quả)
  - `string title_en`
  - `repeated string tags`
- Sửa nghệ sĩ là một lần ghi admin như mọi lần khác: tăng `state_version`, phát snapshot mới.
- Snapshot cũ (trước thay đổi) thiếu các trường trên: indexer coi là rỗng. Sau deploy, chạy `-backfill-event-state` để phát lại snapshot của mọi sự kiện.

## Service `search`

- Binary `cmd/search`, package `internal/search`. Không có schema Postgres: trạng thái duy nhất là index ES và offset của consumer group.
- **Indexer:** consumer group `search.indexer` trên `dticket.catalog.event-state.v1`.
  - Mỗi snapshot ghi một document id = `event_id`, dùng **external versioning** của ES với `version` của snapshot. Snapshot có version ≤ version đang lưu bị ES từ chối (409), indexer coi là thành công. Snapshot cũ không bao giờ ghi đè.
  - Sự kiện không còn công khai vẫn được ghi, kèm cờ `searchable = false`; query luôn lọc `searchable = true`. Như vậy một snapshot "huỷ" có version mới hơn luôn thắng.
  - Lỗi ES tạm thời: thử lại, không commit offset. Lỗi vĩnh viễn (document sai): DLQ như các consumer khác.
- **Index và dựng lại:**
  - Alias `events` trỏ tới `events-v<N>`. Lệnh `search reindex` tạo `events-v<N+1>`, đọc topic từ đầu bằng một consumer group tạm, xong thì chuyển alias và xoá index cũ.
  - Đổi mapping chỉ bằng cách này.
  - Khi khởi động, nếu alias chưa có thì tạo index đầu tiên và alias.
- **Mapping:**
  - Analyzer tiếng Việt tự định nghĩa: tokenizer `standard`, `lowercase`, `asciifolding` giữ bản gốc (`preserve_original`). Bộ lọc này biến `đ` thành `d`.
  - Trường `title`, `title_en`, `artists`, `summary` dùng analyzer trên. `title` và `artists` có thêm subfield edge n-gram (2–20) để gõ dở vẫn ra.
  - Trường lọc / hiển thị: `searchable`, `status`, `slug`, `first_show_at`, `province_code`, `category_slug`, `cover_url`, `min_price` (giá thấp nhất trong các loại vé của suất chưa huỷ), `venue_names`.
- **API:** `GET /v1/search?q=<text>&page=<n>`
  - `q` sau khi trim dài 1–100 ký tự. Trống hoặc quá dài: 400 `INVALID_QUERY`.
  - 20 kết quả mỗi trang, `page` từ 1 đến 10.
  - Kết quả: `{ items: [{ slug, title, artists, coverUrl, firstShowAt, provinceCode, venueNames, minPrice, status }], total, page }`.
  - Truy vấn `multi_match` trên `title^3`, `artists^3`, các subfield n-gram, `title_en^2`, `summary`; `fuzziness: AUTO` cho phần khớp từ đầy đủ. Lọc `searchable = true`. Cùng điểm thì sự kiện có `first_show_at` sắp tới gần hơn đứng trước.
  - ES lỗi hoặc quá 800 ms: 503 `SEARCH_UNAVAILABLE` + `Retry-After: 2`.
  - Gateway: route `/v1/search` → `search`; cache 30 s theo query string; rate limit theo IP.
- **Cổng nội bộ:** `/healthz`, `/readyz` (đỏ khi không với tới ES), `/metrics` như các service khác. Metric chính: độ trễ query, lag của `search.indexer`, số lần ES lỗi.

## Web

- Ô tìm trên thanh đầu trang (mọi trang công khai) và trang `/search?q=…`: danh sách thẻ sự kiện (ảnh, tên, nghệ sĩ, ngày, nơi, giá từ), phân trang, trạng thái "không có kết quả" và "tìm kiếm tạm không dùng được".
- Văn bản có tiếng Việt và tiếng Anh như các trang khác (`i18n.ts`).

## Hạ tầng

| | Dev (compose) | Prod (GCP) |
|---|---|---|
| ES | 1 node, image chính thức của Elastic (license AGPL), bật security: TLS bằng CA dev (`.dev/tls`), user/password | Elastic Cloud trên GCP, `asia-southeast1`, 2 zone, API key |
| Cấu hình app | `ES_URL`, `ES_CA_FILE`, `ES_USERNAME` / `ES_PASSWORD` | `ES_URL`, `ES_API_KEY` |
| search | 1 replica | HPA 2–6, trải theo zone |

- Kéo image Elasticsearch cho dev là kéo image bên thứ ba mới: **cần người dùng duyệt** trước khi làm.
- Plugin ICU không bắt buộc (`asciifolding` có sẵn đủ cho tiếng Việt), nên dùng image gốc không cần build lại.

## Kiểm thử

- Unit: chuyển snapshot → document (các trường, `searchable`, `min_price`); kiểm tham số `q` / `page`; dựng truy vấn.
- Integration với ES thật (testkit container):
  - không dấu, gõ dở, gõ sai nhẹ ra đúng sự kiện;
  - sự kiện nháp / huỷ / ẩn không ra;
  - snapshot version cũ đến sau không ghi đè;
  - `reindex` chuyển alias mà truy vấn không gián đoạn.
- E2E: admin thêm nghệ sĩ cho sự kiện, người mua tìm tên nghệ sĩ không dấu, bấm vào kết quả tới đúng trang sự kiện; huỷ sự kiện thì sau vài giây không còn trong kết quả.
- Chaos: dừng ES ⇒ `/v1/search` 503, trang sự kiện và mua vé vẫn chạy; bật lại ⇒ index đuổi kịp.

## Quyết định bổ sung (người viết design tự chốt, người dùng có thể sửa)

- **Sự kiện đã diễn xong:** trạng thái `ENDED` chỉ do admin đặt tay, và thời gian trôi qua không sinh snapshot mới. Indexer tính `last_show_ends_at` = `ends_at` muộn nhất trong các suất chưa huỷ của snapshot. Truy vấn lọc thêm `last_show_ends_at > now`, nên sự kiện hết suất tự rời kết quả mà không cần job nào.
- **Nguồn các trường:**
  - `province_code`: cột của chính sự kiện.
  - `cover_url`: cùng URL mà API công khai đang trả (`internal/catalog` + `media.URLs`: biến thể w960, không có thì ảnh gốc, theo `MEDIA_PUBLIC_BASE_URL`). Catalog đã có sẵn mọi thứ cần.
  - `min_price`: giá thấp nhất trong các loại vé `ACTIVE` của suất chưa huỷ. Loại `PAUSED` và `HIDDEN` không tính; loại đã bán hết vẫn tính ("giá từ"). Không có loại nào thì để trống.
- **`tags`:** được đánh index và tìm, trọng số 1 (thấp hơn tên và nghệ sĩ).
- **Dựng lại index không gián đoạn:**
  - Lần deploy đầu bắt buộc chạy `-backfill-event-state` trước khi bật service `search`.
  - `search reindex` tạo index mới và gắn alias `events-building`. Khi alias này tồn tại, indexer đang chạy ghi mỗi snapshot vào **cả** index của `events` lẫn index của `events-building`. External versioning giữ đúng thứ tự cho cả hai lần ghi.
  - Lệnh reindex ghi lại end offset của từng partition lúc bắt đầu, đọc từ đầu topic tới các offset đó, rồi chuyển `events` sang index mới, gỡ `events-building`, xoá index cũ.
- **Gateway:** nginx đã có sẵn `proxy_cache` (đang dùng cho `/wr/v1/status`) và `limit_req` (đang dùng cho `/v1/checkin/enroll`). Chỉ cache phản hồi 200 trong 30 s. Không cache 503, không trả kết quả cũ khi ES chết.
- **Giới hạn nghệ sĩ:** API admin trim và bỏ trùng không báo lỗi. Quá 20 tên hoặc tên dài quá 100 ký tự thì trả 400 `VALIDATION_FAILED`. Thêm CHECK trong DB làm lớp chặn cuối.
- Sự kiện cũ không có nghệ sĩ: để trống, vẫn tìm được theo tên.

## Để người làm tự quyết

- Client ES (thư viện chính thức `go-elasticsearch` hay HTTP thuần).
- Bản ES cụ thể, miễn cùng major với bản Elastic Cloud hỗ trợ lúc làm.
- Giao diện ô nhập nghệ sĩ ở admin.
- Thời gian cache và mức rate limit cụ thể ở gateway.
