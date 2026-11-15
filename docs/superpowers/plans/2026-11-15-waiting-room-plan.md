# Phòng chờ ảo (dticket) — Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Xây phòng chờ ảo chạy được trên máy local theo `06-waiting-room.md`, kèm đủ bản giả lập dịch vụ bên ngoài để chạy end-to-end: vào hàng → được gọi → đổi vé → tạo đơn (giả) qua `AdmissionGuard`.

**Architecture:**
- Monorepo pnpm + Turborepo, bắt đầu chỉ với các phần phòng chờ cần.
- Logic thuần (ticket, bước đẩy, phanh, xáo trộn) nằm trong `packages/wr-core`. Thao tác nguyên tử nằm trong Lua trên Redis. Bản sao bền nằm trong PostgreSQL.
- `apps/queue` là một app NestJS + Fastify với hai vai trò `http` và `controller`.
- `packages/admission-guard` gắn vào `apps/api-stub`. Đây là API giả, đứng thay `api` thật cho đến khi `02` được xây.
- Dịch vụ bên ngoài đều đặt sau interface, có bản `mock` cho local.

**Tech Stack:** Node 24, pnpm 10, TypeScript 5 strict (ESM), NestJS 11 + `@nestjs/platform-fastify`, ioredis 5, `pg` 8, Prisma 6 (chỉ schema và migration), `jose` 5, zod 3, Vitest 3 + fast-check + Testcontainers, Vite 6 (trang chờ), Playwright, k6, Docker Compose (Postgres 16, Redis 7, nginx làm CDN giả).

**Spec:** `docs/superpowers/specs/dticket/06-waiting-room.md` (đọc kèm spec nền `docs/superpowers/specs/2026-11-15-dticket-design.md`). Section `§x` trong plan là section của spec 06, trừ khi ghi khác.

## Global Constraints

- Node `>=24`, pnpm `10.x` (bật qua `corepack`), TypeScript `strict: true`, ESM (`"type": "module"`).
- `queueId` cố định `"main"`. Prefix Redis `wr:main:`. Mọi thời gian trong Lua lấy từ `redis.call('TIME')`, không lấy giờ của task.
- Mặc định tham số theo §4.1 và §11.1: `rate=70`, `burst=rate*2`, `maxActive=rate*300`, `holdRate=150`, `holdBudget=6` (cách nhau ≥ 3 s), `admissionTtl=900`, `redeemWindow=600`, `prequeueAt = opensAt − 15 phút`.
- Mã lỗi đúng tên ở §7.8. Định dạng lỗi `{ "error": { "code", "message", "details" } }` (spec nền §6).
- Tiền không xuất hiện trong phòng chờ. Timezone hiển thị là `Asia/Ho_Chi_Minh`.
- Không gọi mạng ra ngoài khi `*_MODE=mock`. Không có secret thật trong repo; khoá dev sinh bằng `pnpm keys:dev` vào `.env.local` (đã gitignore).
- Commit message theo skill `commit-message`: `WR-<n> type(scope): mô tả`. `WR-<n>` là số task.

## Bản đồ giả lập dịch vụ bên ngoài

| Dịch vụ thật | Interface | Bản mock (local) | Bản thật (để sau) |
|---|---|---|---|
| Identity (`04`): access token, thông tin khách | `AccessTokenVerifier`, `CustomerDirectory` | `tools/mock-identity`: JWKS + `POST /dev/token {customerId, phoneVerified, blocked}` cấp JWT EdDSA có claim `phone_verified`, `blocked`. `CustomerDirectory` mock đọc từ claim | JWKS của `identity`, bảng `customer` |
| Cloudflare Turnstile | `TurnstileVerifier` | token `"pass"` → hợp lệ, mọi giá trị khác → không | `siteverify` |
| CloudFront + Origin Shield | — | nginx `proxy_cache` tuân `s-maxage`, `stale-while-revalidate`, `stale-if-error`, `proxy_cache_lock on` | CloudFront |
| CloudWatch/OTel (metric sức khoẻ §6.4) | `MetricsProvider` | `DevMetrics`: giá trị đặt qua `POST /internal/dev/health` | CloudWatch |
| ElastiCache event qua SNS | `RedisEventSink` | `POST /internal/redis-events` nhận body dạng SNS. Script `pnpm dev:failover` | SNS subscription |
| Outbox `order.paid` của `02` | `OrderEventSource` | poll bảng `outbox` (dùng chung schema). Script `pnpm dev:order-paid <customerId>` | outbox relay thật |
| `api` thật (`02` `POST /v1/me/orders`) | — | `apps/api-stub`: endpoint trả đơn giả `201`, đã gắn `AdmissionGuard` + van 2 | `api` của `02` |
| Admin auth (staff + 2FA) | `StaffAuth` | header `X-Dev-Staff: <uuid>` khi `STAFF_AUTH_MODE=mock` | staff JWT + step-up |

**Lệch spec có chủ đích (ghi lại để chuyển sau):** route admin §7.7 tạm nằm trong `apps/queue` dưới `/admin/v1/waiting-room/*` thay vì trên `api`. Logic nằm trong `AdminService` để chuyển nguyên module sang `api` sau này.

## Review Focus

1. **Client lệch đồng hồ:** máy khách chậm hoặc nhanh vài phút vẫn phải hiện đúng đếm ngược tới `opensAt` và đúng thời gian chờ. Trang chờ tính theo `serverNow` suy ra từ `updatedAt` của `/status`, không dùng `Date.now()` trần. Test ở Task 12.
2. **Ticket của session cũ:** khách mang ticket `ep` cũ vào session mới phải được coi là người mới (số mới), không lỗi 500 và không giữ số cũ. Test ở Task 8.
3. **Sửa lịch khi session đã chạy:** đổi `opensAt`/`prequeueAt` sau khi đã `PREQUEUE` bị từ chối `409`, không làm hỏng trạng thái. Test ở Task 10.
4. **Không có session:** `/status` khi không có session trả `200 {state:"OFF"}` kèm header cache. Trang chờ chuyển thẳng về `return`. Test ở Task 8 và 12.
5. **Session dài:** `e:{cid}` không được hết TTL giữa session khi `closesAt = null`. TTL 24 giờ, gia hạn mỗi lần ghi. Test ở Task 4.

---

## Cấu trúc file

