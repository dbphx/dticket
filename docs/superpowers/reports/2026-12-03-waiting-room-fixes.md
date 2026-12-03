# Phòng chờ: sửa các lỗi từ đợt stress 2026-12-03 (GO-API-124)

Branch `feat/scalable-deploy`. Đầu vào: `2026-12-03-waiting-room-stress.md` (R1–R8). Mỗi bản sửa viết test trước, chạy thấy đỏ, rồi mới sửa. Số đo trước/sau: mục "Kết quả sau khi sửa" của báo cáo stress.

## Commit

| Commit | Nội dung |
|---|---|
| d6e9a53 | F1 phanh theo tỉ lệ lỗi, giảm dần, theo từng hàng (kèm báo cáo stress) |
| 34f02f2 | F4 một admission tối đa một đơn sống (unique index + 409 ADMISSION_USED) |
| c85eb4b | F2 stepper gọi đúng lượng van 1 cho vào; Retry-After theo hàng chờ thật |
| e221efd | F5 hết 409 WR_OFF giả ở giây đầu của hàng mới |
| feaf8f6 | F3 tick controller có deadline cho PG, dưới lease 3 s |
| da7fe42 | F6 giới hạn theo IP ở biên (join, redeem) và theo tài khoản (me, redeem, release) |
| e58e5c7 | F7/F8 khách bị gắn cờ phải qua Turnstile khi redeem; SUPERHUMAN_REDEEM theo thiết bị |
| 35e1aea | Sửa sau F4: mã ADMISSION_USED trong `grpcx.Reasons`; nhánh hoàn tiền muộn giữ một chỗ gọi outbox |
| c6ca81b | Công cụ wr-stress: người thật gửi token Turnstile khi redeem, bot gửi token hỏng |
| (commit cuối) | `invariants-check.mjs` bỏ qua trùng lặp đã được migration giữ lại; hai báo cáo |

## F1 (Critical): phanh không còn đóng băng mọi hàng

**Vấn đề.** Năm lỗi 5xx trong 60 s (kể cả khi client tự huỷ) đưa `brakeFactor` về 0 cho mọi hàng.

**Sửa.**
- `apihealth`: không ghi nhận request mà client đã huỷ (`context.Canceled`; deadline do server đặt thì vẫn tính).
- Phân loại 5xx (`apihealth.Fault`):
  - không phải lỗi: 503 `INVENTORY_BUSY` (back pressure có chủ đích của khoá bán);
  - là lỗi: 500, 502, 504, panic và 503 `SERVICE_UNAVAILABLE` (DB quá tải hoặc failover, đúng thứ phanh cần bảo vệ).
- Ngưỡng là tỉ lệ: cần ≥ 20 request trong cửa sổ, không còn ngưỡng tuyệt đối 5 lỗi.
- `core.NextBrake`:
  - lỗi ≥ 20 % (hoặc hold p95 > 500 ms, hoặc PG CPU > 75 %) → × 0.7 mỗi lần đánh giá, sàn 0.2;
  - chỉ về 0 khi api chết (không còn nhịp tim) hoặc lỗi ≥ 50 % liên tục 20 s;
  - hồi lại +0.1 mỗi 30 s;
  - từ 0, cần 60 s lỗi < 5 % rồi mới lên 0.2.
- Theo hàng: đơn của một admission được tính vào `wr:{qid}:apiHealth` của hàng đó. Controller mỗi hàng đọc hash của hàng mình. Riêng "api chết" đọc nhịp tim ở `wr:main:apiHealth` và áp cho mọi hàng.

**Test.** `brake_test.go` (6 ca mới), `recorder_test.go` (client huỷ, deadline của server, phân loại, gán hàng), `apihealth_int_test.go` (mẫu tối thiểu, theo hàng, api chết theo hàng, publisher theo hàng), `brake_queue_int_test.go` (lỗi của sự kiện B không phanh A; lỗi của chính A thì có).

