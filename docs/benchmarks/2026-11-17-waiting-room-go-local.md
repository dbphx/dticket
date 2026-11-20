# Benchmark local — Phòng chờ ảo: bản Go so với bản TS

> Ngày đo: 2026-11-17 (plan `2026-11-17-go-queue-port`, Task 10) · So với: `docs/benchmarks/2026-11-15-waiting-room-local.md` (bản TS, đo 2026-11-16)
> Công cụ: k6 0.54.0 (Docker), kịch bản ở `tools/loadtest/wr/`, **không sửa kịch bản**. Runbook: `ops/runbooks/waiting-room-local.md`.
>
> **Đọc trước:** cùng một laptop (Apple M1 Pro, 8 nhân, 16 GB, macOS 26.2, OrbStack) với lượt đo TS. k6, Redis, PostgreSQL, nginx và mọi process **dùng chung CPU và RAM**. Hai bên đo **khác ngày**: tải nền của máy (IDE, ứng dụng khác) không giống nhau và không được ghi lại lần này. Chênh lệch nhỏ (vài ms, vài %) nằm trong nhiễu. Không có con số nào ở đây là năng lực production.

---

## 0. Tóm tắt

### Kết quả theo kịch bản

| Kịch bản (tham số giống lượt TS) | TS (2026-11-16) | Go (2026-11-17) | Ghi chú |
|---|---|---|---|
| `wr-prequeue-storm` 5.000 | PASS | **PASS** | join p95 12,5 → 9,2 ms |
| `wr-prequeue-storm` 50.000 | PASS | **PASS** | join p95 7,0 → 13,7 ms, p99 15,9 → 184 ms (một lần khựng ~2 s, mục 3.1) |
| `wr-open` 5.000 | PASS | **PASS** | `open` → ACTIVE 1.228 → 908 ms |
| `wr-open` 20.000 | PASS | **PASS** | `open` → ACTIVE 2.536 → 1.782 ms |
| `wr-steady` 5.000 VU | PASS | **PASS** | origin 0,5 req/s cả hai; dữ liệu cũ nhất 2,59 → 2,31 s |
| `wr-redeem-spike` 70 → 300 → 70 | FAIL (cửa sổ 10 s 8,6 %; threshold k6 `wr_admission_rate_err_pct` max 15,1; 567 × 503) | **FAIL** (chỉ threshold k6 `wr_admission_rate_err_pct` max 10,0) | Mọi kiểm tra PG của Go đều đạt: cả pha 300 sai 0,06 %, cửa sổ 10 s xấu nhất 0,5 %. Threshold k6 đọc `live()` trung bình 10 s nên trượt ở mọi lần đổi rate, bên TS cũng vậy (mục 3.4) |
| `wr-hold-abuse` rate 100, holdRate 150, 3.000 VU | FAIL (B1: 201/s tb 155,4, cửa sổ 10 s 1.966; p95 đơn người thật 901 ms) | **FAIL**, cùng lý do (201/s tb 162,4, cửa sổ 10 s 1.977; p95 663 ms) | Van 2 nằm trong `api-stub`/`admission-guard` (TS, không đổi). Đây là lỗi B1 đã biết, không phải lỗi bản Go |
| `wr-brake` | PASS | **PASS** | phanh sau 3,9 s (TS 1,1 s), ngưỡng 10 s; hồi 35,0 / 44,5 s mỗi bước (TS 30–35 s) |
| `wr-redis-failover` | PASS | **PASS**, nhưng có **25 × HTTP 500** (TS 0) | **Lỗi bản Go G1** (mục 4): timeout đọc Redis bị trả 500 thay vì 503 |

Thêm hai cổng kiểm tra chạy trên `pnpm dev` (không có bên TS để so trong báo cáo cũ):
- **Playwright e2e** (`pnpm e2e`): 4/4 spec đạt với queue Go (api-stub, mock-identity TS giữ nguyên).
- **1K CCU** (`ccu.js`, `VUS=1000`, lượt `ccu-go-20261117-160857`): 1.000/1.000 redeem 200, `ccu_outcome{order_ok}` = 1.000, **0** HTTP 5xx (14.568 × 429 redeem, 1 × 409 redeem được harness thử lại). http p95 10,2 ms. Lượt TS cũ (`results/ccu.summary.json`) cũng có `ccu_outcome` 1.000; file đó không lưu phân bố status nên không so được 5xx.

### Kết luận ngắn

1. **Tính đúng giữ nguyên.** Mọi kiểm tra tính đúng (seq nhóm trước < seq người sau, không seq trùng, không admission trùng, không ai mất chỗ sau FLUSHALL, 300/300 người đã vào vẫn giữ admission) đều đạt, giống bản TS. Hai kịch bản FAIL trượt đúng những tiêu chí bản TS đã trượt. Riêng `redeem-spike`, bản Go còn đạt cả tiêu chí cửa sổ 10 s mà TS trượt.
2. **Một lỗi thật của bản Go (G1, Medium).** Trong lúc Redis bị dồn tải khi khôi phục, lệnh Redis vượt read timeout 3 s của go-redis. Lỗi `i/o timeout` trả về dạng trần nên không được nhận là sự cố Redis: 24 redeem và 1 `/me` nhận **500 `INTERNAL`** thay vì **503 `WR_RECOVERING`**. Bản TS (ioredis không đặt command timeout) không trả 500 nào. Không mất dữ liệu và không trùng (kiểm tra PG đạt), nhưng hợp đồng HTTP lệch (§7: sự cố Redis → 503, không bao giờ 500). Chưa sửa trong task này.
3. **Tài nguyên:** mỗi process queue-http Go dùng **23–155 MiB RSS** (TS 152–517 MiB). CPU (`ps`) thấp hơn hoặc ngang TS ở mọi kịch bản: 4–5 % so với 8–9 % ở storm 5k, 43–47 % so với 75–77 % ở redeem-spike. Controller Go 19–37 MiB (TS 78–311 MiB), CPU p95 ≤ 4,5 % (TS tới 42 %).
4. **Độ trễ:** p50 của Go thấp hơn hoặc ngang TS ở mọi endpoint. Đuôi (p99, max) **xấu hơn** ở vài lượt có đợt kết nối dồn dập: storm 50k (p99 join 184 ms so với 16 ms), các lượt brake/failover (`/status`, admin), và 112 join hết hạn 30 s ở đầu `redeem-spike` (TS: 3). Chưa tìm ra nguyên nhân (mục 4, G2–G3).
5. PG CPU cao hơn rõ ở `brake` (p95 79 % so với 18 %) và `redis-failover` (p95 135 % so với 47 %). Chưa phân tích theo câu lệnh (mục 4, G4).

**Verdict:** bản Go **đạt tiêu chí "không mất tính đúng"** và **nhanh hơn, nhẹ hơn ở trung vị và tài nguyên**. Nó **chưa đạt hoàn toàn "không kém TS"**: G1 (500 thay vì 503 khi Redis chậm) là hồi quy về hợp đồng, phải sửa trước khi bỏ bản TS. G2–G4 (đuôi độ trễ khi dồn kết nối, PG CPU) cần đo lại trước khi kết luận.

---

## 1. Máy, stack và cách đo