```
package.json · pnpm-workspace.yaml · turbo.json · tsconfig.base.json · .nvmrc · .gitignore · .env.example
docker-compose.yml · infra/local/nginx.conf
packages/config/            tsconfig, eslint dùng chung
packages/db/                prisma/schema.prisma, migrations/, src/index.ts (export DATABASE_URL helpers)
packages/wr-core/           logic thuần §5.1, §6.3, §6.4, §6.2(shuffle), §7.3(retryAfter)
  src/types.ts ticket.ts stepper.ts brake.ts shuffle.ts retry.ts errors.ts index.ts
packages/admission-guard/   §7.9: state resolver, verifier, van 2 (theo người + chung)
  src/state.ts verify.ts valve.ts guard.ts lua/*.lua index.ts
packages/testkit/           helper Testcontainers (startPg, startRedis, migrate), factory session/token
apps/queue/
  src/main.ts config.ts
  src/redis/{client.ts, store.ts, lua/*.lua}
  src/pg/{pool.ts, repo.ts, ticket-writer.ts}
  src/keys/{ticket-keyring.ts, admission-signer.ts}
  src/adapters/{access-token.ts, customer-directory.ts, turnstile.ts, metrics.ts, order-events.ts, redis-events.ts, staff-auth.ts}
  src/http/{http.module.ts, queue.routes.ts, status.routes.ts, admin.routes.ts, internal.routes.ts, error-filter.ts}
  src/controller/{controller.module.ts, leader.ts, tick.ts, opening.ts, recovery.ts, status-builder.ts, order-consumer.ts}
  src/admin/admin.service.ts
  test/**
apps/api-stub/              Fastify tối giản: POST /v1/me/orders (gắn guard)
apps/waiting-page/          Vite vanilla TS: src/{main.ts, queue-client.ts, clock.ts, tabs.ts, ui.ts}, e2e/*.spec.ts
tools/mock-identity/        Fastify: JWKS, /dev/token
tools/dev/                  keys-dev.ts, failover.ts, order-paid.ts, seed-session.ts
tools/loadtest/wr/          k6 scripts §12.2
```

---

### Task 1: Monorepo, Docker Compose, khung test

**Files:**
- Create: `package.json`, `pnpm-workspace.yaml`, `turbo.json`, `tsconfig.base.json`, `.nvmrc` (`24`), `.gitignore`, `.env.example`, `docker-compose.yml`, `infra/local/nginx.conf`, `packages/config/*`, `packages/testkit/src/{pg.ts,redis.ts,index.ts}`, `packages/testkit/test/smoke.test.ts`

**Interfaces:**
- Produces: `startPg(): Promise<{url: string; stop(): Promise<void>}>`, `startRedis(): Promise<{url: string; stop(): Promise<void>}>` trong `@dticket/testkit`.
- Root scripts: `dev`, `build`, `test`, `test:unit`, `test:int`, `lint`, `typecheck`, `db:migrate`, `keys:dev`, `dev:failover`, `dev:order-paid`, `dev:seed-session`, `e2e`, `load`.

- [ ] **Step 1:** `git init`, `corepack enable && corepack prepare pnpm@10 --activate`. Thêm `.gitignore` (`node_modules`, `dist`, `.env.local`, `.turbo`, `coverage`, `playwright-report`).
- [ ] **Step 2: Viết test smoke** `packages/testkit/test/smoke.test.ts`:
```ts
it('starts postgres and redis containers', async () => {
  const pg = await startPg(); const r = await startRedis();
  expect(pg.url).toMatch(/^postgres(ql)?:\/\//); expect(r.url).toMatch(/^redis:\/\//);
  await pg.stop(); await r.stop();
}, 120_000);
```
- [ ] **Step 3:** Chạy `pnpm -F @dticket/testkit test`. Kỳ vọng: FAIL (`startPg` chưa có).
- [ ] **Step 4:** Implement bằng `@testcontainers/postgresql` (`postgres:16-alpine`) và `@testcontainers/redis` (`redis:7-alpine`, `--maxmemory-policy noeviction`).
- [ ] **Step 5:** Chạy lại. Kỳ vọng: PASS.
- [ ] **Step 6:** `docker-compose.yml`:
  - `postgres:16-alpine` (5432), `redis:7-alpine` noeviction (6379).
  - `nginx:1.27-alpine` (8080) với `nginx.conf`: proxy `/wr/v1/status` sang `queue-http`, `proxy_cache_valid` theo header, `proxy_cache_use_stale error timeout updating`, `proxy_cache_background_update on`, `proxy_cache_lock on`; các route `/wr/v1/*` khác đi thẳng; `/` phục vụ `apps/waiting-page/dist`.
  - Kiểm `docker compose up -d postgres redis` rồi `docker compose ps` thấy `healthy`.
- [ ] **Step 7:** Commit `WR-1 chore(repo): monorepo skeleton, compose, testkit`.

---

### Task 2: Schema PostgreSQL

**Files:**
- Create: `packages/db/prisma/schema.prisma`, `packages/db/prisma/migrations/0001_waiting_room/migration.sql`, `packages/db/src/index.ts`, `packages/db/test/schema.test.ts`

**Interfaces:**
- Consumes: `startPg` (Task 1).
- Produces:
  - Các bảng §5.4: `waiting_room_session`, `waiting_room_ticket`, `waiting_room_admission`, `waiting_room_revocation`, `waiting_room_serving_log`, `waiting_room_open_batch`, `waiting_room_flag`.
  - Thêm: `outbox(id uuid pk, aggregate text, type text, payload jsonb, created_at timestamptz default now())`, `waiting_room_outbox_cursor(consumer text pk, last_id uuid, last_created_at timestamptz)`, `audit_log(id uuid pk, actor uuid, action text, target text, details jsonb, created_at)`.
  - `staff_user` **chưa tồn tại**: cột `created_by`/`by_staff` để `uuid NOT NULL`, không FK. Ghi `-- FK tới staff_user khi có identity`.
  - `migrate(url: string): Promise<void>` (chạy `prisma migrate deploy`).

