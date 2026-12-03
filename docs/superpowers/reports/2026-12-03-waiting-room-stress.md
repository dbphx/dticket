# Phòng chờ: stress + bot test, 2026-12-03 (GO-API-123)

Branch `feat/scalable-deploy` @ f2f1a8a. Stack: compose `dticket-full` (1 replica/service; gateway :8080, queue-http admin :3000, facade :4020). Cùng Redis/PG/pgbouncer/Kafka với stack k8s dev-hpa của user (namespace `dticket`); vì vậy **controller compose và controller k8s cùng tranh leader của mọi hàng** (thấy trong `wr:<q>:leader`), và `wr:main:apiHealth` nhận báo cáo từ cả commerce compose lẫn commerce k8s. Load sinh bằng `grafana/k6:0.54.0` trong Docker, tất cả từ một IP (192.168.97.1). Laptop: 8 vCPU / 8 GB VM OrbStack, nên trễ tuyệt đối bị phóng đại; các root cause dưới đây là lỗi logic, không phụ thuộc phần cứng.

Tooling (commit GO-API-123): `tools/loadtest/wr-stress/` (prep, gen-tokens, storm, open, calling, bots-load, bots-auth, invariants-check, slowlog, pg-activity, run.sh). Kết quả thô: `tools/loadtest/wr-stress/results/` (gitignored).

`commerce.orders`: trước 30 924 → sau 55 397 (+24 473, đúng bằng số đơn của các sự kiện `[TEST-WR]`: CANCELLED 24 290, PENDING_PAYMENT 167, EXPIRED 12, PAID 4).

## Tóm tắt

| # | Phát hiện | Mức độ |
|---|---|---|
| R1 | Một đợt 5xx ngắn ở POST /v1/me/orders (5 lỗi trong 60 s, kể cả client huỷ kết nối) đặt **brakeFactor = 0 cho MỌI hàng** ≥ 2 phút → toàn bộ redeem trả 503 WR_PAUSED. Đây là "phòng chờ sập" | **Critical** |
| R2 | Stepper gọi `effRate / redeemRatio` (tới 5× van 1) và backlog ≈ 0 theo cấu trúc → người đã được gọi kẹt 429 WR_BUSY hàng phút, retry 0,35–0,65 s → bão redeem 16–20 : 1 | **High** |
| R3 | Bot giữ hết chỗ checkout: ≥ 0,9·maxActive admission không mua → `ComputeStep` trả 0, hàng đông cứng tới khi admission hết hạn (900 s) | **High** |
| R4 | Một admission mua được 2 đơn PAID (cửa sổ order.paid → `rv:{jti}` bất đồng bộ) | Medium |
| R5 | Không có rate limit theo IP / theo account cho /me, /redeem, /release; không limit_req ở nginx cho /wr/v1/; cờ bot chỉ báo cáo; risk checkout tối đa 70 < 80 | Medium (bot) |
| R6 | 409 WR_OFF giả cho đợt join đầu tiên của hàng mới (snapshot cũ phục vụ khi đang refresh) | Low-Medium |
| R7 | SUPERHUMAN_REDEEM gắn cờ người thật (latency = 0 do độ mịn 1 tick) | Low |
| R8 | Tick controller không có deadline cho PG; pool svc_waitingroom 20 kết nối dùng chung | Medium (quan sát, chưa tái hiện đứt lease) |

Bất biến: I1–I6 OK; W1 (một admission sống/khách) OK; W2 (≤ maxActive) OK, đỉnh 300/300, 100/100, 166/200; W3/W4 OK; **W5 FAIL**: 1 admission → 2 PAID (R4).

Không có process crash, panic hay OOM. Container restart = 0 (trừ các lần tôi tự kill/restart). Mọi "sập" quan sát được đều là **đông cứng do logic** (R1, R3) hoặc **bão retry** (R2).

---

## A. Tải và chịu lỗi

### A1. Bão join pre-queue 1e5
- Setup: event A `01a23b75-0cc5-7f27-8c69-afe6205c0074`, session `12a511f9-…`, PREQUEUE, maxActive 300, rate 100. 100 000 token. `storm.js` constant-arrival 1000 join/s.
- Số đo: **99 429 PRE trong 102 s** (~990/s, đỉnh 2 287 req/s). join p50 16 ms, p95 1 328 ms, p99 3 100 ms, max 10,5 s. 0 × 5xx. PG lưu đủ 99 429 dòng `waiting_room_ticket` (PRE). CPU đỉnh: nginx web 242 %, queue-http 107 %, PG 87 %, Redis 55 %. Redis 120 MB / 200k key.
- Lặp với 40k @ 1500/s (event F `01a23b9d-19c6-…`): p50 206 ms, p95 1,77 s, 1 timeout mạng.
- Hỏng: **6 (và 11 ở lần 40k, 5 ở B6) × 409 WR_OFF** ngay giây đầu → R6.
- Redis SLOWLOG: lệnh O(1) (EXISTS, INCR, SADD) 12–115 ms ⇒ luồng Redis bị cướp CPU (môi trường); LATENCY: fork 25 ms (BGSAVE `save 60 10000`), fast-command 69 ms.

