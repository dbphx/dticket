# Triển khai scale được: dev 1 node (open source), prod GCP managed

Ngày: 2026-12-03. Trạng thái: **đã triển khai (code + manifest), GO-API-110…122**: PgBouncer (`infra/pgbouncer`), `search_path` theo role (migration 00030), heartbeat replica commerce (`commerce/00005`), Redis TLS + mật khẩu, Kafka TLS + SASL, overlay `dev`, `dev-hpa`, `prod-gcp` (HPA đúng bảng dưới, `overlays/prod-gcp/hpa.yaml`). Hạ tầng GCP thật chưa dựng (manifest còn placeholder; runbook `ops/runbooks/gcp-setup.md`). Ghi 2026-12-06; hệ thống hiện tại: [`docs/system/`](../../system/README.md).

## Ý định

Cùng một bộ code và một bộ manifest chạy ở hai nơi:

- **Dev:** mọi thứ một bản, toàn open source, chạy trên một máy (docker compose).
- **Prod:** GCP. Chỉ đổi cấu hình là scale được: HPA thêm replica, Postgres và Redis có bản dự phòng tự failover, kết nối Postgres đi qua pooler.

Lý do: trước go-live, Postgres và Redis đang là điểm chết duy nhất, mọi Deployment cố định 2 replica, chưa có HPA. Đỉnh mở bán (~10^5 người trong hàng chờ) cần thêm replica theo tải mà không phải sửa code.

## Mục tiêu

1. Dev mặc định chạy 1 replica mỗi service, mọi phụ thuộc là open source chạy local. Giữ được chế độ 2 replica cho chaos (CH-16, CH-20).
2. Prod trên GCP: GKE, Cloud SQL Postgres HA, Memorystore Redis HA, Managed Service for Apache Kafka, GCS + Cloud CDN.
3. Service không giữ trạng thái scale bằng HPA mà không cần cấu hình tay theo số replica.
4. Code chạy đúng sau pooler Postgres ở chế độ transaction, và qua được một lần failover Postgres / Redis.
5. Dev đi qua đúng những đường prod đi (pooler, TLS khi bật), để lỗi lộ ra ở dev.

## Không làm (lần này)

- Tạo hạ tầng GCP bằng Terraform (xem "Phạm vi phần GCP").
- Read replica Postgres cho truy vấn đọc.
- Redis Cluster (chia hàng chờ theo sự kiện). Key `wr:{qid}:…` đã sẵn hash tag, để sau.
- Đo tải trên staging (k6) và chọn số `maxActive`: cần staging trước.
- VNPay/MoMo sandbox, RBAC staff, OTP provider.

## Điều không được xảy ra

- Code có nhánh `if prod` riêng: khác biệt giữa dev và prod chỉ nằm ở cấu hình.
- Chạy test phải có tài khoản GCP.
- Scale làm sai tồn kho, sinh vé trùng, hay cho vào quá `maxActive`.
- Sửa làm mất dữ liệu dev của người dùng: không `down -v`.

## Cách đã cân nhắc

| Cách | Prod | Đổi lại |
|---|---|---|
| **A. Managed hoàn toàn (đã chọn)** | Cloud SQL Enterprise Plus HA + managed connection pooling, Memorystore Standard, Managed Kafka, GCS | đắt nhất; ít việc vận hành nhất |
| B. Tự dựng trong GKE | CloudNativePG + PgBouncer, Redis Sentinel, Strimzi | rẻ nhất; tự vận hành cả ba; phải đổi client Redis sang Sentinel |
| C. Lai | Cloud SQL + Memorystore managed, Kafka tự dựng | tiết kiệm phí Managed Kafka; tự vận hành Kafka |

Người dùng chọn GCP và cho dev dựng bằng open source. Chọn A cho prod vì dữ liệu tiền và vé nên để GCP lo HA. Dev dùng bản open source tương đương của từng dịch vụ.