| | TS (2026-11-16) | Go (2026-11-17) |
|---|---|---|
| Máy | Apple M1 Pro 8 nhân, 16 GB, macOS 26.2, OrbStack (VM 8 CPU, 7,8 GiB) | giống |
| queue-http | `node apps/queue/dist/main.mjs` × 2 (`:3000`, `:3001`), pool PG 10 | `backend/bin/queue` (`go build`, Go 1.26.3) × 2, `WR_ROLE=http`, pool PG **25** (mặc định mới, `PG_POOL_MAX`), connect timeout 3 s, deadline PG 3 s |
| queue-controller | `node … WR_ROLE=controller` × 1 | `backend/bin/queue`, `WR_ROLE=controller` × 1, pool 10 |
| api-stub, mock-identity | `node <pkg>/dist/main.mjs` | **giống** (TS, không đổi) |
| Redis / PG / nginx | redis:7-alpine, postgres:16-alpine, nginx bench config | giống |
| `LOG_LEVEL` | warn | warn |

- Dựng bằng `pnpm load:stack` (`tools/loadtest/wr/run-stack.sh`, nay build và chạy binary Go; `WR_QUEUE_IMPL=ts` chạy lại bản TS). Mỗi kịch bản chạy bằng `pnpm load wr-<tên>` với **cùng tham số** như lượt TS (cột "Lượt" ở mục 5). Phân tích bằng `analyze.mjs` như cũ.
- **Khác biệt cấu hình đáng kể:** pool PG của queue-http là 25 ở bản Go, so với 10 ở lượt TS (B2 của báo cáo TS dẫn tới mặc định mới trong `config`). Điều này có lợi cho Go ở các kịch bản mà pool PG là nút thắt (`redeem-spike`, `hold-abuse`).
- CPU/RSS của process queue lấy từ `ps` (macOS: `%cpu` là trung bình trượt, nên bị làm mượt), container lấy từ `docker stats`. Cách lấy giống lượt TS.
- Đường tải giống lượt TS: k6 (container) → `host.docker.internal:8080` → nginx → process trên macOS.

---

## 2. Bảng so sánh tổng (độ trễ ms đo ở k6: p50 / p95 / p99)

| Kịch bản | Endpoint | TS | Go | Thông lượng tb / max (req/s) TS → Go | 5xx TS → Go |
|---|---|---|---|---|---|
| storm 5k | join | 6,2 / 12,5 / 19,9 | 4,4 / 9,2 / 15,7 | 41,4 / 51 → 41,4 / 50 | 0 → 0 |
| storm 50k | join | 2,1 / 7,0 / 15,9 | 1,8 / 13,7 / 184,4 | 412,8 / 507 → 411,9 / 533 | 0 → 0 |
| open 5k | `/me` | 3,4 / 11,3 / 21,8 | 2,5 / 11,9 / 24,5 | đỉnh 286 → 274 | 0 → 0 |
| open 20k | `/me` | 2,2 / 11,1 / 31,7 | 2,0 / 8,9 / 25,7 | đỉnh 1.035 → 1.039 | 0 → 0 |
| open 20k | join | 3,0 / 14,8 / 46,7 | 2,3 / 19,4 / 203,1 | 328 / 440 → 328 / 417 | 0 → 0 |
| steady 5k | `/status` | 0,57 / 3,6 / 25,5 | 0,82 / 6,2 / 19,9 | 1.387 / 2.031 → 1.379 / 2.046 | 0 → 0 |
| redeem-spike | redeem (mọi kết quả) | 770 / 5.354 / 7.529 | 579 / 2.372 / 3.331 | 677 / 2.150 → 1.046 / 3.174 | 567 × 503 → 8 × 503 |
| redeem-spike | join | 1.030 / 3.958 / 6.876 | 760 / 2.521 / 6.023 | 158 / 2.278 → 159 / 1.894 | 0 → 0 (timeout 30 s: 3 → **112**) |
| hold-abuse | order (người thật) | 117 / 901 / 1.758 | 6,9 / 663 / 1.778 | — | 503 `INVENTORY_BUSY` của api-stub (thiết kế) |
| hold-abuse | redeem | 407 / 1.723 / 2.840 | 53 / 1.038 / 2.899 | 1.077 / 2.654 → 1.454 / 3.037 | 2 → 29 × 503 |
| brake | redeem | 6,0 / 617 / 1.119 | 3,5 / 602 / 3.390 | 1.897 / 3.791 → 1.354 / 2.872 | 2 → 13 × 503 |
| brake | `/status` | 0,59 / 16 / 325 | 0,57 / 336 / 2.339 | 256 / 1.729 → 345 / 1.317 | 0 → 0 |
| failover | redeem | 4,7 / 554 / 1.190 | 16,0 / 1.830 / 5.320 | 1.826 / 3.637 → 744 / 2.746 | 1.823 × 503 → 1.616 × 503 + **24 × 500** |
| failover | join | 3,9 / 723 / 1.376 | 12,5 / 2.058 / 4.003 | 78,5 / 1.771 → 80,2 / 1.522 | 4 → 43 × 503 (khôi phục, thiết kế) |

Số redeem/s ở `redeem-spike`, `hold-abuse`, `brake`, `failover` chủ yếu là **429 thử lại** (A3 của báo cáo TS). Số này phụ thuộc thời gian chờ `retryAfterMs` và độ trễ của chính k6, nên không phải thước đo thông lượng của server.

### Tài nguyên process queue (`ps`: CPU % p50 / p95 / max · RSS max MiB)

| Kịch bản | queue-http :3000 TS → Go | queue-http :3001 TS → Go | controller TS → Go |
|---|---|---|---|
| storm 5k | 6 / 9,4 / 18,1 · 208 → 2,9 / 4,6 / 4,9 · **24** | 6,3 / 8,4 / 11,2 · 196 → 2,7 / 4,3 / 5,9 · **23** | 0,4 / 1 / 1,2 · 83 → 0,2 / 0,7 / 0,7 · **20** |
| storm 50k | 22,1 / 28,3 / 41,7 · 276 → 13 / 16,4 / 17 · **39** | 21,1 / 26,4 / 28,4 · 286 → 12,7 / 15,7 / 15,8 · **37** | 0,2 / 0,9 / 1,2 · 78 → 0 / 0,1 / 0,4 · **20** |
| open 5k | 9,6 / 16 / 18,6 · 211 → 4,7 / 9,1 / 13 · **30** | 11 / 18,2 / 27,2 · 203 → 4,3 / 9,3 / 12,9 · **28** | 0,5 / 2,3 / 2,4 · 106 → 0,1 / 0,6 / 0,9 · **21** |
| open 20k | 19,1 / 27,6 / 30,1 · 217 → 11,7 / 22,5 / 25,2 · **33** | 18,9 / 26,8 / 27,2 · 219 → 11,4 / 22,9 / 25,6 · **32** | 0,3 / 1,4 / 2,7 · 145 → 0 / 0,2 / 0,4 · **25** |
| steady 5k | 0,7 / 9,5 / 10 · 169 → 0,4 / 4,8 / 6,5 · **31** | 0,1 / 10,3 / 10,4 · 152 → 0 / 5 / 6 · **29** | 0,6 / 2,7 / 4,4 · 83 → 0,1 / 0,8 / 1,1 · **19** |
| redeem-spike | 22,5 / 76,9 / 96,2 · 421 → 28,1 / 43,1 / 44,2 · **149** | 25,9 / 75,2 / 86,2 · 517 → 29,4 / 46,6 / 48 · **155** | 1,1 / 42 / 54,5 · 264 → 0,1 / 4,5 / 4,9 · **34** |
| hold-abuse | 24,6 / 55 / 70,3 · 389 → 27,4 / 43,6 / 46,6 · **127** | 21,2 / 46,6 / 81,5 · 425 → 26,7 / 42,1 / 46,3 · **113** | 0,6 / 15,8 / 20,6 · 310 → 0,1 / 1,2 / 10,7 · **37** |
| brake | 41,6 / 59,5 / 64,3 · 501 → 24,6 / 41,7 / 46,1 · **92** | 38,6 / 56,2 / 57,5 · 284 → 25,2 / 41,8 / 48,2 · **83** | 0,4 / 12 / 17,2 · 189 → 0 / 1,4 / 1,7 · **26** |
| failover | 35,2 / 59,7 / 86,9 · 334 → 20,2 / 41 / 45,9 · **110** | 34,5 / 55,6 / 57,4 · 326 → 18,9 / 41,8 / 47,1 · **106** | 0,4 / 13,1 / 72,7 · 311 → 0,1 / 1,6 / 2,8 · **37** |

