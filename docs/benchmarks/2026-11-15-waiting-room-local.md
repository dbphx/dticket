# Benchmark local — Phòng chờ ảo (waiting room)

> Ngày đo: 2026-11-16 (plan 2026-11-15, Task 13) · Spec: `docs/superpowers/specs/dticket/06-waiting-room.md` §12.2, `05-platform-nfr.md` §5
> Công cụ: k6 0.54.0 (Docker), kịch bản ở `tools/loadtest/wr/`. Runbook: `ops/runbooks/waiting-room-local.md`.
>
> **Đọc trước:** mọi con số dưới đây đo trên **một laptop** (Apple M1 Pro, 8 nhân, 16 GB), nơi máy tạo tải (k6), Redis, PostgreSQL, nginx và toàn bộ process Node **dùng chung CPU và RAM**. Đây **không phải** năng lực production. Báo cáo này chứng minh tính đúng của thuật toán dưới tải thật và chỉ ra nút thắt sớm nhất; nó không chứng minh hệ thống chịu được 200.000 người chờ.

---

## 0. Tóm tắt

### Con số chính

| Chỉ số | Kết quả local | Ghi chú |
|---|---|---|
| Người chờ đồng thời giữ được (poll `/status` mỗi 3 s) | **5.000 VU** đạt mọi tiêu chí; 10.000 VU không đo sạch được: k6 tự bão hoà, dù origin vẫn 0,5 req/s | k6 tự bão hoà CPU ở 10.000 VU (590–730 % / 800 %) |
| Origin rps trên `/status` ở mức đó | **0,5 req/s** (tối đa 10 s), so với ngưỡng 50 | nginx cache 1 s + `stale-while-revalidate=2`, 2 origin |
| Dữ liệu `/status` cũ nhất | 2,6 s (p99 2,3 s) ở 5.000 VU | ngưỡng ≤ 3 s |
| Join p95 / p99 | **7 ms / 16 ms** ở 500 join/s (50.000 join trong 120 s); ở 1.000 join/s (100.000 join trong 120 s): **39 ms / 848 ms** | ngưỡng p95 ≤ 300 ms |
| Redeem thành công p95 / p99 | **0,7 s / 1,2–1,6 s** ở rate 70 (p50 8 ms) | đo giữa "bão" thử lại 1.800–1.900 req/s (mục 6, A3) |
| Độ chính xác van 1 (admission/s so với `rate × brakeFactor`) | 70/s: **0 %**; 300/s: **4,99 %** cả pha, cửa sổ 10 s xấu nhất **8,6 %**; 150/s: **0,3 %** (mọi cửa sổ 10 s đúng 150); phanh 0,49: 34,35/s so với 34,3 | PG `waiting_room_admission.redeemed_at` |
| Độ chính xác van 2 (đơn tạo thành công/s so với `holdRate` 150) | Redis đếm ≤ 162/s (trung bình 10 s, cận 165); **client thấy 155/s trung bình, cửa sổ 10 s xấu nhất 1.966 > cận 1.650 (+19 %)** | vượt do fallback in-process khi Redis chậm, mục 6, B1 |
| Thời gian khôi phục sau FLUSHALL + failover | **1,5 s** mất `live` → ACTIVE; 2,7 s từ lúc FLUSHALL | ~19.000 ticket, 18.600 admission; mục tiêu ≤ 60 s |
| Mở cửa (ACTIVE sau `open`) | 1,2 s với 5.029 người; 2,5 s với 20.124 người; 2,9 s với 50.233 người; **9,0 s với 100.530 người** | ngưỡng ≤ 5 s |

### Đạt / không đạt theo §12.2

| Kịch bản | Quy mô local cao nhất | Kết quả | Tiêu chí (§12.2, đã scale) | Lý do chính |
|---|---|---|---|---|
| `wr-prequeue-storm` | 100.000 join / 120 s (đỉnh 1.141 join/s) | **PASS** (biên ở 100.000; **tải chưa tới đủ**: k6 bỏ 5.723 iteration) | p95 join ≤ 300 ms, 5xx < 0,1 %, batch PG < 2 s | 100.000: chỉ 94.184 join tới nơi; batch PG trễ 1.983 ms; một lần khựng 7 s trùng lúc Redis chụp RDB (A8) |
| `wr-open` | 100.530 người nhóm trước | **FAIL** ở 100.000 (PASS tới 50.000) | ACTIVE ≤ 5 s; `/me` đỉnh ≤ N/10 req/s; seq nhóm trước < seq người sau | 100.530 người: ACTIVE sau 9,0 s (job mở cửa 8,4 s, mục 6, B4). Thứ tự seq đạt ở mọi mức. Đỉnh `/me` ≤ N/10 đạt **do cách dựng tải**: độ trải 0–20 s do k6 tạo, nên chỉ đo được độ trễ server dưới độ trải giả lập, không chứng minh sản phẩm trải đều (mục 3.2) |
| `wr-steady` | 5.000 VU (10.000 VU không đo sạch được) | **PASS** ở 5.000 | origin < 50 req/s; dữ liệu cũ nhất ≤ 3 s | 10.000 VU: k6 bão hoà, không đo được |
| `wr-redeem-spike` | 5.000 VU, rate 70 → 300 → 70; 3.000 VU, 70 → 150 → 70 | **FAIL** | admission/s ±5 % | Lên 150 và 300: đạt theo pha (0,3 % / 4,99 %). **Quay về 70 sau 150:** 55/s (−21 %): PG nghẽn khi bão thử lại (A3) và máy bão hoà (mục 3.4) |
| `wr-hold-abuse` | 3.000 VU, rate 100, holdRate 150 (và lượt nhẹ 1.500 VU, holdRate 100) | **FAIL** | 201/s ≤ holdRate; p95 đơn người thật ≤ 300 ms | Lỗi B1: van 2 vượt trần khi Redis chậm (+19 % cửa sổ 10 s). p95 người thật 901 ms (nặng) / 312 ms (nhẹ) |
| `wr-brake` | 2.000 VU, rate 70 | **PASS** | `brakeFactor` giảm ≤ 10 s, hồi dần | giảm sau 1,1 s; +0,1 mỗi 30–35 s |
| `wr-redis-failover` | 2.000 VU, rate 70 | **PASS** | không ai mất chỗ; ACTIVE ≤ 60 s; không admission trùng | 0/982 mất seq, 0/300 mất admission, 0 trùng |

### Kết luận ngắn

1. **Tính đúng giữ vững dưới tải:** không mất số, không trùng số, không admission trùng (kể cả sau FLUSHALL giữa lúc tải), nhóm vào trước luôn đứng trước, `/status` gần như không chạm origin.
2. **Hai lỗi thật (B1 và B4, Medium).** B1: van 2 chuyển sang limiter in-process khi lệnh Redis chậm hơn 250 ms, kể cả khi Redis vẫn sống. Dưới tải cao, việc này xảy ra hàng nghìn lần và cho tạo đơn vượt `holdRate`. B4: job mở cửa mất 8,4 s cho 100.530 người nhóm trước, nên ACTIVE sau 9 s, quá ngưỡng 5 s của §12.2.
3. **Một vấn đề thiết kế (A3, Medium):** khi van 1 là thứ giới hạn đổi vé, `redeemRatio` đo chính van 1 nên `backlog` §6.3 luôn ≈ 0. Nhóm "đã gọi mà chưa vào" phình quá `effRate × 10` (đo được 2.000 người, ~28–58 giây lượng người), và mọi người trong nhóm đó thử lại mỗi 0,5 s.
4. **Nút thắt đầu tiên trên laptop là máy tạo tải (k6)**, rồi tới CPU chung. Trong hệ thống, Redis (một luồng) chạm ~100 % ở pha rate 300. PG nghẽn ở pha mở cửa 100.000 người và khi bão thử lại sau lúc giảm `rate`; pool PG 10 kết nối mỗi queue-http cạn trước khi PG hết CPU. Không process Node nào chạm 100 %.

