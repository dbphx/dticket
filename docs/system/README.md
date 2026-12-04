# dticket: tài liệu hệ thống

Bộ tài liệu này dùng để ai mở lại repo (người hay agent) nắm được toàn cảnh mà không phải đọc lại lịch sử chat. Tài liệu viết theo code ở commit `6345bdf` (nhánh `main`, 01/12/2026). Chỗ nào chưa kiểm chứng được thì ghi rõ "chưa xác minh".

## Tổng quan

dticket là hệ thống bán vé sự kiện:

- **Người mua:** xếp hàng trong phòng chờ, giữ chỗ vé GA hoặc ghế, rồi thanh toán qua VNPay hoặc MoMo.
- **Staff:** quản lý sự kiện, suất, loại vé, sơ đồ ghế và ảnh cover qua backoffice.

Backend viết bằng Go, từ plan services-split (GO-API-77…93, 30/11–01/12/2026) chia thành sáu dịch vụ sau một gateway nginx:

| Dịch vụ (binary) | Vai trò |
|---|---|
| identity (`cmd/identity`) | đăng nhập, phiên, JWKS, hồ sơ người mua, khoá khách |
| catalog (`cmd/catalog`) | catalog công khai, backoffice sự kiện / suất / loại vé / sơ đồ, ảnh cover |
| commerce (`cmd/commerce`; `cmd/api` là alias cũ) | đơn, giữ chỗ, tồn kho, thanh toán, hoàn tiền, guard, risk |
| waiting-room (`cmd/queue`, role `http` và `controller`) | phòng chờ |
| ticketing (`cmd/ticketing`) | phát vé từ `order.paid` |
| notification (`cmd/notification`) | e-mail vé, trang "Email đã gửi" |
| eventlog (`cmd/eventlog`, GO-API-131, sau commit gốc của tài liệu) | bản sao sự kiện Kafka vào ClickHouse để truy vết, trang "Truy vết"; không nằm trên đường mua ([modules.md](modules.md), [operations.md](operations.md)) |

Đồng bộ giữa dịch vụ bằng gRPC (không có trên đường mua), bất đồng bộ bằng Kafka qua outbox của từng dịch vụ. Bản vẽ: artifact "dticket" (private) https://claude.ai/artifact/JReMQG8MBUSEpMLqqbrgM3. Quyết định và cái giá: [ADR 2026-11-30](adr/2026-11-30-services-split.md).

Phân vai dữ liệu:

- **Postgres** là trọng tài duy nhất về tồn kho, đơn và tiền. Một cluster, mỗi dịch vụ một schema và một role; không SQL chéo schema.
- **Redis** chỉ điều tiết lưu lượng: hàng chờ, van 2, rate limit, cache chặn khách. Guard (commerce) và phòng chờ dùng chung khoá theo hợp đồng `contracts/wrredis`.
- **Kafka** chở sự kiện và snapshot trạng thái giữa dịch vụ; không là nguồn đúng (sự kiện còn trong outbox).
- **Kho S3 + CDN** giữ ảnh. Dev dùng SeaweedFS (hai bucket: upload private và media đọc công khai); prod là GCS (API tương thích S3, khoá HMAC) + Cloud CDN.

## Mục lục

| File | Nội dung |
|---|---|
| [architecture.md](architecture.md) | bản đồ dịch vụ, cổng, gRPC, topic Kafka, consumer group, quy tắc ngừng bán / huỷ, gateway, kho dữ liệu, sơ đồ |
| [modules.md](modules.md) | package theo dịch vụ; từng package `backend/internal/*`: trách nhiệm, API chính, bảng sở hữu, bất biến |
| [flows.md](flows.md) | luồng đặt vé, thanh toán, huỷ, hết hạn, hoàn tiền, đối soát, ghế, media, slug, chống bot, thứ tự khoá, sự kiện giữa dịch vụ (outbox, relay, consumer, projection) |
| [data-model.md](data-model.md) | schema và role, migration 00001–00029 và chuỗi theo schema, projection, ràng buộc chống bán vượt, enum trạng thái |
| [operations.md](operations.md) | biến môi trường theo dịch vụ, kết nối Postgres qua pooler, số replica commerce, scale và graceful shutdown, cờ khởi động và rollback, deploy, job, metric và rule cảnh báo, khoảng trống đã biết, điều kiện go-live, reset DB dev |
| [decisions.md](decisions.md) | các quyết định đã chốt và chỗ lệch khỏi spec |
| [idempotency.md](idempotency.md) | rà soát mọi điểm ghi khi chạy N replica hoặc chạy lại: route, consumer, job, relay, gRPC, trạng thái trong tiến trình; chỗ đã sửa và chỗ cần quyết định |
| [testing.md](testing.md) | các tầng test, test chập chờn, kết quả trên stack thật, test của bản tách |
| [adr/2026-11-30-services-split.md](adr/2026-11-30-services-split.md) | ADR tách dịch vụ |
| `ops/runbooks/` | `relay-backlog.md`, `dlq-replay.md`, `projection-rebuild.md`, `kafka-outage.md`, `waiting-room-local.md` |