### A2. Mở bán 99 429 người dưới CCU
- `open.js`: 2 000 req/s `/status` + đàn `/me` 1 500 req/s trong 40 s.
- Số đo: **ACTIVE và đánh số xong 99 429 người sau 7,85 s**. 0 × 5xx. status (cache nginx 1 s) p95 216 ms; me p95 806 ms, p99 1,7 s. Tuổi status p50 1,96 s, max 22,6 s (do client k6 bị nghẽn CPU).
- assign_open (đo ở lần 38,5k): lô 5 000 → **56–72 ms mỗi lần EVALSHA** (7 lô), lần đầu EVAL 96 ms (script cache rỗng sau khi restart Redis). Mỗi lô chặn Redis ~65 ms; 1e5 = 20 lô ≈ 1,3 s chặn tổng. Chấp nhận được; ghi lại để theo dõi ở 1e6.

### A3. Giai đoạn gọi (redeem + order) → R2
- `calling.js`, 600 người mua đi theo thứ tự gọi, 1 000 req/s status.
- Số đo (150 s): admitted 4 883, **redeem 429 WR_BUSY 98 086 (20 : 1)**, called→admission p50 9,7 s, p95 60 s, max 161 s. `active` chỉ ~45/300 (KHÔNG phải checkout đầy).
- Stats Redis mỗi 15 s (`wr:<q>:stats:<sec>`, nguyên văn):
  ```
  10:41:15 {'redeems': 422, 'redeem429': 12074, 'holds': 441, 'called': 2250}
  10:41:30 {'redeem429': 14920, 'redeems': 300, 'holds': 300, 'called': 1500}
  10:43:00 {'redeems': 415, 'redeem429': 11454, 'holds': 421, 'called': 1334}
  ```
  redeems = 300/15 s = 20/s = rate 100 × brake 0,2 (van 1), trong khi called 67–150/s.
- Lặp với 2 000 người (A7, event E): 1 880 admitted / 30 054 × 429 (16 : 1), join→admission p50 73 s.

### A3b. Bão redeem 3 000 người → R1 ("sập")
- `calling.js` BUYERS=3000 trên hàng A (mọi người đã được gọi).
- Số đo: **29,5 % 5xx**. redeem: 35 485 × 503 WR_PAUSED, 10 802 × 429, 1 030 × 200. order: 526 × 201, 244 × 503 INVENTORY_BUSY, 75 × 503 SERVICE_UNAVAILABLE; order p50 9,3 s, p95 25 s. PG CPU 100–135 %; svc_waitingroom 19/20 kết nối active.
- Log commerce 11:06:39–43: `"orders: database unavailable","err":"context deadline exceeded"` ×74 (các request đó dài 21–24 s). Ngay sau đó, log controller (compose + k8s) cho **mọi** hàng:
  ```
  11:06:43.638 brakeFactor changed qid 01a23b72-… from 0.2 to 0
  11:06:44.737 … 01a23b86-… to 0     11:06:46.732 … 01a23b75-… to 0
  11:06:46.732 … 01a23b84-94d2-… to 0 11:06:46.740 … 01a23b8d-… to 0
  11:06:48.065 … 01a23b84-dd36-… to 0
  11:08:50.762 01a23b75-… from 0 to 0.2
  11:09:09.164 01a23b75-… from 0.2 to 0      ← lại về 0
  11:11:09.017 01a23b75-… from 0 to 0.2
  ```
  Lần đông cứng thứ hai do 115 × 5xx lúc 11:09:02–06 khi k6 dừng: `"admission guard: cannot resolve the order's queue …","err":"context canceled"`, `"orders: customer lookup failed","err":"customer_proj: context canceled"`: **client huỷ kết nối được tính là 5xx của api**.
