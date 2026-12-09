# ADR 2026-11-30: tách backend thành dịch vụ (gRPC + Kafka)

> Superseded in part by GO-API-147 (database per service, 2026-12-09): the `*_MODE=inprocess` and other cross-schema rollbacks described below were removed; see [operations.md](../operations.md#database-mỗi-dịch-vụ-go-api-147).

- **Trạng thái:** đã thực hiện (GO-API-77 plan, GO-API-78…93; Task 17 dọn fallback chưa làm, có điều kiện).
- **Plan:** `docs/superpowers/plans/2026-11-30-services-split.md`. Nhật ký và các ruling: `.superpowers/sdd/2026-11-30-services-split/progress.md` (git-ignore).
- **Liên quan:** [architecture.md](../architecture.md), [flows.md](../flows.md#16-sự-kiện-giữa-các-dịch-vụ), [operations.md](../operations.md), [decisions.md](../decisions.md#tách-dịch-vụ-30112026--01122026).

## Bối cảnh

Trước khi tách, backend có hai binary: `cmd/queue` (phòng chờ) và `cmd/api` (identity, catalog, backoffice, media, đơn, tồn kho, thanh toán, guard, risk, vé, mail). Mọi module dùng chung một schema `public`, đọc thẳng bảng của nhau (30 chỗ SQL chéo, liệt kê trong plan) và chung `outbox`, `job`, `periodic_lease`, `audit_log`. Không triển khai, mở rộng hay khoanh lỗi được từng phần.

Ràng buộc cứng:
- Hợp đồng HTTP công khai không đổi (đường dẫn, body, envelope lỗi, mã, header).
- Đường mua (`POST /v1/me/orders`, thanh toán, IPN) không thêm bước gọi đồng bộ nào.
- Chống bán vượt giữ nguyên: mọi bộ đếm và khoá tồn kho vẫn nằm trong một Postgres của một dịch vụ.
- Huỷ / ngừng bán vẫn "chờ mọi hold đang chạy, mọi hold sau đó thấy trạng thái mới".

## Quyết định

1. **Sáu dịch vụ + gateway:** identity, catalog, commerce (đơn, thanh toán, tồn kho, guard, risk), waiting-room (`cmd/queue`, hai role), ticketing, notification; gateway là nginx (`infra/compose/nginx.conf`). Bảng dịch vụ ở [architecture.md](../architecture.md#bản-đồ-dịch-vụ).
2. **Một Postgres, mỗi dịch vụ một schema và một role** (`svc_<schema>`, chỉ dùng schema của mình). Database tự từ chối SQL chéo; `TestServiceRolesIsolated` kiểm cả quyền theo cột. Không có view hay grant chéo lâu dài; các grant tạm của rollback nằm ở `backend/migrations/ops/`.
3. **Đồng bộ = gRPC, chỉ ngoài đường mua:** catalog → commerce (lệnh bán, tồn kho admin, số liệu), notification → commerce (trạng thái đơn), commerce / waiting-room → identity (hồ sơ, khoá khách). Deadline luôn đặt, chỉ retry đọc idempotent, mTLS ở prod (SAN = tên dịch vụ), allowlist caller ở `platform/grpcx/authz.go`.
4. **Bất đồng bộ = Kafka qua outbox giao dịch của từng schema.** Relay một leader mỗi schema (lease `outbox.relay`), publish đồng bộ theo `seq`, key = id aggregate; insert outbox luôn sau khoá dòng aggregate nên thứ tự theo key = thứ tự commit. Consumer commit offset sau khi tx hiệu ứng commit; chống trùng bằng `inbox` hoặc version guard. Client: franz-go (producer idempotent, commit từng record, kadm). Không `NOTIFY` (poll 200 ms) để không tuần tự hoá commit của đường mua.
5. **Trạng thái của dịch vụ khác tới commerce dưới dạng snapshot có version**, áp vào bảng projection cục bộ: `sale_event` / `sale_show` (catalog), `customer_proj` (identity), `wr_queue` / `wr_revocation` (waiting-room). Đường mua chỉ đọc projection, không gọi gRPC (ngoại lệ có điều kiện: `customer_proj` thiếu hoặc cũ hơn claim `cv` → `GetBuyerProfile` 300 ms).
6. **Commerce sở hữu trạng thái bán** (ruling của controller, thay thiết kế "projection + push đồng bộ" ban đầu). Ngừng bán, mở lại, huỷ sự kiện, huỷ suất là lệnh catalog gửi tới `SaleStateService` **trước** khi đổi bảng của mình; commerce khoá `sale_event` → `sale_show` FOR UPDATE, commit, rồi mới trả lời. Commerce không với tới → admin nhận 503, không gì đổi. Snapshot của catalog chỉ mang dữ liệu mô tả.
7. **Redis dùng chung giữa guard (commerce) và phòng chờ là ngoại lệ có chủ ý**: đưa van 2 ra sau gRPC sẽ thêm một hop vào đường mua. Hợp đồng khoá và Lua nằm ở `internal/contracts/wrredis`, golden test hai phía.
8. **Chuyển dần sau cờ khởi động**: mỗi đường cũ còn sau một interface và một cờ (`TICKETING_MODE`, `CUSTOMER_SOURCE`, `SALE_STATE_SOURCE`, …) cho tới Task 17. Cờ và cách rollback: [operations.md](../operations.md#cờ-khởi-động-và-rollback).

## Phương án đã loại

- **Database riêng cho mỗi dịch vụ:** chưa cần; schema + role đã chặn SQL chéo, một cluster dễ vận hành và sao lưu hơn. Tách vật lý sau chỉ là đổi DSN.
- **Gọi gRPC trên đường mua** (hồ sơ khách, trạng thái bán, hàng chờ): thêm độ trễ và một điểm chết vào chỗ nóng nhất. Thay bằng projection.
- **Projection + push đồng bộ cho ngừng bán / huỷ:** để lại cửa sổ giữa commit của catalog và lúc commerce áp, trong đó hold vẫn qua. Thay bằng "commerce sở hữu trạng thái bán" (mục 6).
- **segmentio/kafka-go:** không có producer idempotent, commit thô. Chọn franz-go.
- **`LISTEN/NOTIFY` cho relay:** khoá toàn cluster lúc commit của mọi tx ghi outbox; bỏ, chấp nhận thêm tối đa ~0,2 s trễ sự kiện.

## Hệ quả

**Được:**
- Mỗi dịch vụ triển khai, scale (commerce chạy 2 bản, CH-16, CH-20) và rollback riêng; manifest k8s ở `deploy/k8s/base`.
- Kafka chết không làm hỏng đường mua: đơn vẫn tạo và trả tiền, sự kiện nằm trong outbox và đi tiếp khi Kafka sống lại (CH-19).
- Bất biến tồn kho và thứ tự khoá không đổi; chỉ hai dòng đầu là dòng projection của commerce.

**Mất / yếu đi (ghi rõ):**
- **Dữ liệu mô tả** (tên, giá, giờ, trạng thái loại vé) tới commerce sau commit của catalog: push đồng bộ (6 s) rồi Kafka làm lưới. Trong khoảng đó (thường vài ms; push lỗi thì tới lúc Kafka áp) hold dùng giá trị cũ. Catalog vẫn trả 2xx với `details.propagation = "pending"`. Job drift 60 s đẩy lại và báo `dticket_projection_drift`.
- **Catalog phụ thuộc commerce** cho ngừng bán / huỷ / sức chứa / ghế: commerce chết → các lệnh đó 503.
- **Khoá khách tới commerce qua projection:** token cấp trước lúc khoá giữ `cv` cũ, nên trong độ trễ relay (< 1 s) lệnh khoá dựa vào marker Redis và tập locked của BuyerAuth.
- **Phòng chờ thấy sự kiện đơn trễ hơn:** nhả chỗ sau khi trả tiền mất 0,4–1,7 s (trước là poll outbox); consumer `waitingroom.orders` chết → chỗ chỉ được nhả khi admission hết hạn (≤ 900 s).
- **Guard đọc trạng thái hàng chờ qua projection** (≤ 1 s + cache 1 s). Để không mở cửa vì projection chậm, guard đọc thêm cfg Redis và dấu `wr:{eventId}:armed` (fail closed).
- **Bật cổng ngay sau khi tạo / publish sự kiện** có thể nhận `503 EVENT_STATE_PENDING` hoặc `409 EVENT_NOT_SELLABLE` (phòng chờ chưa thấy trạng thái mới, ~1 s).
- **Nhiều thứ phải vận hành hơn:** Kafka (KRaft, prod RF 3), 7 tiến trình, mTLS, cảnh báo relay / consumer / DLQ / drift, runbook ở `ops/runbooks/`.
- **Rollback sau Task 12 không còn là đổi cờ:** phải chạy chuỗi Down của migration rồi chạy image cũ ([operations.md](../operations.md#rollback-schema)).

## Còn mở

- **Task 17** (xoá fallback, `cmd/api`, các grant `backend/migrations/ops/`): chỉ sau 14 ngày xanh ở staging với mọi cờ ở giá trị mới, không cảnh báo drift hay consumer chặn.
- **Hold p95** chỉ đo trên laptop (gate 50 ms được chấp nhận bằng ruling ở Task 9, 10, 12, 14 vì nhiễu máy); đo lại trên staging ở Task 17.
- Các khoảng trống đã biết: [operations.md](../operations.md#khoảng-trống-đã-biết).