### Container (`docker stats`: CPU % p95 / max · RAM max MiB), các lượt nặng

| Kịch bản | PostgreSQL TS → Go | Redis TS → Go | nginx TS → Go | k6 TS → Go (CPU p95 / max) |
|---|---|---|---|---|
| redeem-spike | 92,6 / 101,6 · 120 → 43,5 / 54,8 · 214 | 95,2 / 108,5 → 48,6 / 52,5 | 197,7 / 219,9 → 47,8 / 49,6 | 453 / 639 → 481 / 515 |
| hold-abuse | 54,4 / 60,7 · 151 → 74,8 / **470,2** · 243 | 42 / 44,8 → 39,2 / 86,6 | 46,4 / 133,6 → 79,9 / 224,1 | 299 / 586 → 301 / 404 |
| brake | 18,2 / 28,6 · 160 → **79,3 / 176** · 248 | 35,2 / 36,8 → 46 / 94 | 38,2 / 40,5 → 55 / 182,8 | 198 / 213 → 254 / 465 |
| failover | 46,8 / 78,7 · 182 → **135,3 / 205,8** · 289 | 33,9 / 39,1 → 74,4 / 141 | 41,3 / 129,9 → 46,5 / 154,7 | 191 / 611 → 336 / 502 |

---

## 3. Theo kịch bản

### 3.1 `wr-prequeue-storm`

| Kiểm tra | 5k TS | 5k Go | 50k TS | 50k Go |
|---|---|---|---|---|
| join p95 ≤ 300 ms | PASS (12,5) | PASS (9,2) | PASS (7,0) | PASS (13,7) |
| 5xx < 0,1 % | PASS (0/5.004) | PASS (0/5.004) | PASS (0/49.954) | PASS (0/49.838) |
| Batch PG trễ < 2 s | PASS (748 ms) | PASS (990 ms) | PASS (823 ms) | PASS (1.005 ms) |
| Mọi join PRE có trong PG | PASS 5.004/5.004 | PASS 5.004/5.004 | PASS 49.954/49.954 | PASS 49.838/49.838 |

- **Trễ batch PG cao hơn ~250 ms** (p50 962 so với 663 ms ở 5k): `TicketWriter` Go flush theo nhịp cố định 1 s, nên một dòng chờ tới gần 1 s. Vẫn dưới ngưỡng 2 s. Đây là hành vi của nhịp ghi, không phải PG chậm.
- **50k Go:** k6 bỏ 114 iteration (`dropped_iterations`, TS: 0), nên 49.838 join tới nơi so với 49.954. Có một lần khựng: giây 09:17:52 UTC chỉ có 121 join, giây kế tiếp có 215 join > 150 ms (max 1.568 ms). Lần khựng này **không** trùng lần Redis chụp RDB (09:17:38, xong trong 0,1 s), và log queue Go không có cảnh báo nào trong lượt này. Chưa rõ nguyên nhân (G2). p99 184 ms là do lần khựng đó; p50 vẫn 1,8 ms.

### 3.2 `wr-open`

| Kiểm tra | 5k TS | 5k Go | 20k TS | 20k Go |
|---|---|---|---|---|
| ACTIVE ≤ 5 s sau `open` | PASS 1.228 ms | PASS 908 ms | PASS 2.536 ms | PASS 1.782 ms |
| — trong đó `open` → OPENING (chờ nhịp controller) | 1.019 ms | 673 ms | 741 ms | 1.012 ms |
| — OPENING → ACTIVE (job mở cửa + nhịp) | 210 ms | 235 ms | 1.795 ms | **770 ms** |
| Đỉnh `/me` ≤ N/10 | PASS 286/500 | PASS 274/500 | PASS 1.035/2.000 | PASS 1.039/2.000 |
| Mọi người nhóm trước có seq, không trùng | PASS 5.029 | PASS 5.033 | PASS 20.124 | PASS 20.194 |
| seq nhóm trước < seq người sau | PASS | PASS | PASS | PASS |

Ở 20k, phần OPENING → ACTIVE của Go nhanh hơn 2,3 lần (770 so với 1.795 ms). Lưu ý của báo cáo TS về cách dựng độ trải `/me` vẫn áp dụng. Lượt TS còn hai threshold p95 join/`/me` đã bị bỏ khỏi `open.js` sau đợt đo TS, nên lượt Go không có.

### 3.3 `wr-steady` (5.000 VU, giữ 120 s)

Cả hai PASS. Origin `/status` max 0,5 req/s. Dữ liệu cũ nhất 2.593 → 2.309 ms (p99 2.344 → 2.099). 249.574 so với 249.584 request `/status`, 0 lỗi. Đây là cache nginx làm việc; queue chỉ thấy 0,5 req/s.

### 3.4 `wr-redeem-spike` (5.000 VU, 70 → 300 → 70)

| Kiểm tra | TS | Go |
|---|---|---|
| admission/s ±5 % cả pha (PG) | PASS: 70,0 / 285,0 (4,99 %) / 69,4 | PASS: 70,03 / **299,8 (0,06 %)** / 70,0 |
| … mọi cửa sổ 10 s ±5 % (PG) | **FAIL**: 0 / 8,63 / 2,71 % | **PASS**: 0,29 / 0,5 / 0,29 % |
| `brakeFactor` giữ 1 | PASS | PASS |
| k6 `wr_5xx` rate < 0,1 % | **FAIL** (567 × 503) | PASS (8 × 503) |
| k6 `wr_admission_rate_err_pct` max ≤ 5 | **FAIL** (max 15,1, p95 11,1) | **FAIL** (max 10,0, p95 9,1) |

- **Go trượt đúng một threshold mà TS cũng trượt** (k6 exit 99). Threshold này lấy `live().redeemsPerSec` (trung bình trượt 10 s, tính trong Redis) so với `effectiveRate`, bắt đầu từ `SETTLE_S` = 15 s sau mỗi lần đổi rate. Số đo từ PG (nguồn sự thật) cho thấy van 1 bám 0,06 % và cửa sổ 10 s xấu nhất 0,5 %. Trung vị của threshold vẫn 7,1 % ở Go (TS 7,4 %), tức sai lệch có hệ thống của cách lấy mẫu, không phải van 1. **Không phải hồi quy của Go.**
- Pool PG 25 (so với 10) và CPU thấp hơn khiến chỉ còn 8 redeem 503 (TS 567). Log Go có 159 `redeem: admission sign/insert failed` (`timeout: context deadline exceeded`) trên mọi lượt cộng lại, đều được rollback hoặc settle từ PG.
- **112 join hết hạn 30 s ở đầu lượt** (TS: 3, rải rác về sau). Cả hai bên đều có đợt 5.000 VU join cùng lúc ở giây đầu, với đuôi 12–28 s (TS max 28.016 ms, Go max 29.845 ms). Ở Go, nhiều request vượt mốc 30 s của k6 hơn. Các giá trị kiểu ~15 s, ~31 s khớp với backoff gửi lại SYN khi hàng đợi accept đầy (`kern.ipc.somaxconn` = 128). Đây là suy luận, chưa chứng minh. Server Go không log lỗi nào trong khoảng đó (G3).