---

## 1. Máy, OS và stack

### Phần cứng và OS

| | |
|---|---|
| Máy | Apple M1 Pro, 8 nhân CPU (6 performance + 2 efficiency), 16 GB RAM |
| OS | macOS 26.2 (25C56) |
| Docker | OrbStack 2.2.3, Docker Engine 29.4.0; VM Linux được 8 CPU, 7,8 GiB RAM |
| Tình trạng máy khi đo | Không riêng cho benchmark: IDE và ứng dụng khác vẫn chạy. RAM host gần đầy (15 GB dùng, ~7,8 GB nén, < 100 MB trống); load average 8–13 |

### Phần mềm

| Thành phần | Phiên bản / cấu hình | Số process |
|---|---|---|
| Node.js | 24.22.1 | |
| `queue-http` (NestJS 11.2.10 + Fastify 5.12.8, ioredis 5.11.1, pg 8.23.1, jose 5.10.0) | `node apps/queue/dist/main.mjs`, `WR_ROLE=http`, `:3000` và `:3001`; pool PG mặc định `max 10`, connect/query timeout 3 s | **2** |
| `queue-controller` | `node apps/queue/dist/main.mjs`, `WR_ROLE=controller` | **1** (leader) |
| `api-stub` (AdmissionGuard + van 2) | `node apps/api-stub/dist/main.mjs`, `:4020`, `API_TASK_COUNT=1` | **1** |
| `mock-identity` | `node tools/mock-identity/dist/main.mjs`, `:4010` (chỉ dùng để phát token trước mỗi lượt) | 1 |
| Redis | 7.4.12 (`redis:7-alpine`), `noeviction`, không persistence tuỳ chỉnh | 1 container |
| PostgreSQL | 16.16 (`postgres:16-alpine`), cấu hình mặc định (`max_connections 100`, `shared_buffers 128MB`, `synchronous_commit on`) | 1 container |
| nginx (giả CDN + ALB) | 1.27.5, `tools/loadtest/wr/nginx.bench.conf`, `worker_processes auto` (8) | 1 container |
| k6 | `grafana/k6:0.54.0` trong Docker, `--add-host=host.docker.internal:host-gateway` | 1 container mỗi lượt |

- **Build:** `tools/loadtest/wr/build.mjs` bundle mỗi service bằng esbuild (lấy từ `tsx`) thành `dist/main.mjs`. Package `@dticket/*` được bundle vào, dependency npm để ngoài. Chạy bằng `node`, không `tsx`, không watch. Lý do phải tự bundle: các package workspace trỏ thẳng vào nguồn TypeScript và `tsc` đang `noEmit`, nên không có `dist` sẵn.
- **Môi trường:** `NODE_ENV=development` (production từ chối adapter mock), adapter mock cho identity, Turnstile, metrics, staff auth. `LOG_LEVEL=warn` cho api-stub và mock-identity: hai service Fastify này vốn log mọi request ở mức `info`, nên task này thêm biến `LOG_LEVEL`. queue-http và controller không log theo request; chỉ log sự kiện và cảnh báo.
- **nginx bench** khác `infra/local/nginx.conf` ở các điểm: hai upstream queue-http (round robin); keepalive tới upstream; `worker_connections 40000`; tắt access log; `proxy_cache_use_stale` thêm `http_500/502/503/504` và **bỏ** `updating` (mục 6, A1 và A2). Cache `/status` giữ nguyên: key theo URI, `proxy_cache_lock on`, TTL lấy từ `Cache-Control: s-maxage=1, stale-while-revalidate=2`.
- **Đường đi của tải:** k6 (container) → `host.docker.internal:8080` (port-forward của OrbStack) → nginx (container) → `host.docker.internal:3000/3001/4020` → Node trên macOS → Redis/PG (container, cổng publish). Mỗi request đi qua ranh giới VM ↔ host hai lần. Production không có bước này.
- Dựng và dừng: `tools/loadtest/wr/run-stack.sh` / `stop-stack.sh` (`pnpm load:stack` / `pnpm load:stop`).

---

## 2. Phương pháp

- **Mỗi kịch bản một session mới.** `setup()` kết thúc mọi session đang sống, tạo session qua admin API, rồi đẩy tới trạng thái cần (`open-prequeue`, `open`) và chờ `live().state` xác nhận. `teardown()` gọi `end` (force).
- **Token:** `gen-tokens.ts` gọi `POST /dev/token` song song (64 luồng, ~7.000 token/s), `customerId` uuidv7, `phoneVerified=true`. Mỗi lượt sinh lại vì token sống 15 phút. k6 đọc qua `SharedArray`.
- **Khách hàng mô phỏng như trang chờ:** join (Turnstile mock `pass`) → poll `/status` mỗi 3 s ± 20 % → khi `seq ≤ serving` thì redeem, theo `retryAfterMs` khi `429`. Khi `gen` đổi thì chờ ngẫu nhiên 0–20 s rồi `GET /me`. Gặp `503` thì thử lại sau ~5 s.
- **Giám sát:** một VU riêng đọc `GET /admin/.../live` mỗi 1 s và ghi các gauge §10.1 thành metric k6. `run-scenario.sh` lấy mẫu `docker stats` và `ps` mỗi 2 s. Lưu ý: `ps %cpu` trên macOS là trung bình trượt, nên số của process Node bị làm mượt; `docker stats` là tức thời.
- **Hai lớp kiểm tra:** `thresholds` của k6 cho những tiêu chí k6 tự thấy. `analyze.mjs` chạy sau mỗi lượt cho những tiêu chí cần PG hoặc chuỗi theo giây: admission mỗi giây từ `waiting_room_admission.redeemed_at`, thứ tự seq so với `waiting_room_open_batch`, trùng lặp, đối chiếu seq của từng VU với `waiting_room_ticket`. Một lượt chỉ PASS khi cả hai lớp đạt.
- **Quy tắc kết luận:** verdict trong báo cáo dựa trên **tiêu chí §12.2** (đã scale). Có một ngoại lệ: lúc chạy, `open.js` còn hai threshold k6 do task này tự thêm, không có trong §12.2 (p95 join và p95 `/me` ≤ 300 ms). Lượt `open` 50.000 trượt hai threshold đó nhưng vẫn được ghi PASS theo §12.2. Hai threshold này đã bị bỏ khỏi `open.js` sau đợt đo, nên quy tắc "cả hai lớp đạt" nay khớp với verdict.
- **Scale:** mặc định local = 1/20 staging với tiêu chí phụ thuộc N (`steady` 10.000 VU, `open` 5.000, `prequeue-storm` 5.000), rồi tăng dần. Các tiêu chí về tốc độ (van 1, van 2, phanh) giữ nguyên số của staging. Tiêu chí đã scale: `wr-open` "đỉnh `/me` ≤ 10.000 req/s với 100.000 người" thành **≤ N/10 req/s**. `wr-prequeue-storm` nén 5 phút còn 120 s, nên tốc độ đến bằng 2,5 lần mức staging scale theo N; ở N = 100.000, 30 s cuối là 1.000 join/s, đúng mức đỉnh staging.