**Bằng chứng.** Chạy S3: hàng nóng tự giảm dần, các hàng khác không bao giờ về 0, 0 × WR_PAUSED.

## F2 (High): không còn bão 429 khi redeem

**Vấn đề.** Stepper tính tỉ lệ từ `redeems`, mà `redeems` bị van 1 chặn trần. Tỉ lệ vì thế tụt, stepper gọi tới 5 lần lượng van 1 cho vào. Backlog gần như luôn bằng 0, nên mọi gợi ý chờ đều là 500 ms.

**Sửa.**
- Lua `redeem.lua` đếm `arrivals`: lần thử đầu tiên của một số đã được gọi.
- Tỉ lệ tới cửa = `arrivals / called`, không còn dùng `redeems`.
- ZSET `wr:{qid}:door`:
  - người bị van 1 từ chối được thêm vào, điểm = lúc bị từ chối gần nhất;
  - được cho vào hoặc hết cửa sổ redeem thì bị xoá;
  - chỉ đếm người còn thử lại trong 10 s.
- Stepper dừng gọi khi số người đứng ở cửa vượt 5 s lượng cho vào (`DoorSeconds`).
- Gợi ý `Retry-After` = số người ở cửa / tốc độ thật.
- Bỏ `BacklogEstimator`.

**Test.**
- `plan_sim_test.go`: mô phỏng stepper + van 1. Trước khi sửa: 53 : 1, p95 62 s. Sau: 0,98 : 1, p95 ≤ 10,5 s.
- `redeem_int_test.go`: cửa, `Counters.Door`, `arrivals`.
- `api_int_test.go`: 300 người ở cửa, tốc độ 100/s → gợi ý ~3 s.
- `tick_int_test.go`: backlog lấy từ cửa.

**Bằng chứng.** Khi van 1 là giới hạn (E2): 1,4 : 1, p95 28,7 s (trước: 20 : 1, p95 60 s).

## F3 (Medium): tick có deadline cho PG

**Sửa.** Mỗi lệnh PG trong một tick tối đa 1 s, và mọi lệnh PG của tick phải xong trong 2 s kể từ đầu tick (`tickRepo`). Quá hạn thì coi như PG lỗi, đi theo đường xử lý sự cố đã có. Tick nào đã chạy quá 1/3 lease thì gia hạn lease trước khi ghi N; nếu mất lease thì dừng tick.

**Test.** `tick_deadline_int_test.go`: PG treo → tick xong < 1,5 s, vẫn là leader, lease còn mới.

**Pool.** `svc_waitingroom` có 20 kết nối server ở PgBouncer, dùng chung cho queue-http (pool 25 mỗi replica) và controller (pool 10). Tôi không tách role PgBouncer riêng cho controller (cần role và grant mới). Deadline ở trên bảo đảm controller bị đói kết nối thì chỉ chạy chậm lại, không mất leader. Ghi lại để theo dõi.

## F4 (Medium, bất biến W5): một admission, tối đa một đơn sống

**Sửa.**
- Migration `commerce/00006`, chỉ thêm, không xoá dữ liệu:
  - cột `admission_dup boolean DEFAULT false`;
  - đánh dấu đơn trùng cũ: với mỗi jti, giữ đơn sớm nhất, đánh dấu các đơn sau;
  - unique index `orders_one_live_per_admission (admission_jti)` trên mọi trạng thái trừ `EXPIRED` và `CANCELLED`, và trừ đơn đã đánh dấu.
- Trên DB dev, migration đánh dấu đúng 1 đơn: trùng lặp jti `01a23b85-…` từ đợt stress. Không đơn nào bị sửa hay xoá.
- Tạo đơn trùng → 409 `ADMISSION_USED`. Web coi như admission đã dùng hết: báo người mua xem đơn ở "Vé của tôi" hoặc vào lại hàng chờ.
- Trả tiền muộn cho đơn `EXPIRED` mà admission đã có đơn sống khác → không hồi sinh đơn, hoàn tiền như `LATE_PAYMENT_NO_INVENTORY` với `details.reason = ADMISSION_USED`. Nếu không làm vậy, unique index sẽ làm giao dịch thanh toán lỗi mãi.

