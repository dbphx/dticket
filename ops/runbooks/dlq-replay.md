# Runbook: bản ghi vào DLQ và phát lại

Cảnh báo: `increase(dticket_kafka_dlq_total{group=…}[5m]) > 0` (P2; với `ticketing` và `notification` nên nâng lên P1: khách đã trả tiền mà thiếu vé hoặc e-mail), kèm log ERROR `kafka record moved to DLQ` (`alert=P1`, mọi group).

## Group nào có DLQ

| Group | Topic đọc | Hậu quả khi bản ghi vào DLQ | DLQ |
|---|---|---|---|
| `ticketing` | `dticket.commerce.order.v1` | đơn PAID không có vé / `order_state` không cập nhật | `dticket.dlq.ticketing.v1` |
| `notification` | `dticket.ticketing.ticket.v1` | không có e-mail vé | `dticket.dlq.notification.v1` |
| `waitingroom.orders` | `dticket.commerce.order.v1` | chỗ checkout không được nhả (tự hết khi admission hết hạn, ≤ 900 s); carried thiếu | `dticket.dlq.waitingroom.orders.v1` |
| `waitingroom.availability` | `dticket.commerce.availability.v1`, `dticket.catalog.event-state.v1` | nhãn còn vé của `status.events` cũ | `dticket.dlq.waitingroom.availability.v1` |
| `catalog.availability` | `dticket.commerce.availability.v1` | số vé còn lại trên trang sự kiện cũ | `dticket.dlq.catalog.availability.v1` |

Các group **chặn** (`commerce.catalog-projection`, `commerce.customer-projection`, `commerce.wr-projection`, `waitingroom.event-state`, `ticketing.show-schedule`) không có DLQ: xem [projection-rebuild.md](projection-rebuild.md).

Một bản ghi vào DLQ sau 5 lần thử trên cùng partition (chờ 100 ms, 500 ms, 2 s, 5 s, ±20 %), hoặc ngay khi lỗi là `kafkax.ErrPermanent` (payload không giải mã được, schema lạ). Bản ghi DLQ giữ key, value, header gốc, thêm `dt-dlq-topic`, `dt-dlq-partition`, `dt-dlq-offset`, `dt-dlq-error` (chuỗi kiểu lỗi + thông điệp đã lọc, không có PII). DLQ giữ 30 ngày.

## Chẩn đoán

1. Đọc log consumer quanh thời điểm đó: `kafka handler failed, retrying` rồi `kafka record moved to DLQ` (topic, partition, offset, `event_id`, lỗi).
2. Xem DLQ (compose): `docker compose -p dticket-full exec kafka /opt/kafka/bin/kafka-console-consumer.sh --bootstrap-server localhost:9092 --topic dticket.dlq.<group>.v1 --from-beginning --property print.headers=true --property print.key=true --timeout-ms 5000`.
3. Phân loại:
   - **Lỗi tạm** (PG chết, timeout, dịch vụ phụ thuộc chết) → sửa xong là phát lại được.
   - **Bug của consumer** → deploy bản sửa trước, rồi phát lại.
   - **Payload hỏng / schema lạ** (`ErrPermanent`) → phát lại sẽ vào DLQ lần nữa; sửa bên sản xuất, hoặc xử lý tay (ví dụ `tickets.issue` cho đơn đó).

## Phát lại

```
go run ./backend/cmd/kafkatopics dlq-replay -group <group> [-offset N] [-brokers host:port]
```
(binary trong image `dticket-kafkatopics`; compose: `docker compose -p dticket-full --profile full run --rm kafka-init dlq-replay -group <group> -brokers kafka:9092`, hoặc từ máy dev với `-brokers 127.0.0.1:19092`.)

- Gửi lại mọi bản ghi DLQ từ offset `N` (mỗi partition; mặc định từ đầu) tới cuối DLQ **tại lúc gọi** về topic gốc (`dt-dlq-topic`), cùng key, value, header gốc (bỏ header `dt-dlq-*`). Bản ghi DLQ giữ nguyên; lần sau chỉ phát từ offset đã ghi lại để không phát lặp vô ích.
- An toàn khi chạy nhiều lần: consumer chống trùng (`inbox` theo `dt-event-id`, version guard, `ON CONFLICT`).
- **Mọi group đọc topic gốc đều thấy lại bản ghi**, không chỉ group bị lỗi (ví dụ phát lại DLQ `ticketing` thì `waitingroom.orders` cũng nhận lại `order.paid`). Các group đó đều chống trùng nên vô hại.
- Bản ghi phát lại nằm sau các bản ghi mới hơn của cùng key. Consumer theo version / `dt-seq` bỏ bản cũ hơn (ticketing đếm ở `dticket_ticketing_stale_order_event_total`); với `ticketing`, `order_state` giữ bia mộ trạng thái cuối nên phát lại `order.paid` của đơn đã hoàn tiền không phát vé.

## Kiểm tra sau

- `ticketing`: `SELECT count(*) FROM ticketing.ticket WHERE order_id = '<id>'` khớp số item; `ticketing.job` không còn `tickets.issue` của đơn đó tồn đọng.
- `notification`: `notification.email_message` có dòng của đơn; `notification.job` không còn `email.send` tồn.
- `waitingroom.orders`: `waitingroom.carried_order` đúng trạng thái; admission có `released_at` (và `revoked_at` khi `order.paid` có `admissionJti`, GO-API-106).

**`waitingroom.orders` và Redis mất dữ liệu (GO-API-106):** `order.paid` kết thúc admission theo thứ tự Redis trước (`rv:{jti}`, ra khỏi `active`, entry `USED_UP`), PG sau (`released_at` + `revoked_at`). Bản ghi vào DLQ giữa hai bước thì Redis đã kết thúc mà PG còn sống. Nếu Redis bị flush / failover mất dữ liệu trước khi phát lại, recovery dựng từ PG: entry `ADMITTED`, jti vào lại `active`, không `rv:{jti}`: khách mua tiếp được bằng token cũ và giữ một suất tới khi admission hết hạn. Phát lại DLQ `waitingroom.orders` **sau** recovery để kết thúc lại (idempotent). Kiểm: `SELECT jti, released_at, revoked_at FROM waitingroom.waiting_room_admission WHERE jti = '<admissionJti>'` có cả hai mốc.
- Không có bản ghi mới vào DLQ (`dticket_kafka_dlq_total` đứng yên).

Ghi chú khi deploy cuốn chiếu notification (GO-API-83): api cũ ghi `public.email_message` thất bại nên bản ghi có thể vào DLQ `notification`; phát lại bằng `dlq-replay -group notification` sau khi deploy xong.
