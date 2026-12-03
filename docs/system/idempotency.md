# Idempotency khi chạy N replica

Rà soát của GO-API-116 (03/12/2026, nhánh `feat/scalable-deploy`): mọi điểm ghi dữ liệu của mọi dịch vụ, khi chạy song song trên nhiều replica hoặc chạy lại (client gửi lại, job / consumer nhận lại, pod chết giữa chừng). Yêu cầu của người dùng: scale bao nhiêu cũng không bán vượt, không thu tiền / hoàn tiền / phát vé hai lần, không sai dữ liệu.

Đường dẫn file tính từ `backend/`. Cột "Bảo vệ" chỉ ghi thứ có trong code hoặc trong ràng buộc DB; dòng "an toàn" nào cũng có chỗ chỉ ra được. Ba mức kết luận:

- **an toàn**: chạy lại / song song không đổi kết quả, có bằng chứng ở cột bảo vệ;
- **chấp nhận**: có thể lệch, nhưng lệch không đụng tới tiền, vé, tồn kho, và lý do ghi ngay trong dòng;
- **đã sửa**: hở thật, có test tái hiện (đỏ trước khi sửa), đã sửa trong GO-API-116;
- **hở — cần quyết định**: hở thật nhưng cách sửa có đánh đổi, cần người quyết ([cuối file](#cần-quyết-định); hiện không còn mục nào).

Hạ tầng chung mà nhiều dòng dựa vào (đọc trước):

| Cơ chế | Ở đâu | Đảm bảo |
|---|---|---|
| Job queue Postgres | `internal/jobs/jobs.go:49 EnqueueIn` (`Enqueue` … `ON CONFLICT (dedupe_key) DO NOTHING`), `:193 Runner.claim` (claim `FOR UPDATE SKIP LOCKED`, lease `locked_until`), `:234 Runner.process` (ghi kết quả có rào `attempts=$2 AND done_at IS NULL`) | một job một chủ tại một thời điểm; handler bị cắt khi hết lease (`context.WithTimeout(ctx, q.lease)`), chủ cũ không ghi đè chủ mới. Giao **ít nhất một lần**: handler nào cũng phải idempotent |
| Tác vụ định kỳ `runner.Every` | `internal/jobs/jobs.go:96 Runner.Every` + `:277 Runner.runEvery` (dòng `periodic_lease`, `ON CONFLICT … WHERE until < now()`) | không chạy chồng giữa các replica; vẫn có thể chạy N lần mỗi chu kỳ, nên hàm phải idempotent |
| Idempotency-Key | `internal/idempotency/idempotency.go:157 Store.Begin` (`INSERT … ON CONFLICT (scope,key) DO NOTHING`, lease 30 s theo `now()` của DB), `:225` (`owned`: chỉ chủ lease mới complete / release) | cùng key gửi song song tới hai replica: một bên chạy, bên kia `409 IDEMPOTENCY_IN_PROGRESS` hoặc nhận lại kết quả; kết quả 2xx commit cùng tx nghiệp vụ |
| Outbox + relay | `internal/platform/outboxrelay/relay.go:60` (`LeaseName`, lease `outbox.relay` mỗi schema), `:217 Relay.leaseLoop` | một leader mỗi schema; chết giữa produce và đánh dấu thì gửi lại cả lô: **trùng, không mất** |
| Consumer Kafka | `internal/platform/kafkax/consumer.go:169 Consumer.Run` (cooperative-sticky, `DisableAutoCommit`, `BlockRebalanceOnPoll`), `:300 Consumer.commit` commit sau tx | nhận lại khi rebalance / chết; mỗi handler chống trùng bằng inbox (`internal/platform/kafkax/inbox.go:26 Inbox`, PK `(consumer, event_id)` trong cùng tx) hoặc version / `as_of` guard |
| Gateway không gửi lại POST | `infra/compose/nginx.conf:15-30` (`proxy_next_upstream error timeout`, không `non_idempotent`) | POST đã tới một replica không bị nginx gửi lại sang replica khác; GET / DELETE có thể bị gửi lại |
| Đồng hồ | job, lease, idempotency, refund dùng `now()` của Postgres; Lua của phòng chờ và rate limit dùng `TIME` của Redis | không phụ thuộc đồng hồ replica. Chỗ còn dùng đồng hồ replica (OTP hết hạn, grace 10 s của refresh token, cửa sổ OTP trong Redis) chỉ lệch vài ms dưới NTP: **chấp nhận** |

## identity

| # | Điểm | Chạy lại / song song: bảo vệ | Kết luận |
|---|---|---|---|
| I1 | `POST /v1/auth/otp/request` (`internal/identity/handler.go:87 Module.Mount`, `otp.go:143 Module.RequestOtp`) | mỗi lần tạo một challenge mới (UUIDv7) và gửi một mã: không idempotent theo thiết kế; cửa sổ trượt trong Redis bằng một Lua nguyên tử (`ratelimit.go:42`, 1 lần / 60 s mỗi đích) nên hai request song song cho cùng đích chỉ một qua; đếm challenge bỏ dở (`countAbandoned`, `otp.go:218 Module.countAbandoned`) vì thế cũng chỉ chạy một lần mỗi phút | an toàn |
| I2 | `POST /v1/auth/otp/verify` (`otp.go:264 Module.VerifyOtp`) | challenge `FOR UPDATE` (`otp.go:306 Module.VerifyOtp`); `consumed_at` kiểm dưới khoá; khách upsert `ON CONFLICT (phone|email)` (`otp.go:426 upsertCustomer`); hai verify song song: bên sau thấy `consumed_at` → `OTP_EXPIRED`, không tạo hai session | an toàn |
| I3 | `POST /v1/auth/password/login` (`password.go:309 Module.PasswordLogin`) | limiter Lua trừ lượt trước khi băm (`ratelimit.go:182 limiter.passwordAttempt`); tx kiểm lại `status='active' AND password_hash=$2 … FOR SHARE` (`password.go:384 Module.passwordLoginAdmitted`); mỗi lần đăng nhập thành công là một session mới (đúng nghĩa) | an toàn |
| I4 | `POST /v1/auth/refresh` (`session.go:95 Module.Refresh`) | session `FOR UPDATE` theo hash token (`session.go:111 Module.Refresh`); hai refresh song song: bên sau thấy `rotated_at` trong grace 10 s → trả access token của session hiện tại, không cookie mới (`session.go:123 Module.Refresh`); quá grace → thu hồi cả họ (chống trộm token) | an toàn |
| I5 | `POST /v1/auth/logout` (`session.go:210 Module.Logout`) | `UPDATE … WHERE revoked_at IS NULL`; gọi lại không đổi gì | an toàn |
| I6 | `PATCH /v1/me` (`profile.go:98 Module.mountMe`, `update` `:442 Module.update`) | một `UPDATE` + `EmitState` trong một tx (`state.go:47 EmitState`: tăng `state_version` dưới khoá dòng rồi mới ghi outbox); `emailIfUnset` = `COALESCE(contact_email, …)` trong chính câu UPDATE (`profile.go:375 edit.setClauses`) | an toàn |
| I7 | `PUT /v1/me/account` (`profile.go:468 Module.CompleteAccount`) | `SELECT … FOR UPDATE` dòng khách (`profile.go:534 Module.CompleteAccount`), kiểm lại `ACCOUNT_ALREADY_SET`; tên trùng do UNIQUE citext `username` | an toàn |
| I8 | `PUT /v1/me/password` (`profile.go:579 Module.ChangePassword`) | `FOR UPDATE` (`profile.go:647 Module.ChangePassword`), kiểm lại mật khẩu / cửa sổ OTP dưới khoá; ghi lại cùng giá trị là vô hại | an toàn |
| I9 | `CustomerAdminService.BlockCustomer` (gRPC, `grpc.go:89 CustomerAdminServer.BlockCustomer` → `admin.go:61 Admin.Block`) | tx: `FOR UPDATE` dòng khách (`admin.go:67 Admin.Block`), idempotent (khoá lại = thêm một version). **Marker `id:blocked:{cid}` (không TTL) ghi sau commit:** một unblock commit + xoá marker xen vào giữa commit và `SET` thì marker còn lại trên khách đã mở khoá, khách bị chặn tới lần unblock sau | **đã sửa** (GO-API-116): `markBlocked` ghi marker rồi đọc lại `status`, không còn `locked` thì xoá (`admin.go:106 Admin.markBlocked`). Test `TestBlockMarkerDoesNotOutliveAConcurrentUnblock` (`admin_int_test.go`). Hệ quả chấp nhận: một khách đã `locked` có thể thiếu marker trong chốc lát (unblock xen vào rồi block lại); tập locked của mọi verifier áp chặn trong vòng 2 s |
| I10 | `CustomerAdminService.UnblockCustomer` (`admin.go:124 Admin.Unblock`) | `FOR UPDATE`; khách không `locked` thì không ghi gì nhưng vẫn xoá marker (gọi lại sửa được marker sót); chiều ngược (DEL của unblock tới sau SET của một block mới) để khách bị khoá mà không marker: tập locked của mọi verifier (làm mới 2 s, `blocklist/blocklist.go:105 Checker.Run`) vẫn chặn | an toàn |
| I11 | `POST /dev/token`, `POST /dev/customers/{id}/status`, `GET /dev/login` (`dev.go:25 Module.mountDev`; chỉ dev) | `INSERT … ON CONFLICT (id) DO NOTHING` (`dev.go:141 Module.devUpsertCustomer`); status đi qua `Admin.Block/Unblock/SetStatus` (`FOR UPDATE`) | an toàn |
| I12 | Relay `identity.outbox` (`cmd/identity/main.go:226 run`) và dọn outbox mỗi giờ (`cmd/identity/main.go:276 cleanupLoop`) | relay: lease `outbox.relay` của schema identity; dọn: `DELETE` dòng đã gửi quá 7 ngày, chạy ở mọi replica nhưng xoá lại cũng không sao | an toàn |
| I13 | Bộ nhớ: `blocklist.Checker` (cache 1 s + tập locked, `blocklist.go:65`), JWKS / khoá ký | mỗi replica một bản, đều đọc từ nguồn chung (bảng identity, Redis); lệch tối đa 1–2 s, theo hướng chặn | an toàn |
| I14 | `cmd/identity -backfill-customer-state` (`internal/identity/state.go:86 BackfillState`) và migration `identity/00002` | mỗi lô `FOR SHARE` các dòng khách rồi ghi outbox, không tăng version; chạy lại chỉ gửi lại snapshot cùng version, projection của commerce bỏ qua (version guard, M13) | an toàn |

## catalog

| # | Điểm | Chạy lại / song song: bảo vệ | Kết luận |
|---|---|---|---|
| C1 | `POST /v1/admin/events` (`internal/catalogadmin/handler.go:200 Module.Mount`, `:319 Module.createEvent`) | id UUIDv7 mới mỗi lần, nhưng slug UNIQUE (`migrations/00004_catalog.sql:23`) + advisory xact lock của slug (`claimSlug`): gửi lại → `409 SLUG_TAKEN`, không tạo sự kiện thứ hai (lần gửi lại báo lỗi thay vì trả sự kiện; danh sách đã có nó) | an toàn |
| C2 | `POST /v1/admin/events/{id}/shows` (`handler.go:208 Module.Mount`, `:669 Module.createShow`) | trước GO-API-116 không có khoá tự nhiên: gửi lại sau khi mất phản hồi tạo suất thứ hai. Nay body nhận `id` của client (backoffice sinh một lần cho mỗi lần gửi form, gửi lại dùng cùng id: `apps/admin/src/create-id.ts`); dưới `lockEvent` suất đã có id đó, cùng sự kiện và cùng trường → `200` với suất đó; khác trường hoặc thuộc sự kiện khác → `409 ID_CONFLICT`; `INSERT … ON CONFLICT (id) DO NOTHING`. Không có `id` → server sinh như cũ | **đã sửa** (GO-API-116). Test `TestCreateWithClientIDIsIdempotent` (`internal/catalogadmin/create_id_int_test.go`, gửi song song hai lần), `apps/admin/test/create-id.test.ts` |
| C3 | `POST /v1/admin/shows/{id}/ticket-types` (`handler.go:211 Module.Mount`, `:1059 Module.createTT`) | `UNIQUE (show_id, code)` (`catalog_ticket_type_def_show_id_code_key`) → `409 CODE_TAKEN`; suất `FOR UPDATE` (`lockShow`, `handler.go:768 lockShow`): gửi lại không tạo loại vé thứ hai (lần gửi lại báo lỗi, trang tải lại thấy loại vé) | an toàn |
| C4 | `POST /v1/admin/venues` (`handler.go:215 Module.Mount`, `venues.go:22 Module.createVenue`) | như C2: `id` của client, `INSERT … ON CONFLICT (id) DO NOTHING`; trùng id cùng tên và tỉnh → `200` với địa điểm hiện tại, khác → `409 ID_CONFLICT`. Lần phát lại so với dòng **hiện tại** (không phải bản lúc tạo): sau một `PATCH` đổi tên, gửi lại đúng body cũ trả `409`, không `200` | **đã sửa** (GO-API-116), cùng test với C2 |
| C5 | `PATCH /v1/admin/events/{id}`, `/shows/{id}`, `/ticket-types/{id}`, `/venues/{id}`; `POST …/publish`, `…/start-sale` (`handler.go:202-216`) | đặt giá trị tuyệt đối dưới `lockEvent` / `lockShow` `FOR UPDATE` (`repo.go:344 lockEvent`, `handler.go:768 lockShow`), chuyển trạng thái kiểm trạng thái hiện tại; mỗi lần ghi tăng `state_version` + snapshot outbox (`salestate.go:46 emitState`); gửi lại cho cùng kết quả | an toàn |
| C6 | `POST …/stop-sale`, `…/resume-sale`, `…/cancel`, `/shows/{id}/cancel` (`handler.go:205-210`) | `saleLock` = advisory lock phiên trên pool riêng nối thẳng Postgres (`salestate.go:199 Repo.saleLock`), rồi lệnh commerce idempotent (M9), rồi tx catalog; catalog chết giữa hai bước: job drift hội tụ catalog theo commerce (`drift.go:246 Module.convergeSaleState`). Pool đó lấy `CATALOG_SALE_LOCK_DATABASE_URL`, mặc định = `CATALOG_DATABASE_URL` (`internal/api/catalog_config.go:87 LoadCatalogConfig`); qua PgBouncer chế độ transaction thì khoá phiên không còn loại trừ. Compose đặt biến nối thẳng Postgres (`docker-compose.yml:367`) | an toàn khi cấu hình đúng; Task 9 đặt và kiểm (overlay k8s + test manifest) |
| C7 | `DELETE /v1/admin/ticket-types/{id}` (`handler.go:1280 Module.deleteTT`) | `InventoryAdminService.DeleteTicketType` trước (commerce kiểm trạng thái), rồi xoá định nghĩa; gọi lại sau khi đã xoá → 404, không có hiệu ứng phụ | an toàn |
| C8 | `PUT /v1/admin/venues/{id}/seatmap` (`seats.go:32 Module.putSeatMap`) | thay thế toàn bộ (PUT), `CountCommittedSeatsByVenue` → `409 SEATMAP_IN_USE` | an toàn |
| C9 | `POST /v1/admin/shows/{id}/seats/materialize`, `…/assign` (`seats.go:236 Module.materialize`, `:394 Module.assignSeats`) | commerce `Materialize` xoá rồi tạo lại `show_seat` (thay thế, `internal/inventory/admin/seats.go:91 Service.Materialize`) dưới `sale_event → sale_show FOR UPDATE`; `Assign` đặt giá trị tuyệt đối, bỏ qua ghế held / sold | an toàn |
| C10 | `POST /v1/admin/media/presign` (`media.go:20 Module.presignMedia`) | mỗi lần một `media_asset` PENDING mới; bản thừa bị `media.abandoned` dọn (`internal/media/media.go:93 Service.Register`) | chấp nhận (không đụng dữ liệu bán) |
| C11 | `POST /v1/admin/media/{id}/complete` (`media.go:34 Module.completeMedia`) → job `media.process` | `Enqueue` dedupe `media:<id>` (`internal/media/media.go:199 Service.Complete`); job chỉ chuyển READY khi còn PENDING (`internal/media/media.go:349 Service.Process`), tác vụ dọn thắng thì xoá biến thể vừa ghi | an toàn |
| C12 | Đẩy snapshot sau commit (`SaleControlService.ApplyEventState`, `handler.go:125 Module.route`) | version guard ở commerce (`internal/orders/saleproj/apply.go:62 ApplyEventState`, `WHERE se.version < EXCLUDED.version` `:77 ApplyEventState`): bản cũ / trùng là no-op | an toàn |
| C13 | Consumer `catalog.availability` (`internal/catalog/availability.go:51 AvailabilityProjection.Config`) | `ON CONFLICT (show_id) … WHERE p.as_of < EXCLUDED.as_of` (`availability.go:99-103`) | an toàn |
| C14 | `catalog.projection.drift` (`drift.go:125 Module.RegisterDrift`, Every 60 s) | lease; so version, đẩy lại snapshot đã commit (idempotent), sửa trạng thái bán dưới `saleLock` theo commerce | an toàn |
| C15 | `media.abandoned` (Every 1 h), `outbox.cleanup` (`cmd/catalog/main.go:143 run`), relay `catalog.outbox` | lease + điều kiện thời gian; relay một leader | an toàn |

## commerce

| # | Điểm | Chạy lại / song song: bảo vệ | Kết luận |
|---|---|---|---|
| M1 | `POST /v1/me/orders` (`internal/orders/handler.go:124 Module.Mount`, `create.go`) | Idempotency-Key (Lookup → Begin → `CompleteTx` là câu cuối, `create.go:209 Service.Create`); `orderId = UUIDv5(customer ‖ key)` (`ids.go:21 OrderID`) nên tx thua gặp 23505 trên `orders_pkey` / `hold_order_id_key` và trả đơn của chính khách (`create.go:228 ownOrderExists`); `hold_one_active_per_customer_show` (`migrations/00005_checkout.sql:51`); tồn kho `CHECK held+sold ≤ capacity` (`00005_checkout.sql:80`), `UPDATE … WHERE` có điều kiện, ghế `FOR UPDATE SKIP LOCKED`. Test: `internal/inventory/concurrency_int_test.go`, `internal/orders/orders_int_test.go` | an toàn |
| M2 | `POST /v1/me/orders/{id}/cancel` (`handler.go:128 Module.Mount`, `create.go:381 Service.Cancel`) | Idempotency-Key; `LockForSale` → orders `FOR UPDATE`; đã CANCELLED → 200 không làm gì | an toàn |
| M3 | `POST /v1/me/orders/{id}/payments` (`internal/payments/handler.go:110 Module.Mount`, `attempt.go`) | Idempotency-Key; `attemptId = UUIDv5(orderId‖key)`, `INSERT … ON CONFLICT (id) DO NOTHING` (`attempt.go:258 Service.prepareAttempt`), `pa_provider_ref_uq` (`00005_checkout.sql:255`); lượt PENDING cùng phương thức → trả lại `payUrl` cũ dưới khoá đơn; gọi cổng ngoài tx với cùng `provider_ref` | an toàn |
| M4 | `GET|POST /v1/payments/{provider}/ipn`, `GET …/return` (`handler.go:111-113`; GET có thể bị nginx gửi lại) | `Apply`: `LockForSale` → orders `FOR UPDATE` (`apply.go:175 Service.apply`) → attempt `FOR UPDATE` (`apply.go:180 Service.apply`); attempt đã SUCCEEDED / AMOUNT_MISMATCH → `Duplicate` (`apply.go:186 Service.apply`, `:193 Service.apply`); `pa_provider_txn_uq` (`00005_checkout.sql:256`); trả tiền lần hai cho đơn đã PAID → refund `DUPLICATE_PAYMENT` | an toàn |
| M5 | Job `payment.query` (`query.go:40 Service.Register`, `:50 Service.HandleQuery`) | dedupe `<attemptId>:<n>`; kết quả đi qua `Apply` (M4) | an toàn |
| M6 | Job `hold.expire` (`expire.go:47 Service.Register`, `:57 Service.HandleHoldExpire`) và `inventory.sweeper` (Every 30 s, `expire.go:48 Service.Register`, `:193 Service.Sweep`) | cùng `processHold` (`expire.go:70 Service.processHold`): orders `FOR UPDATE`, chỉ nhả hold ACTIVE, chuyển trạng thái có điều kiện; sweeper chỉ lấy hold không còn job chưa xong | an toàn |
| M7 | Job `refund.execute` (`query.go:41 Service.Register`, `refund.go:76 Service.handleRefund`) | rào `attempt_count` bằng một `UPDATE … WHERE attempt_count = $2` đã commit trước khi gọi cổng (`refund.go:144 Service.handleRefund`); đã gọi trước đó → `QueryRefund` trước khi gọi lại (`refund.go:124 Service.handleRefund`); `requestId` / `provider_refund_ref` cố định mỗi refund (UNIQUE, `00005_checkout.sql:316`); hoàn xong dưới orders `FOR UPDATE`, `UPDATE … WHERE status <> 'SUCCEEDED'` (`refund.go:212 Service.refundSucceeded`). Lớp cuối là cổng chống trùng theo `requestId` (VNPay / MoMo) | an toàn |
| M8 | Refund tự động (`apply.go:426 insertRefund`, `cancel_show.go:337 Service.refundPaid`) | `refund_auto_uq (payment_attempt_id, kind)` (`00005_checkout.sql:334`) + `ON CONFLICT`; job dedupe `refund:<id>` | an toàn |
| M9 | `SaleStateService` StopSale / ResumeSale / CancelEvent / CancelShow (`internal/orders/saleproj/command.go:45-96`) | `sale_event → sale_show FOR UPDATE`; đặt cờ (giá trị tuyệt đối); huỷ xếp `orders.cancel_show` dedupe `cancel:<showId>` (`command.go:149 Commands.cancel`) | an toàn |
| M10 | Job `orders.cancel_show` (`expire.go:52 Service.Register`, `cancel_show.go:63 Service.HandleCancelShow`) | chọn đơn theo trạng thái lúc chạy, chuyển trạng thái có điều kiện, một refund `SALE_CANCELLED` mỗi lượt trả (M8); lỗi → lùi lịch, không bỏ | an toàn |
| M11 | `SaleControlService.ApplyEventState` + consumer `commerce.catalog-projection` (`saleproj/consumer.go:34 Projection.Config`) | version guard (`saleproj/apply.go:77 ApplyEventState`); cột trạng thái bán chỉ do M9 ghi | an toàn |
| M12 | `InventoryAdminService` SetCapacity / DeleteTicketType / MaterializeSeats / AssignSeats (`internal/inventory/admin/grpc.go:39-66`) | khoá `sale_event → sale_show FOR UPDATE`; SetCapacity đặt giá trị tuyệt đối và giữ `CHECK held+sold ≤ capacity`; Materialize thay thế; DeleteTicketType kiểm trạng thái | an toàn |
| M13 | Consumer `commerce.customer-projection` (`internal/orders/customerproj.go:206 CustomerProjection.Config`) và upsert sau fallback `ProfileService.GetBuyerProfile` | cùng `ApplyCustomerState`: upsert khi `version` mới hơn (`customerproj.go:175 ApplyCustomerState`) | an toàn |
| M14 | Consumer `commerce.wr-projection` (`internal/guard/queueproj.go:399 WRProjection.Config`) | `wr_queue` áp khi `(epoch, version)` lớn hơn (`queueproj.go:328 ApplySessionState`); `wr_revocation` `ON CONFLICT` | an toàn |
| M15 | `POST /v1/admin/risk-flags/{id}/dismiss`, `…/action` (`internal/commerce/commercehttp/commercehttp.go:60-61`, `internal/risk/risk.go:537 Service.Dismiss`, `:563 Service.Action`) | cờ `FOR UPDATE` và phải còn OPEN (`lockOpen`, `risk.go:520 lockOpen`); action gọi `BlockCustomer` (idempotent, I9) trong lúc giữ khoá cờ; lần hai → `ErrNotOpen` | an toàn |
| M16 | Đánh giá rủi ro bất đồng bộ (`risk.AfterCreate`, `risk.go:301 Service.AfterCreate`) | `risk_checkout_event ON CONFLICT (order_id) DO NOTHING` (`risk.go:312 Service.EvaluateCheckout`); mỗi cờ ghi dưới `pg_advisory_xact_lock(customer|show|rule)` + `WHERE NOT EXISTS` (`risk.go:166 Service.Record`) — khoá theo transaction nên đi qua PgBouncer được | an toàn |
| M17 | `payments.reconcile` (EveryMax 1 h) và `inventory.invariants` (`reconcile.go:128 Service.RegisterReconcile`, `:132 Service.RegisterReconcile`) | lease; QUERY_SWEEP đi qua `Apply`; đánh dấu ngày bằng job `reconcile:<ngày>` `ON CONFLICT (dedupe_key)` (`reconcile.go:158 Service.ReconcileTick`); invariants chỉ đọc | an toàn |
| M18 | Xuất bản `inventory.availability` (`internal/commerce/app/app.go:400 Run`, `internal/inventory/availability/publisher.go:71 Publisher.Run`) | lease `inventory.availability`; `lastAsOf` trong tiến trình chỉ để không lùi trong một tiến trình (`publisher.go:95 Publisher.Run`); leader mới gửi lại → consumer giữ `as_of` lớn nhất (C13) | an toàn |
| M19 | Heartbeat replica (`internal/commerce/instances/instances.go:70 Counter.beat`) và `instances.cleanup` | upsert dòng của chính replica; cleanup xoá dòng hết hạn, chạy lại vô hại | an toàn |
| M20 | `idempotency.cleanup`, `guard.revocation.cleanup`, `risk.cleanup`, `outbox.cleanup` (`app.go:371-405`); relay `commerce.outbox` | lease + `DELETE` theo thời gian; relay một leader | an toàn |
| M21 | Guard van 2: ngân sách 6 lượt mỗi admission và bucket toàn cục (`internal/guard/valve.go`) | Redis sống: `hold_budget.lua` và bucket2 nguyên tử trên khoá dùng chung, mọi replica như một | an toàn |
| M22 | Guard khi Redis chết: ngân sách mỗi admission trong LRU của tiến trình (`valve.go:81`), bucket cục bộ `holdRate / số replica sống` (`valve.go:256 HoldValve.takeLocalToken`, heartbeat M19) | bucket chia đúng theo số replica sống (GO-API-113 bỏ `API_TASK_COUNT` cố định). Ngân sách mỗi admission thì mỗi replica một bản: một admission có thể giữ tới N × 6 lượt khi Redis chết. Không đụng tồn kho: mỗi (khách, suất) vẫn chỉ một hold ACTIVE (`hold_one_active_per_customer_show`) và quota `customer_show_quota`; lượt thừa chỉ là thêm vòng tạo / huỷ đơn | chấp nhận (chế độ suy giảm, PG vẫn chặn) |
| M23 | Bộ nhớ khác: breaker Redis (`guard/breaker.go`), cache Resolve sự kiện → hàng (1 s / 30 s, `guard/state.go`), danh sách thu hồi (`guard/revocation.go`), `blocklist.Checker`, JWKS, `cancelFails` (`orders/handler.go:49`), rate limit buyer (`internal/ratelimit/ratelimit.go:48`: Lua trên Redis, đồng hồ `TIME` của Redis) | mỗi replica một bản nhưng chỉ là cache / cái nhìn cục bộ về sức khoẻ Redis, đều làm mới từ nguồn chung trong ≤ 1–2 s; `cancelFails` chỉ để log / cảnh báo; rate limit nằm ở Redis nên N replica như một | an toàn |

## ticketing

| # | Điểm | Chạy lại / song song: bảo vệ | Kết luận |
|---|---|---|---|
| T1 | Consumer `ticketing` (`order.paid`, hoàn / huỷ; `internal/tickets/consumer.go:50 Consumer.Config`) | inbox trong cùng tx (`consumer.go:115 Consumer.Handle`); `order_state` so `dt-seq` cùng nguồn (bản cũ bị bỏ); job `tickets.issue` dedupe `tickets.issue:<orderId>` (`snapshot.go:122 acceptPaid`) | an toàn |
| T2 | Job `tickets.issue` (`issue.go:73 Service.Register`) | `order_state FOR UPDATE` (`issue.go:102 lockOrderState`); `ticket_order_item_live` UNIQUE (`migrations/ticketing/00004_ticket_model.sql:48`): một vé sống mỗi order item | an toàn |
| T3 | `tickets.sign_missing` (Every 1 m, `issue.go:74 Service.Register`, `backfill.go:64 Service.signBatch`) | lease; `WHERE qr_payload IS NULL … FOR UPDATE SKIP LOCKED` | an toàn |
| T4 | Consumer `ticketing.show-schedule` (`schedule.go:40 ScheduleProjection.Config`) | `ON CONFLICT … WHERE show_schedule.version < EXCLUDED.version` (`schedule.go:97-101`) | an toàn |
| T5 | `POST /v1/checkin/scans` (`internal/checkin/device_routes.go:39 Module.mountDevice`, `scans.go:174 Module.scans`) | idempotent theo `id` scan (UUIDv7 của máy): `stored` trả kết quả đã ghi (`scans.go:252 stored`); `order_state → ticket FOR UPDATE` rồi kiểm `stored` lần nữa (`scans.go:365 Module.decideScan`) nên cùng scan gửi song song tới hai replica chỉ được ghi một lần; first-scan-wins theo `(scannedAt, id)`. Scan không phải OK (UNKNOWN_TICKET, WRONG_SHOW) gửi song song: bên sau vấp PK `checkin_scan` → 500, máy gửi lại thì nhận kết quả đã ghi | an toàn (không ghi hai lần; một 500 tạm thời) |
| T6 | `POST /v1/checkin/enroll` (`device_routes.go:17 Module.mountDevice`, `devices.go:373 Module.enroll`) | `UPDATE … WHERE enroll_code_hash=$1 AND status='PENDING' AND enroll_expires_at > now()`: mã dùng một lần, hai máy cùng mã thì một bên thắng | an toàn |
| T7 | `POST /v1/checkin/heartbeat` (`device_routes.go:34 Module.mountDevice`) | ghi `last_seen_at` / pin (giá trị tuyệt đối) | an toàn |
| T8 | Chống phát lại chữ ký thiết bị (`replayCache`, `deviceauth.go:151`) | cache trong tiến trình: request đã ký bị phát lại sang replica khác trong cửa sổ ±5 phút thì qua. Mọi route thiết bị đều idempotent (T5–T7, đọc) nên phát lại không đổi dữ liệu | chấp nhận (ghi rõ trong code) |
| T9 | `POST /v1/admin/shows/{showId}/checkin/gates` (`admin_routes.go:27 Module.mountAdmin`, `gates.go:121 Module.createGate`) | `checkin_gate_show_name` UNIQUE (show, lower(name)) (`migrations/ticketing/00005_checkin.sql:21`) → gửi lại thành `409`, không cổng thứ hai | an toàn |
| T10 | `PATCH` / `DELETE` cổng, `PATCH` / `POST …/revoke` thiết bị (`admin_routes.go:43-128`) | đặt giá trị tuyệt đối / chuyển trạng thái; xoá lần hai → 404 | an toàn |
| T11 | `POST /v1/admin/shows/{showId}/checkin/devices` (`admin_routes.go:90 Module.mountAdmin`) | mỗi lần một thiết bị PENDING với mã enroll mới (15 phút); bản thừa không enroll thì hết hạn, không đụng vé | chấp nhận (chỉ là bản thừa hết hạn sau 15 phút; không cần `id` của client) |
| T12 | `tickets.retention`, `outbox.cleanup` (`run.go:72-76`), relay `ticketing.outbox` | lease + điều kiện thời gian; relay một leader | an toàn |

## notification

| # | Điểm | Chạy lại / song song: bảo vệ | Kết luận |
|---|---|---|---|
| N1 | Consumer `notification` (`tickets.issued`, `internal/mail/consumer.go:56 Consumer.Config`) | inbox (`consumer.go:70 Consumer.Handle`); `email_message_order_uq` UNIQUE (order_id) (`migrations/00014_email_one_per_order.sql:8`); job dedupe `email.send:<id>` (`consumer.go:125 ApplyIssued`) | an toàn |
| N2 | Job `email.send` (`internal/mail/service.go:73 Service.Register`, `:81 Service.HandleSend`) | chỉ gửi khi `status='QUEUED'`; kết thúc bằng `UPDATE … WHERE status='QUEUED'`. Chết (hoặc hết lease) giữa lúc SMTP nhận và lúc ghi SENT → gửi lại: **ít nhất một lần** | chấp nhận (đã biết; mail trùng không đổi vé hay tiền) |
| N3 | `POST /v1/admin/emails/{id}/resend` (`internal/notification/admin/routes.go:63 Module.Mount`, `emails.go:141 Module.resendEmail`) | dòng `FOR UPDATE`, đang `QUEUED` thì `409` (`emails.go:171-175`): hai lần bấm song song chỉ xếp một job | an toàn |
| N4 | `outbox.cleanup` (`internal/notification/run.go:59 Run`) | lease, `DELETE` theo thời gian | an toàn |

## queue-http (phòng chờ, `WR_ROLE=http`)

| # | Điểm | Chạy lại / song song: bảo vệ | Kết luận |
|---|---|---|---|
| Q1 | `POST /wr/v1/join` (`internal/wr/httpapi/server.go:141 Server.routes`, `queue_service.go:136 QueueService.Join`) | `join.lua` nguyên tử trên khoá `e:{cid}` (Redis là trọng tài số thứ tự); join lại trả `EXISTING`; ghi PG qua `TicketWriter` (Q6) | an toàn |
| Q2 | `POST /wr/v1/redeem` (`server.go:142 Server.routes`, `queue_service.go:349 QueueService.redeemOnce`) | `redeem.lua` đặt chỗ nguyên tử; JWT + `InsertAdmission` (`internal/wr/pg/repo.go:298 Repo.InsertAdmission`) với `UNIQUE (session_id, customer_id, seq)` (`migrations/00001_waiting_room.sql:45`); lỗi mơ hồ → `settle` nhận dòng PG có sẵn (`queue_service.go:448 QueueService.settle`); chỗ đặt bị kẹt quá 5 s mới được rollback, replica chậm sau đó gặp 23505 / `CommitAdmission` false và trả 503, lần sau settle từ PG | an toàn |
| Q3 | `POST /wr/v1/release`, `DELETE /wr/v1/me` (`server.go:143-145`) | `release_admission.lua` / `leave.lua` (Lua nguyên tử, gọi lại = no-op); DELETE có thể bị nginx gửi lại, đã idempotent (comment `infra/compose/nginx.conf:19`) | an toàn |
| Q4 | `POST /admin/v1/waiting-room/sessions` (`internal/wr/admin/routes.go:48 Register`, `service.go:274 Service.CreateSession`) | `wrs_one_live` UNIQUE (`00001_waiting_room.sql:23`) → `409` khi gửi lại | an toàn |
| Q5 | `PATCH` phiên, `POST …/actions/{action}`, `…/revoke`, `…/flags/{flagId}/dismiss` (`routes.go:58-113`) | `LockSession` `FOR UPDATE` (`internal/wr/pg/admin.go:114 Repo.LockSession`), chuyển trạng thái có điều kiện; revoke `ON CONFLICT (session_id, customer_id) DO NOTHING` (`repo.go:333 Repo.Revoke`), Lua thu hồi idempotent; cờ `FOR UPDATE` (`admin.go:188 Repo.LockFlag`) | an toàn |
| Q6 | `POST …/events/{id}/on`, `…/off` (`routes.go:119-126`, `gate.go:111 Service.GateOn`, `:224 Service.GateOff`) | on: thua `wrs_one_live` (23505) → đọc lại và trả phiên của bên thắng; dấu `armed` ghi sau commit, dấu sót bị guard bỏ qua khi projection đã thấy phiên ENDED (`internal/guard/queueproj.go:259 projectionDirectory.EventQueueSession`) | an toàn |
| Q7 | `POST /admin/v1/waiting-room/customers/{cid}/block` (`routes.go:87 Register`, `service.go:653 Service.BlockCustomer`) | gọi identity (I9), rồi audit, rồi **marker của phòng chờ ghi sau commit của identity**: một unblock (replica khác) xen vào giữa để lại marker trên khách đã mở khoá | **đã sửa** (GO-API-116): marker ghi **trước** lệnh của identity, lệnh lỗi thì gỡ (best effort) (`service.go:661-672`). Test `TestAdmin/a_block_racing_an_unblock_never_leaves_the_marker_on_an_active_customer` (`internal/wr/httpapi/admin_int_test.go`). Hệ quả chấp nhận: khách đã `locked` có thể thiếu marker của phòng chờ trong chốc lát; tập locked áp chặn trong vòng 2 s |
| Q8 | `POST …/customers/{cid}/unblock` (`routes.go:94 Register`, `service.go:732 Service.UnblockCustomer`) | identity unblock (I10) rồi audit rồi xoá marker; gọi lại idempotent | an toàn |
| Q9 | `TicketWriter` (bộ đệm trong tiến trình → `UpsertTicketsSync`, `internal/wr/pg/ticket_writer.go`, `repo.go:804 Repo.UpsertTicketsSync`) | upsert `ON CONFLICT (session_id, customer_id) … WHERE updated_at <= EXCLUDED.updated_at` (`repo.go:830 Repo.UpsertTicketsSync`), `updated_at` lấy từ `TIME` của Redis (`queue_service.go:861 QueueService.enqueue`) nên hai replica ghi cùng khách: bản mới hơn thắng; sắp theo `customer_id` trước khi ghi (`repo.go:809 Repo.UpsertTicketsSync`) nên hai replica không deadlock. Bộ đệm chưa flush mất khi pod chết: Redis vẫn là bản đúng, controller đối chiếu Redis → PG | an toàn |
| Q10 | `FlagRecorder` (bộ đệm cờ, `flag_recorder.go:172 FlagRecorder.Flush`) | `ON CONFLICT (session_id, customer_id, rule) DO NOTHING`; cờ không thu hồi ai | an toàn |
| Q11 | `POST /internal/redis-events`, `POST /internal/dev/health` (`server.go:147-149`) | chỉ ghi sự kiện / sức khoẻ giả vào Redis (`internal_routes.go:177 Server.postRedisEvent`); lặp lại chỉ làm recovery chạy thêm một lần | an toàn |
| Q12 | Bộ nhớ: bundle mỗi hàng + snapshot hàng sống (1 s, `httpapi/queues.go`), `BacklogEstimator` (1 s), `store.Registry`, JWKS | cache làm mới từ PG / Redis; backlog chỉ là gợi ý `Retry-After` | an toàn |

## queue-controller (`WR_ROLE=controller`)

| # | Điểm | Chạy lại / song song: bảo vệ | Kết luận |
|---|---|---|---|
| R1 | Tick của từng hàng (supervisor `internal/wr/controller/supervisor.go:145 Supervisor.Run`) | leader lock Redis (`SET NX PX`, `leader.go:53 LeaderLock.Ensure`); mọi Lua đổi trạng thái hàng kiểm `is_leader` trong chính script (`store/lua/common.lua:54`, ví dụ `transition.lua`, `advance.lua`): leader cũ bị pause không ghi được; phía PG: `RaiseCeiling` dùng `GREATEST` (`repo.go:288 Repo.RaiseCeiling`), `waiting_room_serving_log ON CONFLICT DO NOTHING` (`repo.go:727 Repo.AppendServingLog`), `ReserveOpenBatch` bên đầu thắng (`repo.go:850 Repo.ReserveOpenBatch`) | an toàn |
| R2 | Consumer `waitingroom.orders` (`internal/wr/adapters/order_events_kafka.go:76 KafkaOrderSource.Config`, `controller/order_consumer.go`) | `release_active.lua` chỉ tác động khi `e:{cid}.jti` đúng jti đó; PG `released_at` / `revoked_at` đặt lại cùng giá trị; nhánh không jti chỉ lấy admission `redeemed_at <= occurredAt` (`repo.go:676`); `carried_order` `ON CONFLICT` + bia mộ (`carried_proj.go:43-63`) | an toàn |
| R3 | Consumer `waitingroom.availability` (`event_availability_proj.go:159 AvailabilityProjection.Config`) | `WHERE p.version <= EXCLUDED.version` / `as_of` guard (`event_availability_proj.go:125-145`) | an toàn |
| R4 | Consumer `waitingroom.event-state` (`event_state_proj.go:36 EventStateProjection.Config`, `pg/event_state.go:59 Repo.ApplyEventState`) | version guard; kết thúc phiên sống lần hai không kết thúc gì thêm | an toàn |
| R5 | Relay `waitingroom.outbox` + dọn mỗi giờ, dọn `carried_order` mỗi giờ (`cmd/queue/main.go:479 startConsumers`, `:514 startConsumers`) | relay một leader (lease); dọn là `DELETE` theo thời gian (`carried_proj.go:73 CleanupCarried`), chạy ở mọi controller vô hại | an toàn |
| R6 | Đọc sức khoẻ api (`internal/wr/apihealth`) | mỗi pod api một field trong hash `wr:{qid}:apiHealth`; reader gộp các pod còn sống | an toàn |

## Ngoài phạm vi

- **Cổng thanh toán mock** (`internal/payments/mock.go`): trạng thái giao dịch giả nằm trong bộ nhớ của tiến trình commerce. Với N replica, IPN / query tới replica khác không thấy giao dịch đó. Chỉ dùng ở dev; không sửa (theo brief).

## Cần quyết định

Không còn mục mở. Hai mục của bản rà soát đầu đã có quyết định (03/12/2026):

- **D1 (C2, C4), ruling R8:** tạo suất / địa điểm nhận `id` của client, gửi lại trả đúng dòng đã tạo; đã sửa trong GO-API-116. Các route tạo khác không cần: sự kiện (slug UNIQUE), loại vé (mã UNIQUE trong suất), cổng soát vé (tên UNIQUE trong suất) gửi lại thành `409`, không tạo bản thứ hai; thiết bị soát vé và presign ảnh tạo bản thừa tự hết hạn / bị dọn (T11, C10).
- **D4 (C6):** DSN của sale lock là việc cấu hình; Task 9 đặt `CATALOG_SALE_LOCK_DATABASE_URL` nối thẳng Postgres trong mọi overlay k8s và thêm test manifest kiểm nó.

## Đếm

| Dịch vụ | Dòng | an toàn | chấp nhận | đã sửa | cần quyết định |
|---|---|---|---|---|---|
| identity | 14 | 13 | 0 | 1 | 0 |
| catalog | 15 | 12 | 1 | 2 | 0 |
| commerce | 23 | 22 | 1 | 0 | 0 |
| ticketing | 12 | 10 | 2 | 0 | 0 |
| notification | 4 | 3 | 1 | 0 | 0 |
| queue-http | 12 | 11 | 0 | 1 | 0 |
| queue-controller | 6 | 6 | 0 | 0 | 0 |
| **Tổng** | **86** | **77** | **5** | **4** | **0** |

Cùng nhóm "đã biết, chấp nhận" từ trước: mail vé ít nhất một lần (N2). C6 tính vào "an toàn" với điều kiện cấu hình mà Task 9 đặt và kiểm.