---

## 3. Kết quả theo kịch bản

Độ trễ tính bằng ms, đo ở k6 (gồm cả đường Docker ↔ host). "rps" là số request mỗi giây đồng hồ, trung bình / tối đa.

### 3.1 `wr-prequeue-storm`

**Tham số:** session PREQUEUE (`prequeueAt` = lúc tạo, `opensAt` +1 h, rate 70). Executor `ramping-arrival-rate`: 70 % N đều trong 90 s, 30 % N trong 30 s cuối. Một iteration là một khách, một lần `POST /wr/v1/join`.

| N (join) | Tốc độ đến (pha 1 / pha 2) | Join rps tb / max | p50 | p95 | p99 | max | 5xx | Batch PG trễ tối đa | Ticket PRE trong PG | Kết quả |
|---|---|---|---|---|---|---|---|---|---|---|
| 5.000 | 39 / 50 /s | 41 / 51 | 6,2 | 12,5 | 19,9 | 178 | 0 | 748 ms | 5.004 / 5.004 | PASS |
| 20.000 | 156 / 200 /s | 165 / 204 | 3,7 | 9,2 | 16,4 | 213 | 0 | 917 ms | 20.017 / 20.017 | PASS |
| 50.000 | 389 / 500 /s | 413 / 507 | 2,1 | 7,0 | 15,9 | 246 | 0 | 823 ms | 49.954 / 49.954 | PASS |
| 100.000, **tải chưa tới đủ** (94.184 tới nơi; k6 bỏ 5.723 iteration vì không cấp VU kịp) | 778 / 1.000 /s | 778 / 1.141 | 1,8 | 39 | 848 | 10.596 | 0 | **1.983 ms** | 94.184 / 94.184 | PASS (biên, tải chưa tới đủ) |

**Tài nguyên (100.000):** mỗi queue-http p95 ~32 %; Redis p50 12 %, p95 40 %, **max 124 %**; PG p95 39 %; k6 p95 147 %, max 391 %.

**Khựng 7 s ở 100.000:** trong pha 1.000 join/s, số join mỗi giây rơi `1001 → 450 → 491 → 994 → 470 → 375 → 91 → 10 → 179 → 227 → 1046` (06:13:01–06:13:11 UTC). Thời điểm bắt đầu trùng đúng log Redis `10000 changes in 60 seconds. Saving...` (06:13:02.085, fork RDB). Nguyên nhân chưa tách được: fork trên VM đang thiếu RAM, flush batch, hay k6. Batch PG trễ tối đa 1.983 ms, sát ngưỡng 2 s (mục 6, A8).

**Tài nguyên (50.000):** mỗi queue-http ~22 % CPU (trung bình trượt `ps`), Redis 6–11 %, PG 4–9 %, k6 11–52 %, nginx 2–6 %. Batch ghi PG giữ trễ dưới 1 s; số ticket trong PG khớp đúng số join thành công.

**Nhận xét:** join rẻ. 500 join/s chỉ dùng chưa tới một phần tư CPU của hai process queue-http. Một join gồm verify JWT EdDSA, rate limit theo tài khoản, Lua join, ký ticket HMAC, đẩy batch và luật nghi bot (bất đồng bộ). Mọi VU đi ra từ một IP (container k6), nên luật cờ theo IP/subnet bật liên tục. Việc này cũng có chi phí ghi `waiting_room_flag` và đã nằm trong số đo.

### 3.2 `wr-open`

**Tham số:** session PREQUEUE. Mỗi VU giữ `PER_VU` khách, join vào thời điểm ngẫu nhiên trong 55 s đầu. Ở giây 60, `opener` gọi `open` và đọc `live()` mỗi 100 ms tới khi ACTIVE. Cùng lúc `late` join thêm N/10 khách trong 10 s. Sau khi `gen` đổi, mỗi khách nhóm trước gọi `/me` sau một độ trễ ngẫu nhiên đều trong 0–20 s.

| N nhóm trước | VU | `open` → OPENING | `open` → ACTIVE | Job mở cửa (`audit_log.durationMs`) | `/me` đỉnh (giới hạn N/10, xem lưu ý) | `/me` p95 / p99 | Seq nhóm trước | Seq người sau | Kết quả |
|---|---|---|---|---|---|---|---|---|---|
| 5.029 (5.000 + 29 khách `late` vào kịp PREQUEUE) | 500 + 50 | 1.019 ms | **1.228 ms** | 255 ms | 286 /s (500) | 11 / 22 | 1…5.029 | 5.030…5.480 | PASS |
| 20.124 | 2.000 + 50 | 741 ms | **2.536 ms** | 1.815 ms | 1.035 /s (2.000) | 11 / 32 | 1…20.124 | 20.125…22.001 | PASS |
| 50.233 | 2.000 + 500 (25 khách/VU) | 519 ms | **2.904 ms** | 2.347 ms | 3.753 /s (5.000) | 1.161 / 2.177 | 1…50.233 | 50.234…54.606 | PASS (§12.2)¹ |
| 100.530 | 2.000 + 500 (50 khách/VU) | 600 ms | **8.998 ms** | **8.376 ms** | 4.838 /s (10.000) | 2.150 / 6.468 | 1…100.530 | 100.531…109.311 | **FAIL** |