**Test.** `admission_once_int_test.go` (hai đơn đồng thời bằng một admission → đúng một 201 và một 409; đã PAID → 409; huỷ đơn thì admission dùng lại được), `apply_int_test.go` (trả tiền muộn khi admission đã dùng), `checkout-codes.test.ts`. Tạm bỏ migration thì cả hai test của commerce đều đỏ (201/201).

**Bằng chứng.** S5: lần dùng lại sau 17 ms → 409; invariants W5 OK.

## F5 (Low): hết 409 WR_OFF giả

**Sửa.** Mã hàng không có trong snapshot nhưng `cfg` trên Redis đang sống → lấy snapshot mới (các request cùng lúc dùng chung một lần đọc PG) rồi mới trả lời. Mã hàng ngẫu nhiên chỉ tốn một lần đọc Redis, không đọc PG.

**Test.** `TestNewQueueFirstSecondNoFalseOff`; `TestUnknownQueueFlood` vẫn xanh.

**Bằng chứng.** 0 × WR_OFF trên 21 122 lượt join vào hàng mới.

## F6: giới hạn tốc độ chống bot

**Biên (nginx), theo IP thật (`real_ip`).**
- `POST /wr/v1/join`: 5 r/s, burst 20.
- `POST /wr/v1/redeem`: 10 r/s, burst 40.
- Vượt → 429 `RATE_LIMITED` dạng JSON, kèm `Retry-After: 1`.
- Image compose sinh cấu hình này từ env `WR_EDGE_*` (mặc định đặt bằng `ENV` trong Dockerfile, dùng bước envsubst của image nginx). Trên k8s, thư mục sinh ra là một `emptyDir`, vì root filesystem chỉ đọc.
- `infra/local/nginx.conf` ghi thẳng các giá trị mặc định. Stack bench (k6 từ một IP) không giới hạn.

**Theo tài khoản (queue-http).**
- `/me`: 10 lần / 20 s. Trang chờ hiếm khi gọi /me, trung bình ≥ 2 s một lần, vẫn chừa chỗ cho tải lại trang.
- `/redeem`: 60 lần / phút.
- `/release`: 10 lần / phút.
- Vượt → 429 `RATE_LIMITED` kèm `Retry-After` và `details.retryAfterMs`; trang chờ đã chờ theo đó.
- Đổi qua env `WR_RL_ME`, `WR_RL_REDEEM`, `WR_RL_RELEASE` (dạng `N/khoảng`, ví dụ `10/20s`).

**Test.** `routes.test.mjs` (ca mới cho các config, đọc template với giá trị mặc định của Dockerfile), `manifests.test.mjs` (emptyDir), `account_limit_int_test.go`, `config_test.go`. Kiểm tra `nginx -t` với template đã sinh.

## F7: cờ bot giờ có tác dụng

**Chính sách (do controller quyết).** Khách bị gắn cờ không bị chặn, nhưng phải qua Turnstile khi redeem.
- queue-http lưu điểm cờ của từng khách trong phiên, mỗi luật cộng một lần, ở `wr:{qid}:fl:{sessionId}:score`.
- Điểm ≥ `WR_FLAG_CHALLENGE_SCORE` (mặc định 50) → redeem đòi token Turnstile. Không qua → 403 `BOT_CHECK_FAILED {reason: FLAGGED}`, không có admission, không tốn lượt.
- Mốc 50 nghĩa là: `DEVICE_FANOUT` một mình là đủ; `IP_FANOUT` (30) phải kèm thêm một tín hiệu khác. `IP_FANOUT` một mình thì không, vì CGNAT làm nhiều người thật chung một IP.
- Ở dev, verifier mock chỉ nhận `"pass"`; mọi token khác là "giải sai", nên test chứng minh được bot không giải được thì không bao giờ được vào.
- Đặt đơn giữ nguyên chế độ `CHECKOUT_TURNSTILE` hiện có. Mốc chặn 80 của risk checkout không đổi; nó là cơ chế riêng.