- pg_stat_activity (A7, `pg-activity.sh`): chờ chủ yếu `LWLock:WALWrite` / `IO:WALSync` trên commit (`UPDATE job …`, `INSERT INTO idempotency_key`, `INSERT INTO waiting_room_admission`, `INSERT INTO waitingroom.carried_order`, `customer_proj` upsert, `wr_revocation`), và `Lock:transactionid` trên `UPDATE ticket_type_bucket`. Trên laptop PG bị giới hạn bởi fsync WAL; mỗi đơn hàng sinh khoảng 10 commit trải trên nhiều service. Đây là nguyên nhân kích hoạt; R1 là thứ biến nó thành sự cố toàn hệ thống.

### A4. Redis restart (graceful, giống failover) giữa lúc bán
- `docker restart -t 10 dticket-full-redis-1` (RDB được lưu, không mất dữ liệu; không FLUSH), sau đó POST `/internal/redis-events {"type":"FAILOVER"}`.
- Số đo: ~2 s lỗi: join 351 × 503 WR_RECOVERING, redeem 86, release 16. Mọi tick controller lỗi `LOADING Redis is loading the dataset` ~1,5 s, rồi bầu lại leader cho mọi hàng (11:03:07). **Hook FAILOVER trả `503 WR_RECOVERING`** vì Redis còn LOADING, tức sự kiện không được ghi ở lần đầu; hook SNS phải retry. Low.
- Chưa test failover mất dữ liệu (`--flush` = FLUSHALL, bị cấm trên stack dùng chung).

### A5. Kill controller (leader) giữa lúc gọi
- Event E `01a23b8d-33a2-…`, 300 người mua. 17:58:44 `docker kill` controller compose (đang là leader), 17:59:44 start lại.
- Số đo: controller k8s nắm leader lúc **17:58:47 (≤ 3 s, đúng TTL)**; serving dừng ~2 s (2372 → 2431); **0 × 5xx**, active tối đa 113/200. Tốt.
- Lưu ý: compose dùng `restart: no` (RestartPolicy "no") cho mọi service, nên một panic trên compose sẽ để service chết luôn. k8s không bị.

### A6. Restart queue-http
- `docker restart dticket-full-queue-http-5` (1 replica): join 432 × 502, redeem 21 × 502, release 9 × 502 trong ~2 s. Dự kiến với 1 replica (prod có ≥2). Low.

### A7. Sự cố có sẵn trong log trước khi test (stack của user)
`controller tick failed … "pruneActive: caller is not the leader"` (08:59, 09:18), `"clearCarried: caller is not the leader"` (09:31), `read tcp …:6379: i/o timeout` (09:25), `live queues read failed: context deadline exceeded`. Tick dài hơn lease 3 s thì mất leader giữa tick → R8.

---

## B. Bot gọi vào hàng chờ

### Bảng tấn công → lớp chặn → kết quả

