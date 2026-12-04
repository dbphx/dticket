# Runbook: kho log sự kiện (eventlog + ClickHouse)

Dịch vụ `eventlog` chép mọi sự kiện domain và mọi bản ghi audit (giai đoạn 2: request HTTP, lần gọi cổng thanh toán, từ chối / cờ) từ Kafka vào ClickHouse (database `eventlog`) và phục vụ trang backoffice "Truy vết" (`GET /v1/admin/trace`). **Nó không nằm trên đường mua và không là nguồn đúng**: khi nó hoặc ClickHouse chết, bán vé, thanh toán, phát vé vẫn chạy; chỉ mất khả năng tra cứu cho tới khi hồi phục. Tổng quan: [docs/system/modules.md](../../docs/system/modules.md) (mục `eventlog`), [operations.md](../../docs/system/operations.md) (biến môi trường, bảng "khi một phần chết"). Hiện chỉ có ở compose (k8s chưa có).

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
| `dticket_eventlog_insert_stuck_seconds` > 60, log ERROR `eventlog cannot store its batch` (`alert=P2`, mỗi phút một dòng, có `err`) | member không ghi được batch hơn 60 s: đọc `err`. Lỗi kho (`Too many parts`, `Memory limit`, không nối được…) → mục "ClickHouse chết hoặc đầy"; eventlog tự ghi tiếp khi kho nhận lại, không mất gì. Cảnh báo gợi ý: `max(dticket_eventlog_insert_stuck_seconds) > 60` trong 2 phút → P2 |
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
- `Too many parts` (252): ClickHouse từ chối insert cho tới khi merge kịp; eventlog chờ và thử lại (không loại dòng). Kéo dài → xem `ch "SELECT count() FROM system.parts WHERE database = 'eventlog' AND active"`, số replica eventlog và `EVENTLOG_FLUSH_MS` (mỗi member tối đa một insert mỗi giây).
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

Bản ghi vẫn nằm trên Kafka; consumer đã đi tiếp. `payload is not JSON` / `not one JSON object`: bên ghi sai định dạng. `payload is not a dticket.events.v1.X`: payload không khớp proto mà header `dt-schema` nêu (thường là binary cũ / mới lệch nhau). `event time outside 1900..2299`: header `dt-occurred-at` ngoài khoảng ClickHouse lưu được. `store refused the row (<mã>): …`: ClickHouse từ chối đúng dòng đó (mục dưới).

### Dòng bị kho từ chối (`reason` bắt đầu bằng `store refused the row`)

eventlog chỉ chuyển một dòng sang `rejected` khi lỗi thuộc lớp "nội dung dòng" (client không encode được, hoặc mã ClickHouse trong danh sách cho phép ở `backend/internal/eventlog/rowerr.go`: parse / kiểu / giá trị ngoài miền / vi phạm constraint) **và** đã kiểm chứng: dòng đó đứng một mình lỗi hai lần cùng mã, giữa hai lần có một insert **vào `events`** thành công (dòng cuối cùng member đã ghi được vào `events`, ghi lại lần nữa). Member chưa ghi được dòng nào vào `events`, hoặc insert bằng chứng lỗi (ví dụ schema `events` lệch sau một lần deploy: mọi dòng đều bị từ chối) → không dòng nào bị loại, eventlog thử lại như sự cố kho: sửa schema / deploy lại là hết. Một lần tìm dừng vì hết ngân sách vẫn giữ các dòng đã chứng minh hỏng và lần tìm sau làm tiếp. Mọi lỗi khác (`TOO_MANY_PARTS`, hết bộ nhớ, hết đĩa, quá tải, mất bảng, readonly, mạng, quá hạn, mã lạ) là sự cố kho: eventlog chỉ thử lại, không loại dòng nào, không commit. Log ERROR `row refused by the store, moved to rejected` và `dticket_eventlog_rejected_total{reason="store_refused"}` báo mỗi lần.

Dòng `rejected` loại này giữ **nguyên payload đã che**, key Kafka, `topic` / `partition` / `offset`, và mã + nội dung lỗi của kho. Nạp lại tay:

1. Đọc lỗi: `ch "SELECT topic, \`partition\`, \`offset\`, key, type, reason FROM eventlog.rejected FINAL WHERE reason LIKE 'store refused%' ORDER BY ts DESC LIMIT 20"`. Đây là bug của `decode.go` hoặc schema (một giá trị cột không ghi được): sửa và deploy eventlog.
2. Trong 7 ngày (Kafka còn giữ bản ghi): **đọc lại từ đầu** (mục dưới; an toàn, bản trùng được gộp). Bản ghi gốc sẽ vào `events` với bản sửa.
3. Quá 7 ngày: bản ghi gốc không còn trên Kafka; phần còn lại là dòng `rejected` (payload đã che đủ để tra cứu, không đủ để dựng lại nguyên bản). Cần sự kiện đó trong `events` thì chèn tay từ dòng `rejected` (cùng `topic` / `partition` / `offset` / `ts`, `source = 'domain'`, `type`, `payload`, và các cột id lấy từ payload): `ch "INSERT INTO eventlog.events (ts, source, service, type, topic, \`partition\`, \`offset\`, order_id, payload) SELECT ts, 'domain', splitByChar('.', topic)[2], type, topic, \`partition\`, \`offset\`, JSONExtractString(payload, 'orderId'), payload FROM eventlog.rejected FINAL WHERE topic = '…' AND \`partition\` = … AND \`offset\` = …"` (thêm cột id khác nếu sự kiện có).
4. Dọn dòng `rejected` đã xử lý (tuỳ chọn): `ch "ALTER TABLE eventlog.rejected DELETE WHERE topic = '…' AND \`partition\` = … AND \`offset\` = …"`.

`… [key, type and payload omitted: the store refused the full rejected row, <mã>]`: chính dòng `rejected` bị kho từ chối nên được ghi tối giản; bản ghi gốc vẫn ở Kafka theo `topic` / `partition` / `offset`. Sửa bên ghi; muốn nạp lại sau khi sửa eventlog thì đọc lại từ đầu (mục dưới). Kiểu sự kiện **chưa biết** không bị từ chối: nó vào `events` với khoá rỗng; thêm khoá cho nó ở `backend/internal/eventlog/decode.go` (`keys`).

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

## Index của schema v2 trên kho không reset

Schema v2 thêm bloom filter cho `ticket_id` và `attempt_id` (tra cứu `id=<uuid>`). Index chỉ có ở part ghi sau khi v2 được áp; part cũ vẫn đọc được nhưng không có index (quét cả part trong cửa sổ thời gian). eventlog **không** tự materialize lúc khởi động (viết lại mọi part). Trên một kho đã có dữ liệu từ trước v2 và không reset, chạy tay một lần lúc vắng:

```sh
ch "ALTER TABLE eventlog.events MATERIALIZE INDEX ix_ticket_id"
ch "ALTER TABLE eventlog.events MATERIALIZE INDEX ix_attempt_id"
ch "SELECT command, is_done, parts_to_do FROM system.mutations WHERE database = 'eventlog' AND NOT is_done"   # theo dõi
```

(Kho dev đã được làm rỗng và đọc lại sau v2 nên không cần.)

## Bản ghi audit (giai đoạn 2: `http`, `gateway`, `limit`)

commerce, queue-http và identity ghi thẳng lên topic `dticket.log.audit.v1` bằng `backend/internal/platform/auditlog`; eventlog chép chúng vào `events` như mọi topic khác (`source` = `http` / `gateway` / `limit`).

**Được ghi:**

- `http`: một dòng mỗi request của route đặt vé và thanh toán (tạo / huỷ đơn, tạo lần thanh toán, IPN, return), đăng nhập / refresh / đổi tài khoản, phòng chờ (join, redeem, release, me), và mọi lệnh ghi backoffice của commerce và queue-http. Gồm method, route pattern, mã HTTP, mã lỗi, thời gian, request id, id khách (từ token đã verify), id đơn / lần thanh toán / jti / phòng chờ, IP client, device hash, user agent, hash của `Idempotency-Key`, hash (có muối) của e-mail / số điện thoại đăng nhập.
- `gateway`: mỗi lần gọi cổng (tạo, hỏi kết quả, hoàn tiền, hỏi hoàn tiền) và mỗi callback (IPN, return): cổng, thao tác, mã gửi cổng, mã giao dịch, mã kết quả, chữ ký hợp lệ hay không, thời gian, tham số gửi / nhận đã bỏ chữ ký.
- `limit`: mỗi lần từ chối báo hiệu lạm dụng (giới hạn theo tài khoản ở phòng chờ, guard từ chối lượt vào, giới hạn theo khách ở commerce, chặn theo điểm rủi ro, giới hạn đăng nhập / OTP), mỗi cờ được gắn (phòng chờ, checkout), mỗi kết quả Turnstile.

**Không bao giờ ghi:** body request và response, header (`Authorization`, `Cookie`, `Set-Cookie`), access / refresh token, JWT, OTP, mật khẩu, chữ ký và khoá bí mật của cổng (`vnp_SecureHash`, `signature`, `accessKey`, hash secret), số thẻ, query của URL thanh toán, e-mail / số điện thoại ở dạng đọc được (chỉ hash), `Idempotency-Key` gốc. Không ghi: health check, poll `/wr/v1/status`, JWKS, catalogue và mọi `GET` chỉ đọc. **429 do nginx ở biên trả không tới dịch vụ**: xem access log nginx.

