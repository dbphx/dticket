# Count Buyers Already Inside Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** When a waiting room goes live while buyers are already in the checkout, those buyers count against the queue's `maxActive`, so the number of people buying at once never exceeds what staff configured.

**Architecture:** Today `active` (Redis ZSET `wr:{qid}:active`, read by `redeem.lua` step 10 `ZCOUNT active (now +inf >= maxActive → WR_BUSY CHECKOUT_FULL`) holds only admission jtis. A buyer who took a hold before the queue went live is invisible to it. The queue's controller leader now reconciles, every tick while the session is not ENDED, a set of "carried" members `carry:{orderId}` (score = the order's hold expiry, ms) for every order that is PENDING_PAYMENT (active hold) on a show the queue covers and was created without an admission; members whose order left PENDING_PAYMENT or whose hold expired are removed. They count in the same ZCOUNT, so redeem admits only `maxActive − (admitted + carried)`. Carried buyers are never kicked: their order pays or expires as today.

**Tech Stack:** Go (internal/wr/controller, internal/wr/store + Lua, internal/wr/pg), apps/admin.

**Spec:** `docs/superpowers/specs/dticket/06-waiting-room.md` (§6 active / maxActive, §7.9 guard). Amended in Task 2.

## Global Constraints

- Covered shows: event queue E → shows of event E; `main` → shows of events that have no own queue session that is not ENDED.
- Carried order = `orders.status = 'PENDING_PAYMENT'` with an ACTIVE hold, `admission_jti` empty/NULL, on a covered show. Member `carry:{orderId}`, score = hold `expires_at` in ms. Admission members are unchanged.
- Reconcile runs on the leader only, at the first tick of a live session (before it can admit: PREQUEUE → OPEN happens after) and every tick after; one indexed PG query per queue per tick; Redis write is one Lua script (ZADD present / ZREM absent `carry:*`), idempotent; never touches admission members.
- Over the cap: no new admissions until `admitted + carried < maxActive`; no carried buyer is cancelled.
- Recovery after Redis loss rebuilds carried members on the next tick.
- Admin "Phòng chờ" tab shows "Đang mua: X / maxActive" split into "qua hàng chờ: A" and "đã vào trước khi bật hàng chờ: C".

## Review Focus

1. Queue goes live with C carried buyers and maxActive M: redeem admits exactly max(0, M − C) until carried orders finish; each paid/expired/cancelled carried order frees one place within one tick. (Task 1 int test.)
2. A buyer browsing the checkout without a hold at go-live gets ADMISSION_REQUIRED on "Đặt vé" and is sent to the waiting page (existing behaviour, asserted). (Task 1 test.)
3. Two queues (E and main) never both count the same order. (Task 1 test.)
4. Leader change / Redis loss: carried members reappear, no double count. (Task 1 test.)
5. A long PG outage does not freeze admissions forever: stale carried members expire by their score. (Task 1 test.)

---

### Task 1: Carried buyers count against maxActive
Files: `backend/internal/wr/pg` (query: carried orders for a queue), `backend/internal/wr/store` (Lua `sync_carried.lua` + `SyncCarried(ctx, leaderID, members map[string]int64) (added, removed int64, err)`), `backend/internal/wr/controller` (call it in the leader tick while the session is not ENDED; counters/metrics `carried`), the status/admin counters that read `active` (expose `carried` separately). Tests: int (focus 1–5), golden/unit updates. Commit `GO-API-70`.

### Task 2: Admin display and docs
Files: `apps/admin/src/waitingroom.ts` (counts split), admin API field, spec 06 §6/§7.9, `docs/system/flows.md`, `modules.md`. Tests: admin unit, admin e2e smoke. Commit `GO-API-71`.