| Tấn công | Lớp chặn | Kết quả (bằng chứng) |
|---|---|---|
| B1 Một IP, nhiều tài khoản join | không có (cờ IP_FANOUT chỉ để báo cáo) | **Lọt**: 99 421 tài khoản/1 IP vào hàng; 4 860 đơn từ 1 IP; cờ IP_FANOUT score 30 ×99 421 |
| B1' Một X-Device-Hash, 300 tài khoản | không có (DEVICE_FANOUT 50, chỉ báo cáo) | **Lọt**: 296 cờ, 94 tài khoản ADMITTED |
| B1'' Giả X-Forwarded-For | nginx real_ip (chỉ tin 172.16/12) | Chặn: client_ip vẫn 192.168.97.1 |
| B2 Spam join | rate limit theo account 5/phút (`queue_service.go:25`) | Chặn: 54 059 × 429 RATE_LIMITED |
| B2 Spam /me, /redeem trước lượt | **không có** rate limit | Lọt: 56 719 /me 200, 40 287 redeem 409 WR_NOT_YET (mỗi request tốn một lần chạy Lua/HGETALL) |
| B2 Phá cache `/status?q=<uuid ngẫu nhiên>` | không có | 56 719/56 719 MISS → về origin (rẻ: snapshot trong bộ nhớ) |
| B2 Đơn không có admission | commerce rate 10/phút + guard | Chặn: 49 613 × 429, 7 106 × 403 ADMISSION_REQUIRED |
| B2 chi phí hệ thống (300 bot) | — | Redis 28k ops/s (baseline 7k), Redis CPU 99 % (50 %), queue-http 106 % (20 %), nginx 397 % (16 %) |
| B3 Redeem trước lượt (50 lần liên tiếp) | redeem.lua bước 6 | Chặn 409 WR_NOT_YET (không giới hạn số lần thử) |
| B3 Ticket bị sửa / ticket của người khác | queue-http kiểm chữ ký + cid | Chặn 400 WR_TICKET_INVALID |
| B3 Đơn: không admission / ký bằng key kẻ tấn công (kid thật) / alg:none / rác | guard verify | Chặn 403 ADMISSION_REQUIRED / ADMISSION_INVALID |
| B3 Admission hết hạn (TTL 60 s) | guard exp | Chặn 403 ADMISSION_INVALID |
| B3 Admission của hàng khác | guard qid | Chặn 403 ADMISSION_INVALID |
| B3 Admission đã release | guard `rv:{jti}` | Chặn 403 ADMISSION_INVALID |
| B3 Dùng lại admission ngay sau PAID | guard spacing 3 s (hold_budget.lua) | Chặn 429 HOLD_BUDGET_EXCEEDED (nhờ spacing, không phải nhờ rv) |
| **B3 Dùng lại admission đã PAID sau 3,2 s, trong cửa sổ trước khi rv có hiệu lực** | rv:{jti} ghi bất đồng bộ (consumer Kafka) | **LỌT: đơn thứ 2 tạo sau 24 ms, PAID sau 73 ms** (R4) |
| B4 Cùng admission cho 2 tài khoản cùng lúc | guard `sub` | Chặn: chủ 201, người kia 403 |
| B5 Lạm dụng giữ chỗ (10× tạo+huỷ) | guard van 2 (budget 6 + spacing) + commerce 10/phút | Chặn: `201 429:HOLD_BUDGET_EXCEEDED×6 429:RATE_LIMITED×3` |
| B6 300 bot + 200 người thật trên hàng ACTIVE | không có | **Người thật đói chỗ**: 86 đơn so với 4 267 khi không có bot (−98 %), join→admission p50 7,8 s (3,1 s); active ghim 94/100, serving đứng ở 6231 khi còn 400 người thật chờ (R3) |
| B6 Dương tính giả | — | 251 người mua thật bị gắn cờ SUPERHUMAN_REDEEM, đều có latencyMs 0 (R7) |
| Turnstile | dev mode `mock`: `"pass"` luôn qua | Không đánh giá được ở dev; join có `existingTicket` hợp lệ thì bỏ qua Turnstile |
| Risk checkout | RISK_BLOCK_SCORE 80 | Bot 1 IP + đặt đơn tức thì = IP_FANOUT_ORDER 30 + SUPERHUMAN_CHECKOUT 40 = **70 < 80, không bao giờ bị chặn** (2 872 + 2 750 cờ trên show A) |

---

## Root cause chi tiết

### R1 (Critical): phanh toàn cục về 0 vì vài lỗi 5xx, kể cả lỗi do client
Bằng chứng: A3b (hai đợt đông cứng 11:06:43→11:08:50 và 11:09:09→11:11:09 trên **cả 6 hàng**; 35 485 × 503 WR_PAUSED).
Chuỗi nhân quả:
1. `backend/internal/orders/handler.go:122`: `create = m.health.Middleware(create)`. Mọi status ≥ 500 của handler create được đếm (`backend/internal/wr/apihealth/apihealth.go:147` `if status >= 500 { b.err5xx++ }`), kể cả 503 SERVICE_UNAVAILABLE khi PG nghẽn tạm thời và lỗi khi **client đã huỷ** (`context canceled` lúc 11:09:02–06).
2. `apihealth.go:55-57`: `MinSample = 50`, `MinErrors = 5`, `Window = 60 s` (dòng 43): 5 lỗi đã đủ để tính.
3. `backend/internal/wr/core/brake.go:40-50`: `if h.Api5xxPct > 2 { … Factor: 0 }`, không có bậc trung gian. Muốn hồi phục cần `zeroRestartMs = 60_000` (dòng 21) liên tục sạch sau khi cửa sổ 60 s trôi qua, nên đông cứng ≥ 2 phút, rồi 0,2 và +0,1 mỗi 30 s (~4 phút nữa mới về 1).
4. `backend/internal/wr/controller/tick.go:632`: *"the api's order-route health, global (wr:main:apiHealth), the same for every queue's role"*. Một sự kiện nóng làm đứng mọi hàng, mọi sự kiện. (Ở dev còn trộn thêm commerce của k8s và compose.)
5. `backend/internal/wr/store/lua/redeem.lua:75` `if … brake == 0 then return err('WR_PAUSED')`, và `core/errors.go:33` ErrPaused → **503**: người đã được gọi nhận 5xx rồi retry.

