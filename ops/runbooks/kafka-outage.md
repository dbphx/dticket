# Runbook: Kafka chết hoặc không nhận ghi

Dấu hiệu: `dticket_outbox_oldest_pending_seconds` tăng ở mọi schema cùng lúc, log `kafka fetch` / `produce` lỗi ở mọi dịch vụ, lag mọi group đứng yên, broker không trả lời `kafka-broker-api-versions.sh`. Ở prod (RF 3, `min.insync.replicas=2`, producer `acks=all`): còn dưới 2 replica đồng bộ của một partition là ghi vào partition đó thất bại, hệ quả như Kafka chết với các key của partition đó.

## Cái gì vẫn chạy

Không dịch vụ nào phụ thuộc Kafka để khởi động hay trả lời: compose không có `depends_on` lên Kafka, `/readyz` chỉ báo Kafka chứ không coi là lỗi chết. Đã kiểm bằng chaos CH-19 (dừng Kafka 60 s giữa lúc mua).

| Chức năng | Khi Kafka chết |
|---|---|
| Tạo đơn, thanh toán, IPN, huỷ, hết hạn, hoàn tiền | **bình thường** (chỉ PG + Redis); sự kiện nằm trong `commerce.outbox` |
| Ngừng bán / mở lại / huỷ (lệnh `SaleStateService`), sức chứa, ghế | **bình thường** (gRPC catalog → commerce) |
| Ghi admin của catalog (tên, giá, giờ, loại vé) | áp vào commerce bằng push đồng bộ; Kafka chỉ là lưới |
| Đăng nhập, JWKS, khoá khách | bình thường; `customer_proj` cũ → thêm fallback gRPC `GetBuyerProfile` (identity phải sống) |
| Phát vé, e-mail vé | **dừng**; chạy tiếp khi Kafka sống lại, không mất |
| Nhả chỗ checkout của phòng chờ sau khi trả tiền | **dừng**; chỗ chỉ được trả khi admission hết hạn (≤ `admissionTtlS`, tối đa 900 s), nên số người được gọi vào giảm |
| Người đang checkout (carried) | `waitingroom.carried_order` cũ |
| Guard: cổng vừa bật / tắt | `commerce.wr_queue` cũ; guard dựa cfg Redis + dấu `wr:{eventId}:armed` (vẫn chặn đúng) |
| Bật / tắt cổng cho sự kiện vừa tạo / vừa publish | `503 EVENT_STATE_PENDING` (phòng chờ chưa thấy sự kiện) |
| Huỷ sự kiện tự tắt cổng | chưa xảy ra tới khi Kafka sống lại (tắt tay nếu cần) |
| Số vé còn lại công khai, nhãn `status.events` | cũ |

## Làm gì

1. **Không** chuyển cờ nào sang chế độ cũ chỉ vì Kafka chết ngắn: mọi thứ tự phục hồi. Cân nhắc rollback khi sự cố dài (giờ) và ảnh hưởng chấp nhận không được:
   - vé / e-mail: `TICKETING_MODE=inprocess` (+ `NOTIFICATION_MODE=inprocess`) cho commerce: vé và mail được xếp ngay trong tx thanh toán, không cần Kafka ([operations.md](../../docs/system/operations.md#rollback-theo-dịch-vụ));
   - nhả chỗ phòng chờ: `WR_ORDER_EVENTS=outbox` cho queue-controller (poll `commerce.outbox`) + `backend/migrations/ops/grant-commerce-outbox-to-wr.sql`.
2. Đợt mở bán lớn đang chạy: hạ `rate` của phiên để bù số chỗ không được nhả, hoặc giảm `admissionTtlS` cho người vào sau.
3. Khôi phục Kafka (compose: `docker compose -p dticket-full start kafka`; dev: `docker compose --profile dev up -d kafka`). Topic thiếu: `kafkatopics ensure` (compose `run --build --rm kafka-init`; từ máy dev cần `KAFKA_*`, xem [dlq-replay.md](dlq-replay.md#phát-lại)).

## Sau khi Kafka sống lại

- Relay mỗi schema tự gửi backlog theo `seq` (lô 500, lặp ngay khi lô đầy); consumer đọc tiếp từ offset đã commit. Không cần làm gì.
- Theo dõi: `dticket_outbox_oldest_pending_seconds` về < 1 s mọi schema, lag mọi group về 0, `dticket_kafka_consumer_blocked` = 0, `dticket_kafka_dlq_total` không tăng.
- Kiểm: mọi đơn PAID trong lúc chết có vé (`ticketing.ticket`), admission của họ có `released_at`.

## Broker mất dữ liệu (volume mất, cluster dựng lại)

Topic và offset đã commit mất; dòng outbox đã publish thì không tự gửi lại.

1. `kafkatopics ensure -env <env>` tạo lại topic.
2. Group không còn offset: mọi group đọc từ đầu topic (rỗng), riêng `waitingroom.orders` đọc `WR_ORDER_EVENTS_LOOKBACK` (30 phút) gần nhất.
3. Gửi lại những gì consumer có thể chưa nhận: với mỗi schema, đánh dấu chưa publish các dòng publish sau mốc `T` (trước lúc mất ít nhất bằng lag lớn nhất lúc đó; dòng đã publish giữ 7 ngày):
   ```sql
   UPDATE <schema>.outbox SET published_at = NULL, topic = NULL WHERE published_at >= '<T>';
   ```
   Relay gửi lại theo `seq`; consumer chống trùng nên dư thì vô hại.
4. Dựng lại các topic trạng thái compact (mất bản mới nhất của mọi key):
   - `dticket.catalog.event-state.v1`: `go run ./backend/cmd/migrate -backfill-event-state` (DSN owner).
   - `dticket.identity.customer-state.v1`: `cmd/identity -backfill-customer-state`.
   - `dticket.waitingroom.session-state.v1`: bước 3 với `schema = waitingroom` từ mốc bắt đầu của phiên sống lâu nhất (hoặc `GUARD_QUEUE_SOURCE=wrpg` tới khi phiên kết thúc).
   - `dticket.commerce.availability.v1`: tự có lại khi tồn kho đổi (publisher 500 ms chỉ gửi suất có thay đổi); suất không đổi giữ số cũ ở projection, không sai lệch.
5. Kiểm như mục trên và [projection-rebuild.md](projection-rebuild.md#kiểm-tra-sau).