## Chạy ở máy dev

Docker chạy bằng OrbStack. Makefile của backend tự đặt `DOCKER_HOST=unix://$HOME/.orbstack/run/docker.sock`; shell thường cần export biến này trước.

| Lệnh | Làm gì |
|---|---|
| `pnpm dev` | sinh key dev, build 3 app web, `docker compose --profile dev up` (postgres, redis, kafka, nginx, kho S3, CDN), `kafka-init`, seed DB, build Go và chạy queue-http, queue-controller, catalog, commerce, identity, ticketing, notification trên máy |
| `pnpm full:up` / `pnpm full:down` | toàn bộ stack trong Docker, project `dticket-full`, profile `full` |
| `pnpm db:migrate` / `pnpm db:seed` | chạy migration, hoặc migration kèm seed (`APP_ENV=development`) |
| `cd backend && make test` | Go unit test |
| `cd backend && make test-int` | Go integration test (tag `int`, testcontainers) |
| `pnpm --filter web test`, `pnpm --filter admin test` | vitest của web và admin |
| `pnpm e2e`, `pnpm e2e:checkout`, `pnpm e2e:chaos`, `pnpm e2e:security` | Playwright; checkout, chaos và security là project bật thêm |
| `pnpm test:invariants`, `pnpm test:gateway`, `pnpm k8s:validate` | file bất biến dùng chung; bảng route gateway; manifest k8s |
| `cd backend && make proto-check` | buf lint, breaking, code sinh khớp |
| `pnpm load`, `pnpm load:stack` | k6 (`tools/loadtest/wr/`) |

`pnpm dev` và `pnpm full:up` dùng chung các cổng host (:8080, :8081, :5432, :6379, :19092, :3000, :4020, :9000, :8090). Không chạy hai lệnh này cùng lúc.

## Spec, plan, nhật ký

- **Spec:** `docs/superpowers/specs/dticket/01..07-*.md`. File 07 (`07-checkout-go.md`) là bản hiện thực checkout trên Go; §5 (thứ tự khoá) và 06 §6–§7 (consumer Kafka, guard) đã ghi bổ sung cho bản tách.
- **Plan tách dịch vụ:** `docs/superpowers/plans/2026-11-30-services-split.md`, GO-API-77 (plan) và GO-API-78…94 (Task 1–17). Nhật ký: `.superpowers/sdd/2026-11-30-services-split/progress.md` (git-ignore; các dòng `Ruling:`, minor để lại, brief và báo cáo từng task).
- **Plan checkout:** `docs/superpowers/plans/2026-11-25-checkout-and-event-admin.md`, gồm 12 task, GO-API-20 đến GO-API-31. Nhật ký: `.superpowers/sdd/2026-11-25-checkout-and-event-admin/progress.md`.
- **Các plan cũ hơn:** `docs/superpowers/plans/2026-11-15..18-*.md` (phòng chờ, port Go).

## Trạng thái (01/12/2026)

Đã xong và đã qua review:

- checkout (27/11): schema checkout, job queue trên Postgres và outbox, chống bán vượt GA / bucket / ghế, Idempotency-Key, đơn, thanh toán VNPay / MoMo / Mock, hoàn tiền tự động, đối soát, huỷ suất, slug 301, ảnh cover, chống bot, web checkout;
- đăng nhập mật khẩu, công tắc phòng chờ theo sự kiện (29/11);
- **tách dịch vụ (Task 1–16, 30/11–01/12):** proto / gRPC, Kafka + outbox relay, schema và role mỗi dịch vụ, ticketing, notification, identity, catalog, commerce, phòng chờ thành dịch vụ riêng; gateway cuối, compose theo dịch vụ, manifest k8s; tài liệu này.

Còn treo:

- **Task 17** (xoá fallback, `cmd/api`, grant `backend/migrations/ops/`): chỉ sau 14 ngày xanh ở staging với mọi cờ ở giá trị mới. Kèm đo lại hold p95 trên staging và một lần `pnpm e2e:chaos` xanh trọn vẹn.
- **Khoảng trống đã biết:** [operations.md](operations.md#khoảng-trống-đã-biết).
- **Điều kiện trước khi bật thanh toán thật:** [operations.md](operations.md#điều-kiện-go-live).
