# Runbook: dựng dticket trên GCP

Dựng từng bước hạ tầng prod ở `asia-southeast1` (Singapore) bằng `gcloud`, rồi `kubectl apply -k deploy/k8s/overlays/prod-gcp`. Thiết kế: [spec scalable-deploy](../../docs/superpowers/specs/2026-12-03-scalable-deploy-gcp-design.md). Manifest, Secret và quy tắc workload: [deploy/k8s/README.md](../../deploy/k8s/README.md). Biến môi trường, công thức kết nối, deploy: [operations.md](../../docs/system/operations.md). Terraform là việc sau.

## Chưa kiểm trên GCP thật (đọc trước)

Runbook này viết khi **chưa có tài khoản GCP để chạy thử**. Phần code và manifest đã kiểm trên compose và `pnpm k8s:validate`; các lệnh `gcloud` dưới đây chưa được chạy. Làm theo, và khi một lệnh lỗi thì sửa runbook ngay.

- **Presigned PUT lên GCS qua minio-go chưa kiểm.** Kế hoạch là dùng API tương thích S3 của GCS (`S3_ENDPOINT=storage.googleapis.com`, khoá HMAC) mà không đổi code. Phải thử thật trước khi chốt: presigned PUT có giới hạn kích thước, `ETag` trả về, xoá, đọc; giá trị `S3_REGION` mà GCS chấp nhận khi ký. Không chạy được thì thêm một store GCS riêng sau interface `media.Store` (`backend/internal/media/store.go`). Cách thử: mục [7](#7-gcs-và-cloud-cdn).
- **Tên cờ của Cloud SQL managed connection pooling** (`--enable-connection-pooling`, `pool_mode`, `max_prepared_statements`) và tên tier Enterprise Plus đổi theo phiên bản gcloud: chạy `gcloud sql instances patch --help` / `gcloud beta sql instances create --help` và đối chiếu. Hai giá trị bắt buộc không đổi: `pool_mode=transaction`, `max_prepared_statements` > 0.
- **Gateway API trên Autopilot** (`gke-l7-global-external-managed`, `GCPBackendPolicy`, `HealthCheckPolicy`) và tên CRD của Managed Kafka / Memorystore chưa kiểm cùng nhau.
- Thời gian failover thật của Cloud SQL, Memorystore và việc dịch vụ hồi phục thế nào chưa đo: mục [12](#12-thử-failover) là bài đo đầu tiên.
- Hoàn tiền gọi lại sau khi pod chết không gọi cổng thanh toán hai lần: mock dev không chứng minh được (mock giữ trạng thái hoàn tiền theo từng tiến trình), phải kiểm trên sandbox: mục [11](#11-kiểm-sau-khi-dựng).

## 1. Project và API

```bash
export PROJECT_ID=dticket-prod            # đổi thành project thật
export REGION=asia-southeast1
export NET=dticket-vpc
export SUBNET=dticket-subnet

gcloud projects create "$PROJECT_ID" --set-as-default      # hoặc dùng project có sẵn, gắn billing
gcloud config set project "$PROJECT_ID"
gcloud config set compute/region "$REGION"

gcloud services enable \
  compute.googleapis.com container.googleapis.com servicenetworking.googleapis.com \
  sqladmin.googleapis.com redis.googleapis.com managedkafka.googleapis.com \
  secretmanager.googleapis.com artifactregistry.googleapis.com iam.googleapis.com \
  iamcredentials.googleapis.com storage.googleapis.com certificatemanager.googleapis.com
```

Artifact Registry và image (một image mỗi binary, `backend/Dockerfile --build-arg BIN=…`; queue-http và queue-controller dùng chung `queue`):

```bash
gcloud artifacts repositories create dticket --repository-format=docker --location="$REGION"
gcloud auth configure-docker "$REGION-docker.pkg.dev"
export REG="$REGION-docker.pkg.dev/$PROJECT_ID/dticket"
export TAG=$(git rev-parse --short HEAD)

for BIN in identity catalog commerce ticketing notification queue migrate kafkatopics; do
  docker build --platform linux/amd64 -f backend/Dockerfile --build-arg BIN=$BIN -t "$REG/$BIN:$TAG" . && docker push "$REG/$BIN:$TAG"
done
```

Image `web` của prod build bằng `apps/web/Dockerfile` với `BUILD_MODE=prod` (`pnpm pages:build:prod`; mặc định `dev` là image của compose, **không bao giờ** đẩy lên). Build tự dừng nếu thiếu `VITE_PAYMENT_METHODS` hoặc có `MOCK`, thiếu `VITE_TURNSTILE_SITE_KEY` hoặc là khoá thử nghiệm của Cloudflare, rồi quét `dist/` và dừng nếu còn dấu vết dev (`__dtScan`, hand-off `#token=`, `MOCK`, khoá thử nghiệm, `localhost`, source map; `tools/web/prod-build.mjs`):

```bash
docker build --platform linux/amd64 -f apps/web/Dockerfile --build-arg BUILD_MODE=prod \
  --build-arg VITE_PAYMENT_METHODS=VNPAY,MOMO --build-arg VITE_TURNSTILE_SITE_KEY="$TURNSTILE_SITE_KEY" \
  -t "$REG/web:$TAG" . && docker push "$REG/web:$TAG"
```

`VITE_PAYMENT_HOSTS` (nếu host thanh toán khác mặc định) và `VITE_PUBLIC_WEB_URL` (link "Xem trang công khai" của backoffice, `https://…`) là build arg tuỳ chọn. nginx của image prod là `infra/compose/nginx.conf` + `infra/compose/nginx-mode/prod/` (chỉ :80 và :8081; đóng `/v1/payments/mock*`, mọi kiểu chữ, ở edge); facade dev `:4020` / `:3000` (`nginx-mode/dev/`) chỉ có trong `BUILD_MODE=dev`. Bước cuối của build chạy `dticket-nginx-check` (`infra/compose/nginx-check.sh`): render template, đòi `nginx -T` chạy được, và với prod dừng nếu cổng listen khác đúng `80 8081`, có location `/dev/`, thiếu chặn mock hay CSP còn origin local / http.

Container prod **không khởi động** nếu `ADMIN_MEDIA_ORIGIN` (img-src của CSP backoffice, origin CDN media = `MEDIA_PUBLIC_BASE_URL`) và `ADMIN_UPLOAD_ORIGIN` (connect-src, origin của URL upload presigned = `S3_PUBLIC_ENDPOINT`) không phải origin `https://` thật (mặc định trong image là `http://localhost` của compose). Overlay prod-gcp đặt hai biến này trong ConfigMap `dticket-web` (`config.yaml`; `media.example.invalid` là placeholder). Kiểm image vừa đẩy (phải in `ok`; chạy với image dev thì báo listener :3000 / :4020 và thoát 1):

```bash
docker run --rm --entrypoint dticket-nginx-check \
  -e ADMIN_MEDIA_ORIGIN=https://media.DOMAIN -e ADMIN_UPLOAD_ORIGIN=https://storage.googleapis.com \
  "$REG/web:$TAG" prod
```

Xem mục [13](#13-danh-sách-go-live) trước khi đẩy `web`.

## 2. VPC và Private Service Access

Cloud SQL, Memorystore và Managed Kafka đều dùng IP riêng trong VPC.

```bash
gcloud compute networks create "$NET" --subnet-mode=custom
gcloud compute networks subnets create "$SUBNET" --network="$NET" --region="$REGION" \
  --range=10.10.0.0/20 --enable-private-ip-google-access

# Private Service Access cho Cloud SQL và Memorystore
gcloud compute addresses create google-managed-services-"$NET" --global \
  --purpose=VPC_PEERING --prefix-length=16 --network="$NET"
gcloud services vpc-peerings connect --service=servicenetworking.googleapis.com \
  --ranges=google-managed-services-"$NET" --network="$NET"

# egress ra internet (cổng thanh toán, SMTP) từ node riêng tư
gcloud compute routers create dticket-router --network="$NET" --region="$REGION"
gcloud compute addresses create dticket-egress-ip --region="$REGION"      # IP cố định để cổng thanh toán allowlist
gcloud compute routers nats create dticket-nat --router=dticket-router --region="$REGION" \
  --nat-external-ip-pool=dticket-egress-ip --nat-all-subnet-ip-ranges
```

## 3. GKE Autopilot

```bash
gcloud container clusters create-auto dticket --region="$REGION" \
  --network="$NET" --subnetwork="$SUBNET" --enable-private-nodes \
  --release-channel=regular
gcloud container clusters get-credentials dticket --region="$REGION"

kubectl get gatewayclass          # phải có gke-l7-global-external-managed (Gateway API bật sẵn trên Autopilot)
```

Autopilot bật sẵn Workload Identity và chọn node theo `resources` của pod; `topology.yaml` của overlay rải pod theo zone. Cập nhật `resources` placeholder của base sau các lần chạy k6 trên staging.

## 4. Cloud SQL Postgres 16: ba instance (Enterprise Plus, HA) và pooler

Dựng **mới hoàn toàn**: prod chưa có dữ liệu, ba instance tạo rỗng ở đây và `cmd/migrate` tạo database. Nếu sau này đã có prod đang chạy trên một instance `dticket` duy nhất thì tách theo spec `docs/superpowers/specs/2026-12-09-db-per-service-design.md` §6.2 (không phải runbook này).

Mỗi dịch vụ một database cùng tên (§1 của spec); IP ở bên dưới là placeholder `A_IP`, `B_IP`, `C_IP`:

| Instance | Tên | Tier khởi đầu | Database |
|---|---|---|---|
| A | `dticket-pg-commerce` | `db-perf-optimized-N-8` | `commerce` |
| B | `dticket-pg-wrcat` | `db-perf-optimized-N-4` | `waitingroom`, `catalog` (+ sale lock nối thẳng) |
| C | `dticket-pg-core` | `db-perf-optimized-N-2` | `identity`, `ticketing`, `notification`; pha Ory: `kratos_customer`, `kratos_staff` |

```bash
for I in commerce:N-8 wrcat:N-4 core:N-2; do
  gcloud sql instances create "dticket-pg-${I%%:*}" \
    --database-version=POSTGRES_16 --edition=ENTERPRISE_PLUS --tier="db-perf-optimized-${I##*:}" \
    --region="$REGION" --availability-type=REGIONAL \
    --network="projects/$PROJECT_ID/global/networks/$NET" --no-assign-ip \
    --enable-point-in-time-recovery --backup-start-time=19:00 \
    --database-flags=max_connections=300,log_min_duration_statement=500
done
# KHÔNG gcloud sql databases create: -create-databases (mục 4.3) tạo database, role và ACL
export A_IP=$(gcloud sql instances describe dticket-pg-commerce --format='value(ipAddresses[0].ipAddress)')
export B_IP=$(gcloud sql instances describe dticket-pg-wrcat --format='value(ipAddresses[0].ipAddress)')
export C_IP=$(gcloud sql instances describe dticket-pg-core --format='value(ipAddresses[0].ipAddress)')
```

`max_connections=300` cho cả ba (C đặt 300 ngay từ đầu để pha Ory khỏi phải khởi động lại instance). Bật Query Insights, PITR (log 7 ngày, bản sao lưu 14 ngày) và cảnh báo theo spec §8 (CPU > 80 % 10 phút, kết nối > 80 % `max_connections`, đĩa > 80 %, chờ pooler > 1 s).

### 4.1 Managed connection pooling (bắt buộc: transaction + prepared statements), trên từng instance

```bash
for I in commerce wrcat core; do
  gcloud sql instances patch "dticket-pg-$I" --enable-connection-pooling \
    --connection-pooling-flags=pool_mode=transaction,max_prepared_statements=200
done
```

(Đối chiếu tên cờ như đã ghi ở đầu runbook.) Hai điều kiện, thiếu một là hỏng:
- **`pool_mode=transaction`**: kết nối thật được giữ theo từng transaction (đủ để HPA mở hàng trăm pod).
- **`max_prepared_statements` > 0** (dev dùng 200): pgx giữ cache prepared statement mặc định và **không** dùng `default_query_exec_mode=exec` (mất kiểu tham số `jsonb`, lỗi `unknown type (OID 0)`). Pooler không có tham số này thì lỗi `prepared statement "stmtcache_…" does not exist` rải rác dưới tải.

Ngân sách kết nối (spec §4.3; phía client = pool mỗi pod × HPA tối đa). Nếu cờ pooler có giới hạn kết nối thật theo role (`max_db_connections` hoặc tương đương) thì đặt theo cột giữa; `max_client_conn` ≥ tổng client; hàng đợi phía pooler ngắn (`query_wait_timeout` ≈ 10 s nếu có) để client đang chờ lỗi nhanh và nhận 503 thay vì treo:

| Instance | Client (pod × HPA max) | Kết nối thật qua pooler, mỗi role | Nối thẳng | Còn lại |
|---|---|---|---|---|
| A | commerce 20 × 10 = 200 | `svc_commerce` 150 | migrate/công cụ 10 | superuser 3, ~137 dự phòng |
| B | queue-http 25 × 10 + queue-controller 10 × 2 + catalog 14 × 6 = 354 | `svc_waitingroom` 100, `svc_catalog` 60 | sale lock 4 × 6 = 24, migrate/công cụ 10 | ~100 |
| C | identity 10 × 6 + ticketing 8 × 6 + notification 8 × 6 = 156 | `svc_identity` 50, `svc_ticketing` 40, `svc_notification` 25 | migrate/công cụ 10; Ory Kratos 79 từ pha Ory | ~95 |

Ghi lại giá trị đã đặt và chỉnh sau k6 staging.

### 4.2 User owner và role `svc_*`

Mỗi instance có **một user owner `dticket`** (mật khẩu riêng từng instance, lưu Secret Manager, mục 8). Đó là role chạy `cmd/migrate` trên instance đó, nối **thẳng** `:5432` (không qua pooler); dịch vụ chạy bằng `svc_<db>` qua pooler `:6432`.

```bash
# mật khẩu sinh bằng hex: vào thẳng userinfo của DSN (OWN, DSN) nên không được có `/`, `+`, `=` như base64
# SAVE <tên secret>: tạo secret, hoặc thêm phiên bản nếu đã có (chạy lại sau lỗi giữa chừng không vỡ); giá trị đọc từ stdin
SAVE() { if gcloud secrets describe "$1" >/dev/null 2>&1 </dev/null; then gcloud secrets versions add "$1" --data-file=-; else gcloud secrets create "$1" --data-file=-; fi; }
PW_OWNER_A=$(openssl rand -hex 24)
PW_OWNER_B=$(openssl rand -hex 24)
PW_OWNER_C=$(openssl rand -hex 24)
printf %s "$PW_OWNER_A" | SAVE dticket-pg-owner-a
printf %s "$PW_OWNER_B" | SAVE dticket-pg-owner-b
printf %s "$PW_OWNER_C" | SAVE dticket-pg-owner-c
gcloud sql users create dticket --instance=dticket-pg-commerce --password="$PW_OWNER_A"
gcloud sql users create dticket --instance=dticket-pg-wrcat    --password="$PW_OWNER_B"
gcloud sql users create dticket --instance=dticket-pg-core     --password="$PW_OWNER_C"
```
Giữ shell này tới hết mục 4.4. Mất biến thì đọc lại: `PW_OWNER_A=$(gcloud secrets versions access latest --secret=dticket-pg-owner-a)` (tương tự `-b`, `-c`). Chạy lại sau lỗi: `gcloud sql users create` báo user đã có thì dùng `gcloud sql users set-password dticket --instance=… --password="<mật khẩu đã lưu ở Secret Manager>"` (không sinh lại).

User tạo bằng `gcloud sql users create` thuộc `cloudsqlsuperuser` (có `CREATEROLE`), **không phải superuser thật**. Điều code thực sự làm (`backend/migrations/bootstrap.go`, các `00001_baseline.sql`):

1. `migrate -create-databases` kết nối bằng `<SVC>_OWNER_DATABASE_URL` nhưng sang database bảo trì `postgres` của instance đó. Với từng database của instance: nếu chưa có thì `CREATE DATABASE <db>` (owner là `dticket`); nếu đã có mà `pg_has_role(current_user, datdba, 'USAGE')` sai (owner là role khác mà `dticket` không phải thành viên) thì **dừng với lỗi**, vì `REVOKE`/`GRANT` của người không phải owner chỉ báo WARNING và không đổi gì.
2. Cũng ở bước này: `CREATE ROLE svc_<db> NOLOGIN` nếu chưa có (từ chối nếu role đó đang là SUPERUSER), `REVOKE CONNECT, TEMPORARY ON DATABASE <db> FROM PUBLIC`, `GRANT CONNECT … TO svc_<db>`, rồi kiểm lại ACL (PUBLIC không còn CONNECT/TEMPORARY, `svc_<db>` có CONNECT). Role chỉ tồn tại trên instance chứa database của nó.
3. Mỗi `00001_baseline.sql` chạy **bằng chính `dticket`** trong database của dịch vụ: tạo role nếu thiếu, **`ALTER ROLE svc_<db> SET search_path = <db>`** (dịch vụ lấy schema từ role vì pooler transaction không giữ `search_path` của DSN, và từ chối khởi động nếu `SHOW search_path` sai), `GRANT USAGE, CREATE ON SCHEMA`, `REVOKE ALL ON SCHEMA public FROM PUBLIC`.

Trên Cloud SQL (PG16) `ALTER ROLE … SET` cần người chạy có `CREATEROLE` **và** là người tạo role đó hoặc có `ADMIN OPTION` trên nó. Vì `-create-databases` do chính `dticket` chạy nên `dticket` là người tạo mọi role `svc_*` và tự có `ADMIN OPTION`: **không tạo role bằng tay, không dùng user khác để tạo**. Nếu role đã lỡ được tạo bằng user khác (vd. `postgres`): `GRANT svc_<db> TO dticket WITH ADMIN OPTION;` cho từng role (nếu database đã có owner khác thì `dticket` phải là thành viên của owner đó, `GRANT <owner> TO dticket`, nếu không `-create-databases` dừng như bước 1), nếu không baseline báo `permission denied to alter role`.

### 4.3 Migrate (nối thẳng, `cmd/migrate`)

Secret `dticket-migrate` gồm **sáu** `<SVC>_OWNER_DATABASE_URL` (không có `DATABASE_URL`: biến đó chọn chế độ legacy đã bỏ), mỗi cái trỏ `:5432` của đúng instance và đúng database. Job `migrate` ở mục 10 chạy `-create-databases -service=all -backfill-event-state`. Muốn chạy trước khi có Deployment:

```bash
OWN() { echo "postgres://dticket:$3@$1:5432/$2?sslmode=require"; }   # $1 IP instance, $2 database, $3 mật khẩu owner của instance đó
kubectl create namespace dticket
kubectl -n dticket create secret generic dticket-migrate \
  --from-literal=COMMERCE_OWNER_DATABASE_URL="$(OWN $A_IP commerce "$PW_OWNER_A")" \
  --from-literal=WAITINGROOM_OWNER_DATABASE_URL="$(OWN $B_IP waitingroom "$PW_OWNER_B")" \
  --from-literal=CATALOG_OWNER_DATABASE_URL="$(OWN $B_IP catalog "$PW_OWNER_B")" \
  --from-literal=IDENTITY_OWNER_DATABASE_URL="$(OWN $C_IP identity "$PW_OWNER_C")" \
  --from-literal=TICKETING_OWNER_DATABASE_URL="$(OWN $C_IP ticketing "$PW_OWNER_C")" \
  --from-literal=NOTIFICATION_OWNER_DATABASE_URL="$(OWN $C_IP notification "$PW_OWNER_C")"
kubectl -n dticket run migrate --rm -i --restart=Never --image="$REG/migrate:$TAG" \
  --overrides='{"spec":{"containers":[{"name":"migrate","image":"'"$REG/migrate:$TAG"'","args":["-create-databases","-service=all","-backfill-event-state"],"envFrom":[{"secretRef":{"name":"dticket-migrate"}}]}]}}'
```

Kiểm: schema của từng role đã đặt, trên từng instance (dịch vụ sẽ từ chối khởi động nếu sai).

```sql
SELECT rolname, rolconfig FROM pg_roles WHERE rolname LIKE 'svc\_%' ORDER BY 1;
-- A: svc_commerce {search_path=commerce}; B: svc_catalog, svc_waitingroom; C: svc_identity, svc_notification, svc_ticketing
```

### 4.4 `LOGIN` và mật khẩu cho `svc_*` (bước bắt buộc trước khi apply Deployment)

`-create-databases` tạo role `NOLOGIN`: **sau lần migrate đầu, dịch vụ chưa kết nối được cho tới khi làm bước này** (crash loop vì password authentication failed). Làm đúng thứ tự: (1) migrate đầu xong (4.3), (2) bước này, (3) tạo Secret dịch vụ (mục 8) và apply Deployment (mục 10). Sinh mật khẩu hex (vào DSN userinfo nên phải URL-safe), lưu Secret Manager, rồi `ALTER ROLE … LOGIN` bằng `dticket` của đúng instance (người tạo có `ADMIN OPTION`, đủ quyền):

```bash
# (SAVE: định nghĩa ở mục 4.2; nếu mở shell mới thì định nghĩa lại và đọc lại PW_OWNER_*)
PW_IDENTITY=$(openssl rand -hex 24)
PW_CATALOG=$(openssl rand -hex 24)
PW_COMMERCE=$(openssl rand -hex 24)
PW_WAITINGROOM=$(openssl rand -hex 24)
PW_TICKETING=$(openssl rand -hex 24)
PW_NOTIFICATION=$(openssl rand -hex 24)
printf %s "$PW_IDENTITY" | SAVE dticket-pg-svc-identity
printf %s "$PW_CATALOG" | SAVE dticket-pg-svc-catalog
printf %s "$PW_COMMERCE" | SAVE dticket-pg-svc-commerce
printf %s "$PW_WAITINGROOM" | SAVE dticket-pg-svc-waitingroom
printf %s "$PW_TICKETING" | SAVE dticket-pg-svc-ticketing
printf %s "$PW_NOTIFICATION" | SAVE dticket-pg-svc-notification

# RUNSQL <IP instance> <mật khẩu owner> <SQL>: psql trong một pod tạm ở VPC (Cloud SQL chỉ có IP riêng). Mật khẩu owner đi qua
# một Secret k8s tạm (envFrom), không nằm trong spec của pod; SQL đi qua stdin, không nằm trong args. Secret xoá ngay sau đó
# (và xoá trước, phòng lần chạy trước dừng giữa chừng). Lệnh psql nằm TRONG --overrides như mục 4.3: --overrides là JSON merge
# patch, mảng containers thay cả container sinh ra, nên lệnh viết sau `--` bị bỏ và pod chạy entrypoint mặc định của image.
# stdinOnce: stdin đóng khi kubectl tách ra, psql thấy EOF và pod kết thúc.
RUNSQL() {
  kubectl -n dticket delete secret psql-owner --ignore-not-found
  kubectl -n dticket create secret generic psql-owner --from-literal=PGPASSWORD="$2"
  printf '%s\n' "$3" | kubectl -n dticket run psql --rm -i --restart=Never --image=postgres:16-alpine \
    --overrides='{"spec":{"containers":[{"name":"psql","image":"postgres:16-alpine","stdin":true,"stdinOnce":true,"command":["psql"],"args":["host='"$1"' port=5432 dbname=postgres user=dticket sslmode=require","-v","ON_ERROR_STOP=1","-f","-"],"envFrom":[{"secretRef":{"name":"psql-owner"}}]}]}}'
  kubectl -n dticket delete secret psql-owner
}
RUNSQL "$A_IP" "$PW_OWNER_A" "ALTER ROLE svc_commerce LOGIN PASSWORD '$PW_COMMERCE';"
RUNSQL "$B_IP" "$PW_OWNER_B" "ALTER ROLE svc_waitingroom LOGIN PASSWORD '$PW_WAITINGROOM'; ALTER ROLE svc_catalog LOGIN PASSWORD '$PW_CATALOG';"
RUNSQL "$C_IP" "$PW_OWNER_C" "ALTER ROLE svc_identity LOGIN PASSWORD '$PW_IDENTITY'; ALTER ROLE svc_ticketing LOGIN PASSWORD '$PW_TICKETING'; ALTER ROLE svc_notification LOGIN PASSWORD '$PW_NOTIFICATION';"
```

Mất shell trước mục 8: đọc lại từng mật khẩu, ví dụ `PW_IDENTITY=$(gcloud secrets versions access latest --secret=dticket-pg-svc-identity)` (tương tự `-catalog`, `-commerce`, `-waitingroom`, `-ticketing`, `-notification`). `ALTER ROLE` chạy lại được; `SAVE` thêm phiên bản mới nếu secret đã có, nên sinh lại mật khẩu rồi chạy lại cả khối là hợp lệ (phiên bản mới nhất khớp với role).

Kiểm: `SELECT rolname, rolcanlogin FROM pg_roles WHERE rolname LIKE 'svc\_%';` ra `t` cho cả sáu.

**Pha Ory (sau):** thêm `KRATOS_CUSTOMER_OWNER_DATABASE_URL` và `KRATOS_STAFF_OWNER_DATABASE_URL` (instance C, `/kratos_customer`, `/kratos_staff`, `:5432`) vào Secret `dticket-migrate` rồi chạy lại `-create-databases`: tạo database, role `svc_kratos_customer` / `svc_kratos_staff` (`NOLOGIN`), ACL, và `GRANT USAGE, CREATE ON SCHEMA public` (không chuyển owner: trên PG16 `cloudsqlsuperuser` không `ALTER … OWNER TO` được role mà nó không `SET ROLE` tới). Rồi `ALTER ROLE svc_kratos_customer LOGIN PASSWORD '…'` (tương tự staff) trên C. `-service=all` bỏ qua hai database này: Ory tự migrate bằng `kratos migrate sql -e --yes` với DSN `postgres://svc_kratos_customer:PW@$C_IP:5432/kratos_customer?sslmode=require` (**nối thẳng**, không qua pooler).

### 4.5 Ba kiểu DSN

Mỗi dịch vụ đọc DSN từ Secret (mục 8). Mẫu đầy đủ ở `deploy/k8s/overlays/prod-gcp/config.yaml`. Mỗi dịch vụ gọi `VerifyDatabase` lúc khởi động: `current_database()` phải đúng database của nó, **path sai trong Secret là crash loop**.

| Biến | Đi đâu | Ghi chú |
|---|---|---|
| `COMMERCE_DATABASE_URL` | `A_IP:6432/commerce` | `?search_path=commerce&target_session_attrs=read-write&sslmode=require` |
| `WAITINGROOM_DATABASE_URL`, `CATALOG_DATABASE_URL` | `B_IP:6432/waitingroom`, `B_IP:6432/catalog` | như trên |
| `IDENTITY_DATABASE_URL`, `TICKETING_DATABASE_URL`, `NOTIFICATION_DATABASE_URL` | `C_IP:6432/<db>` | như trên |
| `CATALOG_SALE_LOCK_DATABASE_URL` | `B_IP:5432/catalog`, **nối thẳng instance** | khoá lệnh bán là advisory lock theo **phiên**; pooler transaction giao phiên cho client khác thì khoá mất tác dụng. Đặt trong Secret `dticket-catalog`. Thiếu biến này catalog rơi về DSN pooler: **sai** |
| `<SVC>_OWNER_DATABASE_URL` của `dticket-migrate` | `<IP instance>:5432/<db>` | user `dticket`, mục 4.3 |

Không còn rollback `*_MODE=inprocess` (đã bỏ cùng việc tách database). Rollback là image trước + cùng DSN.

## 5. Memorystore Redis (Standard, AUTH + mã hoá đường truyền)

```bash
gcloud redis instances create dticket-redis --region="$REGION" --tier=standard --size=5 \
  --redis-version=redis_7_0 --network="$NET" --connect-mode=private-service-access \
  --transit-encryption-mode=SERVER_AUTHENTICATION --enable-auth

export REDIS_HOST=$(gcloud redis instances describe dticket-redis --region="$REGION" --format='value(host)')
export REDIS_PORT=$(gcloud redis instances describe dticket-redis --region="$REGION" --format='value(port)')   # TLS: 6378
export REDIS_AUTH=$(gcloud redis instances get-auth-string dticket-redis --region="$REGION" --format='value(authString)')

# CA của server: CA riêng của instance (không phải CA công khai, không bí mật). Ghép MỌI chứng chỉ trong
# serverCaCerts: lúc xoay vòng danh sách có hai CA (cũ và mới), chỉ lấy [0] thì đổi CA xong client từ chối kết nối.
gcloud redis instances describe dticket-redis --region="$REGION" --format=json | jq -r '.serverCaCerts[].cert' > redis-ca.pem
grep -c 'BEGIN CERTIFICATE' redis-ca.pem   # 1, hoặc 2 trong lúc xoay vòng
kubectl -n dticket create configmap dticket-redis-ca --from-file=ca.pem=redis-ca.pem
```

Client nối bằng **IP** (`REDIS_HOST`) và kiểm tên server theo đúng host đó, nên chứng chỉ server của Memorystore phải mang IP ấy trong SAN. Kiểm từ một máy trong VPC (VM tạm hoặc `kubectl run` một pod có `openssl`): `openssl s_client -connect "$REDIS_HOST:$REDIS_PORT" -CAfile redis-ca.pem -verify_ip "$REDIS_HOST" </dev/null | grep 'Verify return code'` phải là `0 (ok)`.

`REDIS_URL` trong Secret của identity, commerce, queue-http, queue-controller: `rediss://:$REDIS_AUTH@$REDIS_HOST:$REDIS_PORT/0`. `REDIS_CA_FILE=/etc/dticket/redis-ca/ca.pem` đã có trong `config.yaml` của overlay và được mount bởi `mounts.yaml`. Redis dùng `noeviction`: đặt `maxmemory-policy` tương ứng: `gcloud redis instances update dticket-redis --region="$REGION" --update-redis-config=maxmemory-policy=noeviction`.

CA của Memorystore có hạn (xoay vòng định kỳ): khi bắt đầu xoay vòng, tạo lại `redis-ca.pem` bằng lệnh trên (lúc đó có hai CA), cập nhật ConfigMap `dticket-redis-ca` và rollout lại bốn service **trước** khi instance đổi sang CA mới.

## 6. Managed Service for Apache Kafka (3 zone)

```bash
gcloud managed-kafka clusters create dticket --location="$REGION" \
  --cpu=3 --memory=3GiB --subnets="projects/$PROJECT_ID/regions/$REGION/subnetworks/$SUBNET"

export KAFKA_BOOTSTRAP=$(gcloud managed-kafka clusters describe dticket --location="$REGION" --format='value(bootstrapAddress)')
# dạng bootstrap.dticket.asia-southeast1.managedkafka.PROJECT_ID.cloud.goog:9092

# service account cho SASL PLAIN: username = email, password = khoá JSON mã hoá base64
gcloud iam service-accounts create dticket-kafka --display-name="dticket Kafka client"
gcloud projects add-iam-policy-binding "$PROJECT_ID" \
  --member="serviceAccount:dticket-kafka@$PROJECT_ID.iam.gserviceaccount.com" --role=roles/managedkafka.client
gcloud iam service-accounts keys create kafka-key.json --iam-account="dticket-kafka@$PROJECT_ID.iam.gserviceaccount.com"
export KAFKA_SASL_USERNAME="dticket-kafka@$PROJECT_ID.iam.gserviceaccount.com"
export KAFKA_SASL_PASSWORD=$(base64 < kafka-key.json | tr -d '\n')
```

Cụm trải ba zone nên RF 3 và `min.insync.replicas=2` đạt được. Dùng SASL **PLAIN** qua TLS (cùng cơ chế với dev); không dùng OAUTHBEARER vì client Go phải chạy thêm một server xác thực cục bộ. Đổi lại phải quản lý và **xoay vòng khoá service account** (tạo khoá mới, cập nhật Secret, rollout, xoá khoá cũ). Chứng chỉ của Google là CA công cộng nên `KAFKA_CA_FILE` để trống (đã đặt như vậy trong overlay).

Tạo topic (idempotent, RF 3, `min.insync.replicas=2`): Job `kafkatopics` ở mục 10 (cần Secret `dticket-kafkatopics` ở mục 8). Chạy tay một lần để thấy lỗi sớm:

```bash
kubectl -n dticket run kafkatopics --rm -i --restart=Never --image="$REG/kafkatopics:$TAG" \
  --env=KAFKA_BROKERS="$KAFKA_BOOTSTRAP" --env=KAFKA_TLS=true --env=KAFKA_SASL_MECHANISM=PLAIN \
  --env=KAFKA_SASL_USERNAME="$KAFKA_SASL_USERNAME" --env=KAFKA_SASL_PASSWORD="$KAFKA_SASL_PASSWORD" \
  -- ensure -env production
```

## 7. GCS và Cloud CDN

Hai bucket (catalog dùng `S3_BUCKET` cho ảnh đã xử lý và `S3_UPLOAD_BUCKET` cho upload thô; phải khác nhau, nếu không media bị tắt):

```bash
gcloud storage buckets create gs://$PROJECT_ID-uploads --location="$REGION" \
  --uniform-bucket-level-access --public-access-prevention
gcloud storage buckets create gs://$PROJECT_ID-media --location="$REGION" --uniform-bucket-level-access

# service account cho catalog và khoá HMAC (API tương thích S3)
gcloud iam service-accounts create dticket-catalog
gcloud storage buckets add-iam-policy-binding gs://$PROJECT_ID-uploads \
  --member="serviceAccount:dticket-catalog@$PROJECT_ID.iam.gserviceaccount.com" --role=roles/storage.objectAdmin
gcloud storage buckets add-iam-policy-binding gs://$PROJECT_ID-media \
  --member="serviceAccount:dticket-catalog@$PROJECT_ID.iam.gserviceaccount.com" --role=roles/storage.objectAdmin
gcloud storage hmac create "dticket-catalog@$PROJECT_ID.iam.gserviceaccount.com"     # in accessId (S3_ACCESS_KEY) và secret (S3_SECRET_KEY)
```

**CORS trên bucket upload** (ở dev do `s3-init` đặt; ở prod phải tự đặt): origin backoffice, method `PUT`, header `*`, expose `ETag`.

```bash
cat > uploads-cors.json <<'EOF'
[{"origin": ["https://BACKOFFICE_ORIGIN"], "method": ["PUT"], "responseHeader": ["*"], "maxAgeSeconds": 3600}]
EOF
gcloud storage buckets update gs://$PROJECT_ID-uploads --cors-file=uploads-cors.json
```

(`ETag` được GCS trả sẵn cho PUT; nếu trình duyệt không đọc được `ETag`, thêm `ETag` vào `responseHeader`.) Cân nhắc lifecycle rule trên bucket upload làm lớp dự phòng cho upload thô không xoá được (`gcloud storage buckets update … --lifecycle-file=…`: xoá object `uploads/` sau 2 ngày).

**Cloud CDN cho bucket media.** Ảnh đã xử lý là công khai theo thiết kế (như dev: đọc ẩn danh); bucket upload thì private hoàn toàn. Backend bucket cần bucket đọc được ẩn danh (hoặc ký URL; code hiện không ký):

```bash
gcloud storage buckets add-iam-policy-binding gs://$PROJECT_ID-media --member=allUsers --role=roles/storage.objectViewer
gcloud compute backend-buckets create dticket-media --gcs-bucket-name=$PROJECT_ID-media --enable-cdn \
  --cache-mode=CACHE_ALL_STATIC --default-ttl=31536000
gcloud compute addresses create dticket-media-ip --global
gcloud compute ssl-certificates create dticket-media-cert --domains=media.DOMAIN --global
gcloud compute url-maps create dticket-media --default-backend-bucket=dticket-media
gcloud compute target-https-proxies create dticket-media-proxy --url-map=dticket-media --ssl-certificates=dticket-media-cert
gcloud compute forwarding-rules create dticket-media-fr --global --target-https-proxy=dticket-media-proxy \
  --address=dticket-media-ip --ports=443
```

(Gateway API của GKE không route tới backend bucket, nên media dùng một load balancer riêng; DNS `media.DOMAIN` trỏ tới `dticket-media-ip`.) Chính sách đọc ẩn danh của dev (`infra/s3/s3.json`) không áp dụng ở prod; ở prod đó là IAM `allUsers` trên bucket **media** đúng như trên.

Biến của catalog (Secret `dticket-catalog` + ConfigMap `dticket-catalog`):

```
S3_ENDPOINT=storage.googleapis.com   S3_USE_SSL=true   S3_PUBLIC_ENDPOINT=https://storage.googleapis.com
S3_REGION=…   (giá trị GCS chấp nhận khi ký: kiểm thật, xem đầu runbook)
S3_ACCESS_KEY=<HMAC accessId>   S3_SECRET_KEY=<HMAC secret>
S3_BUCKET=$PROJECT_ID-media   S3_UPLOAD_BUCKET=$PROJECT_ID-uploads
MEDIA_PUBLIC_BASE_URL=https://media.DOMAIN
```

**Bài kiểm GCS thật (thủ công, một lần, trước khi chốt):** dùng catalog trên staging hoặc một `go run` với các biến trên; qua backoffice (hoặc `POST /v1/admin/media/presign`): (1) presign, PUT một ảnh nhỏ và một ảnh vượt giới hạn kích thước (phải bị từ chối), (2) response PUT có `ETag`, (3) `…/complete` rồi job `media.process` ghi các biến thể `_wN.jpg` vào bucket media, (4) object `uploads/{id}` bị xoá, (5) `GET https://media.DOMAIN/media/YYYY/MM/<id>_w960.jpg` trả 200 và header cache. Bất kỳ bước nào lỗi: thêm store GCS riêng như đã ghi.

## 8. Secret Manager rồi `kubectl create secret`

Bí mật gốc nằm ở Secret Manager; đồng bộ vào k8s bằng External Secrets hoặc add-on Secret Manager của GKE (tuỳ chọn của đội, không bắt buộc). Cách tối thiểu, tạo bằng tay từ Secret Manager:

```bash
printf %s "$KAFKA_SASL_PASSWORD" | gcloud secrets create dticket-kafka-sasl-password --data-file=-   # ví dụ; làm tương tự cho từng bí mật
# lấy ra khi tạo Secret k8s: gcloud secrets versions access latest --secret=dticket-kafka-sasl-password
```

Mỗi Secret `dticket-<svc>` (khoá theo [deploy/k8s/README.md](../../deploy/k8s/README.md#secrets-provisioned-by-the-platform-never-committed)); **mọi service Secret** thêm `KAFKA_SASL_USERNAME`, `KAFKA_SASL_PASSWORD`, và `REDIS_URL` là `rediss://`:

```bash
KS="--from-literal=KAFKA_SASL_USERNAME=$KAFKA_SASL_USERNAME --from-literal=KAFKA_SASL_PASSWORD=$KAFKA_SASL_PASSWORD"
RU="rediss://:$REDIS_AUTH@$REDIS_HOST:$REDIS_PORT/0"
DSN() { echo "postgres://svc_$1:$3@$2:6432/$1?search_path=$1&target_session_attrs=read-write&sslmode=require"; }   # DSN <db> <IP instance> <mật khẩu>

kubectl -n dticket create secret generic dticket-identity $KS \
  --from-literal=IDENTITY_DATABASE_URL="$(DSN identity $C_IP "$PW_IDENTITY")" --from-literal=REDIS_URL="$RU" \
  --from-literal=IDENTITY_PRIVATE_JWK="$IDENTITY_PRIVATE_JWK" --from-literal=OTP_PEPPER="$OTP_PEPPER"

kubectl -n dticket create secret generic dticket-catalog $KS \
  --from-literal=CATALOG_DATABASE_URL="$(DSN catalog $B_IP "$PW_CATALOG")" \
  --from-literal=CATALOG_SALE_LOCK_DATABASE_URL="postgres://svc_catalog:$PW_CATALOG@$B_IP:5432/catalog?search_path=catalog&sslmode=require" \
  --from-literal=S3_ACCESS_KEY="$HMAC_ID" --from-literal=S3_SECRET_KEY="$HMAC_SECRET"      # + S3_* còn lại

kubectl -n dticket create secret generic dticket-commerce $KS \
  --from-literal=COMMERCE_DATABASE_URL="$(DSN commerce $A_IP "$PW_COMMERCE")" --from-literal=REDIS_URL="$RU" \
  --from-literal=PAYMENT_METHODS=VNPAY,MOMO --from-literal=TURNSTILE_SECRET="$TURNSTILE_SECRET"   # + VNPAY_*, MOMO_*

kubectl -n dticket create secret generic dticket-ticketing $KS \
  --from-literal=TICKETING_DATABASE_URL="$(DSN ticketing $C_IP "$PW_TICKETING")" \
  --from-literal=TICKET_SIGNING_KEYS="$TICKET_SIGNING_KEYS" --from-literal=TICKET_SIGNING_ACTIVE_KID="$TICKET_SIGNING_ACTIVE_KID"

kubectl -n dticket create secret generic dticket-notification $KS \
  --from-literal=NOTIFICATION_DATABASE_URL="$(DSN notification $C_IP "$PW_NOTIFICATION")"                # + SMTP_*

for Q in queue-http queue-controller; do
  kubectl -n dticket create secret generic dticket-$Q $KS \
    --from-literal=WAITINGROOM_DATABASE_URL="$(DSN waitingroom $B_IP "$PW_WAITINGROOM")" --from-literal=REDIS_URL="$RU" \
    --from-literal=INTERNAL_TOKEN="$INTERNAL_TOKEN" --from-literal=WR_TICKET_KEYS="$WR_TICKET_KEYS" \
    --from-literal=WR_ADMISSION_KEYS="$WR_ADMISSION_KEYS" --from-literal=TURNSTILE_SECRET="$TURNSTILE_SECRET"
done

# Job kafkatopics: Managed Kafka cần SASL cả khi tạo topic
kubectl -n dticket create secret generic dticket-kafkatopics $KS
```

Khoá ký (vé, phòng chờ, identity) tạo bằng `backend/cmd/keys` (`go run ./backend/cmd/keys`), giữ **bản sao lưu an toàn**: mất khoá ký vé thì không tạo vé mới ký cùng kid.

**Secret mTLS gRPC** `dticket-<svc>-grpc-tls` (`tls.crt`, `tls.key`, `ca.crt`) cho identity, catalog, commerce, notification, queue-http, queue-controller. **SAN phải là tên caller trong `grpcx.Allowlist`**: `identity`, `catalog`, `commerce`, `notification`; riêng **hai Secret của queue dùng SAN `waiting-room`**. SAN sai thì `PERMISSION_DENIED` và client log `alert=P1`. Cấp bằng CA nội bộ (cert-manager hoặc `openssl`), cùng một `ca.crt`:

```bash
for P in identity:identity catalog:catalog commerce:commerce notification:notification queue-http:waiting-room queue-controller:waiting-room; do
  SVC=${P%%:*}; SAN=${P##*:}
  openssl req -newkey rsa:2048 -nodes -keyout $SVC.key -subj "/CN=$SAN" -addext "subjectAltName=DNS:$SAN" -out $SVC.csr
  openssl x509 -req -in $SVC.csr -CA ca.crt -CAkey ca.key -CAcreateserial -days 365 -copy_extensions copy -out $SVC.crt
  kubectl -n dticket create secret generic dticket-$SVC-grpc-tls --from-file=tls.crt=$SVC.crt --from-file=tls.key=$SVC.key --from-file=ca.crt=ca.crt
done
```

(Cert hết hạn sau 365 ngày: ghi lịch xoay.)

## 9. Workload Identity, IP tĩnh, Cloud Armor, chứng chỉ

```bash
# Workload Identity: mỗi KSA (identity, catalog, commerce, ticketing, notification, queue-http, queue-controller) → GSA dticket-<svc>
# (annotation iam.gke.io/gcp-service-account có sẵn trong overlay serviceaccounts.yaml). Hiện chỉ catalog cần API Google (GCS).
for SVC in identity commerce ticketing notification queue-http queue-controller; do
  gcloud iam service-accounts create dticket-$SVC 2>/dev/null || true
done
for SVC in identity catalog commerce ticketing notification queue-http queue-controller; do
  gcloud iam service-accounts add-iam-policy-binding "dticket-$SVC@$PROJECT_ID.iam.gserviceaccount.com" \
    --role=roles/iam.workloadIdentityUser --member="serviceAccount:$PROJECT_ID.svc.id.goog[dticket/$SVC]"
done
```

**IP tĩnh của load balancer: đặt trước, rồi thay `LB_STATIC_IP`.** Gateway gắn địa chỉ qua `addresses` (tên `dticket-lb-ip`), và nginx của `web` chỉ tin `X-Forwarded-For` từ dải GCLB **cộng IP này**: ALB toàn cầu gửi `X-Forwarded-For: <client>, <IP forwarding rule>`; không tin IP đó thì `real_ip_recursive` dừng ở VIP và mọi người mua dùng chung một `$remote_addr` (một bucket rate limit cho tất cả).

```bash
gcloud compute addresses create dticket-lb-ip --global
export LB_IP=$(gcloud compute addresses describe dticket-lb-ip --global --format='value(address)')
sed -i.bak "s#LB_STATIC_IP#$LB_IP#" deploy/k8s/overlays/prod-gcp/web-real-ip.yaml      # trong nhánh / bản sao dùng để deploy
grep -n "$LB_IP" deploy/k8s/overlays/prod-gcp/web-real-ip.yaml
```

**Còn nguyên chữ `LB_STATIC_IP` thì dòng `set_real_ip_from LB_STATIC_IP/32` không hợp lệ: nginx của web không khởi động, pod crash-loop.** Chỉ sửa ở nhánh deploy: `tools/k8s/manifests.test.mjs` kiểm placeholder và sẽ đỏ trên bản đã thay (tuỳ chọn: giữ bản deploy có IP thật bằng một overlay riêng đè `web-real-ip.yaml`).

```bash
# chứng chỉ do Google quản lý cho Gateway (gateway.yaml: pre-shared-certs dticket-cert) và tên miền
gcloud compute ssl-certificates create dticket-cert --domains=DOMAIN --global
# DNS: A record DOMAIN → $LB_IP

# Cloud Armor: chính sách dticket-armor (gateway.yaml GCPBackendPolicy)
gcloud compute security-policies create dticket-armor --description="dticket edge"
gcloud compute security-policies rules create 1000 --security-policy=dticket-armor \
  --expression="true" --action=throttle --rate-limit-threshold-count=600 --rate-limit-threshold-interval-sec=60 \
  --conform-action=allow --exceed-action=deny-429 --enforce-on-key=IP
```

Sửa `hostname`, `hostnames` trong `gateway.yaml` và `PAYMENT_PUBLIC_BASE_URL`, `WEB_BASE_URL`, `MEDIA_PUBLIC_BASE_URL` trong các ConfigMap (đang là `*.example.invalid`). Allowlist IP của cổng thanh toán cho IPN: [operations.md, go-live 2](../../docs/system/operations.md#điều-kiện-go-live); IP egress là `dticket-egress-ip` ở mục 2.

## 10. Apply overlay

Pin image theo tag đã đẩy (một lần trong nhánh deploy; overlay không ghim sẵn):

```bash
cd deploy/k8s/overlays/prod-gcp
for BIN in identity catalog commerce ticketing notification queue web migrate kafkatopics; do
  kustomize edit set image dticket/$BIN=$REG/$BIN:$TAG
done
cd -
kubectl kustomize deploy/k8s/overlays/prod-gcp >/dev/null && echo ok      # hoặc pnpm k8s:validate (trước khi thay LB_STATIC_IP)
kubectl apply -k deploy/k8s/overlays/prod-gcp
kubectl -n dticket wait --for=condition=complete job/kafkatopics job/migrate --timeout=10m
kubectl -n dticket rollout status deploy/identity deploy/catalog deploy/commerce deploy/ticketing deploy/notification deploy/queue-http deploy/queue-controller deploy/web
```

Lần đầu, Deployment và Job chạy cùng lúc: dịch vụ có thể `CrashLoopBackOff` vài phút tới khi `migrate` xong rồi tự khởi động lại (đã chạy migrate tay ở 4.3 và đặt `LOGIN` ở 4.4 thì không; chưa làm 4.4 thì dịch vụ crash-loop vì role còn `NOLOGIN`: **làm 4.4 trước khi apply**). Lần sau theo thứ tự ở [operations.md, Deploy](../../docs/system/operations.md#deploy) (migrate và topic trước, rồi rollout; identity trước commerce; commerce trước queue-controller). Job có pod template bất biến: CD xoá hoặc đổi tên Job trước mỗi bản phát hành.

Gateway cấp IP và cert mất vài phút: `kubectl -n dticket get gateway dticket -o wide`, `kubectl -n dticket describe httproute web`.

## 11. Kiểm sau khi dựng

1. **Pod và probe:** `kubectl -n dticket get pods` (mọi pod `Ready`). Mỗi dịch vụ có `/healthz` và `/readyz` trên cổng internal (bảng cổng ở README k8s): `kubectl -n dticket port-forward deploy/commerce 9020:9020` rồi `curl -s localhost:9020/readyz` (đỏ chỉ khi Postgres mất).
2. **Role và schema:** (nếu dịch vụ lỗi xác thực mật khẩu: chưa làm 4.4) log khởi động không có `search_path`; nếu dịch vụ thoát với lỗi `search_path` thì sai bước 4.2 / 4.3 / 4.4.
3. **Đếm replica:** `kubectl -n dticket logs deploy/commerce | grep "commerce replicas"` ra `count=<số pod commerce>` (không phải số trong `API_TASK_COUNT`); đổi `kubectl scale` thì log đổi sau tối đa 15 giây.
4. **Qua gateway công khai:** `curl -s https://DOMAIN/wr/v1/status | jq .state`, `curl -s https://DOMAIN/v1/events | jq '.items|length'`.
5. **IP thật:** gửi 12 request tới `POST https://DOMAIN/v1/checkin/enroll` từ một máy: các request sau thứ 5 trả 429 (10 r/phút mỗi IP, burst 5). Từ máy thứ hai, request đầu vẫn 4xx của nghiệp vụ, không 429: chứng tỏ rate limit theo IP người mua, không theo VIP.
6. **Một đơn trọn vẹn.** MOCK bị từ chối khi `APP_ENV=production` (`PAYMENT_METHODS=MOCK` làm commerce không khởi động), nên dùng sandbox VNPay / MoMo (`VNPAY_*`, `MOMO_*` trỏ sandbox): đăng nhập, vào phòng chờ, giữ chỗ, thanh toán sandbox; kiểm đơn `PAID`, vé phát một lần, e-mail vé một lần, outbox không tồn (`dticket_outbox_oldest_pending_seconds` ~ 0).
7. **Media:** bài kiểm GCS ở mục 7.
8. **Hoàn tiền gọi lại sau khi pod chết (sandbox, không làm được ở dev):** mock cổng của dev giữ trạng thái hoàn tiền theo từng tiến trình nên không chứng minh được. Trên sandbox VNPay / MoMo: (a) trả một đơn, (b) huỷ suất ở backoffice để job hoàn tiền chạy, (c) **ngay khi log commerce ghi gọi hoàn tiền**, `kubectl -n dticket delete pod <commerce-pod> --grace-period=0 --force`, (d) chờ pod khác nhận lại job (≤ lease 1 phút của `payment.refund`), (e) kiểm: `SELECT id, status, attempt_count, provider_refund_ref FROM commerce.refund WHERE payment_attempt_id = '<id>';` có **đúng một** dòng `SUCCEEDED` (ràng buộc `refund_auto_uq`), và trang quản trị sandbox của cổng ghi **một** giao dịch hoàn tiền cho đơn đó (cổng chống trùng `requestId`; đọc `QueryRefund` trước khi gọi lại). Hai giao dịch hoàn tiền là bug nghiêm trọng: dừng go-live.

## 12. Thử failover

Làm trên staging trước, lúc không có tải thật, và ghi thời gian từng giai đoạn.

```bash
# Cloud SQL: chuyển sang bản dự phòng
for I in commerce wrcat core; do gcloud sql instances failover "dticket-pg-$I"; done   # từng instance một, đo riêng
# Memorystore Standard: failover tay (limited-data-loss: chỉ lỗi nếu mất dữ liệu trong ngưỡng)
gcloud redis instances failover dticket-redis --region="$REGION" --data-protection-mode=limited-data-loss
```

**Cần quan sát và kỳ vọng:**

- **Cloud SQL (60 đến 120 giây):** `/readyz` đỏ, gateway trả 503 trong khoảng đó; transaction đang chạy lỗi, client gửi lại cùng `Idempotency-Key` được trả cùng kết quả, không tạo đơn / hold hai lần; job và lease tự chạy lại; log `job finish update` / `every lease` lỗi tạm rồi hết. Sau đó `target_session_attrs=read-write` tìm lại primary. Sau đó chạy các truy vấn bất biến của kho (`backend/internal/inventory/invariants.sql`) trên staging: phải rỗng.
- **Memorystore:** endpoint giữ nguyên, client kết nối lại. Guard hạ về đọc PG (bất biến kho ở PG, không đổi); rate limit fail-open; **đăng nhập mật khẩu fail-closed** (người dùng thấy lỗi tạm); phòng chờ phục hồi: `WR_RECOVERY` trong audit, `gen` tăng, controller đối chiếu Redis → PG mỗi 5 s. Replication bất đồng bộ nên có thể mất vài lượt ghi gần nhất: phòng chờ có thể cho vào quá `maxActive` hoặc mất vài lượt xếp hàng trong chốc lát, rồi tự khôi phục. **Tồn kho, vé, tiền luôn đúng** (nằm ở Postgres). Nếu dùng DLQ `waitingroom.orders` trong lúc này, phát lại **sau** khi phục hồi ([dlq-replay.md](dlq-replay.md)).
- **Kafka:** không có thao tác failover tay; kiểm ở [kafka-outage.md](kafka-outage.md) nếu một broker bị thay.
- Trong mọi trường hợp: `dticket_outbox_oldest_pending_seconds` quay về ~ 0 sau khi hết sự cố; DLQ không có bản ghi mới (`dticket_kafka_dlq_total` đứng yên); log `commerce replicas` vẫn đúng.

## 13. Danh sách go-live

Ngoài [operations.md, điều kiện go-live](../../docs/system/operations.md#điều-kiện-go-live) (sandbox VNPay / MoMo, `CHECKOUT_TURNSTILE=enforce`, SMTP, rule cảnh báo, khoá ký, soát vé), với GCP phải xong:

- [ ] **Image `dticket/web` bản production, không cờ dev.** Bundle: build bằng `--build-arg BUILD_MODE=prod` (mục 1; `pnpm pages:build:prod` tắt `VITE_DEV_TOKEN_FRAGMENT`, `VITE_CHECKIN_TEST_HOOK`, `VITE_PAYMENT_SANDBOX`, đòi `VITE_TURNSTILE_SITE_KEY` thật và `VITE_PAYMENT_METHODS=VNPAY,MOMO`, rồi `tools/web/prod-build.mjs verify` quét `dist/`; kiểm lại một `dist` bất kỳ: `node tools/web/prod-build.mjs verify <dir…>`). nginx: image prod không có listener :3000 / :4020 hay route `/dev/*` (build tự kiểm bằng `dticket-nginx-check prod`; `pnpm test:gateway` kiểm biến thể `[prod]`), vẫn nạp `real_ip.conf` và `upstreams.conf` như bản compose (ConfigMap của overlay thay hai file này). Kiểm image đã đẩy bằng lệnh `dticket-nginx-check` ở mục 1 (phải in `ok`). `ADMIN_MEDIA_ORIGIN` / `ADMIN_UPLOAD_ORIGIN` trong ConfigMap `dticket-web` đã thay placeholder bằng origin thật.
- [ ] `LB_STATIC_IP` đã thay bằng IP tĩnh thật (mục 9); `kubectl -n dticket get pods -l app.kubernetes.io/name=web` không crash-loop.
- [ ] `svc_*` đã `LOGIN` bằng mật khẩu hex (mục 4.4, `rolcanlogin` = `t` cả sáu) **trước** khi apply Deployment.
- [ ] Cloud SQL: `pool_mode=transaction`, `max_prepared_statements` > 0; trên cả ba instance; `dticket` của từng instance là người tạo các role `svc_*` (mục 4.2); `SELECT rolconfig FROM pg_roles` đúng sáu schema.
- [ ] `CATALOG_SALE_LOCK_DATABASE_URL` trỏ thẳng `B_IP:5432/catalog` (không phải `:6432`); mỗi DSN dịch vụ có path đúng database của nó (`VerifyDatabase`), IP đúng instance (A commerce; B waitingroom, catalog; C identity, ticketing, notification).
- [ ] Redis `rediss://` + CA: `redis-ca.pem` chứa mọi CA của `serverCaCerts`; `openssl s_client … -verify_ip "$REDIS_HOST"` trả `0 (ok)` (chứng chỉ Memorystore khớp đúng IP app nối tới, mục 5); log của identity, commerce, queue không có lỗi TLS; Kafka SASL: Job `kafkatopics` hoàn tất, mọi dịch vụ không có lỗi `SASL`.
- [ ] Hoàn tiền gọi lại sau khi pod chết kiểm đúng một lần trên sandbox (mục 11.8).
- [ ] Bài kiểm GCS (mục 7) và CORS bucket upload.
- [ ] Failover Cloud SQL và Memorystore đã thử (mục 12) và số liệu ghi lại.
- [ ] Cloud Armor, chứng chỉ và DNS đã hoạt động; `hostname` placeholder `*.example.invalid` đã thay hết.
- [ ] `pnpm e2e:scale` và `pnpm e2e:chaos` xanh trên compose (`pnpm full:up:scale`) ở đúng commit sẽ deploy.
- [ ] Đo lại hold p95 trên staging (mục tiêu tuyệt đối ≤ 50 ms) và chỉnh `resources`, giới hạn HPA, cỡ pool từ số liệu đó.

## 14. Vận hành sau đó: điều cần biết

- **Scale-down và job đang chạy.** HPA thu nhỏ gửi SIGTERM (grace 30 s). Job đang chạy hoàn tất, hoặc handler bị ngắt thì claim **không được nhả** và job chạy lại khi lease hết (hold.expire 30 s, `tickets.issue` / `payment.query` / `payment.refund` / `email.send` 1 phút, `media.process` 2 phút). Riêng `orders.cancel_show` xử lý ngắt: tự đặt lại sau 1 giây, nên scale-down êm **không** làm trễ hoàn tiền huỷ suất. **Chết cứng** (SIGKILL, OOM, node thu hồi, quá grace) thì job chờ hết lease: với `orders.cancel_show` là **tới 5 phút trễ hoàn tiền** (`backend/internal/orders/expire.go:52`; e2e scale đã thấy và nó phục hồi đúng). Chi tiết: [operations.md](../../docs/system/operations.md#scale-trên-compose-và-graceful-shutdown). Lúc sale đang đóng / suất vừa huỷ, tránh ép node (drain, cập nhật Autopilot) hơn mức cần.
- **Kết nối.** Công thức pool và giới hạn ở [operations.md](../../docs/system/operations.md#kết-nối-postgres): `Σ pool mỗi pod × HPA tối đa ≤ giới hạn client của pooler`; 50 kết nối thật mỗi role. Nâng HPA tối đa thì tính lại giới hạn client; **số kết nối thật (tức số câu lệnh chạy cùng lúc) do pool mỗi role của pooler quyết định, không do số pod**: thêm pod commerce chỉ thêm client xếp hàng ở pooler.
- **Khoá và chứng chỉ có hạn:** khoá service account Kafka, CA Memorystore, cert gRPC (365 ngày), cert Google-managed: đặt lịch.
- Số replica commerce do heartbeat đếm; `API_TASK_COUNT` giữ bằng số tối thiểu của HPA (2).
