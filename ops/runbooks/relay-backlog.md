# Runbook: outbox tồn đọng (relay không publish kịp)

Cảnh báo: `dticket_outbox_oldest_pending_seconds{schema=…} > 5` (P2; `schema="waitingroom"` là P1), `dticket_outbox_parked > 0` (P1), `dticket_outbox_unrouted > 0`, hoặc series `dticket_outbox_*{schema=…}` biến mất. Tổng quan relay: [docs/system/flows.md](../../docs/system/flows.md#16-sự-kiện-giữa-các-dịch-vụ).

## Relay chạy ở đâu

| Schema | Tiến trình (leader giữ `periodic_lease` `outbox.relay` của schema) | Hậu quả khi tồn |
|---|---|---|
| `commerce` | commerce (mọi replica tranh lease) | vé chưa phát (`order.paid`), phòng chờ chưa nhả chỗ, carried / availability cũ |
| `catalog` | catalog | projection bán của commerce chỉ còn push đồng bộ; phòng chờ không thấy publish / huỷ (`waitingroom.event-state`) |
| `identity` | identity (commerce khi `IDENTITY_MODE=inprocess`) | `customer_proj` cũ → nhiều fallback gRPC hơn (`dticket_customer_proj_fallback_total`) |
| `ticketing` | ticketing (commerce khi `TICKETING_MODE=inprocess`) | e-mail vé chưa tạo |
| `waitingroom` | queue-controller | `commerce.wr_queue` cũ; guard dựa vào cfg Redis / dấu armed (`dticket_guard_gate_from_cfg_total` tăng) |

Notification không có relay (`email.sent` / `email.failed` chưa được ghi). Chỉ leader xuất các gauge `dticket_outbox_*`; không leader nào sống → series biến mất (đặt thêm cảnh báo `absent(...)`).

## Chẩn đoán

1. **Relay có leader không?** `SELECT holder, until FROM <schema>.periodic_lease WHERE name = 'outbox.relay';` `until` trong quá khứ → không tiến trình nào giữ lease: kiểm tiến trình của schema (bảng trên) còn sống, log `outbox relay`.
2. **Kafka có nhận không?** Log leader có `produce` lỗi / timeout (delivery timeout 30 s), `kafka-broker-api-versions.sh --bootstrap-server <broker>` (compose: `docker compose -p dticket-full exec kafka /opt/kafka/bin/kafka-broker-api-versions.sh --bootstrap-server localhost:9092 --command-config /tmp/hc.properties`; `/tmp/hc.properties` là file client SASL_SSL mà healthcheck của `kafka` đã ghi sẵn, hoặc tự dựng như trong [dlq-replay.md](dlq-replay.md#chẩn-đoán)). Kafka chết → [kafka-outage.md](kafka-outage.md).
3. **Tồn ở đâu:**
   ```sql
   SELECT type, count(*), min(created_at), count(*) FILTER (WHERE parked_at IS NOT NULL) AS parked
     FROM <schema>.outbox WHERE published_at IS NULL GROUP BY type ORDER BY 2 DESC;
   ```
   `created_at` là lúc tx bắt đầu: một tx dài làm tuổi dòng lớn hơn thực tế.
4. **Dòng bị park** (`dticket_outbox_parked > 0`, log ERROR `alert=P1` "record parked, its key is stopped"): broker từ chối vĩnh viễn (quá ~1 MB, payload sai, topic bị từ chối). Mọi dòng sau đó **của cùng key** dừng lại; key khác vẫn đi.
   ```sql
   SELECT id, key, type, parked_reason, length(payload::text) FROM <schema>.outbox WHERE parked_at IS NOT NULL AND published_at IS NULL;
   ```
   Sửa nguyên nhân (topic thiếu → `kafkatopics ensure`; payload quá lớn → bug của bên ghi), rồi mở lại: `UPDATE <schema>.outbox SET parked_at = NULL, parked_reason = NULL WHERE id = '<id>';`. Relay gửi tiếp theo thứ tự `seq` của key đó.
5. **Loại chưa có route** (`dticket_outbox_unrouted > 0`, log ERROR "rows of a type without a route stay pending"): bên ghi thêm loại sự kiện mới mà `backend/internal/platform/outboxrelay/routes.go` chưa có. Dòng giữ nguyên, không mất; deploy bản có route.

## Xử lý

- Tiến trình relay chết / mất lease: khởi động lại (compose `up -d --no-deps <svc>`, k8s rollout restart). Follower lấy lease sau ≤ 10 s + 1 s.
- Leader treo trong `ProduceSync`: giết nó; dòng đã produce mà chưa đánh dấu sẽ được bản mới gửi lại (trùng, consumer tự bỏ; CH-20).
- Topic thiếu: `kafkatopics ensure` (compose: `docker compose -p dticket-full --profile full run --build --rm kafka-init`).
- Backlog lớn sau sự cố: relay lặp lại ngay khi lô đầy (500 dòng); không cần làm gì thêm. Theo dõi `dticket_relay_published_total` tăng và `dticket_outbox_pending` giảm.
- **Không** sửa tay `published_at` để "xả" backlog: dòng đó sẽ không bao giờ tới consumer.

## Kiểm tra sau

`dticket_outbox_oldest_pending_seconds{schema}` < 1 s, `dticket_outbox_parked` = 0, lag của các group đọc topic đó về 0 (`kafka-consumer-groups.sh --describe --all-groups`), không consumer nào bị chặn (`dticket_kafka_consumer_blocked` = 0).

Dọn dẹp: dòng đã publish quá 7 ngày bị xoá mỗi giờ (`outbox.cleanup`); dòng chưa publish và dòng park không bao giờ bị xoá.