Hướng sửa (chưa làm): không đếm request mà client đã huỷ (`r.Context().Err() != nil`) và các 503 có chủ đích (INVENTORY_BUSY, SERVICE_UNAVAILABLE + Retry-After) như lỗi api, hoặc tách thành tín hiệu riêng; dùng nấc giảm (×0,5, sàn 0,2) thay vì về thẳng 0, chỉ về 0 khi lỗi kéo dài (ví dụ > 2 % trong ≥ 30 s với số mẫu lớn); tính health theo hàng/sự kiện (show của đơn → qid) thay vì một key toàn cục; trả WR_PAUSED bằng 429/409 kèm retryAfter thay vì 503.

### R2 (High): stepper gọi vượt van 1, backlog luôn ≈ 0, bão retry 429
Bằng chứng: A3 (98 086 × 429 so với 4 883 thành công; stats: redeems 20/s, called 67–150/s), A7 (30 054 so với 1 880).
- `core/stepper.go:22` `step := math.Ceil(effRate / i.RedeemRatio)`; `stepper.go:31` ratio kẹp [0,2; 1], nên khi ratio thấp controller gọi tới 5× effRate.
- Người bị van 1 từ chối (`redeem.lua:104-111`, WR_BUSY RATE) không tính vào `redeems`, nên ratio giảm, step tăng, lại thêm 429: **vòng phản hồi dương**.
- `stepper.go:36` `backlog = called60*ratio − redeems60`, với ratio = redeems/called của cửa sổ liền trước, nên ở trạng thái ổn định backlog ≈ 0. Vì vậy chốt `stepper.go:16` (`Backlog > effRate*10`) không bao giờ kích hoạt, và `core/retry.go:8` `base = max(500, 1000*backlog/effRate)` luôn = 500 ms (±30 %) (`httpapi/backlog.go:63-64`).
- Mỗi người đang chờ sinh ~2 lần redeem/s. Ở quy mô thật (backlog 10⁴–10⁵) là 10⁴–10⁵ lần chạy Lua/s, Redis CPU 99 % đã thấy chỉ với 300 bot.

Hướng sửa: tính 429 do van 1 là "đã đến, đang chờ" (không làm giảm ratio), hoặc chặn step theo effRate × (1 + headroom nhỏ); backlog = called − admitted − expired thực tế (đếm số chưa redeem trong cửa sổ redeem), không dùng ratio suy ra; retryAfter tỉ lệ với vị trí trong hàng đợi đã gọi (vị trí/effRate), không cố định 500 ms; khi brake < 1 thì giảm step tương ứng.

### R3 (High): bot chiếm hết chỗ checkout
Bằng chứng: B6 (active ghim 94/100 bởi tài khoản `bot-device-1` ở trạng thái ADMITTED; serving đứng ở 6231 suốt 90 s; người thật 86 đơn so với 4 267).
- `core/stepper.go:19` `if i.Active >= i.MaxActive*0.9 { return 0 }`: admission không mua vẫn giữ chỗ tới `admissionTtlS` (mặc định 900 s); không có thời hạn "phải giữ chỗ trong X giây" sau khi redeem.
- Cờ không bao giờ hành động (`httpapi/flag_recorder.go:5` "Flags never revoke anyone"), dù bot đạt 30 + 50 + 40 ≥ ngưỡng ưu tiên 60.

Hướng sửa: admission chưa tạo hold trong N giây (ví dụ 60–120 s) thì tự release; giới hạn số admission sống theo IP/thiết bị/subnet; chặn tự động (hoặc hạ ưu tiên) khi điểm cờ ≥ ngưỡng ở lúc redeem; cân nhắc đếm active theo hold thay vì theo admission.

### R4 (Medium): một admission, hai lần mua
Bằng chứng: `bots-auth.mjs` 6b: `reuse race after PAID (pay=PAID): 24ms:201`; W5: `01a23b85-a4e0-72d5-b48d-b3ffcee34fe8 2 paid orders: dd641c4a-d45f-5114-94aa-9bb18840415f,c1d5bd31-4bd0-521e-bcdb-a16b73e1a0e2`.
- "PAID là hết lượt" (GO-API-106) chỉ được thực thi qua `rv:{jti}`, do consumer Kafka `waitingroom.orders` ghi (`controller/order_consumer.go`, `release_active.lua`) sau 0,4–1,7 s. Guard (`backend/internal/guard/guard.go:297` `if revoked`) không thấy trong cửa sổ đó; commerce lưu `orders.admission_jti` (`internal/orders/create.go:296`) nhưng không kiểm "jti này đã PAID". Khi Kafka/consumer chậm, cửa sổ kéo dài và có thể tới holdBudget = 6 đơn PAID mỗi admission.