### 3.5 `wr-hold-abuse` (3.000 VU, rate 100, holdRate 150)

| Kiểm tra | TS | Go |
|---|---|---|
| 201/s ≤ holdRate (mỗi giây) | **FAIL**: tb 155,4, max 356 | **FAIL**: tb 162,4, max 359 |
| Cửa sổ 10 s ≤ 1.650 | **FAIL**: 1.966 | **FAIL**: 1.977 |
| p95 đơn người thật ≤ 300 ms (cũng là threshold k6 duy nhất trượt) | **FAIL**: 901 ms (p50 117) | **FAIL**: 663 ms (p50 6,9) |
| Van 2 có chặn | PASS (503/s tới 366) | PASS (503/s tới 403) |
| k6 `wr_live_holds_per_sec` max ≤ 165 | PASS (162) | PASS (159,7) |

**Cùng thất bại với TS, không phải hồi quy của Go.** Van 2 (`HoldValve`, `packages/admission-guard`) chạy trong `api-stub` TS, không thuộc phần port. Lỗi B1 của báo cáo TS (fallback in-process khi lệnh Redis chậm hơn 250 ms) vẫn còn nguyên. Queue Go chỉ phát admission. p95 đơn người thật tốt hơn (663 so với 901 ms) nhưng vẫn quá 300 ms vì máy bão hoà. Trong lượt này có 2 join và 29 redeem trả 503. Log Go cùng lúc (16:53–16:54) có `admission sign/insert failed` (deadline PG 3 s) và `redis unavailable … i/o timeout`, khớp với đường fail-safe 503. PG có một mẫu 470 % CPU (G4).

### 3.6 `wr-brake`

| Kiểm tra | TS | Go |
|---|---|---|
| `brakeFactor` < 1 trong ≤ 10 s | PASS 1.075 ms | PASS **3.906 ms** |
| Hồi dần (+0,1, cách ≥ ~30 s) | PASS: 30,4 / 30,1 / 31,2 / 34,5 s | PASS: 35,0 / 44,5 s (lượt 180 s chỉ kịp hai bước) |
| Admission trước / trong phanh | 70,1 / 34,35 /s | 68,9 / 34,3 /s |
| Mọi threshold k6 | PASS | PASS |

Phản ứng 3,9 s nằm trong lưới đánh giá 5 nhịp (tối đa ~5 s sau khi health tới controller). Bước hồi 44,5 s dài hơn TS. Route `/internal/dev/health` của Go chậm hơn trong lượt này (p95 615 ms, p99 3,1 s, so với 246 ms / 625 ms), nên mẫu health tới muộn hơn. Đây là ứng viên giải thích, chưa kiểm chứng. Tiêu chí vẫn đạt.

### 3.7 `wr-redis-failover` (2.000 VU, FLUSHALL ở giây 90)

| Kiểm tra | TS | Go |
|---|---|---|
| ACTIVE lại ≤ 60 s | PASS: mất `live` 1.532 ms, FLUSHALL → ACTIVE 2.714 ms | PASS: 1.506 ms, FLUSHALL → ACTIVE 3.406 ms |
| Người đã vào vẫn giữ admission | PASS 300/300 | PASS 300/300 |
| seq mọi lần join khớp PG | PASS 18.626, 0 lệch | PASS 18.104, 0 lệch |
| Không admission / seq trùng trong PG | PASS 0/0/0/0 | PASS 0/0/0/0 |
| Không ai mất seq (`/me` sau đổi gen) | PASS 982 giữ | PASS 1.675 giữ |
| Mọi threshold k6 | PASS | PASS |
| HTTP 500 | **0** | **25** (24 redeem, 1 `/me`) |

- Khôi phục dựng lại 7.724 entry và 5.781 admission trong 277 ms (log controller `recovery done (P1)`).
- **25 × 500 là G1** (mục 4). Ngoài ra là 1.616 redeem và 43 join 503 trong lúc khôi phục, đúng thiết kế (`WR_RECOVERING`).
- `unique23505InQueueLogsSinceStackStart` 98 (TS 6): số `23505` trong log kể từ lúc dựng stack, gồm cả các lượt trước. Đó là ràng buộc UNIQUE làm đúng việc (settle từ PG); kiểm tra trùng lặp trong PG đều bằng 0.

---

## 4. Lỗi và điểm cần theo dõi của bản Go

| # | Mức | Mô tả | Bằng chứng |
|---|---|---|---|
| **G1** | **Medium** (lệch hợp đồng §7) | **Timeout đọc Redis trả `500 INTERNAL` thay vì `503 WR_RECOVERING`.** go-redis mặc định `ReadTimeout` 3 s. Khi lệnh vượt timeout, lỗi trả về chỉ có chữ `i/o timeout` (bị bọc `wrRedeem: …`). `isRedisOutage` (`backend/internal/wr/httpapi/errors.go`) chỉ nhận `*net.OpError`, các errno và vài chuỗi, nên lỗi rơi xuống nhánh `unhandled error` → 500. Bản TS: ioredis không đặt command timeout nên không có lỗi này. Hướng sửa (chưa làm): coi `os.ErrDeadlineExceeded` / `net.Error.Timeout()` là sự cố Redis, kèm test | `redis-failover-20261117-165855-go`: http 500 = 24 redeem + 1 `/me`. Log `queue-http-*`: 25 dòng `"msg":"unhandled error"` (17:00–17:01), 24 với `"err":"wrRedeem: i/o timeout"` và 1 với `"err":"i/o timeout"`. Cùng lúc có `cfg read failed: i/o timeout`. Redis CPU max 141 % trong khôi phục |
| G2 | Low (chưa rõ) | Một lần khựng ~2 s ở `prequeue-storm` 50k (join p99 184 ms, TS 16 ms) | Giây 09:17:52–53 UTC, không trùng RDB, không có log cảnh báo |
| G3 | Low (chưa rõ, xem 6.2) | Đợt 5.000 kết nối đồng thời ở đầu `redeem-spike`: 112 join quá 30 s (TS 3). Cả hai bên có đuôi 12–28 s cùng kiểu | phân bố theo giây ở mục 3.4 |
| G4 | Low (chưa phân tích) | PG CPU cao hơn TS ở `brake` (p95 79 %, max 176 %; TS 18 / 29 %), `redis-failover` (135 / 206 %; TS 47 / 79 %) và một mẫu 470 % ở `hold-abuse`. Pool lớn hơn (25 so với 10) cho phép nhiều truy vấn song song hơn. Chưa bật `pg_stat_statements` | mục 2, bảng container |
| G5 | Info | `TicketWriter flush failed: deadlock detected (40P01)` khi hai queue-http upsert cùng dòng ticket. **Bản TS cũng có** (log TS lưu ở `results/logs-ts-20261116/`: 2 + 2 dòng). Lần flush sau ghi lại, nên không mất dòng (kiểm tra "seq khớp PG" đạt) | log Go: 22 dòng `TicketWriter flush failed` trên mọi lượt |
| **G6** | **Critical** (mất dữ liệu) | **Join trả 200 nhưng dòng ticket không vào PG (storm 50k: 29 dòng).** go-redis mặc định `MaxRetries` 3 và `ReadTimeout` 5 s: khi Redis khựng > 5 s, `join.lua` đã commit nhưng phản hồi trễ, go-redis gửi lại EVALSHA; lần chạy lại trả `EXISTING` và join chỉ ghi PG khi `NEW`. Cùng kiểu với leave, redeem, settle và `advance.lua` của controller. **Đã sửa (GO-API-11):** client Redis của queue (cả http và controller) `MaxRetries=-1`, `ReadTimeout` 3 s, giữ dial retry; join ghi PG cả khi `EXISTING`; leave / redeem / settle tự lành khi phản hồi bị mất. Identity có client riêng không retry. **Chờ đo lại** `prequeue-storm` 50k (kèm đối chiếu Redis ↔ PG) và `redis-failover` (bỏ retry nghĩa là mỗi kết nối pool chết sau khi Redis khởi động lại trả một 503) | `prequeue-storm-20261119-143921-go-all-50k`: k6 47.032 PRE = Redis `preCount` 47.032, PG 47.003. Phân tích: `.superpowers/sdd/2026-11-18-go-api-web/g6-diagnosis.md` |

