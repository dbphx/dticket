# Event Gate Toggle Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** The waiting room is the gate in front of each event, switched on and off by staff on the event's page. While it is on, every buyer of that event goes through it — no exception and no end time; when staff switch it off, buyers go straight to the checkout.

**Architecture:** The gate of event E is E's own waiting-room session (queue id = E). ON = a session that is not ENDED; OFF = none. The api AdmissionGuard, queue-http `status?event=` and the buyer site resolve an event only to its own queue: the site-wide `main` queue no longer gates any event (the main fallback is removed). Switching on creates a session with no `closes_at` (it never ends by itself); switching off ends it at once. Buyers already in the checkout when the gate switches on are counted against `maxActive` (plan 2026-11-29-count-buyers-already-inside, Task 1).

**Tech Stack:** Go (internal/guard, internal/wr/{admin,httpapi,controller,pg}, internal/catalogadmin), TS apps (admin, web, waiting-page), Playwright.

**Spec:** `docs/superpowers/specs/dticket/06-waiting-room.md` (§3 sessions, §7.9 guard), `04-frontend-apps.md` (§5 backoffice). Amended in Task 4.

## Global Constraints

- Resolve(event E): E's session not ENDED → E (QUEUE_NOT_OPEN while scheduled, the go-live 503 while its Redis state is still OFF, otherwise the admission must carry qid E); no such session → OFF (orders pass without admission). `main` is never consulted for an event's order.
- `POST /v1/admin/events/{id}/waiting-room/on` {maxActive?, rate?, burst?, admissionTtlS?} → 200 session; creates the session with prequeue_at = now, opens_at = max(now, the event's earliest ticket-type sale_starts_at), closes_at = NULL, defaults from the existing session defaults; already ON → 200 with the live session (idempotent, settings untouched). Event must be PUBLISHED / ON_SALE / SOLD_OUT, else 409.
- `POST /v1/admin/events/{id}/waiting-room/off` → 200; ends the live session now (state ENDED, reason ADMIN_OFF); already OFF → 200. Both audited (`WR_GATE_ON` / `WR_GATE_OFF`). An event that becomes ENDED or CANCELLED ends its session.
- Settings of a live gate stay editable (maxActive, rate/burst, admissionTtlS) with the existing PATCH.
- Admin "Phòng chờ" tab: one switch "Phòng chờ: Đang bật / Đang tắt" with an in-page confirm (on: "Bật phòng chờ? Mọi khách mua vé sự kiện này phải xếp hàng."; off: "Tắt phòng chờ? Khách vào thẳng trang mua vé; người đang xếp hàng được vào mua ngay."), the settings, and live numbers (đang chờ, đang mua X / maxActive with "qua phòng chờ" / "vào trước khi bật"). The site-wide `main` session section is removed from the UI (backend kept for compatibility, not used for events).
- Buyer side: gate ON → the event page's buy button goes to `/waiting?event=E`; a direct `/checkout/<slug>` without an admission → the waiting page (existing ADMISSION_REQUIRED handling); gate switched OFF while waiting → the waiting page sends the buyer to the checkout with "Phòng chờ đã tắt — bạn có thể mua ngay."; gate switched ON while in the checkout → the next "Đặt vé" without an admission goes to the waiting page (buyers holding an order keep it and are counted).

## Review Focus

1. A gate that is ON with `main` OFF and with `main` live: orders without E's admission are refused either way; with the gate OFF and `main` live, orders pass without an admission. (Task 1 tests.)
2. Switching off while buyers are queued and admitted: queued buyers get in at once; admitted buyers keep buying; no order is refused because of the switch. (Task 1/3 tests.)
3. Switching on twice / off twice / on→off→on quickly: one live session at most, idempotent answers, audit rows correct. (Task 2 tests.)
4. A gate never ends by itself (no closes_at), across controller restarts and Redis loss. (Task 2 test.)
5. Existing e2e that relied on `main` gating orders are moved to event gates, nothing silently skipped. (Task 3.)

---

### Task 1: An event is gated only by its own queue
Files: `backend/internal/guard` (resolve without the main fallback; keep main-only paths compiling), `backend/internal/wr/httpapi` (status?event: no own session → OFF), `backend/internal/wr/pg` (ResolveQueue), carried-buyers coverage rule for `main` (main covers no event now), tests/goldens. Commit `GO-API-73`.

### Task 2: Gate on/off API
Files: `backend/internal/catalogadmin` or `backend/internal/wr/admin` (routes, audit, defaults, event-status hook on ENDED/CANCELLED). Tests: int (focus 3, 4, the 409 rules). Commit `GO-API-74`.

### Task 3: Admin switch and buyer pages
Files: `apps/admin/src/waitingroom.ts` (+ main.ts event workspace), `apps/web` (event page CTA, checkout), `apps/waiting-page` (gate switched off → checkout), e2e (admin: switch on → buyer must queue → switch off → buyer goes straight in; move main-based W specs to event gates). Commit `GO-API-75`.

### Task 4: Docs
Spec 06 §3/§7.9, spec 04 §5, `docs/system/*`, the system artifact. Commit `GO-API-76`.

Notes: no transition sets an event `ENDED` today; whoever adds one must end its gate in the same tx (`EndEventSessions` / catalogadmin `endGate`), as cancel does.