- [ ] **Step 1: Viết test** `schema.test.ts`:
```ts
it('enforces one live session per queue', async () => {
  await insertSession(db, { state: 'PREQUEUE', epoch: 1 });
  await expect(insertSession(db, { state: 'SCHEDULED', epoch: 2 })).rejects.toThrow(/wrs_one_live/);
  await db.query(`UPDATE waiting_room_session SET state='ENDED' WHERE epoch=1`);
  await expect(insertSession(db, { state: 'SCHEDULED', epoch: 2 })).resolves.toBeDefined();
});
it('rejects rate outside 1..2000', ...)            // CHECK
it('admission unique per (session, customer, seq)', ...)
```
- [ ] **Step 2:** Chạy `pnpm -F @dticket/db test`. Kỳ vọng FAIL.
- [ ] **Step 3:** Viết `migration.sql` đúng DDL §5.4 (cùng index `wrs_one_live`, `wrt_session_seq`). `schema.prisma` khai báo model tương ứng (dùng `@@map`). `burst`/`max_active` cho phép NULL.
- [ ] **Step 4:** Chạy lại. Kỳ vọng PASS.
- [ ] **Step 5:** Commit `WR-2 feat(db): waiting room schema`.

---

### Task 3: `wr-core`, logic thuần

**Files:**
- Create: `packages/wr-core/src/{types.ts,errors.ts,ticket.ts,stepper.ts,brake.ts,shuffle.ts,retry.ts,index.ts}`, `packages/wr-core/test/{ticket,stepper,brake,shuffle,retry}.test.ts`

**Interfaces:**
- Produces (export từ `@dticket/wr-core`):
```ts
type WrState = 'OFF'|'PREQUEUE'|'OPENING'|'ACTIVE'|'PAUSED'|'DRAINING'|'RECOVERING';
type SessionState = 'SCHEDULED'|'PREQUEUE'|'OPENING'|'ACTIVE'|'PAUSED'|'DRAINING'|'RECOVERING'|'ENDED';
type EntryStatus = 'PRE'|'WAITING'|'ADMITTED'|'USED_UP'|'ABANDONED'|'EXPIRED'|'REVOKED';
function toWrState(s: SessionState): WrState;            // SCHEDULED|ENDED → 'OFF'
type WrErrorCode = 'WR_OFF'|'WR_CLOSED'|'WR_RECOVERING'|'WR_PAUSED'|'WR_NOT_YET'|'WR_TICKET_STALE'
  |'WR_TICKET_EXPIRED'|'WR_TICKET_INVALID'|'WR_REVOKED'|'WR_BUSY'|'BOT_CHECK_FAILED'
  |'PHONE_NOT_VERIFIED'|'ACCOUNT_BLOCKED'|'RATE_LIMITED'|'ADMISSION_REQUIRED'|'ADMISSION_INVALID'
  |'ADMISSION_EXPIRED'|'HOLD_BUDGET_EXCEEDED'|'INVENTORY_BUSY';
class WrError extends Error { constructor(code: WrErrorCode, details?: object); code; httpStatus; details }
const HTTP_STATUS: Record<WrErrorCode, number>;          // đúng §7.8

interface TicketPayload { v: 1; kid: string; qid: string; ep: number; cid: string; seq: number | null; iat: number }
interface TicketKeyring { activeKid: string; keys: Record<string, Buffer>; compromised: Set<string> }
function signTicket(p: TicketPayload, ring: TicketKeyring): string;
function verifyTicket(token: string, ring: TicketKeyring): TicketPayload;    // throws WR_TICKET_INVALID

interface StepInput { rate: number; brakeFactor: number; redeemRatio: number; backlog: number;
  active: number; maxActive: number; issued: number; serving: number }
function computeStep(i: StepInput): number;                                   // §6.3
function computeRedeemRatio(redeems: number, called: number, sinceOpenSec: number): number; // §6.3, kẹp [0.2,1], <60s → 0.8
function computeBacklog(called60: number, redeems60: number, ratio: number): number;

interface Health { holdP95Ms: number; pgCpu: number; api5xxPct: number; ts: number }
interface BrakeState { factor: number; lastChangeMs: number; zeroSinceMs: number | null; okSinceMs: number | null }
function nextBrake(prev: BrakeState, h: Health | null, nowMs: number): BrakeState; // §6.4

function seededShuffle<T>(items: readonly T[], seed: Buffer): T[];           // ChaCha20 keystream + Fisher–Yates
function retryAfterMs(backlog: number, effRate: number, rand: () => number): number; // §7.3
```

- [ ] **Step 1: Viết test.**
```ts
// ticket.test.ts
it('round-trips and rejects tampered seq', () => {
  const t = signTicket({ v:1, kid:'k1', qid:'main', ep:7, cid:'c1', seq:10, iat:1 }, ring);
  expect(verifyTicket(t, ring).seq).toBe(10);
  const [p, s] = t.split('.'); const forged = b64(JSON.stringify({...JSON.parse(unb64(p)), seq: 1})) + '.' + s;
  expect(() => verifyTicket(forged, ring)).toThrow(expect.objectContaining({ code: 'WR_TICKET_INVALID' }));
});
it('rejects ticket signed by compromised kid', ...);
it('accepts ticket signed by non-active but known kid', ...);
// stepper.test.ts (fast-check)
it('step is 0 when backlog > effRate*10', ...); it('step is 0 when active >= 0.9*maxActive', ...);
it('step is 0 when effRate == 0', ...);
it('never advances past issued', () => fc.assert(fc.property(arbStepInput, i => i.serving + computeStep(i) <= i.issued && computeStep(i) >= 0)));
it('step = ceil(effRate/ratio) in the normal case', () => expect(computeStep({rate:70,brakeFactor:1,redeemRatio:0.5,backlog:0,active:0,maxActive:21000,issued:1e6,serving:0})).toBe(140));
it('redeemRatio clamps to [0.2,1] and is 0.8 during first 60s', ...);
// brake.test.ts
it('drops to 0 when api5xx > 2%', ...); it('×0.7 floored at 0.2 on hold p95 > 500 or pgCpu > 75', ...);
it('recovers +0.1 per 30s up to 1.0', ...);
it('after 0, stays 0 until 5xx < 1% for 60s, then restarts at 0.2', ...);
it('holds factor when health is older than 30s', ...);
// shuffle.test.ts
it('same seed → same permutation; different seed → different', ...);
it('is a permutation', ...); it('is close to uniform (chi-square p > 0.01 over 20k runs of 5 items)', ...);
// retry.test.ts
it('clamps to [500,5000]±30% and handles effRate=0', ...);
```
- [ ] **Step 2:** `pnpm -F @dticket/wr-core test`. Kỳ vọng FAIL.
- [ ] **Step 3:** Implement từng file theo signature. Một số điểm chi tiết:
  - `ticket`: `base64url(JSON)` + `.` + `base64url(HMAC-SHA256)`, so chữ ký bằng `timingSafeEqual`.
  - `shuffle`: keystream từ `createCipheriv('chacha20', seed(32B), iv=0(16B))` mã hoá buffer 0; số nguyên đều bằng rejection sampling trên `uint32`.
  - `nextBrake`: đúng bảng §6.4. Sau khi về 0, chỉ phục hồi khi `api5xxPct < 1` liên tục ≥ 60 s.
