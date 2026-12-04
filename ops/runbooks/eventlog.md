# Runbook: kho log sự kiện (eventlog + ClickHouse)

Dịch vụ `eventlog` chép mọi sự kiện domain từ Kafka vào ClickHouse (database `eventlog`) và phục vụ trang backoffice "Truy vết" (`GET /v1/admin/trace`). **Nó không nằm trên đường mua và không là nguồn đúng**: khi nó hoặc ClickHouse chết, bán vé, thanh toán, phát vé vẫn chạy; chỉ mất khả năng tra cứu cho tới khi hồi phục. Tổng quan: [docs/system/modules.md](../../docs/system/modules.md) (mục `eventlog`), [operations.md](../../docs/system/operations.md) (biến môi trường, bảng "khi một phần chết"). Hiện chỉ có ở compose (k8s chưa có).

Lệnh dưới đây dùng stack `dticket-full`; mật khẩu dev mặc định `dticket-clickhouse-dev` (`CLICKHOUSE_PASSWORD`).

```sh
ch() { docker compose -p dticket-full exec -T clickhouse clickhouse-client --user eventlog --password dticket-clickhouse-dev -q "$1"; }
kg() { docker compose -p dticket-full exec -T kafka /opt/kafka/bin/kafka-consumer-groups.sh --bootstrap-server localhost:9092 --command-config /tmp/hc.properties "$@"; }
```

(`/tmp/hc.properties` là file client SASL_SSL mà healthcheck của `kafka` ghi sẵn.)

## Dấu hiệu

| Dấu hiệu | Nghĩa |
|---|---|
| Trang Truy vết báo "Kho nhật ký sự kiện đang không truy cập được" (`503 EVENTLOG_UNAVAILABLE`) | eventlog sống, ClickHouse không trả lời trong 3 s |
| Trang Truy vết lỗi 502 | eventlog không chạy (gateway không tới được `eventlog:4026`) |
| `dticket_eventlog_insert_errors_total` tăng, log WARN `insert failed, retrying; offsets not committed` | insert ClickHouse lỗi; batch đang được giữ và thử lại (dòng log: 3 lần đầu, rồi 1 trong 8 lần) |
| `dticket_eventlog_lag_records` tăng / lag của group `eventlog` tăng | eventlog chậm hơn nguồn hoặc đang chờ ClickHouse |
| `dticket_eventlog_rejected_total` tăng, log WARN `record rejected` | có bản ghi không giải mã được (xem "Bản ghi bị từ chối") |
| Truy vết một đơn mới mà thiếu sự kiện | xem lag trước; sự kiện tới ClickHouse chậm nhất ~1 s sau Kafka khi bình thường |

## Chẩn đoán

1. **Hai container:** `docker compose -p dticket-full ps clickhouse eventlog`; log: `docker compose -p dticket-full logs --tail 50 eventlog`.
2. **Lag của group:** `kg --describe --group eventlog` (cột LAG; tổng 0 là đã bắt kịp).
3. **ClickHouse trả lời không:** `ch 'SELECT 1'`; bộ nhớ / đĩa: `docker stats --no-stream dticket-full-clickhouse-1`, `docker system df -v | grep clickhouse`.
4. **Trong kho có gì:**
   ```sh
   ch "SELECT topic, count() AS dong, uniqExact(\`partition\`, \`offset\`) AS ban_ghi, max(ts) FROM eventlog.events GROUP BY topic ORDER BY topic"
   ch "SELECT formatReadableSize(sum(bytes_on_disk)), sum(rows) FROM system.parts WHERE database = 'eventlog' AND active"
   ```
   `dong` > `ban_ghi` là bình thường sau một lần đọc lại (bản trùng chưa được gộp); truy vấn truy vết dùng `FINAL` nên không thấy trùng.

## ClickHouse chết hoặc đầy

