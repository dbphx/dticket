# Stop Sale and Ticket Email Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Staff can stop an event's sale ("Hết vé") and reopen it; a paid order's ticket details are e-mailed to the buyer.

**Architecture:** Stop sale is an event state the sale lock already reads (`catalog.LockForSale`): a `sale_stopped_at` timestamp closes every show of the event and the event shows SOLD_OUT. Ticket e-mail is an outbox-driven job: `order.paid` (already written by payments in the same tx) makes the jobs runner issue ticket codes and queue an `email_message`; a sender job delivers it over SMTP when configured, else keeps it as `LOGGED` (dev), viewable in the backoffice.

**Tech Stack:** Go (chi, pgx, jobs runner `backend/internal/jobs`, outbox `backend/internal/outbox`), net/smtp, TS apps (web, admin).

**Spec:** `docs/superpowers/specs/dticket/01-catalog-inventory.md` (sale states), `02-orders-payments.md` (order.paid), `03-tickets-checkin.md` (tickets), `04-frontend-apps.md` (buyer pages). This plan amends them in Task 5.

## Global Constraints

- Stop sale: `POST /v1/admin/events/{id}/stop-sale` (ON_SALE → SOLD_OUT, sets `sale_stopped_at`), `POST /v1/admin/events/{id}/resume-sale` (SOLD_OUT with `sale_stopped_at` → ON_SALE, clears it). Audit `CATALOG_EVENT_STOP_SALE` / `CATALOG_EVENT_RESUME_SALE`. While stopped, `POST /v1/me/orders` → `409 SALES_CLOSED {reason: "STOPPED"}`; holds/orders already made are not touched (they pay or expire as today).
- Buyer e-mail: `orders.buyer_email`; the payment step asks "Email nhận vé" (prefilled from the account's e-mail); `POST /v1/me/orders/{id}/payments` takes optional `buyerEmail` (RFC 5322 basic check, ≤ 254 chars) and stores it; no e-mail → no ticket mail (the order still pays).
- Tickets: one `ticket` row per paid order item, `code` = 10 chars Crockford base32 (unique), created once (idempotent on re-delivery).
- E-mail: table `email_message` (id, order_id, to, subject, html, text, status QUEUED|SENT|LOGGED|FAILED, attempts, last_error, created_at, sent_at); job `email.send` retries 5× with backoff; SMTP via `SMTP_HOST`, `SMTP_PORT`, `SMTP_USER`, `SMTP_PASSWORD`, `SMTP_FROM`; unset → `LOGGED`. Copy Vietnamese first. No third-party mail container in compose.

## Review Focus

1. A stop-sale while buyers are mid-checkout: new orders refused, existing PENDING_PAYMENT orders still payable. (Task 1 test.)
2. order.paid re-delivered (outbox at-least-once): exactly one set of tickets and one e-mail. (Task 3 test.)
3. A buyer e-mail with header injection (`\r\n`) is refused, never reaches SMTP headers. (Task 2/3 tests.)
4. SMTP down: e-mail retried then FAILED, the order stays PAID, the admin sees the failure. (Task 3 test.)
5. Resume sale on a show whose capacity is exhausted: stays sold out by inventory, not by the flag. (Task 1 test.)

---

### Task 1: Stop / resume sale
Files: migration `backend/migrations/00013_stop_sale_email.sql` (event.sale_stopped_at; also the tables of Tasks 2–3), `backend/internal/catalogadmin/handler.go` (routes, transition), `backend/internal/catalog/salelock.go` (closed when stopped, reason STOPPED), `backend/internal/orders/create.go` (map reason), `apps/admin/src/main.ts` (buttons "Ngừng bán (hết vé)" with confirm / "Mở bán lại"), `apps/web` (event + checkout show "Hết vé"). Tests: catalogadmin int (stop, resume, audit, wrong-state 409), orders int (stopped → 409 SALES_CLOSED STOPPED, pending order still pays), web unit, admin e2e. Commit `GO-API-59`.

### Task 2: Buyer e-mail on the order
Files: `backend/internal/payments` (pay request `buyerEmail`), `backend/internal/orders` (store/validate), `apps/web/checkout.html` + `src/checkout.ts` (field, prefill from /v1/me, validation), `apps/web/src/payment-result.ts` ("Vé sẽ được gửi tới email …"). Tests: payments int (stored, invalid → 400, CRLF refused), web unit. Commit `GO-API-60`.

### Task 3: Tickets and the e-mail job
Files: create `backend/internal/tickets` (issue on order.paid, codes), `backend/internal/mail` (render vi template, SMTP sender, LOGGED fallback), outbox consumer + jobs registration in `cmd/api/main.go`, config in `internal/api/config.go` + `.env.example`. Tests: int — paid order → tickets + one e-mail (LOGGED without SMTP); redelivery idempotent; SMTP stub failing → retries → FAILED, order PAID; template has event, show, venue, items, codes. Commit `GO-API-61`.

### Task 4: Backoffice "Email đã gửi"
Files: `GET /v1/admin/emails?orderId=&status=` + `GET /v1/admin/emails/{id}` (html shown in a sandboxed iframe `srcdoc` with CSP none), `POST /v1/admin/emails/{id}/resend`; admin page + link from the event Tổng quan. Tests: catalogadmin int, admin e2e (pay an order → the e-mail is listed with its codes). Commit `GO-API-62`.

### Task 5: Docs
Specs 01/02/03/04 amendments, `docs/system/*`. Commit `GO-API-63`.