- [ ] **Step 4:** Chạy lại. Kỳ vọng PASS.
- [ ] **Step 5:** Commit `WR-3 feat(wr-core): ticket, stepper, brake, shuffle`.

---

### Task 4: Redis store và Lua (`join`, `redeem`, `leave`, bucket, leader)

**Files:**
- Create: `apps/queue/src/redis/{client.ts,store.ts,keys.ts}`, `apps/queue/src/redis/lua/{join.lua,redeem.lua,leave.lua,leader.lua,seal_prequeue.lua,advance.lua}`, `apps/queue/test/redis/{join,redeem,leave,leader}.int.test.ts`

**Interfaces:**
- Consumes: `@dticket/wr-core` types; `startRedis`.
- Produces:
```ts
interface Entry { seq: number | null; status: EntryStatus; firstTryAt: number | null;
  jti: string | null; admExp: number | null; admJwt: string | null; holdsUsed: number }
type JoinOutcome =
  | { kind: 'REVOKED' } | { kind: 'ADMITTED'; entry: Entry } | { kind: 'EXISTING'; entry: Entry }
  | { kind: 'NEED_PG_RESTORE' }                               // nhánh 4: e thiếu + có ticketSeq
  | { kind: 'NEW'; entry: Entry } | { kind: 'CEILING_REACHED' } | { kind: 'STATE'; state: WrState };
type RedeemOutcome =
  | { kind: 'ADMITTED_EXISTING'; admJwt: string } | { kind: 'RESERVED'; jti: string; exp: number }
  | { kind: 'ERROR'; code: WrErrorCode; details?: object };
class WrStore {
  constructor(redis: Redis, qid = 'main');
  readCfg(): Promise<WrCfg | null>;                    // null = cfg thiếu (Redis mất dữ liệu)
  writeCfg(cfg: WrCfg, leaderId: string): Promise<boolean>;
  join(cid: string, ticketSeq: number | null): Promise<JoinOutcome>;          // §7.2 bước 5, đúng thứ tự nhánh
  restoreEntry(cid: string, e: Entry): Promise<void>;                          // dùng sau NEED_PG_RESTORE
  redeem(cid: string, ticketSeq: number, jti: string): Promise<RedeemOutcome>; // §7.3 bước 1–12
  commitAdmission(cid: string, jti: string, admJwt: string): Promise<void>;
  rollbackAdmission(cid: string, jti: string): Promise<void>;
  leave(cid: string): Promise<void>;                                            // §7.5
  getEntry(cid: string): Promise<Entry | null>;
  acquireLeader(id: string, ttlMs: number): Promise<boolean>; renewLeader(id: string, ttlMs: number): Promise<boolean>;
  advance(leaderId: string, step: number, dtMs: number, counting: boolean): Promise<{ serving: number; activeClock: number }>;
  sealPrequeue(leaderId: string): Promise<{ base: number; size: number } | null>; // §6.2 bước 1
  statsWindow(fromSec: number, toSec: number): Promise<Record<'joins'|'called'|'redeems'|'redeem429'|'abandons'|'holds'|'hold429', number>>;
}
interface WrCfg { state: WrState; sessionId: string; epoch: number; gen: number; version: number;
  rate: number; burst: number; maxActive: number; holdRate: number; holdBudget: number;
  admissionTtlS: number; redeemWindowS: number; brakeFactor: number; hardPause: boolean;
  requirePhoneVerified: boolean; turnstileMode: 'managed'|'strict'; messageVi: string|null; messageEn: string|null;
  opensAt: number; prequeueAt: number; closesAt: number|null }
```
- Mọi key theo §5.3. `e:{cid}` là HASH, TTL 86.400 s, gia hạn mỗi lần ghi. `rv:{jti}` và `rvc:{cid}` là STRING có TTL.

- [ ] **Step 1: Viết test** (Redis thật):
```ts
it('W3: 1000 concurrent joins for same cid yield one seq', async () => {
  await setCfg({ state: 'ACTIVE' });
  const r = await Promise.all(Array.from({length:1000}, () => store.join('c1', null)));
  expect(new Set(r.map(x => (x as any).entry.seq)).size).toBe(1);
});
it('W4a: leave then join with old ticket → new, larger seq', async () => {
  const a = await store.join('c1', null); await store.join('c2', null); await store.leave('c1');
  const b = await store.join('c1', seqOf(a));
  expect(b.kind).toBe('NEW'); expect(seqOf(b)).toBeGreaterThan(seqOf(a));
});
it('W4b: revoked cid cannot rejoin', ...);           // set rvc:c1 → REVOKED
it('W4c: expired user rejoins and can redeem new ticket (firstTryAt cleared)', ...);
it('join in PREQUEUE → PRE with seq null, SADD pre', ...);
it('join when e missing and ticketSeq given → NEED_PG_RESTORE', ...);
it('join returns CEILING_REACHED when issued >= ceiling', ...);
it('W5: redeem with stale ticket seq → WR_TICKET_STALE with details.ticket seq', ...);
it('redeem order: revoked > admitted-existing > used/abandoned/expired > null seq > stale > not yet > paused > expired-window', ...);
it('W8: bucket allows <= burst + rate*t under 5000 concurrent redeems', ...);
it('W9: hard pause does not consume redeemWindow (activeClock frozen)', async () => {
  // gọi số 10, tiến activeClock 100s, dừng đếm 1200s (counting=false), tiến thêm 100s → redeem OK
});
it('429 retries never expire once first try is inside window', ...);
it('redeem idempotent: second call returns same admJwt after commitAdmission', ...);
it('Review#5: e:{cid} TTL is refreshed on write and >= 23h', ...);
it('leader: only holder can renew; advance with wrong leaderId is rejected', ...);
```
- [ ] **Step 2:** `pnpm -F @dticket/queue test:int -- redis`. Kỳ vọng FAIL.
- [ ] **Step 3:** Viết Lua theo đúng bảng nhánh ở §7.2 bước 5 và §7.3. Một số điểm chi tiết:
  - Đăng ký script bằng `redis.defineCommand`.
  - `redeem.lua` gồm bước 8: tìm `calledClock` bằng `ZRANGEBYSCORE passed seq +inf LIMIT 0 1 WITHSCORES` trên member `activeClock`.
  - Token bucket van 1 nằm trong `redeem.lua`, refill theo `rate × brakeFactor` đọc từ `cfg`.
  - `advance.lua` kiểm leader id, tăng `activeClock` khi `counting = true`, `INCRBY serving step` (kẹp ≤ `issued`), `ZADD passed`, `HINCRBY stats:{sec} called step`.
  - `seal_prequeue.lua` làm đúng §6.2 bước 1 trong một script, idempotent: nếu đang `OPENING` và `pre:snap` tồn tại thì trả `null`.