---

## 5. Kết quả thô

`tools/loadtest/wr/results/` (gitignore). Log service của lượt Go: `results/logs/*.log`. Log của lượt TS đã chép sang `results/logs-ts-20261116/` trước khi stack Go ghi đè.

| Kịch bản | Lượt TS | Lượt Go | Tham số |
|---|---|---|---|
| prequeue-storm 5k | `prequeue-storm-20261116-123459-5k` | `prequeue-storm-20261117-161350-go-5k` | mặc định (`K6_VUS` 5000, 120 s) |
| prequeue-storm 50k | `prequeue-storm-20261116-125609-50k` | `prequeue-storm-20261117-161733-go-50k` | `K6_VUS=50000` |
| open 5k | `open-20261116-123717-5k` | `open-20261117-164029-go-5k` | mặc định |
| open 20k | `open-20261116-125831-20k` | `open-20261117-164239-go-20k` | `K6_VUS=20000` |
| steady 5k | `steady-20261116-122721-5k` | `steady-20261117-164450-go-5k` | `K6_VUS=5000 K6_DURATION=120` |
| redeem-spike | `redeem-spike-20261116-123911` | `redeem-spike-20261117-164819-go` | mặc định (5.000 VU, 70 → 300 → 70) |
| hold-abuse | `hold-abuse-20261116-124216` | `hold-abuse-20261117-165138-go` | mặc định (3.000 VU, rate 100, holdRate 150) |
| brake | `brake-20261116-124540` | `brake-20261117-165522-go` | mặc định |
| redis-failover | `redis-failover-20261116-124858` | `redis-failover-20261117-165855-go` | mặc định (FLUSHALL ở giây 90) |
| 1K CCU (`pnpm dev`) | `ccu.summary.json` (chỉ có summary) | `ccu-go-20261117-160857` | `VUS=1000`, k6 chạy tay như `run-scenario.sh` (script này đòi bench stack) |

Lệnh 1K CCU (trên `pnpm dev`):

```bash
npx tsx tools/loadtest/wr/gen-tokens.ts 1100
docker run --rm -i --add-host=host.docker.internal:host-gateway -v "$PWD/tools/loadtest/wr:/scripts" \
  -e BASE=http://host.docker.internal:8080 -e QUEUE=http://host.docker.internal:3000 -e VUS=1000 \
  -e INTERNAL_TOKEN=<từ .env.local/.env.example> grafana/k6:0.54.0 run --quiet \
  --summary-export /scripts/results/<run>.summary.json --out json=/scripts/results/<run>.json.gz /scripts/ccu.js
```

Các lượt `prequeue-storm` 100k và `open` 50k / 100k, cũng như `steady` 10k và `redeem-spike` 150, **không chạy lại** với bản Go.

---

## 6. Đo lại sau đợt sửa GO-11 (2026-11-17 tối → 2026-11-18)

Phần này bổ sung, **không thay** các số ở trên. Binary Go đã gồm mọi bản sửa GO-11: JWKS single-flight, timeout Redis → 503, shutdown, v.v.

### 6.1 G1 (timeout đọc Redis trả 500): đã sửa

`isRedisOutage` nay nhận cả `os.ErrDeadlineExceeded` và mọi `net.Error` có `Timeout()`. Test `TestRedisStallIs503` có hai trường hợp:

- lỗi trần `wrRedeem: i/o timeout` (đúng dạng đã thấy trong lượt failover) → 503 `WR_RECOVERING`, `Retry-After: 5`;
- Redis thật bị `CLIENT PAUSE` 15 s → cũng ra 503.

**Đo lại `wr-redis-failover` (2026-11-18, lượt `redis-failover-20261118-155545-go-g1check`, loadavg ~11–14): PASS, 0 × HTTP 500** (lượt gốc có 25). Log queue-http không có dòng `unhandled error` nào. Mọi kiểm tra tính đúng đều đạt: seqLost 0, admittedLost 0 (300/300), không trùng, 19.256 join khớp PG. Flush → ACTIVE mất 2.488 ms.

Có 1.476 × 503, là phản hồi đúng hợp đồng trong lúc RECOVERING.

Lượt này còn có 1.816 × 502. Đây là lỗi `no live upstreams` của nginx, xảy ra sau 11 lần `connect() failed (111: Connection refused)` tới host-gateway của OrbStack, cùng kiểu đã thấy ở diag3/diag4 (mục 6.2). Lỗi nằm ở đường mạng nginx → host. Queue không log lỗi nào trong lúc đó.

### 6.2 G3 (112 join hết hạn 30 s ở đầu `redeem-spike`): điều tra, không sửa code

**Bằng chứng từ lượt gốc** (`redeem-spike-20261117-164819-go`). Tách thời gian theo pha của từng request trong `json.gz` (script `k6phase.py`, ở scratchpad của phiên):

- 112 join lỗi gồm 102 `request timeout` (k6 error 1050) và 10 `dial: i/o timeout` (1211).
- Ở 67/112 request lỗi, pha chiếm nhiều thời gian nhất là **kết nối TCP** từ k6 tới `host.docker.internal:8080`. Pha này trung bình ~3 s, khớp với backoff gửi lại SYN. Bên TS: cả 3 lỗi đều nằm ở pha chờ phản hồi.
- Trong lúc đó server Go không log lỗi nào và không có `ErrPoolTimeout`.

Như vậy phần lớn các request hỏng ở đoạn mạng **trước** nginx: listener cổng 8080 của OrbStack trên macOS có `maxqlen` 128.

**Đo lại có lấy mẫu** hàng đợi listen mỗi giây (`netstat -Lan`, bộ đếm `listen queue overflow`):

| Lượt | Đường đi của k6 | loadavg máy (đầu → cuối) | join lỗi 0 (timeout) | join 502 | Ghi chú |
|---|---|---|---|---|---|
| gốc `…164819-go` | host `:8080` | không ghi | 112 | 0 | |
| `…173052-go-diag1` | host `:8080` | ~20 | 897 | 0 | bộ lấy mẫu nặng (`netstat -an`) làm nhiễu, cả Redis/PG đều timeout 3 s → bỏ |
| `…173518-go-diag2` | host `:8080` | 15 → 96 | 114 | 0 | **máy ngủ giữa lượt** (k6 chạy 15.314 s) → bỏ |
| `…085456-go-diag3` | host `:8080` | 37 → 93 | **1** | 13.727 | |
| `…085824-go-diag4-compose` | mạng compose (`K6_NET=compose`) | 81 → 66 | **1** | 15.937 | |

