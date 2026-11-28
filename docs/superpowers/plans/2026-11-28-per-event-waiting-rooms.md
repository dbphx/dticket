# Per-Event Waiting Rooms Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Every event can run its own waiting room at the same time as other events' rooms (queue id = the event id), next to the existing site-wide `main` queue.

**Architecture:** The waiting room code is already keyed by a queue id (`qid`: Redis prefix `wr:{qid}:`, `waiting_room_session.queue_id`, ticket/admission claim `qid`), but every process binds itself to the single `main` queue at start-up. This plan makes the queue a per-request / per-session choice: a session created for an event lives in queue `<eventId>`; one rule (Resolve) decides which queue serves an event; queue-http, the controller, the api AdmissionGuard, the order-paid release and the waiting page all pick the queue through it.

**Tech Stack:** Go 1.26 (chi, pgx/v5, go-redis, Lua scripts), Postgres, Redis, TypeScript/Vite (apps/waiting-page, apps/web, apps/admin), Playwright e2e, testcontainers (`make test-int`, build tag `int`).

**Spec:** `docs/superpowers/specs/dticket/06-waiting-room.md` (extended by Task 9). The map of single-queue assumptions this plan removes is the survey of 2026-11-28 (file:line references are in the plan's tasks).

## Global Constraints

- Queue id: `main` or a lower-case event uuid (`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`). Anything else → `400 WR_QUEUE_INVALID` on queue-http, never a Redis key.
- A session created with `eventId` lives in queue `queue_id = eventId`; without it, in `main`. One live (non-ENDED) session per queue stays enforced by `wrs_one_live`.
- **Resolve(eventId)** (one SQL, used by queue-http and the api guard): the event's queue if it has a session with `state <> 'ENDED' AND prequeue_at <= now()`; else `main` if `main` has one; else OFF. Cached ≤ 1 s per event.
- Admissions and tickets carry the real `qid` claim; the guard and queue-http refuse a token whose `qid` is not the resolved queue (`ADMISSION_INVALID` / ticket stale-invalid), so an admission for event A never buys event B.
- Global, not per queue: api health (`wr:main:apiHealth`), ticket-writer lag (`wr:main:writerLag`), the order-paid outbox cursor, the customer blocklist. Redis failover events are written to every live queue.
- Backwards compatible: no `q` / `event` parameter = `main`, exactly today's behaviour; all existing tests keep passing with `main`.
- Codes are UPPER_SNAKE; copy is Vietnamese first (vi/en in the apps).

## Review Focus

1. An admission from event A's queue sent with an order for event B → `403 ADMISSION_INVALID`, no hold. (Task 5 test `TestGuardRefusesOtherQueueAdmission`.)
2. `main` and event E both live: E's buyers are routed to E's queue, other events' buyers to `main`. (Task 1 `TestResolveQueue`, Task 8 e2e.)
3. order.paid releases the active slot in the queue the admission came from, also when two queues are live. (Task 3 `TestOrderConsumerReleasesAcrossQueues`.)
4. A queue whose session ENDED: its controller writes the OFF status, then stops; a new session for the same event restarts it. (Task 3 `TestSupervisorStartsAndStopsQueues`.)
5. The same buyer waiting for two events in two tabs: tickets, admissions and tab leadership do not mix. (Task 7 unit tests, Task 8 e2e.)

---

### Task 1: Sessions belong to their event's queue; Resolve

**Files:**
- Modify: `backend/internal/wr/admin/service.go` (CreateSession `:246` QueueID, ListSessions `:212`), `backend/internal/wr/admin/routes.go:38-44` (list filter)
- Modify: `backend/internal/wr/pg/repo.go` (add LiveQueues, ResolveQueue), `backend/internal/wr/pg/admin.go:89-94` (ListSessions all queues + filter)
- Create: `backend/internal/wr/core/qid.go` (ValidQid)
- Test: `backend/internal/wr/pg/repo_int_test.go`, `backend/internal/wr/admin/admin_test.go`, `backend/internal/wr/core/qid_test.go`

**Interfaces:**
- Produces: `core.ValidQid(s string) bool`; `core.MainQid = "main"`;
  `(*pg.Repo).LiveQueues(ctx) ([]string, error)` (distinct queue_id with state <> 'ENDED', always includes nothing else);
  `(*pg.Repo).ResolveQueue(ctx, eventID string) (qid string, live bool, err error)` (the Resolve rule; `eventID` "" → main or off);
  `(*pg.Repo).ListSessionsFiltered(ctx, f pg.SessionFilter{EventID *string}, limit int) ([]*SessionRow, error)` across all queues, newest first.
- Admin: `POST /admin/v1/waiting-room/sessions` with `eventId` → `queue_id = eventId`; `GET …/sessions?eventId=<uuid>` filters.

- [ ] Step 1: tests — `TestValidQid` (main, lower uuid ok; upper, "", "a:b", "*" refused); `TestResolveQueue`: none live → ("", false); main live → main; event E live (prequeue_at past) → E even with main live; E scheduled with prequeue_at in the future → main/off; E ENDED → main/off. `TestCreateSessionEventQueue`: two sessions for two different events both live at once (no 23505); a second live one for the same event → 409 LIVE_SESSION_EXISTS; list with eventId filter returns only that event's.
- [ ] Step 2: run, see them fail. Step 3: implement. Step 4: `make test && make test-int` (wr/pg, wr/admin). Step 5: commit `GO-API-46 feat(wr): a session for an event runs in that event's queue; Resolve`.

### Task 2: Store registry; admin works on the session's own queue

**Files:**
- Create: `backend/internal/wr/store/registry.go`
- Modify: `backend/internal/wr/admin/service.go` (Action `:406`, queued `:481-487`, Revoke `:541-557`, BlockCustomer `:616-631`, Live `:672-686`, Report `:826-829`, PatchSession), `backend/internal/wr/httpapi/server.go:57,94` (admin deps)
- Test: `backend/internal/wr/admin/*_int_test` (or httpapi admin tests)

**Interfaces:**
- Produces: `store.NewRegistry(rdb *redis.Client) *store.Registry`; `(*Registry).For(qid string) *Store` (cached, panics never; caller validated qid).
- Admin service gets `Stores *store.Registry`; every session-id route uses `Stores.For(session.QueueID)`. BlockCustomer revokes the customer in every live queue (`LiveQueues`).

- [ ] Steps: test `TestAdminActsOnSessionQueue` (session for event E: patch maxActive lands in `wr:E:cfg` via controller sync path or direct cfg write as today; Live returns E's numbers while main is OFF; Revoke writes `wr:E:rv:*`); implement; `make test-int` wr/admin + wr/httpapi; commit `GO-API-47`.

### Task 3: Controller per live queue; global order-paid release

**Files:**
- Create: `backend/internal/wr/controller/supervisor.go`
- Modify: `backend/cmd/queue/main.go:306-320`, `backend/internal/wr/controller/order_consumer.go:136-178`, `backend/internal/wr/adapters/order_events.go:64-89`, `backend/internal/wr/controller/tick.go:561,707` (health + writer lag read main keys)
- Test: `backend/internal/wr/controller/supervisor_int_test.go`, `order_consumer_int_test.go`

**Interfaces:**
- Produces: `controller.NewSupervisor(o SupervisorOptions{Redis, Pool, Metrics, Events, Logger, Poll time.Duration (2s), Linger time.Duration (10m)}) *Supervisor`; `(*Supervisor).Run(ctx) error`. Runs one `NewRole` per qid in `{main} ∪ LiveQueues`; a non-main role is stopped `Linger` after its queue stops being live (its tick has written the OFF status by then).
- OrderConsumer runs once, inside the `main` role only; `PollPaid` no longer filters by the live session: it joins `waiting_room_admission → waiting_room_session` and returns each row's `queue_id`; releases go to `Registry.For(queue_id)`. Single cursor `waiting-room`.
- Brake metrics and writer lag: every role reads `wr:main:apiHealth` / `wr:main:writerLag`.

- [ ] Steps: tests `TestSupervisorStartsAndStopsQueues` (create live session for E → within 2 polls `wr:E:leader` is held and `wr:E:status` written; end it → status OFF then role gone after Linger (use 1 s in test)); `TestOrderConsumerReleasesAcrossQueues` (admissions in main and E, both paid → both `active` sets lose their jti); implement; `make test-int` wr/controller + cmd/queue; commit `GO-API-48`.

### Task 4: queue-http serves any queue

**Files:**
- Create: `backend/internal/wr/httpapi/queues.go` (per-qid service bundle cache)
- Modify: `server.go:48-67,120-143`, `queue_routes.go:55-65` (gate picks qid), `queue_service.go:90,116,124,548`, `status.go:43-125`, `internal_routes.go:76` (failover → every live queue), `flag_recorder.go:94`
- Test: `backend/internal/wr/httpapi/queues_int_test.go`, golden files keep `main`

**Interfaces:**
- Every `/wr/v1/*` route reads the queue from query `q` (default `main`), validated by `core.ValidQid` → else `400 WR_QUEUE_INVALID`.
- `GET /wr/v1/status?event=<uuid>`: Resolve(event) → that queue's status (OFF body with `qid:"main"` when off). The body's `qid` tells the page which queue to use. Cache-Control unchanged.
- Tickets and admissions are signed with the bundle's qid (`queue_service.go:548` no longer hard-codes `main`); `validTicket` already compares `p.Qid == qid`.

- [ ] Steps: tests `TestTwoQueuesIndependent` (live sessions in main and E: join E with `q=E` → seq 1 in E, join main → seq 1 in main; me/redeem with E's ticket on `q=main` → WR_TICKET_INVALID; admission claim qid = E), `TestStatusByEvent`, `TestQueueInvalid`; implement; `make test-int` wr/httpapi (goldens unchanged); commit `GO-API-49`.

### Task 5: The api guard checks the order's own queue

**Files:**
- Modify: `backend/internal/guard/guard.go:62-212`, `state.go:49-222`, `valve.go:41-260`, `revocation.go:27-248`, `verify.go:148-196`, `backend/internal/orders/handler.go:108-110`, `backend/cmd/api/main.go:139`
- Test: `backend/internal/guard/*_int_test.go`, `backend/internal/orders/handler_int_test.go`

**Interfaces:**
- The guard peeks the order body (`showId`, ≤ 16 KiB, body restored), maps show → event (cached 30 s), Resolve(event) (cached 1 s) → qid; then the existing checks run with per-qid `StateResolver` / `HoldValve` / `RevocationChecker` (maps keyed by qid). `Verify` returns the `qid` claim; `qid != resolved` → `ADMISSION_INVALID`.
- `ADMISSION_REQUIRED.details.queueUrl` = `/waiting?return=/checkout/{slug}&event={eventId}`.

- [ ] Steps: tests `TestGuardRefusesOtherQueueAdmission`, `TestGuardUsesEventQueue` (E live, main off: no admission → ADMISSION_REQUIRED with E's queueUrl; E's admission → 201), `TestGuardMainStillWorks` (only main live: as today); implement; `make test-int` guard + orders + payments + cmd/api; commit `GO-API-50`.

### Task 6: The buyer site knows the event's id

**Files:**
- Modify: `backend/internal/catalog/repo.go` (EventDetail `id`), `apps/web/src/nav.ts:51-52` (`waitingUrl(slug, eventId?)`), `apps/web/src/admission-timer.ts:21-22`, `apps/web/src/event.ts`, `apps/web/src/checkout.ts`
- Test: `apps/web/test/nav.test.ts`, `admission-timer.test.ts`, `backend/internal/catalog` int

**Interfaces:**
- Public `GET /v1/events/{slug}` has `id`. `waitingUrl(slug, eventId)` → `/waiting?return=/checkout/{slug}&event={eventId}`; `requeueUrl(slug, eventId)` adds `&expired=1`.

- [ ] Steps: tests; implement; `pnpm test` (web), `make test-int` catalog; commit `GO-API-51`.

### Task 7: The waiting page waits in the event's queue

**Files:**
- Modify: `apps/waiting-page/src/queue-client.ts` (paths `:122-195`, TICKET_KEY `:6`), `main.ts` (`:23-25`, `:73`, `:317`), `tabs.ts:1`, `admission.ts:98`, `session.ts`
- Test: `apps/waiting-page/test/queue-client.test.ts`, `view.test.ts`, new `queue-select.test.ts`

**Interfaces:**
- The page reads `event` from its URL; polls `/wr/v1/status?event=<id>` (or `/wr/v1/status` without one); takes `qid` from the status body and sends `?q=<qid>` on join / me / redeem / leave. Ticket storage `dt_wr_ticket:<qid>`, BroadcastChannel `dt-wr:<qid>`; the admission key stays `dt_wr_admission` (the checkout reads it) but is cleared when the qid changes.

- [ ] Steps: tests (client builds `?q=` URLs; two qids keep two tickets; status qid switch drops the other queue's ticket in memory only); implement; `pnpm test` waiting-page; commit `GO-API-52`.

### Task 8: Admin, e2e, nginx

**Files:**
- Modify: `apps/admin/src/waitingroom.ts` (list by `?eventId=`, drop "one queue for the site" copy and the "another event is live" block), `infra/compose/nginx.conf` / `infra/local/nginx.conf` (status cache key keeps `$request_uri`: verify only)
- Create: `apps/waiting-page/e2e/per-event.spec.ts`
- Modify: `apps/admin/e2e/event-waiting-room.spec.ts`

- [ ] Steps: e2e — two events E1, E2 each with a live session (maxActive 1); buyer A queues for E1, buyer B for E2, both admitted at once; A's admission on an E2 order → ADMISSION_INVALID; main still works when no event queue is live. Admin: creating a session for E2 while E1's is live succeeds. Run all e2e projects (`admin web waiting`, `pnpm e2e:checkout`, `pnpm e2e:security`, chaos CH-12/16) on `pnpm full:up`; commit `GO-API-53`.

### Task 9: Spec and system docs

- [ ] Update `docs/superpowers/specs/dticket/06-waiting-room.md` (§3, §4.1, §5.3, §7, §7.9: queues per event, Resolve, `q`/`event` params, guard), `docs/system/modules.md`, `flows.md`; commit `GO-API-54 docs`.

### Task 10: Give the place back — leaving the checkout frees it for the next buyer

Why: with maxActive reached the controller calls nobody (§6.3 `ZCARD active ≥ maxActive × 0.9 → step 0`); a buyer who cancels and goes home kept the place until the admission expired (15 min default), so the next numbers waited for nothing.

**Files:**
- Create: `backend/internal/wr/store/lua/release_admission.lua`, route in `backend/internal/wr/httpapi/queue_routes.go` + `queue_service.go`
- Modify: `apps/web/src/checkout.ts`, `apps/web/src/admission.ts`, `apps/web/checkout.html`, `apps/web/src/i18n.ts`
- Test: `backend/internal/wr/httpapi/release_int_test.go`, `backend/internal/guard/*_int_test.go`, `apps/web/test/*`, `apps/web/e2e/buy-flow.spec.ts`

**Interfaces:**
- `POST /wr/v1/release?q=<qid>` (buyer auth, same gate as `me`): when the caller's entry is ADMITTED, atomically ZREM its jti from `active`, set `rv:{jti}` until the admission's exp (and the PG revocation row, reason `RELEASED`), mark the entry `USED_UP` (a later join gives a new number at the back). `204`; idempotent (`204` again when nothing to release).
- Web: the admission is no longer thrown away when an order is created (the guard's holdBudget lets the same admission order again after a cancel). While the tab holds an admission and has no paid order, "Rời khỏi trang mua vé" (button) and the site's own links (logo, Sự kiện, Về danh sách sự kiện) ask: "Rời trang mua vé? Bạn sẽ mất lượt mua và người tiếp theo trong hàng chờ sẽ được vào." → on confirm: release, clear the admission, go. Cancel keeps the buyer on the page.

- [ ] Steps: tests — `TestReleaseFreesPlace` (maxActive 1, A admitted → B's redeem WR_BUSY CHECKOUT_FULL; A releases → B's redeem RESERVED; A's admission on POST /v1/me/orders → ADMISSION_INVALID/revoked; A joins again → a new seq > B's), `TestReleaseIdempotent`; web unit (confirm on leave links only while admitted; cancel keeps the admission; release called once); e2e: two buyers, maxActive 1, A leaves with confirm → B admitted within 3 s. Commit `GO-API-57 feat(wr,web): leaving the checkout gives the place back`.