**Mất bản ghi là hành vi đã chấp nhận.** `Emit` không chặn và không lỗi; hàng đợi đầy hoặc Kafka không nhận thì bản ghi bị bỏ:

```sh
# dòng WARN mỗi phút của dịch vụ ghi khi có bản ghi rơi, và số dòng audit eventlog đã lưu 10 phút gần đây
docker compose -p dticket-full logs --since 10m commerce queue-http identity | grep 'audit records dropped'
ch "SELECT source, service, count() FROM eventlog.events WHERE ts > now() - INTERVAL 10 MINUTE AND source != 'domain' GROUP BY source, service ORDER BY source, service"
```

`dticket_auditlog_dropped_total{reason="kafka"}` tăng = broker không nhận trong 15 s (Kafka chết / topic chưa tạo: chạy `kafka-init`); `queue_full` = flusher không kịp, hoặc hàng đợi chạm trần byte (tăng `AUDITLOG_QUEUE_SIZE` / `AUDITLOG_MAX_BUFFER_BYTES`, hoặc xem CPU của dịch vụ); `limit_capped` = một luật từ chối hơn 50 lần / giây (bản ghi vượt trần bị bỏ có chủ ý; các bản ghi còn lại cho biết ai). Sự kiện domain không bị ảnh hưởng (chúng đi qua outbox).

**Tắt:** `AUDITLOG_ENABLED=false` rồi tạo lại ba dịch vụ (không cần đụng eventlog hay Kafka); bật lại: bỏ biến. Ở production mặc định đã tắt; bật cần `AUDITLOG_ENABLED=true` và `AUDITLOG_HASH_SALT`.

```sh
AUDITLOG_ENABLED=false docker compose -p dticket-full -f docker-compose.yml -f docker-compose.scale.yml --profile full up -d --wait --no-deps commerce queue-http identity
```

**Topic chưa có** (stack dựng trước giai đoạn 2): `docker compose -p dticket-full -f docker-compose.yml -f docker-compose.scale.yml --profile full run --build --rm kafka-init` (chỉ tạo topic thiếu, không đụng topic khác); eventlog cần khởi động lại một lần để đăng ký topic mới.

**Thời hạn giữ:** Kafka 7 ngày; ClickHouse: `http` và `limit` 90 ngày (`EVENTLOG_TTL_SHORT_DAYS`), `gateway` 400 ngày (`EVENTLOG_TTL_LONG_DAYS`). Bản ghi audit bị từ chối (`eventlog.rejected`, `topic = 'dticket.log.audit.v1'`) theo cùng luật: `http` / `limit` / loại không xác định 90 ngày, `audit.gateway` và mọi bản ghi domain 400 ngày. eventlog đặt TTL này cho bảng `rejected` lúc khởi động (`ALTER … MODIFY TTL … materialize_ttl_after_modify = 0`, log `applied=["ttl rejected 90/400"]` một lần trên kho có sẵn). Trong lúc rolling deploy, hai phiên bản eventlog chạy song song có thể ghi đè TTL của `rejected` qua lại mỗi lần một replica khởi động (bản cũ đặt lại một mốc 400 ngày, bản mới đặt lại hai mốc): chỉ đổi metadata, không viết lại dữ liệu, vô hại; hết khi mọi replica cùng phiên bản. Dòng `events` bị kho từ chối của topic audit được ghi vào `rejected` với `type = audit.<nguồn>` (loại gốc nằm trong `reason`), nên dòng `gateway` bị từ chối vẫn giữ 400 ngày.

**Request id** trong bản ghi luôn do server sinh (`host/xxxx-000001`); `X-Request-Id` client gửi không bao giờ là khoá truy vết, chỉ nằm ở `attrs.client_request_id`. Tìm một request: lấy `request_id` từ dòng log `request` của dịch vụ, hoặc truy theo khách / IP rồi bấm vào dòng.

**Hash** (`subjectHash`, `idempotencyKeyHash`) là HMAC-SHA256 với khoá `AUDITLOG_HASH_SALT`, 128 bit. Bản build trước 2026-12-04 chiều dùng SHA-256 có muối: **giá trị hash đổi một lần** ở lần deploy này, nên không so được hash trước và sau thời điểm đó (đổi `AUDITLOG_HASH_SALT` cũng gây đúng hiệu ứng này).

**Kiểm không có bí mật trong kho** (phải bằng 0):

```sh
ch "SELECT countIf(match(payload, '(?i)\"(vnp_SecureHash|signature|accessKey|authorization|cookie|set-cookie|password|accessToken|refreshToken|otp|sig|mac)\":')) AS khoa_bi_mat, countIf(source = 'http' AND match(payload, '\"(request|response|body)\":')) AS body_http FROM eventlog.events WHERE source != 'domain'"
```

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