- [ ] **Step 4:** Chạy lại. Kỳ vọng PASS.
- [ ] **Step 5:** Commit `WR-4 feat(queue): redis store and lua scripts`.

---

### Task 5: Repo PostgreSQL và ghi bền

**Files:**
- Create: `apps/queue/src/pg/{pool.ts,repo.ts,ticket-writer.ts}`, `apps/queue/test/pg/{repo,ticket-writer}.int.test.ts`

**Interfaces:**
- Consumes: schema (Task 2), `Entry` (Task 4).
- Produces:
```ts
class WrRepo {
  constructor(pool: Pool);
  liveSession(qid?: string): Promise<SessionRow | null>;                  // state <> 'ENDED'
  updateSessionState(id: string, state: SessionState): Promise<void>;
  raiseCeiling(sessionId: string, newCeiling: number): Promise<void>;     // chỉ tăng: GREATEST
  insertAdmission(a: AdmissionRow): Promise<void>;                        // đồng bộ
  revoke(sessionId: string, customerIds: string[], reason: string, by: string): Promise<void>;
  revokedCustomers(sessionId: string): Promise<Set<string>>;
  activeAdmissions(sessionId: string, now: Date): Promise<AdmissionRow[]>;
  syncHoldsUsed(rows: {jti: string; holdsUsed: number}[]): Promise<void>;
  markReleased(jti: string): Promise<void>;
  appendServingLog(r: { sessionId: string; activeClockMs: number; serving: number; issued: number }): Promise<void>;
  servingLog(sessionId: string, sinceClockMs: number): Promise<{activeClockMs: number; serving: number}[]>;
  latestServing(sessionId: string): Promise<{serving: number; issued: number; activeClockMs: number} | null>;
  ticket(sessionId: string, cid: string): Promise<TicketRow | null>;
  ticketsForRestore(sessionId: string): AsyncIterable<TicketRow[]>;      // lô 5.000
  upsertTicketsSync(sessionId: string, rows: TicketRow[]): Promise<void>; // unnest + ON CONFLICT
  openBatch(sessionId: string): Promise<OpenBatchRow | null>;
  reserveOpenBatch(r: OpenBatchRow): Promise<OpenBatchRow>;               // ON CONFLICT DO NOTHING RETURNING, rồi SELECT
  markOpenBatchAssigned(sessionId: string, batchNo: number): Promise<void>;
  audit(actor: string, action: string, target: string, details: object): Promise<void>;
}
class TicketWriter {                    // batch 1 s; giữ trong bộ nhớ khi PG lỗi; flush lại theo thứ tự
  constructor(repo: WrRepo, opts?: { intervalMs?: number; maxBuffer?: number });
  enqueue(sessionId: string, row: TicketRow): void;   // gộp theo (session, cid), giữ bản mới nhất
  flush(): Promise<void>; start(): void; stop(): Promise<void>;
  lagMs(): number;
}
```

- [ ] **Step 1: Viết test:**
```ts
it('raiseCeiling never decreases', ...);
it('upsertTicketsSync is idempotent and keeps latest status', ...);
it('reserveOpenBatch twice returns the same base/seed', ...);
it('TicketWriter keeps rows while PG is down and flushes them after it returns', async () => {
  // dừng container PG → enqueue 100 → lagMs tăng → start lại PG → flush → đủ 100 dòng
});
it('TicketWriter coalesces multiple updates for same cid to the latest', ...);
```
- [ ] **Step 2:** Chạy. Kỳ vọng FAIL.
- [ ] **Step 3:** Implement bằng `pg.Pool`. Upsert dùng `INSERT … SELECT * FROM unnest($1::uuid[], …) ON CONFLICT (session_id, customer_id) DO UPDATE`.
- [ ] **Step 4:** Chạy lại. Kỳ vọng PASS.
- [ ] **Step 5:** Commit `WR-5 feat(queue): postgres repo and ticket writer`.

---

### Task 6: Khoá ký và adapter giả lập

**Files:**
- Create: `apps/queue/src/keys/{ticket-keyring.ts,admission-signer.ts}`, `apps/queue/src/adapters/{access-token.ts,customer-directory.ts,turnstile.ts,metrics.ts,staff-auth.ts}`, `tools/mock-identity/src/main.ts`, `tools/dev/keys-dev.ts`, các test tương ứng trong `apps/queue/test/adapters/`

**Interfaces:**
- Produces:
```ts
interface AdmissionClaims { sub: string; qid: 'main'; ep: number; jti: string; seq: number; iat: number; nbf: number; exp: number }
class AdmissionSigner { constructor(keys: { kid: string; privateJwk: JWK }[], activeKid: string);
  sign(c: AdmissionClaims): Promise<string>; jwks(): { keys: JWK[] } }          // EdDSA, iss 'dticket-wr', aud 'dticket-api'
interface AccessTokenVerifier { verify(bearer: string): Promise<{ customerId: string; claims: Record<string, unknown> }> } // throws 401
interface CustomerDirectory { get(customerId: string, claims: Record<string, unknown>): Promise<{ phoneVerified: boolean; blocked: boolean }> }
interface TurnstileVerifier { verify(token: string | undefined, action: 'wr-join'|'wr-redeem', ip: string): Promise<boolean> }
interface MetricsProvider { read(): Promise<Health | null> }
interface StaffAuth { verify(req: FastifyRequest): Promise<{ staffId: string }> }  // throws 401/403
function loadTicketKeyring(env): TicketKeyring;
```
- Có bản mock và bản thật, chọn qua env `IDENTITY_MODE`, `TURNSTILE_MODE`, `METRICS_MODE`, `STAFF_AUTH_MODE` (`mock` | `real`). Ở task này bản thật của `TurnstileVerifier` (siteverify) được viết. Bản thật của metric và staff để `throw new Error('not implemented')`, kèm TODO trỏ `05` §7 và `04`.
- `tools/mock-identity` (port 4010):
  - `GET /.well-known/jwks.json`.
  - `POST /dev/token {customerId?, phoneVerified=true, blocked=false}` → `{ accessToken }`, JWT EdDSA 15 phút, `sub = customerId` hoặc UUIDv7 mới.