- eventlog tự chờ: mỗi member giữ batch đang dở (≤ 20 000 bản ghi / 32 MiB), không poll thêm, thử lại mỗi ≤ 15 s, **không commit offset**. Không cần khởi động lại eventlog. Khi ClickHouse lên, lag về 0 trong vài chục giây (đo ở dev: 597 000 bản ghi trong ~30 s).
- Giới hạn: Kafka giữ bản ghi 7 ngày. ClickHouse chết lâu hơn thì phần quá hạn của các topic `delete` (đơn, thanh toán, vé…) không vào được kho log nữa (dữ liệu nghiệp vụ vẫn nguyên trong Postgres).
- Hết bộ nhớ (container bị kill, `mem_limit` 1280 MB): xem log `clickhouse`; giảm tải đọc (truy vấn tay nặng) hoặc tăng `max_server_memory_usage` trong `infra/clickhouse/config.xml` cùng `mem_limit`.
- Đầy đĩa: giảm thời hạn giữ (`EVENTLOG_TTL_LONG_DAYS`, khởi động lại eventlog để nó `MODIFY TTL`), hoặc xoá partition cũ: `ch "ALTER TABLE eventlog.events DROP PARTITION 202611"` (theo tháng `YYYYMM` của `ts`).

## eventlog chết hoặc bị kẹt

- Khởi động lại là đủ: `docker compose -p dticket-full restart eventlog`. Nó đọc tiếp từ offset đã commit; phần đã insert mà chưa kịp commit được ghi lại, bảng tự gộp.
- Chạy nhiều replica an toàn (`docker-compose.scale.yml`: 2): các member chia partition; partition bị thu hồi giữa chừng thì member cũ ghi nốt phần đang giữ rồi mới commit, hoặc không commit gì.
- Schema: log `eventlog schema ready` lúc khởi động (`applied` liệt kê file vừa áp và TTL vừa đổi). `eventlog schema not applied yet, retrying` lặp lại = ClickHouse chưa trả lời hoặc sai mật khẩu.

## Bản ghi bị từ chối

```sh
ch "SELECT ts, topic, \`partition\`, \`offset\`, type, reason, substring(payload, 1, 200) FROM eventlog.rejected FINAL ORDER BY ts DESC LIMIT 20"
```

Bản ghi vẫn nằm trên Kafka; consumer đã đi tiếp. `payload is not JSON` / `not one JSON object`: bên ghi sai định dạng. `payload is not a dticket.events.v1.X`: payload không khớp proto mà header `dt-schema` nêu (thường là binary cũ / mới lệch nhau). `event time outside 1900..2299`: header `dt-occurred-at` ngoài khoảng ClickHouse lưu được. `store refused the row: …`: ClickHouse từ chối đúng dòng đó trong khi vẫn khoẻ (eventlog đã chia batch để tìm ra nó, log ERROR `row refused by the store, moved to rejected`); đọc lỗi kèm theo, đây là bug cần sửa ở `decode.go` / schema. Sửa bên ghi; muốn nạp lại sau khi sửa eventlog thì đọc lại từ đầu (mục dưới). Kiểu sự kiện **chưa biết** không bị từ chối: nó vào `events` với khoá rỗng; thêm khoá cho nó ở `backend/internal/eventlog/decode.go` (`keys`).

## Kiểm không mất dữ liệu

Với topic chưa bị cắt (retention) hay compact, số bản ghi của topic = offset cuối. Khi lag = 0:

```sh
kg --describe --group eventlog | awk 'NR>1 && $2 ~ /^dticket\./ { cur+=$4; end+=$5 } END { print "committed", cur, "end", end }'
ch "SELECT count() FROM eventlog.events FINAL"        # + số dòng rejected + số tombstone (dticket_eventlog_skipped_total)
ch "SELECT sum(mx - mn + 1 - u) AS thieu FROM (SELECT topic, \`partition\`, min(\`offset\`) mn, max(\`offset\`) mx, uniqExact(\`offset\`) u FROM eventlog.events GROUP BY topic, \`partition\`)"
```

`thieu` > 0 không hẳn là mất: offset bị compact / rejected / tombstone cũng tạo lỗ. So với `eventlog.rejected` và log của Kafka trước khi kết luận.

## Đọc lại từ đầu (không xoá kho)

An toàn bất cứ lúc nào: bản ghi đọc lại trùng `(topic, partition, offset)` và được gộp.