Hướng sửa: trong tx tạo đơn (hoặc `payments.Apply`), từ chối nếu đã có đơn PAID/PENDING mang cùng `admission_jti` (unique index một phần trên `admission_jti` cho đơn chưa huỷ/hết hạn), hoặc ghi `rv:{jti}` đồng bộ khi IPN thành công.

### R5 (Medium): không có giới hạn tốc độ theo IP / theo account ở ngoài join
- `httpapi/server.go:137-145`: không có middleware giới hạn; chỉ `rateLimitJoin` (`queue_service.go:25,282`). `infra/compose/nginx.conf:57` `location /wr/v1/ { proxy_pass … }` không có `limit_req` (chỉ checkin enroll có).
- Device hash do client tự gửi (`request.go` `deviceHash`), bot chỉ cần bỏ header. Risk checkout: `IP_FANOUT_ORDER` 30 + `SUPERHUMAN_CHECKOUT` 40 = 70 < `DefaultBlockScore` 80 (`internal/risk/risk.go:128`).

Hướng sửa: `limit_req` theo IP cho /wr/v1/join|redeem|me (burst rộng cho NAT/CGNAT), limiter theo account cho redeem/me (ví dụ 2/s, trả retryAfter); đưa IP_FANOUT + SUPERHUMAN vào ngưỡng chặn, hoặc hạ ngưỡng khi có cờ của phòng chờ; buộc Turnstile ở redeem (`turnstileMode=strict`) khi có cờ.

### R6 (Low-Medium): 409 WR_OFF giả cho hàng mới
Bằng chứng: 6/11/5 × `join 409 WR_OFF` ở giây đầu của mọi hàng mới (A1, A1b, B6), lặp lại 3/3 lần.
- `httpapi/queues.go:100-110`: snapshot cũ hơn 1 s mà `refreshMu.TryLock()` thất bại thì trả `s.queues` cũ **không giới hạn tuổi** (có thể từ trước khi session được tạo); `queues.go:198` hàng không có trong snapshot cũ → `nil` → `wrError(core.ErrOff)` (queue_routes.go `gate`). Trang chờ tự hồi phục qua `/status` (main.ts:147), nhưng client khác hoặc app sẽ hiểu là "cổng tắt".

Hướng sửa: snapshot cũ hơn ngưỡng (ví dụ 2 s) thì chờ lần refresh đang chạy, hoặc trả 503 WR_RECOVERING + Retry-After thay vì WR_OFF khi qid không có trong snapshot cũ.

### R7 (Low): dương tính giả SUPERHUMAN_REDEEM
- `httpapi/flag_recorder.go:272`: activeClock chỉ đổi mỗi tick, nên redeem trong cùng tick được gọi có latency = 0 < 300 ms. Thêm điều kiện ≥ 2 tài khoản cùng IP (CGNAT di động) thì người thật bị gắn cờ: 251/336 cờ thuộc người thật. Hướng sửa: dùng thời gian thực lúc gọi (passed score theo ms), bỏ qua latency 0, nới ngưỡng theo IP.

### R8 (Medium, suy từ code + log có sẵn): tick controller không có deadline cho PG
- `controller/supervisor.go`: comment "the controller pool has no query timeout"; `TickOnce` gọi `LiveSession`, `CarriedOrders`, `AppendServingLog`, … không có deadline (`tick.go:846-868`), trong khi pgbouncer có `query_wait_timeout = 10` và lease `LeaderTTL = 3 s` (`controller/leader.go`) chỉ gia hạn ở đầu tick. PG chậm thì tick > 3 s, mất leader giữa tick (khớp với log có sẵn "caller is not the leader"); với 1 controller, hàng đứng và status JSON cũ. `svc_waitingroom max_user_connections=20` (`infra/pgbouncer/pgbouncer.ini`) dùng chung cho mọi queue-http (pool 25) và controller (pool 10); ở A3b đo được 19/20 active.
- Hướng sửa: deadline mỗi lần gọi PG trong tick (≤ 500 ms, tick tiếp tục ở chế độ suy giảm), gia hạn lease trong goroutine riêng hoặc ở giữa tick, tách pool/role pgbouncer cho controller.