Kết luận:

- **Hàng đợi listen của queue Go (`*.3000`, `*.3001`) luôn 0/128.** Bộ đếm overflow của macOS giữ 0 trong mọi lượt.
- Chỉ listener 8080 của OrbStack bị đầy: tới 106/128 ở diag1.
- Ở diag3 và diag4, số join timeout giảm từ 112 xuống 1. Nhưng nginx lại ghi 76 lần `connect() failed (111: Connection refused)` tới upstream `0.250.250.254:3000/3001`, tức proxy host-gateway của OrbStack. Sau đó nginx đánh dấu upstream hỏng và trả **37.764 lần `no live upstreams`** (502). Lỗi này xảy ra cả khi k6 đi qua mạng compose.

**Kết luận G3: chưa xác định được nguyên nhân (inconclusive).**

- **67/112** request lỗi kẹt chủ yếu ở pha kết nối TCP, tức đường mạng cục bộ trước nginx (listener 8080 của OrbStack, backlog 128). Phần này không thuộc queue Go.
- **~45/112** request lỗi đã kết nối xong nhưng phải chờ phản hồi quá 30 s, sau nginx. Bên TS chỉ có 3 lỗi kiểu này. **Chưa loại trừ được** khả năng queue Go nghẽn khi tải dồn. Bằng chứng gián tiếp nghiêng về đường mạng (pool không cạn, listener queue luôn 0/128, server không log lỗi, các lượt đo lại chỉ còn 1 timeout), nhưng các lượt đo lại lại hỏng theo kiểu khác (502 `no live upstreams` vì host-gateway từ chối kết nối). Vì vậy chúng không thay được lượt gốc để so với TS.
- Số request vượt 30 s thay đổi rất mạnh theo tải nền: hôm nay `BTLEServer` chiếm 100 % một nhân, loadavg 40–90. Chênh lệch 112 so với 3 **chưa đủ** để quy cho bản Go, nhưng cũng **chưa đủ** để kết luận bản Go vô can.

Bản sửa trước của mục này khẳng định G3 "không nằm trong queue Go". Khẳng định đó vượt quá những gì bằng chứng cho thấy, nên đã được rút lại.

**Không đổi cấu hình client.** Không có bằng chứng nào cho thấy cấu hình là nguyên nhân.

**Đề xuất:** đo lại G3 trên Linux hoặc staging, với k6 chạy ngoài máy chủ của stack, trước khi kết luận về đuôi độ trễ.

### 6.3 G2 (khựng ~2 s ở `prequeue-storm` 50k): chưa rõ, không đo lại

- Trong lượt gốc, cả 505 join > 150 ms đều có pha chiếm nhiều thời gian nhất là **chờ phản hồi** (blocked/connect max 48 ms, waiting p50 314 ms, max 1.568 ms). 215 join trong số đó bắt đầu ở giây 09:17:53.
- Vậy lần khựng nằm sau khi kết nối tới nginx đã mở. Nó nằm ở nginx → upstream (proxy host-gateway như trên) hoặc trong queue.
- Không có số đo phía server để tách hai khả năng này. Log Go không có cảnh báo nào.
- Với tải nền hiện tại (loadavg 40–90), một lượt đo lại 50k sẽ không so được với số cũ, nên **không chạy lại**. Mục này để mở (Low).

### 6.4 Kết quả thô của phần này

`tools/loadtest/wr/results/redeem-spike-20261117-173052-go-diag1`, `…-20261117-173518-go-diag2`, `…-20261118-085456-go-diag3`, `…-20261118-085824-go-diag4-compose`. Log mẫu hàng đợi listen nằm ở scratchpad của phiên (`tcp-go-diag*.log`), không commit.

## 7. `wr-hold-abuse` với `api` Go (GO-API-3, 2026-11-18)

Bench stack giờ chạy `backend/bin/api` (Go) trên :4020 thay cho `api-stub` TS (`WR_API_IMPL=ts` để chạy lại bản TS). Van 2 là `internal/guard` với bản sửa B1: timeout Redis trên client đang kết nối là "chậm" (503 `INVENTORY_BUSY`), không vào breaker và không lấy token in-process. Client Redis của guard dùng `guard.TuneRedisOptions` (không retry lệnh, 1 lần dial, DialTimeout 200 ms). Queue Go, mock-identity TS, kịch bản mặc định (3.000 VU, rate 100, holdRate 150, holdBudget 6).

Lượt `hold-abuse-20261118-164235-go-api`. loadavg trước lượt **10,5** (1 phút); trong lượt lên tới ~48 (k6 + stack cùng máy).

| Kiểm tra | TS `…20261116-124216` | queue Go + api-stub TS `…20261117-165138-go` | **queue Go + api Go** `…20261118-164235-go-api` |
|---|---|---|---|
| 201/s trung bình (cận 150) | 155,4 | 162,4 | **138,8** |
| 201/s max một giây (≤ 2 × holdRate = 300) | 356 | 359 | **233** |
| Cửa sổ 10 s xấu nhất ≤ 1.650 | **FAIL** 1.966 | **FAIL** 1.977 | **PASS 1.644** |
| Đơn bot / admission ≤ holdBudget 6 | 8,17 (6.964 / 852) | 9,66 (8.096 / 838) | **5,87 (4.956 / 845)** |
| p95 / p99 đơn người thật (ms, mục tiêu p95 ≤ 300) | 901 / 1.758 | 663 / 1.778 | **594 / 1.063** (vẫn FAIL) |
| `POST /v1/me/orders` 503 | 42.728 | 50.831 | 55.311 |
| `wr_live_holds_per_sec` max ≤ 165 | 162 | 159,7 | 162 |
| Người thật nhận 429 `HOLD_BUDGET_EXCEEDED` (`wr_unexpected` real_order) | 52 | 1 | **460** |

**Gate B1: PASS.** Cửa sổ 10 s 1.644 ≤ 1.650 và bot 5,87 đơn/admission ≤ 6. Bản TS và bản api-stub TS đều vượt cả hai cận. Log api Go không có dòng `Redis unreachable … in process` nào: Redis không sập, nên không có token in-process cộng đè lên bucket Redis.

**Cái giá của B1, cần theo dõi:**

- Log api có **2.716** dòng `Redis slow, valve 2 answers INVENTORY_BUSY` và **1.727** dòng `Redis slow and no fresh PG revocation list: fail closed`. Khoảng 4.443 trong 55.311 lần 503 là 503 "chậm". Phần còn lại là bucket chung hết token (thiết kế; `wr_live_hold_global_503_per_sec` tới 437).
- Lệnh `hold_budget.lua` bị bỏ chờ sau 250 ms **vẫn có thể commit** trong Redis. Khi đó người mua nhận 503, nhưng `holdsUsed` và `lastHoldAt` đã tăng. Lần thử lại sau 1 s trúng khoảng cách 3 s và nhận 429 `HOLD_BUDGET_EXCEEDED`. 460 người thật gặp đúng chuỗi này (TS: 52, queue Go + api-stub TS: 1). Script k6 coi đó là lỗi và bỏ cuộc (`wr_real_order_gave_up` 3.243, so với 2.624 / 2.598). Đây cũng là lý do 201/s trung bình (138,8) thấp hơn holdRate: một phần token bị lệnh "chậm" đã commit tiêu mất.
- p95 đơn người thật vẫn quá 300 ms, như mọi lượt trước, vì máy bão hoà (loadavg ~48 trong lượt).