```sh
docker compose -p dticket-full stop eventlog
kg --group eventlog --reset-offsets --to-earliest --all-topics --execute
docker compose -p dticket-full start eventlog
```

Chỉ đụng group `eventlog`. **Không** reset hay xoá group nào khác (chúng là của các dịch vụ bán vé).

## Reset kho log (xoá sạch rồi dựng lại)

Chỉ mất dữ liệu log; không ảnh hưởng Postgres, Redis, Kafka. Sau reset, kho chỉ có lại phần Kafka còn giữ (7 ngày; topic compact: trạng thái mới nhất của mỗi key).

```sh
docker compose -p dticket-full stop eventlog
# cách 1: giữ container, bỏ database
ch "DROP DATABASE IF EXISTS eventlog SYNC"
# cách 2: bỏ cả volume (cấu hình user được tạo lại từ CLICKHOUSE_USER / CLICKHOUSE_PASSWORD)
#   docker compose -p dticket-full rm -sf clickhouse && docker volume rm dticket-full_clickhouse
#   docker compose -p dticket-full --profile full up -d --wait --no-deps clickhouse
kg --group eventlog --reset-offsets --to-earliest --all-topics --execute
docker compose -p dticket-full start eventlog    # tự tạo lại database, bảng, TTL rồi đọc từ đầu
```

**Tuyệt đối không** `docker compose down -v` để reset kho log: lệnh đó xoá cả Postgres, Kafka và khoá.

## Đổi thời hạn giữ

Đặt `EVENTLOG_TTL_SHORT_DAYS` / `EVENTLOG_TTL_LONG_DAYS` (compose đọc từ shell / `.env`), khởi động lại eventlog; log `eventlog schema ready applied=["ttl events 90/400", …]` xác nhận. ClickHouse áp TTL khi merge, không tức thì. Thời hạn theo quy định kế toán cần được chốt trước khi lên prod.

## Riêng tư và thời hạn giữ

Quyết định (spec, mục "Retention and personal data"): kho log giữ 400 ngày và kiểm soát truy cập yếu hơn DB dịch vụ, nên chỉ giữ thứ cần để truy vết. Payload được che trước khi lưu (`backend/internal/platform/pii`): e-mail `a***@domain`, số điện thoại còn 3 số cuối, tên người còn chữ cái đầu (`N. V. A.`), **mã vé chỉ còn 3 ký tự cuối** (`tickets[].code`: app soát vé nhận mã gõ tay), bỏ trường có từ token / secret / signature / password / otp / card / cookie. Id, mã đơn, IP được giữ (khoá tra cứu). Mỗi lần tra cứu được ghi log (`trace lookup`, có `staff`).

Kiểm kho không còn dữ liệu chưa che:

```sh
ch "SELECT countIf(type = 'tickets.issued' AND match(payload, '\"code\":\"[^*\"]{4,}\"')) AS ma_ve_chua_che, countIf(match(payload, '\"(fullName|buyerName)\":\"[^\"]*[[:alpha:]]{2}')) AS ten_chua_che, countIf(match(payload, '[A-Za-z0-9._%+-]{2,}@[A-Za-z0-9.-]+\\.[a-z]{2,}')) AS email_chua_che FROM eventlog.events"
```

Cả ba phải bằng 0. Thấy dữ liệu nhạy cảm lọt vào kho (hoặc thêm một kiểu sự kiện mang thông tin vào cổng / bí mật): thêm rule vào `maskRules` (`backend/internal/eventlog/decode.go`) hoặc từ khoá vào `pii`, deploy eventlog, rồi **làm rỗng kho và đọc lại** để phần đã lưu cũng được che:

```sh
docker compose -p dticket-full stop eventlog
ch "TRUNCATE TABLE eventlog.events"; ch "TRUNCATE TABLE eventlog.rejected"
kg --group eventlog --reset-offsets --to-earliest --all-topics --execute
docker compose -p dticket-full start eventlog
```

Chỉ lấy lại được phần Kafka còn giữ (7 ngày; topic compact: trạng thái mới nhất).