- **Thứ tự công bằng:** mọi seq nhóm trước nằm trong đoạn `[base_seq, base_seq + size − 1]` của `waiting_room_open_batch`; mọi khách join sau khi mở cửa (nhận seq ngay) có seq lớn hơn. Không ai ở nhóm trước còn `seq NULL`, không seq trùng.
- `open → OPENING` gồm tới 1 s chờ nhịp controller đọc trạng thái PG (admin chỉ ghi PG, §7.7).
- Lượt 5.000 có lỗi harness: 2 VU nhận `vu.idInTest` > 500 nên bỏ qua 20 khách (4.980 khách nhóm trước được kiểm tra, cộng 49 khách `late` vào nhóm trước). Đã sửa sau lượt này (dùng `scenario.iterationInTest`). Kết quả vẫn hợp lệ.
- ¹ Lượt 50.000 không đạt hai threshold k6 do task này tự thêm, không có trong §12.2: p95 join và p95 `/me` ≤ 300 ms (`/me` p95 1.161 ms khi đỉnh 3.753 req/s). Mọi tiêu chí §12.2 đều đạt. Hai threshold này đã bị bỏ (mục 2, quy tắc kết luận).
- **Tiêu chí "đỉnh `/me` ≤ N/10" ở đây không chứng minh sản phẩm trải đều lượt gọi.** Độ trải 0–20 s là do script k6 tạo bằng `Math.random()` của k6, không phải code trang chờ chạy thật. Độ trễ đều trong 0–20 s cho trung bình khoảng N/20 req/s, nên cận N/10 **gần như chắc chắn đạt do cách dựng tải**. Thêm vào đó, mỗi VU gửi `/me` của các khách mình **lần lượt từng cái**: một `/me` chậm đẩy lùi các lượt sau, nên đỉnh còn bị kìm thấp hơn. Cột "`/me` đỉnh" và "`/me` p95/p99" vì vậy chỉ cho biết **độ trễ và thông lượng của server dưới một độ trải giả lập**. Việc trang chờ thật có trải đều hay không do unit test của `GenWatcher` và e2e kiểm, không do benchmark này.
- **Các số trên đo với jitter cũ của script:** độ trễ `Math.random() × 20 s`, poll `/status` 3 s ± 20 %. Sau đợt đo, `open.js` đã đổi sang chép đúng quy tắc của trang chờ, có dẫn nguồn: `GenWatcher.observe` trong `apps/waiting-page/src/queue-client.ts` (`floor(random() × GEN_DELAY_MS)`, `GEN_DELAY_MS = 20_000` ở `main.ts`), và poll `POLL_MS = 3_000` ± `JITTER = 0.1`. Phân bố độ trễ `/me` giống hệt (đều trong 0–20 s); chỉ jitter của poll hẹp lại từ ±20 % xuống ±10 %. Benchmark không chạy lại.
- **Job mở cửa không tuyến tính:** 5.029 → 255 ms; 20.124 → 1.815 ms; 50.233 → 2.347 ms; 100.530 → **8.376 ms**. Ở 100.000, PG lên p95 112 %, max 149 %, trong lúc job ghi `waiting_room_ticket` theo lô 5.000 (đồng bộ) và 100.000 `/me` đổ về. **ACTIVE sau 9,0 s, không đạt ≤ 5 s** (mục 6, B4).
- Ở 100.000, 25 lần `/me` hết hạn 30 s phía k6 (`wr_pre_no_seq` = 25, `/me` p99 6,5 s). Trang chờ thật sẽ thử lại; harness không thử lại. Seq của 99.975 khách còn lại đều đúng.
- 12 (50.000) và 18 (100.000) lần join ngay sau `open` nhận `503 WR_RECOVERING` vì chạm trần số (mục 6, B3).

### 3.3 `wr-steady`

**Tham số:** session ACTIVE, rate 70. Mỗi VU là một khách: join một lần trong lúc tăng VU (60 s), rồi poll `/status` mỗi 3 s ± 20 % trong `DURATION_S`. Không redeem. Giám sát `live().statusOriginRps` mỗi 1 s. "Tuổi" dữ liệu = thời điểm k6 nhận body trừ `updatedAt` trong body.

| VU | Thời gian giữ | `/status` rps tb / max | p50 | p95 | p99 | max | Origin rps max | Tuổi p99 / max | Lỗi | CPU k6 p50 / max | RAM k6 | Kết quả |
|---|---|---|---|---|---|---|---|---|---|---|---|---|
| 2.000 | 120 s | 555 / 735 | 0,7 | 2,5 | 9,7 | 390 | 0,5 | 2,35 s / 2,77 s | 0 | 34 % / 105 % | 835 MiB | PASS |
| 5.000 | 120 s | 1.387 / 2.031 | 0,6 | 3,6 | 25,5 | 863 | 0,5 | 2,34 s / 2,59 s | 0 | 69 % / 276 % | 2,0 GiB | PASS |
| 10.000 | 180 s | 1.376 / 5.129 | 160 | 1.847 | 2.975 | 30.760 | 47,7 | 13,7 s / 33 s | 8 timeout `/status`, 2 timeout join | **591 % / 734 %** | 4,2 GiB | FAIL (môi trường) |
| 10.000, k6 trong mạng compose (gọi thẳng `http://nginx`) | 180 s | 2.551 / 5.966 | 5,3 | 533 | 1.057 | 3.744 | 0,5 | 3,87 s / 7,1 s | 0 | 382 % / 820 % | 4,2 GiB | FAIL (môi trường) |

- **5.000 VU là mức cao nhất đo sạch.** Origin gần như cố định 0,5 req/s, vì nginx gom mọi request về một key cache 1 s cộng `stale-while-revalidate`.
- **10.000 VU không đo được hệ thống, chỉ đo được laptop.** k6 dùng 6–7 trên 8 nhân và 4,2 GiB trên 7,8 GiB của VM. Một response cache hit mất p50 160 ms. Tốc độ `/status` đạt được (1.376 rps tb) **không tăng** so với 5.000 VU, dù số VU gấp đôi: k6 không phát kịp. Khi mọi thứ tranh CPU, `proxy_cache_lock` của nginx giữ request quá `proxy_cache_lock_timeout` (5 s) rồi thả thẳng về origin mà không cache. Vì thế origin lên tới 47,7 req/s (mục 6, A4). Tài nguyên phía hệ thống lúc đó còn thấp: mỗi queue-http ≤ 17 %, Redis ≤ 30 %, PG ≤ 33 %, nginx ≤ 61 %.
- **Lượt 10.000 thứ hai, bỏ port-forward của OrbStack** (k6 gọi thẳng nginx trong mạng compose): `/status` đạt 2.551 rps tb (lý thuyết 3.333), origin vẫn **0,5 req/s**. k6 vẫn dùng 382–820 % CPU. Tuổi dữ liệu p99 3,87 s gồm cả thời gian response nằm chờ trong k6 (p95 latency 533 ms cho một cache hit). Origin không đổi, nginx ≤ 48 %, nên phần cũ thêm nằm ở phía client, không ở hệ thống. Không kết luận được tiêu chí "≤ 3 s" ở 10.000 VU trên máy này.
- Lượt 2.000 đầu tiên có một mẫu tuổi 41,5 s ngay request đầu: bản cache cũ từ lúc nhàn rỗi bị phục vụ không giới hạn. Đây là lỗi giả lập CDN; đã sửa trong cấu hình bench và chạy lại (mục 6, A2).

### 3.4 `wr-redeem-spike`

**Tham số:** session ACTIVE, `maxActive` 100.000 (để trần `rate × 300` không chặn bước đẩy khi quay về 70), `burst` tự tính (`rate × 2`), `autoBrake` bật nhưng không có health nên `brakeFactor` = 1 suốt lượt. Pha: 30 s khởi động + 45 s ở 70 → `PATCH rate 300` (confirm) → 45 s → `PATCH rate 70` → 45 s. 5.000 VU chạy liên tục, mỗi iteration một khách mới. Độ chính xác tính từ PG, bỏ 15 s đầu mỗi pha.

| Pha | Mục tiêu | Thực tế (PG, cả pha) | Sai số | Trung bình 10 s | Sai số 10 s xấu nhất |
|---|---|---|---|---|---|
| 70 | 70/s | 70,0/s | 0 % | 70; 70; 70; 70; 70; 70 | 0 % |
| 300 | 300/s | 285,0/s | **4,99 %** | 304,7; 295,8; 274,1 | **8,6 %** |
| 70 (về lại) | 70/s | 69,4/s | 0,8 % | 68,1; 71,0 | 2,7 % |


**Lượt thứ hai, 3.000 VU, 70 → 150 → 70** (mức máy còn chịu được khi tăng):