Đề xuất (không làm trong GO-API-3): đo lại trên Linux/staging. Nếu số 503 "chậm" và 429 sau 503 còn cao, cân nhắc nới `RedisTimeout` của van 2, hoặc trả 429 có `retryAfterMs` đúng thay vì 503 khi lệnh Lua bị bỏ chờ đã commit.

Kết quả thô: `tools/loadtest/wr/results/hold-abuse-20261118-164235-go-api.*` (gitignored, như các lượt khác). Log api của lượt được lưu ở scratchpad của phiên, không commit.

## 8. Toàn bộ Go: queue + api + identity (GO-API-8, 2026-11-19)

Backend TS đã bị xoá (commit `GO-API-8 chore`). Bench stack giờ chỉ còn binary Go: `queue` (http :3000, :3001 và controller), `api` :4020 (identity phát token người mua, catalog, orders, van 2). Không còn `WR_QUEUE_IMPL` / `WR_API_IMPL`. Cùng kịch bản, cùng tham số như mục 5 (`RUN_TAG=go-all…`).

> **Đọc trước: lượt đo này không dùng được để so hiệu năng.** Máy rất bận suốt buổi: Chrome và `BTLEServer` chiếm nhiều nhân, loadavg 1 phút từ 10 lên 83 ngay trong lượt chạy. Quy tắc là chờ tối đa 5 phút cho tới khi load 1 phút ≤ 20, quá thì vẫn chạy và đánh dấu nhiễu. Ba lượt đầu chạy khi load còn > 20. Các lượt sau bắt đầu dưới 20 nhưng lên 30–83 trong lúc chạy. Khoảng 15:11 OrbStack/docker bị treo: k6 của `hold-abuse` ngừng ghi kết quả và `docker ps` / `docker stats` không trả lời. Lượt đó bị huỷ, còn `brake` và `redis-failover` **không chạy**. Ngân sách ~90 phút đã hết.

### 8.1 Kết quả theo kịch bản

| Kịch bản | TS (2026-11-16) | queue Go + api-stub TS (2026-11-17) | **Toàn bộ Go (2026-11-19)** | loadavg 1 phút đầu → cuối | Ghi chú |
|---|---|---|---|---|---|
| `prequeue-storm` 5k | PASS | PASS | **PASS** | 61,8 → 27,1 (nhiễu) | join p95 12,5 / 9,2 / **26,3** ms |
| `prequeue-storm` 50k | PASS | PASS | **FAIL thật** (G6) | 28,0 → 56,8 (nhiễu) | 105 × 503 (0,22 %) và **29 join PRE không có trong PG** (8.3). Đã tìm ra nguyên nhân và sửa (G6, GO-API-11); chờ đo lại |
| `open` 5k | PASS | PASS | **lượt không hợp lệ** (máy quá tải / OrbStack): kiểm tra PG PASS, k6 `wr_5xx` trượt vì 502 nginx | 24,1 → 40,7 (nhiễu) | 689 join 502 nginx `no live upstreams` (proxy OrbStack, không tới queue) |
| `open` 20k | PASS | PASS | **lượt không hợp lệ** (máy quá tải / OrbStack): kiểm tra PG PASS, k6 `wr_5xx` và `wr_pre_no_seq` trượt vì 502 nginx | 18,7 → 30,8 | 4.732 `/me` + 27 join 502 nginx |
| `steady` 5k | PASS | PASS | **lượt không hợp lệ** (máy quá tải / OrbStack), không phải FAIL (dữ liệu `/status` cũ nhất 28,7 s, ngưỡng 3 s) | 15,1 → **82,0** | origin max 3,7 req/s (đạt, < 50); queue-http p95 5 % CPU |
| `redeem-spike` | FAIL | FAIL (chỉ threshold k6) | **lượt không hợp lệ** (máy quá tải / OrbStack), không phải FAIL (kiểm tra PG pha 70 đầu trượt) | 17,0 → **83,5** | pha 70 đầu chỉ 64,95/s (7,2 %), cửa sổ 10 s 14,1 %; pha 300 đúng 300,0/s; 1.488 timeout phía k6 |
| `hold-abuse` | FAIL | FAIL; api Go (mục 7): **PASS** gate B1 | **huỷ**, không có kết quả | 10,6 → (docker treo) | |
| `brake` | PASS | PASS | **không chạy** | — | |
| `redis-failover` | PASS | PASS (G1 đã sửa, 6.1) | **không chạy** | — | |

"Lượt không hợp lệ" nghĩa là kết quả do máy quá tải hoặc proxy OrbStack gây ra (502 nginx, k6 timeout, queue dùng ít CPU), không dùng để kết luận PASS / FAIL. Chỉ storm 50k là FAIL thật (G6).

### 8.2 Độ trễ (ms, k6: p50 / p95 / p99)

| Kịch bản | Endpoint | TS | Go + api-stub TS | Toàn bộ Go |
|---|---|---|---|---|
| storm 5k | join | 6,2 / 12,5 / 19,9 | 4,4 / 9,2 / 15,7 | 5,1 / 26,3 / 193,1 |
| storm 50k | join | 2,1 / 7,0 / 15,9 | 1,8 / 13,7 / 184,4 | 4,3 / 254,2 / 895,2 |
| open 5k | `/me` | 3,4 / 11,3 / 21,8 | 2,5 / 11,9 / 24,5 | 4,2 / 25,9 / 69,0 |
| open 20k | `/me` | 2,2 / 11,1 / 31,7 | 2,0 / 8,9 / 25,7 | 7,6 / 534 / 1.051 |
| open 20k | join | 3,0 / 14,8 / 46,7 | 2,3 / 19,4 / 203,1 | 6,2 / 81,1 / 595 |
| steady 5k | `/status` | 0,57 / 3,6 / 25,5 | 0,82 / 6,2 / 19,9 | 53 / 1.086 / 4.568 |
| redeem-spike | redeem | 770 / 5.354 / 7.529 | 579 / 2.372 / 3.331 | 856 / 3.616 / 7.824 |
| redeem-spike | join | 1.030 / 3.958 / 6.876 | 760 / 2.521 / 6.023 | 947 / 10.793 / 26.854 |

Đuôi độ trễ xấu đi rõ, nhưng CPU của chính các process queue lại **thấp** (8.4). Ví dụ ở `steady`, queue-http dùng p95 5 % CPU, trong khi `/status` có p50 53 ms (lượt trước 0,8 ms) và nginx là container phải làm việc. Request chủ yếu được trả từ cache nginx, không tới queue. Độ trễ tăng vì k6, nginx và đường mạng OrbStack không có đủ CPU, không phải vì queue chậm. `redeem-spike` có 1.488 request timeout ở phía k6 (status 0), cộng 15 × 503, ra 1.503 lần "5xx" theo k6.

### 8.3 Kiểm tra tính đúng

