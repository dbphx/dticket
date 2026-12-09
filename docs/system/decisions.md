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

## Tách dịch vụ (30/11/2026 – 01/12/2026)

Plan `docs/superpowers/plans/2026-11-30-services-split.md`, GO-API-77…93. Quyết định tổng: [ADR](adr/2026-11-30-services-split.md). Nguồn các dòng dưới đây là các dòng `Ruling:` trong `.superpowers/sdd/2026-11-30-services-split/progress.md`.

| Quyết định | Lý do | Cái giá nếu sai |
|---|---|---|
| **Commerce sở hữu trạng thái bán** (ngừng bán, mở lại, huỷ là lệnh `SaleStateService` chạy trước tx của catalog); snapshot của catalog chỉ mang dữ liệu mô tả | giữ nguyên "huỷ chờ mọi hold, mọi hold sau thấy trạng thái mới"; thiết kế push + projection để lại cửa sổ | ngừng bán / huỷ phụ thuộc commerce sống |
| Snapshot được điền cột trạng thái bán khi tạo dòng hoặc cột còn NULL, không ghi đè lệnh; `CANCELLED` không quay lại (Task 9) | sự kiện ngừng / huỷ trước khi tách không có nguồn khác | snapshot cũ có thể ngừng bán một sự kiện chưa ai ra lệnh; drift sẽ hiện ra |
| Ngừng bán / huỷ không còn cửa sổ (Task 10): `TestStopSaleRefusedRightAfterCommand`; push đồng bộ + `propagation: "pending"` chỉ cho dữ liệu mô tả | lệnh đi trước tx catalog | – |
| Job `orders.cancel_show` thay consumer `orders.cancel`: quyết định theo `sale_*` lúc chạy, lấy mọi suất của sự kiện huỷ, idempotent quá 7 ngày dedupe | không sót đơn của suất tạo trong lúc huỷ | – |
| Drift thay bằng job catalog 60 s + RPC `GetAppliedVersions`, gauge `dticket_projection_drift`, đẩy lại sự kiện trễ (Task 12) | comparator cũ đọc hai schema, không còn được | thêm một RPC |
| Rollback sau Task 12 = chuỗi Down (dịch vụ rồi 00026) + image trước; Down 00002 trả lại cả lịch sử outbox; không view tương thích (Task 12) | image cũ không chạy được trên schema mới | rollback chậm hơn plan hứa |
| `search_path` của role `dticket`: schema dịch vụ đứng **sau** `public` tới Task 14, rồi 00029 đặt tất cả lên trước (Task 8) | mọi schema có `outbox`/`job`/… cùng tên; bảng sống còn ở `public` | công cụ dev phân giải tên không ghi schema sai chỗ |
| Số migration đổi so với plan: 00025 (inventory), 00026 (catalog / commerce), 00027, 00028, 00029 (waiting room) | các số plan định đã bị dùng | – |
| Relay không dùng `NOTIFY`, poll 200 ms (Task 3) | `NOTIFY` tuần tự hoá commit của mọi tx ghi outbox trên đường mua | thêm tối đa ~0,2 s trễ sự kiện |
| 5 lần thử tổng rồi DLQ / chặn (Task 2) | test của brief | – |
| `TICKETING_MODE` có giá trị `service` (plan ghi `kafka`) | tên cờ theo nghĩa | – |
| `dt-seq-src` đi kèm `dt-seq`, chỉ so seq trong cùng nguồn; `commerce.outbox_seq` đặt trên seq của `public` (Task 5, 12) | ticketing bỏ sự kiện có seq lùi | ticketing bỏ nhầm sự kiện khi đổi nguồn |
| Token cấp trước khi khoá giữ `cv` cũ; lệnh khoá giữ bởi marker Redis + tập locked trong < 1 s; identity không cấp token mới cho khách bị khoá (Task 7) | không ép fallback gRPC cho mọi token | – |
| `venueAddress` của e-mail giữ tên tỉnh/thành qua snapshot; 00027 điền dòng cũ (Task 12) | giữ hành vi trước khi tách | thêm một trường projection |
| `readSnapshot` lỗi không làm hỏng tx thanh toán (WARN + `dticket_order_snapshot_incomplete_total`); job cũ trong `public.job` được giao hoặc migration dừng (Task 12) | cả hai làm mất kết quả của khách nếu sai | – |
| `CatalogQueryService` chưa phục vụ (chưa client nào gọi); `BatchGetCustomers` chưa làm | không xây thứ không ai dùng | làm khi có người gọi |
| Lần chạy đầu của `waitingroom.orders` đọc từ `now − WR_ORDER_EVENTS_LOOKBACK` (30 phút), không đọc lại 7 ngày (Task 13) | đọc lại backlog làm nhả chỗ trễ tới khi admission hết hạn | `order.paid` cũ hơn 30 phút của admission còn sống không được Kafka nhả (admission tự hết ≤ 900 s) |
| Catalog không còn tắt cổng trực tiếp: phòng chờ đọc `catalog.event.state` vào `waitingroom.event_state`, tự kết thúc phiên khi huỷ / kết thúc; bật / tắt khi chưa có trạng thái → `503 EVENT_STATE_PENDING` (Task 14) | allow-list chéo schema phải rỗng | bật / tắt cổng thấy trạng thái sự kiện trễ vài giây |
| Guard không mở cửa vì projection chậm: đọc cfg Redis khi projection không có phiên sống; thêm dấu `armed` để chặn cả khi controller chết lúc bật (Task 14) | projection chậm từng làm guard fail open (hồi quy bảo mật) | ≤ 1 lần đọc Redis mỗi giây mỗi sự kiện |
| Gate hold p95 50 ms: chấp nhận bằng so A/B với base trên cùng máy (Task 9, 10, 12, 14), đo lại trên staging ở Task 17 | laptop dev nhiễu (base cũng vượt 50 ms; tải host 14–265) | hồi quy vài ms trên hold lọt qua tới Task 17 |
| Chaos harness gác bằng cổng của chính sự kiện seed (Task 15); `account.spec` lỗi do khoá dev đọc pepper của compose | `main` không còn gác sự kiện từ GO-API-73 | – |
| Redis dùng chung guard ↔ phòng chờ giữ lại, hợp đồng ở `contracts/wrredis` | thêm hop gRPC vào đường mua | thay khoá phải đổi hai phía cùng lúc |