## Hai môi trường

| Thành phần | Dev (compose, 1 node) | Prod (GCP) |
|---|---|---|
| Postgres | `postgres:16-alpine` (đang có) | Cloud SQL for PostgreSQL 16, Enterprise Plus, HA theo vùng (regional), private IP |
| Pooler | PgBouncer chế độ transaction (mới, tự build từ `alpine`) | Managed Connection Pooling của Cloud SQL, `pool_mode=transaction` |
| Redis | `redis:7-alpine` (đang có) | Memorystore for Redis Standard tier (bản sao + tự failover, giữ nguyên endpoint), AUTH + TLS |
| Kafka | `apache/kafka` KRaft 1 broker (đang có) | Managed Service for Apache Kafka, SASL PLAIN + TLS |
| Ảnh / file | SeaweedFS + nginx CDN giả (đang có) | GCS qua API tương thích S3 (khoá HMAC) + Cloud CDN |
| Gateway | nginx `web` (đang có) | cùng image nginx chạy làm Deployment ×N sau Google Cloud Load Balancer (Gateway API) + Cloud Armor |
| Secret | `.env.local` | Secret Manager đồng bộ vào k8s Secret |
| Service Go | compose, 1 replica mỗi service | GKE, overlay `prod-gcp` (HPA, PDB, resources thật) |

Giữ nginx làm gateway trong cluster (không thay bằng Ingress của GCP) vì bảng route đã có test (`tools/gateway/routes.test.mjs`) và cache 1 giây cho `/wr/v1/status` đang nằm ở nginx.

## Thay đổi trong code

### 1. Đếm replica commerce đang sống (thay `API_TASK_COUNT` cố định)

Khi Redis chết, mỗi replica commerce lấy `holdRate / ApiTaskCount` (`internal/guard/valve.go:39`). Với HPA số replica thay đổi liên tục nên con số cố định sai.

- Mỗi replica commerce ghi heartbeat vào Postgres (bảng mới trong schema `commerce`: id instance, thời điểm thấy gần nhất), mỗi 5 giây.
- Guard đếm số instance có heartbeat trong 15 giây gần nhất, cache ngắn, tối thiểu 1.
- Không đọc được Postgres thì dùng `API_TASK_COUNT` (giữ biến này làm giá trị dự phòng, mặc định 1).
- Dọn dòng cũ trong job dọn dẹp sẵn có.

Đổi lại: replica mới lên chậm vài giây mới được tính, nên lúc scale lên tổng tốc độ có thể vượt `holdRate` trong vài giây (chỉ khi Redis đang chết).

### 2. Postgres sau pooler (chế độ transaction)

- **Prepared statement:** giữ chế độ mặc định của pgx (cache prepared statement). Pooler bật hỗ trợ prepared statement ở chế độ transaction: PgBouncer `max_prepared_statements=200`, Cloud SQL managed pooling cờ `max_prepared_statements` tương ứng. Không dùng `default_query_exec_mode=exec` vì chế độ đó làm mất kiểu tham số (`jsonb` từ `map[string]any` lỗi `unknown type (OID 0)`). Dev và prod đều đi qua pooler.
- **search_path:** đang truyền bằng tham số khởi động trong DSN; pooler ở chế độ transaction không đảm bảo giữ tham số này. Chuyển sang `ALTER ROLE svc_<schema> SET search_path = <schema>` (migration), và kiểm lúc khởi động bằng `SHOW search_path` thay vì đọc DSN. Giữ nguyên luật "khác schema của mình thì từ chối khởi động".
- **Khoá ngừng bán của catalog** (`pg_try_advisory_lock` theo phiên, `internal/catalogadmin/salestate.go:211`): pool khoá riêng (`lockPool`) nối thẳng Postgres, không qua pooler (DSN riêng, ví dụ `CATALOG_SALE_LOCK_DATABASE_URL`).
- **Migration** (`cmd/migrate`) luôn nối thẳng Postgres.
- Các advisory lock khác chỉ sống trong transaction (`pg_advisory_xact_lock`), `SET LOCAL` trong tx: chạy được sau pooler, không đổi.
- Không có `LISTEN`/`NOTIFY`, không `SET` cấp phiên.