- `pnpm keys:dev` sinh ba bộ khoá vào `.env.local`: HMAC ticket (2 `kid`), Ed25519 admission, Ed25519 mock-identity.

- [ ] **Step 1: Viết test:**
```ts
it('admission token verifies with published JWKS and has iss/aud/exp', ...);
it('mock turnstile: "pass" → true, anything else → false; real mode never used in tests', ...);
it('mock identity token verifies via JWKS URL; expired token → 401', ...);
it('mock customer directory reads phone_verified/blocked claims', ...);
```
- [ ] **Step 2–4:** FAIL, rồi implement (dùng `jose`: `generateKeyPair('EdDSA')`, `createRemoteJWKSet`), rồi PASS.
- [ ] **Step 5:** Commit `WR-6 feat(queue): keys and mock adapters`.

---

### Task 7: Controller (leader, nhịp, chuyển trạng thái, trần số, status, phanh)

**Files:**
- Create: `apps/queue/src/controller/{controller.module.ts,leader.ts,tick.ts,status-builder.ts}`, `apps/queue/test/controller/{tick,leader,status}.int.test.ts`

**Interfaces:**
- Consumes: `WrStore`, `WrRepo`, `computeStep`, `computeRedeemRatio`, `computeBacklog`, `nextBrake`, `MetricsProvider`.
- Produces:
```ts
class Controller {
  constructor(deps: { store: WrStore; repo: WrRepo; metrics: MetricsProvider; opening: OpeningJob;
    recovery: RecoveryJob; clock?: () => number; id?: string });
  start(): void; stop(): Promise<void>;
  tickOnce(): Promise<TickReport>;      // để test gọi trực tiếp
}
interface TickReport { leader: boolean; state: WrState; step: number; serving: number; issued: number;
  brakeFactor: number; transitioned?: [WrState, WrState] }
function buildStatus(cfg: WrCfg, s: { serving: number; issued: number; advancePerSec: number },
  events: EventAvailability[], now: number): StatusJson;           // đúng shape §7.1
interface EventAvailabilitySource { list(): Promise<EventAvailability[]> }   // mock: đọc JSON file `tools/dev/events.json`
```
- Mỗi 5 nhịp: đọc `holdsUsed` của các admission đang có trong `active` và gọi `repo.syncHoldsUsed` (§9.1). Nếu `TicketWriter.lagMs() > 30.000` hoặc ghi PG lỗi liên tục 30 s → tự đặt `hardPause` và ghi audit (§9.2).
- Nhịp chạy đúng 11 bước §6.1. Giữ trần theo §5.5 (`ceiling ≥ issued + 50.000`, nâng khi dưới 25.000, ghi PG trước). Chuyển trạng thái theo giờ: `SCHEDULED→PREQUEUE`, `PREQUEUE→OPENING` (gọi `opening.run()` không chờ), `ACTIVE→DRAINING` (`closesAt`), `DRAINING→ENDED`.

- [ ] **Step 1: Viết test** (đồng hồ giả, gọi `tickOnce` thủ công):
```ts
it('transitions SCHEDULED→PREQUEUE at prequeueAt and triggers opening at opensAt', ...);
it('advances serving by computeStep and records passed + serving_log', ...);
it('does not advance in PAUSED; activeClock frozen in hardPause', ...);
it('DRAINING→ENDED when serving>=issued and active empty', ...);
it('raises ceiling in PG before Redis when headroom < 25000', async () => {
  // spy thứ tự gọi: repo.raiseCeiling trước store.setCeiling
});
it('brake: api5xx 3% → brakeFactor 0 and step 0', ...);
it('syncs holdsUsed to PG every 5 ticks', ...);
it('PG unwritable for 30s → hardPause set automatically and audited', ...);
it('W15: killing leader → second controller takes over within 3s; non-leader advance rejected', ...);
it('status JSON matches §7.1 shape incl. gen, and OFF when no session (Review#4)', ...);
```
- [ ] **Step 2–4:** FAIL, rồi implement, rồi PASS.
- [ ] **Step 5:** Commit `WR-7 feat(queue): controller tick loop`.

---

### Task 8: Mở cửa (§6.2) và khôi phục (§9.1)

**Files:**
- Create: `apps/queue/src/controller/{opening.ts,recovery.ts}`, `apps/queue/src/adapters/redis-events.ts`, `apps/queue/test/controller/{opening,recovery}.int.test.ts`

**Interfaces:**
- Consumes: `WrStore.sealPrequeue`, `WrRepo.reserveOpenBatch/upsertTicketsSync/markOpenBatchAssigned/...`, `seededShuffle`.
- Produces:
```ts
class OpeningJob { run(): Promise<void> }               // giữ openLock, chạy lại được
class RecoveryJob { needed(): Promise<boolean>; run(reason: 'BOOT_MISSING'|'ISSUED_REGRESSED'|'FAILOVER_EVENT'): Promise<void> }
interface RedisEventSink { onEvent(e: { type: 'FAILOVER'|'REBOOT'; at: number }): void }  // mock: POST /internal/redis-events
```
- `RecoveryJob.run` làm đúng ba bước §9.1, theo thứ tự.

- [ ] **Step 1: Viết test:**
```ts
it('W6: pre users all get smaller seqs than users who joined during OPENING; ≈uniform (chi-square)', ...);
it('W7: crash after seal / mid-batch / before ACTIVE → rerun gives identical cid→seq, no gaps or dupes', async () => {
  // inject throw ở từng điểm qua hook test; chạy lại run(); so map với lần chạy không lỗi cùng seed
});
it('OPENING persists all assignments to PG before state becomes ACTIVE and gen increments', ...);
it('W11: FLUSHALL in PREQUEUE/OPENING/ACTIVE → recovery: nobody loses seq; new seqs > all old; no duplicate admissions; revoked stays revoked; redeemWindow correct', ...);
it('W12: failover event without key loss → reconcile; customer with fresh admission is not admitted twice', ...);
it('Review#2: ticket from older epoch is treated as new user (new seq), not restored', ...);
```
- [ ] **Step 2–4:** FAIL, rồi implement, rồi PASS.
- [ ] **Step 5:** Commit `WR-8 feat(queue): crash-safe opening and recovery`.

---

### Task 9: HTTP API của hàng đợi