## Sau tách dịch vụ (02/12/2026 – 06/12/2026)

Nguồn: spec `2026-12-03-scalable-deploy-gcp-design.md`, `2026-12-04-eventlog-clickhouse-design.md`, spec 06 §8.1 / §9.2, commit của từng GO-API.

| Quyết định | Lý do | Cái giá nếu sai |
|---|---|---|
| Số replica commerce đếm bằng heartbeat PG (`commerce.instance_heartbeat`), `API_TASK_COUNT` chỉ là dự phòng (GO-API-112) | HPA đổi số replica; số cố định làm guard chia sai `holdRate` khi Redis chết | sai ≤ 15 s sau khi replica chết / mới lên |
| `search_path` đặt trên role, kiểm lúc mở pool (00030, GO-API-110); sale lock của catalog nối thẳng Postgres | PgBouncer transaction mode không giữ tham số DSN và không giữ advisory lock phiên | pool trỏ sai schema thì dịch vụ không khởi động (chủ ý) |
| Audit ghi thẳng Kafka `dticket.log.audit.v1` (`acks=1`, hàng đợi trong bộ nhớ, mất được), không qua outbox; tắt mặc định ở production tới đợt 3 (GO-API-131) | không thêm ghi PG / độ trễ trên đường mua | mất bản ghi audit khi Kafka chết (đếm ở `dticket_auditlog_dropped_total`) |
| ClickHouse (eventlog) không là nguồn đúng, không dùng đối soát tiền; trang Đối soát (`/v1/admin/sales`) đọc Postgres | ClickHouse giao ít nhất một lần, gộp trùng muộn, có TTL | – |
| Turnstile trước join; fail open chỉ khi breaker mở theo **đa số phiếu probe** của các queue-http, chỉ cho join (và redeem của khách chỉ mang `TURNSTILE_UNVERIFIED`); phiên strict và khách bị gắn cờ không bao giờ fail open (GO-API-132) | một replica hỏng mạng, ad-blocker hay bot gửi sentinel không được mở cửa; Cloudflare sập thật không được chặn cả hàng | Cloudflare sập: bot vào hàng không bị chặn (rate limit vẫn áp, redeem bị thách) |
| Dừng kỹ thuật tự gỡ sau `WR_AUTO_RESUME_HEALTHY_S` (60 s) khoẻ; dừng thủ công không bao giờ tự gỡ (GO-API-136) | tránh hàng kẹt cả đêm sau sự cố PG ngắn; admin dừng là chủ ý | nguyên nhân chập chờn → dừng / chạy lặp lại (mỗi lần cần 60 s khoẻ liên tục) |
| Phát vé qua Kafka (`TICKETING_MODE=service`: `order.paid` → group `ticketing`); rollback `inprocess` đã gỡ cùng GO-API-147 | tách dịch vụ; mỗi dịch vụ một database | vé chậm khi ticketing hoặc Kafka chết, không có đường vòng trong commerce |

## Database per service (09/12/2026)