### 3. Failover Postgres

- DSN thêm `target_session_attrs=read-write` để không bao giờ dùng nhầm bản chỉ đọc.
- Transaction đang chạy lúc failover thì lỗi. Client retry an toàn nhờ idempotency key; job và lease tự chạy lại. Không thêm retry trong code.
- `/readyz` vẫn đỏ khi mất Postgres (như hiện nay); runbook ghi rõ khoảng 60–120 giây gateway trả 503.

### 4. Redis TLS + AUTH

- Hỗ trợ `rediss://` và một biến chứa CA (ví dụ `REDIS_CA_FILE`) cho mọi chỗ tạo client Redis: `internal/platform/redis.go` (`NewRedis`, `NewRedisNoRetry`), `newGuardRedis` trong `internal/commerce/app/app.go`, và các chỗ còn lại gọi `redis.ParseURL` (khoảng 22 vị trí, gom về `platform`).
- Không đổi loại client: Memorystore giữ nguyên endpoint khi failover. Hành vi khi Redis chết (guard đọc PG, rate limit fail-open, đăng nhập mật khẩu fail-closed) giữ nguyên.

### 5. Kafka SASL + TLS

- `internal/platform/kafkax` (producer, consumer, admin) và `cmd/kafkatopics` thêm TLS và SASL PLAIN theo cấu hình (franz-go có sẵn).
- Prod dùng **SASL PLAIN qua TLS**, cùng cơ chế với dev: username = email service account, password = khoá service account (base64), lưu ở Secret Manager. Không dùng OAUTHBEARER vì client không phải Java phải chạy thêm một server xác thực cục bộ ([tài liệu GCP](https://docs.cloud.google.com/managed-service-for-apache-kafka/docs/authn-types-kafka)). Đổi lại: phải quản lý và xoay vòng khoá service account.
- `kafkatopics ensure -env production` giữ RF 3, `min.insync.replicas=2`.

### 6. Ảnh trên GCS

- Không đổi code nếu minio-go chạy được với GCS qua API tương thích S3: `S3_ENDPOINT=storage.googleapis.com`, khoá HMAC.
- Phải kiểm bằng một test thật trước khi chốt: presigned PUT có giới hạn kích thước, `ETag`, xoá, đọc. Không chạy được thì thêm một store GCS riêng sau interface `media.Store` (`internal/media/store.go`).
- CORS trên bucket upload đặt ở GCS.

## Dev: compose 1 node, gần prod nhất có thể

Người dùng yêu cầu dev gần mô hình prod nhất có thể. Nguyên tắc: **mỗi đường kết nối ở prod có một đường tương đương ở dev**, cùng code, cùng loại cấu hình; chỉ khác là mỗi thứ một bản và là open source.

| Đường | Prod | Dev |
|---|---|---|
| App → Postgres | qua managed pooling (transaction, `max_prepared_statements` > 0), `target_session_attrs=read-write`, role `svc_*` có `search_path` | qua **PgBouncer** chế độ transaction, cùng tham số DSN, cùng role |
| Migrate, khoá ngừng bán → Postgres | nối thẳng | nối thẳng |
| App → Redis | `rediss://` + AUTH + CA | Redis bật **TLS + `requirepass`**, CA tự ký sinh bởi `keys` (cùng nơi sinh khoá JWT) |
| App → Kafka | TLS + SASL PLAIN (khoá service account) | Kafka bật **TLS + SASL PLAIN** (user dev) |
| App → kho ảnh | GCS qua API S3 + HMAC | SeaweedFS qua API S3 + access key |
| Người dùng → gateway | GCLB → nginx (`X-Forwarded-For`, `real_ip`) | nginx `web`, cùng cấu hình `real_ip` (tin dải mạng compose) |
| Secret | Secret Manager → biến môi trường | `.env.local` → biến môi trường |
| Số replica | HPA, tối thiểu 2 | 1; chế độ 2 replica cho chaos |

- Mặc định 1 replica cho commerce, queue-http, queue-controller (hiện là 2).
- Chế độ 2 replica giữ cho chaos (CH-16, CH-20) bằng một file compose override, được `pnpm e2e:chaos` dùng.
- PgBouncer: image tự build `FROM alpine` + `apk add pgbouncer` (chỉ base image chính thức), một pool cho mỗi role `svc_*`.
- Đường "không TLS, không xác thực" vẫn giữ trong code cho test đơn vị và `pnpm dev` (tiến trình chạy trên máy), nhưng compose `full` dùng TLS + xác thực như prod.
- Manifest k8s: `overlays/dev` chạy được trên cluster local (kind) để thử đúng manifest prod ở mức 1 replica; không phải đường dev hằng ngày, không bắt buộc trong test tự động.
- Không thay đổi volume: `pnpm full:up` sau khi đổi vẫn giữ dữ liệu dev. Bật TLS / AUTH cho Redis và Kafka không cần xoá dữ liệu.

## k8s

- `deploy/k8s/base` giữ nguyên vai trò, bỏ số replica cố định khỏi base (overlay quyết định).
- `overlays/dev`: 1 replica mỗi Deployment, không HPA (cho cluster local nếu cần).
- `overlays/prod-gcp`:
  - HPA (CPU, tối thiểu 2): gateway nginx, queue-http, commerce, identity, catalog.
  - ticketing, notification: HPA tối đa 6. (Ghi 2026-12-06: notification đọc `dticket.ticketing.ticket.v1` = 6 partition ở prod; ticketing đọc `dticket.commerce.order.v1` = 12 partition ở prod (`kafkax/topics.go`), nên có thể nâng tới 12; manifest vẫn để 6.)
  - queue-controller: cố định 2 (một leader).
  - PDB `minAvailable: 1`, trải pod theo zone.
  - `resources` đặt giá trị khởi đầu, ghi rõ là phải chỉnh sau k6 staging.
  - ServiceAccount gắn Workload Identity (đọc Secret Manager).
  - Gateway API cho Google Cloud Load Balancer, chính sách Cloud Armor.
- `pnpm k8s:validate` kiểm cả hai overlay; thêm luật cho HPA.

## Bất biến khi scale: không bán vượt, không thu tiền / hoàn tiền / phát vé hai lần

Người dùng yêu cầu: scale bao nhiêu replica cũng không được bán vượt, thu hai lần, hoàn hai lần. Các bảo vệ đã có, không phụ thuộc số replica vì nằm trong Postgres:

| Rủi ro | Bảo vệ đang có |
|---|---|
| Bán vượt | CHECK `held + sold ≤ capacity` (cả bucket), `UPDATE … WHERE` có điều kiện, ghế `FOR UPDATE SKIP LOCKED`; kiểm I1–I6 mỗi giờ |
| Tạo đơn hai lần | `Idempotency-Key`, `orderId = UUIDv5(customer ‖ key)`, một hold ACTIVE mỗi (khách, suất) |
| IPN / query áp hai lần | `payment_attempt UNIQUE (provider, provider_ref)` và `(provider, provider_txn_id)`; chuyển trạng thái `WHERE status = ANY(from)` |
| Trả tiền hai lần cho một đơn | lần thứ hai thành sự cố `DUPLICATE_PAYMENT` + hoàn tiền tự động |
| Hoàn tiền hai lần | `refund_auto_uq (payment_attempt_id, kind)`, `requestId` sinh một lần, hỏi cổng trước khi gọi lại, rào `attempt_count` |
| Phát vé hai lần | `ticket_order_item_live` (một vé sống mỗi order item), inbox dedupe theo `dt-event-id` |
| Job / tác vụ định kỳ chạy hai nơi | `FOR UPDATE SKIP LOCKED`, `dedupe_key`, lease `periodic_lease` |
| Mail vé | `email_message UNIQUE (order_id)`; **ít nhất một lần**: chết giữa lúc SMTP nhận và lúc ghi `SENT` thì có thể gửi hai lần (đã biết, chấp nhận) |

Design này thêm những thứ để giữ các bảo vệ trên khi scale:

- Không code nào dựa vào trạng thái phiên Postgres khi đi qua pooler (mục 2 ở trên); có test chạy qua PgBouncer.
- Pod bị HPA thu hồi giữa request: transaction chưa commit thì rollback, client retry bằng cùng `Idempotency-Key`. Giữ drain 15 s và `terminationGracePeriodSeconds: 30`.
- **Bài test scale mới** (chạy trên compose, chế độ nhiều replica, qua PgBouncer), bắt buộc xanh trước khi xong dự án:
  1. commerce ×3: k6 mở bán, số người mua lớn hơn số vé; sau đó `invariants.sql` (I1–I6) và kiểm tiền M1–M3 không vi phạm, số vé bán = sức chứa.
  2. Cùng một IPN thành công gửi đồng thời nhiều lần tới các replica khác nhau: đúng một lần `PAID`, đúng một `order.paid`, đúng một bộ vé.
  3. Cùng một `Idempotency-Key` gửi đồng thời tới các replica: đúng một đơn.
  4. Giết một replica commerce giữa lúc thanh toán / hoàn tiền: không đơn nào PAID hai lần, không refund nào gọi cổng hai lần.

## Dev tự scale và giả lập người dùng (người dùng duyệt 2026-12-03, kể cả bật Kubernetes của OrbStack)

Mục tiêu: ngay ở dev, thấy HPA thật tự thêm / bớt pod dưới tải giả lập, và dữ liệu vẫn đúng trong lúc scale.

- **Nơi chạy:** Kubernetes có sẵn của OrbStack (k3s; kéo image hệ thống của k3s, người dùng đã đồng ý). Service Go chạy bằng overlay `dev-hpa` (dựa trên base, giống prod-gcp nhưng nhỏ): gateway HPA 1–3, queue-http 1–4, commerce 1–4, identity / catalog / ticketing / notification 1–2, queue-controller ×1. Postgres, PgBouncer, Redis, Kafka vẫn chạy bằng compose; pod nối tới chúng qua mạng host của OrbStack.
- **Image service:** dùng image `dticket-*:local` đã build bằng compose (OrbStack k8s dùng chung image của Docker), không cần registry.
- **Giả lập người dùng:** kịch bản k6 đi trọn hành trình người mua (xem trang sự kiện, đăng nhập dev, xếp hàng, redeem, giữ chỗ, trả tiền mock, xem vé), tăng tải theo bậc 100 → 1000 → 3000 người ảo, giữ mỗi bậc vài phút rồi hạ. Dùng image `grafana/k6:0.54.0` đã có trên máy.
- **Một lượt chạy** (`pnpm dev:autoscale`): dựng overlay, chạy k6, ghi số pod theo thời gian, cuối lượt chạy `invariants.mjs`. Thành công khi commerce và queue-http đạt > 1 pod lúc tải cao và về lại 1 sau khi hạ tải; không vi phạm bất biến; không đơn nào PAID hai lần.
- **Giới hạn:** một máy nên thêm pod không thêm CPU thật; chỉ chứng minh HPA và tính đúng dữ liệu. Tốc độ thật đo trên staging GCP.

## Kiểm thử

- Unit: đếm heartbeat (có, hết hạn, PG lỗi → dùng dự phòng); kiểm `search_path` bằng `SHOW`; cấu hình TLS/SASL cho Redis và Kafka.
- Integration: chạy test PG hiện có qua PgBouncer chế độ transaction.
- E2E và chaos chạy trên compose: mặc định 1 replica, chaos dùng chế độ 2 replica.
- Một bài kiểm GCS thật (thủ công, có tài khoản) cho media; không thuộc test tự động.

## Quyết định bổ sung (người viết design tự chốt, người dùng có thể sửa)

- **Khi Memorystore failover mất dữ liệu ghi gần nhất** (replication bất đồng bộ): chấp nhận phòng chờ có thể cho vào quá `maxActive` hoặc mất vài lượt xếp hàng trong thời gian ngắn, rồi tự khôi phục bằng cơ chế sẵn có (controller khôi phục sau sự cố, đối chiếu Redis → PG mỗi 5 s, danh sách thu hồi trong PG). **Tồn kho, vé, tiền luôn đúng** vì nằm ở Postgres. Không thêm logic đối soát mới; viết runbook. Không thêm test failover Redis tự động trên compose.
- **HPA tối đa khởi đầu:** gateway 6, queue-http 10, commerce 10, identity 6, catalog 6, ticketing 6, notification 6. Pool pgx mỗi pod giữ như hiện nay (`operations.md` mục Kết nối Postgres). Managed pooling tách số kết nối client khỏi số kết nối thật; kết nối thật đặt theo từng role, khởi đầu 50 mỗi role `svc_*`. Ghi công thức (pool mỗi pod × HPA tối đa ≤ giới hạn client của pooler) vào `operations.md`. Chỉnh lại sau k6 staging.
- **IP thật sau Google Cloud Load Balancer:** nginx gateway dùng `real_ip_header X-Forwarded-For`, `real_ip_recursive on`, tin dải IP của GCLB (`35.191.0.0/16`, `130.211.0.0/22`), để rate limit theo IP (ví dụ `/v1/checkin/enroll`) vẫn đúng. Hệ thống không dùng WebSocket/SSE (trang chờ hỏi trạng thái định kỳ), nên timeout backend mặc định là đủ.
- **Thứ tự rollout:** migration chạy trước (thêm `ALTER ROLE … SET search_path`, bảng heartbeat; chỉ thêm, không xoá), rồi mới thay binary. DSN vẫn được phép mang `search_path` trong cùng bản phát hành; kiểm `SHOW search_path` đúng ở cả binary cũ lẫn mới. Migration chạy được trên DB dev đang có dữ liệu.
- **Vùng GCP:** `asia-southeast1` (Singapore), gần Việt Nam và có đủ Cloud SQL, Memorystore, Managed Kafka. Managed Kafka trải 3 zone nên đạt RF 3, `min.insync.replicas=2`.
- **Tên miền, chứng chỉ, origin CORS của prod:** để giá trị giữ chỗ trong overlay, điền khi có tên miền.

## Để người làm tự quyết

- Tên bảng, cột heartbeat; chu kỳ chính xác trong khoảng đã nêu.
- Tên biến môi trường mới, miễn ghi vào `docs/system/operations.md` và `.env.example`.
- Cách đồng bộ Secret Manager → k8s (External Secrets hay add-on Secret Manager của GKE).
- Giá trị `resources` khởi đầu.

## Phạm vi phần GCP

Chưa có tài khoản GCP để chạy thử, nên phần prod giao: overlay `prod-gcp` qua `pnpm k8s:validate`, code và cấu hình sẵn sàng, và runbook dựng hạ tầng từng bước bằng `gcloud` (`ops/runbooks/gcp-setup.md`): project, VPC, GKE (Autopilot), Cloud SQL, Memorystore, Managed Kafka, GCS + Cloud CDN, Secret Manager, Workload Identity. Terraform là dự án sau.