### Khác (thấp)
- Compose `restart: no` cho mọi service (crash thì chết luôn ở dev).
- Hook FAILOVER trả 503 khi Redis LOADING (A4).
- assign_open chặn Redis ~65 ms mỗi lô 5 000 (A2).
- Dev tooling: `/dev/token` sinh SĐT 8 chữ số từ id nên trùng `customer_phone_key` (500) khi tạo lô lớn; `tools/loadtest/wr/gen-tokens.ts` retry cùng id nên hỏng hẳn. `wr-stress/gen-tokens.mjs` đổi id khi retry.

## C. Bất biến (`node tools/loadtest/wr-stress/invariants-check.mjs`)
```
ok   I1–I6 inventory: 0 row(s)
ok   W1 overlapping admissions of one customer: 0 row(s)
ok   W2 concurrent admissions above max_active: 0 row(s)     (đỉnh 300/300, 100/100, 166/200, 2/50, 2/50)
ok   W3 orders of a gated event without admission: 0 row(s)
ok   W4 order admission of another customer / queue / expired: 0 row(s)
FAIL W5 more than one purchase per admission: 1 row(s)
       01a23b85-a4e0-72d5-b48d-b3ffcee34fe8 2 paid orders: dd641c4a-…,c1d5bd31-…
commerce.orders count now: 55397
```

## Dữ liệu test (để dọn)
Sự kiện `[TEST-WR] test-wr-*` (7), tất cả session đã `end` (ENDED):

| eventId | sessionId | dùng cho |
|---|---|---|
| 01a23b72-709d-7b29-89bf-d73b7a688ec9 | 9af96f2c-05a3-4667-8813-5abe5a2f5ab9 | smoke |
| 01a23b75-0cc5-7f27-8c69-afe6205c0074 | 12a511f9-863f-4d1f-813e-1aad409ba163 | A1/A2/A3/A3b (99 429 khách) |
| 01a23b84-94d2-762e-9448-de38a4600d82 | d28f32f7-54bc-48f2-afed-84cc71ce4a71 | B3/B4/B5 (có 4 đơn PAID) |
| 01a23b84-dd36-7bd3-ba20-fea0ff5f03a4 | d9320bdc-5d90-4125-8e1c-d558b6c5f45e | admission hàng khác / hết hạn |
| 01a23b86-6c34-75ec-90fe-df7bceacfa9f | 1eb17047-d67e-48cb-8ac8-38e92daf6ad8 | B2/B6 |
| 01a23b8d-33a2-7bc9-99ec-76fb9d7116d7 | 4225e293-bace-4d14-bff1-730a9a3c244b | A4/A5/A6/A7 |
| 01a23b9d-19c6-7eaa-86ca-f34ed51deb7a | 5c4ed4e0-dc8a-4730-a2d3-edb536f77a1b | A1b/assign_open |

Kèm theo: ~210k khách dev (identity `customer`, SĐT +849…), khoảng 230k key Redis `wr:<eventId>:*` (e:, fl:, stats:, rv:), các dòng `waitingroom.*` và `commerce.*` của các sự kiện trên. Thay đổi chẩn đoán trên Redis dùng chung: `CONFIG SET latency-monitor-threshold 20` (đã trả về 0), `SLOWLOG RESET` và `LATENCY RESET` một lần; Redis được restart graceful một lần (A4); queue-http và queue-controller của compose bị restart/kill một lần mỗi cái. Không FLUSH, không đụng Kafka, không `down -v`, không đụng k8s.

---

## Kết quả sau khi sửa (GO-API-124, 2026-12-03 23:28–23:53)

Stack compose `dticket-full` dựng lại từ branch sau các commit GO-API-124 (volumes giữ nguyên). Khi chạy tải từ một IP, giới hạn mới ở biên (theo IP) và theo tài khoản được nâng tạm qua env (`WR_EDGE_*`, `WR_RL_*`) để đo đúng thứ cần đo; xong thì trả về mặc định. Chi tiết từng bản sửa: `2026-12-03-waiting-room-fixes.md`.