**SUPERHUMAN_REDEEM** (R7). Chỉ đếm tài khoản cùng thiết bị, và cần ≥ 3 tài khoản (trước: 2 tài khoản cùng IP hoặc thiết bị). Lý do: trang chờ tự redeem ngay khi thấy được gọi, nên redeem trong cùng tick là bình thường; và sau CGNAT nhiều người thật chung IP. Bằng chứng trong báo cáo stress: cả 251 người bị gắn cờ nhầm đều chung một IP.

**Test.** `flags_test.go`, `flags_int_test.go` (3 tài khoản cùng thiết bị → bị gắn cờ; 4 tài khoản chỉ chung IP → không), `flag_challenge_int_test.go`, `config_test.go`.

## F8: bot không chiếm chỗ checkout

- Bot không qua thách thức thì không có admission, nên không giữ chỗ.
- Admission bỏ không chỉ giữ chỗ tới khi hết hạn (`admissionTtlS`). Hết hạn là không còn được đếm, stepper gọi tiếp ngay. Test: `expired idle admissions do not stop the stepper` (hành vi này đã đúng từ trước; test được thêm để giữ nó).
- Bằng chứng S4: bot 0 admission, người thật 2 980 đơn.

## Kiểm chứng

| Hạng mục | Kết quả |
|---|---|
| `cd backend && go test ./...` | Xanh. Hai test tĩnh bắt được lỗi của tôi và đã sửa ở 35e1aea: thiếu dòng `grpcx.Reasons` cho ADMISSION_USED; outbox gọi trùng chỗ trong `payments.late` |
| Test tích hợp (`-tags int`): wr/…, orders, payments, guard, contracts, migrations | Đều xanh. Lần chạy đầu (chạy song song với lúc dựng lại compose) đỏ ở các test hay chập chờn: Kafka của `wr/adapters` (6 test), `TestLeader`, `TestReconcileTickets`, `orders` W14; chạy lại riêng thì đều qua |
| vitest | waiting-page 111/111, web 257/257 |
| `pnpm test:gateway` | 46/46 |
| `pnpm k8s:validate` | 44/44 |
| `pnpm e2e:checkout` | 7/7 ở lần chạy thứ 3. Lần 1 đỏ ca GA, lần 2 đỏ ca seated (hai người cùng ghế); không lặp lại |
| e2e trang chờ (`--project waiting`) | 4 đạt, 1 đỏ, 1 không chạy. Ca đỏ là W16b: nó dừng tiến trình controller của `pnpm dev` (không có trên compose) rồi mới FLUSHALL. Nó đỏ trước bước FLUSHALL, nên Redis không bị xoá (đã kiểm tra: 287 613 key). Ca này đã nằm trong danh sách chập chờn của `docs/system/testing.md` |
| `pnpm e2e:chaos` | **Không chạy.** CH-01 và CH-14 FLUSHALL Redis dùng chung (cấm). CH-02/03/04/13 dừng hoặc bóp Redis, Postgres mà stack k8s của user và agent VNPay đang dùng. Hành vi phanh của CH-09/09b được phủ bằng test tích hợp (`TestTick` api chết, `TestBrakeIsPerQueue`) |

Lưu ý: `endLiveSessions()` của e2e trang chờ force-end mọi phiên chưa ENDED trên DB dùng chung. Đã kiểm tra: phiên bị end chỉ có phiên `[TEST-WR]` của tôi và phiên do chính e2e tạo; không có phiên nào của user.

## Thời gian stack ở cấu hình khác `.env`

