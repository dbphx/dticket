# dticket: tài liệu hệ thống

Bộ tài liệu này dùng để ai mở lại repo (người hay agent) nắm được toàn cảnh mà không phải đọc lại lịch sử chat. Tài liệu viết theo code ở commit `7251e5d` (nhánh `feat/go-backend`, 27/11/2026). Chỗ nào chưa kiểm chứng được thì ghi rõ "chưa xác minh".

## Tổng quan

dticket là hệ thống bán vé sự kiện:

- **Người mua:** xếp hàng trong phòng chờ, giữ chỗ vé GA hoặc ghế, rồi thanh toán qua VNPay hoặc MoMo.
- **Staff:** quản lý sự kiện, suất, loại vé, sơ đồ ghế và ảnh cover qua backoffice.

Backend viết bằng Go và chia làm hai binary dài hạn:

| Binary | Vai trò |
|---|---|
| `cmd/queue` | phòng chờ, gồm role `http` và `controller` |
| `cmd/api` | identity, catalog, backoffice, đơn hàng, thanh toán, media, chống bot, và job runner chạy nền |

Phân vai dữ liệu:

- **Postgres** là trọng tài duy nhất về tồn kho, đơn và tiền.
- **Redis** chỉ điều tiết lưu lượng: hàng chờ, van 2, rate limit, cache chặn khách.
- **Kho S3 + CDN** giữ ảnh. Dev đang chuyển từ MinIO sang SeaweedFS (đang làm dở).

## Mục lục

| File | Nội dung |
|---|---|
| [architecture.md](architecture.md) | tiến trình, cổng, listener, kho dữ liệu, dịch vụ ngoài, sơ đồ |
| [modules.md](modules.md) | từng package `backend/internal/*`: trách nhiệm, API chính, bảng sở hữu, bất biến |
| [flows.md](flows.md) | luồng đặt vé, thanh toán, huỷ, hết hạn, hoàn tiền, đối soát, ghế, media, slug, chống bot, thứ tự khoá |
| [data-model.md](data-model.md) | migration 00001–00010, bảng, ràng buộc chống bán vượt, enum trạng thái |
| [operations.md](operations.md) | biến môi trường, kích thước pool, job và tác vụ định kỳ, cảnh báo, điều kiện go-live, reset DB dev |
| [decisions.md](decisions.md) | các quyết định đã chốt và chỗ lệch khỏi spec |
| [testing.md](testing.md) | các tầng test, test chập chờn đã chẩn đoán, những gì chưa từng chạy thật |

## Chạy ở máy dev

Docker chạy bằng OrbStack. Makefile của backend tự đặt `DOCKER_HOST=unix://$HOME/.orbstack/run/docker.sock`; shell thường cần export biến này trước.

| Lệnh | Làm gì |
|---|---|
| `pnpm dev` | sinh key dev, build 3 app web, `docker compose --profile dev up` (postgres, redis, nginx, kho S3, CDN), seed DB, build Go và chạy queue-http, queue-controller, api trên máy |
| `pnpm full:up` / `pnpm full:down` | toàn bộ stack trong Docker, project `dticket-full`, profile `full` |
| `pnpm db:migrate` / `pnpm db:seed` | chạy migration, hoặc migration kèm seed (`APP_ENV=development`) |
| `cd backend && make test` | Go unit test |
| `cd backend && make test-int` | Go integration test (tag `int`, testcontainers) |
| `pnpm --filter web test`, `pnpm --filter admin test` | vitest của web và admin |
| `pnpm e2e`, `pnpm e2e:checkout`, `pnpm e2e:chaos`, `pnpm e2e:security` | Playwright; checkout, chaos và security là project bật thêm |
| `pnpm load`, `pnpm load:stack` | k6 (`tools/loadtest/wr/`) |

`pnpm dev` và `pnpm full:up` dùng chung các cổng host (:8080, :5432, :6379, :3000, :4020, :9000, :8090). Không chạy hai lệnh này cùng lúc.

## Spec, plan, nhật ký

- **Spec:** `docs/superpowers/specs/dticket/01..07-*.md`. File 07 (`07-checkout-go.md`) là bản hiện thực checkout trên Go.
- **Plan checkout:** `docs/superpowers/plans/2026-11-25-checkout-and-event-admin.md`, gồm 12 task, GO-API-20 đến GO-API-31.
- **Nhật ký thực thi:** `.superpowers/sdd/2026-11-25-checkout-and-event-admin/progress.md`. Đây là thư mục bị git-ignore. Trong đó có các quyết định, các điểm nhỏ để lại, brief và báo cáo của từng task.
- **Các plan cũ hơn:** `docs/superpowers/plans/2026-11-15..18-*.md` (phòng chờ, port Go).

## Trạng thái (27/11/2026)

Đã xong và đã qua review, gồm cả review chung toàn nhánh:

- schema checkout
- job queue trên Postgres và outbox
- chống bán vượt vé GA và bucket
- tranh chấp ghế (`SKIP LOCKED`, chọn ghế tốt nhất, import sơ đồ ghế bằng JSON)
- đổi sức chứa khi chia bucket
- Idempotency-Key
- đơn hàng: tạo, xem, huỷ, hết hạn
- thanh toán VNPay, MoMo, Mock với `Apply` chỉ ghi nhận đúng một lần
- hoàn tiền tự động
- đối soát hằng ngày
- xử lý đơn khi admin huỷ suất hoặc sự kiện
- đổi slug kèm 301
- upload ảnh cover qua presign và CDN
- chống bot ở checkout
- web checkout có chọn ghế và trang kết quả thanh toán

Đang làm hoặc còn treo:

- **Đổi kho S3 dev từ MinIO sang SeaweedFS** (`chrislusf/seaweedfs:3.97`, khoá digest), do một agent khác làm. Thiết kế mới tách hai bucket: upload private và media đọc công khai. Lúc viết tài liệu này, phần thay đổi chưa được commit. Xem brief `.superpowers/sdd/.../s3swap-brief.md`.
- **Chưa từng chạy với stack thật:** e2e checkout, backoffice, CDN, chaos CH-16..18, k6 checkout. Các test int dùng kho S3 thật sẽ chạy được sau khi đổi sang SeaweedFS. Xem [testing.md](testing.md).
- **Điều kiện trước khi bật thanh toán thật:** xem [operations.md](operations.md#điều-kiện-go-live).
- **Nhánh chưa merge.** Chưa chốt merge vào `main`, tạo PR, hay giữ nguyên nhánh.
