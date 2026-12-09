# Mô hình dữ liệu

Migration nằm trong `backend/migrations/` (goose). Từ GO-API-147 mỗi dịch vụ có **chuỗi riêng** `backend/migrations/<svc>/` chạy trên database `<svc>` của nó: `00001_baseline.sql` (schema đúng bằng chuỗi cũ, sinh bằng máy, không sửa tay) rồi các migration tiến. Chuỗi cũ 00001–00031 (một database `dticket`, schema `public` rồi sáu schema) đã **đóng băng** trong `backend/migrations/legacy/` (mục [Danh sách migration](#danh-sách-migration)). Ghi chú về Down của chuỗi cũ: 00001–00016 chỉ `SELECT 1` (trừ 00010, 00015 và 00016); từ 00017 mọi migration đổi cấu trúc có Down thật (00018 từ chối thay vì xoá dữ liệu; 00027, 00028 và `identity/00002` chỉ ghi dữ liệu, Down là `SELECT 1`). Chuỗi mới: Down của baseline luôn từ chối.

## Database, schema và role (từ GO-API-81; một database mỗi dịch vụ từ GO-API-147)

**Mỗi dịch vụ một database** `<svc>`, thuộc `dticket` (owner của instance), trên một trong ba instance: A `commerce`; B `waitingroom`, `catalog`; C `identity`, `ticketing`, `notification` (và hai database ngoài `kratos_customer`, `kratos_staff` cho pha Ory, không có chuỗi goose). Danh sách chuẩn tám database: spec `docs/superpowers/specs/2026-12-09-db-per-service-design.md` §1, registry `migrations.Databases`. **Schema giữ nguyên tên bên trong**: database `commerce` chứa schema `commerce` (và `public` rỗng, khoá bằng `REVOKE ALL ON SCHEMA public FROM PUBLIC`), nên SQL và trigger vẫn dùng tên có schema (`waitingroom.event_availability`, `commerce.outbox`), `pg_dump -n <svc>` / `FOR TABLES IN SCHEMA <svc>` ứng 1:1 và sáu baseline vẫn dựng được vào **một** database test (tên schema khác nhau). Mỗi dịch vụ một role `svc_<schema>` (`USAGE, CREATE` trên schema của mình, DML trên bảng của mình, không gì khác), **chỉ `CONNECT` được database của mình**; role chỉ tồn tại trên instance của database đó. Database, role và ACL do `migrate -create-databases` tạo (idempotent). Dev seed (`migrations/seed/roles-dev.sql`) đặt `LOGIN PASSWORD` (`SVC_DB_PASSWORD`, mặc định `dticket-svc-dev`) một lần cho mỗi instance; prod cấp mật khẩu riêng. DSN dịch vụ mang `search_path=<schema>` (tham số runtime của pgx) và role cũng mang nó làm mặc định, nên SQL không cần ghi schema; khi mở pool dịch vụ kiểm cả `current_database()` ([operations.md](operations.md#kết-nối-postgres)).

| Schema | Bảng nghiệp vụ | Bảng hạ tầng (mọi schema) |
|---|---|---|
| `identity` | `customer`, `session`, `otp_challenge` (+ extension `citext`) | `outbox` (sequence `outbox_seq` riêng), `inbox`, `job`, `periodic_lease`, `audit_log`, `goose_db_version` |
| `catalog` | `category`, `venue`, `venue_section`, `seat`, `event`, `event_slug_history`, `show`, `ticket_type` (định nghĩa; trước 00026 là `catalog_ticket_type_def`), `media_asset`, `availability_proj` | như trên |
| `commerce` | `ticket_type` (dòng tồn kho, cùng id với định nghĩa), `ticket_type_bucket`, `show_seat`, `show_section`, `hold`, `hold_line`, `customer_show_quota`, `orders` (+ `admission_dup`), `order_item`, `order_status_history`, `payment_*` (+ `payment_attempt.handback_since`, `payment_gateway_health`), `refund*` (+ `refund.gateway_errors`, `handback_since`), `idempotency_key`, `risk_flag`, `risk_checkout_event`, `instance_heartbeat`; projection `sale_event`, `sale_show`, `customer_proj`, `wr_queue`, `wr_revocation` | như trên |
| `waitingroom` | `waiting_room_session` (+ `hard_pause_auto`, `hard_pause_reason`, `hard_pause_at`), `_ticket`, `_admission`, `_revocation`, `_serving_log`, `_open_batch`, `_flag`; projection `carried_order`, `event_availability`, `event_state` | như trên |
| `ticketing` | `ticket`, `order_snapshot`, `order_state`, `ticket_signing_key`, `checkin_gate`, `checkin_device`, `checkin_scan`, `checkin_scan_rejected`, `show_schedule` | như trên |
| `notification` | `email_message` (+ `event_id`, `ticket_codes`) | như trên |
| `public` | trong database mỗi dịch vụ: rỗng và bị khoá. Chỉ database monolith cũ `dticket` (kho lưu chỉ đọc) còn `public.*` lịch sử (`outbox`, `inbox`, `job`, `periodic_lease`, `audit_log`) và `goose_db_version` của chuỗi legacy; nó **không** được chuyển sang database nào | |

- Mọi FK chéo schema (nay là chéo database) đã bỏ (ví dụ `orders.customer_id`, `risk_flag.customer_id`, `ticket.*`, `email_message.order_id`, `show_seat.seat_id → seat`). Id được chép qua sự kiện.
- `TestDatabasesIsolated` (`backend/migrations`, tag `int`; thay `TestServiceRolesIsolated`) dựng đủ tám database trên một instance: mỗi `svc_x` nối được database của mình, nối mọi database khác lỗi SQLSTATE `42501`; ở database dịch vụ `SHOW search_path` = `x` và `svc_x` không `CREATE` được trong `public`; ở database ngoài `svc_x` được `CREATE` trong `public`. Không có SQL, FDW hay dblink chéo database: dữ liệu giữa dịch vụ chỉ đi outbox → Kafka → projection. Phía code, `TestNoForeignSchemaSQL` và `archtest.TestNoForeignSQLPackageImport` chặn tĩnh ([testing.md](testing.md#database-mỗi-dịch-vụ-go-api-147)).
- Role `dticket` (owner, dev / e2e `psql`, công cụ) nối từng database riêng (`tools/dev/servicedb.mjs`, [operations.md](operations.md#reset-db-dev)); một truy vấn chỉ chạm một database và công cụ đặt `search_path` về schema đó. Bảng trùng tên (`outbox`, `inbox`, `job`, `periodic_lease`, `audit_log`) có ở mọi schema.
- Không còn grant tạm chéo schema (`backend/migrations/ops/` đã xoá): mọi rollback xuyên database đã gỡ ([operations.md](operations.md#cờ-khởi-động-và-rollback)).

## Danh sách migration

**Chuỗi hiện hành** (`backend/migrations/<svc>/`, bảng `<svc>.goose_db_version`, áp bởi `migrations.UpService` trên DSN owner của dịch vụ; `-service=all` áp cả sáu):

| Dịch vụ | File |
|---|---|
| `identity`, `catalog`, `waitingroom`, `ticketing`, `notification` | `00001_baseline.sql` |
| `commerce` | `00001_baseline.sql`; `00002_replica_identity.sql` (khoá chính cho `hold_line`, `refund_item` thay cho UNIQUE cùng cột, để mọi bảng có khoá cho sao chép logic); `00003_payment_methods.sql` (dòng tham chiếu VNPAY / MOMO trong `payment_method_config`: baseline chỉ có schema; `ON CONFLICT DO NOTHING`) |

- **Baseline sinh bằng máy**, không sửa tay: `go test -tags int ./migrations/legacy -run TestGenerateBaselines -update` dựng database legacy từ mọi chuỗi cũ, `pg_dump --schema-only --no-owner -n <svc>` trong container test, chuẩn hoá (bỏ `SET` / comment, thêm `CREATE ROLE svc_<svc> NOLOGIN` nếu thiếu, `ALTER ROLE … SET search_path`, grant, `REVOKE ALL ON SCHEMA public FROM PUBLIC`; `backend/migrations/schemadump`). Cờ `-update` là của `TestGenerateBaselines` (không có nó, test đòi file đã commit bằng đúng bản sinh ra: baseline cũ hoặc sửa tay thì đỏ). `Down` của baseline luôn `RAISE EXCEPTION 'the baseline is not reversible: drop the database'`.
- **Sửa schema về sau** là migration tiến `migrations/<svc>/00002_*` trở đi, không bao giờ sửa baseline: nhờ đó `TestBaselineMatchesLegacy` (chỉ áp version 1) luôn là phép chứng minh tương đương thuần tuý. `TestBaselineMatchesLegacy` so, cho từng dịch vụ, `pg_dump` đã chuẩn hoá của database dựng từ chuỗi legacy với database dựng từ baseline, cộng `pg_extension`, `pg_db_role_setting` của `svc_<svc>` và `pg_default_acl`; `TestNoCrossSchemaDependency` kiểm không đối tượng nào của một schema phụ thuộc schema khác.
- **Chuỗi legacy** nằm đóng băng ở `backend/migrations/legacy/` (`public/` cho 00001–00031, `<svc>/` cho chuỗi theo schema; package `legacy`; `TestLegacyChainFrozen` ghim danh sách file, không thêm file mới). Chỉ còn dùng cho test tương đương, test chuyển dữ liệu của chính chúng, chế độ monolith deprecated của `cmd/migrate` và cutover dev. Phiên bản cuối mà baseline đại diện: public 31, identity 3, catalog 3, commerce 13, waitingroom 6, ticketing 8, notification 3. Ticket theo dõi xoá chúng sau cutover prod ([operations.md](operations.md#khoảng-trống-đã-biết)).
- **Dev cutover và kiểm sao chép:** `tools/dev/db-split/` (`split.sh`, `backup.sh`, `guard.sh`, README) dùng `migrate -schema-scratch`, `-verify-schema` (so schema live với baseline) và `-verify-copy` (`migrations/verifycopy.go`: số dòng, checksum, sequence, bất biến miền như phiên phòng chờ theo `state` kể cả ENDED, đơn theo `status`, outbox chưa gửi; xem [operations.md](operations.md#rollback-schema)).

### Chuỗi legacy (đóng băng, `backend/migrations/legacy/`)

Một database `dticket`: các file dưới đây là lịch sử, đã nằm trong baseline; không chạy trên database mới.

| File | Nội dung |
|---|---|
| `00001_waiting_room.sql` | `waiting_room_session` (unique `wrs_one_live`), `_ticket`, `_admission`, `_revocation`, `_serving_log`, `_open_batch`, `_flag`, `outbox`, `waiting_room_outbox_cursor`, `audit_log` |
| `00002_admin.sql` | index cho admin (`audit_log_target`, `outbox_type_created`, `wrf_one_per_rule`), `hard_pause_cleared_at` |
| `00003_identity.sql` | `customer` (CHECK `customer_has_identifier`, có `phone_verified_at`), `session`, `otp_challenge` |
| `00004_catalog.sql` | `category`, `venue`, `event` (enum `event_status`), `show` (`show_status`), `ticket_type` (`inventory_mode` GA/SEATED, **CHECK `ticket_type_no_oversell`**) |
| `00005_checkout.sql` | toàn bộ phần checkout, xem dưới |
| `00006_seatmap.sql` | `venue.seatmap_view_box/version`, `venue_section.code/geometry/color`, `seat.x/y`, `show.seatmap_view_box`, bảng chụp `show_section`; unique ghế chỉ tính ghế chưa xoá (`seat_live_number_uq`, `seat_live_pos_uq`) |
| `00007_media_slug.sql` | `media_asset`, `event.cover_media_id`, `event_slug_history` (PK `old_slug`) |
| `00008_risk.sql` | `risk_flag` (index `risk_flag_score`), `risk_checkout_event` (index theo IP, theo thiết bị), `pa_payer_fingerprint` |
| `00009_payment_awaiting_result.sql` | index `pa_awaiting_result`, cho các lượt thanh toán còn chờ kết quả từ cổng (gồm cả EXPIRED) |
| `00010_payment_pending_code.sql` | `payment_attempt.pending_code`: mã cổng trả về lần "đang xử lý" gần nhất, dùng cho R2 |
| `00011_wr_session_event.sql`, `00012_zones.sql` | phiên phòng chờ theo sự kiện (`eventId`); khu `zone` trên sơ đồ. Công tắc phòng chờ (2026-11-29) không thêm migration: bật = session `closes_at NULL`, `state <> 'ENDED'` (unique `wrs_one_live`); tắt = `ENDED`; `audit_log` ghi `WR_GATE_OFF` (details.reason `ADMIN_OFF` hoặc `EVENT_CANCELLED`, `details.unknown` là boolean riêng; không phải enum) |
| `00013_stop_sale_email.sql` | `event.sale_stopped_at`; bảng `ticket`, `email_message` (xem dưới) |
| `00014_email_one_per_order.sql` | thay index `email_message_order_idx` bằng unique `email_message_order_uq (order_id)`: mỗi đơn một mail |
| `00015_password_login.sql` | `customer.username` (citext UNIQUE, CHECK `customer_username_format` `^[a-z][a-z0-9._]{2,29}$`), `password_hash` (CHECK `customer_password_hash_format` `LIKE '$argon2id$%'`), `password_set_at`, `profile_completed_at`; `session_auth_method_check` thêm `'password'`. Down xoá session `password`, trả CHECK cũ và bỏ cột |
| `00016_contact_email.sql` | `customer.contact_email` (citext, không unique, CHECK độ dài ≤ 254). Backfill: `email` chưa xác minh của hàng còn `phone` hoặc `google_sub` chuyển sang `contact_email`, `email = NULL`; hàng chỉ có email đó giữ nguyên (CHECK `customer_has_identifier`). Down chỉ bỏ cột, không trả email về `email` |

| `00017_outbox_relay.sql` | outbox v2: `seq` (sequence), `key`, `traceparent`, `published_at`, `topic`, `parked_at`, `parked_reason`; index `outbox_unpublished`, `outbox_parked`, `outbox_published` (CONCURRENTLY); bảng `inbox (consumer, event_id)` |
| `00018_schemas_roles.sql` | sáu schema, sáu role, default privileges; chưa chuyển bảng. Down từ chối khi bất kỳ bảng nào trong 6 schema còn dữ liệu |
| `00019_ticketing_schema.sql` | `ticket` → `ticketing`; `ticketing.order_snapshot`, `order_state`; bỏ FK chéo |
| `00020_notification_schema.sql` | `email_message` → `notification`, thêm `event_id`, `ticket_codes` (backfill theo lô, `lock_timeout`); bỏ FK tới `orders` |
| `00021_customer_state.sql` | `customer.state_version`; `commerce.customer_proj` |
| `00022_identity_schema.sql` | `customer`, `session`, `otp_challenge`, `citext` → `identity`; bỏ `orders_customer_id_fkey`, `risk_flag_customer_id_fkey` |
| `00023_event_state.sql` | `event.state_version`; `commerce.sale_event`, `commerce.sale_show` |
| `00024_sale_state_source.sql` | bỏ cursor `orders.cancel`, xếp lại các job `orders.cancel_show` đã xong (no-op của GO-API-86), index `orders_event_status` (CONCURRENTLY, không `lock_timeout`) |
| `00025_inventory_split.sql` | `catalog_ticket_type_def` (backfill từ `ticket_type`), `catalog.availability_proj`, bỏ FK `show_seat.seat_id → seat`, thêm `sale_show.venue_id` |
| `00026_catalog_commerce_schemas.sql` | bảng catalog → `catalog` (định nghĩa thành `catalog.ticket_type`), bảng commerce → `commerce`, kiểu enum đi theo, bỏ FK giữa hai schema; giao job cũ trong `public.job`: `tickets.issue` → `ticketing.job` (kèm snapshot + `order_state` dựng từ đơn), `email.send` → `notification.job`; job của queue không còn ai chạy → migration dừng, báo tên queue |
| `00027_sale_show_venue_address.sql` | điền `commerce.sale_show.venue_address` = tên tỉnh/thành của venue cho các dòng cũ |
| `00028_ticketing_legacy_adopt.sql` | giao nốt `tickets.issue` cũ thiếu snapshot / bị 00026 bỏ sót; job không có đơn → để chờ, `last_error` ghi `alert=P1` |
| `00029_waitingroom_schema.sql` | `waiting_room_*` → `waitingroom`; bỏ `waiting_room_outbox_cursor`; `search_path` của role `dticket` đặt các schema dịch vụ trước `public`. Down đưa bảng về `public` và trả lại grant chuyển tiếp của GO-API-90 |
| `00030_role_search_path.sql` | GO-API-110: `ALTER ROLE svc_<schema> SET search_path = <schema>` (role vắng thì bỏ qua). Sau PgBouncer transaction mode tham số DSN không giữ được, nên schema lấy từ role; `platform.NewPGPool` kiểm `SHOW search_path` lúc khởi động. Down `RESET search_path` |

**Chuỗi legacy theo schema** (`backend/migrations/legacy/<schema>/`, bảng `<schema>.goose_db_version`, chạy sau chuỗi `public` theo thứ tự identity, catalog, commerce, waitingroom, ticketing, notification):

| Schema | File |
|---|---|
| mọi schema | `00001_init.sql`: `outbox`, `inbox`, `job`, `periodic_lease`, `audit_log` của schema (DDL viết rõ, không `LIKE … INCLUDING ALL`, để mỗi schema có `outbox_seq` riêng) |
| `identity` | `00002_customer_state_backfill.sql`: chép lịch sử khoá khách từ `public.audit_log`; một `identity.customer.state` cho mỗi khách (lô 1000, không tăng version) |
| `catalog` | `00002_moved_rows.sql`: job `media.*`, lease, audit, dòng outbox chưa gửi của catalog từ `public` |
| `commerce` | `00002_moved_rows.sql`: job, lease, audit, outbox (giữ `parked_*`) của commerce; `commerce.outbox_seq` đặt trên `max(public.outbox.seq) + 1 000 000` (ticketing so `dt-seq` chỉ tiến). `00003_wr_projection.sql`: `wr_queue`, `wr_revocation`, điền từ bảng phòng chờ lúc deploy. `00004_wr_revocation_expiry.sql` (GO-API-106): `wr_revocation.expires_at` + index. `00005_instance_heartbeat.sql` (GO-API-112): `instance_heartbeat(instance_id, seen_at)`, đếm replica commerce thay `API_TASK_COUNT`. `00006_order_one_live_per_admission.sql` + `00007_…_index.sql` (GO-API-124, W5): `orders.admission_dup` (đánh dấu trùng cũ, không xoá), unique `orders_one_live_per_admission` dựng CONCURRENTLY (00007 không transaction). `00008_payment_unconfirmed.sql` (GO-API-127): incident `PAYMENT_UNCONFIRMED`, unique `payment_incident_unconfirmed_once`. `00009_refund_gateway_errors.sql`: `refund.gateway_errors`. `00010_payment_gateway_alerts.sql`: `handback_since` (attempt, refund), incident `GATEWAY_API_DOWN` / `GATEWAY_NO_WORKER`, unique `payment_incident_gateway_open`. `00011_payment_gateway_health.sql` (không transaction): bảng `payment_gateway_health` (provider, phút, 8 shard), unique `payment_incident_refund_stalled_open`, index `handback_since` (trên `payment_attempt` dựng CONCURRENTLY); chạy migration trước khi rollout commerce. `00012_sales_report_indexes.sql` (GO-API-129, không transaction): `orders_buyer_email`, `orders_buyer_phone` CONCURRENTLY |
| `waitingroom` | `00002_projections.sql`: `carried_order` (chép đơn đang chờ thanh toán từ bảng commerce), `event_availability`; thu hồi quyền đọc commerce của `svc_waitingroom`. `00003_events.sql`: `event_state` (điền từ `catalog.event`), trigger ghi `session.state` / `*.revoked` vào `waitingroom.outbox`, một `session.state` cho mỗi phiên sống, chuyển audit phòng chờ còn lại từ `public.audit_log`. `00004_revocation_expiry.sql` (GO-API-106): `admission.revoked` mang `expiresAt`. `00005_hard_pause_auto.sql` (GO-API-136): `hard_pause_auto`, `hard_pause_reason` (PG_UNWRITABLE, WRITER_LAG, MANUAL), `hard_pause_at`; `lock_timeout` 5 s, backfill phiên đang dừng theo audit pause mới nhất (hoà = thủ công) |
| `ticketing` | `00002_issue_jobs.sql`: job `tickets.issue` đang chờ (giữ lease). `00003_order_state_src.sql`: `order_state.version_src` (nguồn của `dt-seq`). `00004_ticket_model.sql`: mô hình vé (bên dưới). `00005_checkin.sql`: `checkin_gate`, `checkin_device`. `00006_checkin_scan.sql`: `checkin_scan`, `checkin_scan_rejected`, `ticket.change_xid` + trigger. `00007_show_schedule.sql`: `show_schedule` (giờ bắt đầu hiện tại của suất, từ `catalog.event.state`) |
| `notification` | `00002_send_jobs.sql`: job `email.send` đang chờ (giữ lease, không gửi đôi) |

Đổi kho S3 sang SeaweedFS không thêm migration. Lưu ý (lịch sử): ràng buộc CHECK `MEDIA_ABANDONED` đã được sửa trực tiếp trong `00007` của chuỗi legacy; baseline hiện hành đã mang bản đúng.

## ClickHouse (eventlog, GO-API-131)

Không phải nguồn đúng: bản sao chỉ-thêm các record Kafka cho trang "Truy vết" (`/v1/admin/trace`); không dùng đối soát tiền. Database `EVENTLOG_CLICKHOUSE_DATABASE` (mặc định `eventlog`); schema do chính dịch vụ tạo lúc khởi động từ `backend/internal/eventlog/schema/*.sql` (bảng `schema_version`, không qua goose):

- `events`: một dòng mỗi record (ts, source, service, type, topic/partition/offset, các id: order, customer, attempt, admission, ticket, seat…, payload ZSTD), `ReplacingMergeTree`, `PARTITION BY toYYYYMM(ts)`, bloom filter theo id (v2 thêm `ticket_id`, `attempt_id`). Giao ít nhất một lần: record lặp cùng khoá sắp xếp, đọc bằng `FINAL` hoặc `uniqExact(topic, partition, offset)`.
- `rejected`: record không giải mã được kèm lý do.
- TTL đặt lúc khởi động (`store.go`): `EVENTLOG_TTL_SHORT_DAYS` (90, nguồn `http` và `limit`), `EVENTLOG_TTL_LONG_DAYS` (400, còn lại).

## Projection (bản sao trạng thái của dịch vụ khác)

| Bảng | Nguồn (topic, group) | Khoá áp | Ghi chú |
|---|---|---|---|
| `commerce.sale_event`, `sale_show` | `catalog.event-state` (`commerce.catalog-projection`) + lệnh `SaleStateService` + push `ApplyEventState` | `version` | là hai dòng đầu của thứ tự khoá; cột trạng thái bán chỉ lệnh ghi; version 0 / NULL = dòng giữ chỗ, không bán |
| `commerce.customer_proj` | `identity.customer-state` (`commerce.customer-projection`) + fallback gRPC | `version` | |
| `commerce.wr_queue`, `wr_revocation` | `waitingroom.session-state`, `.revocation` (`commerce.wr-projection`) | `(epoch, version)`; revocation như inbox | `wr_revocation` dọn sau 8 ngày khi phiên không còn sống |
| `catalog.availability_proj` | `commerce.availability` (`catalog.availability`) | `as_of` | |
| `waitingroom.carried_order` | `commerce.order` (`waitingroom.orders`) | trạng thái cuối là bia mộ | dọn sau 8 ngày |
| `waitingroom.event_availability` | `commerce.availability` + `catalog.event-state` (`waitingroom.availability`) | `as_of` / `version` | |
| `waitingroom.event_state` | `catalog.event-state` (`waitingroom.event-state`) | `version` | trạng thái, giờ mở bán sớm nhất của các suất chưa huỷ |
| `ticketing.order_snapshot`, `order_state` | `commerce.order` (`ticketing`) | `dt-seq` cùng `dt-seq-src` (`version_seq`, `version_src`) | `order_state` cuối giữ làm bia mộ |
| `ticketing.show_schedule` | `catalog.event-state` (`ticketing.show-schedule`) | `version` (= `state_version` của sự kiện) | giờ bắt đầu hiện tại của suất (suất bị dời); chưa có dòng → `showStartsAt` của snapshot đơn |

## `00005_checkout.sql` theo nhóm

**Tồn kho**
- `hold`: unique partial `hold_one_active_per_customer_show (show_id, customer_id) WHERE status='ACTIVE'`; `order_id UNIQUE`; CHECK `(status='ACTIVE') = (ended_at IS NULL)`; index `hold_expiry_idx`.
- `hold_line`: `qty > 0`, `bucket_no`.
- `customer_show_quota`: CHECK `held_qty ≥ 0`, `sold_qty ≥ 0`.
- `ticket_type_bucket`: PK `(ticket_type_id, bucket_no)`; **CHECK `ticket_type_bucket_no_oversell` (`held + sold ≤ capacity`)**.
- `venue_section`, `seat`, `show_seat`: enum `show_seat_status` gồm available, held, sold, blocked. Các CHECK: held ⇔ có `hold_id`, sold ⇔ có `order_id`, blocked ⇔ có `block_reason`, ghế đang bán phải có `ticket_type_id`. Có index `show_seat_avail_idx`.

**Đơn**
- `orders`: enum `order_status`. CHECK tổng tiền (`total = subtotal − discount + service_fee + payment_fee`), `refunded_amount` không vượt `total`. `hold_id UNIQUE`. Có `paid_attempt_id` (FK) và `admission_jti`. Index `orders_buyer_email` (`lower(buyer_email)`) và `orders_buyer_phone` (commerce/00012, dựng CONCURRENTLY) phục vụ ô tìm của báo cáo đối soát (`/v1/admin/sales`).
- `order_item`: trạng thái ACTIVE, REFUND_PENDING, REFUNDED. Unique `order_item_seat_uq`.
- `order_status_history`: chỉ thêm, không sửa.

**Thanh toán**
- `payment_method_config`: phí bps/cố định, giới hạn min/max. Migration chèn sẵn VNPAY và MOMO; MOCK chỉ có trong seed dev.
- `payment_attempt`: enum `attempt_status`. **Unique `pa_provider_ref_uq (provider, provider_ref)`**, unique partial `pa_provider_txn_uq`. `result_source` thuộc IPN, QUERY, RECONCILIATION, RETURN_QUERY. Các cột khác: `payer_fingerprint` (đã che), `last_queried_at`, `pending_code`.
- `payment_callback_log`: chỉ thêm; `outcome` có index phần cho REJECTED_SIGNATURE.
- `payment_incident`: các loại như LATE_PAYMENT_NO_INVENTORY, DUPLICATE_PAYMENT, AMOUNT_MISMATCH, SIGNATURE_FAILURE_BURST, RECON_DIFF, REFUND_STALLED, …

**Hoàn tiền**
- `refund`, `refund_item`, `refund_batch`. Có enum `refund_kind`, `refund_status`, `refund_method`.
- **`refund_auto_uq`:** unique `(payment_attempt_id, kind)` cho các kind LATE_PAYMENT, DUPLICATE_PAYMENT, SALE_CANCELLED, AMOUNT_MISMATCH, với điều kiện `status <> 'REJECTED'`.

**Ngừng bán, vé và mail (00013, 00014)**
- `event.sale_stopped_at timestamptz NULL`: khác NULL khi admin ngừng bán (event `SOLD_OUT` do ngừng, không phải do hết chỗ). Resume xoá cột này.
- `ticket`: `order_item_id UNIQUE` (một vé cho mỗi dòng `order_item`, mà mỗi dòng là một ghế hoặc một vé GA), `code UNIQUE` (10 ký tự Crockford base32), index theo `order_id`.
- `email_message`: `order_id` (UNIQUE), `to_addr`, `subject`, nội dung HTML và text, `status` CHECK `QUEUED|SENT|LOGGED|FAILED`, `attempts`, `last_error`, `sent_at`. `orders.buyer_email` có từ 00005.

**Vé QR và soát vé (ticketing 00004–00007)**
- `ticket` (thêm cột): `status` VALID|CHECKED_IN|VOID, `version`, `change_seq` (từ sequence `ticket_change_seq`, đổi theo mỗi đổi trạng thái hoặc ký bù), `void_reason` (CHECK `REFUND|SHOW_CANCELLED|ADMIN`), `qr_payload` (`DT1:…`), `signing_kid`, `issued_at`, `checked_in_at`, `first_scan_id`, hiển thị (chủ `owner_customer_id`, `ticket_type_id/no/name`, `seat_id/label`, `zone_code`), `change_xid xid8` (trigger `ticket_change_xid` đặt `pg_current_xact_id()` khi INSERT và khi `change_seq` đổi; con trỏ của `sync`). `UNIQUE (order_item_id) WHERE status IN ('VALID','CHECKED_IN')` (thay unique cũ: cho phép vé VOID cạnh vé mới). Index `(show_id, change_seq)`, `(show_id, change_xid)`, `(owner_customer_id, show_id)`, partial `qr_payload IS NULL`. ADD COLUMN có `nextval` nên 00004 viết lại bảng dưới ACCESS EXCLUSIVE (`lock_timeout` 2 s, `cmd/migrate` thử lại) và chạy `UPDATE issued_at` trên cả bảng: ổn ở quy mô hiện tại, bảng lớn cần cửa sổ deploy ([operations.md](operations.md#cửa-sổ-deploy-ticketing-00004)).
- `ticket_signing_key(kid smallint PK, public_key bytea, status ACTIVE|RETIRED|REVOKED, activated_at, retired_at, revoked_at)`.
- `checkin_gate(id, show_id, name unique/show không phân biệt hoa thường, allowed_ticket_type_ids uuid[], allowed_zone_codes text[], updated_at)`. Luật: rỗng = mọi thứ.
- `checkin_device(id, show_id, gate_id FK ON DELETE SET NULL, label, status PENDING|ACTIVE|REVOKED|EXPIRED, enroll_code_hash (unique khi PENDING), enroll_expires_at, token_hash unique, public_key jwk, expires_at, last_seen_at, battery_level, pending_scans, app_version, last_sync_seq, created_by)`. CHECK: PENDING/ACTIVE phải có cổng; ACTIVE phải có token, khoá, hạn. `enroll_code_hash` giữ lại sau khi enroll.
- `checkin_scan(id UUIDv7 PK, show_id, ticket_id, device_id, gate_id, method QR|MANUAL_CODE, direction IN, device_result, server_result, conflict, scanned_at, received_at, raw_hash 32 B, ticket_version, clock_offset_ms, was_offline, operator_label)`: **không FK** (lịch sử). Index `(show_id, scanned_at)`, `(ticket_id, scanned_at)`, `(show_id, gate_id, scanned_at)`. `checkin_scan_rejected(id, device_id, body jsonb, reason, received_at)`.
- `show_schedule(show_id PK, event_id, starts_at, version > 0, updated_at)`: group `ticketing.show-schedule` (chặn) upsert từ `catalog.event.state` khi `version` mới hơn (snapshot cũ / phát lại không đè giờ mới). "Vé của tôi" (giờ hiển thị, tab Sắp tới / Đã qua) và hạn thiết bị soát vé đọc giờ ở đây, không có dòng thì lấy `showStartsAt` của snapshot (snapshot đóng băng lúc `order.paid`).
- Snapshot: `order_snapshot` của đơn đã có vé **không bị xoá** nữa; sau 30 ngày chỉ bỏ `buyerEmail` / `buyerName` (job `tickets.retention`), phần hiển thị ở lại cho "Vé của tôi" và `attendees.csv`. Snapshot đơn chưa có vé và đã kết thúc vẫn xoá. Hệ quả: bảng snapshot tăng theo số vé.

**Hạ tầng**
- `idempotency_key`: gồm scope, key, route, hash, trạng thái, `lease`, `locked_until`, `expires_at`.
- `job`: theo 07 §4.4, `dedupe_key UNIQUE`, index `job_due`.
- `periodic_lease`: `name PK`, `holder`, `until`.

## Enum trạng thái

| Enum | Giá trị |
|---|---|
| `event_status` | DRAFT, PUBLISHED, ON_SALE, SOLD_OUT, ENDED, CANCELLED |
| `show_status` | SCHEDULED, CANCELLED, ENDED |
| `hold_status` | ACTIVE, CONVERTED, RELEASED, EXPIRED |
| `show_seat_status` | available, held, sold, blocked |
| `ticket.status` | VALID, CHECKED_IN, VOID (lý do REFUND, SHOW_CANCELLED, ADMIN) |
| `order_status` | PENDING_PAYMENT, PAID, FULFILLED (chưa dùng: module tickets giữ đơn ở PAID), EXPIRED, CANCELLED, PARTIALLY_REFUNDED, REFUNDED |
| `attempt_status` | CREATED, PENDING, SUCCEEDED, FAILED, EXPIRED, AMOUNT_MISMATCH |
| `payment_provider` | VNPAY, MOMO, ZALOPAY, FREE, OFFLINE, MOCK |
| `refund_kind` | CUSTOMER, EVENT_CANCELLED, LATE_PAYMENT, DUPLICATE_PAYMENT, AMOUNT_MISMATCH, SALE_CANCELLED |
| `refund_status` | REQUESTED, APPROVED, PROCESSING, SUCCEEDED, FAILED, MANUAL_REQUIRED, REJECTED |
| `media_asset.status` | PENDING, READY, FAILED (lỗi: MEDIA_INVALID, MEDIA_TOO_LARGE, MEDIA_TYPE, MEDIA_ABANDONED) |
| `email_message.status` | QUEUED, SENT, LOGGED (không có SMTP, chỉ ghi log), FAILED |
| `risk_flag.status` | OPEN, DISMISSED, ACTIONED |

## Ba lớp chống bán vượt

Theo spec 07 §1:

1. **Schema:** `ticket_type_no_oversell`, `ticket_type_bucket_no_oversell`, các CHECK của `show_seat`, `hold_one_active_per_customer_show`, CHECK trên quota.
2. **Câu lệnh có điều kiện:** `UPDATE … WHERE held+sold+$q <= capacity`, CTE ghế `SKIP LOCKED`.
3. **Đối soát:** `inventory/invariants.sql` chạy mỗi giờ, cộng thêm M1–M3, R1, R2.

Nếu lớp 2 có bug thì câu lệnh gặp lỗi `23514`, được ánh xạ thành `409 SOLD_OUT` và tăng counter `inventory.CheckViolations`. Bình thường counter này luôn bằng 0.

## Redis của phòng chờ (2026-11-29)

`wr:{qid}:active` (ZSET) chứa `jti` của admission và `carry:{orderId}` của người đã có đơn (score = hạn). `wr:{qid}:carried` (ZSET, key mới ở `core.Keys.Carried`) là bản sao riêng của các `carry:` để đếm bằng ZCOUNT mà không quét `active`; luôn ghi cùng lúc với `active` bởi `sync_carried.lua`, dọn bởi `prune_active.lua`, xoá bởi `clear_carried.lua`. Mất Redis thì dựng lại ở nhịp kế tiếp hoặc job recovery từ `waitingroom.carried_order` (từ GO-API-90; rollback `WR_ORDER_EVENTS=outbox`, từng đọc thẳng đơn `PENDING_PAYMENT` + hold ACTIVE của commerce, đã gỡ cùng GO-API-147: commerce ở database khác).

Khoá thêm từ GO-API-91: `wr:{eventId}:armed` = `<epoch>:<sessionId>` (queue-http ghi khi bật cổng, xoá khi tắt / khi controller kết thúc phiên). Hợp đồng khoá dùng chung với guard: `internal/contracts/wrredis`.
