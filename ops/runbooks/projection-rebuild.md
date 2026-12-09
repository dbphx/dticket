# Runbook: projection lệch, consumer bị chặn, dựng lại projection

Cảnh báo: `dticket_kafka_consumer_blocked{group} == 1` (P1), `dticket_projection_drift > 0` quá 5 phút (P1), `increase(dticket_projection_drift_check_failures_total[10m]) > 0` (P1), lag của group > 0 quá 30 s (exporter phía broker), log ERROR `kafka partition blocked` (`alert=P1`).

## Projection và nguồn của chúng

| Projection | Group (chặn = không DLQ) | Topic (cleanup) | Ai bị ảnh hưởng khi cũ | Đường vòng tạm |
|---|---|---|---|---|
| `commerce.sale_event`, `commerce.sale_show` (+ cột định nghĩa của `commerce.ticket_type`, dòng tồn kho của loại vé mới) | `commerce.catalog-projection` (chặn) | `dticket.catalog.event-state.v1` (compact, `min.compaction.lag.ms` 1 h) | tên / giá / giờ / trạng thái loại vé cũ trên đường mua; loại vé mới chưa bán được | push đồng bộ của catalog sau mỗi ghi admin; job drift đẩy lại mỗi 60 s |
| `commerce.customer_proj` | `commerce.customer-projection` (chặn) | `dticket.identity.customer-state.v1` (compact) | nhiều fallback gRPC `GetBuyerProfile` hơn; identity chết thì 503 | không còn (đọc thẳng `identity.customer` đã gỡ cùng GO-API-147: identity ở database khác); dựng lại projection (mục 3) |
| `commerce.wr_queue`, `commerce.wr_revocation` | `commerce.wr-projection` (chặn) | `dticket.waitingroom.session-state.v1` (compact), `dticket.waitingroom.revocation.v1` (7 ngày) | guard: cổng vừa bật / vừa tắt, fallback khi Redis chết | guard đọc cfg Redis + dấu `armed` (fail closed); `GUARD_QUEUE_SOURCE=wrpg` đã gỡ (database khác) |
| `waitingroom.event_state` | `waitingroom.event-state` (chặn) | `dticket.catalog.event-state.v1` | bật / tắt cổng trả `503 EVENT_STATE_PENDING` hoặc `409 EVENT_NOT_SELLABLE`; huỷ sự kiện không tự tắt cổng | tắt cổng tay |
| `waitingroom.carried_order` | `waitingroom.orders` (DLQ) | `dticket.commerce.order.v1` (7 ngày) | đếm `maxActive` thiếu người đang checkout | không còn (poll `commerce.outbox` đã gỡ; DLQ replay hoặc dựng lại ở mục 3) |
| `waitingroom.event_availability` | `waitingroom.availability` (DLQ) | `dticket.commerce.availability.v1` (compact) + event-state | nhãn AVAILABLE / LOW / SOLD_OUT | không còn (đọc bảng catalog / commerce đã gỡ) |
| `catalog.availability_proj` | `catalog.availability` (DLQ) | `dticket.commerce.availability.v1` | số vé còn lại trên trang sự kiện | không có cho `svc_catalog` (xem [operations.md](../../docs/system/operations.md#khoảng-trống-đã-biết)) |
| `ticketing.show_schedule` | `ticketing.show-schedule` (chặn) | `dticket.catalog.event-state.v1` | "Vé của tôi" hiện giờ cũ của suất bị dời (và xếp sai tab Sắp tới / Đã qua); thiết bị enroll sau khi dời nhận hạn theo giờ cũ (tối thiểu 24 h) | giờ trong snapshot đơn (tự động) |
| `ticketing.order_snapshot`, `ticketing.order_state` | `ticketing` (DLQ) | `dticket.commerce.order.v1` | vé | [dlq-replay.md](dlq-replay.md) |

Mọi bản áp đều có version guard (`version`, `(epoch, version)`, `as_of`, hoặc `dt-seq` cùng nguồn), nên áp lại một bản cũ hoặc trùng là no-op.

## 1. Consumer bị chặn

Một group chặn thử lại bản ghi lỗi 5 lần (100 ms, 500 ms, 2 s, 5 s), rồi mỗi 10 s mãi mãi, giữ `dticket_kafka_consumer_blocked{group}=1`. Các bản ghi sau của **cùng partition** chờ. Lý do không có DLQ: bỏ qua một bản huỷ = bán suất đã huỷ, bỏ qua một lệnh khoá = khách bị khoá vẫn mua.

1. Log: `kafka partition blocked` (topic, partition, offset, `event_id`, lỗi). Lỗi thường gặp:
   - PG chết / quá tải, `lock_timeout` 5 s khi `ApplyEventState` xếp sau một dòng hold dài → tự hết khi PG ổn.
   - Bug của consumer → deploy bản sửa; partition tự chạy tiếp ở lần thử 10 s kế tiếp (log `kafka partition unblocked`).
   - Payload không giải mã được (`ErrPermanent`) → sửa bên sản xuất; bản ghi đó vẫn chặn.
2. **Bỏ qua một bản ghi** (chỉ khi đã tự áp hiệu ứng của nó bằng tay, hoặc chắc chắn nó vô hại): dừng **mọi** thành viên của group (ví dụ mọi replica commerce cho `commerce.*`: đây là gián đoạn bán vé, làm trong cửa sổ bảo trì), rồi
   ```
   kafka-consumer-groups.sh --bootstrap-server <broker> --group <group> --topic <topic>:<partition> --reset-offsets --shift-by 1 --execute
   ```
   rồi khởi động lại. Ghi lại offset đã bỏ vào nhật ký sự cố.

## 2. Drift giữa catalog và commerce

Job `catalog.projection.drift` (catalog, 60 s, có lease) so `catalog.event.state_version` của mọi sự kiện chưa ENDED (bỏ sự kiện đổi trong 30 s gần nhất) với version commerce đã áp (`SaleControlService/GetAppliedVersions`), đẩy lại snapshot đã commit của sự kiện trễ, và đặt `dticket_projection_drift` = số sự kiện vẫn trễ sau khi đẩy lại. Không đọc được commerce → `dticket_projection_drift_check_failures_total` tăng và log `alert=P1` (drift không biết).

- Drift > 0 kéo dài: commerce không với tới từ catalog (`COMMERCE_GRPC_ADDR`, mTLS `COMMERCE_GRPC_SERVER_NAME`), hoặc `ApplyEventState` lỗi (log commerce), hoặc `commerce.catalog-projection` bị chặn (mục 1).
- Kiểm tay, so catalog với commerce (hai database, hai DSN owner nối thẳng; thoát 1 khi lệch, so cả trạng thái bán): binary commerce với cờ `-check-projection`, đọc **cả** `CATALOG_OWNER_DATABASE_URL` và `COMMERCE_OWNER_DATABASE_URL` (không phải `*_DATABASE_URL` của dịch vụ). Dev: `./backend/bin/commerce -envfile -check-projection` (`.env.example` có hai DSN trên cổng host 5442 / 5441; chi tiết ở [operations.md](../../docs/system/operations.md#database-mỗi-dịch-vụ-go-api-147)). Thoát 0 = khớp, 1 = lệch, 2 = không chạy được.
- **Lệch trạng thái bán** (ngừng bán / huỷ): commerce là nguồn đúng. Lệch xảy ra khi lệnh commerce đã commit mà tx catalog sau đó lỗi (catalog chết giữa hai tx). Job `catalog.projection.drift` tự phát hiện (log `alert=P1` "sale state differs between commerce and catalog") và cho catalog hội tụ theo commerce (ngừng, mở lại, huỷ suất, huỷ sự kiện; audit `reconciledFrom=commerce`). Còn lại trong `dticket_projection_sale_state_drift` chỉ khi catalog **đi trước** commerce (catalog đã huỷ / ngừng mà commerce chưa) hoặc không lấy được `saleLock`: xem log "sale state not converged"; với huỷ, quyết định tay (gọi lại thao tác admin để commerce huỷ thật, hoặc sửa dòng catalog). Lặp lại thao tác admin (lệnh idempotent) cũng làm hai bên khớp.
- Ghi lại snapshot của mọi sự kiện và áp ngay vào projection (idempotent, DSN owner): `go run ./backend/cmd/migrate -backfill-event-state` (compose và `pnpm db:seed` đã chạy nó). Snapshot cũng đi ra topic, nên `waitingroom.event-state` cũng nhận lại.

## 3. Dựng lại một projection

Nguyên tắc: **đừng xoá** `commerce.sale_event` / `sale_show`. Các cột ngừng bán / huỷ do commerce sở hữu (lệnh `SaleStateService`), snapshot chỉ điền khi dòng mới hoặc cột còn NULL. Dòng thiếu thì dùng `-backfill-event-state` (mục 2).

Với các projection khác, khi dữ liệu thiếu hoặc hỏng:

- **`commerce.customer_proj`:** `cmd/identity -backfill-customer-state [-batch N]` ghi một `identity.customer.state` cho mỗi khách (không tăng version): dòng thiếu được thêm, dòng đúng không đổi. Kiểm: `SELECT count(*) FROM commerce.customer_proj` gần bằng `SELECT count(*) FROM identity.customer`, lag group về 0.
- **Đọc lại từ đầu topic compact** (`commerce.wr-projection`, `waitingroom.event-state`, `waitingroom.availability`, `catalog.availability`, `commerce.customer-projection`, `ticketing.show-schedule`): dừng mọi thành viên group, rồi
  ```
  kafka-consumer-groups.sh --bootstrap-server <broker> --group <group> --all-topics --reset-offsets --to-earliest --execute
  ```
  rồi khởi động lại. Topic compact giữ bản mới nhất của mỗi key (catalog event-state chỉ compact sau 1 h, nên đọc lại cả các bản trung gian của 1 h gần nhất, vô hại). Giới hạn: `dticket.waitingroom.revocation.v1` chỉ giữ 7 ngày, nên lượt thu hồi khách cũ hơn của một phiên còn sống không về lại `commerce.wr_revocation`; Redis (`rvc:{cid}`) vẫn là nguồn chính, còn fallback chỉ dùng projection.
- **`waitingroom.carried_order`:** không đọc lại 7 ngày (nhả chỗ sẽ trễ sau backlog). Đặt lại theo thời gian: `--reset-offsets --to-datetime <now − 30 phút, ISO-8601>` (≥ TTL hold 10 phút), giống lần chạy đầu của group (`WR_ORDER_EVENTS_LOOKBACK`).
- **`ticketing`:** dùng DLQ / phát lại, không reset offset ([dlq-replay.md](dlq-replay.md)).

## Kiểm tra sau

- `dticket_kafka_consumer_blocked` = 0 cho mọi group, lag về 0.
- `dticket_projection_drift` = 0; `commerce -check-projection` thoát 0.
- `SELECT queue_id, state, version FROM commerce.wr_queue` khớp phiên sống của `waitingroom.waiting_room_session`.
- `SELECT count(*) FROM waitingroom.event_state` bằng số sự kiện trong `catalog.event`.