| Kiểm tra | Kết quả toàn bộ Go |
|---|---|
| storm 5k: mọi join PRE có trong PG | PASS 5.001 / 5.001, batch PG trễ tối đa 997 ms |
| storm 50k: mọi join PRE có trong PG | **FAIL: k6 47.032 join PRE (Redis `preCount` cũng 47.032), PG 47.003. Thiếu 29 dòng** (đếm lại PG sau lượt: vẫn 47.003) |
| open 5k / 20k: mọi người nhóm trước có seq, không trùng | PASS 4.352 / 20.164, `pgStillPre` 0 |
| open 5k / 20k: seq nhóm trước < seq người sau | PASS (`preOutsideBatch` 0, `postInsideBatch` 0) |
| open: ACTIVE ≤ 5 s sau `open` | PASS 2.598 / 2.155 ms (lượt trước 908 / 1.782 ms) |
| redeem-spike: `brakeFactor` giữ 1 | PASS |
| redeem-spike: admission/s ±5 % (PG) | FAIL ở pha 70 đầu (64,95/s); pha 300 và pha 70 cuối đạt (0 %) |
| failover: không ai mất chỗ, không trùng | không đo lần này (lượt 2026-11-18 ở 6.1 đạt) |

**29 dòng thiếu ở storm 50k (G6): đã tìm ra nguyên nhân và sửa trong GO-API-11, chờ đo lại.** Phân tích ban đầu bên dưới giữ nguyên để tham khảo; nguyên nhân ở mục 4 (G6).

- Khoảng 14:39:56–57, cả hai queue-http cùng lúc gặp `TicketWriter flush failed: timeout: context deadline exceeded` (deadline PG 3 s), `flags: batch write failed; dropped` và 82 dòng `redis unavailable … i/o timeout`. Ngay sau đó, ở giây 07:39:58 UTC, 105 join trả 503.
- `TicketWriter` đọc trong code thì không làm mất dòng: lô lỗi được `restore` lại và lần flush sau ghi lại; câu upsert không lọc dòng PRE mới. Vì vậy chưa giải thích được 29 dòng thiếu.
- Một giả thuyết: một số join đã commit trong Redis nhưng phản hồi Lua bị timeout, nên trả 503 và không vào hàng ghi. Giả thuyết này **không** khớp với `preCount` bằng đúng số join 200 của k6.
- Entry Redis của session đã bị xoá ở lượt sau, nên không đối chiếu được từng khách.
- Lượt Go + api-stub (2026-11-17) đạt 49.838 / 49.838.

### 8.4 Tài nguyên (`ps`: CPU % p50 / p95 / max · RSS max MiB)

| Kịch bản | queue-http :3000 | queue-http :3001 | controller | api |
|---|---|---|---|---|
| storm 5k | 2,2 / 2,8 / 3,1 · 27 | 1,9 / 2,6 / 2,8 · 25 | 0 / 0,4 / 0,4 · 19 | ~0 · 15 |
| storm 50k | 12,3 / 14,8 / 15,1 · 43 | 12,3 / 14,6 / 15,6 · 40 | 0 / 0,2 / 0,3 · 18 | ~0 · 17 |
| open 5k | 4,0 / 7,8 / 8,0 · 34 | 3,8 / 7,6 / 7,8 · 33 | 0,1 / 1,4 / 10,2 · 22 | ~0 · 22 |
| open 20k | 8,6 / 16,0 / 19,7 · 55 | 8,6 / 15,3 / 32,7 · 40 | 0 / 1,2 / 2,5 · 20 | ~0 · 9 |
| steady 5k | 0,2 / 5,2 / 5,8 · 33 | 0 / 5,0 / 5,1 · 32 | 0,2 / 0,9 / 1,3 · 19 | ~0 · 11 |
| redeem-spike | 14,2 / 27,8 / 29,0 · 124 | 13,5 / 33,9 / 40,8 · 116 | 0,2 / 2,6 / 3,8 · 39 | ~0 · 10 |

- RSS và CPU của queue nằm trong cùng khoảng với lượt Go + api-stub ở mục 2. Ví dụ RSS max 24 / 39 / 149 MiB ở storm 5k / 50k / spike; lần này 27 / 43 / 124 MiB.
- Ở các kịch bản này, api chỉ phục vụ `POST /dev/token` lúc sinh token trước mỗi lượt, nên CPU gần 0 và RSS 9–22 MiB.
- Tải thật của api (van 2, đơn hàng) chỉ có ở `hold-abuse`, và lượt đó bị huỷ. Số đo api dưới tải vẫn là mục 7 (gate B1 PASS).

### 8.5 Verdict

- **Không kết luận được về hiệu năng từ lượt này.** Máy quá tải: loadavg 15–83 trong lượt, nginx trả 502 do proxy host-gateway của OrbStack (cùng kiểu đã thấy ở 6.1 và 6.2), cuối cùng docker treo. Ba kịch bản (`hold-abuse`, `brake`, `redis-failover`) không có kết quả. Các FAIL ở `steady` và `redeem-spike` đi kèm queue dùng ít CPU và k6 timeout, nên khớp với máy thiếu CPU hơn là queue chậm. Nhưng chừng đó chưa đủ để loại trừ nguyên nhân phía server.
- **Tính đúng:** mọi kiểm tra tính đúng dựa trên PG của `open` 5k / 20k đều đạt. **Riêng storm 50k thiếu 29 dòng ticket trong PG cho join đã trả 200 PRE.** Đây là phát hiện thật (G6). Nguyên nhân đã rõ và đã sửa trong GO-API-11 (mục 4); phải đo lại storm 50k và `redis-failover` trước khi coi bản Go là thay thế hoàn toàn.
- **Tài nguyên:** queue Go giữ mức RSS và CPU như lượt Go + api-stub. Không thấy dấu hiệu hồi quy do gộp identity/orders vào api Go.
- **Đề xuất:** chạy lại đủ 7 kịch bản trên máy rảnh (đóng Chrome, khởi động lại OrbStack) hoặc trên Linux. Riêng `prequeue-storm` 50k chạy kèm đối chiếu khách Redis ↔ PG ngay sau lượt.

Kết quả thô: `tools/loadtest/wr/results/*-20261119-*-go-all*` (gitignored): `prequeue-storm-…143157-go-all-5k`, `…143921-go-all-50k`, `open-…144657-go-all-5k`, `…145259-go-all-20k`, `steady-…145659-go-all-5k`, `redeem-spike-…150318-go-all`, `hold-abuse-…150924-go-all` (dở dang, không có analysis). Log service: `results/logs/` (bị lượt sau ghi đè).

## 9. Việc còn mở

| # | Mức | Việc | Ghi chú |
|---|---|---|---|
| I5 (F1) | Important, đã theo dõi, chưa làm | **Lệnh `hold_budget.lua` bị bỏ chờ vẫn tiêu một lượt hold.** Guard bỏ chờ sau 250 ms (`withTimeout`), nhưng lệnh Lua chạy trên `context.WithoutCancel` vẫn commit: `holdsUsed++`, `lastHoldAt` / `lastHoldJti` đổi và mất một token bucket2. Người mua nhận 503, bấm "Thử lại", sau ~6 lần bị `HOLD_BUDGET_EXCEEDED` mà chưa có đơn nào (mục 7: 460 người thật). | Đề xuất (chưa cài): goroutine bị bỏ chờ vẫn nhận phản hồi; khi phản hồi là `OK` mà request đã trả 503, chạy một script bù: `HINCRBY holdsUsed -1` **chỉ khi** `lastHoldJti == jti` và `lastHoldAt == now` của lần đó (script hold phải trả về `now` của nó), rồi trả lại token bucket2 theo cùng điều kiện. Test bằng `CLIENT PAUSE`. Code: `backend/internal/guard/valve.go`, `breaker.go` |
| G6 re-bench | Bắt buộc trước khi merge sang dùng thật | Đo lại `prequeue-storm` 50k (đối chiếu khách Redis ↔ PG ngay sau lượt) và `redis-failover` sau GO-API-11 | Máy rảnh hoặc Linux; xem 8.5 |
