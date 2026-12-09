# Runbook local — Phòng chờ ảo (waiting room)

> Bản local của `06-waiting-room.md` §11.2. Dùng để dựng hệ thống trên máy dev, diễn tập một đợt mở bán, mô phỏng sự cố Redis và đọc số liệu `live()`. Không thay cho runbook staging/production (CloudFront, ElastiCache, CloudWatch thật).
> Số liệu benchmark đo trên máy local: `docs/benchmarks/2026-11-15-waiting-room-local.md` (bản TS), `docs/benchmarks/2026-11-17-waiting-room-go-local.md` (bản Go, so với TS).

## 1. Dựng hệ thống

Có hai cách dựng chạy binary trên máy (bảng dưới), cả hai dùng `docker-compose.yml` (postgres:16, redis:7, kafka, nginx gateway ở `:8080`/`:8081`/`:4020`, service `nginx` nằm trong profile `dev`). Từ plan services-split backend là 7 tiến trình: queue (http, controller), identity, catalog, commerce, ticketing, notification ([docs/system/architecture.md](../../docs/system/architecture.md)). Cách thứ ba chạy toàn bộ trong container: mục 1.1 "compose".

| | `pnpm dev` (phát triển) | Bench stack (load test) |
|---|---|---|
| Lệnh | `pnpm dev` | `pnpm load:stack` (= `tools/loadtest/wr/run-stack.sh`) |
| Queue (Go) | `pnpm go:build` (→ `backend/bin/queue`) rồi `WR_ROLE=http\|controller backend/bin/queue -envfile`; build lại sau khi sửa code Go (không watch) | `go build` → `backend/bin/queue -envfile -root <repo>`, `LOG_LEVEL=warn` |
| Dịch vụ khác (Go) | `pnpm go:build` (→ `backend/bin/{identity,catalog,commerce,ticketing,notification}`), `pnpm dev` chạy mỗi cái với `-envfile` | `go build` → cùng các binary, `-envfile -root <repo>`, `LOG_LEVEL=warn` |
| queue-http | 1 process `:3000` | 2 process `:3000`, `:3001`, nginx cân bằng tải |
| nginx | `infra/local/nginx.conf` | `tools/loadtest/wr/nginx.bench.conf` (keepalive upstream, 40k connection, stale khi origin 5xx) |
| Dừng | Ctrl-C, `docker compose --profile dev stop` (thiếu `--profile dev` thì nginx còn chạy; không `down`: [Reset DB dev](../../docs/system/operations.md#reset-db-dev)) | `pnpm load:stop` (cũng chỉ `stop`) |

Cả hai chạy `APP_ENV=development`. Mọi dịch vụ dùng chung một công tắc production: `APP_ENV=production` hoặc `NODE_ENV=production`. Adapter mock của queue (identity, Turnstile, metrics, staff auth; mặc định khi không đặt `*_MODE`) chỉ được nhận khi `APP_ENV` là `development` hoặc `test`; mọi giá trị khác, kể cả không đặt, làm queue từ chối khởi động.

Trước lần đầu: `pnpm install`, Go ≥ 1.26, rồi `pnpm keys:dev` (tạo khoá ký ticket/admission, khoá ký access token + `OTP_PEPPER` của identity, `APP_ENV=development`, `IDENTITY_DEV=1` vào `.env.local`; cả hai lệnh dựng đều tự gọi).

Queue chạy từ binary Go (`backend/cmd/queue`; backend TypeScript cũ đã bị xoá):

- `-envfile` nạp `.env.example`, `.env`, `.env.local` ở thư mục gốc repo (tìm ngược từ thư mục hiện tại tới chỗ có `.env.example`, hoặc chỉ định `-root <repo>`). Thứ tự ưu tiên giống `node --env-file`: biến môi trường của process > `.env.local` > `.env` > `.env.example`. Production không dùng `-envfile`, chỉ đọc biến môi trường.
- `WR_DEV_EVENTS_PATH` thay đường dẫn `tools/dev/events.json` (danh sách sự kiện mock của `/status`) khi chạy binary ở chỗ khác repo.
- Log JSON (`log/slog`) ra stdout, mức theo `LOG_LEVEL` (mặc định `info`); dòng khởi động/dừng luôn in.
- SIGTERM/SIGINT: queue-http ngừng nhận kết nối và chờ request đang chạy (`http.Server.Shutdown`), rồi ghi nốt cờ nghi bot và batch ticket còn trong bộ đệm; controller dừng vòng tick, job và order consumer (tối đa 10 s). Tổng cộng phải xong trong 15 s, quá thì thoát mã 1.
- `pnpm db:migrate` = `go run ./backend/cmd/migrate -create-databases -service=all` trên sáu DSN owner (mỗi dịch vụ một database, goose `<schema>.goose_db_version`); `pnpm db:seed` = như trên kèm `-seed` (`APP_ENV=development`, dữ liệu mẫu idempotent).
- Repo có `go.work` ở gốc (`use ./backend`) để `go run ./backend/...` và gopls chạy được từ thư mục gốc.

Kiểm tra nhanh sau khi dựng:

```bash
curl -s localhost:8080/wr/v1/status | jq .state          # "OFF" khi chưa có session
curl -s localhost:3000/wr/v1/.well-known/jwks.json | jq '.keys[0].kid'
curl -s -XPOST localhost:4020/dev/token -H 'content-type: application/json' -d '{}' | jq -r .customerId
```

Cổng: queue-http `:3000` (bench: thêm `:3001`), identity `:4021`, catalog `:4022`, commerce `:4023`, notification `:4025`, facade nginx `:4020` (bảng route cũ của api: `/dev/*`, `/v1/*`, `/v1/admin/*`), Kafka `:19092` (SASL_SSL: CA dev `.dev/tls/ca.pem`, SASL PLAIN user `dticket`; công cụ chạy từ máy như `kafkatopics` cần `KAFKA_*` của `.env.example` trong môi trường, xem [dlq-replay.md](dlq-replay.md#phát-lại)), PgBouncer `:6432` (các dịch vụ nối qua đây; owner nối thẳng instance `:5441` / `:5442` / `:5443`, khoá bán của catalog thẳng `:5442`), nginx `127.0.0.1:8080` (edge người mua) và `127.0.0.1:8081` (backoffice), PG `:5441` (pg-commerce), `:5442` (pg-wrcat), `:5443` (pg-core), Redis `:6379` (chỉ TLS + mật khẩu, `REDIS_CA_FILE=.dev/tls/ca.pem`; `redis-cli --tls --cacert .dev/tls/ca.pem -a <REDIS_PASSWORD>`). Log của bench stack nằm ở `tools/loadtest/wr/results/logs/`.

Docker: các script dùng OrbStack. Nếu docker context mặc định không phải OrbStack, đặt `DOCKER_HOST=unix://$HOME/.orbstack/run/docker.sock` trước `pnpm dev` (bench script tự đặt).

### 1.1 Compose (cả hệ thống trong container)

`pnpm full:up` = `docker compose -p dticket-full --profile full up -d --build --wait --scale kafka-init=0`, rồi `run --build --rm kafka-init` (tạo topic Kafka, idempotent); dừng: `pnpm full:down` (một `stop` với `-f docker-compose.yml -f docker-compose.scale.yml`: giữ container, network, dữ liệu). Xoá dữ liệu dev: [Reset DB dev](../../docs/system/operations.md#reset-db-dev), không bao giờ `down` / `down -v`.

- Project riêng `dticket-full`: container, network, volume (`pg-commerce`, `pg-wrcat`, `pg-core`, `keys`) tách khỏi project `dticket` của `pnpm dev`. Không `down` / `down -v` như một bước thường lệ ([operations.md](../../docs/system/operations.md#reset-db-dev)). Mọi lệnh khác cũng cần `-p dticket-full --profile full` (vd. `docker compose -p dticket-full --profile full logs queue-controller`).
- Cùng cổng host với `pnpm dev` (`:8080`, `:5441` / `:5442` / `:5443`, `:6379`, `:3000`, `:4020`): không chạy song song. Trước khi dựng: dừng `pnpm dev` (Ctrl-C) hoặc `pnpm load:stop`, rồi `docker compose --profile dev stop`.
- Service (mặc định **một replica** mỗi dịch vụ; `pnpm full:up:scale` = `docker-compose.yml` + `docker-compose.scale.yml`: commerce ×3, queue-http ×2, queue-controller ×2):
  - `devtls` (one-shot): CA dev và chứng chỉ vào `.dev/tls`; `pgbouncer`: pooler transaction `:6432` trước Postgres.
  - `keys` (one-shot): `backend/cmd/keys`, bản Go của `pnpm keys:dev` (cùng tên biến), ghi `/keys/.env.local` vào volume `keys`; lần sau giữ nguyên khoá (`-force` để xoay). Không cần Node.
  - `migrate` (one-shot): goose `Up` mọi chuỗi rồi `-seed -backfill-event-state` (`APP_ENV=development`). `kafka-init` (one-shot): `kafkatopics ensure`.
  - `queue-http`, `queue-controller`, `identity`, `catalog`, `commerce`, `ticketing`, `notification`: đọc khoá bằng `-envfile -root /keys`, phần còn lại từ `environment` trong compose (thắng file khoá). `TRUST_PROXY_HOPS=1` (sau nginx). Controller đọc `tools/dev/events.json` (mount, `WR_DEV_EVENTS_PATH`).
  - `web`: nginx với hai bản build Vite (`apps/web`, `apps/waiting-page`) và `infra/compose/nginx.conf` (cùng route với `infra/local/nginx.conf`, upstream là tên service). `127.0.0.1:8080` là edge người mua (không phục vụ `/backoffice/` hay `/v1/admin/*`: 404); `127.0.0.1:8081` là listener backoffice (SPA `/backoffice/` + `/v1/admin/*`, CSP chặt); `127.0.0.1:3000` chuyển thẳng tới queue-http (admin API, `/internal/dev/*`) cho e2e và curl như `pnpm dev`. `web` công bố facade `127.0.0.1:4020` (`/dev/token`, `/dev/otp/last` tới identity). `:3000` và `:4020` nằm ở `infra/compose/nginx-mode/dev/listeners.d/dev-tools.conf`, chỉ có trong image `BUILD_MODE=dev` (mặc định của compose).
- Image: `backend/Dockerfile` (`golang:1.26` → `gcr.io/distroless/static-debian12:nonroot`, `CGO_ENABLED=0`, `-trimpath -ldflags="-s -w"`, `ARG BIN=queue|identity|catalog|commerce|ticketing|notification|migrate|keys|kafkatopics`; Lua và migration nhúng sẵn; cỡ đo trước khi tách: queue 16.3 MB, api 15.5 MB, migrate 11.8 MB, keys 4.3 MB). `apps/web/Dockerfile`: node 24 + pnpm (corepack) build bằng `pnpm pages:build`, rồi `nginx:1.27-alpine` (49.8 MB).
- **Chỉ dùng local:** image web build với `VITE_DEV_TOKEN_FRAGMENT=1` (nhận `#token=` dev), các dịch vụ chạy `APP_ENV=development`, identity `IDENTITY_DEV=1`, `OTP_MODE=log` (mã OTP in ra log: `docker compose -p dticket-full --profile full logs identity | grep "otp issued"`).
- Healthcheck: distroless không có shell/curl, nên `queue -healthcheck` (GET `127.0.0.1:$QUEUE_HTTP_PORT/wr/v1/.well-known/jwks.json`) và `<dịch vụ> -healthcheck` (GET `/healthz`) thoát 0/1. Controller không có cổng HTTP, không có healthcheck.
- Bầu leader (cần hai controller: `pnpm full:up:scale`): `docker compose -p dticket-full --profile full logs queue-controller | grep "became leader"` ra đúng một dòng; `docker stop dticket-full-queue-controller-1` (nếu nó là leader) thì vài giây sau replica kia in `became leader`.
- Kiểm tra: `curl -s 'localhost:8080/v1/events?status=on_sale' | jq '.items | length'` → 2; e2e mua vé: `pnpm exec playwright test --project=web apps/web/e2e/buy-flow.spec.ts`. Bộ e2e `waiting` (W16b) dùng `docker compose exec redis` của project mặc định và tìm pid controller bằng `lsof`: chỉ chạy được với `pnpm dev`.

## 2. Tạo và điều khiển session

Admin API thuộc dịch vụ phòng chờ (queue-http), gọi **thẳng `:3000`** (backoffice đi qua `:8081` `/admin/v1/waiting-room/`), header `X-Dev-Staff: <uuid bất kỳ>`.

```bash
A=http://localhost:3000/admin/v1/waiting-room/sessions
H=(-H 'x-dev-staff: 00000000-0000-4000-8000-000000000001' -H 'content-type: application/json')

# Mỗi queue chỉ có một session đang sống: kết thúc session cũ nếu có
curl -s "$A" "${H[@]}" | jq '.sessions[] | select(.state != "ENDED") | .id'
curl -s -XPOST "$A/<id>/actions/end" "${H[@]}" -d '{"force":true,"reason":"reset"}'

# Tạo session (giờ là ISO hoặc epoch ms). Mặc định prequeueAt = opensAt − 15 phút, rate 70, holdRate 150
SID=$(curl -s -XPOST "$A" "${H[@]}" -d "{\"opensAt\":\"$(date -u -v+10M +%FT%TZ)\",\"rate\":70}" | jq -r .id)

# Chuyển trạng thái bằng tay (không cần chờ giờ): SCHEDULED → PREQUEUE → OPENING → ACTIVE
curl -s -XPOST "$A/$SID/actions/open-prequeue" "${H[@]}" -d '{}'
curl -s -XPOST "$A/$SID/actions/open" "${H[@]}" -d '{}'

# Đổi tham số. Đổi rate quá ±50 % phải kèm "confirm": true
curl -s -XPATCH "$A/$SID" "${H[@]}" -d '{"rate":300,"confirm":true}'
curl -s -XPATCH "$A/$SID" "${H[@]}" -d '{"holdRate":100,"messageVi":"Hạng GA đã hết vé."}'

# pause | hard-pause | resume | drain | end
curl -s -XPOST "$A/$SID/actions/pause" "${H[@]}" -d '{}'
```

Thay đổi ghi vào PG; controller áp vào Redis trong ≤ 1 nhịp (1 s). Muốn chắc đã áp dụng, đọc `live().state` (mục 4), không đọc PG.

Có sẵn: `pnpm dev:seed-session [--replace]` tạo session mở sau 2 phút, pre-queue đã mở từ 1 phút trước (gọi admin API trên `:3000`, nên queue-http phải đang chạy).

## 3. Làm khách hàng bằng tay

```bash
T=$(curl -s -XPOST localhost:4020/dev/token -H 'content-type: application/json' -d '{"phoneVerified":true}' | jq -r .accessToken)
J=$(curl -s -XPOST localhost:8080/wr/v1/join -H "authorization: Bearer $T" -H 'content-type: application/json' -d '{"turnstileToken":"pass"}')
echo "$J" | jq '{status, seq}'
curl -s -XPOST localhost:8080/wr/v1/redeem -H "authorization: Bearer $T" -H 'content-type: application/json' \
  -d "{\"ticket\":$(echo "$J" | jq .ticket)}" | jq .
# với admission vừa nhận:
curl -s -XPOST localhost:8080/v1/me/orders -H "authorization: Bearer $T" -H "x-admission-token: <admission>" -i
pnpm dev:order-paid <customerId>   # giả lập 02 báo đơn đã thanh toán → giải phóng suất active
```

Backoffice quản lý sự kiện (`apps/admin`): `http://localhost:8081/backoffice/`, đăng nhập dev bằng mã nhân viên UUID (`X-Dev-Staff`, chỉ khi `STAFF_AUTH_MODE=mock` và `APP_ENV=development|test`). Chỉ bind `127.0.0.1`; production đặt ở origin riêng (spec 04 §4.1). API: `/v1/admin/events…` trên listener này.

Web người mua (`apps/web`) và trang chờ cùng origin `:8080`:

- `http://localhost:8080/` → `/events` (sự kiện đang bán) → `/events/{slug}` → "Mua vé" → `/waiting?return=/checkout/{slug}` → `/checkout/{slug}` tạo đơn (`POST /v1/me/orders` kèm admission).
- Đăng nhập ở `/login?next=` bằng OTP. Với `OTP_MODE=log`, mã in trong log identity (`"msg":"otp issued"`) hoặc lấy qua `curl -s 'localhost:4020/dev/otp/last?destination=0912345678' | jq .code`. Trang chờ chưa đăng nhập tự chuyển sang `/login?next=/waiting?...`.
- `pnpm dev` chạy `pnpm db:seed` (migrate + dữ liệu mẫu: 2 sự kiện ON_SALE, 1 PUBLISHED) và `pnpm pages:build` (build `apps/waiting-page` + `apps/web`, nginx mount `dist/`). Sửa giao diện thì chạy lại `pnpm pages:build`.
- `pages:build` đặt `VITE_DEV_TOKEN_FRAGMENT=1`: chỉ bản dev/e2e của trang chờ nhận token qua `/waiting#token=<jwt>` (e2e dùng với `POST /dev/token`). Bản build production (`pnpm build`) bỏ qua fragment này (chống gắn phiên của người khác) nhưng vẫn xoá nó khỏi URL. `localhost:4020/dev/login` vẫn còn nhưng không còn là đường đăng nhập của trang chờ.

## 4. Đọc số liệu `live()`

```bash
watch -n 2 "curl -s $A/$SID/live -H 'x-dev-staff: 00000000-0000-4000-8000-000000000001' | jq '{state,gen,issued,serving,waiting,preCount,redeemsPerSec,effectiveRate,brakeFactor,backlog,activeAdmissions,holdsPerSec,holdGlobal503PerSec,statusOriginRps,writerLagMs}'"
```

| Trường | Ý nghĩa (§10.1) | Bình thường | Cần làm gì khi lệch |
|---|---|---|---|
| `live` | Redis đang chạy đúng session này | `true` | `false` khi Redis mất `cfg` (đang khôi phục) hoặc session khác |
| `state`, `gen` | trạng thái trong Redis, số thế hệ | `gen` tăng khi mở cửa xong và khi khôi phục | `RECOVERING` quá 60 s: xem log controller |
| `issued`, `serving`, `waiting`, `preCount` | số đã phát, số đang gọi, người còn chờ, nhóm vào trước | | |
| `redeemsPerSec`, `calledPerSec`, `joinsPerSec` | trung bình 10 s | `redeemsPerSec` ≈ `effectiveRate` khi đủ người | thấp hơn nhiều: thiếu người được gọi (`backlog` nhỏ) hoặc đã chạm `maxActive` |
| `effectiveRate`, `brakeFactor` | `rate × brakeFactor` | `brakeFactor = 1` | < 1: phanh đang giảm tốc (§6.4) |
| `backlog`, `redeemRatio` | người đã gọi mà chưa đổi vé | ≤ `effectiveRate × 10` | |
| `activeAdmissions`, `maxActive` | người đang trong checkout | < 90 % `maxActive` | ≥ 90 %: bước đẩy N dừng |
| `holdsPerSec`, `holdBudget429PerSec`, `holdGlobal503PerSec` | van 2 | `holdsPerSec ≤ holdRate` | `holdGlobal503PerSec` cao kéo dài: giảm `rate` (§11.2) |
| `statusOriginRps` | `/status` thực sự tới origin | ~1 req/s qua nginx | > 50: cache không hoạt động |
| `writerLagMs` | độ trễ batch ghi `waiting_room_ticket` | < 2 000 ms | > 30 000 ms: controller tự `hardPause` |

`GET $A/$SID/report` cho báo cáo sau đợt (§11.3), `GET $A/$SID/flags` cho cờ nghi bot.

## 5. Diễn tập sự cố

### Redis failover / mất dữ liệu (§9.1)

```bash
pnpm dev:failover           # chỉ gửi sự kiện FAILOVER (như SNS ElastiCache) → controller đối soát
pnpm dev:failover --flush   # FLUSHALL Redis trước, rồi gửi sự kiện (mất dữ liệu)
```

Cần `INTERNAL_TOKEN` (có sẵn trong `.env.example`). Theo dõi `live()`: `live:false` hoặc `state: RECOVERING` → `ACTIVE` lại, `gen` tăng. Trong lúc khôi phục, queue-http trả `503 WR_RECOVERING`; `/status` vẫn ra bản cũ từ cache (bench nginx; `infra/local/nginx.conf` thì không, xem báo cáo benchmark mục bất thường). Sau đó kiểm tra PG không có admission trùng:

```bash
docker compose exec -T pg-wrcat psql -U dticket -d waitingroom -c \
  "SELECT customer_id, count(*) FROM waitingroom.waiting_room_admission WHERE session_id='$SID' GROUP BY 1 HAVING count(*) > 1;"
```

### Phanh sức khoẻ (§6.4)

```bash
# hold p95 600 ms → brakeFactor × 0.7 trong ≤ 5 s (đánh giá mỗi 5 nhịp)
curl -s -XPOST localhost:3000/internal/dev/health -H 'content-type: application/json' -d '{"holdP95Ms":600,"pgCpu":20,"api5xxPct":0}'
# api 5xx > 2 % → brakeFactor = 0 (dừng gọi số và đổi vé mới)
curl -s -XPOST localhost:3000/internal/dev/health -H 'content-type: application/json' -d '{"holdP95Ms":100,"pgCpu":20,"api5xxPct":5}'
# bình thường: tăng +0.1 mỗi 30 s. Health cũ hơn 30 s thì phanh giữ nguyên
curl -s -XPOST localhost:3000/internal/dev/health -H 'content-type: application/json' -d '{"holdP95Ms":100,"pgCpu":20,"api5xxPct":0}'
```

Route `/internal/dev/*` chỉ có khi không ở production (`APP_ENV` và `NODE_ENV` đều khác `production`). Ghi đè tay: `PATCH {"autoBrake": false}`.

### Controller đứng

`kill -STOP <pid controller>` rồi `kill -CONT` (pid: process `backend/bin/queue` không nghe cổng `:3000`; `lsof -nP -iTCP:3000 -sTCP:LISTEN -t` cho pid của queue-http): `serving` ngừng tăng, `/status` vẫn ra (cache), không ai mất chỗ.

## 6. Load test (k6)

```bash
pnpm load:stack
pnpm load wr-steady                       # 10 000 VU poll /status (mặc định local = 1/20 staging)
K6_VUS=2000 pnpm load wr-steady           # K6_VUS / K6_DURATION đổi quy mô
pnpm load wr-hold-abuse
pnpm load wr-redis-failover               # tự chạy `pnpm dev:failover --flush` ở giây 90
pnpm load:stop
```

Kịch bản: `prequeue-storm`, `open`, `steady`, `redeem-spike`, `hold-abuse`, `brake`, `redis-failover` (§12.2). Demo 1.000 người (`ccu.js`) chạy trên `pnpm dev`, không trên bench stack (xem `docs/benchmarks/2026-11-17-waiting-room-go-local.md` mục CCU cho lệnh k6). Chi tiết tham số: `tools/loadtest/wr/README.md`. Kết quả (gitignore): `tools/loadtest/wr/results/<run>.{summary.json,json.gz,analysis.json,k6.log,resources.log}`.