- 23:09–23:22: chỉ MOCK (`PAYMENT_METHODS=MOCK`, `VITE_PAYMENT_METHODS=MOCK`, base URL localhost), cho e2e checkout. Khôi phục bằng `pnpm full:up` thường.
- 23:25–23:52: cấu hình thanh toán vẫn theo `.env`; chỉ web và queue nhận giới hạn nâng cao (`WR_EDGE_*`, `WR_RL_*`) cho tải từ một IP. Khôi phục bằng `pnpm full:up` lúc ~23:52; đã kiểm tra lại giới hạn mặc định trên stack thật.

## Điều cần lưu ý

- **Thiếu UI Turnstile:** trang chờ luôn gửi token mock `pass`, chưa có widget Turnstile thật. Ở production, khách bị gắn cờ sẽ nhận 403 `BOT_CHECK_FAILED {reason: FLAGGED}` mà không có cách giải. Trang chờ cần hiện widget khi gặp lỗi này trước khi dùng Turnstile thật.
- **Hàng về 0 thì hồi chậm:** hàng nóng về 0 (≥ 50 % lỗi trong 20 s) mất khoảng 2 phút mới lên lại 0.2: chờ cửa sổ 60 s trôi hết, rồi thêm 60 s sạch. PG dùng chung, nên quá tải PG được tính cho đúng hàng đang đặt đơn; các hàng khác vẫn có thể chậm theo qua hold p95.
- **Giới hạn theo IP:** 5 r/s, burst 20 cho join là rộng, nhưng một văn phòng hoặc nhà mạng CGNAT có rất nhiều người cùng lúc vẫn có thể chạm. Chỉnh qua `WR_EDGE_*`.
- **Kịch bản checkout đầy:** E1 (checkout luôn 300/300, brake 0.2 vì PG laptop chậm) cho p95 vào 84 s, tệ hơn trước. Lúc đó giới hạn là chỗ trống checkout, không phải stepper, nên con số không so được trực tiếp.
- **Chưa đổi gì trên stack k8s dev-hpa:** chỉ manifest được sửa (thêm `emptyDir` cho nginx).

---

## Vòng review 1 (2026-12-04)

Review độc lập kết luận "Needs fixes". Mỗi mục dưới đây: test viết trước và chạy đỏ, rồi mới sửa. Commit trailer `Claude Fable 5.2` theo yêu cầu của controller.

### Các mục đã sửa