| Phát hiện | Trước | Sau | Bằng chứng |
|---|---|---|---|
| R1 phanh đóng băng toàn bộ | 5 lỗi 5xx (kể cả client huỷ) → brake **0 trên cả 6 hàng** ≥ 2 phút; 35 485 × 503 WR_PAUSED | Hàng nóng A tự giảm dần 1 → 0.7 → 0.49 → 0.343 → 0.24 → 0.2; hàng B và E1/E2 **không bao giờ về 0**, vẫn tiếp tục cho vào; **0 × WR_PAUSED**. A chỉ về 0 sau khi chính đơn của A lỗi ≥ 50 % suốt 20 s (PG timeout) — đúng thiết kế "thật sự hỏng". 80 request client huỷ không bị tính | S3: `calling-*-s3a/s3b`, log controller `brakeFactor changed` theo qid |
| R2 bão 429 khi redeem | 20 : 1 (98 086 / 4 883), gọi → vào p50 9,7 s, p95 60 s | Van 1 là giới hạn (E2, maxActive 3000): **1,4 : 1** (5 507 / 3 984), p50 **3,0 s**, p95 **28,7 s**. Khi checkout đầy (E1, 300/300, brake 0.2 vì PG chậm): 5,8 : 1, p95 84 s — lúc đó giới hạn là chỗ trống checkout, không phải stepper | `calling-*-after-e2`, `calling-*-after`; mô phỏng `plan_sim_test.go`: 53 : 1 → 0,98 : 1 |
| R3 bot giữ hết chỗ | Bot giữ 94/100 chỗ; người thật **86 đơn** | Bot **0 admission** (41 968 × 403 BOT_CHECK_FAILED); người thật **2 980 đơn** (mốc không bot trước đây: 4 267); vào → admission p50 4,1 s (trước 7,8 s), p95 9,9 s | S4: `bots-load-*-s4b` |
| R4 / W5 một admission hai đơn | Đơn thứ 2 tạo sau 24 ms, PAID | Lần thử sau 17 ms → **409 ADMISSION_USED**; mọi tấn công khác vẫn PASS | S5: `bots-auth.mjs` |
| R5 không giới hạn tốc độ | Không có ở /me, /redeem, /release, không có theo IP | 40 join liền từ một IP: 24 qua, 16 × **429 RATE_LIMITED** + `Retry-After: 1`; giới hạn theo tài khoản có test | curl trên stack thật; `account_limit_int_test.go` |
| R6 409 WR_OFF giả | 6 / 11 / 5 ở giây đầu | **0** (12 124 + 3 998 + 4 000 + 1 000 lượt join vào hàng mới) | `storm-*-after*`, `storm-*-s3*` |
| R7 dương tính giả SUPERHUMAN | 251 người thật bị gắn cờ | **0** (bot bị bắt bởi DEVICE_FANOUT: 294/300) | `waiting_room_flag` của phiên S4 |
| R8 tick không có deadline | Quan sát từ log | Chưa tái hiện trên stack; test: PG treo → tick xong < 1,5 s, vẫn giữ leader | `tick_deadline_int_test.go` |

Join khi máy rảnh: p50 10 ms, p95 203 ms (E2). Lần S1 đo được p50 4 s vì lúc đó máy đang chạy song song bộ test tích hợp (load average 45 trên 8 CPU).

Bất biến (`invariants-check.mjs`, sau mọi kịch bản): **I1–I6, W1–W5 đều OK**. Trùng lặp cũ của R4 (jti `01a23b85-…`) được migration giữ lại, đánh dấu `admission_dup`, và nay được in riêng một dòng thông tin, không tính là lỗi.

`commerce.orders`: 55 405 (23:08, trước khi dựng lại) → 65 342 (23:53). Các sự kiện `[TEST-WR]` mới chiếm 9 908 đơn (CANCELLED 9 618, EXPIRED 277, PENDING_PAYMENT 11, PAID 2); phần còn lại là của e2e checkout và các đơn `[TEST-PAY]` của agent VNPay chạy song song.

Sự kiện tạo thêm (đều `[TEST-WR]`, phiên đã ENDED):

| eventId | sessionId | dùng cho |
|---|---|---|
| 01a23cbc-1842-76da-bffa-76ff3cf43957 | a0445c21-f974-4005-b475-893fc9497f70 | S1 (hàng mới) + S2 (checkout đầy) |
| 01a23cc4-72d2-702a-869f-5ac26663b2d5 | 35ec2c44-a040-433e-9adb-2f3b1fe11b2d | S2 (van 1 là giới hạn) |
| 01a23cc7-4ffe-7315-bac0-794ce54f4c80 | 155ad94a-e7a6-49fb-8d99-56d9ee50a678 | S3 hàng nóng A |
| 01a23cc7-8192-7b68-8e54-3caeeac1a317 | 44771298-1bad-44a0-85f9-4254c544fea2 | S3 hàng B |
| 01a23ccb-4676-7200-9ca3-48f1d7c0e353 | 01a05425-8074-4c22-9d97-29fce76469b9 | S4 bot + người thật |
| 01a23cd0-0266-751a-af76-358baa3c9351 | 4b14c327-09a5-4288-bef0-9c3e4ad003ad | S5 tấn công admission |