**Files:**
- Create: `apps/queue/src/main.ts`, `apps/queue/src/config.ts`, `apps/queue/src/http/{http.module.ts,queue.routes.ts,status.routes.ts,internal.routes.ts,error-filter.ts}`, `apps/queue/test/http/*.test.ts`

**Interfaces:**
- Consumes: Task 4–8.
- Produces, các route:
  - `GET /wr/v1/status`, có header cache đúng §7.1.
  - `GET /wr/v1/.well-known/jwks.json`.
  - `POST /wr/v1/join`, `POST /wr/v1/redeem`, `GET /wr/v1/me`, `DELETE /wr/v1/me`.
  - `POST /internal/dev/health`, `POST /internal/redis-events`. Chỉ bật khi `NODE_ENV !== 'production'`, trừ `redis-events` (bảo vệ bằng token `INTERNAL_TOKEN`).
- `main.ts`: `WR_ROLE=http|controller` chọn module để khởi động. `config.ts`: zod parse env, thiếu biến thì thoát.

- [ ] **Step 1: Viết test** (Fastify `inject`, Redis và PG thật):
```ts
it('any route returns 503 WR_RECOVERING when cfg is missing (never WR_OFF)', ...);
it('join requires turnstile unless valid existingTicket; PHONE_NOT_VERIFIED; ACCOUNT_BLOCKED; 5/min/account RATE_LIMITED', ...);
it('join in ACTIVE returns signed ticket whose seq equals entry.seq', ...);
it('redeem success inserts admission row synchronously before responding; on PG failure → 503 and Redis rolled back', ...);
it('redeem twice → same token; cookie dt_wr Path=/v1 httpOnly', ...);
it('me restores from PG when e:{cid} missing', ...);
it('status has Cache-Control: public, s-maxage=1, stale-while-revalidate=2, stale-if-error=300', ...);
it('errors follow {error:{code,message,details}} with §7.8 status codes', ...);
```
- [ ] **Step 2–4:** FAIL, rồi implement (NestJS + `FastifyAdapter`, rate limit bằng Redis `INCR` có TTL), rồi PASS.
- [ ] **Step 5:** Chạy local `pnpm dev` (compose + mock-identity + queue http + controller). Kiểm bằng tay: `curl localhost:8080/wr/v1/status` hai lần liền nhau, lần thứ hai có header `X-Cache-Status: HIT` từ nginx.
- [ ] **Step 6:** Commit `WR-9 feat(queue): http api`.

---

### Task 10: Admin và các luồng phụ (thu hồi, cờ bot, suất checkout)

**Files:**
- Create: `apps/queue/src/admin/admin.service.ts`, `apps/queue/src/http/admin.routes.ts`, `apps/queue/src/controller/order-consumer.ts`, `apps/queue/src/adapters/order-events.ts`, `apps/queue/src/controller/flags.ts`, `tools/dev/{seed-session.ts,order-paid.ts,failover.ts}`, test tương ứng

**Interfaces:**
- Produces:
```ts
class AdminService {
  createSession(input: CreateSessionInput, staffId: string): Promise<SessionRow>;   // prequeueAt mặc định opensAt−15m
  patchSession(id: string, patch: PatchSessionInput, staffId: string): Promise<SessionRow>; // tăng version; tính lại burst/maxActive nếu NULL
  action(id: string, a: 'open-prequeue'|'open'|'pause'|'hard-pause'|'resume'|'drain'|'end', staffId: string, opts?: { force?: boolean; reason?: string }): Promise<SessionRow>;
  revoke(id: string, customerIds: string[], reason: string, staffId: string): Promise<void>;
  live(id: string): Promise<LiveStats>;                 // metric §10.1
  flags(id: string, filter?: { rule?: string }): Promise<FlagRow[]>;
  dismissFlag(id: string, flagId: string, staffId: string): Promise<void>;
  report(id: string): Promise<SessionReport>;           // §11.3
}
class OrderConsumer { start(): void; stop(): Promise<void> }   // order.paid → ZREM active jti + markReleased
function evaluateFlags(join: JoinEvent, recent: RecentIndex): FlagHit[];   // luật §8.2, chỉ gắn cờ
```
- Route `/admin/v1/waiting-room/sessions…` theo §7.7. Mọi thao tác ghi đều ghi `audit_log`. `StaffAuth` mock.

- [ ] **Step 1: Viết test:**
```ts
it('Review#3: editing opensAt/prequeueAt after PREQUEUE → 409', ...);
it('rate change > ±50% requires confirm=true', ...);
it('end with queued users requires force and reason', ...);
it('revoke: writes PG synchronously, sets rvc/rv, entry REVOKED, ZREM active; guard rejects token', ...);
it('order.paid outbox row → active slot released within 2s; order.expired does NOT release', ...);
it('flags: DEVICE_FANOUT fires at 4th account on same device_hash; no auto-revoke', ...);
it('every write action creates an audit_log row', ...);
```
- [ ] **Step 2–4:** FAIL, rồi implement, rồi PASS.
- [ ] **Step 5:** Commit `WR-10 feat(queue): admin, revocation, order consumer, flags`.

---

### Task 11: `admission-guard` và `api-stub` (van 2)

**Files:**
- Create: `packages/admission-guard/src/{state.ts,verify.ts,valve.ts,guard.ts,index.ts}`, `packages/admission-guard/lua/hold_budget.lua`, `apps/api-stub/src/main.ts`, `packages/admission-guard/test/*.int.test.ts`

**Interfaces:**
- Produces:
```ts
interface GuardDeps { redis: Redis; pg: Pool; jwksUrl: string; qid?: 'main'; apiTaskCount: number }
function createAdmissionGuard(deps: GuardDeps): (req: { headers: Record<string,string|undefined>; cookies: Record<string,string|undefined>; customerId: string }) => Promise<void>; // throws WrError
class StateResolver { state(): Promise<WrState> }      // §7.9 bước 1; không bao giờ trả OFF khi không chắc
class HoldValve { check(sub: string, jti: string): Promise<void> }   // §7.9 bước 5–6, fallback in-process
```
- `apps/api-stub` (port 4020):
  - `POST /v1/me/orders`: bearer từ mock-identity, rồi chạy guard, rồi trả `201 {orderId, status:'PENDING_PAYMENT'}`.
  - `GET /v1/me/orders/:id`: không gác (để test phạm vi).