| Mục | Vấn đề | Sửa | Test | Commit |
|---|---|---|---|---|
| 1 (Critical) | Không đặt `WR_FLAG_CHALLENGE_SCORE` thì thách thức vẫn bật (50), trong khi trang chờ chỉ gửi token mock → ở production khách bị gắn cờ bị từ chối mãi | Mặc định **tắt**. Dev (`APP_ENV` development/test + `TURNSTILE_MODE=mock`, token của trang qua được) mặc định 50. Bật với Turnstile thật mà thiếu `WR_FLAG_CHALLENGE_PAGE_READY=true` thì **queue không khởi động** (chọn từ chối khởi động thay vì tự tắt kèm WARN: cấu hình sai thì lộ ngay lúc deploy). Thêm một mục vào danh sách go-live trong `operations.md` | `TestFlagChallengeDefaults`, `TestFlagChallengeOffByDefault` | 33a148e |
| 2 | Migration 00006 dựng unique index trong transaction | 00006 chỉ thêm cột và đánh dấu trùng (một transaction). 00007 (`NO TRANSACTION`): đánh dấu lại, xoá index INVALID còn sót, `CREATE UNIQUE INDEX CONCURRENTLY IF NOT EXISTS` (cùng tên, nên trên DB dev là no-op) | `TestOrdersOneLivePerAdmissionIndex`: DB mới, trạng thái DB dev, index INVALID. `migrate` trên DB dev thật: commerce lên version 7, index valid | c95def2 |
| 3 | `late()` kiểm tra "admission đã dùng" không khoá; đơn mới commit chen giữa → 23505 → giao dịch thanh toán lỗi mãi | Phần hồi sinh đơn chạy dưới `SAVEPOINT late_revive`; gặp 23505 của index này thì quay về savepoint và đi đường hoàn tiền (`reason: ADMISSION_USED`) | `TestApplyLateRacesANewOrderOfTheAdmission`: còn đúng một đơn sống, tiền muộn được hoàn, không lỗi | 19b4afa |
| 4 | Ngân sách PG của tick bị tính là sự cố PG → PG chậm mà vẫn chạy bị hard pause | Lệnh nhận dưới 1 s ngân sách mà hết giờ thì báo "budget spent", **không** tính vào sự cố. Lệnh có ≥ 1 s mà vẫn lỗi thì vẫn tính. Bỏ trần 1 s mỗi lệnh. Dòng serving log bị bỏ qua được xếp hàng, ghi bù theo thứ tự ở tick sau. Tick chậm gia hạn lease trước khi trả về | `TestSlowPGIsNotAnOutage`: PG trễ 1,5 s mỗi lệnh suốt 40 s → không hard pause, serving log không hở dòng nào | f2a9437 |
| 5 | Mọi request client huỷ đều bị bỏ qua, kể cả khi checkout đang treo | Huỷ sau ≥ 2 s (`HangAfter`) thì tính là lỗi; huỷ nhanh vẫn bỏ qua | `TestMiddlewareCountsLongHangsEvenWhenCanceled` | 44d6d0e |
| 6 | Giới hạn redeem 60/phút thấp hơn nhịp thử lại của chính trang chờ | `CHECKOUT_FULL` cũng đưa người mua vào "cửa" (stepper thấy người đang chờ); gợi ý chờ = số người ở cửa / tốc độ, trong khoảng 2–10 s. Giới hạn redeem theo tài khoản: **300/phút**, cao hơn nhịp nhanh nhất trang chờ đạt được (~172/phút). Server gửi `Retry-After` + JSON `RATE_LIMITED`, trang chờ chờ theo `retryAfterMs` | `redeem_int_test` (CHECKOUT_FULL ở cửa, key cửa có hạn), `api_int_test` (600 người → ~6 s; 5 000 → trần 10 s), `TestAccountLimitsDefaults` | 1b3b5cb |
| 7 | Một IP nhà mạng (CGNAT) là một xô giới hạn chung | Mỗi route hai giới hạn. **Theo thiết bị** (IP + `X-Device-Hash`; không có header thì theo IP): join 5 r/s burst 20, redeem 10 r/s burst 40. **Theo IP**, header không lách được: join 50 r/s burst 500, redeem 100 r/s burst 1000. Lý do cho con số theo IP: đợt mở bán ~1e5 người, ~1 000 người chung một IP nhà mạng, mỗi người join một lần cộng vài lần thử lại trong một phút. Tất cả chỉnh qua `WR_EDGE_*`. Trang chờ giờ gửi `X-Device-Hash` (cùng mã thiết bị với checkout) | `routes.test.mjs`, `queue-client.test.ts`, `nginx -t`. Trên stack thật: 40 join không header → 16 × 429; 40 join, mỗi cái một mã thiết bị → 0 × 429 | 56154dc |

### Mục nhỏ

- gofmt `orders/create.go`.
- `ADMISSION_USED` kèm `details.orderId`; checkout mở đơn đó như với `ACTIVE_ORDER_EXISTS` (adae4bb).
- Key `door` có hạn: `PEXPIRE` mỗi lần từ chối, gồm trong 1b3b5cb.
- Cache âm 1 s cho đường tra PG khi cfg Redis còn sống mà PG không còn liệt kê hàng (17c4def): trước 16 lần tra PG mỗi giây, sau ≤ 1.
- Health dev chỉ phanh một hàng (`POST /internal/dev/health?q=…`, mặc định hàng mặc định), mỗi role đọc hash của hàng mình; CH-09b gửi `q` của hàng nó dùng (7f9c8ea).