| Pha | Mục tiêu | Thực tế (PG, cả pha) | Sai số | Trung bình 10 s | Sai số 10 s xấu nhất |
|---|---|---|---|---|---|
| 70 | 70/s | 70,0/s | 0 % | 70; 70,1; 70; 70; 70 | 0,14 % |
| 150 | 150/s | 149,6/s | **0,3 %** | 150; 150 | 0 % |
| 70 (về lại) | 70/s | **55,2/s** | **21,2 %** | 41,8; … | **40,3 %** |

Khi quay về 70, nhóm "đã gọi mà chưa vào" đang lớn (A3), và cả 3.000 VU thử lại ở sàn 500 ms: redeem tới 3.397 req/s. PG lên p95 156 %, max 184 %; Redis max 129 %; k6 tới 703 %. Pool PG của queue-http hết chỗ: ~720 `admission sign/insert failed`, 196 `settle: PG lookup failed`. Mỗi lần INSERT lỗi thì admission bị rollback, nên số admission/s rơi dưới mục tiêu. Không bật `pg_stat_statements`, nên chưa phân bổ được CPU PG theo câu lệnh. Ứng viên: INSERT admission đồng bộ, upsert batch ticket, ghi `waiting_room_flag` (227.000 dòng vì một IP), và lần đọc `activeAdmissions` mỗi 5 s của controller (`SELECT *` gồm cả JWT, ~14.000 dòng).

| Endpoint (rate 300) | n | p50 | p95 | p99 | rps tb / max | Ghi chú |
|---|---|---|---|---|---|---|
| join | 26.667 | 1.030 | 3.958 | 6.876 | 158 / 2.278 | |
| redeem (mọi kết quả) | 113.714 | 770 | 5.354 | 7.529 | 677 / 2.150 | 22.002 × 200, 91.124 × 429, 567 × 503, 21 timeout |
| redeem 200 | 22.002 | 1.842 | 5.960 | 8.337 | | |
| `/status` | 202.045 | 3,7 | 1.015 | 4.151 | 1.203 / 2.580 | |

**Tài nguyên:** PG p95 93 %, max 102 % (một nhân); **Redis p95 95 %, max 108 % (một luồng, bão hoà)**; nginx p95 198 %; mỗi queue-http p95 75–77 %; controller p95 42 %; k6 p50 228 %, max 639 %. Tổng nhu cầu CPU vượt 8 nhân.

- Pha 70 bám **tuyệt đối** (70,0/s, mọi cửa sổ 10 s đúng 70). Pha 300 đạt trung bình cả pha ở biên (4,99 %), nhưng cửa sổ 10 s cuối chỉ 274/s. Theo giây thì rất giật: 16 → 733 → 56 → 770 → 29 → 743 admission/s. Cả máy bão hoà nên event loop và Redis đứng từng nhịp; bucket van 1 (burst 600) tích token rồi xả một lượt.
- Cuối pha 300, `waiting` rơi từ ~2.000 xuống 190. Hàng gần cạn vì k6 không đưa khách mới vào kịp (join p50 1 s). Cửa sổ 274/s vì vậy một phần là **thiếu cầu do máy tạo tải**, không chỉ do van 1.
- **567 redeem `503`** là pool PG của queue-http hết chỗ: `timeout exceeded when trying to connect` sau 3 s, rồi INSERT admission đồng bộ thất bại, rollback, trả 503. Thiết kế fail-safe hoạt động đúng (không admission nào mất hay trùng). Cùng nguyên nhân: 315 lần `/status` không đọc được session từ PG (vẫn trả từ Redis), và **một `500` ở `GET /admin/.../live`** (mục 6, B2).
- 6 lần `23505` (UNIQUE `session_id, customer_id, seq`) trong log: một lần INSERT đã commit nhưng mất phản hồi, lần thử sau va UNIQUE, rồi `settle` nhận dòng PG (5 dòng "admission settled from PG"). Đây là ràng buộc làm đúng việc, không phải admission trùng.
- **Verdict FAIL (biên):** tiêu chí ±5 % đạt ở mức trung bình pha nhưng không đạt ở cửa sổ 10 s, và lượt đo bị nhiễu nặng vì máy bão hoà. Lượt 150 cho thấy van 1 bám chính xác khi máy còn dư (0,3 %), nhưng khi giảm `rate` thì bão thử lại (A3) cộng PG nghẽn làm admission rơi 21 %. Phần sau là hành vi hệ thống thật (thiết kế A3 và pool PG B2), dù bị phóng đại vì k6 chạy chung máy.

### 3.5 `wr-hold-abuse`

**Tham số:** session ACTIVE, rate 100, `holdRate` 150, `holdBudget` 6, `maxActive` 100.000. 3.000 VU trong 150 s. Mỗi khách: chờ, redeem, rồi
- người thật (19/20): tạo 1 đơn, 50 % tạo thêm 1 đơn sau 3–6 s (≈ 1,5 đơn mỗi admission). `503 INVENTORY_BUSY` thì thử lại sau 1 s, tối đa 5 lần;
- bot (mỗi khách thứ 20): `POST /v1/me/orders` mỗi 100 ms trong 30 s.

Nhu cầu ≈ 95 × 1,5 + 5 × 6 ≈ 172 đơn/s, lớn hơn `holdRate`, nên van 2 phải chặn.

| Chỉ số | Giá trị | Tiêu chí | |
|---|---|---|---|
| Đơn 201 mỗi giây (client, giây trọn) | tb **155,4**, p50 152, p95 251, max 356 | ≤ 150 | **vượt** |
| Đơn 201 trong cửa sổ 10 s xấu nhất (client) | **1.966** | ≤ 150 × 11 = 1.650 (cận lý thuyết của token bucket dung lượng 150) | **vượt 19 %** |
| `live().holdsPerSec` (Redis, tb 10 s) | max 162, p95 152 | ≤ 165 | đạt |
| `live().holdGlobal503PerSec` | tb 228, max 366 | (van 2 có chặn) | |
| Đơn theo loại | người thật 21.494; bot 6.964 (852 bot) | | bot ≈ 8,2 đơn/bot |
| Trạng thái đơn | 28.458 × 201, 99.449 × 429 (`HOLD_BUDGET_EXCEEDED`), 42.728 × 503 (`INVENTORY_BUSY`) | | |
| p95 / p99 đơn của người thật | **901 / 1.758 ms** (p50 117) | p95 ≤ 300 ms | **không đạt** |
| p95 / p99 đơn của bot | 609 / 1.092 ms | | |
| Admission | 17.037 | | |

**Tài nguyên:** api-stub p50 37 %, max 72 %; queue-http p95 47–55 %; Redis p95 42 %; PG p95 54 %; k6 p50 147 %, max 586 %.

**Tại sao vượt `holdRate`.** Log api-stub có **7.169 dòng** `admission guard: Redis unreachable, valve 2 in process { err: 'hold_budget.lua: timed out after 250 ms' }` và 7.792 dòng tương tự cho danh sách thu hồi. Redis không sập: CPU Redis chỉ ~42 %. Lệnh chậm hơn 250 ms vì process api-stub và cả máy đang tranh CPU. Mỗi lần như vậy, `HoldValve.check` chuyển sang limiter in-process (`holdRate / API_TASK_COUNT` = 150/s). Limiter này **cộng thêm** vào bucket Redis, trong khi lệnh Lua bị bỏ chờ có thể vẫn commit trong Redis. Bot còn được 8,2 đơn mỗi người, nhiều hơn `holdBudget` 6, vì ngân sách theo người cũng tách làm hai nơi. Chi tiết và mức độ: mục 6, B1.