- [ ] **Step 1: Viết test:**
```ts
it('W13: missing/expired/wrong sub/old ep/revoked → ADMISSION_REQUIRED/EXPIRED/INVALID/INVALID/INVALID', ...);
it('W13: Redis down → state from PG still gates; valid token passes; PG revocation list still blocks', ...);
it('state resolver never returns OFF when Redis unreachable and process never saw cfg but a live session exists in PG', ...);
it('W14: one admission, 20 calls in 10s → <= holdBudget successes spaced >= 3s; others HOLD_BUDGET_EXCEEDED', ...);
it('W14: 1000 admissions concurrently → total successes per second <= holdRate; excess INVENTORY_BUSY with Retry-After: 1', ...);
it('state OFF → guard passes without token and without valve', ...);
it('GET /v1/me/orders/:id is not gated', ...);
```
- [ ] **Step 2–4:** FAIL, rồi implement, rồi PASS.
- [ ] **Step 5:** Commit `WR-11 feat(admission-guard): guard and hold valve with api stub`.

---

### Task 12: Trang chờ tĩnh và E2E

**Files:**
- Create: `apps/waiting-page/{index.html,vite.config.ts}`, `apps/waiting-page/src/{main.ts,queue-client.ts,clock.ts,tabs.ts,ui.ts,i18n.ts}`, `apps/waiting-page/test/{clock,queue-client}.test.ts`, `apps/waiting-page/e2e/waiting.spec.ts`, `playwright.config.ts`

**Interfaces:**
- Consumes: các route của Task 9, mock-identity, api-stub.
- Produces:
```ts
class ServerClock { observe(updatedAtIso: string, receivedAtMs: number): void; now(): number }  // trung vị lệch của 5 mẫu gần nhất
class QueueClient {
  constructor(opts: { base: string; accessToken: () => Promise<string>; storage: Storage; channel: BroadcastChannel });
  join(turnstileToken?: string): Promise<JoinResp>; me(): Promise<MeResp>; redeem(): Promise<RedeemResp>; leave(): Promise<void>;
  pollStatus(onStatus: (s: StatusJson) => void): () => void;    // mỗi 3 s, jitter ±10%, chỉ tab chính
}
function view(s: StatusJson, ticket: TicketView | null, clock: ServerClock): ViewModel;   // trạng thái hiển thị
```
- Hành vi:
  - Chưa đăng nhập: chuyển sang trang login giả của mock-identity, kèm `return`.
  - PREQUEUE: đếm ngược tới `opensAt` theo `ServerClock`.
  - Thấy `gen` đổi: gọi `me()` sau trễ ngẫu nhiên 0–20 s.
  - Khi `seq ≤ serving`: tự `redeem()`, `429` thì thử lại theo `retryAfterMs`. Thành công thì đổi tiêu đề tab, rung (nếu có), lưu token, chuyển về `return`.
  - `WR_RECOVERING` hoặc `updatedAt` cũ hơn 15 s: hiện "Đang kết nối lại…".
  - `state = OFF`: chuyển ngay về `return`.
  - Chuỗi tiếng Việt mặc định, có bản tiếng Anh.

- [ ] **Step 1: Viết test:**
```ts
it('Review#1: ServerClock corrects a client 5 minutes slow: countdown to opensAt matches server time ±1s', ...);
it('only the leader tab polls (BroadcastChannel)', ...);
it('gen change triggers one me() within 0–20s', ...);
// e2e
test('W16: prequeue → open → called → redeem → POST /v1/me/orders 201, with reload and two tabs', ...);
test('W16b: FLUSHALL redis mid-wait → page shows reconnecting, then same seq resumes, then admitted', ...);
test('Review#4: no session → redirected to return URL immediately', ...);
```
- [ ] **Step 2–4:** FAIL, rồi implement, rồi PASS (`pnpm e2e`, cần `docker compose up` và `pnpm dev`).
- [ ] **Step 5:** Commit `WR-12 feat(waiting-page): static waiting page and e2e`.

---

### Task 13: Load test k6 và runbook local

**Files:**
- Create: `tools/loadtest/wr/{common.js,prequeue-storm.js,open.js,steady.js,redeem-spike.js,hold-abuse.js,brake.js,redis-failover.js}`, `tools/loadtest/wr/README.md`, `ops/runbooks/waiting-room-local.md`

**Interfaces:**
- Consumes: mock-identity (`/dev/token` theo lô), nginx (CDN giả), `/internal/dev/health`, `pnpm dev:failover`.
- Produces: `pnpm load wr-<scenario>`, chạy với `K6_VUS` và `K6_DURATION` cấu hình được.

- [ ] **Step 1:** Viết 7 kịch bản đúng bảng §12.2. Mỗi kịch bản có `thresholds` của k6 tương ứng tiêu chí đạt. Mức VU local mặc định là 1/20 mức staging (`steady` 10.000 VU), ghi rõ trong README.
- [ ] **Step 2:** Chạy `pnpm load wr-steady` với 2.000 VU trên máy local. Kỳ vọng: `wr_status_origin_rps` (đọc từ `GET /admin/v1/waiting-room/sessions/{id}/live`) < 50 và threshold k6 đạt.
- [ ] **Step 3:** Chạy `pnpm load wr-hold-abuse`. Kỳ vọng: tổng `POST /v1/me/orders` thành công mỗi giây ≤ `holdRate`.
- [ ] **Step 4:** Viết `ops/runbooks/waiting-room-local.md`: cách dựng, tạo session, mô phỏng failover, đọc số liệu. Đây là bản local của §11.2.
- [ ] **Step 5:** Commit `WR-13 test(loadtest): k6 scenarios and local runbook`.

---

## Thứ tự và song song

```
Task 1 ──► Task 2 ─┐
      └──► Task 3 ─┼─► Task 4 ──► Task 5 ──► Task 6 ──► Task 7 ──► Task 8 ──► Task 9 ──► Task 10 ──► Task 12 ──► Task 13
                   │                                                         └──► Task 11 ─────────┘
```
- Task 2 và Task 3 chạy song song.
- Task 6 có thể bắt đầu cùng Task 4, vì chỉ dùng `wr-core`.
- Task 11 chạy song song với Task 10.

## Ngoài phạm vi plan này

- Bản thật của `MetricsProvider` (CloudWatch), `StaffAuth` (identity thật), `EventAvailabilitySource` (inventory `01`).
- Terraform/ECS, CloudFront thật, SNS thật.
- Chuyển route admin sang `api`.
- Màn hình admin trên web: plan này chỉ có API; giao diện nằm ở plan `04`.