Spec `docs/superpowers/specs/2026-12-09-db-per-service-design.md`, ticket GO-API-147. Chi tiết vận hành: [operations.md](operations.md#database-mỗi-dịch-vụ-go-api-147).

| Quyết định | Lý do | Cái giá nếu sai |
|---|---|---|
| **Mỗi dịch vụ một database** trên ba instance (A `commerce`; B `waitingroom` + `catalog`; C `identity` + `ticketing` + `notification` + hai database của Kratos), dev compose phản chiếu prod | một domain lỗi, một ngân sách kết nối, một cửa sổ bảo trì cho tất cả; cô lập bằng ACL `CONNECT` thay vì chỉ grant; chuyển database sang instance khác chỉ bằng đổi DSN. Commerce ở **một** database vì chống bán vượt dựa vào giao dịch và CHECK trong một DB | sai ở ranh giới: SQL chéo database không còn chạy được (chủ ý, test tĩnh chặn) |
| **Giữ tên schema bên trong database** (`commerce` trong `commerce`), không chuyển bảng sang `public` | không đổi dòng SQL / trigger nào (`waitingroom.emit_revocation()` …), role `search_path` và `VerifySearchPath` còn đúng, `pg_dump -n` / replication theo schema ứng 1:1, sáu baseline vẫn dựng vào một database test | một database test gộp có thể che SQL chéo database: có `TestNoForeignSchemaSQL`, `TestNoForeignSQLPackageImport`, `StartServiceDBs` và e2e trên topology thật |
| **Squash thành baseline** sinh bằng máy cho mỗi dịch vụ, chuỗi legacy đóng băng ở `migrations/legacy/` | schema mới phải bằng schema cũ có chứng minh (`TestBaselineMatchesLegacy`); sửa về sau là migration tiến, không sửa tay baseline | baseline lệch schema thật: kiểm thêm lúc cutover bằng `-verify-schema` trên database sống |
| **Bỏ mọi rollback xuyên database** (`*_MODE=inprocess`, `*_SOURCE`, `WR_ORDER_EVENTS=outbox`, `DATABASE_URL` thay cho `<SVC>_DATABASE_URL`, `migrations/ops/*.sql`): giá trị cũ là lỗi khởi động nêu tên chỗ thay | các cờ đó đọc / ghi schema của dịch vụ khác, không thể chạy qua database khác; projection đã là mặc định từ lúc tách dịch vụ | mất lối thoát đã dùng khi tách; rollback còn: image trước + cùng DSN (code), container legacy chỉ đọc + `.dev/backups` (dev), PITR từng instance (prod) |
| **`VerifyDatabase` ở mọi pool**, `want` là hằng số của dịch vụ (không suy từ DSN); mỗi pool kiểm `current_database()` | DSN nhầm (Secret, route PgBouncer, sale lock sang instance khác) phải là crash-loop, không là ghi nhầm database | – |
| **Database ngoài** `kratos_customer`, `kratos_staff` có trong registry nhưng không có chuỗi goose, không DSN dịch vụ, không route PgBouncer; chỉ `-create-databases` khi biến owner được đặt | Ory tự migrate; để pha Ory không cần công cụ mới | – |
| **Dev cutover có sao lưu trước, không xoá volume**: `split.sh` sao lưu, sao chép với trigger tắt (`session_replication_role=replica`), kiểm `-verify-copy`, rồi để container `postgres` cũ dừng + chỉ đọc (profile `legacy`) | mất dữ liệu dev là không chấp nhận; `guard.sh` chặn khởi động stack mới trên database rỗng | thêm một container dừng và một volume ẩn danh cần giữ |
| Prod tạo ba instance **mới, rỗng** (chưa có dữ liệu live); đường sao chép logical replication chỉ viết nếu lúc đó prod đã live | điều kiện go-live còn mở | nếu prod đã có dữ liệu: viết runbook sao chép trước (spec §6.2) |
| **Gauge pool theo database** (`dticket_pg_pool_*`, nhãn `db` / `pg_instance` / `pool`; không đặt `instance`: Prometheus gán nhãn đó cho target và đổi nhãn trùng thành `exported_instance`): spec §8 giả định đã có thống kê pgxpool trên `/metrics` (thực tế không có) nên được thêm ở `platform.NewServicePGPool`, đăng ký ngay sau `VerifyDatabase`; đăng ký trùng nhãn thì bản sau thay bản trước; không có hàm huỷ đăng ký: pool đã đóng vẫn trả `Stat()` (không panic) nên series của nó còn trên `/metrics` với số kết nối 0 (chỉ một `snap` panic mới bị bỏ khỏi lần scrape) | cảnh báo kết nối > 80 % và pooler wait của prod cần số liệu này; một chỗ đăng ký thì không dịch vụ nào quên | tên pool và `PG_INSTANCE` là hợp đồng với dashboard; pool mở ngoài `NewServicePGPool` (công cụ `migrate`, test) không xuất |