**Verdict FAIL:** vượt `holdRate` (lỗi B1), và p95 đơn người thật 901 ms. Phần p95 chủ yếu do máy bão hoà, không đủ để kết luận về `api`. 

**Lượt nhẹ (1.500 VU, rate 70, holdRate 100):** 201/s trung bình **94,0**, max một giây 199 (≤ 2 × holdRate). Cửa sổ 10 s xấu nhất **1.100 = đúng cận** 100 × 11. `live().holdsPerSec` max ≤ 110. Van 2 vẫn rơi về in-process ~815 lần nhưng chưa đẩy tổng qua cận. p95 / p99 đơn người thật **312 / 760 ms**: vẫn trên 300 ms một chút. Một process api-stub phục vụ ~950 req/s `POST /v1/me/orders` (đa số là bot bị 429) ở ~57 % CPU. Kết luận: B1 chỉ lộ ra khi độ trễ Redis phía `api` thường xuyên vượt 250 ms, đúng tình huống đỉnh tải.

### 3.6 `wr-brake`

**Tham số:** session ACTIVE, rate 70, `autoBrake` bật, 2.000 VU đi qua join → chờ → redeem trong 180 s. VU `health` gửi `POST /internal/dev/health {holdP95Ms, pgCpu 20, api5xxPct 0}` mỗi 1 s: 120 ms bình thường, **600 ms** từ giây 40 trong 8 s.

**Sai khác so với staging:** api-stub không có nút bơm trễ, và local không có CloudWatch. Vì vậy kịch bản bơm **số đo** p95 = 600 ms qua MetricsProvider dev (Redis), không làm đường giữ chỗ chậm thật. Nó kiểm phản ứng của controller và tác động lên admission, không kiểm khâu đo.

| Sự kiện | Thời điểm (từ lúc bơm) | `brakeFactor` |
|---|---|---|
| Bơm p95 600 ms | 0 s | 1 |
| Phanh lần 1 | **+1,1 s** | 0,7 |
| Phanh lần 2 (lần đánh giá 5 s kế tiếp, vẫn trong 8 s bơm) | +6,1 s | 0,49 |
| Hồi | +36,5 s / +66,6 s / +97,8 s / +132,3 s | 0,59 / 0,69 / 0,79 / 0,89 |

- Khoảng cách giữa các bước hồi: 30,4; 30,1; 31,2; 34,5 s. Đúng "+0,1 mỗi 30 s"; độ trễ thêm đến từ lưới đánh giá 5 nhịp.
- **Admission thực tế theo phanh:** 70,1/s trong 20 s trước khi bơm, **34,35/s** trong 20 s sau (`70 × 0,49 = 34,3`).
- Redeem thành công p50 / p95 / p99: 9 / 736 / 1.232 ms. Lượt có 349.000 request redeem (97 % là `429`) cho 9.180 admission (mục 6, A3).
- **PASS.**

### 3.7 `wr-redis-failover`

**Tham số:** session ACTIVE, rate 70, `maxActive` 100.000, 2.000 VU trong 240 s. Ở giây ~90, `run-scenario.sh` chạy `pnpm dev:failover --flush`: FLUSHALL Redis, rồi `POST /internal/redis-events {type: FAILOVER}`. `checker` (giây 165) join lại 300 khách đầu tiên (đã được vào trước sự cố). `monitor` đọc `live()` mỗi 0,5 s.

| Kiểm tra | Kết quả |
|---|---|
| FLUSHALL → `live()` mất (`live:false`) | phát hiện sau ~1 s |
| Mất `live` → ACTIVE lại | **1.532 ms** (FLUSHALL → ACTIVE: 2.714 ms) |
| Seq trước và sau (VU gọi `/me` sau khi `gen` đổi) | **982 giữ nguyên, 0 mất** |
| Khách đã có admission trước sự cố, join lại | **300 / 300 nhận lại `ADMITTED`** kèm admission cũ |
| Seq của mọi lần join so với `waiting_room_ticket` | 18.626 khách, 0 lệch, 0 thiếu |
| Admission trùng (cùng khách + seq; khách có ≥ 2 admission; seq admission trùng) | 0 / 0 / 0 |
| Seq ticket trùng | 0 |
| `503` trong lúc khôi phục | 1.823 redeem, 4 join (đúng thiết kế: `WR_RECOVERING`) |
| Redeem 200 p50 / p95 / p99 | 8 / 705 / 1.609 ms |

**Quy mô khôi phục:** khoảng 19.000 ticket và 18.600 admission dựng lại từ PG trong ~1,5 s. Spec đặt mục tiêu ≤ 60 s cho 200.000 bản ghi. Nếu tuyến tính, 200.000 bản ghi sẽ mất cỡ 15–20 s trên máy này, nhưng chưa đo trực tiếp.

**PASS.**

---

## 4. Nút thắt đầu tiên

| Kịch bản | Thứ bão hoà đầu tiên | Bằng chứng |
|---|---|---|
| `wr-steady` 10.000 VU | **k6 (máy tạo tải)** | k6 591–734 % CPU / 800 %, 4,2 GiB / 7,8 GiB; `/status` cache hit p50 160 ms; rps không tăng khi VU gấp đôi; Node ≤ 17 %, Redis ≤ 30 % |
| `wr-redeem-spike` pha 300 | **CPU chung**: k6 (tới 639 %) + **Redis 1 luồng (~100 %)** + PG (~100 % một nhân) + nginx (~200 %) | join p50 1 s; pool PG của queue-http hết chỗ (567 × 503); admission theo giây giật |
| `wr-hold-abuse` | CPU chung (k6 tới 586 %) → **Redis trả lời chậm hơn 250 ms ở phía api-stub** | 7.169 lần van 2 rơi về in-process; Redis CPU chỉ 42 %, nên chậm là do xếp hàng ở client/event loop, không phải Redis quá tải |
| `wr-open` 100.000 | **PG** (job mở cửa ghi lô đồng bộ cộng 100.000 `/me`) | PG p95 112 %, max 149 %; job 8,4 s |
| `wr-redeem-spike` 150 → 70 | **PG + pool PG của queue-http** khi bão thử lại | PG max 184 %; ~720 INSERT admission lỗi vì hết kết nối |
| `prequeue-storm` ≤ 50.000, `open` ≤ 50.000, `brake`, `failover` | không bão hoà | CPU mọi process < 65 % (riêng `open` 50.000 PG max 146 %) |

**Kết luận:** trên laptop này, **k6 chạm trần trước**. Ở 5.000–10.000 VU, k6 dùng phần lớn CPU. Trong các process của hệ thống, cái đầu tiên tới 100 % là **Redis** (một luồng) ở pha rate 300 với 5.000 khách và ~2.000 redeem/s. Ngay sau đó là **pool PG mặc định 10 kết nối** của queue-http: INSERT admission đồng bộ phải chờ kết nối quá 3 s. Không process Node nào chạm 100 % trước những thứ trên. Mỗi queue-http tối đa ~96 % ở pha 300.