### Kiểm chứng

- `go test ./...` xanh.
- Test tích hợp chạy tuần tự (`-p 1`), không chạy song song với gì khác: wr/… (10 gói), orders, orders/saleproj, payments, guard, contracts/wrredis, migrations — **tất cả ok**.
- vitest: waiting-page 112/112; web 258/258 (một lần chạy cả bộ đỏ một test rồi không lặp lại ở hai lần sau).
- `pnpm test:gateway` 46/46; `pnpm k8s:validate` 44/44.
- Dựng lại bằng `pnpm full:up` thường lúc 00:44; stack giữ `.env` (VNPay bật, không chuyển sang chỉ-MOCK). Thách thức cờ bật trên compose nhờ mặc định dev (`APP_ENV=development`, `TURNSTILE_MODE=mock`).

Kịch bản wr-stress chạy qua facade `:4020` (cùng nginx, không có giới hạn biên theo IP) vì bộ tạo tải chỉ có một IP. Giới hạn theo tài khoản giữ mặc định.

| Kịch bản | Trước khi sửa | Vòng 0 | Vòng review 1 |
|---|---|---|---|
| Bão redeem (van 1 là giới hạn, 1 000 người, 120 s) | 20 : 1, p95 60 s | 1,4 : 1, p50 3,0 s, p95 28,7 s | **1,05 : 1** (4 179 / 3 992), p50 **2,2 s**, p95 **16,1 s**; 0 × RATE_LIMITED với người thật |
| 300 bot + 200 người thật (maxActive 100) | người thật 86 đơn, bot giữ 94/100 chỗ | 2 980 đơn, bot 0 admission | **4 480 đơn** (mốc không bot: 4 267), bot **0 admission** (54 095 × 403 BOT_CHECK_FAILED), `/me` của bot 36 244 × 429; vào → admission p50 3,6 s, p95 5,2 s; SUPERHUMAN_REDEEM 0 |

Bất biến I1–I6, W1–W5: **OK**. Một trùng lặp cũ (jti `01a23b85-…`) được in riêng, không tính lỗi.

`commerce.orders`: 65 342 → 73 776 (+8 434 = 3 954 + 4 480 đơn của hai sự kiện test mới).

Sự kiện test mới, phiên đều đã end:

| eventId | sessionId | dùng cho |
|---|---|---|
| 01a23d02-cddc-785b-bbc4-4548b20fab7b | 0bfd0b20-32fd-4403-af79-391a7c7ced66 | bão redeem |
| 01a23d05-59b4-75b8-b004-a4e13abaaa94 | 0242b16c-7f7f-4bcb-81f2-2088f0d36dd8 | bot + người thật |

### Không làm / cần controller xử lý

- `e2e:chaos`: không chạy, theo yêu cầu (controller sẽ xếp lịch). CH-09b đã được cập nhật cho health theo hàng.
- `docker-compose.yml`: không cần thêm dòng nào cho thách thức cờ (mặc định dev đã bật). Muốn ghi rõ thì thêm vào `x-queue-env` / `&queue-env`: `WR_FLAG_CHALLENGE_SCORE: ${WR_FLAG_CHALLENGE_SCORE:-50}`. Dòng `WR_RL_REDEEM` (do tôi thêm từ trước) đã đổi mặc định thành `300/1m`; chỉ dòng đó được stage.
- **Sự cố khi làm:** một script của tôi mở `apps/web/Dockerfile` để ghi trước khi kiểm tra nội dung, nên file bị ghi rỗng. Tôi đã dựng lại ngay từ HEAD cộng thay đổi chưa commit của controller (`ARG VITE_PAYMENT_METHODS` / `RUN VITE_PAYMENT_METHODS=… pnpm pages:build`, đúng như `git diff` trước đó). Controller nên kiểm lại file nếu đã sửa thêm gì sau lần đó.