Nguồn tải lớn nhất lên Redis và queue-http không phải số người chờ mà là **redeem bị `429` thử lại**: 1.800–3.800 req/s cho 70 admission/s (mục 6, A3).

---

## 5. Ngoại suy sang production (ƯỚC TÍNH, không phải số đo)

| Mục tiêu (spec) | Local đo được | Ước tính cho production | Độ tin cậy |
|---|---|---|---|
| 200.000 người chờ thiết kế, 50.000 đồng thời (`05` §5.1: ~33.000 người trong phòng chờ) poll mỗi 3 s | 5.000 VU, origin 0,5 req/s | Tải `/status` lên origin **không phụ thuộc số người chờ** khi CDN gom request (một key, TTL 1 s): ~1–2 req/s mỗi edge/Origin Shield. 200.000 người = ~67.000 req/s ở CDN, việc của CloudFront | Cao cho origin; **không** chứng minh gì về CloudFront |
| 70 admission/s (van 1) | 70,0/s chính xác tuyệt đối ở pha 70; giữ được khi phanh (34,35 so với 34,3) | Đạt. 300/s chỉ ở biên trên laptop bão hoà | Cao ở 70, trung bình ở 300 |
| ~3.000 đơn/phút = 50 đơn/s, van 2 `holdRate` 150/s | Redis đếm đúng ≤ 150/s; client thấy vượt tới +19 % khi Redis chậm | **Sẽ vượt** `holdRate` trong production nếu độ trễ Redis ở `api` vượt 250 ms lúc đỉnh, và vượt nhiều hơn với 40 task `api`: mỗi task được `holdRate/40`, nhưng tổng in-process đã cộng đè lên bucket Redis | Lỗi B1 phải sửa trước khi tin van 2 |
| Join đỉnh ~5.000/s trong 10 s đầu (`05` §5.2) | 500 join/s: p95 7 ms, mỗi queue-http ~22 % CPU (ps). 1.000 join/s (storm 100.000): p95 39 ms, p99 848 ms, mỗi queue-http p95 ~32 % (ps), Redis p95 40 % | Theo tỉ lệ thô (~0,45 ms CPU mỗi join), 5.000 join/s cần cỡ 2–3 vCPU queue-http, so với kế hoạch 6 task. Redis: ~6 lệnh mỗi join, ~30k lệnh/s, nằm trong ước tính `05` §5.3 | Trung bình (một máy, Node trên macOS) |
| Mở cửa 100.000 người nhóm trước ≤ 5 s (§6.2 ước tính < 5 s) | 5.029: 0,26 s; 20.124: 1,8 s; 50.233: 2,3 s; 100.530: **8,4 s** (ACTIVE sau 9,0 s) | **Không đạt ≤ 5 s ở 100.000 trên máy này.** RDS r7g.2xlarge có I/O và CPU riêng nên có thể nhanh hơn 2–3 lần, nhưng tăng trưởng không tuyến tính (×3,6 khi N gấp đôi từ 50.000). Cần đo trên staging trước khi tin §6.2 "< 5 s cho 100.000". Nếu không đạt, cách giảm là ghi lô song song hoặc COPY | Trung bình |
| Khôi phục ≤ 60 s với 200.000 bản ghi | ~19.000 ticket: 1,5 s | Tuyến tính thì ~15–20 s; chưa đo | Thấp, cần đo trên staging |
| Redeem origin | 1.800–3.800 req/s thử lại cho 70 admission/s với 2.000 người được gọi | Với 200.000 người chờ, nhóm đã gọi có thể phình như A3. Ví dụ 10.000 người thử lại mỗi 0,5 s là 20.000 req/s lên queue-http. Phải sửa A3 hoặc nâng sàn `retryAfterMs` | Ước tính thô |

**Số local chứng minh:**
- Thuật toán đúng dưới tải đồng thời thật: thứ tự nhóm trước, idempotent, không trùng số hay admission, khôi phục từ PG giữa lúc tải.
- `/status` qua cache không phụ thuộc số người chờ.
- Van 1 chính xác khi máy còn dư CPU.
- Phanh phản ứng đúng nhịp.
- Join và mở cửa ở 50.000 khách không tốn nhiều.

**Số local không chứng minh:**
- Năng lực CloudFront, ALB hay ElastiCache.
- Hành vi với độ trễ mạng thật giữa các AZ.
- Năng lực PG của RDS.
- Throughput ở 6 task `queue-http` và 40 task `api`.
- p95 thật của đường giữ chỗ (api-stub không có inventory).
- Thời gian khôi phục với 200.000 bản ghi.

Mọi so sánh với mục tiêu `05` §5 ở trên là ước tính.

---

## 6. Lỗi và bất thường

### B. Lỗi sản phẩm (chưa sửa trong task này; để đợt review cuối)

| # | Mức | Mô tả | Bằng chứng |
|---|---|---|---|
| **B1** | **Medium** (có thể High với nhiều task `api`) | **Van 2 vượt `holdRate` khi Redis chậm, không cần Redis sập.** `HoldValve.check` (`packages/admission-guard/src/valve.ts`) coi mọi lỗi của lệnh `hold_budget.lua`, kể cả **timeout 250 ms**, là "Redis unreachable" và chuyển sang limiter in-process `holdRate / apiTaskCount`. Limiter này cộng **thêm** vào bucket Redis vẫn đang chạy. Lệnh Lua bị bỏ chờ có thể vẫn commit (chính comment trong code thừa nhận). Kết quả: tổng đơn vượt trần chung và ngân sách theo người. Spec §7.9 bước 5–6 chỉ dự định fallback "khi Redis lỗi". Dưới tải đỉnh, độ trễ tăng đúng lúc van 2 cần chặt nhất, nên đây là vòng phản hồi dương | `wr-hold-abuse`: 7.169 lần fallback (`timed out after 250 ms`) khi Redis CPU 42 %; 201/s trung bình 155 > 150; cửa sổ 10 s 1.966 > cận 1.650; bot 8,2 đơn/admission > `holdBudget` 6 |
| **B2** | Low | **Pool PG mặc định 10 kết nối mỗi queue-http, connect timeout 3 s, gây `503` cho redeem khi PG hoặc CPU chậm. `GET /admin/.../live` trả `500` thay vì 503 khi PG timeout.** Hành vi redeem là fail-safe đúng thiết kế (rollback, không mất hay trùng). Nhưng kích thước pool chưa được cấu hình hay ghi trong spec. `live()` đọc session từ PG trước khi đọc Redis, nên một lần PG chậm làm mất màn hình số liệu đúng lúc cần nhất | `wr-redeem-spike` pha 300: 572 `timeout exceeded when trying to connect`, 567 redeem 503, 1 admin `500` (`AdminService.live → sessionOr404`) |
| B3 | Low | **Join ngay sau `open` có thể nhận `503 WR_RECOVERING` vì chạm trần số (§5.5).** Lua chốt nhóm `INCRBY issued m` không nhìn `ceiling`. `ensureCeiling` của job mở cửa chỉ chạy sau đó, nên khi nhóm trước lớn hơn khoảng dư của trần (25.000–75.000), join trong khoảng hở đó gặp `CEILING_REACHED`. Client tự thử lại; khoảng hở ngắn hơn một nhịp | `wr-open`: 12 join `503` (50.000) và 18 (100.000), đều ở scenario `late` trong giây đầu sau `open` |
| **B4** | **Medium** | **Mở cửa 100.000 người nhóm trước mất 9 s tới ACTIVE (§12.2: ≤ 5 s; §6.2 ước tính < 5 s).** Job mở cửa (`WrOpeningJob`: sắp xếp, xáo trộn ChaCha20, ghi `waiting_room_ticket` đồng bộ theo lô 5.000 rồi cập nhật Redis) tăng không tuyến tính theo N. Trong lúc đó không ai được gọi số | `wr-open`: `audit_log WR_OPENING.durationMs` 255 / 1.815 / 2.347 / **8.376 ms** cho 5.029 / 20.124 / 50.233 / 100.530 người; PG max 149 % trong lượt 100.000. Trên laptop dùng chung CPU, cần đo lại trên staging |

### A. Bất thường về thiết kế, môi trường đo hoặc giả lập

| # | Mức | Mô tả | Bằng chứng / xử lý |
|---|---|---|---|
| **A3** | **Medium (thiết kế, §6.3)** | **`backlog` không thấy nhóm "đã gọi mà chưa vào" khi van 1 là thứ giới hạn.** `redeemRatio = redeems/called` trên cửa sổ trễ. Khi mọi người được gọi đều thử đổi vé và chỉ bucket giới hạn, tỉ lệ này đo chính bucket (`effRate / calledRate`) chứ không đo hành vi khách. `backlog = called × ratio − redeems` vì thế luôn ≈ 0, nên điều kiện dừng `backlog > effRate × 10` không bao giờ bật. Thêm vào đó, 60 s đầu dùng `ratio 0,8`, nên bước đẩy là `ceil(70/0,8) = 88/s` so với 70 đổi được, và nhóm đã gọi tăng ~18/s, tự duy trì sau đó. Hệ quả: nhóm này vượt "khoảng 10 giây lượng người" của §1 (đo được 2.000 người ≈ 28 s ở rate 70, ≈ 58 s khi phanh 0,49), và `retryAfterMs` rơi về sàn 500 ms vì `backlog ≈ 0` | `wr-brake`: PG `serving − admitted` tăng 739 → 2.001 (= toàn bộ VU), `live().backlog` median 0; redeem 1.897 req/s tb, 3.791 max, cho 70 admission/s (27 lần thử mỗi admission). Tương tự ở `redeem-spike` và `failover` |
| A1 | Low (giả lập) | `infra/local/nginx.conf` chỉ dùng bản cache cũ khi lỗi **kết nối** (`error timeout`), không khi origin trả `503`. Trong lúc khôi phục, mọi người chờ nhận `503` thay vì bản cũ như CloudFront với `stale-if-error=300` | Bench config thêm `http_500/502/503/504`. Nên sửa luôn bản dev |
| A2 | Low (giả lập) | `proxy_cache_use_stale updating` của nginx phục vụ bản cũ **không giới hạn thời gian** trong lúc cập nhật. Sau 40 s nhàn rỗi, request đầu nhận dữ liệu cũ 41,5 s. CloudFront chỉ cho cũ trong `stale-while-revalidate=2` | Lượt `steady` 2.000 đầu tiên. Bench config bỏ `updating` (nginx vẫn tôn trọng `stale-while-revalidate` trong header); chạy lại thì max 2,77 s |
| A4 | Low (giả lập, chỉ khi bão hoà) | Khi cả máy bão hoà, `proxy_cache_lock_timeout` (mặc định 5 s) hết hạn và nginx thả request thẳng về origin, không cache. Origin `/status` tăng lên 47,7 req/s | `steady` 10.000 VU. CloudFront gom request theo cơ chế khác; không suy ra production |
| A5 | Info | Mọi VU dùng một IP (container k6), nên luật nghi bot theo IP/subnet (§8.2) bật liên tục và ghi `waiting_room_flag`. Chi phí này nằm trong số đo, khác production | — |
| A6 | Info (harness) | `wr-open` 5.000: 20 khách không join do `vu.idInTest` toàn cục giữa các scenario. Đã sửa | mục 3.2 |
| A7 | Info | Admission theo **giây** giật mạnh khi máy bão hoà (16 ↔ 770/s ở rate 300; bucket burst 600). Trung bình 10 s vẫn quanh mục tiêu. Hạ nguồn (`api`) sẽ thấy đỉnh tới `burst + rate` trong một giây | `wr-redeem-spike` |
| A8 | Low (môi trường) | Redis của compose dùng quy tắc `save` mặc định (`3600 1 300 100 60 10000`). Ở 1.000 join/s, mỗi phút có ≥ 10.000 thay đổi nên Redis fork để chụp RDB. Một lần khựng 7 s của join (1.000 → 10 join/s) bắt đầu đúng lúc fork (06:13:02.085). Chưa chứng minh là nguyên nhân. `redis-core` production nên tắt RDB hoặc kiểm tra cấu hình snapshot của ElastiCache | `prequeue-storm` 100.000; `docker compose logs redis` |

---

## 7. Kết quả thô

Thư mục `tools/loadtest/wr/results/` (gitignore, không commit). Mỗi lượt có `<run>.summary.json` (`--summary-export`), `<run>.json.gz` (`--out json`), `<run>.analysis.json` (`analyze.mjs`), `<run>.k6.log`, `<run>.resources.log`; `redis-failover` có thêm `<run>.failover.log`. Log các service: `results/logs/*.log`.

| Kịch bản | Lượt (prefix) | Session |
|---|---|---|
| steady 2.000 (lượt đầu, có mẫu cũ 41,5 s) | `steady-20261116-122018-2k` | `8b496186-…` |
| steady 2.000 | `steady-20261116-122412-2k` | `743fe56b-…` |
| steady 5.000 | `steady-20261116-122721-5k` | `abd3d99e-…` |
| steady 10.000 | `steady-20261116-123034-10k` | `9f30e5cf-…` |
| steady 10.000 (k6 trong mạng compose) | `steady-20261116-130028-10k-compose` | `efc6bd6d-…` |
| prequeue-storm 5.000 / 20.000 / 50.000 | `prequeue-storm-20261116-123459-5k`, `…-125348-20k`, `…-125609-50k` | |
| prequeue-storm 100.000 | `prequeue-storm-20261116-131118-100k` | `a385b372-…` |
| open 5.000 / 20.000 | `open-20261116-123717-5k`, `open-20261116-125831-20k` | |
| open 50.000 / 100.000 | `open-20261116-131350-50k`, `open-20261116-131552-100k` | `baea6ce2-…`, `0a900ada-…` |
| redeem-spike 70 → 300 → 70 | `redeem-spike-20261116-123911` | `0b494a72-…` |
| redeem-spike 70 → 150 → 70 | `redeem-spike-20261116-130449-150` | `eb68ca28-…` |
| hold-abuse (rate 100, holdRate 150) | `hold-abuse-20261116-124216` | `8f0010ea-…` |
| hold-abuse nhẹ (rate 70, holdRate 100, 1.500 VU) | `hold-abuse-20261116-130753-light` | `deba3aae-…` |
| brake | `brake-20261116-124540` | `6f0f3fcf-…` |
| redis-failover | `redis-failover-20261116-124858` | `560ed6ad-…` |

Lượt `*-smoke` chỉ để thử harness, không tính.
